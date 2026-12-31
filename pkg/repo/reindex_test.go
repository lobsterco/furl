package repo

import (
	"context"
	"testing"

	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/manifest"
)

func TestRepoReindexRebuildsHistoryIndexFromPackFooters(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := 0; i < 5; i++ {
		writeFile(t, dir, "src/a.txt", []byte("reindex payload revision "+string(rune('a'+i))+"\n"))
		if _, err := r.Commit(ctx, "commit", nil, false); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	hs, ok := history.AsStore(r.Local)
	if !ok {
		t.Fatal("local store is not history-backed")
	}
	raw := hs.Unwrap()
	before, err := raw.List(ctx, history.IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 {
		t.Fatal("setup: expected history indexes")
	}

	// Dry run leaves indexes untouched.
	dry, err := r.Reindex(ctx, ReindexOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Reindex dry run: %v", err)
	}
	if dry.Packs == 0 || dry.IndexBytes == 0 {
		t.Fatalf("dry run report = %+v", dry)
	}
	afterDry, err := raw.List(ctx, history.IndexesPrefix)
	if err != nil || len(afterDry) != len(before) {
		t.Fatalf("dry run changed indexes: %d -> %d err=%v", len(before), len(afterDry), err)
	}

	// Real rebuild converges to one cumulative rebuilt index and deletes old ones.
	rep, err := r.Reindex(ctx, ReindexOptions{})
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if rep.IndexKey == "" || rep.DeletedIndexes != len(before) {
		t.Fatalf("reindex report = %+v (before=%d)", rep, len(before))
	}
	after, err := raw.List(ctx, history.IndexesPrefix)
	if err != nil || len(after) != 1 || after[0].Key != rep.IndexKey {
		t.Fatalf("indexes after reindex = %v err=%v, want only %s", after, err, rep.IndexKey)
	}

	// Reopen from scratch and verify metadata reads work with the rebuilt index.
	r2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after reindex: %v", err)
	}
	defer r2.Close()
	snap, err := r2.HeadSnapshot(ctx)
	if err != nil {
		t.Fatalf("HeadSnapshot after reindex: %v", err)
	}
	if _, err := manifest.LoadSealed(ctx, r2.Content, snap.Manifest, nil); err != nil {
		t.Fatalf("LoadSealed after reindex: %v", err)
	}
	st, err := r2.Status(ctx)
	if err != nil {
		t.Fatalf("Status after reindex: %v", err)
	}
	if len(st.Changes) != 0 {
		t.Fatalf("Status after reindex = %+v, want clean tree", st)
	}
}
