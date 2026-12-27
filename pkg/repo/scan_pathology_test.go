package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/pkg/view"
)

func statusChanges(res *StatusResult) map[string]string {
	out := make(map[string]string, len(res.Changes))
	for _, ch := range res.Changes {
		out[filepath.ToSlash(ch.Path)] = ch.Status
	}
	return out
}

func TestScanMatrixPathologicalShapes(t *testing.T) {
	ctx := context.Background()
	for _, shape := range []string{"balanced", "wide", "deep", "skewed", "unicode"} {
		shape := shape
		t.Run(shape, func(t *testing.T) {
			f := buildScanMatrixFixture(t, shape, 80, 10)

			res, err := f.r.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Changes) != 0 {
				t.Fatalf("clean status changes = %+v", res.Changes)
			}
			// Cold stat cache must produce the same clean status and leave the
			// cache usable for the next scan.
			f.clearStatCache(t)
			res, err = f.r.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Changes) != 0 {
				t.Fatalf("cold status changes = %+v", res.Changes)
			}

			// Path-scoped status: narrow scope sees the src edit, wide scope
			// does not.
			edited := filepath.ToSlash(f.srcFiles[0])
			writeScanMatrixFile(t, f.dir, edited, []byte("edited src\n"))
			narrow, err := f.r.StatusPaths(ctx, []string{"src"})
			if err != nil {
				t.Fatal(err)
			}
			if got := statusChanges(narrow); len(got) != 1 || got[edited] != StatusModified {
				t.Fatalf("narrow status = %+v, want modified %s", got, edited)
			}
			wide, err := f.r.StatusPaths(ctx, []string{"data"})
			if err != nil {
				t.Fatal(err)
			}
			if len(wide.Changes) != 0 {
				t.Fatalf("wide status = %+v, want clean", wide.Changes)
			}

			// Deletion of a data file and addition of a new path.
			deleted := filepath.ToSlash(f.dataFiles[0])
			if err := os.Remove(filepath.Join(f.dir, filepath.FromSlash(deleted))); err != nil {
				t.Fatal(err)
			}
			added := filepath.ToSlash(filepath.Join("src", "new-file.txt"))
			writeScanMatrixFile(t, f.dir, added, []byte("new file\n"))

			res, err = f.r.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got := statusChanges(res)
			if got[edited] != StatusModified || got[deleted] != StatusDeleted || got[added] != StatusAdded || len(got) != 3 {
				t.Fatalf("status = %+v, want modified=%s deleted=%s added=%s", got, edited, deleted, added)
			}

			// Sparse worktree must remain clean while the primary checkout is
			// dirty.
			sres, err := f.sr.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(sres.Changes) != 0 {
				t.Fatalf("sparse status changes = %+v", sres.Changes)
			}

			if _, err := f.r.Commit(ctx, "dirty changes", nil, false); err != nil {
				t.Fatal(err)
			}
			res, err = f.r.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Changes) != 0 {
				t.Fatalf("status after commit = %+v", res.Changes)
			}
			f.clearStatCache(t)
			res, err = f.r.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Changes) != 0 {
				t.Fatalf("cold status after commit = %+v", res.Changes)
			}
		})
	}
}

