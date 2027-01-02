package repo

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

type closerStore struct {
	store.Store
	closed int
}

func (c *closerStore) Close() error {
	c.closed++
	return nil
}

func TestRepoCloseClosesRemoteAndCachedClosers(t *testing.T) {
	def := &closerStore{}
	alt := &closerStore{}
	wrapped := &closerStore{}
	r := &Repo{
		Remote:  def,
		remotes: map[string]store.Store{"origin": def, "backup": alt, "wrapped": store.WithRetry(wrapped, store.DefaultRetryPolicy())},
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if def.closed != 1 {
		t.Fatalf("default remote closed %d times, want 1", def.closed)
	}
	if alt.closed != 1 {
		t.Fatalf("cached remote closed %d times, want 1", alt.closed)
	}
	if wrapped.closed != 1 {
		t.Fatalf("retry-wrapped remote closed %d times, want 1", wrapped.closed)
	}
}

func TestLocalFurlIgnoreNotTrackedAndAppliesToForks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Personal local-only ignore file under .furl/ignore.
	writeFile(t, dir, ".furl/ignore", []byte("scratch*\n*.personal\n"))
	writeFile(t, dir, "src/app.py", []byte("ok\n"))
	writeFile(t, dir, "scratch_notes.md", []byte("private\n"))
	writeFile(t, dir, "todo.personal", []byte("private\n"))

	mustCommit(t, r, "base")
	entries, err := r.Tree(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Path == ".furl/ignore" || e.Path == "scratch_notes.md" || e.Path == "todo.personal" {
			t.Fatalf("local-only ignore leaked path %q into commit", e.Path)
		}
	}

	// Forked checkouts must also respect <repoRoot>/.furl/ignore.
	forkDir, err := r.NewWorktree(ctx, "exp-1", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fork.Close()

	writeFile(t, forkDir, "scratch_exp.py", []byte("ignored\n"))
	st, err := fork.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 0 {
		t.Fatalf("fork did not respect .furl/ignore: %+v", st.Changes)
	}
}

func TestSelectiveCommitPaths(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.py", []byte("a-v1\n"))
	writeFile(t, dir, "b.py", []byte("b-v1\n"))
	writeFile(t, dir, "c.py", []byte("c-v1\n"))
	mustCommit(t, r, "base")

	// Modify a & b, delete c, add d & scratch.
	writeFile(t, dir, "a.py", []byte("a-v2\n"))
	writeFile(t, dir, "b.py", []byte("b-v2\n"))
	if err := os.Remove(filepath.Join(dir, "c.py")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "d.py", []byte("d-v1\n"))
	writeFile(t, dir, "scratch.py", []byte("keep-uncommitted\n"))

	// Commit ONLY a.py and d.py.
	if _, err := r.CommitPaths(ctx, "just a and d", nil, false, []string{"a.py", "d.py"}); err != nil {
		t.Fatalf("selective commit: %v", err)
	}

	// Status must still show b.py modified, c.py deleted, scratch.py added!
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotChanges := map[string]string{}
	for _, c := range st.Changes {
		gotChanges[c.Path] = c.Status
	}
	wantChanges := map[string]string{
		"b.py":       StatusModified,
		"c.py":       StatusDeleted,
		"scratch.py": StatusAdded,
	}
	if len(gotChanges) != len(wantChanges) {
		t.Fatalf("remaining status = %v, want %v", gotChanges, wantChanges)
	}
	for k, v := range wantChanges {
		if gotChanges[k] != v {
			t.Fatalf("remaining status[%s] = %q, want %q", k, gotChanges[k], v)
		}
	}

	// Commit manifest must contain a.py (v2), b.py (v1), c.py (v1), d.py — NOT scratch.py.
	entries, err := r.Tree(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Path] = true
	}
	if !seen["a.py"] || !seen["b.py"] || !seen["c.py"] || !seen["d.py"] || seen["scratch.py"] {
		t.Fatalf("unexpected selective commit tree: %v", seen)
	}
}

