package repo

import (
	"context"
	"testing"

	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/manifest"
)

func TestRepoCompactHistoryPacksAndRemainReadable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := 0; i < 6; i++ {
		writeFile(t, dir, "src/a.txt", []byte("revision payload with shared prefix "+string(rune('a'+i))+"\n"))
		if _, err := r.Commit(ctx, "commit", nil, false); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	hs, ok := history.AsStore(r.Local)
	if !ok {
		t.Fatal("local store is not history-backed")
	}
	raw := hs.Unwrap()
	packsBefore, err := raw.List(ctx, "history/packs/")
	if err != nil {
		t.Fatal(err)
	}
	if len(packsBefore) < 2 {
		t.Fatalf("setup: expected multiple history packs, got %d", len(packsBefore))
	}
	rep, err := r.Compact(ctx, CompactOptions{
		Delta:        true,
		HotPacks:     0,
		DeleteOld:    true,
		TargetBytes:  1 << 20,
		MinPackBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if rep.Batches == 0 || rep.InputPacks < 2 || rep.DeletedPacks == 0 {
		t.Fatalf("compact report = %+v", rep)
	}
	packsAfter, err := raw.List(ctx, "history/packs/")
	if err != nil {
		t.Fatal(err)
	}
	if len(packsAfter) >= len(packsBefore) {
		t.Fatalf("compact did not reduce pack count: %d -> %d", len(packsBefore), len(packsAfter))
	}
	// The compacted repo remains fully readable: open a fresh repo handle and
	// walk head entries, status, and a commit's snapshot.
	r2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after compact: %v", err)
	}
	defer r2.Close()
	snap, err := r2.HeadSnapshot(ctx)
	if err != nil {
		t.Fatalf("HeadSnapshot after compact: %v", err)
	}
	m, err := manifest.LoadSealed(ctx, r2.Content, snap.Manifest, nil)
	if err != nil {
		t.Fatalf("LoadSealed after compact: %v", err)
	}
	entries, err := manifest.EntriesSealed(ctx, r2.Content, m, nil)
	if err != nil {
		t.Fatalf("entries after compact: %v", err)
	}
	found := false
	for _, e := range entries {
		if e.Path == "src/a.txt" {
			found = true
		}
	}
	if !found {
		t.Fatal("head manifest missing src/a.txt after compact")
	}
}
