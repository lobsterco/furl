package chunk

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
)

func collect(t *testing.T, data []byte, opts Options) ([][32]byte, [][]byte, [32]byte, int64) {
	t.Helper()
	var hashes [][32]byte
	var raws [][]byte
	var copyBuf [][]byte
	full, total, err := ChunkReader(bytes.NewReader(data), opts, func(h [32]byte, raw []byte) error {
		hashes = append(hashes, h)
		raws = append(raws, raw)
		cp := make([]byte, len(raw))
		copy(cp, raw)
		copyBuf = append(copyBuf, cp)
		return nil
	})
	if err != nil {
		t.Fatalf("chunk: %v", err)
	}
	_ = raws
	return hashes, copyBuf, full, total
}

func TestFastCDCDeterministicAndComplete(t *testing.T) {
	data := make([]byte, 4<<20)
	rng := rand.New(rand.NewSource(42))
	_, _ = rng.Read(data)

	opts := Options{MinBytes: 8 << 10, AvgBytes: 64 << 10, MaxBytes: 256 << 10}
	h1, raws, full1, total1 := collect(t, data, opts)
	h2, _, full2, total2 := collect(t, data, opts)

	if full1 != full2 || total1 != total2 {
		t.Fatalf("non-deterministic full hash/size")
	}
	if int(total1) != len(data) {
		t.Fatalf("total=%d want %d", total1, len(data))
	}
	var joined []byte
	for _, r := range raws {
		joined = append(joined, r...)
	}
	if !bytes.Equal(joined, data) {
		t.Fatal("chunk reassembly mismatch")
	}
	if len(h1) != len(h2) {
		t.Fatalf("chunk count changed between runs: %d vs %d", len(h1), len(h2))
	}
	for i := range h1 {
		if h1[i] != h2[i] {
			t.Fatalf("chunk %d hash differs between runs", i)
		}
	}
}

func TestFastCDCShiftResilience(t *testing.T) {
	data := make([]byte, 4<<20)
	rng := rand.New(rand.NewSource(7))
	_, _ = rng.Read(data)
	opts := Options{MinBytes: 8 << 10, AvgBytes: 64 << 10, MaxBytes: 256 << 10}

	before, _, _, _ := collect(t, data, opts)
	shifted := append([]byte("137 bytes of prefix junk that should not matter at all......"), data...)
	after, _, _, _ := collect(t, shifted, opts)

	set := make(map[[32]byte]struct{}, len(after))
	for _, h := range after {
		set[h] = struct{}{}
	}
	shared := 0
	for _, h := range before {
		if _, ok := set[h]; ok {
			shared++
		}
	}
	ratio := float64(shared) / float64(len(before))
	if ratio < 0.80 {
		t.Fatalf("shift resilience too low: %.2f of %d chunks preserved", ratio, len(before))
	}
}

func TestEmptyFile(t *testing.T) {
	h, raws, full, total := collect(t, nil, Options{})
	if len(h) != 0 || len(raws) != 0 || total != 0 {
		t.Fatalf("empty file produced %d chunks, %d bytes", len(h), total)
	}
	if full == ([32]byte{}) {
		t.Fatal("full hash of empty file must be blake3(\"\")")
	}
}

func TestPackWriterSetTargetBytesClamps(t *testing.T) {
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewPackWriter(lf)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.SetTargetBytes(1)
	if w.threshold != MinPackTargetBytes {
		t.Fatalf("threshold = %d, want MinPackTargetBytes %d", w.threshold, MinPackTargetBytes)
	}
	w.SetTargetBytes(MaxPackBytes * 2)
	if w.threshold != MaxPackBytes {
		t.Fatalf("threshold = %d, want MaxPackBytes %d", w.threshold, MaxPackBytes)
	}
}

