package chunk

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

func chunkTestHash(tag string) string {
	sum := blake3.Sum256([]byte(tag))
	return hex.EncodeToString(sum[:])
}

func codecTestIndex() Index {
	h := func(tag string) string { return chunkTestHash(tag) }
	return Index{
		Version: IndexVersion,
		Packs: []IndexPack{
			{
				PackHash: h("pack1"),
				PackSize: 1 << 20,
				Chunks: []PackEntry{
					{Hash: h("chunk-b"), Offset: packHeaderLen + 100, StoredLen: 50, RawLen: 200, Compression: CompressionZstd},
					{Hash: h("chunk-a"), Offset: packHeaderLen, StoredLen: 100, RawLen: 100, Compression: CompressionNone},
					// Non-canonical (synthetic) hash exercises tag-2 hash encoding.
					{Hash: "legacy-chunk", Offset: packHeaderLen + 200, StoredLen: 10, RawLen: 10},
				},
			},
			{
				PackHash: "synthetic-pack",
				Chunks: []PackEntry{
					{Hash: "synthetic-chunk", Offset: 1, StoredLen: 2, RawLen: 3},
				},
			},
		},
	}
}

func TestChunkIndexBinaryRoundTrip(t *testing.T) {
	idx := codecTestIndex()
	payload, err := encodeIndexBinary(idx)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	got, err := decodeChunkIndexBinary(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Version != IndexVersion || len(got.Packs) != len(idx.Packs) {
		t.Fatalf("decoded index = %+v", got)
	}
	for pi, p := range got.Packs {
		want := idx.Packs[pi]
		if p.PackHash != want.PackHash || p.PackSize != want.PackSize {
			t.Fatalf("pack %d header = %+v, want %+v", pi, p, want)
		}
		if len(p.Chunks) != len(want.Chunks) {
			t.Fatalf("pack %d chunks = %d, want %d", pi, len(p.Chunks), len(want.Chunks))
		}
		byHash := map[string]PackEntry{}
		for _, c := range want.Chunks {
			byHash[c.Hash] = c
		}
		for ci, c := range p.Chunks {
			if ci > 0 && c.Hash <= p.Chunks[ci-1].Hash {
				t.Fatalf("pack %d not sorted by hash: %q after %q", pi, c.Hash, p.Chunks[ci-1].Hash)
			}
			if byHash[c.Hash] != c {
				t.Fatalf("pack %d chunk %q = %+v, want %+v", pi, c.Hash, c, byHash[c.Hash])
			}
		}
	}
}

func TestChunkIndexBinaryCanonicalDeterministic(t *testing.T) {
	idx := codecTestIndex()
	first, err := encodeIndexBinary(idx)
	if err != nil {
		t.Fatal(err)
	}
	rev := codecTestIndex()
	for i := range rev.Packs {
		cs := rev.Packs[i].Chunks
		for a, b := 0, len(cs)-1; a < b; a, b = a+1, b-1 {
			cs[a], cs[b] = cs[b], cs[a]
		}
	}
	second, err := encodeIndexBinary(rev)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("chunk index encoding depends on input entry order")
	}
	// Encoding must not reorder the caller's slice in place.
	if rev.Packs[0].Chunks[0].Hash == idx.Packs[0].Chunks[0].Hash {
		t.Fatal("encoder mutated caller entry order")
	}
}

