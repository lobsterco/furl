package gitbridge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	mrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
	"github.com/lobsterco/furl/pkg/view"
	"golang.org/x/crypto/ssh"
)

func gitExec(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Alice Dev",
		"GIT_AUTHOR_EMAIL=alice@furl.sh",
		"GIT_COMMITTER_NAME=Alice Dev",
		"GIT_COMMITTER_EMAIL=alice@furl.sh",
	)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeTestFile(t *testing.T, root, rel string, data []byte, perm os.FileMode) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, perm); err != nil {
		t.Fatal(err)
	}
}

func noiseBytes(seed int64, n int) []byte {
	rng := mrand.New(mrand.NewSource(seed))
	b := make([]byte, n)
	_, _ = rng.Read(b)
	return b
}

func makeSSHKeyPair(t *testing.T, dir string) (pubPath, privPath string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPath = filepath.Join(dir, "id_ed25519.pub")
	privPath = filepath.Join(dir, "id_ed25519")
	_ = os.WriteFile(pubPath, ssh.MarshalAuthorizedKey(sshPub), 0o644)
	pemBlock, err := ssh.MarshalPrivateKey(priv, "test")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600)
	return pubPath, privPath
}

// buildTortureGitRepo constructs a deliberately gnarly Git repository exercising
// executable bits, empty files, symlinks, spaces/quotes/unicode paths,
// multi-chunk binary blobs, file<->dir transitions, empty commits, 2-parent
// merges, 3-parent octopus merges, orphan root branches, lightweight tags, and
// annotated tags.
func buildTortureGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitExec(t, dir, nil, "init", "-b", "main")

	// Commit 1: regular file, executable script, empty file, unicode & spaces, binary blob, symlink.
	writeTestFile(t, dir, "README.md", []byte("# Torture Repo\n"), 0o644)
	writeTestFile(t, dir, "bin/run.sh", []byte("#!/bin/sh\necho hi\n"), 0o755)
	writeTestFile(t, dir, "empty.txt", nil, 0o644)
	writeTestFile(t, dir, "notes/my \"quoted\" [1] file.txt", []byte("special chars\n"), 0o644)
	writeTestFile(t, dir, "日本語/résumé café.txt", []byte("utf8 path\n"), 0o644)
	writeTestFile(t, dir, "data/blob.bin", noiseBytes(42, 400<<10), 0o644)
	writeTestFile(t, dir, "swap", []byte("file-before-dir\n"), 0o644)
	if err := os.Symlink("README.md", filepath.Join(dir, "link-to-readme")); err != nil {
		t.Fatal(err)
	}
	gitExec(t, dir, nil, "add", "-A")
	gitExec(t, dir, []string{
		"GIT_AUTHOR_DATE=1700000100 -0800",
		"GIT_COMMITTER_DATE=1700000100 -0800",
	}, "commit", "-m", "initial torture commit\n\nSecond paragraph with details.")
	gitExec(t, dir, nil, "tag", "v1.0-light")
	gitExec(t, dir, []string{
		"GIT_COMMITTER_DATE=1700000105 -0800",
	}, "tag", "-a", "v1.0-annotated", "-m", "Annotated v1.0 release")

	// Commit 2: file -> directory transition on `swap` + empty commit.
	_ = os.Remove(filepath.Join(dir, "swap"))
	writeTestFile(t, dir, "swap/nested/child.txt", []byte("now-a-dir\n"), 0o644)
	gitExec(t, dir, nil, "add", "-A")
	gitExec(t, dir, []string{
		"GIT_AUTHOR_NAME=Bob Scientist",
		"GIT_AUTHOR_EMAIL=bob@lab.org",
		"GIT_AUTHOR_DATE=1700000200 +0530",
		"GIT_COMMITTER_DATE=1700000200 +0530",
	}, "commit", "-m", "swap file to directory")

	gitExec(t, dir, []string{
		"GIT_AUTHOR_DATE=1700000250 +0000",
		"GIT_COMMITTER_DATE=1700000250 +0000",
	}, "commit", "--allow-empty", "-m", "empty marker commit")

	// Branch `feat/one` and `feat/two` for a 2-parent merge AND a 3-parent octopus merge.
	gitExec(t, dir, nil, "checkout", "-b", "feat/one")
	writeTestFile(t, dir, "feat1.txt", []byte("one\n"), 0o644)
	gitExec(t, dir, nil, "add", "feat1.txt")
	gitExec(t, dir, []string{"GIT_AUTHOR_DATE=1700000300 +0000", "GIT_COMMITTER_DATE=1700000300 +0000"}, "commit", "-m", "feat one")

	gitExec(t, dir, nil, "checkout", "main")
	gitExec(t, dir, nil, "checkout", "-b", "feat/two")
	writeTestFile(t, dir, "feat2.txt", []byte("two\n"), 0o644)
	gitExec(t, dir, nil, "add", "feat2.txt")
	gitExec(t, dir, []string{"GIT_AUTHOR_DATE=1700000350 +0000", "GIT_COMMITTER_DATE=1700000350 +0000"}, "commit", "-m", "feat two")

	gitExec(t, dir, nil, "checkout", "main")
	writeTestFile(t, dir, "main-only.txt", []byte("main\n"), 0o644)
	gitExec(t, dir, nil, "add", "main-only.txt")
	gitExec(t, dir, []string{"GIT_AUTHOR_DATE=1700000400 +0000", "GIT_COMMITTER_DATE=1700000400 +0000"}, "commit", "-m", "main diverge")

	// 3-parent octopus merge of feat/one + feat/two into main!
	gitExec(t, dir, []string{"GIT_AUTHOR_DATE=1700000500 +0000", "GIT_COMMITTER_DATE=1700000500 +0000"},
		"merge", "--no-ff", "-m", "octopus merge feat/one and feat/two", "feat/one", "feat/two")

	// Second root (orphan branch with 0 parents!).
	gitExec(t, dir, nil, "checkout", "--orphan", "docs-orphan")
	gitExec(t, dir, nil, "rm", "-rf", ".")
	writeTestFile(t, dir, "docs/guide.md", []byte("# Standalone Docs\n"), 0o644)
	gitExec(t, dir, nil, "add", "docs/guide.md")
	gitExec(t, dir, []string{"GIT_AUTHOR_DATE=1700000600 +0000", "GIT_COMMITTER_DATE=1700000600 +0000"}, "commit", "-m", "orphan root commit")

	gitExec(t, dir, nil, "checkout", "main")
	return dir
}

