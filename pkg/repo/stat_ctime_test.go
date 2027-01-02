package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
)

func TestStatCacheDetectsContentChangeWithRestoredMtime(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("aaaa\n"))
	mustCommit(t, r, "base")
	if _, err := r.Status(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.DB.GetStat(r.checkoutID(), "a.txt"); err != nil || !ok {
		t.Fatalf("stat row not cached: ok=%v err=%v", ok, err)
	}
	p := filepath.Join(dir, "a.txt")
	before, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.FileChangeTimeNS(before) == 0 {
		t.Skip("ctime unavailable on this platform")
	}

	// Rewrite the same number of bytes and restore the exact old mtime/atime.
	if err := os.WriteFile(p, []byte("bbbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(p)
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
	if len(st.Changes) != 1 || st.Changes[0].Path != "a.txt" || st.Changes[0].Status != StatusModified {
		t.Fatalf("status after restored mtime = %+v", st.Changes)
	}
}
