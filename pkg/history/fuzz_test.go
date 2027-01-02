package history

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/zeebo/blake3"
)

func FuzzParseIndex(f *testing.F) {
	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PackSize: 100,
		Entries: []Entry{{
			Key:       LogicalKey(KindCommit, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
			Kind:      KindCommit,
			Hash:      "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Offset:    PackHeaderLen,
			StoredLen: 10,
			RawLen:    10,
		}},
	}}}
	seed, _ := encodeIndexPayload(doc)
	f.Add(seed)
	doc.Packs[0].Entries = append(doc.Packs[0].Entries, Entry{
		Key:       "manifests/cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc.rcp",
		Kind:      KindRecipe,
		Hash:      "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		Offset:    64,
		StoredLen: 32,
		RawLen:    32,
	})
	recipeSeed, _ := encodeIndexPayload(doc)
	f.Add(recipeSeed)
	// Delta member chain seed (base + delta) for codec/chain validation.
	deltaBase := Entry{
		Key:       LogicalKey(KindCommit, strings.Repeat("d", 64)),
		Kind:      KindCommit,
		Hash:      strings.Repeat("d", 64),
		Offset:    PackHeaderLen,
		StoredLen: 20,
		RawLen:    20,
		Codec:     memberCodecZstd,
	}
	deltaEntry := Entry{
		Key:        LogicalKey(KindCommit, strings.Repeat("e", 64)),
		Kind:       KindCommit,
		Hash:       strings.Repeat("e", 64),
		Offset:     deltaBase.Offset + deltaBase.StoredLen,
		StoredLen:  12,
		RawLen:     20,
		Codec:      memberCodecDeltaZstd,
		BaseOffset: deltaBase.Offset,
	}
	deltaDoc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("f", 64), PackSize: 200, Entries: []Entry{deltaBase, deltaEntry},
	}}}
	deltaSeed, _ := encodeIndexPayload(deltaDoc)
	f.Add(deltaSeed)
	f.Add([]byte("not-an-index"))
	f.Add([]byte{})
	// Raw binary seeds (the compressed seeds above rarely decompress after
	// mutation, so include wire-shaped payloads that still exercise ParseIndex's
	// decompress error path).
	f.Add(append([]byte{0x28, 0xb5, 0x2f, 0xfd}, []byte(indexFormatMagic)...))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseIndex(data, nil)
		_, _ = ParseIndex(data, nil)
	})
}

// FuzzDecodeIndexBinary fuzzes the canonical binary history index decoder and
// semantic validation directly (no zstd framing in the way).
func FuzzDecodeIndexBinary(f *testing.F) {
	base := indexCodecBenchDoc(6)
	plain, err := encodeIndexBinary(base)
	if err == nil {
		f.Add(plain)
		for _, n := range []int{0, 8, indexHeaderSize, indexHeaderSize + 1, len(plain) / 2, len(plain) - 1} {
			if n > 0 && n < len(plain) {
				f.Add(plain[:n])
			}
		}
		// Trailing bytes and count/magic perturbations.
		f.Add(append(append([]byte(nil), plain...), 0))
	}
	f.Add([]byte(indexFormatMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		doc, derr := decodeIndexBinary(data)
		if derr != nil {
			return
		}
		verr := validateIndexDoc(doc)
		// Decoded docs must round-trip through the encoder without loss and
		// produce the same semantic validation verdict.
		again, eerr := encodeIndexBinary(*doc)
		if eerr != nil {
			t.Fatalf("decoded doc failed to re-encode: %v", eerr)
		}
		doc2, derr2 := decodeIndexBinary(again)
		if derr2 != nil {
			t.Fatalf("re-encoded doc failed to decode: %v", derr2)
		}
		verr2 := validateIndexDoc(doc2)
		if (verr == nil) != (verr2 == nil) {
			t.Fatalf("validation verdict changed across round-trip: %v vs %v", verr, verr2)
		}
	})
}

func FuzzDecodePackFooter(f *testing.F) {
	f.Add([]byte("garbage"))
	f.Add([]byte{})
	if footerJSON, err := json.Marshal(packFooter{Version: int(PackVersion), Entries: []Entry{{
		Key:       LogicalKey(KindCommit, strings.Repeat("b", 64)),
		Kind:      KindCommit,
		Hash:      strings.Repeat("b", 64),
		Offset:    PackHeaderLen,
		StoredLen: 16,
		RawLen:    32,
		Codec:     memberCodecZstd,
	}}}); err == nil {
		if footer, cerr := zstdCompress(footerJSON); cerr == nil {
			f.Add(footer)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = decodeFooter(data, nil)
	})
}

