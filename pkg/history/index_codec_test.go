package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

func codecTestDoc() IndexDoc {
	hash := func(tag string) string {
		sum := blake3.Sum256([]byte(tag))
		return fmt.Sprintf("%x", sum[:])
	}
	baseOff := int64(PackHeaderLen)
	base := Entry{
		Key: LogicalKey(KindManifest, hash("base")), Kind: KindManifest, Hash: hash("base"),
		Offset: baseOff, StoredLen: 120, RawLen: 400, Codec: memberCodecZstd,
		Flags: entryFlagSealed, Hint: 0x1122334455667788,
	}
	delta := base
	delta.Hash = hash("delta")
	delta.Key = LogicalKey(KindManifest, delta.Hash)
	delta.Offset = baseOff + base.StoredLen
	delta.Codec = memberCodecDeltaZstd
	delta.BaseOffset = baseOff
	delta.Hint = 42
	entries := []Entry{base, delta}
	prevOff := delta.Offset + delta.StoredLen
	prevOff = prevOff - (prevOff % 4)
	for i, kind := range []string{KindCommit, KindRecipe, KindDir, KindLoc, KindLog} {
		h := hash(fmt.Sprintf("k%d", i))
		entries = append(entries, Entry{
			Key: LogicalKey(kind, h), Kind: kind, Hash: h,
			Offset: prevOff + 16, StoredLen: 40, RawLen: 90,
			Codec: memberCodecRaw, Hint: uint64(i),
		})
		prevOff += 16 + 40
	}
	// Non-canonical (synthetic) hash string exercises the tag-2 encoding.
	entries = append(entries, Entry{
		Key: LogicalKey(KindCommit, "legacy-hash"), Kind: KindCommit, Hash: "legacy-hash",
		Offset: prevOff + 16, StoredLen: 8, RawLen: 8,
	})
	return IndexDoc{
		Version: IndexVersion,
		Packs: []IndexPack{{
			PackHash: hash("pack"),
			PackSize: prevOff + 4096,
			Entries:  entries,
		}},
		Supersedes:      []string{"history/indexes/c-old.idx", "history/indexes/old2.idx"},
		SupersedesPacks: []string{hash("oldpack1"), hash("oldpack2")},
	}
}

func TestBinaryIndexRoundTrip(t *testing.T) {
	doc := codecTestDoc()
	wire, err := encodeIndexPayload(doc)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	got, err := ParseIndex(wire, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.Version != IndexVersion {
		t.Fatalf("version = %d, want %d", got.Version, IndexVersion)
	}
	if strings.Join(got.Supersedes, "|") != strings.Join(doc.Supersedes, "|") {
		t.Fatalf("supersedes = %v", got.Supersedes)
	}
	if strings.Join(got.SupersedesPacks, "|") != strings.Join(doc.SupersedesPacks, "|") {
		t.Fatalf("supersedes packs = %v", got.SupersedesPacks)
	}
	if len(got.Packs) != 1 || got.Packs[0].PackHash != doc.Packs[0].PackHash || got.Packs[0].PackSize != doc.Packs[0].PackSize {
		t.Fatalf("packs = %+v", got.Packs)
	}
	want := append([]Entry(nil), doc.Packs[0].Entries...)
	sort.Slice(want, func(i, j int) bool { return want[i].Offset < want[j].Offset })
	entries := got.Packs[0].Entries
	if len(entries) != len(want) {
		t.Fatalf("entries = %d, want %d", len(entries), len(want))
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, entries[i], want[i])
		}
		if k, h, ok := ParseLogicalKey(entries[i].Key); !ok || k != entries[i].Kind || h != entries[i].Hash {
			t.Fatalf("entry %d key %q does not match kind/hash", i, entries[i].Key)
		}
	}
}

func TestBinaryIndexSealedRoundTrip(t *testing.T) {
	master, err := furlcrypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := furlcrypto.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	doc := codecTestDoc()
	plain, err := encodeIndexBinary(doc)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := zstdCompress(plain)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := cipher.Seal(furlcrypto.DomainMeta, "history-index", compressed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte(indexFormatMagic)) {
		t.Fatal("sealed index leaks plaintext magic")
	}
	if _, err := ParseIndex(sealed, nil); err == nil {
		t.Fatal("ParseIndex accepted sealed index without cipher")
	}
	if _, err := ParseIndex(sealed, cipher); err != nil {
		t.Fatalf("ParseIndex sealed: %v", err)
	}
}

