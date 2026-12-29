package gitbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
	"github.com/lobsterco/furl/pkg/store"
)

func makeLinearGitHistory(t *testing.T, count int) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	gitExec(t, dir, nil, "init", "-b", "main")
	shas := make([]string, count)
	for i := 0; i < count; i++ {
		writeTestFile(t, dir, "data.txt", []byte(fmt.Sprintf("revision %03d\n", i+1)), 0o644)
		gitExec(t, dir, nil, "add", "data.txt")
		ts := 1702000000 + i*60
		gitExec(t, dir, []string{
			fmt.Sprintf("GIT_AUTHOR_DATE=%d +0000", ts),
			fmt.Sprintf("GIT_COMMITTER_DATE=%d +0000", ts),
		}, "commit", "-m", fmt.Sprintf("commit %03d", i+1))
		shas[i] = gitExec(t, dir, nil, "rev-parse", "HEAD")
	}
	return dir, shas
}

func addLinearGitCommit(t *testing.T, dir string, n int, ts int64) string {
	t.Helper()
	writeTestFile(t, dir, "data.txt", []byte(fmt.Sprintf("revision %03d\n", n)), 0o644)
	gitExec(t, dir, nil, "add", "data.txt")
	gitExec(t, dir, []string{
		fmt.Sprintf("GIT_AUTHOR_DATE=%d +0000", ts),
		fmt.Sprintf("GIT_COMMITTER_DATE=%d +0000", ts),
	}, "commit", "-m", fmt.Sprintf("commit %03d", n))
	return gitExec(t, dir, nil, "rev-parse", "HEAD")
}

type snapshotReadCounter struct {
	store.Store
	mu   sync.Mutex
	gets int
}

func (c *snapshotReadCounter) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if strings.HasPrefix(key, "commits/") {
		c.mu.Lock()
		c.gets++
		c.mu.Unlock()
	}
	return c.Store.Get(ctx, key)
}

func (c *snapshotReadCounter) snapshotGets() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets
}

// TestExistingGitIndexSeedsTipsAndResolvesLazily verifies that incremental
// import state loading reads one snapshot per ref tip (not the entire history)
// and that resolving an older commit walks only bounded ancestry.
func TestExistingGitIndexSeedsTipsAndResolvesLazily(t *testing.T) {
	ctx := context.Background()
	const historyLen = 120
	srcGit, shas := makeLinearGitHistory(t, historyLen)

	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	alice, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, alice, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		SkipSubmodules: true,
	}); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	alice.Close()

	remoteFS, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	emptyLocal, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remoteView := history.Wrap(remoteFS)
	emptyView := history.Wrap(emptyLocal)
	counting := &snapshotReadCounter{Store: remoteView}
	gitToFurl := map[string]string{}
	furlAncestors := map[string][]string{}
	manifestByGit := map[string]string{}
	ix, err := newExistingGitIndex(ctx, gitIndexSources{
		local:   emptyView,
		remote:  counting,
		content: counting,
	}, srcGit, gitToFurl, furlAncestors, manifestByGit)
	if err != nil {
		t.Fatalf("newExistingGitIndex: %v", err)
	}
	if got := counting.snapshotGets(); got != 1 {
		t.Fatalf("seed snapshot reads = %d, want 1 (tip only, not %d history snapshots)", got, historyLen)
	}
	if len(ix.seedGitSHAs) != 1 || ix.seedGitSHAs[0] != shas[historyLen-1] {
		t.Fatalf("seedGitSHAs = %v, want [%s]", ix.seedGitSHAs, shas[historyLen-1])
	}
	if got := gitToFurl[shas[historyLen-1]]; got == "" {
		t.Fatal("tip git SHA was not mapped to a furl snapshot")
	}

	// Resolving the already-seeded tip must not touch object storage at all.
	before := counting.snapshotGets()
	if _, ok, err := ix.resolveGitSHA(shas[historyLen-1]); err != nil || !ok {
		t.Fatalf("resolve seeded tip = ok:%v err:%v", ok, err)
	}
	if got := counting.snapshotGets(); got != before {
		t.Fatalf("resolving seeded tip made %d extra snapshot reads, want 0", got-before)
	}

	// Resolving an older commit walks bounded ancestry (Ancestors hint window),
	// far below a full-history scan.
	target := shas[historyLen-11]
	before = counting.snapshotGets()
	hash, ok, err := ix.resolveGitSHA(target)
	if err != nil || !ok {
		t.Fatalf("resolve older commit = hash:%q ok:%v err:%v", hash, ok, err)
	}
	if hash == "" || gitToFurl[target] != hash {
		t.Fatalf("resolved older commit map = %q, want %q", gitToFurl[target], hash)
	}
	if reads := counting.snapshotGets() - before; reads == 0 || reads >= historyLen {
		t.Fatalf("resolving commit 10 behind tip read %d snapshots, want >0 and < full history (%d)", reads, historyLen)
	}
}