func TestCheckDetectsCorruptPack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "data.bin", bytes.Repeat([]byte("healthy-bytes-"), 2000))
	mustCommit(t, r, "healthy")

	okRep, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil {
		t.Fatal(err)
	}
	if !okRep.OK || okRep.Chunks == 0 {
		t.Fatalf("expected clean check, got %+v", okRep)
	}

	// Flip 1 bit in the pack payload and verify `check --deep` catches it.
	packDir := filepath.Join(workspace.LocalStoreDir(dir), "chunks", "packs")
	entries, err := os.ReadDir(packDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected pack file: %v", err)
	}
	packPath := filepath.Join(packDir, entries[0].Name())
	raw, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatal(err)
	}
	raw[14] ^= 0xff
	if err := os.WriteFile(packPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	badRep, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil {
		t.Fatal(err)
	}
	if badRep.OK || len(badRep.Errors) == 0 || !strings.Contains(badRep.Errors[0], "corrupt") {
		t.Fatalf("expected check --deep to detect corrupted pack, got %+v", badRep)
	}
}

func TestCleanGraceWindowAbandonedBranchAndCache(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "keep.txt", []byte("live on main\n"))
	mustCommit(t, r, "main")

	// Create an abandoned branch with a unique 200 KiB blob, then delete it.
	forkDir, err := r.NewWorktree(ctx, "abandoned", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, "orphan.bin", bytes.Repeat([]byte("ORPHAN-"), 30000))
	mustCommit(t, fork, "abandoned experiment")
	_ = fork.Close()

	if _, err := r.Drop(ctx, "abandoned", true, false); err != nil {
		t.Fatalf("drop abandoned: %v", err)
	}

	// Default 24h grace window must protect recently written unreachable objects!
	graceRep, err := r.Clean(ctx, CleanOptions{OlderThan: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if graceRep.DeletedObjects != 0 || graceRep.SkippedGrace == 0 {
		t.Fatalf("grace window should skip fresh unreachable objects: %+v", graceRep)
	}

	// Dry-run with OlderThan=0 reports candidates without deleting them.
	dryRep, err := r.Clean(ctx, CleanOptions{OlderThan: 0, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dryRep.DeletedObjects == 0 || dryRep.FreedBytes == 0 {
		t.Fatalf("expected dry-run candidates for abandoned branch: %+v", dryRep)
	}

	// Real clean deletes abandoned commit, manifest, pack, and index.
	cleanRep, err := r.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatal(err)
	}
	if cleanRep.DeletedObjects != dryRep.DeletedObjects {
		t.Fatalf("deleted %d != dry-run %d", cleanRep.DeletedObjects, dryRep.DeletedObjects)
	}

	// Live main branch must remain 100% intact under deep check!
	chk, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("check --deep failed after clean: rep=%+v err=%v", chk, err)
	}

	// Cache clean clears .furl/cache/ cleanly.
	if err := r.Cache.Put("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", []byte("cached-chunk")); err != nil {
		t.Fatal(err)
	}
	cacheRep, err := r.Clean(ctx, CleanOptions{Cache: true})
	if err != nil {
		t.Fatal(err)
	}
	if cacheRep.DeletedObjects == 0 || cacheRep.FreedBytes == 0 {
		t.Fatalf("expected cache clean to free bytes: %+v", cacheRep)
	}
	if total, err := r.Cache.Total(); err != nil || total != 0 {
		t.Fatalf("cache total after clean = %d err=%v", total, err)
	}
}

func TestCleanLocalClonedRepoWithRemoteAncestry(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir

	srcDir := t.TempDir()
	src, err := Init(srcDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	writeFile(t, srcDir, "base.txt", []byte("base\n"))
	mustCommit(t, src, "base")
	writeFile(t, srcDir, "base.txt", []byte("base v2\n"))
	mustCommit(t, src, "base v2")
	if err := src.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	cloneDir := t.TempDir()
	clone, err := Clone(ctx, remoteURI, cloneDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	defer clone.Close()

	// Add a local commit whose ancestry extends through cloned remote commits.
	writeFile(t, cloneDir, "local.txt", []byte("local change\n"))
	mustCommit(t, clone, "local change")

	// Local GC with a reachable remote walks remote-only parents via Content.
	rep, err := clone.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatalf("local clean on clone: %v", err)
	}
	if rep.DeletedObjects != 0 {
		t.Fatalf("clean deleted live objects: %+v", rep)
	}
	if got, err := os.ReadFile(filepath.Join(cloneDir, "local.txt")); err != nil || string(got) != "local change\n" {
		t.Fatalf("local file after clean = %q err=%v", got, err)
	}
	if _, err := clone.Tree(ctx, "", ""); err != nil {
		t.Fatalf("local tree after clean: %v", err)
	}

	// Even when the remote is removed, local GC stops gracefully at missing
	// remote ancestors instead of aborting or deleting live local objects.
	if err := os.RemoveAll(remoteDir); err != nil {
		t.Fatal(err)
	}
	rep, err = clone.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatalf("local clean with missing remote parent: %v", err)
	}
	if rep.DeletedObjects != 0 {
		t.Fatalf("clean deleted live objects with missing remote parent: %+v", rep)
	}
	if _, err := clone.Tree(ctx, "", ""); err != nil {
		t.Fatalf("local tree after second clean: %v", err)
	}
}

func TestCleanLocalProtectsInProgressMerge(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "main.txt", []byte("main\n"))
	mustCommit(t, r, "main")

	forkDir, err := r.NewWorktree(ctx, "merge-source", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, "merged.txt", bytes.Repeat([]byte("MERGE-"), 5000))
	mergeCommit := mustCommit(t, fork, "merge source")
	_ = fork.Close()
	if _, err := r.Drop(ctx, "merge-source", true, false); err != nil {
		t.Fatalf("drop merge-source: %v", err)
	}

	r.Info.PendingMerge = &workspace.PendingMerge{Ref: "merge-source", Commit: mergeCommit}
	rep, err := r.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatal(err)
	}
	// With the merge commit protected, none of its objects may be deleted.
	if rep.DeletedObjects != 0 {
		t.Fatalf("clean deleted objects referenced by in-progress merge: %+v", rep)
	}

	// Legacy pending merge links are protected the same way.
	r.Info.PendingMerge = nil
	r.Info.Merging = []workspace.MergeRef{{Ref: "merge-source", Commit: mergeCommit}}
	rep, err = r.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatal(err)
	}
	if rep.DeletedObjects != 0 {
		t.Fatalf("clean deleted objects referenced by legacy pending merge: %+v", rep)
	}

	// Once the merge is no longer pending, the same objects become collectable.
	r.Info.Merging = nil
	rep, err = r.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatal(err)
	}
	if rep.DeletedObjects == 0 {
		t.Fatalf("expected orphaned merge objects to be collectable after clearing merges: %+v", rep)
	}
	chk, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("check --deep after clean: rep=%+v err=%v", chk, err)
	}
}

func TestRemoteCheckAndClean(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	dir := t.TempDir()
	r, err := Init(dir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.py", []byte("main\n"))
	mustCommit(t, r, "main")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Push an extra branch, then delete its remote ref so its objects become orphaned.
	forkDir, err := r.NewWorktree(ctx, "throwaway", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, "junk.bin", bytes.Repeat([]byte("JUNK"), 10000))
	mustCommit(t, fork, "throwaway")
	if err := fork.Push(ctx); err != nil {
		t.Fatal(err)
	}
	_ = fork.Close()
	if err := raw.Delete(ctx, "refs/branches/throwaway"); err != nil {
		t.Fatal(err)
	}

	// Remote clean with OlderThan=0 reclaims throwaway objects on RustFS/GCS.
	cleanRep, err := r.Clean(ctx, CleanOptions{Remote: true, OlderThan: 0})
	if err != nil {
		t.Fatal(err)
	}
	if cleanRep.DeletedObjects == 0 {
		t.Fatalf("expected remote clean to remove throwaway objects: %+v", cleanRep)
	}

	// Remote deep check must pass cleanly on remaining main branch.
	chk, err := r.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("remote deep check failed after clean: rep=%+v err=%v", chk, err)
	}
}
