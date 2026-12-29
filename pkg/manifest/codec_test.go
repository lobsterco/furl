package manifest

import (
	"reflect"
	"strings"
	"testing"
)

func TestBinaryManifestRoundTripAndValidation(t *testing.T) {
	m := Manifest{
		Version:    Version,
		Kind:       KindLeaf,
		TotalFiles: 3,
		TotalBytes: 99,
		Entries: []Entry{
			{Path: "a.txt", Mode: 0o644, Size: 10, FileHash: "h1", Chunks: []string{"c1", "c2"}},
			{Path: "link", Kind: "symlink", LinkTarget: "../target", FileHash: "h2"},
			{Path: "empty", Kind: "file", Mode: 0o755, FileHash: "h3"},
		},
	}
	data, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < manifestHeaderSize || string(data[:8]) != manifestFormatMagic {
		t.Fatalf("bad header %q", data[:8])
	}
	got, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, &m) {
		t.Fatalf("round-trip mismatch\n got=%#v\nwant=%#v", got, m)
	}
	// Public Decode must not alias caller bytes.
	for i := range data {
		data[i] = 0
	}
	if got.Entries[0].Path != "a.txt" || got.Entries[0].Chunks[0] != "c1" {
		t.Fatalf("Decode aliased caller buffer: %+v", got.Entries[0])
	}

	root := Manifest{
		Version: Version, Kind: KindRoot, TotalFiles: 5000, TotalBytes: 1234,
		Pages: []PageRef{{FirstPath: "a", LastPath: "m", Hash: "p1", Kind: KindLeaf, FileCount: 2, TotalBytes: 5}},
	}
	rd, err := Encode(root)
	if err != nil {
		t.Fatal(err)
	}
	rgot, err := Decode(rd)
	if err != nil || !reflect.DeepEqual(rgot, &root) {
		t.Fatalf("root round-trip = %+v err=%v", rgot, err)
	}
}