// TestGitIncrementalEphemeralMirrorLazyImport exercises the real CI mirror
// flow (fresh `furl init <remote>` + incremental import) with merges, new and
// retroactive tags, and an orphan tag history: only genuinely new Git commits
// should import while all existing refs are preserved byte-for-byte.
func TestGitIncrementalEphemeralMirrorLazyImport(t *testing.T) {
	ctx := context.Background()
	srcGit, shas := makeLinearGitHistory(t, 30)

	// Orphan root history + tag (not reachable from main), like archived tags.
	gitExec(t, srcGit, nil, "checkout", "--orphan", "archive-orphan")
	gitExec(t, srcGit, nil, "rm", "-rf", ".")
	writeTestFile(t, srcGit, "ARCHIVE.md", []byte("orphan archive\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "ARCHIVE.md")
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1702100000 +0000",
		"GIT_COMMITTER_DATE=1702100000 +0000",
	}, "commit", "-m", "orphan archive root")
	gitExec(t, srcGit, nil, "tag", "orphan-v1")
	gitExec(t, srcGit, nil, "checkout", "main")
	gitExec(t, srcGit, nil, "branch", "-D", "archive-orphan")
	gitExec(t, srcGit, nil, "tag", "v1", shas[10])

	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	alice, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, alice, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		IncludeTags:    true,
		SkipSubmodules: true,
	}); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	alice.Close()

	// Add a merged branch whose merge base is 17 commits behind the old tip.
	gitExec(t, srcGit, nil, "checkout", "-b", "feature", shas[12])
	writeTestFile(t, srcGit, "feature.txt", []byte("f1\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "feature.txt")
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1702200000 +0000",
		"GIT_COMMITTER_DATE=1702200000 +0000",
	}, "commit", "-m", "feature 1")
	writeTestFile(t, srcGit, "feature2.txt", []byte("f2\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "feature2.txt")
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1702200060 +0000",
		"GIT_COMMITTER_DATE=1702200060 +0000",
	}, "commit", "-m", "feature 2")
	gitExec(t, srcGit, nil, "checkout", "main")
	addLinearGitCommit(t, srcGit, 31, 1702200120)
	addLinearGitCommit(t, srcGit, 32, 1702200180)
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1702200240 +0000",
		"GIT_COMMITTER_DATE=1702200240 +0000",
	}, "merge", "--no-ff", "-m", "merge feature", "feature")
	gitExec(t, srcGit, nil, "branch", "-D", "feature")
	gitExec(t, srcGit, nil, "tag", "v2", "main")
	gitExec(t, srcGit, nil, "tag", "retro-old", shas[5])

	runner, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	rep, err := Import(ctx, runner, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		IncludeTags:    true,
		Incremental:    true,
		SkipSubmodules: true,
		Materialize:    false,
	})
	if err != nil {
		t.Fatalf("ephemeral incremental Import: %v", err)
	}
	const newCommits = 5 // feature commits (2) + main commits (2) + merge commit
	if rep.CommitsImported != newCommits {
		t.Fatalf("CommitsImported = %d, want %d (report=%+v)", rep.CommitsImported, newCommits, rep)
	}
	// `git rev-list --count` with multiple tips counts each commit once.
	totalOut := gitExec(t, srcGit, nil, append([]string{"rev-list", "--count", "main"}, gitTagNames(t, srcGit)...)...)
	var totalSelected int
	if _, err := fmt.Sscanf(strings.TrimSpace(totalOut), "%d", &totalSelected); err != nil {
		t.Fatalf("parse total commits %q: %v", totalOut, err)
	}
	if rep.CommitsSkipped+rep.CommitsImported != totalSelected {
		t.Fatalf("skipped(%d)+imported(%d) != total selected commits(%d)", rep.CommitsSkipped, rep.CommitsImported, totalSelected)
	}
	if chk, err := runner.Check(ctx, repo.CheckOptions{Deep: true}); err != nil || !chk.OK {
		t.Fatalf("runner Check --deep = (%+v, %v)", chk, err)
	}
	if err := runner.Push(ctx); err != nil {
		t.Fatalf("runner Push: %v", err)
	}
	dstGit := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(ctx, runner, ExportOptions{
		OutDir:      dstGit,
		Branches:    []string{"main"},
		IncludeTags: true,
	}); err != nil {
		t.Fatalf("Export after lazy incremental import: %v", err)
	}
	if verified, err := VerifyRoundTrip(ctx, srcGit, dstGit); err != nil {
		t.Fatalf("VerifyRoundTrip: %v", err)
	} else if verified == 0 {
		t.Fatal("VerifyRoundTrip verified 0 commits")
	}
}

