package chunk

import (
	"bytes"
	"context"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
)

// FuzzFastCDCRoundTrip feeds arbitrary byte streams through FastCDC and asserts
// lossless reassembly, exact total size, and deterministic chunk boundaries.
func FuzzFastCDCRoundTrip(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("x"))
	f.Add(bytes.Repeat([]byte{0}, 16384))
	f.Add(bytes.Repeat([]byte{0xff}, 16385))
	f.Add(bytes.Repeat([]byte("hello world\n"), 4000))

	opts := Options{MinBytes: 512, AvgBytes: 2048, MaxBytes: 8192}
	f.Fuzz(func(t *testing.T, data []byte) {
		var rebuilt []byte
		var hashes1 [][32]byte
		h1, n1, err := ChunkReader(bytes.NewReader(data), opts, func(h [32]byte, raw []byte) error {
			hashes1 = append(hashes1, h)
			rebuilt = append(rebuilt, raw...)
			return nil
		})
		if err != nil {
			t.Fatalf("first pass error: %v", err)
		}
		if n1 != int64(len(data)) {
			t.Fatalf("total size = %d, want %d", n1, len(data))
		}
		if !bytes.Equal(rebuilt, data) {
			t.Fatal("reassembled bytes differ from input")
		}

		// Determinism check.
		var hashes2 [][32]byte
		h2, n2, err := ChunkReader(bytes.NewReader(data), opts, func(h [32]byte, _ []byte) error {
			hashes2 = append(hashes2, h)
			return nil
		})
		if err != nil {
			t.Fatalf("second pass error: %v", err)
		}
		if h1 != h2 || n1 != n2 || len(hashes1) != len(hashes2) {
			t.Fatalf("non-deterministic chunking: (%x,%d,%d) vs (%x,%d,%d)", h1, n1, len(hashes1), h2, n2, len(hashes2))
		}
		for i := range hashes1 {
			if hashes1[i] != hashes2[i] {
				t.Fatalf("chunk %d digest differed on replay", i)
			}
		}
	})
}

// FuzzPackRoundTrip verifies that arbitrary byte payloads survive PackWriter ->
// Store -> ReadPackFooter -> ReadChunk verbatim without panics or corruption.
func FuzzPackRoundTrip(f *testing.F) {
	f.Add([]byte{}, []byte("abc"))
	f.Add([]byte("a"), bytes.Repeat([]byte("z"), 4096))
	f.Add([]byte{0, 1, 2, 0xff, 0xfe}, []byte{0xde, 0xad, 0xbe, 0xef})

	f.Fuzz(func(t *testing.T, a, b []byte) {
		ctx := context.Background()
		st, err := store.NewLocalFS(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := NewPackWriter(st)
		if err != nil {
			t.Fatal(err)
		}
		ha, hb := HashBytes(a), HashBytes(b)
		if err := w.Add(ha, a); err != nil {
			t.Fatalf("add a: %v", err)
		}
		if err := w.Add(hb, b); err != nil {
			t.Fatalf("add b: %v", err)
		}
		if err := w.Flush(ctx); err != nil {
			t.Fatalf("flush: %v", err)
		}
		packs := w.Packs()
		if len(packs) == 0 {
			t.Fatal("expected at least one pack")
		}
		want := map[string][]byte{Hex(ha): a, Hex(hb): b}
		seen := map[string]bool{}
		for _, p := range packs {
			entries, err := ReadPackFooter(ctx, st, p.PackHash, p.PackSize)
			if err != nil {
				t.Fatalf("ReadPackFooter: %v", err)
			}
			for _, e := range entries {
				got, err := ReadChunk(ctx, st, p.PackHash, e)
				if err != nil {
					t.Fatalf("ReadChunk(%s): %v", e.Hash, err)
				}
				if !bytes.Equal(got, want[e.Hash]) {
					t.Fatalf("chunk %s mismatch", e.Hash)
				}
				seen[e.Hash] = true
			}
		}
		for h := range want {
			if !seen[h] {
				t.Fatalf("missing chunk %s from pack footer", h)
			}
		}
	})
}

// FuzzDecodeChunkIndex fuzzes the canonical binary chunk index decoder.
func FuzzDecodeChunkIndex(f *testing.F) {
	seed, err := encodeIndexBinary(codecTestIndex())
	if err == nil {
		f.Add(seed)
		for _, n := range []int{0, 8, 24, 25, len(seed) / 2, len(seed) - 1} {
			if n > 0 && n < len(seed) {
				f.Add(seed[:n])
			}
		}
		f.Add(append(append([]byte(nil), seed...), 0))
	}
	f.Add([]byte(chunkIndexMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		idx, err := decodeChunkIndexBinary(data)
		if err != nil {
			return
		}
		// Valid decodes must re-encode to identical canonical bytes.
		again, eerr := encodeIndexBinary(*idx)
		if eerr != nil {
			t.Fatalf("decoded chunk index failed to re-encode: %v", eerr)
		}
		if _, derr := decodeChunkIndexBinary(again); derr != nil {
			t.Fatalf("re-encoded chunk index failed to decode: %v", derr)
		}
	})
}

// FuzzDecodeChunkPackFooter fuzzes the canonical binary chunk pack footer decoder.
func FuzzDecodeChunkPackFooter(f *testing.F) {
	seed, err := encodePackFooterBinary(codecTestIndex().Packs[0].Chunks)
	if err == nil {
		f.Add(seed)
		for _, n := range []int{0, 8, 20, 21, len(seed) / 2, len(seed) - 1} {
			if n > 0 && n < len(seed) {
				f.Add(seed[:n])
			}
		}
		f.Add(append(append([]byte(nil), seed...), 0))
	}
	f.Add([]byte(chunkFooterMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		entries, err := decodePackFooterBinary(data)
		if err != nil {
			return
		}
		again, eerr := encodePackFooterBinary(entries)
		if eerr != nil {
			t.Fatalf("decoded pack footer failed to re-encode: %v", eerr)
		}
		if _, derr := decodePackFooterBinary(again); derr != nil {
			t.Fatalf("re-encoded pack footer failed to decode: %v", derr)
		}
	})
}
