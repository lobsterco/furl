package chunk

import (
	"context"
	"io"
	"reflect"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
)

func TestCompactIndexEntriesDeduplicatesAndSortsDeterministically(t *testing.T) {
	entries := []IndexEntry{
		{ChunkHash: "ccc", PackHash: "pack-1", Offset: 9, StoredLen: 8, RawLen: 7, Compression: 1},
		{ChunkHash: "bbb", PackHash: "pack-2", Offset: 10, StoredLen: 20, RawLen: 30, Compression: 1},
		{ChunkHash: "aaa", PackHash: "pack-1", Offset: 1, StoredLen: 2, RawLen: 3, Compression: 0},
		{ChunkHash: "bbb", PackHash: "pack-2", Offset: 10, StoredLen: 20, RawLen: 30, Compression: 1},
	}
	reversed := []IndexEntry{entries[0], entries[3], entries[2], entries[1]}
	got := CompactIndexEntries(entries)
	if len(got) != 3 {
		t.Fatalf("compacted %d entries, want 3", len(got))
	}
	for i, want := range []string{"aaa", "bbb", "ccc"} {
		if got[i].ChunkHash != want {
			t.Fatalf("entry %d = %q, want %q", i, got[i].ChunkHash, want)
		}
	}
	if !reflect.DeepEqual(got, CompactIndexEntries(reversed)) {
		t.Fatalf("CompactIndexEntries is not order-independent: %+v vs %+v", got, CompactIndexEntries(reversed))
	}
	if CompactIndexEntries(nil) != nil {
		t.Fatal("expected nil for empty entries")
	}
}

func TestWriteCompactedIndexWithCipherIsDeterministicParseableAndIdempotent(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entries := []IndexEntry{
		{ChunkHash: "bbb", PackHash: "pack-2", Offset: 10, StoredLen: 20, RawLen: 30, Compression: 1},
		{ChunkHash: "ccc", PackHash: "pack-1", Offset: 9, StoredLen: 8, RawLen: 7, Compression: 1},
		{ChunkHash: "aaa", PackHash: "pack-1", Offset: 1, StoredLen: 2, RawLen: 3, Compression: 0},
		{ChunkHash: "aaa", PackHash: "pack-1", Offset: 1, StoredLen: 2, RawLen: 3, Compression: 0},
	}
	reversed := []IndexEntry{entries[3], entries[1], entries[0], entries[2]}

	key1, err := WriteCompactedIndexWithCipher(ctx, lf, entries, nil)
	if err != nil {
		t.Fatalf("WriteCompactedIndexWithCipher: %v", err)
	}
	if !strings.HasPrefix(key1, "indexes/c-") || !strings.HasSuffix(key1, ".idx") {
		t.Fatalf("compacted key = %q, want indexes/c-<hash>.idx", key1)
	}
	key2, err := WriteCompactedIndexWithCipher(ctx, lf, reversed, nil)
	if err != nil {
		t.Fatalf("WriteCompactedIndexWithCipher reversed: %v", err)
	}
	if key2 != key1 {
		t.Fatalf("compacted key changed with input order: %q vs %q", key1, key2)
	}

	rc, _, err := lf.Get(ctx, key1)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	idx, err := ParseIndex(data)
	if err != nil {
		t.Fatalf("ParseIndex(compacted): %v", err)
	}
	if len(idx.Packs) != 2 || idx.Packs[0].PackHash != "pack-1" || idx.Packs[1].PackHash != "pack-2" {
		t.Fatalf("compacted packs = %+v", idx.Packs)
	}
	if len(idx.Packs[0].Chunks) != 2 || idx.Packs[0].Chunks[0].Hash != "aaa" || idx.Packs[0].Chunks[1].Hash != "ccc" {
		t.Fatalf("pack-1 chunks = %+v", idx.Packs[0].Chunks)
	}
	if len(idx.Packs[1].Chunks) != 1 || idx.Packs[1].Chunks[0].Hash != "bbb" || idx.Packs[1].Chunks[0].Offset != 10 {
		t.Fatalf("pack-2 chunks = %+v", idx.Packs[1].Chunks)
	}

	if key, err := WriteCompactedIndexWithCipher(ctx, lf, nil, nil); err != nil || key != "" {
		t.Fatalf("empty compacted write = (%q, %v), want (\"\", nil)", key, err)
	}

	var master [32]byte
	for i := range master {
		master[i] = byte(i + 1)
	}
	cipher, err := furlcrypto.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	keyC, err := WriteCompactedIndexWithCipher(ctx, lf, entries, cipher)
	if err != nil {
		t.Fatalf("WriteCompactedIndexWithCipher cipher: %v", err)
	}
	if keyC == key1 {
		t.Fatal("encrypted compacted index reused plaintext key")
	}
	rcC, _, err := lf.Get(ctx, keyC)
	if err != nil {
		t.Fatal(err)
	}
	dataC, _ := io.ReadAll(rcC)
	_ = rcC.Close()
	if _, err := ParseIndex(dataC); err == nil {
		t.Fatal("encrypted compacted index parsed without cipher")
	}
	if _, err := ParseIndexWithCipher(dataC, cipher); err != nil {
		t.Fatalf("ParseIndexWithCipher(compacted): %v", err)
	}
}