// TestGitIncrementalEphemeralRewind exercises a force-rewound main branch:
// new commits descending from an old ancestor must reuse that ancestor's
// existing snapshot mapping while skipping its imported history.
func TestGitIncrementalEphemeralRewind(t *testing.T) {
	ctx := context.Background()
	srcGit, shas := makeLinearGitHistory(t, 20)

	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	alice, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, alice, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		SkipSubmodules: true,
	}); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	alice.Close()

	gitExec(t, srcGit, nil, "reset", "--hard", shas[10])
	addLinearGitCommit(t, srcGit, 100, 1702300000)
	addLinearGitCommit(t, srcGit, 101, 1702300060)

	runner, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	rep, err := Import(ctx, runner, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		Incremental:    true,
		SkipSubmodules: true,
		Materialize:    false,
	})
	if err != nil {
		t.Fatalf("rewind incremental Import: %v", err)
	}
	if rep.CommitsImported != 2 || rep.CommitsSkipped != 11 {
		t.Fatalf("rewind import = imported:%d skipped:%d, want 2/11 (%+v)", rep.CommitsImported, rep.CommitsSkipped, rep)
	}
	if chk, err := runner.Check(ctx, repo.CheckOptions{Deep: true}); err != nil || !chk.OK {
		t.Fatalf("rewind runner Check --deep = (%+v, %v)", chk, err)
	}
	dstGit := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(ctx, runner, ExportOptions{OutDir: dstGit, Branches: []string{"main"}}); err != nil {
		t.Fatalf("Export rewind: %v", err)
	}
	if verified, err := VerifyRoundTrip(ctx, srcGit, dstGit); err != nil {
		t.Fatalf("VerifyRoundTrip rewind: %v", err)
	} else if verified != 13 {
		t.Fatalf("rewind verified commits = %d, want 13", verified)
	}
}