// TestGitRoundTripTortureMatrix proves 100% cryptographic `^{tree}` Merkle
// hash equality, exact parent DAG topology, and exact commit metadata across
// Git A -> furl import git -> furl check --deep -> furl export git -> Git B
// for plaintext, age-encrypted, and SSH-encrypted furl repositories.
func TestGitRoundTripTortureMatrix(t *testing.T) {
	ctx := context.Background()
	srcGit := buildTortureGitRepo(t)

	for _, encMode := range []string{"none", "age", "ssh"} {
		encMode := encMode
		t.Run("enc="+encMode, func(t *testing.T) {
			t.Setenv("FURL_KEY_FILE", "")
			t.Setenv("SOPS_AGE_KEY_FILE", "")
			var initOpts repo.InitOptions
			switch encMode {
			case "age":
				kf := filepath.Join(t.TempDir(), "age.txt")
				pub, err := furlcrypto.GenerateAgeKeyFile(kf)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("FURL_KEY_FILE", kf)
				initOpts.Encrypt = true
				initOpts.Recipients = []string{pub}
			case "ssh":
				pubPath, privPath := makeSSHKeyPair(t, t.TempDir())
				t.Setenv("FURL_KEY_FILE", privPath)
				initOpts.Encrypt = true
				initOpts.Recipients = []string{pubPath}
			}

			furlDir := t.TempDir()
			r, err := repo.InitWithOptions(furlDir, initOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			impRep, err := Import(ctx, r, ImportOptions{
				GitDir:         srcGit,
				IncludeTags:    true,
				SkipSubmodules: true,
				Materialize:    true,
			})
			if err != nil {
				t.Fatalf("Import(%s): %v", encMode, err)
			}
			if impRep.CommitsImported != 8 || len(impRep.Branches) != 4 || len(impRep.Tags) != 2 {
				t.Fatalf("unexpected import counts: %+v", impRep)
			}

			// Verify working tree status is 100% CLEAN immediately after import (every regular
			// file, empty file, executable script, and symlink matches furl's manifest schema!).
			st, err := r.Status(ctx)
			if err != nil {
				t.Fatalf("Status after import(%s): %v", encMode, err)
			}
			if len(st.Changes) != 0 {
				t.Fatalf("expected completely clean status after import(%s), got %+v", encMode, st.Changes)
			}

			// Verify deep integrity of the imported furl repo.
			chk, err := r.Check(ctx, repo.CheckOptions{Deep: true})
			if err != nil || !chk.OK {
				t.Fatalf("furl check --deep after import failed: rep=%+v err=%v", chk, err)
			}

			// Export back to a fresh Git repo and prove 100% commit-by-commit ^{tree} Merkle equality!
			dstGit := filepath.Join(t.TempDir(), "exported")
			expRep, err := Export(ctx, r, ExportOptions{
				OutDir:      dstGit,
				IncludeTags: true,
			})
			if err != nil {
				t.Fatalf("Export(%s): %v", encMode, err)
			}
			if expRep.CommitsExported != 8 {
				t.Fatalf("CommitsExported = %d, want 8", expRep.CommitsExported)
			}

			verifiedCommits, err := VerifyRoundTrip(ctx, srcGit, dstGit)
			if err != nil {
				t.Fatalf("VerifyRoundTrip(%s) FAILED: %v", encMode, err)
			}
			if verifiedCommits != 8 {
				t.Fatalf("verifiedCommits = %d, want 8", verifiedCommits)
			}

			// Also verify MaxFileSize skips the 400 KiB binary blob cleanly on export.
			smallGit := filepath.Join(t.TempDir(), "exported-small")
			smallRep, err := Export(ctx, r, ExportOptions{
				OutDir:      smallGit,
				Branches:    []string{"main"},
				MaxFileSize: 100 << 10, // 100 KiB cap
			})
			if err != nil {
				t.Fatalf("Export with MaxFileSize: %v", err)
			}
			if smallRep.SkippedLarge == 0 {
				t.Fatal("expected MaxFileSize export to skip 400 KiB data/blob.bin")
			}
			if _, err := os.Stat(filepath.Join(smallGit, "data", "blob.bin")); !os.IsNotExist(err) {
				t.Fatalf("expected oversized data/blob.bin to be excluded from small export")
			}
		})
	}
}

func TestGitImportHonorsRepoChunkerConfig(t *testing.T) {
	ctx := context.Background()
	gitDir := t.TempDir()
	gitExec(t, gitDir, nil, "init", "-b", "main")
	data := noiseBytes(8080, 32<<10)
	writeTestFile(t, gitDir, "blob.bin", data, 0o644)
	gitExec(t, gitDir, nil, "add", "-A")
	gitExec(t, gitDir, nil, "commit", "-m", "init")

	furlDir := t.TempDir()
	r, err := repo.Init(furlDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	custom := `{"format_version":1,"hash":"blake3","chunker":{"algorithm":"fastcdc","min_bytes":1024,"avg_bytes":2048,"max_bytes":4096},"compression":"zstd"}`
	if err := r.Local.Delete(ctx, "config.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Local.PutIfAbsent(ctx, "config.json", strings.NewReader(custom)); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = repo.Open(furlDir)
	if err != nil {
		t.Fatalf("Open custom config: %v", err)
	}
	defer r.Close()

	opts := r.ChunkOptions()
	if opts.MinBytes != 1024 || opts.AvgBytes != 2048 || opts.MaxBytes != 4096 {
		t.Fatalf("ChunkOptions = %+v, want 1024/2048/4096", opts)
	}
	if _, err := Import(ctx, r, ImportOptions{GitDir: gitDir, Materialize: true}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	commit, err := r.HeadCommit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.LoadSealed(ctx, r.Content, commit.Manifest, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	var entry manifest.Entry
	found := false
	for _, e := range entries {
		if e.Path == "blob.bin" {
			entry, found = e, true
			break
		}
	}
	if !found {
		t.Fatalf("imported manifest missing blob.bin (entries=%d)", len(entries))
	}
	var want []string
	if _, _, err := chunk.ChunkReader(bytes.NewReader(data), r.ChunkOptions(), func(h [32]byte, _ []byte) error {
		want = append(want, chunk.Hex(h))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(entry.Chunks, ",") != strings.Join(want, ",") {
		t.Fatalf("git import ignored config.json chunker: got %d chunks, want %d", len(entry.Chunks), len(want))
	}
}

// TestGitIncrementalImportMatchesFreshImport proves that importing commits
// incrementally (batch 1, then new commits + merge + tag in batch 2) produces
// 100% identical commit-by-commit `^{tree}` Merkle round-trip fidelity while
// skipping previously imported commits.
func TestGitIncrementalImportMatchesFreshImport(t *testing.T) {
	ctx := context.Background()
	srcGit := t.TempDir()
	gitExec(t, srcGit, nil, "init", "-b", "main")

	writeTestFile(t, srcGit, "a.txt", []byte("v1\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "a.txt")
	gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700001000 +0000", "GIT_COMMITTER_DATE=1700001000 +0000"}, "commit", "-m", "c1")

	writeTestFile(t, srcGit, "b.txt", []byte("v2\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "b.txt")
	gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700001100 +0000", "GIT_COMMITTER_DATE=1700001100 +0000"}, "commit", "-m", "c2")

	furlDir := t.TempDir()
	r, err := repo.Init(furlDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	rep1, err := Import(ctx, r, ImportOptions{GitDir: srcGit, IncludeTags: true, SkipSubmodules: true})
	if err != nil || rep1.CommitsImported != 2 {
		t.Fatalf("batch 1 import = %+v err=%v", rep1, err)
	}
	// After Materialize: false (--no-checkout), working-tree status MUST remain clean (no false deletions!).
	if st1, err := r.Status(ctx); err != nil || len(st1.Changes) != 0 {
		t.Fatalf("status after --no-checkout import should be clean, got changes=%+v err=%v", st1, err)
	}

	// Add new branch + commit + merge + tag in source Git repo.
	gitExec(t, srcGit, nil, "checkout", "-b", "exp")
	writeTestFile(t, srcGit, "exp.txt", []byte("exp\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "exp.txt")
	gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700001200 +0000", "GIT_COMMITTER_DATE=1700001200 +0000"}, "commit", "-m", "c3 exp")
	gitExec(t, srcGit, nil, "checkout", "main")
	gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700001300 +0000", "GIT_COMMITTER_DATE=1700001300 +0000"}, "merge", "--no-ff", "-m", "c4 merge exp", "exp")
	gitExec(t, srcGit, nil, "tag", "v2.0")

	rep2, err := Import(ctx, r, ImportOptions{GitDir: srcGit, IncludeTags: true, Incremental: true, SkipSubmodules: true, Materialize: true})
	if err != nil {
		t.Fatalf("batch 2 incremental import: %v", err)
	}
	if rep2.CommitsSkipped != 2 || rep2.CommitsImported != 2 {
		t.Fatalf("incremental import expected skipped=2 imported=2, got %+v", rep2)
	}
	// After Materialize: true following --no-checkout, ALL files (including unchanged a.txt & b.txt)
	// MUST be materialized on disk and status MUST be 100% clean!
	for _, want := range []string{"a.txt", "b.txt", "exp.txt"} {
		if _, err := os.Stat(filepath.Join(furlDir, want)); err != nil {
			t.Fatalf("file %q missing after Materialize: true following --no-checkout: %v", want, err)
		}
	}
	if st2, err := r.Status(ctx); err != nil || len(st2.Changes) != 0 {
		t.Fatalf("status after incremental Materialize: true should be clean, got changes=%+v err=%v", st2, err)
	}

	dstGit := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(ctx, r, ExportOptions{OutDir: dstGit, IncludeTags: true}); err != nil {
		t.Fatalf("Export after incremental import: %v", err)
	}
	verified, err := VerifyRoundTrip(ctx, srcGit, dstGit)
	if err != nil || verified != 4 {
		t.Fatalf("VerifyRoundTrip after incremental import = %d err=%v", verified, err)
	}
}

func hasProllySplitBoundary(path string) bool {
	h := chunk.HashBytes([]byte(path))
	v := uint16(h[0]) | uint16(h[1])<<8
	return v&2047 == 0
}

func TestIncrementalGitImportWritesAcceleratorsWhenLeavesOnlyInRemote(t *testing.T) {
	ctx := context.Background()
	srcGit := t.TempDir()
	gitExec(t, srcGit, nil, "init", "-b", "main")

	// Pick a path that forces a Prolly leaf split and sorts before the filler
	// files so the initial manifest is genuinely multi-leaf.
	boundary := ""
	for i := 0; i < 100000; i++ {
		p := fmt.Sprintf("a-%06d.txt", i)
		if hasProllySplitBoundary(p) {
			boundary = p
			break
		}
	}
	if boundary == "" {
		t.Fatal("could not find a Prolly split boundary path")
	}
	totalFiles := manifest.InlineMaxEntries + 2
	for i := 0; i < totalFiles; i++ {
		p := fmt.Sprintf("z%06d.txt", i)
		writeTestFile(t, srcGit, p, []byte(fmt.Sprintf("filler file %d\n", i)), 0o644)
	}
	writeTestFile(t, srcGit, boundary, []byte("boundary file\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "-A")
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1700010000 +0000",
		"GIT_COMMITTER_DATE=1700010000 +0000",
	}, "commit", "-m", "g0")
	g0 := gitExec(t, srcGit, nil, "rev-parse", "HEAD")

	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := repo.Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	if _, err := Import(ctx, alice, ImportOptions{GitDir: srcGit, SkipSubmodules: true}); err != nil {
		t.Fatalf("initial Import: %v", err)
	}

	ref, _, err := manifest.ReadRef(ctx, alice.Content, "main")
	if err != nil {
		t.Fatalf("alice ReadRef: %v", err)
	}
	commit, err := manifest.ReadCommitSealed(ctx, alice.Content, ref.Commit, alice.Cipher)
	if err != nil {
		t.Fatalf("alice ReadCommit: %v", err)
	}
	root, err := manifest.LoadSealed(ctx, alice.Content, commit.Manifest, alice.Cipher)
	if err != nil {
		t.Fatalf("alice LoadSealed root: %v", err)
	}
	if len(root.Pages) < 2 {
		t.Fatalf("g0 manifest has %d leaf page(s), want multi-leaf (>= 2)", len(root.Pages))
	}

	// Change one file in every leaf so g1's manifest shares no leaf with g0.
	for i, p := range root.Pages {
		writeTestFile(t, srcGit, p.FirstPath, []byte(fmt.Sprintf("changed in g1 page %d\n", i)), 0o644)
	}
	gitExec(t, srcGit, nil, "add", "-A")
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1700010100 +0000",
		"GIT_COMMITTER_DATE=1700010100 +0000",
	}, "commit", "-m", "g1")
	if _, err := Import(ctx, alice, ImportOptions{GitDir: srcGit, Incremental: true, SkipSubmodules: true}); err != nil {
		t.Fatalf("alice g1 incremental Import: %v", err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("alice Push: %v", err)
	}

	// Clone main at g1: g0's manifest root/leaves remain only in r.Remote.
	bobDir := t.TempDir()
	bob, err := repo.Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	// Source Git now has a branch still pointing at g0 plus a new g2 commit.
	gitExec(t, srcGit, nil, "branch", "legacy", g0)
	writeTestFile(t, srcGit, "new.txt", []byte("brand new commit g2\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "new.txt")
	gitExec(t, srcGit, []string{
		"GIT_AUTHOR_DATE=1700010200 +0000",
		"GIT_COMMITTER_DATE=1700010200 +0000",
	}, "commit", "-m", "g2")

	rep, err := Import(ctx, bob, ImportOptions{GitDir: srcGit, Incremental: true, SkipSubmodules: true})
	if err != nil {
		t.Fatalf("incremental Import on cloned repo: %v", err)
	}
	if rep.CommitsSkipped != 2 || rep.CommitsImported != 1 {
		t.Fatalf("expected skipped=2 imported=1, got %+v", rep)
	}

	verifyAccelerators := func(branch string) {
		t.Helper()
		bref, _, rerr := manifest.ReadRef(ctx, bob.Local, branch)
		if rerr != nil {
			t.Fatalf("ReadRef(%s): %v", branch, rerr)
		}
		bcommit, serr := manifest.ReadCommitSealed(ctx, bob.Content, bref.Commit, bob.Cipher)
		if serr != nil {
			t.Fatalf("ReadCommit(%s): %v", branch, serr)
		}
		broot, lerr := manifest.LoadSealed(ctx, bob.Content, bcommit.Manifest, bob.Cipher)
		if lerr != nil {
			t.Fatalf("LoadSealed root(%s): %v", branch, lerr)
		}
		if len(broot.Pages) < 2 {
			t.Fatalf("%s manifest has %d leaf page(s), want multi-leaf", branch, len(broot.Pages))
		}
		dirs, derr := manifest.ReadDirIndexSealed(ctx, bob.Local, bcommit.Manifest, bob.Cipher)
		if derr != nil {
			t.Fatalf("%s dirs/ sidecar: %v", branch, derr)
		}
		if dirs.ManifestHash != bcommit.Manifest {
			t.Fatalf("%s dirs/ manifest hash = %q, want %q", branch, dirs.ManifestHash, bcommit.Manifest)
		}
		for _, page := range broot.Pages {
			locs, lerr := manifest.ReadLeafChunkLocsSealed(ctx, bob.Local, page.Hash, bob.Cipher)
			if lerr != nil {
				t.Fatalf("%s locs/ sidecar for leaf %s: %v", branch, page.Hash[:8], lerr)
			}
			if len(locs) == 0 {
				t.Fatalf("%s locs/ sidecar for leaf %s is empty", branch, page.Hash[:8])
			}
		}
	}
	verifyAccelerators("main")
	verifyAccelerators("legacy")
}

// TestGitImportResolveLFSPointers verifies `--resolve-lfs` dereferences Git LFS
// pointer files from `.git/lfs/objects/` into native FastCDC chunks!
func TestGitImportResolveLFSPointers(t *testing.T) {
	ctx := context.Background()
	srcGit := t.TempDir()
	gitExec(t, srcGit, nil, "init", "-b", "main")

	realPayload := noiseBytes(777, 512<<10) // 512 KiB model weights
	sum := sha256.Sum256(realPayload)
	oid := hex.EncodeToString(sum[:])

	// Store real payload in .git/lfs/objects/<aa>/<bb>/<oid> and commit the LFS pointer!
	lfsObjPath := filepath.Join(srcGit, ".git", "lfs", "objects", oid[:2], oid[2:4], oid)
	if err := os.MkdirAll(filepath.Dir(lfsObjPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lfsObjPath, realPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(realPayload))
	writeTestFile(t, srcGit, "weights/model.bin", []byte(pointer), 0o644)
	gitExec(t, srcGit, nil, "add", "weights/model.bin")
	gitExec(t, srcGit, nil, "commit", "-m", "add lfs weights")

	furlDir := t.TempDir()
	r, err := repo.Init(furlDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	rep, err := Import(ctx, r, ImportOptions{
		GitDir:         srcGit,
		ResolveLFS:     true,
		SkipSubmodules: true,
		Materialize:    true,
	})
	if err != nil {
		t.Fatalf("Import --resolve-lfs: %v", err)
	}
	if rep.LFSResolved != 1 {
		t.Fatalf("LFSResolved = %d, want 1", rep.LFSResolved)
	}
	got, err := os.ReadFile(filepath.Join(furlDir, "weights", "model.bin"))
	if err != nil || !bytes.Equal(got, realPayload) {
		t.Fatalf("materialized LFS file mismatch (len=%d want=%d err=%v)", len(got), len(realPayload), err)
	}
}

// TestGitRealRepoSelfRoundTrip imports the real `furl` Git repository itself,
// runs `furl check --deep`, exports it back to a fresh Git repo, and verifies
// 100% commit-by-commit `^{tree}` Merkle hash equality across every real commit!
func TestGitRealRepoSelfRoundTrip(t *testing.T) {
	ctx := context.Background()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repoRoot, err := runGit(ctx, wd, "rev-parse", "--show-toplevel")
	if err != nil {
		t.Skip("not inside a git repo")
	}
	srcGit := strings.TrimSpace(string(repoRoot))

	furlDir := t.TempDir()
	r, err := repo.Init(furlDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Import current HEAD branch (fast, covers full real commit history of furl!).
	headBranchOut, err := runGit(ctx, srcGit, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		t.Skip("detached HEAD")
	}
	headBranch := strings.TrimSpace(string(headBranchOut))

	impRep, err := Import(ctx, r, ImportOptions{
		GitDir:         srcGit,
		Branches:       []string{headBranch},
		IncludeTags:    false,
		SkipSubmodules: true,
		Materialize:    false,
	})
	if err != nil {
		t.Fatalf("self-import furl repo: %v", err)
	}
	if impRep.CommitsImported < 10 {
		t.Fatalf("expected >= 10 real commits in furl repo, got %d", impRep.CommitsImported)
	}
	chk, err := r.Check(ctx, repo.CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("deep check on imported furl repo failed: %+v err=%v", chk, err)
	}

	dstGit := filepath.Join(t.TempDir(), "furl-exported")
	if _, err := Export(ctx, r, ExportOptions{
		OutDir:      dstGit,
		Branches:    []string{headBranch},
		IncludeTags: false,
		Bare:        true,
	}); err != nil {
		t.Fatalf("self-export furl repo: %v", err)
	}

	// Verify 100% commit-by-commit ^{tree} Merkle equality on the real furl history!
	srcTip := strings.TrimSpace(string(mustRunGit(t, srcGit, "rev-parse", "refs/heads/"+headBranch)))
	dstTip := strings.TrimSpace(string(mustRunGit(t, dstGit, "rev-parse", "refs/heads/"+headBranch)))
	srcCat, err := startGitCatFileBatch(ctx, srcGit)
	if err != nil {
		t.Fatal(err)
	}
	defer srcCat.Close()
	dstCat, err := startGitCatFileBatch(ctx, dstGit)
	if err != nil {
		t.Fatal(err)
	}
	defer dstCat.Close()

	checked := map[string]string{}
	var walk func(sSHA, dSHA string)
	walk = func(sSHA, dSHA string) {
		if prev, ok := checked[sSHA]; ok {
			if prev != dSHA {
				t.Fatalf("DAG mismatch at %s: %s != %s", sSHA, prev, dSHA)
			}
			return
		}
		_, sRaw, err := srcCat.Read(sSHA)
		if err != nil {
			t.Fatal(err)
		}
		_, dRaw, err := dstCat.Read(dSHA)
		if err != nil {
			t.Fatal(err)
		}
		sc, _ := parseGitCommit(sSHA, sRaw)
		dc, _ := parseGitCommit(dSHA, dRaw)
		if sc.Tree != dc.Tree {
			t.Fatalf("REAL REPO TREE MISMATCH at %s: %s != %s", sSHA, sc.Tree, dc.Tree)
		}
		if len(sc.Parents) != len(dc.Parents) {
			t.Fatalf("parent count mismatch at %s", sSHA)
		}
		checked[sSHA] = dSHA
		for i := range sc.Parents {
			walk(sc.Parents[i], dc.Parents[i])
		}
	}
	walk(srcTip, dstTip)
	t.Logf("REAL REPO ROUND-TRIP PROVEN: %d/%d commits of furl matched 100%% cryptographic ^{tree} Merkle hash (import=%v, blobs=%d chunked / %d reused)",
		len(checked), impRep.CommitsImported, impRep.Duration, impRep.BlobsChunked, impRep.BlobsReused)
}

func mustRunGit(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	out, err := runGit(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestGitCoexistenceHooksAndExclude verifies EnsureGitExclude, InstallHooks
// safety against clobbering user hooks, HookStatus, and RemoveHooks.
func TestGitCoexistenceHooksAndExclude(t *testing.T) {
	dir := t.TempDir()
	gitExec(t, dir, nil, "init", "-b", "main")

	added, err := EnsureGitExclude(dir)
	if err != nil || !added {
		t.Fatalf("EnsureGitExclude first call: added=%v err=%v", added, err)
	}
	addedAgain, err := EnsureGitExclude(dir)
	if err != nil || addedAgain {
		t.Fatalf("EnsureGitExclude idempotent call: added=%v err=%v", addedAgain, err)
	}

	// Existing custom non-executable (0644) user hook must NOT be overwritten without Force,
	// and when overwritten with Force it MUST become executable (0755)!
	customHook := filepath.Join(dir, ".git", "hooks", "post-commit")
	_ = os.WriteFile(customHook, []byte("#!/bin/sh\necho custom\n"), 0o644)
	if _, err := InstallHooks(dir, HookOptions{}); err == nil {
		t.Fatal("expected InstallHooks to refuse overwriting non-furl hook without Force")
	}

	// RemoveHooks must NOT remove non-furl user hook!
	removed, err := RemoveHooks(dir)
	if err != nil || len(removed) != 0 {
		t.Fatalf("RemoveHooks unexpectedly touched custom hook: removed=%v err=%v", removed, err)
	}

	// InstallHooks with Force + Push installs both hooks cleanly with 0755 permissions.
	installed, err := InstallHooks(dir, HookOptions{Push: true, Force: true})
	if err != nil || len(installed) != 2 {
		t.Fatalf("InstallHooks(Force, Push) = %v err=%v", installed, err)
	}
	if fi, err := os.Stat(customHook); err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("overwritten post-commit hook is not executable: mode=%v err=%v", fi.Mode(), err)
	}
	statuses, err := HookStatus(dir)
	if err != nil || len(statuses) != 2 || !statuses[0].Managed || !statuses[1].Managed {
		t.Fatalf("HookStatus = %+v err=%v", statuses, err)
	}
	removed, err = RemoveHooks(dir)
	if err != nil || len(removed) != 2 {
		t.Fatalf("RemoveHooks = %v err=%v", removed, err)
	}
}

// TestGitMasterOnlyAndSubmoduleRoundTrip verifies that importing a `master`-only
// Git repo prunes furl's empty placeholder `main` branch AND preserves `160000`
// gitlink submodules in commit metadata so round-trip `^{tree}` stays 100% exact.
func TestGitMasterOnlyAndSubmoduleRoundTrip(t *testing.T) {
	ctx := context.Background()
	subGit := t.TempDir()
	gitExec(t, subGit, nil, "init", "-b", "master")
	writeTestFile(t, subGit, "sub.txt", []byte("submodule\n"), 0o644)
	gitExec(t, subGit, nil, "add", "sub.txt")
	gitExec(t, subGit, nil, "commit", "-m", "sub init")
	subSHA := gitExec(t, subGit, nil, "rev-parse", "HEAD")

	srcGit := t.TempDir()
	gitExec(t, srcGit, nil, "init", "-b", "master")
	writeTestFile(t, srcGit, "root.txt", []byte("root\n"), 0o644)
	gitExec(t, srcGit, nil, "add", "root.txt")
	// Add a real 160000 gitlink entry directly into the index.
	gitExec(t, srcGit, nil, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",deps/sub")
	gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700002000 +0000", "GIT_COMMITTER_DATE=1700002000 +0000"}, "commit", "-m", "master with submodule")

	furlDir := t.TempDir()
	r, err := repo.Init(furlDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	impRep, err := Import(ctx, r, ImportOptions{
		GitDir:         srcGit,
		IncludeTags:    true,
		SkipSubmodules: true,
		Materialize:    true,
	})
	if err != nil {
		t.Fatalf("Import master+submodule: %v", err)
	}
	if impRep.SkippedSubmodules != 1 || impRep.DefaultBranch != "master" {
		t.Fatalf("unexpected import report: %+v", impRep)
	}

	dstGit := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(ctx, r, ExportOptions{OutDir: dstGit, IncludeTags: true, Bare: true}); err != nil {
		t.Fatalf("Export master+submodule: %v", err)
	}
	verified, err := VerifyRoundTrip(ctx, srcGit, dstGit)
	if err != nil || verified != 1 {
		t.Fatalf("VerifyRoundTrip master+submodule = %d err=%v", verified, err)
	}
}

// TestGitBridgeReviewRegressions covers:
//  1. Mid-import failure (missing LFS object) leaves zero dangling commits so
//     retrying with --incremental produces a clean repo passing `check --deep`.
//  2. Corrupt LFS object of matching byte length fails SHA-256 verification.
//  3. Incremental import on a cloned repo sees remote-backed commits via r.Content.
//  4. Export refuses to overwrite a non-empty destination directory.
//  5. InstallHooks(--push) fails atomically without writing post-commit if a
//     custom pre-push hook already exists.
func TestGitBridgeReviewRegressions(t *testing.T) {
	ctx := context.Background()

	// 1 & 2. Mid-import LFS failure + corrupt LFS SHA-256 rejection + clean --incremental retry.
	t.Run("mid_import_failure_and_lfs_sha256", func(t *testing.T) {
		srcGit := t.TempDir()
		gitExec(t, srcGit, nil, "init", "-b", "main")

		// Commit 1: normal file.
		writeTestFile(t, srcGit, "a.txt", []byte("commit-1\n"), 0o644)
		gitExec(t, srcGit, nil, "add", "a.txt")
		gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700003000 +0000", "GIT_COMMITTER_DATE=1700003000 +0000"}, "commit", "-m", "c1")

		// Commit 2: LFS pointer whose backing object is MISSING first, then CORRUPTED (same len!), then VALID.
		realPayload := []byte("EXACT-LFS-PAYLOAD-BYTES-1234567890")
		sum := sha256.Sum256(realPayload)
		oid := hex.EncodeToString(sum[:])
		pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(realPayload))
		writeTestFile(t, srcGit, "weights/w.bin", []byte(pointer), 0o644)
		gitExec(t, srcGit, nil, "add", "weights/w.bin")
		gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700003100 +0000", "GIT_COMMITTER_DATE=1700003100 +0000"}, "commit", "-m", "c2 lfs")

		furlDir := t.TempDir()
		r, err := repo.Init(furlDir, "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		// Attempt 1: missing LFS object -> Import MUST fail and write ZERO new commits!
		if _, err := Import(ctx, r, ImportOptions{GitDir: srcGit, ResolveLFS: true, SkipSubmodules: true}); err == nil {
			t.Fatal("expected Import with missing LFS object to fail")
		}

		// Attempt 2: place a SAME-LENGTH corrupted LFS file -> MUST fail SHA-256 check!
		lfsPath := filepath.Join(srcGit, ".git", "lfs", "objects", oid[:2], oid[2:4], oid)
		_ = os.MkdirAll(filepath.Dir(lfsPath), 0o755)
		corrupt := bytes.Repeat([]byte("X"), len(realPayload))
		_ = os.WriteFile(lfsPath, corrupt, 0o644)
		if _, err := Import(ctx, r, ImportOptions{GitDir: srcGit, ResolveLFS: true, Incremental: true, SkipSubmodules: true}); err == nil || !strings.Contains(err.Error(), "SHA-256") {
			t.Fatalf("expected SHA-256 mismatch error on corrupt LFS object, got %v", err)
		}

		// Attempt 3: place valid LFS object -> --incremental retry imports BOTH commits cleanly & passes check --deep!
		_ = os.WriteFile(lfsPath, realPayload, 0o644)
		rep, err := Import(ctx, r, ImportOptions{GitDir: srcGit, ResolveLFS: true, Incremental: true, SkipSubmodules: true, Materialize: true})
		if err != nil {
			t.Fatalf("retry Import after fixing LFS failed: %v", err)
		}
		if rep.CommitsImported != 2 || rep.CommitsSkipped != 0 {
			t.Fatalf("expected clean full import of 2 commits (no dangling c1 skipped), got %+v", rep)
		}
		chk, err := r.Check(ctx, repo.CheckOptions{Deep: true})
		if err != nil || !chk.OK {
			t.Fatalf("check --deep after recovered import failed: %+v err=%v", chk, err)
		}
		got, _ := os.ReadFile(filepath.Join(furlDir, "weights", "w.bin"))
		if !bytes.Equal(got, realPayload) {
			t.Fatalf("materialized weights/w.bin = %q, want %q", got, realPayload)
		}
	})

	// 3. Cloned repo sees remote-backed commits during --incremental import.
	t.Run("incremental_on_cloned_remote_repo", func(t *testing.T) {
		srcGit := t.TempDir()
		gitExec(t, srcGit, nil, "init", "-b", "main")
		writeTestFile(t, srcGit, "f.txt", []byte("one\n"), 0o644)
		gitExec(t, srcGit, nil, "add", "f.txt")
		gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700004000 +0000", "GIT_COMMITTER_DATE=1700004000 +0000"}, "commit", "-m", "g1")

		remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
		aliceDir := t.TempDir()
		alice, err := repo.Init(aliceDir, remoteURI, "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer alice.Close()
		if _, err := Import(ctx, alice, ImportOptions{GitDir: srcGit, SkipSubmodules: true}); err != nil {
			t.Fatal(err)
		}
		if err := alice.Push(ctx); err != nil {
			t.Fatal(err)
		}

		// Bob clones from remote (so g1's commit lives in remote, and we remove it from local-store to be certain).
		bobDir := t.TempDir()
		bob, err := repo.Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer bob.Close()
		_ = bob.Local.Delete(ctx, manifest.CommitKey(bob.Info.Head))

		// Add g2 to Git, run incremental import on Bob -> must skip g1 (found in remote via r.Content!) and import only g2!
		writeTestFile(t, srcGit, "f.txt", []byte("two\n"), 0o644)
		gitExec(t, srcGit, nil, "add", "f.txt")
		gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700004100 +0000", "GIT_COMMITTER_DATE=1700004100 +0000"}, "commit", "-m", "g2")

		rep, err := Import(ctx, bob, ImportOptions{GitDir: srcGit, Incremental: true, SkipSubmodules: true})
		if err != nil {
			t.Fatalf("cloned incremental Import: %v", err)
		}
		if rep.CommitsSkipped != 1 || rep.CommitsImported != 1 {
			t.Fatalf("expected skipped=1 imported=1 on cloned repo, got %+v", rep)
		}

		// Ephemeral mirror runner simulation: brand-new `repo.Init` pointing at the
		// already-populated remote (no clone, empty local-store) must STILL discover
		// remote commits g1+g2, import ONLY g3, reuse unchanged chunks, and push cleanly!
		writeTestFile(t, srcGit, "keep.txt", []byte("unchanged content across pushes\n"), 0o644)
		gitExec(t, srcGit, nil, "add", "keep.txt")
		gitExec(t, srcGit, []string{"GIT_AUTHOR_DATE=1700004200 +0000", "GIT_COMMITTER_DATE=1700004200 +0000"}, "commit", "-m", "g3")
		if err := bob.Push(ctx); err != nil {
			t.Fatalf("bob push g2: %v", err)
		}

		runnerDir := t.TempDir()
		runnerRepo, err := repo.Init(runnerDir, remoteURI, "", false)
		if err != nil {
			t.Fatalf("runner Init: %v", err)
		}
		defer runnerRepo.Close()

		repRunner, err := Import(ctx, runnerRepo, ImportOptions{
			GitDir:         srcGit,
			Branches:       []string{"main"},
			Incremental:    true,
			SkipSubmodules: true,
			Materialize:    false,
		})
		if err != nil {
			t.Fatalf("ephemeral runner incremental Import: %v", err)
		}
		if repRunner.CommitsSkipped != 2 || repRunner.CommitsImported != 1 {
			t.Fatalf("expected skipped=2 imported=1 on ephemeral runner, got %+v", repRunner)
		}
		if err := runnerRepo.Push(ctx); err != nil {
			t.Fatalf("ephemeral runner Push after incremental Import: %v", err)
		}
		if chk, err := runnerRepo.Check(ctx, repo.CheckOptions{Deep: true}); err != nil || !chk.OK {
			t.Fatalf("ephemeral runner deep Check = (%+v, %v)", chk, err)
		}
	})

	// 4. Export refuses non-empty destination directory.
	t.Run("export_refuses_non_empty_dir", func(t *testing.T) {
		furlDir := t.TempDir()
		r, err := repo.Init(furlDir, "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		writeTestFile(t, furlDir, "x.txt", []byte("x\n"), 0o644)
		if _, err := r.Commit(ctx, "c1", nil, false); err != nil {
			t.Fatal(err)
		}
		nonEmpty := t.TempDir()
		writeTestFile(t, nonEmpty, "existing.txt", []byte("keep\n"), 0o644)
		if _, err := Export(ctx, r, ExportOptions{OutDir: nonEmpty}); err == nil || !strings.Contains(err.Error(), "not empty") {
			t.Fatalf("expected non-empty error on Export, got %v", err)
		}
	})

	// 5. InstallHooks(--push) fails atomically without writing post-commit if custom pre-push exists.
	t.Run("install_hooks_atomic_precheck", func(t *testing.T) {
		dir := t.TempDir()
		gitExec(t, dir, nil, "init", "-b", "main")
		prePush := filepath.Join(dir, ".git", "hooks", "pre-push")
		postCommit := filepath.Join(dir, ".git", "hooks", "post-commit")
		_ = os.WriteFile(prePush, []byte("#!/bin/sh\necho custom-pre-push\n"), 0o755)
		if _, err := InstallHooks(dir, HookOptions{Push: true}); err == nil {
			t.Fatal("expected InstallHooks(Push: true) to fail on custom pre-push hook")
		}
		if _, err := os.Stat(postCommit); !os.IsNotExist(err) {
			t.Fatalf("InstallHooks partially wrote post-commit before failing on pre-push: err=%v", err)
		}
	})
}

func TestGitImportBareSingleBranchAndTreeDiffEdgeCases(t *testing.T) {
	ctx := context.Background()
	srcGit := t.TempDir()
	gitExec(t, srcGit, nil, "init", "-b", "main")
	gitExec(t, srcGit, nil, "config", "user.name", "Alice")
	gitExec(t, srcGit, nil, "config", "user.email", "alice@example.com")

	envAt := func(ts int) []string {
		s := fmt.Sprintf("%d +0000", ts)
		return []string{"GIT_AUTHOR_DATE=" + s, "GIT_COMMITTER_DATE=" + s}
	}

	// Commit 1: nested tree + regular file "swap" + script.sh (0644)
	writeTestFile(t, srcGit, "a/b/c.txt", []byte("alpha\n"), 0o644)
	writeTestFile(t, srcGit, "swap", []byte("i am a file\n"), 0o644)
	writeTestFile(t, srcGit, "script.sh", []byte("#!/bin/sh\necho hi\n"), 0o644)
	gitExec(t, srcGit, nil, "add", ".")
	gitExec(t, srcGit, envAt(1700010000), "commit", "-m", "c1: initial")
	gitExec(t, srcGit, nil, "tag", "v1.0.0")

	// Unrelated branch `other` that should NOT be cloned by --single-branch --branch main.
	gitExec(t, srcGit, nil, "checkout", "-b", "other")
	writeTestFile(t, srcGit, "other-only.txt", []byte("only on other\n"), 0o644)
	gitExec(t, srcGit, nil, "add", ".")
	gitExec(t, srcGit, envAt(1700010050), "commit", "-m", "other branch commit")
	gitExec(t, srcGit, nil, "tag", "other-tag")
	gitExec(t, srcGit, nil, "checkout", "main")

	// Commit 2: file -> directory swap ("swap" -> "swap/nested.txt"), mode flip 0644 -> 0755
	if err := os.Remove(filepath.Join(srcGit, "swap")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, srcGit, "swap/nested.txt", []byte("now a dir\n"), 0o644)
	if err := os.Chmod(filepath.Join(srcGit, "script.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitExec(t, srcGit, nil, "add", "-A")
	gitExec(t, srcGit, envAt(1700010100), "commit", "-m", "c2: file->dir + chmod +x")

	// Commit 3: empty commit (reuses exact tree OID via treeCache)
	gitExec(t, srcGit, envAt(1700010200), "commit", "--allow-empty", "-m", "c3: empty tree reuse")

	// Commit 4: directory -> symlink swap ("swap/nested.txt" -> symlink "swap")
	if err := os.RemoveAll(filepath.Join(srcGit, "swap")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/b/c.txt", filepath.Join(srcGit, "swap")); err != nil {
		t.Fatal(err)
	}
	gitExec(t, srcGit, nil, "add", "-A")
	gitExec(t, srcGit, envAt(1700010300), "commit", "-m", "c4: dir->symlink")

	// Commit 5: symlink -> regular file + delete nested dir a/b
	if err := os.Remove(filepath.Join(srcGit, "swap")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, srcGit, "swap", []byte("back to file\n"), 0o644)
	if err := os.RemoveAll(filepath.Join(srcGit, "a")); err != nil {
		t.Fatal(err)
	}
	gitExec(t, srcGit, nil, "add", "-A")
	gitExec(t, srcGit, envAt(1700010400), "commit", "-m", "c5: symlink->file + rm tree")
	gitExec(t, srcGit, envAt(1700010400), "tag", "-a", "v2.0.0", "-m", "release 2")

	// Clone using the exact single-branch bare command used in furl-mirror.yml
	// (via file:// so Git exercises real transport tag-following instead of local
	// hardlink copy-all-refs mode).
	bareGit := filepath.Join(t.TempDir(), "mirror.git")
	gitExec(t, "", nil, "clone", "--bare", "--single-branch", "--branch", "main", "file://"+srcGit, bareGit)

	furlDir := t.TempDir()
	remoteDir := t.TempDir()
	r, err := repo.Init(furlDir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	var seenPhases []string
	var lastCommitsDone int
	rep, err := Import(ctx, r, ImportOptions{
		GitDir:         bareGit,
		Branches:       []string{"main"},
		IncludeTags:    true,
		Incremental:    true,
		SkipSubmodules: true,
		Materialize:    false,
		Progress: func(p ImportProgress) {
			if len(seenPhases) == 0 || seenPhases[len(seenPhases)-1] != p.Phase {
				seenPhases = append(seenPhases, p.Phase)
			}
			if p.Phase == "commits" {
				if p.Done < lastCommitsDone {
					t.Errorf("non-monotonic commit progress: %d < %d", p.Done, lastCommitsDone)
				}
				lastCommitsDone = p.Done
			}
		},
	})
	if err != nil {
		t.Fatalf("bare Import: %v", err)
	}
	if rep.CommitsImported != 5 {
		t.Fatalf("CommitsImported=%d, want 5", rep.CommitsImported)
	}
	if _, hasOther := rep.Branches["other"]; hasOther {
		t.Fatalf("single-branch bare clone unexpectedly imported branch 'other': %+v", rep.Branches)
	}
	if _, ok := rep.Tags["v1.0.0"]; !ok {
		t.Fatalf("missing reachable lightweight tag v1.0.0: %+v", rep.Tags)
	}
	if _, ok := rep.Tags["v2.0.0"]; !ok {
		t.Fatalf("missing reachable annotated tag v2.0.0: %+v", rep.Tags)
	}
	if _, hasOtherTag := rep.Tags["other-tag"]; hasOtherTag {
		t.Fatalf("unexpectedly imported unreachable tag other-tag: %+v", rep.Tags)
	}
	if strings.Join(seenPhases, ",") != "commits,packs,commit-records" {
		t.Fatalf("progress phases = %v, want [commits packs commit-records]", seenPhases)
	}

	// Export back to Git and prove 100% cryptographic ^{tree} Merkle equality on every commit!
	expGit := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(ctx, r, ExportOptions{OutDir: expGit, IncludeTags: true}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	srcTrees := strings.Fields(gitExec(t, srcGit, nil, "rev-list", "--reverse", "--format=%T", "refs/heads/main"))
	expTrees := strings.Fields(gitExec(t, expGit, nil, "rev-list", "--reverse", "--format=%T", "refs/heads/main"))
	// rev-list --format=%T prints "commit <sha>\n<tree>\n", extract every 3rd token (tree OID).
	extractTrees := func(toks []string) []string {
		var out []string
		for i := 0; i+2 < len(toks); i += 3 {
			out = append(out, toks[i+2])
		}
		return out
	}
	wantTrees := extractTrees(srcTrees)
	gotTrees := extractTrees(expTrees)
	if len(wantTrees) != 5 || len(gotTrees) != 5 {
		t.Fatalf("tree count mismatch: want=%d got=%d", len(wantTrees), len(gotTrees))
	}
	for i := range wantTrees {
		if wantTrees[i] != gotTrees[i] {
			t.Fatalf("commit %d tree mismatch after diffGitTrees round-trip: want %s got %s", i+1, wantTrees[i], gotTrees[i])
		}
	}
}