func TestBinaryDecodeRejectsMalformed(t *testing.T) {
	valid, err := Encode(Manifest{Version: Version, Kind: KindLeaf, Entries: []Entry{{Path: "a", Mode: 0o644, FileHash: "h"}}})
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(fn func([]byte) []byte) []byte {
		b := append([]byte(nil), valid...)
		return fn(b)
	}
	bad := [][]byte{
		nil,
		[]byte("not a manifest"),
		mutate(func(b []byte) []byte { b[3] = 'X'; return b }),                                          // magic
		mutate(func(b []byte) []byte { b[8] = 99; return b }),                                           // version
		mutate(func(b []byte) []byte { b[12] = 9; return b }),                                           // kind
		mutate(func(b []byte) []byte { b[13] = 1; return b }),                                           // reserved
		mutate(func(b []byte) []byte { return b[:len(b)-1] }),                                           // truncated
		append(append([]byte(nil), valid...), 0),                                                        // trailing
		mutate(func(b []byte) []byte { b[32], b[33], b[34], b[35] = 0xff, 0xff, 0xff, 0x7f; return b }), // absurd count
	}
	for i, b := range bad {
		if _, err := decodeManifestBinary(b); err == nil {
			t.Fatalf("case %d: malformed manifest accepted", i)
		}
	}
	// Invalid entry paths are rejected after structural decode.
	evil, err := Encode(Manifest{Version: Version, Kind: KindLeaf, Entries: []Entry{{Path: "../../evil", Mode: 0o644}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeManifestBinary(evil); err == nil {
		t.Fatal("accepted traversal path")
	}
}

func TestBinaryManifestRejectsNonCanonicalHashStrings(t *testing.T) {
	mk := func(tag uint8, val string) []byte {
		var w binaryWriter
		w.rawString(manifestFormatMagic)
		w.u32(manifestCodecVersion)
		w.u8(1) // leaf
		w.buf = append(w.buf, 0, 0, 0)
		w.u64(0)
		w.i64(0)
		w.u32(1) // entries
		w.u32(0) // pages
		w.u32(1) // path_len
		w.u32(420)
		w.i64(0)
		w.u32(1) // kind_len
		w.u32(0) // link_len
		w.u8(0)  // flags
		w.u32(0) // chunk_count
		w.rawString("a")
		w.rawString("f")
		w.u8(tag)
		if tag == hashTagString {
			w.u32(uint32(len(val)))
			w.rawString(val)
		}
		return w.buf
	}
	// Tag 2 must not encode a canonical lowercase digest or an empty string.
	for _, val := range []string{strings.Repeat("a", 64), ""} {
		if _, err := decodeManifestBinary(mk(hashTagString, val)); err == nil {
			t.Fatalf("accepted non-canonical hash-string tag 2 value %q", val)
		}
	}
	// A regular non-canonical string is legal and round-trips.
	v := mk(hashTagString, "synthetic")
	got, err := decodeManifestBinary(v)
	if err != nil || got.Entries[0].FileHash != "synthetic" {
		t.Fatalf("noncanonical hash string decode = %+v err=%v", got, err)
	}
}

func TestBinaryDirIndexRoundTrip(t *testing.T) {
	idx := BuildDirIndex("mh", []Entry{
		{Path: "README.md", Mode: 0o644, Size: 4, FileHash: "r"},
		{Path: "pkg/a.go", Mode: 0o644, Size: 2, FileHash: "a"},
		{Path: "pkg/sub/b.go", Mode: 0o644, Size: 3, FileHash: "b"},
	})
	plain, err := encodeDirIndex(idx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeDirIndexBinary(plain)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, idx) {
		t.Fatalf("dir index mismatch\n got=%#v\nwant=%#v", got, idx)
	}
	for _, b := range [][]byte{
		nil,
		[]byte("not dir index"),
		plain[:len(plain)-1],
		append(append([]byte(nil), plain...), 1),
	} {
		if _, err := decodeDirIndexBinary(b); err == nil {
			t.Fatalf("malformed dir index accepted")
		}
	}
}

func TestBinaryDirIndexRejectsHugeCountsBeforeAllocation(t *testing.T) {
	// Header with dirCount = 0xFFFFFFFF but only tiny trailing body; decode must
	// reject before make(map, dirCount) can allocate.
	hdr := make([]byte, dirIndexHeaderSize)
	copy(hdr[:8], dirIndexFormatMagic)
	hdr[8] = dirIndexCodecVersion
	hdr[36], hdr[37], hdr[38], hdr[39] = 0xff, 0xff, 0xff, 0xff
	body := []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0} // three empty strings
	if _, err := decodeDirIndexBinary(append(hdr, body...)); err == nil {
		t.Fatal("huge dirCount accepted")
	}
}

func FuzzDecodeDirIndexBinary(f *testing.F) {
	idx := BuildDirIndex("mh", []Entry{{Path: "a.txt", Mode: 0o644, Size: 1, FileHash: "h"}})
	seed, _ := encodeDirIndex(idx)
	f.Add(seed)
	f.Add([]byte("FURLDIRM"))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodeDirIndexBinary(data)
		if err != nil {
			return
		}
		again, err := encodeDirIndex(got)
		if err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
		got2, err := decodeDirIndexBinary(again)
		if err != nil || !reflect.DeepEqual(got, got2) {
			t.Fatalf("fuzz roundtrip mismatch: %v", err)
		}
	})
}

func FuzzDecodeLeafAcceleratorBinary(f *testing.F) {
	acc := &LeafAccelerator{
		Version: LeafAcceleratorVersion, Hash: "leaf",
		Packs:  []string{"p1"},
		Chunks: map[string]CompactLoc{"c1": {PackIdx: 0, Offset: 1, StoredLen: 2, RawLen: 3}},
	}
	seed, _ := encodeLeafAccelerator(acc)
	f.Add(seed)
	f.Add([]byte("FURLLOCA"))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodeLeafAcceleratorBinary(data)
		if err != nil {
			return
		}
		again, err := encodeLeafAccelerator(got)
		if err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
		got2, err := decodeLeafAcceleratorBinary(again)
		if err != nil || !reflect.DeepEqual(got, got2) {
			t.Fatalf("fuzz roundtrip mismatch: %v", err)
		}
	})
}

func TestBinaryLeafAcceleratorRoundTrip(t *testing.T) {
	acc := &LeafAccelerator{
		Version: LeafAcceleratorVersion,
		Hash:    "leaf1",
		Packs:   []string{"pack-a", "pack-b"},
		Chunks: map[string]CompactLoc{
			"c1": {PackIdx: 1, Offset: 10, StoredLen: 5, RawLen: 9, Compression: 1},
			"c2": {PackIdx: 0, Offset: 0, StoredLen: 4, RawLen: 4},
		},
	}
	plain, err := encodeLeafAccelerator(acc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeLeafAcceleratorBinary(plain)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, acc) {
		t.Fatalf("accelerator mismatch\n got=%#v\nwant=%#v", got, acc)
	}
	for _, b := range [][]byte{
		nil,
		[]byte("not accel"),
		plain[:len(plain)-1],
		append(append([]byte(nil), plain...), 9),
	} {
		if _, err := decodeLeafAcceleratorBinary(b); err == nil {
			t.Fatalf("malformed accelerator accepted")
		}
	}
}