// TestGitIncrementalEphemeralNoChanges verifies the zero-new-commit fast path.
func TestGitIncrementalEphemeralNoChanges(t *testing.T) {
	ctx := context.Background()
	srcGit, shas := makeLinearGitHistory(t, 15)
	_ = shas

	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	alice, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, alice, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		SkipSubmodules: true,
	}); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	alice.Close()

	runner, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	rep, err := Import(ctx, runner, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		Incremental:    true,
		SkipSubmodules: true,
		Materialize:    false,
	})
	if err != nil {
		t.Fatalf("no-change incremental Import: %v", err)
	}
	if rep.CommitsImported != 0 || rep.CommitsSkipped != 15 {
		t.Fatalf("no-change import = imported:%d skipped:%d, want 0/15 (%+v)", rep.CommitsImported, rep.CommitsSkipped, rep)
	}
	if chk, err := runner.Check(ctx, repo.CheckOptions{Deep: true}); err != nil || !chk.OK {
		t.Fatalf("no-change runner Check --deep = (%+v, %v)", chk, err)
	}
}

// TestGitIncrementalEphemeralBranchAliasToOldCommit verifies that a newly
// selected branch pointing at an older already-imported commit resolves that
// ancestor's snapshot without reimporting its history.
func TestGitIncrementalEphemeralBranchAliasToOldCommit(t *testing.T) {
	ctx := context.Background()
	srcGit, shas := makeLinearGitHistory(t, 10)

	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	alice, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, alice, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		SkipSubmodules: true,
	}); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		alice.Close()
		t.Fatal(err)
	}
	alice.Close()

	const aliasCommit = 4
	gitExec(t, srcGit, nil, "branch", "alias", shas[aliasCommit])

	runner, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	rep, err := Import(ctx, runner, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"alias"},
		Incremental:    true,
		SkipSubmodules: true,
		Materialize:    false,
	})
	if err != nil {
		t.Fatalf("alias incremental Import: %v", err)
	}
	if rep.CommitsImported != 0 || rep.CommitsSkipped != aliasCommit+1 {
		t.Fatalf("alias import = imported:%d skipped:%d, want 0/%d (%+v)", rep.CommitsImported, rep.CommitsSkipped, aliasCommit+1, rep)
	}
	ref, _, err := manifest.ReadRef(ctx, runner.Local, "alias")
	if err != nil {
		t.Fatalf("read local alias ref: %v", err)
	}
	snap, err := manifest.ReadSnapshotSealed(ctx, runner.Content, ref.Snapshot, runner.Cipher)
	if err != nil {
		t.Fatalf("read alias snapshot: %v", err)
	}
	if snap.Meta["git_sha"] != shas[aliasCommit] {
		t.Fatalf("alias snapshot git_sha = %q, want %q", snap.Meta["git_sha"], shas[aliasCommit])
	}
	if chk, err := runner.Check(ctx, repo.CheckOptions{Deep: true}); err != nil || !chk.OK {
		t.Fatalf("alias runner Check --deep = (%+v, %v)", chk, err)
	}
	dstGit := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(ctx, runner, ExportOptions{OutDir: dstGit, Branches: []string{"alias"}}); err != nil {
		t.Fatalf("Export alias branch: %v", err)
	}
	wantTree := gitExec(t, srcGit, nil, "rev-parse", shas[aliasCommit]+"^{tree}")
	gotTree := gitExec(t, dstGit, nil, "rev-parse", "alias^{tree}")
	if gotTree != wantTree {
		t.Fatalf("exported alias tree = %s, want %s", gotTree, wantTree)
	}
}

