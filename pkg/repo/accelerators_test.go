package repo

import (
	"context"
	"math/rand"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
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
	mustSnap(t, r, "base")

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