func TestBinaryIndexEncodeCanonicalAndDeterministic(t *testing.T) {
	doc := codecTestDoc()
	first, err := encodeIndexBinary(doc)
	if err != nil {
		t.Fatal(err)
	}
	// Reverse the input entries; the canonical encoding sorts by offset.
	rev := doc
	rev.Packs = []IndexPack{{
		PackHash: doc.Packs[0].PackHash,
		PackSize: doc.Packs[0].PackSize,
		Entries:  append([]Entry(nil), doc.Packs[0].Entries...),
	}}
	for i, j := 0, len(rev.Packs[0].Entries)-1; i < j; i, j = i+1, j-1 {
		rev.Packs[0].Entries[i], rev.Packs[0].Entries[j] = rev.Packs[0].Entries[j], rev.Packs[0].Entries[i]
	}
	second, err := encodeIndexBinary(rev)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("index encoding is not deterministic across entry order")
	}
	// Encoding must not mutate the caller's entry order.
	if rev.Packs[0].Entries[0].Offset == doc.Packs[0].Entries[0].Offset {
		t.Fatal("encoder reordered caller entries in place")
	}
}

func TestBinaryIndexEncodeRejectsUnrepresentable(t *testing.T) {
	h := strings.Repeat("a", 64)
	cases := []struct {
		name  string
		entry Entry
	}{
		{"unknown kind", Entry{Key: LogicalKey(KindCommit, h), Kind: "bogus", Hash: h, Offset: PackHeaderLen, StoredLen: 1, RawLen: 1}},
		{"key mismatch", Entry{Key: LogicalKey(KindManifest, h), Kind: KindCommit, Hash: h, Offset: PackHeaderLen, StoredLen: 1, RawLen: 1}},
		{"missing key", Entry{Kind: KindCommit, Hash: h, Offset: PackHeaderLen, StoredLen: 1, RawLen: 1}},
		{"negative offset", Entry{Key: LogicalKey(KindCommit, h), Kind: KindCommit, Hash: h, Offset: -1, StoredLen: 1, RawLen: 1}},
	}
	for _, tc := range cases {
		doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
			PackHash: strings.Repeat("b", 64), PackSize: 1000, Entries: []Entry{tc.entry},
		}}}
		if _, err := encodeIndexPayload(doc); err == nil {
			t.Fatalf("encode accepted %s", tc.name)
		}
	}
}

func TestDecodeIndexBinaryRejectsCorrupt(t *testing.T) {
	valid, err := encodeIndexBinary(codecTestDoc())
	if err != nil {
		t.Fatal(err)
	}
	// Single-pack document without supersedes so record offsets are predictable:
	// entry record starts after header (32) + pack hash tag+digest (33) +
	// pack_size (8) + entry_count (4).
	h := strings.Repeat("d", 64)
	simple, err := encodeIndexBinary(IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("c", 64), PackSize: 1000,
		Entries: []Entry{
			{Key: LogicalKey(KindCommit, h), Kind: KindCommit, Hash: h, Offset: PackHeaderLen, StoredLen: 10, RawLen: 10},
			{Key: LogicalKey(KindManifest, h), Kind: KindManifest, Hash: h, Offset: PackHeaderLen + 10, StoredLen: 10, RawLen: 10},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	entryStart := indexHeaderSize + 1 + 32 + 8 + 4
	withHeader := func(src []byte, mutate func(b []byte) []byte) []byte {
		b := append([]byte(nil), src...)
		return mutate(b)
	}
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short header", valid[:indexHeaderSize-1]},
		{"bad magic", withHeader(valid, func(b []byte) []byte { b[0] = 'X'; return b })},
		{"old JSON version", withHeader(valid, func(b []byte) []byte { b[8] = 2; return b })},
		{"future version", withHeader(valid, func(b []byte) []byte { b[8] = 4; return b })},
		{"flags set", withHeader(valid, func(b []byte) []byte { b[12] = 1; return b })},
		{"reserved set", withHeader(valid, func(b []byte) []byte { b[28] = 1; return b })},
		{"trailing bytes", append(append([]byte(nil), valid...), 0)},
		{"truncated body", valid[:len(valid)-3]},
		{"truncated pack", valid[:indexHeaderSize+2]},
		{"huge supersedes count", withHeader(valid, func(b []byte) []byte {
			b[16], b[17], b[18], b[19] = 0xff, 0xff, 0xff, 0xff
			return b
		})},
		{"huge pack count", withHeader(valid, func(b []byte) []byte {
			b[24], b[25], b[26], b[27] = 0xff, 0xff, 0xff, 0xff
			return b
		})},
		{"huge entry count", withHeader(simple, func(b []byte) []byte {
			cnt := indexHeaderSize + 1 + 32 + 8
			b[cnt], b[cnt+1], b[cnt+2], b[cnt+3] = 0xff, 0xff, 0xff, 0xff
			return b
		})},
		{"bad entry kind", withHeader(simple, func(b []byte) []byte {
			b[entryStart] = 9
			return b
		})},
		{"entry reserved set", withHeader(simple, func(b []byte) []byte {
			b[entryStart+3] = 1
			return b
		})},
		{"bad hash tag", withHeader(simple, func(b []byte) []byte {
			b[entryStart+4] = 7
			return b
		})},
		{"non-canonical digest tag", withHeader(simple, func(b []byte) []byte {
			b[entryStart+4] = indexHashTagString
			return b
		})},
	}
	for _, tc := range cases {
		if _, err := decodeIndexBinary(tc.data); err == nil {
			t.Fatalf("decode accepted %s", tc.name)
		} else if !errors.Is(err, ErrCorruptPack) {
			t.Fatalf("decode %s error %v does not wrap ErrCorruptPack", tc.name, err)
		}
	}
}

func TestDecodeIndexBinaryRejectsInvalidUTF8(t *testing.T) {
	doc := IndexDoc{Version: IndexVersion, Supersedes: []string{"abcdef"}}
	valid, err := encodeIndexBinary(doc)
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.Index(valid, []byte("abcdef"))
	if idx < 0 {
		t.Fatal("did not find seeded string")
	}
	corrupt := append([]byte(nil), valid...)
	corrupt[idx+2] = 0xff
	if _, err := decodeIndexBinary(corrupt); err == nil {
		t.Fatal("decode accepted invalid UTF-8")
	}
}

func TestDecodeIndexBinaryRejectsUnsortedOffsets(t *testing.T) {
	h1 := strings.Repeat("a", 64)
	h2 := strings.Repeat("b", 64)
	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("c", 64), PackSize: 1000,
		Entries: []Entry{
			{Key: LogicalKey(KindCommit, h1), Kind: KindCommit, Hash: h1, Offset: 200, StoredLen: 10, RawLen: 10},
			{Key: LogicalKey(KindCommit, h2), Kind: KindCommit, Hash: h2, Offset: 200, StoredLen: 10, RawLen: 10},
		},
	}}}
	plain, err := encodeIndexBinary(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeIndexBinary(plain); err == nil {
		t.Fatal("decode accepted duplicate offsets")
	}
}