// FuzzDecodeShardedIndex fuzzes the v4 sharded index metadata-prefix and full
// object decoders (header, sparse directory, bucket pages).
func FuzzDecodeShardedIndex(f *testing.F) {
	doc := indexCodecBenchDoc(24)
	if wire, err := encodeIndexPayload(doc); err == nil {
		f.Add(wire)
		if prefix, perr := parseIndexPrefix(wire); perr == nil {
			f.Add(wire[:prefix.prefixLen])
			for _, n := range []int{0, 8, indexHeaderSize - 1, indexHeaderSize, len(wire) / 2, len(wire) - 1} {
				if n > 0 && n < len(wire) {
					f.Add(wire[:n])
				}
			}
			if len(prefix.pages) > 0 {
				page := prefix.pages[0]
				f.Add(wire[page.offset : page.offset+int64(page.storedLen)])
			}
		}
		f.Add(append(append([]byte(nil), wire...), 0))
	}
	f.Add([]byte(indexFormatMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		prefix, err := parseIndexPrefix(data)
		if err != nil {
			return
		}
		// Prefix-only buffers parse successfully; full objects decode and
		// round-trip deterministically.
		if int64(len(data)) != prefix.objectEnd() {
			return
		}
		doc, derr := decodeIndexBinary(data)
		if derr != nil {
			return
		}
		_ = validateIndexDoc(doc)
		again, eerr := encodeIndexBinary(*doc)
		if eerr != nil {
			t.Fatalf("decoded sharded doc failed to re-encode: %v", eerr)
		}
		if _, derr2 := decodeIndexBinary(again); derr2 != nil {
			t.Fatalf("re-encoded sharded doc failed to decode: %v", derr2)
		}
	})
}

// FuzzDecodeShardedIndexPage fuzzes the per-bucket page decoder directly (zstd
// frame + page header + pack/entry records).
func FuzzDecodeShardedIndexPage(f *testing.F) {
	h := func(tag string) string {
		sum := blake3.Sum256([]byte(tag))
		return "2a" + fmt.Sprintf("%x", sum[1:])
	}
	entries := []Entry{
		{Key: LogicalKey(KindCommit, h("a")), Kind: KindCommit, Hash: h("a"), Offset: PackHeaderLen, StoredLen: 10, RawLen: 10},
		{Key: LogicalKey(KindManifest, h("b")), Kind: KindManifest, Hash: h("b"), Offset: PackHeaderLen + 10, StoredLen: 10, RawLen: 20},
		{Key: LogicalKey(KindFileContent, h("c")), Kind: KindFileContent, Hash: h("c"), Offset: PackHeaderLen + 20, StoredLen: 16, RawLen: 32},
	}
	plain, perr := encodeIndexPage([]IndexPack{{
		PackHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PackSize: 1000, Entries: entries,
	}}, 0x2a)
	if perr == nil {
		if frame, cerr := zstdCompress(plain); cerr == nil {
			f.Add(frame)
			for _, n := range []int{1, len(frame) / 2, len(frame) - 1} {
				if n > 0 && n < len(frame) {
					f.Add(frame[:n])
				}
			}
		}
		rawFrame := func(b []byte) []byte {
			fr, _ := zstdCompress(b)
			return fr
		}
		f.Add(rawFrame(plain))
		if len(plain) > indexPageHeaderSize {
			mut := append([]byte(nil), plain...)
			mut[indexPageHeaderSize] = 0xff
			f.Add(rawFrame(mut))
		}
	}
	f.Add([]byte("garbage"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		meta := indexPageMeta{bucket: 0x2a, storedLen: len(data), rawLen: len(plain)}
		packs, err := decodeIndexPage(data, meta)
		if err != nil {
			return
		}
		again, eerr := encodeIndexPage(packs, 0x2a)
		if eerr != nil {
			t.Fatalf("decoded index page failed to re-encode: %v", eerr)
		}
		frame, cerr := zstdCompress(again)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if _, derr := decodeIndexPage(frame, indexPageMeta{bucket: 0x2a, storedLen: len(frame), rawLen: len(again)}); derr != nil {
			t.Fatalf("re-encoded index page failed to decode: %v", derr)
		}
	})
}