func FuzzDecodeManifestBinary(f *testing.F) {
	seed, _ := Encode(Manifest{Version: Version, Kind: KindLeaf, Entries: []Entry{{Path: "a", Mode: 0o644, Size: 1, FileHash: "h", Chunks: []string{"c"}}}})
	f.Add(seed)
	if recipeSeed, err := Encode(Manifest{Version: Version, Kind: KindLeaf, Entries: []Entry{{
		Path: "big", Mode: 0o644, Size: 2, FileHash: testChunkHash("fh"), recipeHash: testChunkHash("recipe"),
	}}}); err == nil {
		f.Add(recipeSeed)
	}
	if elidedSeed, err := Encode(Manifest{Version: Version, Kind: KindLeaf, Entries: []Entry{{
		Path: "e", Mode: 0o644, Size: 1, FileHash: mustFileHashForChunks([]string{testChunkHash("e")}), Chunks: []string{testChunkHash("e")},
	}}}); err == nil {
		f.Add(elidedSeed)
	}
	if internalSeed, err := Encode(Manifest{Version: Version, Kind: KindInternal, TotalFiles: 4, TotalBytes: 8, Pages: []PageRef{
		{FirstPath: "a", LastPath: "m", Hash: testChunkHash("p1"), Kind: KindLeaf, FileCount: 2, TotalBytes: 4},
		{FirstPath: "n", LastPath: "z", Hash: testChunkHash("p2"), Kind: KindLeaf, FileCount: 2, TotalBytes: 4},
	}}); err == nil {
		f.Add(internalSeed)
	}
	f.Add([]byte("FURLMFMT"))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := decodeManifestBinary(data)
		if err != nil {
			return
		}
		// Valid decodes must re-encode deterministically and decode again to an
		// equal manifest.
		again, err := Encode(*m)
		if err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
		if string(again) != string(data) {
			t.Fatalf("decode/encode not canonical")
		}
		m2, err := decodeManifestBinary(again)
		if err != nil || !reflect.DeepEqual(m, m2) {
			t.Fatalf("second decode mismatch: %v", err)
		}
	})
}

func TestBinaryInternalPageRoundTripAndValidation(t *testing.T) {
	internal := Manifest{
		Version: Version, Kind: KindInternal, TotalFiles: 10, TotalBytes: 20,
		Pages: []PageRef{
			{FirstPath: "a", LastPath: "m", Hash: "h1", Kind: KindLeaf, FileCount: 5, TotalBytes: 10},
			{FirstPath: "n", LastPath: "z", Hash: "h2", Kind: KindLeaf, FileCount: 5, TotalBytes: 10},
		},
	}
	enc, err := Encode(internal)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(enc)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, &internal) {
		t.Fatalf("internal round-trip mismatch: %+v", got)
	}
	// Mixed leaf/internal child levels are rejected.
	bad := internal
	bad.Pages = []PageRef{{FirstPath: "a", LastPath: "m", Hash: "h1", Kind: KindInternal, FileCount: 5}}
	bad.Pages = append(bad.Pages, PageRef{FirstPath: "n", LastPath: "z", Hash: "h2", Kind: KindLeaf, FileCount: 5})
	if _, err := Encode(bad); err == nil {
		t.Fatal("expected mixed page kinds to fail validation")
	}
	// Internal pages cannot carry inline entries.
	bad2 := internal
	bad2.Entries = []Entry{{Path: "a", Kind: "file", FileHash: "h"}}
	if _, err := Encode(bad2); err == nil {
		t.Fatal("expected internal page with entries to fail validation")
	}
	// Overlapping/unsorted page ranges are rejected.
	bad3 := internal
	bad3.Pages = []PageRef{
		{FirstPath: "b", LastPath: "m", Hash: "h1", Kind: KindLeaf, FileCount: 5},
		{FirstPath: "a", LastPath: "z", Hash: "h2", Kind: KindLeaf, FileCount: 5},
	}
	if _, err := Encode(bad3); err == nil {
		t.Fatal("expected unsorted page refs to fail validation")
	}
}
