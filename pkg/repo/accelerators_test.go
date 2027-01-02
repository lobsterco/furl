package repo

import (
	"context"
	"math/rand"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

func TestBatchedLookupChunkMatchesIndividualLookup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mk := func(seed int64) []byte {
		b := make([]byte, 700<<10)
		_, _ = rand.New(rand.NewSource(seed)).Read(b)
		return b
	}
	// a.bin and b.bin share chunks; c.bin adds distinct chunk hashes.
	writeFile(t, dir, "a.bin", mk(7))
	writeFile(t, dir, "b.bin", mk(7))
	writeFile(t, dir, "c.bin", mk(8))
	mustCommit(t, r, "base")

	head, err := r.HeadManifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, head, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	lookup := r.batchedLookupChunk(entries)
	seen := 0
	for _, e := range entries {
		for _, h := range e.Chunks {
			want, wantOK := r.lookupChunk(h)
			got, gotOK := lookup(h)
			if gotOK != wantOK || got != want {
				t.Fatalf("chunk %s: batched lookup = (%+v, %v), want (%+v, %v)", h, got, gotOK, want, wantOK)
			}
			if !gotOK || got.PackHash == "" {
				t.Fatalf("chunk %s: missing pack location", h)
			}
			seen++
		}
	}
	if seen < len(entries) {
		t.Fatalf("expected at least one chunk per entry, saw %d for %d entries", seen, len(entries))
	}
	if _, ok := lookup("0000000000000000000000000000000000000000000000000000000000000000"); ok {
		t.Fatal("missing chunk hash should not resolve")
	}
}

func TestWriteManifestAcceleratorsSkipsExistingLeafSidecars(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entry := manifest.Entry{Path: "a.txt", Kind: "file", Mode: 0o644, FileHash: "fh", Chunks: []string{"c1"}}
	built := &manifest.Built{
		Root:     manifest.Manifest{Version: 1, Kind: manifest.KindRoot, TotalFiles: 1},
		RootHash: "root-hash",
		Leaves: []manifest.Leaf{{
			Hash:     "leaf-hash",
			Manifest: manifest.Manifest{Version: 1, Kind: manifest.KindLeaf, Entries: []manifest.Entry{entry}},
		}},
	}
	calls := 0
	lookup := func(h string) (chunk.Location, bool) {
		calls++
		return chunk.Location{PackHash: "pack", Offset: 1, StoredLen: 2, RawLen: 3}, h == "c1"
	}
	if err := writeManifestAccelerators(ctx, st, built, []manifest.Entry{entry}, nil, staticAccelLookup(lookup)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("first write calls = %d, want 1", calls)
	}
	// Second write must see both existing sidecars and skip the leaf without
	// invoking the lookup factory again.
	if err := writeManifestAccelerators(ctx, st, built, []manifest.Entry{entry}, nil, func([]manifest.Entry) func(string) (chunk.Location, bool) {
		t.Fatal("lookup called for leaf with existing sidecars")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
