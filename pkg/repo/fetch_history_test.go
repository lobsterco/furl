package repo

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func goOfflineForHistoryTest(t *testing.T, r *Repo) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(r.RepoRoot, ".furl", "cache")); err != nil {
		t.Fatal(err)
	}
	r.Remote = nil
	r.Content.remote = nil
}

func TestFetchHistoryPointPathScopedAndOffline(t *testing.T) {
	ctx := context.Background()
	remotePath := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remotePath
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	aOld := []byte(strings.Repeat("A-old-", 4000))
	bOld := []byte(strings.Repeat("B-old-", 4000))
	aNew := []byte(strings.Repeat("A-new-", 4000))
	bNew := []byte(strings.Repeat("B-new-", 4000))
	writeFile(t, aliceDir, "a.txt", aOld)
	writeFile(t, aliceDir, "b.txt", bOld)
	commitOld := mustCommit(t, alice, "old")
	writeFile(t, aliceDir, "a.txt", aNew)
	writeFile(t, aliceDir, "b.txt", bNew)
	mustCommit(t, alice, "new")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	if _, _, err := bob.Local.Get(ctx, manifest.CommitKey(commitOld)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old commit unexpectedly local before history fetch: %v", err)
	}

	rep, err := bob.FetchHistory(ctx, FetchHistoryOptions{
		Refs:  []string{commitOld},
		Depth: 1,
		Paths: []string{"a.txt"},
	})
	if err != nil {
		t.Fatalf("FetchHistory: %v", err)
	}
	if rep.Commits != 1 {
		t.Fatalf("commits = %d, want 1 (point depth)", rep.Commits)
	}
	if rep.Manifests == 0 || rep.Chunks == 0 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	goOfflineForHistoryTest(t, bob)
	var got bytes.Buffer
	if err := bob.Cat(ctx, commitOld, "a.txt", &got); err != nil {
		t.Fatalf("offline cat fetched old a.txt: %v", err)
	}
	if !bytes.Equal(got.Bytes(), aOld) {
		t.Fatalf("old a.txt bytes mismatch: got %d want %d", got.Len(), len(aOld))
	}
	var other bytes.Buffer
	if err := bob.Cat(ctx, commitOld, "b.txt", &other); err == nil {
		t.Fatal("unselected b.txt content was fetched")
	}
	if _, err := bob.FetchHistory(ctx, FetchHistoryOptions{
		Refs:  []string{commitOld},
		Depth: 1,
		Paths: []string{"missing.txt"},
	}); err == nil || !strings.Contains(err.Error(), "matched no tracked files") {
		t.Fatalf("missing path error = %v", err)
	}
}