func TestScanMatrixUnicodeMaterializesInWorktree(t *testing.T) {
	ctx := context.Background()
	f := buildScanMatrixFixture(t, "unicode", 40, 8)
	wtDir, err := f.r.NewWorktree(ctx, "unicode-full", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	wr, err := Open(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	defer wr.Close()
	if _, err := wr.Status(ctx); err != nil {
		t.Fatal(err)
	}
	for _, rel := range f.dataFiles {
		if _, err := os.Stat(filepath.Join(wtDir, rel)); err != nil {
			t.Fatalf("missing materialized unicode path %q: %v", rel, err)
		}
	}
}

func TestScanMatrixFileDirTransition(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeScanMatrixFile(t, dir, "tog/entry", []byte("file form\n"))
	writeScanMatrixFile(t, dir, "keep.txt", []byte("keep\n"))
	if _, err := r.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}

	check := func(want ...string) {
		t.Helper()
		res, err := r.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := statusChanges(res)
		if len(got) != len(want) {
			t.Fatalf("status = %+v, want %v", got, want)
		}
		for _, p := range want {
			if _, ok := got[p]; !ok {
				t.Fatalf("status = %+v, want path %s", got, p)
			}
		}
	}

	// File -> directory.
	if err := os.Remove(filepath.Join(dir, "tog", "entry")); err != nil {
		t.Fatal(err)
	}
	writeScanMatrixFile(t, dir, "tog/entry/child.txt", []byte("dir form\n"))
	check("tog/entry", "tog/entry/child.txt")
	if _, err := r.Commit(ctx, "to dir", nil, false); err != nil {
		t.Fatal(err)
	}
	check()

	// Directory -> file.
	if err := os.RemoveAll(filepath.Join(dir, "tog", "entry")); err != nil {
		t.Fatal(err)
	}
	writeScanMatrixFile(t, dir, "tog/entry", []byte("file again\n"))
	check("tog/entry", "tog/entry/child.txt")
	if _, err := r.Commit(ctx, "to file", nil, false); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestScanMatrixIgnoredHeavy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := 0; i < 40; i++ {
		writeScanMatrixFile(t, dir, fmt.Sprintf("src/f%03d.txt", i), scanMatrixContent(i))
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored/**\n*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		writeScanMatrixFile(t, dir, fmt.Sprintf("ignored/f%03d.tmp", i), scanMatrixContent(i))
	}
	if _, err := r.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}
	res, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("status with ignored files = %+v", res.Changes)
	}
	// Editing ignored files never shows up in status.
	writeScanMatrixFile(t, dir, "ignored/f000.tmp", []byte("changed ignored\n"))
	res, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("status after ignored edit = %+v", res.Changes)
	}
	// Tracked files still report normally alongside ignored noise.
	writeScanMatrixFile(t, dir, "src/f000.txt", []byte("tracked edit\n"))
	res, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 1 || filepath.ToSlash(res.Changes[0].Path) != "src/f000.txt" {
		t.Fatalf("status = %+v, want only src/f000.txt", res.Changes)
	}
}

func TestScanMatrixChunkHeavy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeScanMatrixFile(t, dir, "src/small.txt", []byte("small\n"))
	writeScanMatrixNoise(t, filepath.Join(dir, "weights", "model.bin"), 2<<20)
	if _, err := r.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}
	res, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("clean status = %+v", res.Changes)
	}
	f := &scanMatrixFixture{dir: dir, r: r}
	f.clearStatCache(t)
	res, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("cold status = %+v", res.Changes)
	}
	// Mutate the large file and confirm the chunked path reports and commits.
	writeScanMatrixNoise(t, filepath.Join(dir, "weights", "model.bin"), (2<<20)+4096)
	res, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := statusChanges(res)
	if got["weights/model.bin"] != StatusModified || len(got) != 1 {
		t.Fatalf("status = %+v, want weights/model.bin modified", got)
	}
	if _, err := r.Commit(ctx, "chunk edit", nil, false); err != nil {
		t.Fatal(err)
	}
	res, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("status after chunk commit = %+v", res.Changes)
	}
}

func TestScanMatrixIgnoredTreeKeepsTrackedDescendantVisible(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeScanMatrixFile(t, dir, "ignored/keep/tracked.txt", []byte("tracked\n"))
	if _, err := r.Commit(ctx, "track before ignore", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored/**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		writeScanMatrixFile(t, dir, fmt.Sprintf("ignored/mod%02d/untracked.txt", i), []byte("ignored\n"))
		// Nested ignored directories exercise the cached negative ancestor
		// short-circuit (ignored/modXX is known untracked, so its descendants
		// must not trigger more manifest prefix lookups).
		writeScanMatrixFile(t, dir, fmt.Sprintf("ignored/mod%02d/deep/nested/file-%02d.tmp", i, i), []byte("ignored deep\n"))
	}
	if _, err := r.Commit(ctx, "add ignore rule", nil, false); err != nil {
		t.Fatal(err)
	}
	res, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("status = %+v, want clean", res.Changes)
	}
	writeScanMatrixFile(t, dir, "ignored/keep/tracked.txt", []byte("tracked edit\n"))
	res, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := statusChanges(res)
	if len(got) != 1 || got["ignored/keep/tracked.txt"] != StatusModified {
		t.Fatalf("status = %+v, want modified tracked ignored descendant", got)
	}
}