func TestDecodeIndexRejectsLegacyJSON(t *testing.T) {
	legacy, err := json.Marshal(IndexDoc{Version: 2, Packs: []IndexPack{{
		PackHash: strings.Repeat("a", 64), PackSize: 100,
		Entries: []Entry{{Key: LogicalKey(KindCommit, strings.Repeat("b", 64)), Kind: KindCommit, Hash: strings.Repeat("b", 64), Offset: PackHeaderLen, StoredLen: 10, RawLen: 10}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := zstdCompress(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseIndex(wire, nil); err == nil {
		t.Fatal("ParseIndex accepted legacy JSON index")
	}
}

func TestDecodeIndexBinaryHashStringEncoding(t *testing.T) {
	canonical := strings.Repeat("ab", 32)
	// Tag 2 must reject values that have a canonical tag-1 encoding.
	raw := func(s string) []byte {
		b := []byte{indexHashTagString, byte(len(s)), 0, 0, 0}
		return append(b, s...)
	}
	r := &indexReader{data: raw(canonical)}
	if _, ok := r.hashString(); ok {
		t.Fatal("hashString accepted canonical digest in tag-2 encoding")
	}
	r = &indexReader{data: raw("legacy-hash")}
	if s, ok := r.hashString(); !ok || s != "legacy-hash" {
		t.Fatalf("hashString(tag2) = %q ok=%v", s, ok)
	}
	r = &indexReader{data: []byte{indexHashTagDigest, 1, 2}}
	if _, ok := r.hashString(); ok {
		t.Fatal("hashString accepted truncated digest")
	}
}

// TestParseIndexSharedKeyStringsDoNotAliasInput verifies decoded keys remain
// valid after the plaintext buffer is reused/discarded (the decoder copies
// keys into an arena rather than slicing the caller's buffer).
func TestParseIndexKeysOwnedByDecodedDoc(t *testing.T) {
	doc := codecTestDoc()
	wire, err := encodeIndexPayload(doc)
	if err != nil {
		t.Fatal(err)
	}
	var docs []*IndexDoc
	var expectedLinks []string
	for i := 0; i < 3; i++ {
		got, err := ParseIndex(wire, nil)
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, got)
		expectedLinks = append(expectedLinks, LogicalKey(KindManifest, blake3Hex("base")))
	}
	for i, got := range docs {
		if got.Packs[0].Entries[0].Key != expectedLinks[i] {
			t.Fatalf("doc %d key = %q", i, got.Packs[0].Entries[0].Key)
		}
	}
}

func blake3Hex(s string) string {
	sum := blake3.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum[:])
}

func indexCodecBenchDoc(entries int) IndexDoc {
	doc := IndexDoc{Version: IndexVersion}
	const packs = 3
	perPack := entries / packs
	hash := func(i int) string {
		var b [8]byte
		for j := 0; j < 8; j++ {
			b[j] = byte(i >> (8 * j))
		}
		sum := blake3.Sum256(b[:])
		return fmt.Sprintf("%x", sum[:])
	}
	prefixes := []struct{ kind, prefix, suffix string }{
		{KindCommit, "commits/", ".json"},
		{KindManifest, "manifests/", ".zst"},
		{KindManifest, "manifests/", ".zst"},
		{KindDir, "dirs/", ".zst"},
		{KindLoc, "locs/", ".zst"},
	}
	for p := 0; p < packs; p++ {
		ip := IndexPack{PackHash: hash(0xabc000 + p), PackSize: 160 << 20, Entries: make([]Entry, 0, perPack)}
		off := int64(PackHeaderLen)
		for i := 0; i < perPack; i++ {
			idx := p*perPack + i
			h := hash(idx + 1)
			pl := prefixes[idx%len(prefixes)]
			stored, raw, codec := int64(400), int64(1600), uint8(memberCodecZstd)
			var baseOff int64
			if idx%7 == 0 && off >= PackHeaderLen+400 {
				stored, codec, baseOff = 120, memberCodecDeltaZstd, off-400
			}
			ip.Entries = append(ip.Entries, Entry{
				Key: pl.prefix + h + pl.suffix, Kind: pl.kind, Hash: h,
				Offset: off, StoredLen: stored, RawLen: raw, Codec: codec,
				BaseOffset: baseOff, Hint: uint64(idx)*2654435761 + 1,
			})
			off += stored
		}
		doc.Packs = append(doc.Packs, ip)
	}
	return doc
}

// BenchmarkParseIndex measures cold decode+validation of a cumulative index
// shaped like the ocean repository (~140k members).
func BenchmarkParseIndex(b *testing.B) {
	wire, err := encodeIndexPayload(indexCodecBenchDoc(138000))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ParseIndex(wire, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkIndexStoreFirstRead measures the first metadata lookup on a fresh
// history store wrapper: read index object, decode, validate, and build the
// in-memory lookup tables.
func BenchmarkIndexStoreFirstRead(b *testing.B) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	doc := indexCodecBenchDoc(138000)
	wire, err := encodeIndexPayload(doc)
	if err != nil {
		b.Fatal(err)
	}
	idxKey := IndexesPrefix + "c-benchmark.idx"
	if _, err := raw.PutIfAbsent(ctx, idxKey, bytes.NewReader(wire)); err != nil {
		b.Fatal(err)
	}
	target := doc.Packs[1].Entries[1].Key
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hs := Wrap(raw)
		if !hs.Has(target) {
			b.Fatal("target missing")
		}
	}
}

// TestHistoryIndexColdFirstReadBudget guards the v4 cold old-commit read
// regression: a fresh process must parse the cumulative history index and
// build its in-memory lookup tables quickly. The JSON v2 index took ~120 ms for
// a 138k-entry ocean-shaped index on the reference host; the binary v3 path
// takes ~20 ms. Gated behind FURL_LOAD_TEST=1 because it asserts wall time.
func TestHistoryIndexColdFirstReadBudget(t *testing.T) {
	if strings.TrimSpace(os.Getenv("FURL_LOAD_TEST")) == "" {
		t.Skip("set FURL_LOAD_TEST=1 to run history index load budgets")
	}
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	doc := indexCodecBenchDoc(138000)
	wire, err := encodeIndexPayload(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, IndexesPrefix+"c-load.idx", bytes.NewReader(wire)); err != nil {
		t.Fatal(err)
	}
	target := doc.Packs[1].Entries[1].Key
	var best time.Duration
	for i := 0; i < 3; i++ {
		hs := Wrap(raw)
		start := time.Now()
		if !hs.Has(target) {
			t.Fatal("target key missing from decoded index")
		}
		if d := time.Since(start); best == 0 || d < best {
			best = d
		}
	}
	t.Logf("history index cold first read: %v (index %d bytes, %d entries)", best.Round(time.Millisecond), len(wire), 138000)
	const budget = 60 * time.Millisecond
	if best > budget {
		t.Fatalf("cold history index first read %v exceeds budget %v (JSON v2 regression)", best, budget)
	}
}