func TestFetchHistoryDepthAllIncludesDeletedPathWithoutOtherContent(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "keep.txt", []byte(strings.Repeat("keep-v1-", 3000)))
	writeFile(t, aliceDir, "deleted.txt", []byte(strings.Repeat("gone-v1-", 3000)))
	commit1 := mustCommit(t, alice, "v1")
	writeFile(t, aliceDir, "keep.txt", []byte(strings.Repeat("keep-v2-", 3000)))
	if err := os.Remove(filepath.Join(aliceDir, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	commit2 := mustCommit(t, alice, "v2")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	rep, err := bob.FetchHistory(ctx, FetchHistoryOptions{
		Refs:  []string{commit2},
		Depth: 0,
		Paths: []string{"deleted.txt"},
	})
	if err != nil {
		t.Fatalf("FetchHistory: %v", err)
	}
	if rep.Commits < 3 {
		t.Fatalf("depth-all commits = %d, want at least 3 (tip, v1, initial)", rep.Commits)
	}
	goOfflineForHistoryTest(t, bob)
	var deleted bytes.Buffer
	if err := bob.Cat(ctx, commit1, "deleted.txt", &deleted); err != nil {
		t.Fatalf("offline cat deleted path at v1: %v", err)
	}
	if !bytes.Equal(deleted.Bytes(), []byte(strings.Repeat("gone-v1-", 3000))) {
		t.Fatal("deleted.txt v1 content mismatch")
	}
	var keep bytes.Buffer
	if err := bob.Cat(ctx, commit1, "keep.txt", &keep); err == nil {
		t.Fatal("unselected keep.txt content was fetched")
	}
}

func TestFetchHistoryMetadataOnlyAndPathLogOffline(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "keep.txt", []byte("keep v1\n"))
	commit1 := mustCommit(t, alice, "v1")
	writeFile(t, aliceDir, "keep.txt", []byte("keep v2\n"))
	commit2 := mustCommit(t, alice, "v2")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	rep, err := bob.FetchHistory(ctx, FetchHistoryOptions{
		Refs:         []string{commit2},
		Depth:        0,
		Paths:        []string{"keep.txt"},
		MetadataOnly: true,
	})
	if err != nil {
		t.Fatalf("FetchHistory metadata-only: %v", err)
	}
	if !rep.MetadataOnly || rep.ChunksCopied != 0 || rep.BytesCopied != 0 {
		t.Fatalf("metadata-only report = %+v", rep)
	}
	goOfflineForHistoryTest(t, bob)
	log, err := bob.LogWithFilter(ctx, LogOptions{Ref: commit2, Path: "keep.txt"})
	if err != nil {
		t.Fatalf("offline path log: %v", err)
	}
	if len(log) < 2 {
		t.Fatalf("path log entries = %d, want at least 2: %+v", len(log), log)
	}
	if log[0].Hash != commit2 || log[1].Hash != commit1 {
		t.Fatalf("log entries = %s, %s; want %s, %s", log[0].Hash, log[1].Hash, commit2, commit1)
	}
	var got bytes.Buffer
	if err := bob.Cat(ctx, commit1, "keep.txt", &got); err == nil {
		t.Fatal("metadata-only fetch unexpectedly made old content readable")
	}
}

func TestFetchHistoryDefaultsToActiveView(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, ".furl/views/default.view", []byte("code/**\n"))
	writeFile(t, aliceDir, "code/app.py", []byte("print('old')\n"))
	writeFile(t, aliceDir, "weights/model.bin", []byte("weights-old-bytes"))
	commitOld := mustCommit(t, alice, "old")
	writeFile(t, aliceDir, "code/app.py", []byte("print('new')\n"))
	writeFile(t, aliceDir, "weights/model.bin", []byte("weights-new-bytes"))
	mustCommit(t, alice, "new")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.ViewSpec{}, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	if len(bob.Info.View.Views) == 0 {
		t.Fatalf("clone did not apply default view: %+v", bob.Info.View)
	}

	rep, err := bob.FetchHistory(ctx, FetchHistoryOptions{
		Refs:  []string{commitOld},
		Depth: 1,
	})
	if err != nil {
		t.Fatalf("FetchHistory default view: %v", err)
	}
	if rep.Chunks == 0 {
		t.Fatalf("expected view content chunks, report=%+v", rep)
	}
	goOfflineForHistoryTest(t, bob)
	var code bytes.Buffer
	if err := bob.Cat(ctx, commitOld, "code/app.py", &code); err != nil {
		t.Fatalf("offline cat view path: %v", err)
	}
	if code.String() != "print('old')\n" {
		t.Fatalf("view path bytes = %q", code.String())
	}
	var weights bytes.Buffer
	if err := bob.Cat(ctx, commitOld, "weights/model.bin", &weights); err == nil {
		t.Fatal("path outside active view was fetched")
	}
}