// TestGitIncrementalEncryptedLazyImport verifies the lazy tip-seeded index and
// resolver decrypt snapshots through r.Cipher on an age-encrypted repository.
func TestGitIncrementalEncryptedLazyImport(t *testing.T) {
	ctx := context.Background()
	t.Setenv("FURL_KEY_FILE", "")
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	kf := filepath.Join(t.TempDir(), "age.txt")
	pub, err := furlcrypto.GenerateAgeKeyFile(kf)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FURL_KEY_FILE", kf)

	srcGit, shas := makeLinearGitHistory(t, 8)
	furlDir := t.TempDir()
	r, err := repo.InitWithOptions(furlDir, repo.InitOptions{
		Encrypt:    true,
		Recipients: []string{pub},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := Import(ctx, r, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		SkipSubmodules: true,
	}); err != nil {
		t.Fatalf("initial encrypted import: %v", err)
	}

	gitExec(t, srcGit, nil, "checkout", "-b", "feature", shas[2])
	writeTestFile(t, srcGit, "feature.txt", []byte("encrypted feature\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "feature.txt")
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1702400000 +0000",
		"GIT_COMMITTER_DATE=1702400000 +0000",
	}, "commit", "-m", "encrypted feature commit")
	gitExec(t, srcGit, nil, "checkout", "main")
	addLinearGitCommit(t, srcGit, 9, 1702400060)
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1702400120 +0000",
		"GIT_COMMITTER_DATE=1702400120 +0000",
	}, "merge", "--no-ff", "-m", "encrypted merge feature", "feature")
	gitExec(t, srcGit, nil, "branch", "-D", "feature")
	gitExec(t, srcGit, nil, "tag", "retro-encrypted", shas[3])

	rep, err := Import(ctx, r, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{"main"},
		IncludeTags:    true,
		Incremental:    true,
		SkipSubmodules: true,
		Materialize:    false,
	})
	if err != nil {
		t.Fatalf("encrypted incremental import: %v", err)
	}
	const newCommits = 3 // feature + main + merge
	if rep.CommitsImported != newCommits || rep.CommitsSkipped != 8 {
		t.Fatalf("encrypted incremental import = imported:%d skipped:%d, want %d/8 (%+v)", rep.CommitsImported, rep.CommitsSkipped, newCommits, rep)
	}
	if chk, err := r.Check(ctx, repo.CheckOptions{Deep: true}); err != nil || !chk.OK {
		t.Fatalf("encrypted incremental Check --deep = (%+v, %v)", chk, err)
	}
	dstGit := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(ctx, r, ExportOptions{
		OutDir:      dstGit,
		Branches:    []string{"main"},
		IncludeTags: true,
	}); err != nil {
		t.Fatalf("encrypted Export: %v", err)
	}
	if verified, err := VerifyRoundTrip(ctx, srcGit, dstGit); err != nil {
		t.Fatalf("encrypted VerifyRoundTrip: %v", err)
	} else if verified != 11 {
		t.Fatalf("encrypted verified commits = %d, want 11", verified)
	}
}

func gitTagNames(t *testing.T, dir string) []string {
	t.Helper()
	out := gitExec(t, dir, nil, "tag")
	if strings.TrimSpace(out) == "" {
		return nil
	}
	return strings.Split(strings.TrimSpace(out), "\n")
}

