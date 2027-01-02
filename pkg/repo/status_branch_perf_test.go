package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/pkg/view"
)

func TestBranchesSkipDirtyAndSharedStores(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "a.txt", []byte("a\n"))
	mustCommit(t, r, "base")
	forkDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, "a.txt", []byte("dirty\n"))

	branches, err := r.Branches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundDirty := false
	for _, b := range branches {
		if b.Name == "exp" {
			foundDirty = b.Dirty
		}
	}
	if !foundDirty {
		t.Fatalf("Branches did not report exp dirty: %+v", branches)
	}
	fast, err := r.BranchesWithOptions(ctx, BranchListOptions{SkipDirty: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range fast {
		if b.Name == "exp" && b.Dirty {
			t.Fatalf("SkipDirty branch still reported dirty: %+v", b)
		}
	}
}

func TestStatusPathPrunesUnrelatedDirectories(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "top.txt", []byte("top\n"))
	writeFile(t, dir, "sub/a.txt", []byte("a\n"))
	writeFile(t, dir, "sub/deep/b.txt", []byte("b\n"))
	writeFile(t, dir, "blocked/x.txt", []byte("x\n"))
	mustCommit(t, r, "base")
	writeFile(t, dir, "top.txt", []byte("changed\n"))
	writeFile(t, dir, "sub/a.txt", []byte("changed\n"))
	writeFile(t, dir, "sub/deep/b.txt", []byte("changed\n"))

	blocked := filepath.Join(dir, "blocked")
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })

	for _, filter := range [][]string{{"sub"}, {"sub/"}, {"sub/**/*.txt"}} {
		st, err := r.StatusPaths(ctx, filter)
		if err != nil {
			t.Fatalf("StatusPaths(%v) should not descend into blocked sibling: %v", filter, err)
		}
		if len(st.Changes) != 2 ||
			st.Changes[0].Path != "sub/a.txt" || st.Changes[0].Status != StatusModified ||
			st.Changes[1].Path != "sub/deep/b.txt" || st.Changes[1].Status != StatusModified {
			t.Fatalf("StatusPaths(%v) changes = %+v", filter, st.Changes)
		}
	}

	if err := os.Chmod(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	// A leading-wildcard pattern cannot derive a static directory prefix, so
	// the walk stays conservative; matching must still be exact.
	st, err := r.StatusPaths(ctx, []string{"*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != "top.txt" || st.Changes[0].Status != StatusModified {
		t.Fatalf("StatusPaths(*.txt) changes = %+v", st.Changes)
	}
	st, err = r.StatusPaths(ctx, []string{"**/*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 3 ||
		st.Changes[0].Path != "sub/a.txt" ||
		st.Changes[1].Path != "sub/deep/b.txt" ||
		st.Changes[2].Path != "top.txt" {
		t.Fatalf("StatusPaths(**/*.txt) changes = %+v", st.Changes)
	}
}