func TestFetchHistoryAllRefsCachesRemoteBranchAndTags(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "file.txt", []byte("exp-content-v1"))
	commit1 := mustCommit(t, alice, "v1")
	if err := alice.CreateBranch(ctx, "exp", commit1); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.CreateTag(ctx, "v1.0", commit1, false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, aliceDir, "file.txt", []byte("main-content-v2"))
	mustCommit(t, alice, "v2")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if err := alice.PushBranchTo(ctx, "exp", ""); err != nil {
		t.Fatal(err)
	}

	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	if _, _, err := bob.Local.Get(ctx, "refs/branches/exp"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("remote-only branch unexpectedly exists locally before fetch: %v", err)
	}

	rep, err := bob.FetchHistory(ctx, FetchHistoryOptions{AllRefs: true, Depth: 1})
	if err != nil {
		t.Fatalf("FetchHistory --all-refs: %v", err)
	}
	if rep.Refs < 2 {
		t.Fatalf("refs = %d, want at least branch + tag", rep.Refs)
	}
	if _, _, err := bob.Local.Get(ctx, "refs/branches/exp"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("history fetch created a local branch ref: %v", err)
	}
	if _, _, err := bob.Local.Get(ctx, remoteTrackingRefKey("origin", "exp")); err != nil {
		t.Fatalf("missing cached remote branch pointer: %v", err)
	}

	goOfflineForHistoryTest(t, bob)
	if got, err := bob.ResolveRef(ctx, "remote/exp"); err != nil || got != commit1 {
		t.Fatalf("offline resolve remote/exp = (%s, %v), want %s", got, err, commit1)
	}
	if got, err := bob.ResolveRef(ctx, "exp"); err != nil || got != commit1 {
		t.Fatalf("offline resolve exp = (%s, %v), want %s", got, err, commit1)
	}
	if got, err := bob.ResolveRef(ctx, "v1.0"); err != nil || got != commit1 {
		t.Fatalf("offline resolve tag v1.0 = (%s, %v), want %s", got, err, commit1)
	}
	var got bytes.Buffer
	if err := bob.Cat(ctx, commit1, "file.txt", &got); err != nil {
		t.Fatalf("offline cat exp content: %v", err)
	}
	if got.String() != "exp-content-v1" {
		t.Fatalf("exp content = %q", got.String())
	}
}

func TestFetchPathsUnionsDirectoriesViewsAndRejectsAllPathsConflicts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "src/a.go", []byte("package a\n"))
	writeFile(t, dir, "src/sub/b.go", []byte("package sub\n"))
	writeFile(t, dir, "docs/readme.md", []byte("# readme\n"))
	writeFile(t, dir, "other.txt", []byte("other\n"))
	writeFile(t, dir, ".furl/views/code.view", []byte("docs/**\n"))
	mustCommit(t, r, "base")

	forkDir, err := r.NewWorktree(ctx, "sparse-fetch-paths", "", view.ViewSpec{Include: []string{"other.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	sparse, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sparse.Close()
	n, err := sparse.FetchPaths(ctx, []string{"src"}, []string{"code"}, false, false)
	if err != nil || n != 3 {
		t.Fatalf("FetchPaths union = (%d, %v), want 3", n, err)
	}
	for _, p := range []string{"src/a.go", "src/sub/b.go", "docs/readme.md"} {
		if _, err := os.Stat(filepath.Join(forkDir, p)); err != nil {
			t.Fatalf("expected %s materialized: %v", p, err)
		}
	}
	if _, err := sparse.FetchPaths(ctx, []string{"src"}, nil, true, false); err == nil {
		t.Fatal("allPaths + paths succeeded, want conflict error")
	}
}

func TestFetchHistoryExplicitRemoteBranchAndTagOffline(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	writeFile(t, aliceDir, "file.txt", []byte("explicit-old-content"))
	commitOld := mustCommit(t, alice, "v1")
	if err := alice.CreateBranch(ctx, "exp", commitOld); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.CreateTag(ctx, "v1.0", commitOld, false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, aliceDir, "file.txt", []byte("main-new-content"))
	mustCommit(t, alice, "v2")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if err := alice.PushBranchTo(ctx, "exp", ""); err != nil {
		t.Fatal(err)
	}
	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	// Remove the local tag so history fetch must sync it from the remote.
	if err := bob.DeleteTag(ctx, "v1.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.FetchHistory(ctx, FetchHistoryOptions{
		Refs:  []string{"exp", "v1.0"},
		Depth: 1,
		Paths: []string{"file.txt"},
	}); err != nil {
		t.Fatalf("FetchHistory explicit refs: %v", err)
	}
	if _, _, err := bob.Local.Get(ctx, "refs/branches/exp"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("fetch created local exp branch: %v", err)
	}
	goOfflineForHistoryTest(t, bob)
	if got, err := bob.ResolveRef(ctx, "exp"); err != nil || got != commitOld {
		t.Fatalf("offline exp = (%s, %v), want %s", got, err, commitOld)
	}
	if got, err := bob.ResolveRef(ctx, "remote/exp"); err != nil || got != commitOld {
		t.Fatalf("offline remote/exp = (%s, %v), want %s", got, err, commitOld)
	}
	if got, err := bob.ResolveRef(ctx, "v1.0"); err != nil || got != commitOld {
		t.Fatalf("offline v1.0 = (%s, %v), want %s", got, err, commitOld)
	}
	var got bytes.Buffer
	if err := bob.Cat(ctx, commitOld, "file.txt", &got); err != nil {
		t.Fatalf("offline cat explicit ref content: %v", err)
	}
	if got.String() != "explicit-old-content" {
		t.Fatalf("content = %q", got.String())
	}
}

func TestRangeOverlapsHistoryPath(t *testing.T) {
	cases := []struct {
		first, last, pat string
		want             bool
	}{
		{"a", "b", "src", false},
		{"a", "z", "src", true}, // conservative overlap
		{"src/a", "src/z", "src", true},
		{"src/a", "src/z", "src/file", true},
		{"src/a", "src/e", "src/file", false},
		{"t", "z", "src", false},
	}
	for _, tc := range cases {
		if got := rangeOverlapsHistoryPath(tc.first, tc.last, tc.pat); got != tc.want {
			t.Errorf("rangeOverlapsHistoryPath(%q,%q,%q) = %v, want %v", tc.first, tc.last, tc.pat, got, tc.want)
		}
	}
}

func TestFetchHistoryUnresolvableChunkErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	f := &historyFetcher{
		r:         r,
		chunks:    map[string]struct{}{strings.Repeat("a", 64): {}},
		chunkLocs: map[string]chunk.Location{},
	}
	if _, _, err := f.copyContent(ctx); err == nil || !strings.Contains(err.Error(), "chunk") {
		t.Fatalf("copyContent unresolvable chunk error = %v, want chunk error", err)
	}
}

