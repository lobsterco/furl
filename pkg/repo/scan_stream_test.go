package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/view"
)

// splitBoundaryDataPath finds a path under data/ that the Prolly manifest
// builder treats as a leaf split boundary, so a tiny repository still gets a
// dedicated data leaf that a src/** sparse view can skip.
func splitBoundaryDataPath(t *testing.T) string {
	t.Helper()
	for i := 0; i < 200000; i++ {
		p := fmt.Sprintf("data/f%06d.bin", i)
		h := chunk.HashBytes([]byte(p))
		v := uint16(h[0]) | uint16(h[1])<<8
		if v&2047 == 0 {
			return p
		}
	}
	t.Fatal("no split boundary path found")
	return ""
}

func TestStatusSkippedLeafResolvesParentForCollisionAndOverrides(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	dataPath := splitBoundaryDataPath(t)
	writeFile(t, dir, dataPath, []byte("original\n"))
	writeFile(t, dir, "src/a.txt", []byte("a\n"))
	// Exceed InlineMaxEntries so the manifest has leaf pages, while keeping
	// the selected sparse view to a single materialized file.
	for i := 0; i < 2047; i++ {
		writeFile(t, dir, fmt.Sprintf("src/f%05d.go", i), []byte("x"))
	}
	mustCommit(t, r, "base")

	head, err := r.HeadManifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(head.Pages) < 2 {
		t.Fatalf("expected a multi-leaf manifest, got %d leaves", len(head.Pages))
	}
	first := head.Pages[0]
	if first.FirstPath != dataPath || first.LastPath != dataPath {
		t.Fatalf("first leaf = [%s,%s], want dedicated boundary leaf [%s]", first.FirstPath, first.LastPath, dataPath)
	}
	spec := view.ViewSpec{Include: []string{"src/a.txt"}}
	matcher, err := matcherFor(r.viewRoot(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if matcher.MayMatchRange(first.FirstPath, first.LastPath) {
		t.Fatal("test setup: data leaf must be skippable for the sparse view")
	}

	forkDir, err := r.NewWorktree(ctx, "sparse", "", spec)
	if err != nil {
		t.Fatal(err)
	}
	sparse, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sparse.Close()
	if _, statErr := os.Stat(filepath.Join(sparse.Dir, filepath.FromSlash(dataPath))); !os.IsNotExist(statErr) {
		t.Fatalf("data path should be unmaterialized in sparse checkout: %v", statErr)
	}

	// A tracked path outside the view whose parent entry lives in the skipped
	// leaf must still resolve that parent: identical bytes report unchanged.
	writeFile(t, forkDir, dataPath, []byte("original\n"))
	st, err := sparse.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 0 || len(st.Collisions) != 0 {
		t.Fatalf("identical outside-view file reported changes=%+v collisions=%v", st.Changes, st.Collisions)
	}

	// Differing bytes are a collision, both with and without a matching path filter.
	if err := os.Remove(filepath.Join(forkDir, filepath.FromSlash(dataPath))); err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, dataPath, []byte("clobber\n"))
	st, err = sparse.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != dataPath || st.Changes[0].Status != StatusCollision {
		t.Fatalf("outside-view edit changes = %+v, want collision on %s", st.Changes, dataPath)
	}
	if len(st.Collisions) != 1 || st.Collisions[0] != dataPath {
		t.Fatalf("collisions = %v, want [%s]", st.Collisions, dataPath)
	}
	st, err = sparse.StatusPaths(ctx, []string{dataPath})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Status != StatusCollision || len(st.Collisions) != 1 || st.Collisions[0] != dataPath {
		t.Fatalf("filtered outside-view edit = %+v collisions=%v", st.Changes, st.Collisions)
	}

	// A pending override on a path in the skipped leaf must still be observed:
	// leaf skipping must not turn a parent modification into a new add.
	if err := os.Remove(filepath.Join(forkDir, filepath.FromSlash(dataPath))); err != nil {
		t.Fatal(err)
	}
	sparse.Info.PendingOverrides = []workspace.ManifestOverride{{
		Path:     dataPath,
		Kind:     "file",
		Mode:     0o644,
		Size:     1,
		FileHash: "override-hash",
	}}
	st, err = sparse.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != dataPath || st.Changes[0].Status != StatusModified {
		t.Fatalf("override in skipped leaf changes = %+v, want modified on %s", st.Changes, dataPath)
	}
	sparse.Info.PendingOverrides[0].Deleted = true
	st, err = sparse.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != dataPath || st.Changes[0].Status != StatusDeleted {
		t.Fatalf("deleted override in skipped leaf changes = %+v, want deleted on %s", st.Changes, dataPath)
	}
	sparse.Info.PendingOverrides = nil
}
