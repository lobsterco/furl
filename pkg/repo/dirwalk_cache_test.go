package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
)

func TestDirWalkCacheInvalidatesFilelessDirectoryChanges(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a/b/c/tracked.txt", []byte("tracked\n"))
	mustCommit(t, r, "base")
	st, err := r.Status(ctx)
	if err != nil || len(st.Changes) != 0 {
		t.Fatalf("clean status = %+v err=%v", st, err)
	}
	// Warm the directory-walk cache once.
	if _, err := r.Status(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.RepoRoot, ".furl", "state", "dirwalk.bin")); err != nil {
		t.Fatalf("dirwalk cache not written: %v", err)
	}

	// Adding a file to the previously fileless a/b directory changes its mtime
	// and must invalidate the cached listing.
	writeFile(t, dir, "a/b/new.txt", []byte("untracked\n"))
	st, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != "a/b/new.txt" || st.Changes[0].Status != StatusAdded {
		t.Fatalf("status after adding file in cached dir = %+v", st.Changes)
	}

	if err := os.Remove(filepath.Join(dir, "a/b/new.txt")); err != nil {
		t.Fatal(err)
	}
	st, err = r.Status(ctx)
	if err != nil || len(st.Changes) != 0 {
		t.Fatalf("status after removing untracked file = %+v err=%v", st.Changes, err)
	}
}

func TestDirWalkCacheInvalidatesOnCtimeMismatch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a/b/c/tracked.txt", []byte("tracked\n"))
	mustCommit(t, r, "base")
	if _, err := r.Status(ctx); err != nil {
		t.Fatal(err)
	}
	// Poison the cached listing for a/b while leaving mtime/size/inode intact,
	// and change only ctime. A scan must distrust the entry and re-read a/b.
	cache, err := r.DB.LoadDirWalk()
	if err != nil {
		t.Fatal(err)
	}
	abAbs := filepath.Join(dir, "a", "b")
	entry, ok := cache[abAbs]
	if !ok {
		t.Fatalf("dirwalk cache missing %s", abAbs)
	}
	entry.Names = nil
	entry.CtimeNS--
	cache[abAbs] = entry
	if err := r.DB.SaveDirWalk(cache); err != nil {
		t.Fatal(err)
	}

	st, err := r.Status(ctx)
	if err != nil || len(st.Changes) != 0 {
		t.Fatalf("status with poisoned ctime = %+v err=%v", st.Changes, err)
	}
}

func TestDirWalkCachePrunesDeletedDirectories(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a/b/c/tracked.txt", []byte("tracked\n"))
	mustCommit(t, r, "base")
	if _, err := r.Status(ctx); err != nil {
		t.Fatal(err)
	}
	abAbs := filepath.Join(dir, "a", "b")
	cache, err := r.DB.LoadDirWalk()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache[abAbs]; !ok {
		t.Fatalf("dirwalk cache missing %s", abAbs)
	}

	if err := os.RemoveAll(abAbs); err != nil {
		t.Fatal(err)
	}
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != "a/b/c/tracked.txt" || st.Changes[0].Status != StatusDeleted {
		t.Fatalf("status after deleting cached dir = %+v", st.Changes)
	}
	cache, err = r.DB.LoadDirWalk()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache[abAbs]; ok {
		t.Fatalf("stale dirwalk entry retained for deleted %s", abAbs)
	}
}

func TestDirWalkCacheDetectsRestoredMtime(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a/b/c/tracked.txt", []byte("tracked\n"))
	mustCommit(t, r, "base")
	if _, err := r.Status(ctx); err != nil {
		t.Fatal(err)
	}
	abAbs := filepath.Join(dir, "a", "b")
	before, err := os.Lstat(abAbs)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.FileChangeTimeNS(before) == 0 {
		t.Skip("ctime unavailable on this platform")
	}

	writeFile(t, dir, "a/b/new.txt", []byte("untracked\n"))
	if err := os.Chtimes(abAbs, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(abAbs)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.FileChangeTimeNS(after) == workspace.FileChangeTimeNS(before) {
		t.Skip("filesystem ctime resolution too coarse for this test")
	}

	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != "a/b/new.txt" || st.Changes[0].Status != StatusAdded {
		t.Fatalf("status after restored dir mtime = %+v", st.Changes)
	}
}