func TestListAllRefsExcludesCachedRemoteExceptGC(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.WriteRef(ctx, st, "main", manifest.Ref{Commit: "s1"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.WriteTag(ctx, st, "v1", manifest.Ref{Commit: "s1"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := writeCachedRemoteBranchRef(ctx, st, "origin", "exp", manifest.Ref{Commit: "s2"}); err != nil {
		t.Fatal(err)
	}
	refs, err := listAllRefs(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("listAllRefs = %+v, want branch + tag only", refs)
	}
	if _, ok := refs[remoteTrackingRefKey("origin", "exp")]; ok {
		t.Fatal("listAllRefs included cached remote ref")
	}
	gcRefs, err := listAllRefsForGC(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if len(gcRefs) != 3 {
		t.Fatalf("listAllRefsForGC = %+v, want branch + tag + cached remote", gcRefs)
	}
	if _, ok := gcRefs[remoteTrackingRefKey("origin", "exp")]; !ok {
		t.Fatal("listAllRefsForGC missing cached remote ref")
	}
}

func TestFetchHistoryDepthUsesLevelsAcrossMergeParents(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "file.txt", []byte("merge-depth\n"))
	base := mustCommit(t, r, "base")
	baseCommit, err := manifest.ReadCommitSealed(ctx, r.Content, base, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	child := func(msg string) string {
		h, err := manifest.WriteCommitSealed(ctx, r.Content, manifest.Commit{
			Version:   1,
			Parents:   []string{base},
			Manifest:  baseCommit.Manifest,
			CreatedAt: baseCommit.CreatedAt,
			Author:    baseCommit.Author,
			Message:   msg,
		}, r.Cipher)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	left := child("left")
	right := child("right")
	mergeHash, err := manifest.WriteCommitSealed(ctx, r.Content, manifest.Commit{
		Version:   1,
		Parents:   []string{left, right},
		Manifest:  baseCommit.Manifest,
		CreatedAt: baseCommit.CreatedAt,
		Author:    baseCommit.Author,
		Message:   "merge",
	}, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	rep1, err := r.FetchHistory(ctx, FetchHistoryOptions{Refs: []string{mergeHash}, Depth: 1, AllPaths: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Commits != 1 {
		t.Fatalf("depth 1 commits = %d, want 1", rep1.Commits)
	}
	rep2, err := r.FetchHistory(ctx, FetchHistoryOptions{Refs: []string{mergeHash}, Depth: 2, AllPaths: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Commits != 3 {
		t.Fatalf("depth 2 merge commits = %d, want 3 (tip + both parents)", rep2.Commits)
	}
}