func TestChunkPackFooterBinaryRoundTrip(t *testing.T) {
	entries := codecTestIndex().Packs[0].Chunks
	payload, err := encodePackFooterBinary(entries)
	if err != nil {
		t.Fatalf("encode footer: %v", err)
	}
	got, err := decodePackFooterBinary(payload)
	if err != nil {
		t.Fatalf("decode footer: %v", err)
	}
	if len(got) != len(entries) {
		t.Fatalf("footer entries = %d, want %d", len(got), len(entries))
	}
	byHash := map[string]PackEntry{}
	for _, e := range entries {
		byHash[e.Hash] = e
	}
	for i, e := range got {
		if i > 0 && e.Hash <= got[i-1].Hash {
			t.Fatalf("footer not sorted: %q after %q", e.Hash, got[i-1].Hash)
		}
		if byHash[e.Hash] != e {
			t.Fatalf("footer entry %q = %+v, want %+v", e.Hash, e, byHash[e.Hash])
		}
	}
	// Round-trip through a real pack via ReadPackFooter.
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewPackWriter(st)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{[]byte("first chunk\n"), bytes.Repeat([]byte("x"), 4096), []byte("third")} {
		if err := w.Add(HashBytes(data), data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	p := w.Packs()[0]
	read, err := ReadPackFooter(ctx, st, p.PackHash, p.PackSize)
	if err != nil {
		t.Fatalf("ReadPackFooter: %v", err)
	}
	if len(read) != 3 {
		t.Fatalf("ReadPackFooter entries = %d, want 3", len(read))
	}
	for i := 1; i < len(read); i++ {
		if read[i].Hash <= read[i-1].Hash {
			t.Fatalf("ReadPackFooter entries not sorted")
		}
	}
}

func TestDecodeChunkIndexBinaryRejectsCorrupt(t *testing.T) {
	valid, err := encodeIndexBinary(codecTestIndex())
	if err != nil {
		t.Fatal(err)
	}
	// Minimal index with one canonical pack/chunk for predictable offsets.
	h1 := chunkTestHash("c1")
	h2 := chunkTestHash("c2")
	simple, err := encodeIndexBinary(Index{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: chunkTestHash("pack"),
		PackSize: 4096,
		Chunks: []PackEntry{
			{Hash: h1, Offset: packHeaderLen, StoredLen: 10, RawLen: 10},
			{Hash: h2, Offset: packHeaderLen + 10, StoredLen: 10, RawLen: 10},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	mut := func(src []byte, f func([]byte) []byte) []byte {
		b := append([]byte(nil), src...)
		return f(b)
	}
	// Entry records start after header (24) + pack hash tag+digest (33) +
	// pack_size (8) + chunk_count (4) = 69.
	entryStart := indexHeaderSize + 1 + 32 + 8 + 4
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short header", valid[:indexHeaderSize-1]},
		{"bad magic", mut(valid, func(b []byte) []byte { b[0] = 'X'; return b })},
		{"old version", mut(valid, func(b []byte) []byte { b[8] = 1; return b })},
		{"future version", mut(valid, func(b []byte) []byte { b[8] = 3; return b })},
		{"flags set", mut(valid, func(b []byte) []byte { b[12] = 1; return b })},
		{"reserved set", mut(valid, func(b []byte) []byte { b[20] = 1; return b })},
		{"trailing bytes", append(append([]byte(nil), valid...), 0)},
		{"truncated body", valid[:len(valid)-2]},
		{"truncated pack", valid[:indexHeaderSize+5]},
		{"huge pack count", mut(valid, func(b []byte) []byte {
			b[16], b[17], b[18], b[19] = 0xff, 0xff, 0xff, 0xff
			return b
		})},
		{"huge chunk count", mut(simple, func(b []byte) []byte {
			c := indexHeaderSize + 1 + 32 + 8
			b[c], b[c+1], b[c+2], b[c+3] = 0xff, 0xff, 0xff, 0xff
			return b
		})},
		{"bad hash tag", mut(simple, func(b []byte) []byte {
			b[entryStart] = 9
			return b
		})},
		{"non-canonical digest tag", mut(simple, func(b []byte) []byte {
			b[entryStart] = chunkHashTagString
			return b
		})},
	}
	for _, tc := range cases {
		if _, err := decodeChunkIndexBinary(tc.data); err == nil {
			t.Fatalf("decode accepted %s", tc.name)
		} else if !errors.Is(err, ErrCorruptChunk) {
			t.Fatalf("decode %s error %v does not wrap ErrCorruptChunk", tc.name, err)
		}
	}
}

func TestDecodeChunkIndexBinaryRejectsSemanticCorruption(t *testing.T) {
	h1 := chunkTestHash("c1")
	h2 := chunkTestHash("c2")
	encode := func(idx Index) []byte {
		b, err := encodeIndexBinary(idx)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		return b
	}
	cases := []struct {
		name string
		idx  Index
	}{
		{"duplicate chunk hash", Index{Version: IndexVersion, Packs: []IndexPack{{
			PackHash: chunkTestHash("pack"), PackSize: 4096,
			Chunks: []PackEntry{
				{Hash: h1, Offset: packHeaderLen, StoredLen: 10, RawLen: 10},
				{Hash: h1, Offset: packHeaderLen + 10, StoredLen: 10, RawLen: 10},
			},
		}}}},
		{"out of pack bounds", Index{Version: IndexVersion, Packs: []IndexPack{{
			PackHash: chunkTestHash("pack"), PackSize: 100,
			Chunks: []PackEntry{{Hash: h1, Offset: 90, StoredLen: 50, RawLen: 10}},
		}}}},
		{"bad compression", Index{Version: IndexVersion, Packs: []IndexPack{{
			PackHash: chunkTestHash("pack"), PackSize: 4096,
			Chunks: []PackEntry{{Hash: h1, Offset: packHeaderLen, StoredLen: 10, RawLen: 10, Compression: 7}},
		}}}},
	}
	for _, tc := range cases {
		if _, err := decodeChunkIndexBinary(encode(tc.idx)); err == nil {
			t.Fatalf("decode accepted %s", tc.name)
		}
	}
	// Duplicate hash order is rejected via out-of-order encoding (h2 then h1
	// under a swapped sort is impossible through encode, so mutate bytes).
	h2Enc := encode(Index{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: chunkTestHash("pack"), PackSize: 4096,
		Chunks: []PackEntry{
			{Hash: h1, Offset: packHeaderLen, StoredLen: 10, RawLen: 10},
			{Hash: h2, Offset: packHeaderLen + 10, StoredLen: 10, RawLen: 10},
		},
	}}})
	// Swap the two same-length chunk records to force descending hash order.
	entryStart := indexHeaderSize + 1 + 32 + 8 + 4
	recordLen := (len(h2Enc) - entryStart) / 2
	corrupt := append([]byte(nil), h2Enc[:entryStart]...)
	corrupt = append(corrupt, h2Enc[entryStart+recordLen:]...)
	corrupt = append(corrupt, h2Enc[entryStart:entryStart+recordLen]...)
	if _, err := decodeChunkIndexBinary(corrupt); err == nil {
		t.Fatal("decode accepted unsorted/duplicate chunk hashes")
	}
}

func TestChunkPackFooterBinaryRejectsCorrupt(t *testing.T) {
	valid, err := encodePackFooterBinary([]PackEntry{
		{Hash: chunkTestHash("a"), Offset: packHeaderLen, StoredLen: 10, RawLen: 10},
		{Hash: chunkTestHash("b"), Offset: packHeaderLen + 10, StoredLen: 10, RawLen: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodePackFooterBinary(nil); err == nil {
		t.Fatal("decode accepted empty footer")
	}
	if _, err := decodePackFooterBinary([]byte("not-a-footer")); err == nil {
		t.Fatal("decode accepted garbage footer")
	}
	badVer := append([]byte(nil), valid...)
	badVer[8] = 1
	if _, err := decodePackFooterBinary(badVer); err == nil {
		t.Fatal("decode accepted old footer version")
	}
	badRes := append([]byte(nil), valid...)
	badRes[12] = 1
	if _, err := decodePackFooterBinary(badRes); err == nil {
		t.Fatal("decode accepted reserved footer byte")
	}
	truncated := valid[:len(valid)-1]
	if _, err := decodePackFooterBinary(truncated); err == nil {
		t.Fatal("decode accepted truncated footer")
	}
	trailing := append(append([]byte(nil), valid...), 0)
	if _, err := decodePackFooterBinary(trailing); err == nil {
		t.Fatal("decode accepted trailing footer bytes")
	}

	// A footer whose entries fall outside the pack payload must be rejected by
	// ReadPackFooter (payload bounds are only known there).
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewPackWriter(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add(HashBytes([]byte("data")), []byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	p := w.Packs()[0]
	rc, _, err := st.Get(ctx, "chunks/packs/"+p.PackHash+".pack")
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := io.ReadAll(rc)
	_ = rc.Close()
	// Replace the footer with one whose chunk offset extends past payloadEnd.
	badFooter, err := encodePackFooterBinary([]PackEntry{{
		Hash: chunkTestHash("oversize"), Offset: packHeaderLen, StoredLen: int64(len(blob)), RawLen: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	pack2 := append([]byte(nil), blob[:packHeaderLen]...)
	pack2 = append(pack2, badFooter...)
	var tail [packTrailerLen]byte
	binary.LittleEndian.PutUint32(tail[:4], uint32(len(badFooter)))
	copy(tail[4:], packTrailerMagic)
	pack2 = append(pack2, tail[:]...)
	if _, err := st.PutIfAbsent(ctx, "chunks/packs/badfooter.pack", bytes.NewReader(pack2)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPackFooter(ctx, st, "badfooter", int64(len(pack2))); err == nil {
		t.Fatal("ReadPackFooter accepted footer entries past payload bounds")
	}
}

func TestChunkIndexRejectsUnsafePackHash(t *testing.T) {
	for _, bad := range []string{"", "../escape", "a/b", "a\\b", "..", "has space"} {
		if validChunkPackHash(bad) {
			t.Fatalf("validChunkPackHash(%q) = true", bad)
		}
		idx := Index{Version: IndexVersion, Packs: []IndexPack{{
			PackHash: bad,
			Chunks:   []PackEntry{{Hash: "chunk", Offset: 1, StoredLen: 2, RawLen: 3}},
		}}}
		if _, err := encodeIndexBinary(idx); err == nil {
			t.Fatalf("encodeIndexBinary accepted unsafe pack hash %q", bad)
		}
	}
	for _, good := range []string{chunkTestHash("pack"), "pack-1", "legacy_pack.v2"} {
		if !validChunkPackHash(good) {
			t.Fatalf("validChunkPackHash(%q) = false", good)
		}
	}
}