func TestPackRoundTripAndCorruption(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewPackWriter(lf)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))

	type want struct {
		pack string
		ent  PackEntry
		raw  []byte
	}
	var wants []want

	// Mix compressible and incompressible chunks.
	for i := 0; i < 50; i++ {
		var raw []byte
		if i%2 == 0 {
			raw = bytes.Repeat([]byte{byte(i)}, 4096+i*17)
		} else {
			raw = make([]byte, 3000+i*23)
			_, _ = rng.Read(raw)
		}
		sum := HashBytes(raw)
		if err := w.Add(sum, raw); err != nil {
			t.Fatal(err)
		}
		wants = append(wants, want{raw: raw})
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	packs := w.Packs()
	if len(packs) == 0 {
		t.Fatal("expected at least one pack")
	}

	// Map every chunk back to its pack entry.
	for _, p := range packs {
		for _, e := range p.Entries {
			for i := range wants {
				if wants[i].ent.Hash == "" && fmt.Sprintf("%x", HashBytes(wants[i].raw)) == e.Hash {
					wants[i].pack = p.PackHash
					wants[i].ent = e
				}
			}
		}
	}
	for i, wnt := range wants {
		if wnt.pack == "" {
			t.Fatalf("chunk %d not located in any pack", i)
		}
		got, err := ReadChunk(ctx, lf, wnt.pack, wnt.ent)
		if err != nil {
			t.Fatalf("read chunk %d: %v", i, err)
		}
		if !bytes.Equal(got, wnt.raw) {
			t.Fatalf("chunk %d round-trip mismatch", i)
		}
	}

	// Footer recovery reads the same entries without the payload.
	p0 := packs[0]
	footer, err := ReadPackFooter(ctx, lf, p0.PackHash, p0.PackSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(footer) != len(p0.Entries) {
		t.Fatalf("footer entries %d != %d", len(footer), len(p0.Entries))
	}

	// Corruption is detected, not silently returned.
	bad := wants[0]
	rc, curTag, err := lf.Get(ctx, "chunks/packs/"+bad.pack+".pack")
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := io.ReadAll(rc)
	_ = rc.Close()
	blob[bad.ent.Offset] ^= 0xff
	if _, err := lf.CompareAndSwap(ctx, "chunks/packs/"+bad.pack+".pack", curTag, bytes.NewReader(blob)); err != nil {
		t.Fatalf("rewrite corrupted pack: %v", err)
	}
	if _, err := ReadChunk(ctx, lf, bad.pack, bad.ent); err == nil {
		t.Fatal("expected corruption error")
	}
}

func TestFooterTrailerLayout(t *testing.T) {
	ctx := context.Background()
	lf, _ := store.NewLocalFS(t.TempDir())
	w, _ := NewPackWriter(lf)
	raw := bytes.Repeat([]byte("abc"), 1000)
	if err := w.Add(HashBytes(raw), raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	p := w.Packs()[0]
	rc, _, err := lf.Get(ctx, "chunks/packs/"+p.PackHash+".pack")
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(blob[:8]) != packMagic {
		t.Fatalf("header magic = %q", blob[:8])
	}
	if string(blob[len(blob)-8:]) != packTrailerMagic {
		t.Fatalf("trailer magic = %q", blob[len(blob)-8:])
	}
	footerLen := binary.LittleEndian.Uint32(blob[len(blob)-12 : len(blob)-8])
	if footerLen == 0 || int(footerLen) >= len(blob) {
		t.Fatalf("bad footer length %d", footerLen)
	}
}

func TestIndexRoundTrip(t *testing.T) {
	ctx := context.Background()
	lf, _ := store.NewLocalFS(t.TempDir())
	w, _ := NewPackWriter(lf)
	for i := 0; i < 3; i++ {
		raw := bytes.Repeat([]byte{byte('a' + i)}, 100+i)
		if err := w.Add(HashBytes(raw), raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	key, err := WriteIndex(ctx, lf, w.Packs())
	if err != nil {
		t.Fatal(err)
	}
	rc, _, err := lf.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	idx, err := ParseIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Packs) != len(w.Packs()) {
		t.Fatalf("packs %d != %d", len(idx.Packs), len(w.Packs()))
	}
	locs := map[string]Location{}
	for _, p := range idx.Packs {
		for _, c := range p.Chunks {
			locs[c.Hash] = Location{PackHash: p.PackHash, Offset: c.Offset, StoredLen: c.StoredLen, RawLen: c.RawLen, Compression: c.Compression}
		}
	}
	if len(locs) != 3 {
		t.Fatalf("want 3 chunk locations, got %d", len(locs))
	}
	if got := Coalesce(locs); len(got) != 1 {
		t.Fatalf("want 1 coalesced range, got %d", len(got))
	}
}

func TestCoalesceTunedGapAndRange(t *testing.T) {
	locs := map[string]Location{
		"a": {PackHash: "p1", Offset: 0, StoredLen: 10, RawLen: 10},
		"b": {PackHash: "p1", Offset: 100, StoredLen: 10, RawLen: 10},
		"c": {PackHash: "p1", Offset: 120, StoredLen: 10, RawLen: 10},
	}
	// Gaps larger than maxGap split ranges; nearby chunks merge.
	ranges := CoalesceTuned(locs, 32, 1<<20)
	if len(ranges) != 2 {
		t.Fatalf("CoalesceTuned(maxGap=32) = %d ranges, want 2: %+v", len(ranges), ranges)
	}
	if ranges[0].Offset != 0 || ranges[0].Length != 10 {
		t.Fatalf("first range = %+v", ranges[0])
	}
	if ranges[1].Offset != 100 || ranges[1].Length != 30 || len(ranges[1].Hashes) != 2 {
		t.Fatalf("second range = %+v", ranges[1])
	}
	if merged := CoalesceTuned(locs, 128, 1<<20); len(merged) != 1 || merged[0].Length != 130 {
		t.Fatalf("CoalesceTuned(maxGap=128) = %+v, want one 130-byte range", merged)
	}
	// maxRange forces a split even when chunks are close together.
	if split := CoalesceTuned(locs, 128, 20); len(split) != 3 {
		t.Fatalf("CoalesceTuned(maxRange=20) = %d ranges, want 3: %+v", len(split), split)
	}
}
