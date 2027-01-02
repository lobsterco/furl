package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/view"
)

func TestPendingMergeConflictStampAvoidsColdHashAndDetectsRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "shared.py", []byte("base\n"))
	mustCommit(t, r, "base")

	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "shared.py", []byte("theirs\n"))
	mustCommit(t, exp, "theirs")

	writeFile(t, dir, "shared.py", []byte("ours\n"))
	mustCommit(t, r, "ours")

	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Pending || r.Info.PendingMerge == nil || len(r.Info.PendingMerge.Conflicts) != 1 {
		t.Fatalf("expected pending conflict: rep=%+v pm=%+v", rep, r.Info.PendingMerge)
	}
	abs := filepath.Join(dir, "shared.py")
	fi, err := os.Lstat(abs)
	if err != nil {
		t.Fatal(err)
	}
	stamp := &r.Info.PendingMerge.Conflicts[0]
	if !conflictStampMatches(stamp, fi) {
		t.Fatalf("conflict stamp %+v does not match disk", *stamp)
	}

	// A cold stat cache must still report the untouched conflict via the stamp.
	if err := r.DB.ClearStats(r.checkoutID()); err != nil {
		t.Fatal(err)
	}
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Merge == nil || st.Merge.Conflicts[0].Edited {
		t.Fatalf("cold status reported edited conflict: %+v", st.Merge)
	}

	if workspace.FileChangeTimeNS(fi) == 0 {
		t.Skip("ctime unavailable on this platform")
	}
	// Rewrite same-size bytes and restore mtime: ctime still changes, so the
	// stamp misses and status falls back to hashing and detects the edit.
	if err := os.WriteFile(abs, []byte("evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(abs, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(abs)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.FileChangeTimeNS(after) == workspace.FileChangeTimeNS(fi) {
		t.Skip("filesystem ctime resolution too coarse for this test")
	}
	st, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Merge == nil || !st.Merge.Conflicts[0].Edited {
		t.Fatalf("restored-mtime edit not detected via conflict stamp: %+v", st.Merge)
	}
}