func TestGitImportWritesLogChunkAndPushUploadsIt(t *testing.T) {
	ctx := context.Background()
	srcGit, _ := makeLinearGitHistory(t, 4)
	gitExec(t, srcGit, nil, "tag", "v1", "HEAD~2")
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	r, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := Import(ctx, r, ImportOptions{GitDir: srcGit, Branches: []string{"main"}, IncludeTags: true, SkipSubmodules: true}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	ref, _, err := manifest.ReadRef(ctx, r.Local, "main")
	if err != nil {
		t.Fatal(err)
	}
	localChunk, err := manifest.ReadCommitLogChunkSealed(ctx, r.Local, ref.Snapshot, nil)
	if err != nil || len(localChunk.Entries) != 4 || localChunk.Next != "" {
		t.Fatalf("local log chunk = %+v err=%v", localChunk, err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}
	remoteFS, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	remoteStore := history.Wrap(remoteFS)
	remoteChunk, err := manifest.ReadCommitLogChunkSealed(ctx, remoteStore, ref.Snapshot, nil)
	if err != nil || len(remoteChunk.Entries) != 4 {
		t.Fatalf("remote log chunk after push = %+v err=%v", remoteChunk, err)
	}
	tagRef, _, err := manifest.ReadTag(ctx, r.Local, "v1")
	if err != nil {
		t.Fatal(err)
	}
	if tagRef.Snapshot == ref.Snapshot {
		t.Fatal("tag fixture must point at a non-tip commit to exercise tag-tip log chunks")
	}
	if tagChunk, terr := manifest.ReadCommitLogChunkSealed(ctx, remoteStore, tagRef.Snapshot, nil); terr != nil || len(tagChunk.Entries) != 2 {
		t.Fatalf("remote tag log chunk = %+v err=%v", tagChunk, terr)
	}
}

func TestIncrementalImportSkipsUnchangedRefTipSidecars(t *testing.T) {
	ctx := context.Background()
	srcGit, _ := makeLinearGitHistory(t, 4)
	gitExec(t, srcGit, nil, "tag", "v1", "HEAD~2")
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir

	seed, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, seed, ImportOptions{GitDir: srcGit, Branches: []string{"main"}, IncludeTags: true, SkipSubmodules: true}); err != nil {
		seed.Close()
		t.Fatalf("seed Import: %v", err)
	}
	if err := seed.Push(ctx); err != nil {
		seed.Close()
		t.Fatalf("seed Push: %v", err)
	}
	seed.Close()

	remoteFS, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	remoteStore := history.Wrap(remoteFS)
	remoteMain, _, err := manifest.ReadRef(ctx, remoteStore, "main")
	if err != nil {
		t.Fatal(err)
	}
	remoteTag, _, err := manifest.ReadTag(ctx, remoteStore, "v1")
	if err != nil {
		t.Fatal(err)
	}
	for label, snap := range map[string]string{"main": remoteMain.Snapshot, "tag": remoteTag.Snapshot} {
		if _, err := manifest.ReadCommitLogChunkSealed(ctx, remoteStore, snap, nil); err != nil {
			t.Fatalf("seed remote %s log chunk: %v", label, err)
		}
	}

	// Fresh mirror runner re-imports an unchanged remote: existing branch and tag
	// tips must not rebuild local sidecars/log chunks (which would trigger serial
	// remote snapshot reads).
	fresh, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	report, err := Import(ctx, fresh, ImportOptions{GitDir: srcGit, Branches: []string{"main"}, IncludeTags: true, Incremental: true, SkipSubmodules: true})
	if err != nil {
		fresh.Close()
		t.Fatalf("fresh incremental Import: %v", err)
	}
	if report.CommitsImported != 0 || report.CommitsSkipped == 0 {
		fresh.Close()
		t.Fatalf("unchanged incremental import = imported %d skipped %d, want 0 imported", report.CommitsImported, report.CommitsSkipped)
	}
	for label, tip := range map[string]struct{ snap, manifest string }{
		"main": {remoteMain.Snapshot, remoteMain.Manifest},
		"tag":  {remoteTag.Snapshot, remoteTag.Manifest},
	} {
		for _, key := range []string{
			manifest.CommitLogChunkKey(tip.snap),
			manifest.DirIndexKey(tip.manifest),
		} {
			if rc, _, err := fresh.Local.Get(ctx, key); err == nil {
				_ = rc.Close()
				fresh.Close()
				t.Fatalf("unchanged incremental import rebuilt %s sidecar %s", label, key)
			}
		}
	}
	if infos, lerr := fresh.Local.List(ctx, "locs/"); lerr != nil && !errors.Is(lerr, store.ErrNotFound) {
		fresh.Close()
		t.Fatalf("list locs/: %v", lerr)
	} else if len(infos) != 0 {
		fresh.Close()
		t.Fatalf("unchanged incremental import rebuilt %d locs/ sidecar(s)", len(infos))
	}
	fresh.Close()

	// Advance main: only the new branch tip should get a local log chunk; the
	// unchanged tag tip must still be skipped.
	addLinearGitCommit(t, srcGit, 5, 1702000999)
	fresh2, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh2.Close()
	report2, err := Import(ctx, fresh2, ImportOptions{GitDir: srcGit, Branches: []string{"main"}, IncludeTags: true, Incremental: true, SkipSubmodules: true})
	if err != nil {
		t.Fatalf("advanced incremental Import: %v", err)
	}
	if report2.CommitsImported != 1 {
		t.Fatalf("advanced incremental imported %d commits, want 1", report2.CommitsImported)
	}
	newMain, _, err := manifest.ReadRef(ctx, fresh2.Local, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.ReadCommitLogChunkSealed(ctx, fresh2.Local, newMain.Snapshot, nil); err != nil {
		t.Fatalf("new branch tip missing local log chunk: %v", err)
	}
	newMainSnap, err := manifest.ReadSnapshot(ctx, fresh2.Content, newMain.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if rc, _, err := fresh2.Local.Get(ctx, manifest.DirIndexKey(newMainSnap.Manifest)); err != nil {
		t.Fatalf("new branch tip missing local dirs sidecar: %v", err)
	} else {
		_ = rc.Close()
	}
	tagSnap, err := manifest.ReadSnapshot(ctx, remoteStore, remoteTag.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if rc, _, err := fresh2.Local.Get(ctx, manifest.DirIndexKey(tagSnap.Manifest)); err == nil {
		_ = rc.Close()
		t.Fatalf("advanced incremental import rebuilt unchanged tag dirs sidecar %s", tagSnap.Manifest)
	}
	if rc, _, err := fresh2.Local.Get(ctx, manifest.CommitLogChunkKey(remoteTag.Snapshot)); err == nil {
		_ = rc.Close()
		t.Fatalf("advanced incremental import rebuilt unchanged tag log chunk %s", remoteTag.Snapshot)
	}
}

func TestIncrementalImportRebuildsSidecarsForMovedAndNewTagsOnOldCommits(t *testing.T) {
	ctx := context.Background()
	srcGit, _ := makeLinearGitHistory(t, 4)
	gitExec(t, srcGit, nil, "tag", "v1", "HEAD~2")
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	seed, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, seed, ImportOptions{GitDir: srcGit, Branches: []string{"main"}, IncludeTags: true, SkipSubmodules: true}); err != nil {
		seed.Close()
		t.Fatalf("seed Import: %v", err)
	}
	if err := seed.Push(ctx); err != nil {
		seed.Close()
		t.Fatalf("seed Push: %v", err)
	}
	seed.Close()

	// Force v1 onto an existing intermediate commit and add a brand-new tag
	// pointing at an older commit. Both refs are "existing old commit, changed/
	// new ref" cases and must rebuild their tag-tip sidecars/log chunks.
	gitExec(t, srcGit, nil, "tag", "-f", "v1", "HEAD~1")
	gitExec(t, srcGit, nil, "tag", "v2", "HEAD~2")

	fresh, err := repo.Init(t.TempDir(), remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if _, err := Import(ctx, fresh, ImportOptions{GitDir: srcGit, Branches: []string{"main"}, IncludeTags: true, Incremental: true, SkipSubmodules: true}); err != nil {
		t.Fatalf("incremental Import: %v", err)
	}
	for _, name := range []string{"v1", "v2"} {
		ref, _, err := manifest.ReadTag(ctx, fresh.Local, name)
		if err != nil {
			t.Fatalf("ReadTag(%s): %v", name, err)
		}
		snap, err := manifest.ReadSnapshot(ctx, fresh.Content, ref.Snapshot)
		if err != nil {
			t.Fatalf("ReadSnapshot(%s): %v", name, snap)
		}
		if _, err := manifest.ReadCommitLogChunkSealed(ctx, fresh.Local, ref.Snapshot, nil); err != nil {
			t.Fatalf("tag %s missing rebuilt log chunk: %v", name, err)
		}
		if rc, _, err := fresh.Local.Get(ctx, manifest.DirIndexKey(snap.Manifest)); err != nil {
			t.Fatalf("tag %s missing rebuilt dirs sidecar: %v", name, err)
		} else {
			_ = rc.Close()
		}
	}
}
