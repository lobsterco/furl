package history

// Canonical binary encoding for sharded history metadata indexes
// (history/indexes/, FURLHIDX v5; see docs/15-sharded-history-index.md).
//
// Why sharded: a cumulative compacted index for a large repository lists every
// history member (~160k entries / ~7.6 MB compressed in the ocean repo), and
// every cold process used to download and decode the whole document before it
// could resolve a single old-commit metadata read. v4 splits index entries
// into 256 bucket pages addressed by a small sparse directory in a metadata
// prefix, so a cold reader range-reads the prefix plus only the bucket page(s)
// it needs and never touches the rest of the object. There is no cross-request
// cache: page reads are pure functions of (index key, bucket).
//
// Hash strings (pack hashes and entry hashes) use the same canonical encoding
// as the manifest codec (docs/03):
//
//	u8 tag
//	  0 = empty string
//	  1 = 32 raw digest bytes (canonical lowercase 64-char hex on the Go side)
//	  2 = u32 len + raw UTF-8 string (only for non-canonical/synthetic values)
//
// Tag 2 must never contain a value that would encode as tag 1 (decoders reject
// that) so every value has exactly one canonical encoding. Entry keys are not
// stored: they are a pure function of (kind, hash) via LogicalKey, so decoders
// reconstruct them (validating the derivation against ParseLogicalKey) and
// slice Hash out of the reconstructed key.
//
// Wire object layout for unencrypted repositories (encrypted repositories seal
// this whole object with DomainMeta/"history-index" and set indexFlagsSealed;
// there are no ranged reads in that case):
//
//	offset size  field
//	0      8     magic "FURLHIDX"
//	8      4     format version (u32 = IndexVersion = 5)
//	12     4     flags (bit0 = sealed-whole; other bits must be zero)
//	16     4     bucket_count (u32 = 256)
//	20     4     supersedes_count (u32)
//	24     4     supersedes_packs_count (u32)
//	28     4     page_count (u32, non-empty buckets)
//	32     8     directory_offset (u64)
//	40     4     directory_len (u32 = page_count * 18)
//	44     4     reserved (must be zero)
//	48     ...   supersedes_count strings (u32 len + UTF-8 bytes)
//	...          supersedes_packs_count strings
//	directory_offset: page_count directory records sorted by bucket ascending
//	               (18 bytes each):
//	                 u16 bucket (0..255)
//	                 u64 page_offset (absolute object offset)
//	                 u32 stored_len (zstd frame length)
//	                 u32 raw_len (decoded page payload length)
//	...          pages: one independent zstd frame per directory record,
//	               contiguous immediately after the directory
//
// The metadata prefix is the contiguous range
// [0, directory_offset+directory_len); supersedes strings sit before the
// directory so one small range GET yields everything needed to decide whether
// a document is superseded and where its bucket pages live. The object is not
// zstd-wrapped as a whole; only bucket pages are compressed so each page
// decodes independently.
//
// Page payload layout (before zstd framing):
//
//	offset size  field
//	0      8     magic "FURLIDXP"
//	8      4     page version (u32 = 1)
//	12     2     bucket (u16, matches the directory record)
//	14     2     reserved (must be zero)
//	16     4     pack_count (u32)
//	20     4     reserved (must be zero)
//	24     ...   pack_count pack records restricted to that bucket:
//	               hash-string pack_hash
//	               u64 pack_size (int64)
//	               u32 entry_count
//	               entry_count entry records sorted by offset ascending
//	                 (offsets strictly increasing; overlapping/duplicate
//	                 offsets are rejected by the decoder)
//
// Entry record:
//
//	               u8 kind (0 commit, 1 manifest, 2 recipe, 6 filecontent,
//	                          3 dir, 4 loc, 5 log)
//	               u8 codec (Entry.Codec)
//	               u8 flags (Entry.Flags)
//	               u8 reserved (must be zero)
//	               hash-string hash
//	               uvarint offset
//	               uvarint stored_len
//	               uvarint raw_len
//	               uvarint base_offset
//	               u64 hint
//
// Bucket assignment: bucket = first two hex nibbles of the entry hash when the
// hash starts with two hex characters (every canonical digest does), else the
// first byte of blake3(hash) for non-canonical synthetic hashes. The bucket is
// a pure function of the hash so lookups never need an index scan.
//
// All counts are validated against remaining input before allocation, trailing
// bytes are rejected, and every string is UTF-8 validated. The public
// ParseIndex clones no input views: keys live in a per-decode arena.

import (
	"container/heap"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"unicode/utf8"
	"unsafe"

	"github.com/zeebo/blake3"
)

const (
	indexFormatMagic = "FURLHIDX"
	indexHeaderSize  = 48

	// indexBucketCount is fixed by the v4 layout; the directory is sparse and
	// records only non-empty buckets.
	indexBucketCount = 256
	indexDirRecord   = 18 // u16 bucket + u64 offset + u32 stored + u32 raw

	indexFlagsSealed = 1

	indexPageMagic      = "FURLIDXP"
	indexPageVersion    = 1
	indexPageHeaderSize = 24

	indexKindCommit      = 0
	indexKindManifest    = 1
	indexKindRecipe      = 2
	indexKindDir         = 3
	indexKindLoc         = 4
	indexKindLog         = 5
	indexKindFileContent = 6

	indexHashTagEmpty  = 0
	indexHashTagDigest = 1
	indexHashTagString = 2

	maxIndexObjectBytes = 1 << 30
	maxIndexPageRaw     = 256 << 20

	// Minimum encoded sizes used only to bound counts before allocation.
	// Kind+codec+flags+reserved (4) + empty hash tag (1) + five 1-byte
	// uvarints (offset, stored_len, raw_len, base_offset) (4) + hint (8).
	minIndexEntryBytes = 17
	minIndexPackBytes  = 1 + 8 + 4 // empty hash tag + pack_size + entry_count
	minIndexStringSize = 4
)

func indexKindCode(kind string) (uint8, bool) {
	switch kind {
	case KindCommit:
		return indexKindCommit, true
	case KindManifest:
		return indexKindManifest, true
	case KindRecipe:
		return indexKindRecipe, true
	case KindFileContent:
		return indexKindFileContent, true
	case KindDir:
		return indexKindDir, true
	case KindLoc:
		return indexKindLoc, true
	case KindLog:
		return indexKindLog, true
	}
	return 0, false
}

func indexKindString(code uint8) (string, bool) {
	switch code {
	case indexKindCommit:
		return KindCommit, true
	case indexKindManifest:
		return KindManifest, true
	case indexKindRecipe:
		return KindRecipe, true
	case indexKindFileContent:
		return KindFileContent, true
	case indexKindDir:
		return KindDir, true
	case indexKindLoc:
		return KindLoc, true
	case indexKindLog:
		return KindLog, true
	}
	return "", false
}

// indexKeyLayout returns the logical key prefix/suffix for a kind. It mirrors
// LogicalKey without allocating.
func indexKeyLayout(kind string) (prefix, suffix string, ok bool) {
	switch kind {
	case KindCommit:
		return commitKeyPrefix, "", true
	case KindManifest:
		return "manifests/", ".zst", true
	case KindRecipe:
		return "manifests/", ".rcp", true
	case KindFileContent:
		return "files/", ".flc", true
	case KindDir:
		return "dirs/", ".zst", true
	case KindLoc:
		return "locs/", ".zst", true
	case KindLog:
		return "logs/", ".zst", true
	}
	return "", "", false
}

// indexStringArena bump-allocates key buffers and hex digests in large blocks
// so decoding does not allocate one string per entry. Returned strings are
// immutable views into blocks the GC keeps alive while any string points at
// them.
type indexStringArena struct {
	cur  []byte
	size int
}

const (
	indexArenaBlock    = 1 << 20
	indexArenaHexBlock = 64
)

func (a *indexStringArena) alloc(n int) []byte {
	if n == 0 {
		return nil
	}
	if a.size == 0 {
		a.size = indexArenaBlock
	}
	if cap(a.cur)-len(a.cur) < n {
		blockSize := a.size
		if n > blockSize {
			blockSize = n
		}
		a.cur = make([]byte, 0, blockSize)
	}
	start := len(a.cur)
	a.cur = a.cur[:start+n]
	return a.cur[start : start+n : start+n]
}

func indexBytesView(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func indexDecodeCanonicalHash(s string) ([32]byte, bool) {
	var out [32]byte
	if len(s) != 64 {
		return out, false
	}
	for i := 0; i < 32; i++ {
		hi, ok := indexHexNibble(s[2*i])
		if !ok {
			return out, false
		}
		lo, ok := indexHexNibble(s[2*i+1])
		if !ok {
			return out, false
		}
		out[i] = hi<<4 | lo
	}
	return out, true
}

func indexHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

// logicalBucket maps an entry hash to its v4 index bucket. Canonical digests
// use their first two hex nibbles (uniform, allocation-free); synthetic
// non-hex hashes fall back to a deterministic digest byte.
func logicalBucket(hash string) uint16 {
	if len(hash) >= 2 {
		hi, ok1 := indexHexNibble(hash[0])
		lo, ok2 := indexHexNibble(hash[1])
		if ok1 && ok2 {
			return uint16(hi)<<4 | uint16(lo)
		}
	}
	sum := blake3.Sum256([]byte(hash))
	return uint16(sum[0])
}

type indexWriter struct {
	buf []byte
}

func (w *indexWriter) u8(v uint8)   { w.buf = append(w.buf, v) }
func (w *indexWriter) u16(v uint16) { w.buf = binary.LittleEndian.AppendUint16(w.buf, v) }
func (w *indexWriter) u32(v uint32) { w.buf = binary.LittleEndian.AppendUint32(w.buf, v) }
func (w *indexWriter) u64(v uint64) { w.buf = binary.LittleEndian.AppendUint64(w.buf, v) }
func (w *indexWriter) str(s string) {
	w.u32(uint32(len(s)))
	w.buf = append(w.buf, s...)
}

func (w *indexWriter) hashString(s string) error {
	if s == "" {
		w.u8(indexHashTagEmpty)
		return nil
	}
	if d, ok := indexDecodeCanonicalHash(s); ok {
		w.u8(indexHashTagDigest)
		w.buf = append(w.buf, d[:]...)
		return nil
	}
	if len(s) > math.MaxUint32 || !utf8.ValidString(s) {
		return fmt.Errorf("history: invalid hash string")
	}
	w.u8(indexHashTagString)
	w.str(s)
	return nil
}

func indexAppendUvarint(buf []byte, v uint64) []byte {
	return binary.AppendUvarint(buf, v)
}

// sortEntryOrder stably orders entry indices by (offset, key).
func sortEntryOrder(entries []Entry, order []int) {
	if len(order) < 2 {
		return
	}
	sort.SliceStable(order, func(a, b int) bool {
		ea, eb := &entries[order[a]], &entries[order[b]]
		if ea.Offset != eb.Offset {
			return ea.Offset < eb.Offset
		}
		return ea.Key < eb.Key
	})
}

// encodeIndexPage encodes one bucket page payload (before zstd framing).
// Callers pass packs already restricted to bucket, sorted by pack hash, with
// entries clamped to that bucket. Entries are written sorted by offset to keep
// the record order canonical without mutating the caller's slices.
func encodeIndexPage(packs []IndexPack, bucket uint16) ([]byte, error) {
	if len(packs) > math.MaxUint32 {
		return nil, fmt.Errorf("history: index page has too many packs")
	}
	w := indexWriter{buf: make([]byte, 0, indexPageHeaderSize+256)}
	w.buf = append(w.buf, indexPageMagic...)
	w.u32(indexPageVersion)
	w.u16(bucket)
	w.u16(0) // reserved
	w.u32(uint32(len(packs)))
	w.u32(0) // reserved
	for i := range packs {
		p := &packs[i]
		if len(p.Entries) > math.MaxUint32 {
			return nil, fmt.Errorf("history: index pack has too many entries")
		}
		if err := w.hashString(p.PackHash); err != nil {
			return nil, err
		}
		w.u64(uint64(p.PackSize))
		w.u32(uint32(len(p.Entries)))
		order := make([]int, len(p.Entries))
		for j := range order {
			order[j] = j
		}
		sortEntryOrder(p.Entries, order)
		for _, j := range order {
			e := &p.Entries[j]
			if err := encodeIndexEntry(&w, e); err != nil {
				return nil, err
			}
		}
	}
	return w.buf, nil
}

func encodeIndexEntry(w *indexWriter, e *Entry) error {
	kindCode, ok := indexKindCode(e.Kind)
	if !ok {
		return fmt.Errorf("history: index entry %q has unknown kind %q", e.Key, e.Kind)
	}
	if e.Key != LogicalKey(e.Kind, e.Hash) {
		return fmt.Errorf("history: index entry key %q does not match kind/hash", e.Key)
	}
	w.u8(kindCode)
	w.u8(e.Codec)
	w.u8(e.Flags)
	w.u8(0) // reserved
	if err := w.hashString(e.Hash); err != nil {
		return err
	}
	if e.Offset < 0 || e.StoredLen < 0 || e.RawLen < 0 || e.BaseOffset < 0 {
		return fmt.Errorf("history: index entry %q has negative field", e.Key)
	}
	w.buf = indexAppendUvarint(w.buf, uint64(e.Offset))
	w.buf = indexAppendUvarint(w.buf, uint64(e.StoredLen))
	w.buf = indexAppendUvarint(w.buf, uint64(e.RawLen))
	w.buf = indexAppendUvarint(w.buf, uint64(e.BaseOffset))
	w.u64(e.Hint)
	return nil
}

type indexReader struct {
	data []byte
	pos  int
}

func (r *indexReader) remaining() int  { return len(r.data) - r.pos }
func (r *indexReader) need(n int) bool { return n >= 0 && n <= r.remaining() }
func (r *indexReader) u8() (uint8, bool) {
	if !r.need(1) {
		return 0, false
	}
	v := r.data[r.pos]
	r.pos++
	return v, true
}

func (r *indexReader) u16() (uint16, bool) {
	if !r.need(2) {
		return 0, false
	}
	v := binary.LittleEndian.Uint16(r.data[r.pos : r.pos+2])
	r.pos += 2
	return v, true
}

func (r *indexReader) u32() (uint32, bool) {
	if !r.need(4) {
		return 0, false
	}
	v := binary.LittleEndian.Uint32(r.data[r.pos : r.pos+4])
	r.pos += 4
	return v, true
}

func (r *indexReader) u64() (uint64, bool) {
	if !r.need(8) {
		return 0, false
	}
	v := binary.LittleEndian.Uint64(r.data[r.pos : r.pos+8])
	r.pos += 8
	return v, true
}

func (r *indexReader) uvarint() (uint64, bool) {
	if r.pos >= len(r.data) {
		return 0, false
	}
	v, n := binary.Uvarint(r.data[r.pos:])
	if n <= 0 {
		return 0, false
	}
	r.pos += n
	return v, true
}

func (r *indexReader) bytes(n int) ([]byte, bool) {
	if !r.need(n) {
		return nil, false
	}
	b := r.data[r.pos : r.pos+n]
	r.pos += n
	return b, true
}

// str returns a view into the input buffer; callers that retain it must copy.
func (r *indexReader) str() (string, bool) {
	n, ok := r.u32()
	if !ok {
		return "", false
	}
	b, ok := r.bytes(int(n))
	if !ok || !utf8.Valid(b) {
		return "", false
	}
	return indexBytesView(b), true
}

func (r *indexReader) hashString() (string, bool) {
	tag, ok := r.u8()
	if !ok {
		return "", false
	}
	switch tag {
	case indexHashTagEmpty:
		return "", true
	case indexHashTagDigest:
		b, ok := r.bytes(32)
		if !ok {
			return "", false
		}
		return hex.EncodeToString(b), true
	case indexHashTagString:
		s, ok := r.str()
		if !ok || s == "" {
			return "", false
		}
		if _, canonical := indexDecodeCanonicalHash(s); canonical {
			return "", false
		}
		return s, true
	}
	return "", false
}

// indexPageMeta is one sparse directory record.
type indexPageMeta struct {
	bucket    uint16
	offset    int64
	storedLen int
	rawLen    int
}

// indexPrefix is the self-contained metadata prefix of a v4 index object:
// header, supersedes lists, and the page directory.
type indexPrefix struct {
	flags           uint32
	supersedes      []string
	supersedesPacks []string
	pages           []indexPageMeta
	prefixLen       int64
}

func (p *indexPrefix) pageFor(bucket uint16) (indexPageMeta, bool) {
	if p == nil {
		return indexPageMeta{}, false
	}
	lo, hi := 0, len(p.pages)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if p.pages[mid].bucket < bucket {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(p.pages) && p.pages[lo].bucket == bucket {
		return p.pages[lo], true
	}
	return indexPageMeta{}, false
}

// parseIndexPrefix decodes and validates the metadata prefix. data must cover
// at least the header; when it covers the complete prefix, supersedes lists and
// the directory are decoded as well. full data that is shorter than the
// declared prefix length is rejected.
func parseIndexPrefix(data []byte) (*indexPrefix, error) {
	if len(data) < indexHeaderSize {
		return nil, fmt.Errorf("%w: index too small", ErrCorruptPack)
	}
	if string(data[:8]) != indexFormatMagic {
		return nil, fmt.Errorf("%w: bad index magic", ErrCorruptPack)
	}
	r := &indexReader{data: data, pos: 8}
	version, ok := r.u32()
	if !ok {
		return nil, fmt.Errorf("%w: truncated index header", ErrCorruptPack)
	}
	if version != IndexVersion {
		return nil, fmt.Errorf("%w: unsupported index version %d", ErrCorruptPack, version)
	}
	flags, ok1 := r.u32()
	bucketCount, ok2 := r.u32()
	supCount, ok3 := r.u32()
	supPackCount, ok4 := r.u32()
	pageCount, ok5 := r.u32()
	dirOffset, ok6 := r.u64()
	dirLen, ok7 := r.u32()
	reserved, ok8 := r.u32()
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return nil, fmt.Errorf("%w: truncated index header", ErrCorruptPack)
	}
	if flags&^uint32(indexFlagsSealed) != 0 {
		return nil, fmt.Errorf("%w: unsupported index flags %d", ErrCorruptPack, flags)
	}
	if bucketCount != indexBucketCount {
		return nil, fmt.Errorf("%w: unsupported index bucket count %d", ErrCorruptPack, bucketCount)
	}
	if reserved != 0 {
		return nil, fmt.Errorf("%w: index header reserved field set", ErrCorruptPack)
	}
	if pageCount > indexBucketCount {
		return nil, fmt.Errorf("%w: index page count %d exceeds buckets", ErrCorruptPack, pageCount)
	}
	if uint64(dirLen) != uint64(pageCount)*indexDirRecord {
		return nil, fmt.Errorf("%w: index directory length mismatch", ErrCorruptPack)
	}
	if dirOffset < indexHeaderSize || dirOffset > maxIndexObjectBytes {
		return nil, fmt.Errorf("%w: invalid index directory offset", ErrCorruptPack)
	}
	if uint64(supCount)+uint64(supPackCount) > (dirOffset-indexHeaderSize)/minIndexStringSize {
		return nil, fmt.Errorf("%w: index string counts exceed payload", ErrCorruptPack)
	}
	prefixLen := int64(dirOffset) + int64(dirLen)
	if prefixLen > maxIndexObjectBytes {
		return nil, fmt.Errorf("%w: index prefix too large", ErrCorruptPack)
	}
	if int64(len(data)) < prefixLen {
		return nil, fmt.Errorf("%w: truncated index prefix", ErrCorruptPack)
	}
	out := &indexPrefix{flags: flags, prefixLen: prefixLen}
	if supCount > 0 {
		out.supersedes = make([]string, supCount)
		for i := range out.supersedes {
			s, ok := r.str()
			if !ok {
				return nil, fmt.Errorf("%w: invalid index supersedes string", ErrCorruptPack)
			}
			out.supersedes[i] = string([]byte(s))
		}
	}
	if supPackCount > 0 {
		out.supersedesPacks = make([]string, supPackCount)
		for i := range out.supersedesPacks {
			s, ok := r.str()
			if !ok {
				return nil, fmt.Errorf("%w: invalid index supersedes pack string", ErrCorruptPack)
			}
			out.supersedesPacks[i] = string([]byte(s))
		}
	}
	if int64(r.pos) != int64(dirOffset) {
		return nil, fmt.Errorf("%w: index directory offset mismatch", ErrCorruptPack)
	}
	if pageCount > 0 {
		out.pages = make([]indexPageMeta, pageCount)
	}
	prevEnd := prefixLen
	for i := range out.pages {
		bucket, ok := r.u16()
		if !ok {
			return nil, fmt.Errorf("%w: truncated index directory", ErrCorruptPack)
		}
		offset, ok1 := r.u64()
		storedLen, ok2 := r.u32()
		rawLen, ok3 := r.u32()
		if !ok1 || !ok2 || !ok3 {
			return nil, fmt.Errorf("%w: truncated index directory", ErrCorruptPack)
		}
		if bucket >= indexBucketCount {
			return nil, fmt.Errorf("%w: index bucket %d out of range", ErrCorruptPack, bucket)
		}
		if i > 0 && bucket <= out.pages[i-1].bucket {
			return nil, fmt.Errorf("%w: index directory buckets not sorted", ErrCorruptPack)
		}
		if offset < uint64(prevEnd) || offset > maxIndexObjectBytes {
			return nil, fmt.Errorf("%w: index page offset out of range", ErrCorruptPack)
		}
		if storedLen == 0 || rawLen == 0 || rawLen > maxIndexPageRaw || storedLen > math.MaxUint32 {
			return nil, fmt.Errorf("%w: invalid index page lengths", ErrCorruptPack)
		}
		end := int64(offset) + int64(storedLen)
		if end < int64(offset) || end > maxIndexObjectBytes {
			return nil, fmt.Errorf("%w: index page exceeds object bounds", ErrCorruptPack)
		}
		if int64(offset) != prevEnd {
			return nil, fmt.Errorf("%w: index pages not contiguous", ErrCorruptPack)
		}
		out.pages[i] = indexPageMeta{bucket: uint16(bucket), offset: int64(offset), storedLen: int(storedLen), rawLen: int(rawLen)}
		prevEnd = end
	}
	if r.pos != int(dirOffset)+int(dirLen) {
		return nil, fmt.Errorf("%w: index directory trailing bytes", ErrCorruptPack)
	}
	return out, nil
}

// indexObjectEnd returns the end offset of the last page (== prefixLen for an
// empty directory).
func (p *indexPrefix) objectEnd() int64 {
	if p == nil || len(p.pages) == 0 {
		if p == nil {
			return 0
		}
		return p.prefixLen
	}
	last := p.pages[len(p.pages)-1]
	return last.offset + int64(last.storedLen)
}

// encodeShardedIndex encodes an IndexDoc into the canonical v4 wire layout.
// sealed records whether the object will be sealed as a whole (the encrypted
// repository path). It rejects documents whose entries cannot be represented
// canonically (unknown kind, or a key that is not LogicalKey(kind, hash));
// other structural validation happens in decoders so malformed payloads remain
// expressible for decoder tests.
func encodeShardedIndex(doc IndexDoc, sealed bool) ([]byte, error) {
	if len(doc.Supersedes) > math.MaxUint32 || len(doc.SupersedesPacks) > math.MaxUint32 {
		return nil, fmt.Errorf("history: index has too many supersedes records")
	}
	for _, s := range doc.Supersedes {
		if len(s) > math.MaxUint32 || !utf8.ValidString(s) {
			return nil, fmt.Errorf("history: invalid supersedes key")
		}
	}
	for _, s := range doc.SupersedesPacks {
		if len(s) > math.MaxUint32 || !utf8.ValidString(s) {
			return nil, fmt.Errorf("history: invalid supersedes pack")
		}
	}
	// Group entries by bucket deterministically. A pack record can appear in
	// several bucket pages; duplicate pack hashes in the input merge.
	type packAgg struct {
		size    int64
		entries []Entry
	}
	packsByHash := map[string]*packAgg{}
	var packOrder []string
	for i := range doc.Packs {
		p := &doc.Packs[i]
		if len(p.Entries) > math.MaxUint32 {
			return nil, fmt.Errorf("history: index pack has too many entries")
		}
		agg := packsByHash[p.PackHash]
		if agg == nil {
			agg = &packAgg{size: p.PackSize}
			packsByHash[p.PackHash] = agg
			packOrder = append(packOrder, p.PackHash)
		}
		if p.PackSize > agg.size {
			agg.size = p.PackSize
		}
		for j := range p.Entries {
			e := p.Entries[j]
			if _, ok := indexKindCode(e.Kind); !ok {
				return nil, fmt.Errorf("history: index entry %q has unknown kind %q", e.Key, e.Kind)
			}
			if e.Key != LogicalKey(e.Kind, e.Hash) {
				return nil, fmt.Errorf("history: index entry key %q does not match kind/hash", e.Key)
			}
			if e.Offset < 0 || e.StoredLen < 0 || e.RawLen < 0 || e.BaseOffset < 0 {
				return nil, fmt.Errorf("history: index entry %q has negative field", e.Key)
			}
			agg.entries = append(agg.entries, e)
		}
	}
	if len(packsByHash) > math.MaxUint32 {
		return nil, fmt.Errorf("history: index has too many packs")
	}
	sort.Strings(packOrder)
	// Build per-bucket pack lists. Entries within a pack keep all entries for
	// that bucket; they are sorted by offset by encodeIndexPage.
	type bucketData struct {
		packs []IndexPack
	}
	buckets := map[uint16]*bucketData{}
	hashes := make([]uint16, 0, indexBucketCount)
	for _, h := range packOrder {
		agg := packsByHash[h]
		perBucket := map[uint16][]Entry{}
		for _, e := range agg.entries {
			b := logicalBucket(e.Hash)
			perBucket[b] = append(perBucket[b], e)
		}
		bs := make([]uint16, 0, len(perBucket))
		for b := range perBucket {
			bs = append(bs, b)
		}
		sort.Slice(bs, func(i, j int) bool { return bs[i] < bs[j] })
		for _, b := range bs {
			bd := buckets[b]
			if bd == nil {
				bd = &bucketData{}
				buckets[b] = bd
				hashes = append(hashes, b)
			}
			bd.packs = append(bd.packs, IndexPack{
				PackHash: h,
				PackSize: agg.size,
				Entries:  perBucket[b],
			})
		}
	}
	sort.Slice(hashes, func(i, j int) bool { return hashes[i] < hashes[j] })
	if len(hashes) > indexBucketCount {
		return nil, fmt.Errorf("history: index page count exceeds buckets")
	}
	type encodedPage struct {
		bucket uint16
		frame  []byte
		rawLen int
	}
	pages := make([]encodedPage, 0, len(hashes))
	for _, b := range hashes {
		bd := buckets[b]
		sort.Slice(bd.packs, func(i, j int) bool { return bd.packs[i].PackHash < bd.packs[j].PackHash })
		for i := range bd.packs {
			seen := make(map[string]struct{}, len(bd.packs[i].Entries))
			for _, e := range bd.packs[i].Entries {
				if _, dup := seen[e.Key]; dup {
					return nil, fmt.Errorf("history: duplicate entry %q in index pack %s", e.Key, bd.packs[i].PackHash)
				}
				seen[e.Key] = struct{}{}
			}
		}
		plain, err := encodeIndexPage(bd.packs, b)
		if err != nil {
			return nil, err
		}
		if len(plain) > maxIndexPageRaw {
			return nil, fmt.Errorf("history: index page too large (%d bytes)", len(plain))
		}
		frame, err := zstdCompress(plain)
		if err != nil {
			return nil, err
		}
		if len(frame) > math.MaxUint32 {
			return nil, fmt.Errorf("history: compressed index page too large")
		}
		pages = append(pages, encodedPage{bucket: b, frame: frame, rawLen: len(plain)})
	}

	// Assemble header + supersedes strings + directory + pages.
	stringsLen := 0
	for _, s := range doc.Supersedes {
		stringsLen += 4 + len(s)
	}
	for _, s := range doc.SupersedesPacks {
		stringsLen += 4 + len(s)
	}
	dirOffset := int64(indexHeaderSize) + int64(stringsLen)
	dirLen := len(pages) * indexDirRecord
	prefixLen := dirOffset + int64(dirLen)
	if dirOffset > maxIndexObjectBytes || prefixLen > maxIndexObjectBytes {
		return nil, fmt.Errorf("history: index prefix too large")
	}
	pageCursor := prefixLen
	offsets := make([]int64, len(pages))
	for i, p := range pages {
		offsets[i] = pageCursor
		pageCursor += int64(len(p.frame))
		if pageCursor > maxIndexObjectBytes {
			return nil, fmt.Errorf("history: index object too large")
		}
	}
	w := indexWriter{buf: make([]byte, 0, int(pageCursor))}
	w.buf = append(w.buf, indexFormatMagic...)
	w.u32(uint32(doc.Version))
	flags := uint32(0)
	if sealed {
		flags = indexFlagsSealed
	}
	w.u32(flags)
	w.u32(indexBucketCount)
	w.u32(uint32(len(doc.Supersedes)))
	w.u32(uint32(len(doc.SupersedesPacks)))
	w.u32(uint32(len(pages)))
	w.u64(uint64(dirOffset))
	w.u32(uint32(dirLen))
	w.u32(0) // reserved
	for _, s := range doc.Supersedes {
		w.str(s)
	}
	for _, s := range doc.SupersedesPacks {
		w.str(s)
	}
	if len(w.buf) != int(dirOffset) {
		return nil, fmt.Errorf("history: internal index prefix size mismatch")
	}
	for i, p := range pages {
		w.u16(p.bucket)
		w.u64(uint64(offsets[i]))
		w.u32(uint32(len(p.frame)))
		w.u32(uint32(p.rawLen))
	}
	if len(w.buf) != int(prefixLen) {
		return nil, fmt.Errorf("history: internal index directory size mismatch")
	}
	for _, p := range pages {
		w.buf = append(w.buf, p.frame...)
	}
	return w.buf, nil
}

// encodeIndexBinary encodes an IndexDoc into the canonical v4 wire layout (not
// sealed). Kept as the codec-level encoder name used by codec tests/fuzz.
func encodeIndexBinary(doc IndexDoc) ([]byte, error) {
	return encodeShardedIndex(doc, false)
}

// encodeIndexPayload encodes an IndexDoc into the unsealed wire object.
func encodeIndexPayload(doc IndexDoc) ([]byte, error) {
	return encodeShardedIndex(doc, false)
}

// decodeIndexPage decodes one compressed bucket page and validates it
// structurally. It intentionally does not validate cross-page delta chains
// (bases can live in another bucket); full decodes run validateIndexDoc after
// merging all pages.
func decodeIndexPage(frame []byte, meta indexPageMeta) ([]IndexPack, error) {
	return decodeIndexPageWithArena(frame, meta, nil, false)
}

// decodeIndexPageWithArena decodes one page. skipEntryChecks is set by the
// full-object decoder, which runs validateIndexDoc over the merged per-pack
// entries afterwards (entry bounds/codec/delta/duplicate checks apply there);
// hot lazy page reads leave it false so a single page is fully validated in
// isolation.
func decodeIndexPageWithArena(frame []byte, meta indexPageMeta, shared *indexStringArena, skipEntryChecks bool) ([]IndexPack, error) {
	plain, err := zstdDecompress(frame)
	if err != nil {
		return nil, fmt.Errorf("%w: decode index page: %v", ErrCorruptPack, err)
	}
	if len(plain) != meta.rawLen {
		return nil, fmt.Errorf("%w: index page raw length %d != %d", ErrCorruptPack, len(plain), meta.rawLen)
	}
	if len(plain) < indexPageHeaderSize {
		return nil, fmt.Errorf("%w: index page too small", ErrCorruptPack)
	}
	if string(plain[:8]) != indexPageMagic {
		return nil, fmt.Errorf("%w: bad index page magic", ErrCorruptPack)
	}
	r := &indexReader{data: plain, pos: 8}
	version, ok := r.u32()
	if !ok || version != indexPageVersion {
		return nil, fmt.Errorf("%w: unsupported index page version", ErrCorruptPack)
	}
	bucket, ok1 := r.u16()
	reserved, ok2 := r.u16()
	packCount, ok3 := r.u32()
	reserved2, ok4 := r.u32()
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, fmt.Errorf("%w: truncated index page header", ErrCorruptPack)
	}
	if reserved != 0 || reserved2 != 0 {
		return nil, fmt.Errorf("%w: index page reserved field set", ErrCorruptPack)
	}
	if bucket != meta.bucket {
		return nil, fmt.Errorf("%w: index page bucket %d does not match directory bucket %d", ErrCorruptPack, bucket, meta.bucket)
	}
	if int64(packCount) > int64(r.remaining()/minIndexPackBytes) {
		return nil, fmt.Errorf("%w: index page pack count exceeds payload", ErrCorruptPack)
	}
	packs := make([]IndexPack, packCount)
	arena := shared
	if arena == nil {
		arena = &indexStringArena{}
	}
	for pi := range packs {
		p := &packs[pi]
		packHash, ok := r.hashString()
		if !ok {
			return nil, fmt.Errorf("%w: invalid index pack hash encoding", ErrCorruptPack)
		}
		if !isValidPackHash(packHash) {
			return nil, fmt.Errorf("%w: invalid index pack hash %q", ErrCorruptPack, packHash)
		}
		p.PackHash = packHash
		packSize, ok := r.u64()
		if !ok {
			return nil, fmt.Errorf("%w: truncated index pack record", ErrCorruptPack)
		}
		if packSize > math.MaxInt64 {
			return nil, fmt.Errorf("%w: index pack size overflow", ErrCorruptPack)
		}
		p.PackSize = int64(packSize)
		if p.PackSize < 0 {
			return nil, fmt.Errorf("%w: negative index pack size", ErrCorruptPack)
		}
		entryCount, ok := r.u32()
		if !ok {
			return nil, fmt.Errorf("%w: truncated index pack record", ErrCorruptPack)
		}
		if int64(entryCount)*minIndexEntryBytes > int64(r.remaining()) {
			return nil, fmt.Errorf("%w: index entry count exceeds payload", ErrCorruptPack)
		}
		p.Entries = make([]Entry, entryCount)
		var prevOffset, prevEnd int64 = -1, -1
		for ei := range p.Entries {
			e := &p.Entries[ei]
			if err := decodeIndexEntry(r, arena, e); err != nil {
				return nil, err
			}
			if !skipEntryChecks {
				if err := validateEntry(*e, p.PackSize); err != nil {
					return nil, err
				}
			}
			if logicalBucket(e.Hash) != meta.bucket {
				return nil, fmt.Errorf("%w: index entry %q not in bucket %d", ErrCorruptPack, e.Key, meta.bucket)
			}
			if ei > 0 && e.Offset <= prevOffset {
				return nil, fmt.Errorf("%w: index entries not sorted by offset", ErrCorruptPack)
			}
			if ei > 0 && prevEnd > e.Offset {
				return nil, fmt.Errorf("%w: overlapping index entry %q", ErrCorruptPack, e.Key)
			}
			prevOffset = e.Offset
			prevEnd = e.Offset + e.StoredLen
		}
		if !skipEntryChecks && len(p.Entries) > 1 {
			seen := make(map[string]struct{}, len(p.Entries))
			for i := range p.Entries {
				if _, dup := seen[p.Entries[i].Key]; dup {
					return nil, fmt.Errorf("%w: duplicate entry %q in index pack", ErrCorruptPack, p.Entries[i].Key)
				}
				seen[p.Entries[i].Key] = struct{}{}
			}
		}
	}
	if r.remaining() != 0 {
		return nil, fmt.Errorf("%w: trailing index page bytes (%d)", ErrCorruptPack, r.remaining())
	}
	return packs, nil
}

// decodeIndexEntry decodes one canonical entry record into e.
func decodeIndexEntry(r *indexReader, arena *indexStringArena, e *Entry) error {
	kindCode, ok1 := r.u8()
	codec, ok2 := r.u8()
	entryFlags, ok3 := r.u8()
	reserved, ok4 := r.u8()
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return fmt.Errorf("%w: truncated index entry", ErrCorruptPack)
	}
	if reserved != 0 {
		return fmt.Errorf("%w: index entry reserved byte set", ErrCorruptPack)
	}
	kind, ok := indexKindString(kindCode)
	if !ok {
		return fmt.Errorf("%w: unsupported index entry kind %d", ErrCorruptPack, kindCode)
	}
	prefix, suffix, ok := indexKeyLayout(kind)
	if !ok {
		return fmt.Errorf("%w: unsupported index entry kind %q", ErrCorruptPack, kind)
	}
	tag, ok := r.u8()
	if !ok {
		return fmt.Errorf("%w: truncated index entry hash", ErrCorruptPack)
	}
	var hash string
	switch tag {
	case indexHashTagEmpty:
		hash = ""
	case indexHashTagDigest:
		digest, ok := r.bytes(32)
		if !ok {
			return fmt.Errorf("%w: truncated index entry hash", ErrCorruptPack)
		}
		keyBytes := arena.alloc(len(prefix) + 64 + len(suffix))
		copy(keyBytes, prefix)
		hex.Encode(keyBytes[len(prefix):len(prefix)+64], digest)
		copy(keyBytes[len(prefix)+64:], suffix)
		key := indexBytesView(keyBytes)
		hash = key[len(prefix) : len(prefix)+64]
		e.Key = key
	case indexHashTagString:
		s, ok := r.str()
		if !ok {
			return fmt.Errorf("%w: invalid index entry hash string", ErrCorruptPack)
		}
		if _, canonical := indexDecodeCanonicalHash(s); canonical {
			return fmt.Errorf("%w: non-canonical index entry hash encoding", ErrCorruptPack)
		}
		hashBytes := arena.alloc(len(s))
		copy(hashBytes, s)
		hash = indexBytesView(hashBytes)
	default:
		return fmt.Errorf("%w: unsupported index hash tag %d", ErrCorruptPack, tag)
	}
	if e.Key == "" {
		keyBytes := arena.alloc(len(prefix) + len(hash) + len(suffix))
		copy(keyBytes, prefix)
		copy(keyBytes[len(prefix):], hash)
		copy(keyBytes[len(prefix)+len(hash):], suffix)
		e.Key = indexBytesView(keyBytes)
	}
	e.Kind = kind
	e.Hash = hash
	e.Codec = codec
	e.Flags = entryFlags
	offset, ok := r.uvarint()
	if !ok {
		return fmt.Errorf("%w: truncated index entry offset", ErrCorruptPack)
	}
	storedLen, ok := r.uvarint()
	if !ok {
		return fmt.Errorf("%w: truncated index entry length", ErrCorruptPack)
	}
	rawLen, ok := r.uvarint()
	if !ok {
		return fmt.Errorf("%w: truncated index entry length", ErrCorruptPack)
	}
	baseOffset, ok := r.uvarint()
	if !ok {
		return fmt.Errorf("%w: truncated index entry base offset", ErrCorruptPack)
	}
	hint, ok := r.u64()
	if !ok {
		return fmt.Errorf("%w: truncated index entry hint", ErrCorruptPack)
	}
	if offset > math.MaxInt64 || storedLen > math.MaxInt64 || rawLen > math.MaxInt64 || baseOffset > math.MaxInt64 {
		return fmt.Errorf("%w: index entry field overflow", ErrCorruptPack)
	}
	e.Offset = int64(offset)
	e.StoredLen = int64(storedLen)
	e.RawLen = int64(rawLen)
	e.BaseOffset = int64(baseOffset)
	e.Hint = hint
	return nil
}

// decodeIndexBinary decodes a complete, unsealed v4 index object into an
// IndexDoc without semantic cross-pack validation (callers run
// validateIndexDoc). Structural shape (magic/version/flags/reserved, bounded
// counts, UTF-8, page bounds/coverage, per-page ordering, trailing bytes) is
// validated here.
func decodeIndexBinary(data []byte) (*IndexDoc, error) {
	prefix, err := parseIndexPrefix(data)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != prefix.objectEnd() {
		if int64(len(data)) > prefix.objectEnd() {
			return nil, fmt.Errorf("%w: trailing index bytes (%d)", ErrCorruptPack, int64(len(data))-prefix.objectEnd())
		}
		return nil, fmt.Errorf("%w: truncated index object", ErrCorruptPack)
	}
	doc := &IndexDoc{Version: IndexVersion, Supersedes: prefix.supersedes, SupersedesPacks: prefix.supersedesPacks}
	if len(prefix.pages) == 0 {
		return doc, nil
	}
	arena := &indexStringArena{}
	runsByHash := map[string][][]Entry{}
	sizes := map[string]int64{}
	for _, meta := range prefix.pages {
		packs, perr := decodeIndexPageWithArena(data[meta.offset:meta.offset+int64(meta.storedLen)], meta, arena, true)
		if perr != nil {
			return nil, perr
		}
		for i := range packs {
			p := &packs[i]
			if len(p.Entries) > 0 {
				runsByHash[p.PackHash] = append(runsByHash[p.PackHash], p.Entries)
			}
			if p.PackSize > sizes[p.PackHash] {
				sizes[p.PackHash] = p.PackSize
			}
		}
	}
	packOrder := make([]string, 0, len(runsByHash))
	for h := range runsByHash {
		packOrder = append(packOrder, h)
	}
	sort.Strings(packOrder)
	doc.Packs = make([]IndexPack, 0, len(packOrder))
	for _, h := range packOrder {
		runs := runsByHash[h]
		total := 0
		for _, run := range runs {
			total += len(run)
		}
		entries, merr := mergeSortedEntryRuns(runs, total)
		if merr != nil {
			return nil, merr
		}
		doc.Packs = append(doc.Packs, IndexPack{PackHash: h, PackSize: sizes[h], Entries: entries})
	}
	return doc, nil
}

// entryRunHeap merges pre-sorted entry runs (one per bucket page/pack) in
// O(n log k) comparisons and one output copy, avoiding an O(n log n) sort that
// swaps large Entry structs. Adjacent equal offsets (corrupt duplicate records)
// are rejected by the caller.
type entryRunHeap []entryRun

type entryRun struct {
	entries []Entry
	pos     int
}

func (h entryRunHeap) Len() int { return len(h) }
func (h entryRunHeap) Less(i, j int) bool {
	a, b := h[i].entries[h[i].pos], h[j].entries[h[j].pos]
	if a.Offset != b.Offset {
		return a.Offset < b.Offset
	}
	return a.Key < b.Key
}
func (h entryRunHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *entryRunHeap) Push(x any)   { *h = append(*h, x.(entryRun)) }
func (h *entryRunHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

func mergeSortedEntryRuns(runs [][]Entry, total int) ([]Entry, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	if len(runs) == 1 {
		out := make([]Entry, len(runs[0]))
		copy(out, runs[0])
		return out, nil
	}
	h := make(entryRunHeap, 0, len(runs))
	for _, run := range runs {
		if len(run) > 0 {
			h = append(h, entryRun{entries: run})
		}
	}
	heap.Init(&h)
	out := make([]Entry, 0, total)
	prevOffset := int64(-1)
	for h.Len() > 0 {
		top := &h[0]
		e := top.entries[top.pos]
		if len(out) > 0 && e.Offset == prevOffset {
			return nil, fmt.Errorf("%w: duplicate index entry offset %d", ErrCorruptPack, e.Offset)
		}
		prevOffset = e.Offset
		out = append(out, e)
		top.pos++
		if top.pos >= len(top.entries) {
			heap.Pop(&h)
		} else {
			heap.Fix(&h, 0)
		}
	}
	return out, nil
}

// decodeShardedIndex decodes a complete unsealed v4 index object. It is the
// full-decode alias used by tests and maintenance code.
func decodeShardedIndex(data []byte) (*IndexDoc, error) {
	return decodeIndexBinary(data)
}

// validateIndexDoc checks semantic index invariants: pack hashes, entry
// fields, duplicate keys/offsets, non-overlapping payload ranges, and bounded
// delta chains.
func validateIndexDoc(doc *IndexDoc) error {
	var seen map[string]struct{}
	for i := range doc.Packs {
		p := &doc.Packs[i]
		if !isValidPackHash(p.PackHash) || p.PackSize < 0 {
			return fmt.Errorf("%w: invalid index pack %q", ErrCorruptPack, p.PackHash)
		}
		packLen := p.PackSize // 0 means unknown for compacted/index-merged docs
		if seen == nil {
			seen = make(map[string]struct{}, len(p.Entries))
		} else {
			clear(seen)
		}
		var prevEnd int64
		for j := range p.Entries {
			e := &p.Entries[j]
			if err := validateEntry(*e, packLen); err != nil {
				return err
			}
			if _, dup := seen[e.Key]; dup {
				return fmt.Errorf("%w: duplicate entry %q in index", ErrCorruptPack, e.Key)
			}
			seen[e.Key] = struct{}{}
			if prevEnd > e.Offset {
				return fmt.Errorf("%w: overlapping entry %q in index", ErrCorruptPack, e.Key)
			}
			prevEnd = e.Offset + e.StoredLen
		}
		// Validate bounded delta chains within this pack. Entries are sorted by
		// strictly increasing offset, so a delta base is always an earlier
		// record and can be found by binary search.
		var depths []int8
		for j := range p.Entries {
			e := &p.Entries[j]
			if e.Codec != memberCodecDeltaZstd {
				continue
			}
			if depths == nil {
				depths = make([]int8, len(p.Entries))
			}
			baseIdx := findIndexEntryOffset(p.Entries, j, e.BaseOffset)
			if baseIdx < 0 {
				return fmt.Errorf("%w: entry %q delta base %d missing from index pack", ErrCorruptPack, e.Key, e.BaseOffset)
			}
			base := &p.Entries[baseIdx]
			d := depths[baseIdx] + 1
			if base.Codec == memberCodecOpaque || base.RawLen > MaxDeltaBaseBytes || int(d) > MaxDeltaChainDepth {
				return fmt.Errorf("%w: entry %q delta chain invalid in index", ErrCorruptPack, e.Key)
			}
			depths[j] = d
		}
	}
	return nil
}

// findIndexEntryOffset binary searches entries[0:limit] (sorted by offset) for
// off and returns its index, or -1.
func findIndexEntryOffset(entries []Entry, limit int, off int64) int {
	lo, hi := 0, limit
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if entries[mid].Offset < off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < limit && entries[lo].Offset == off {
		return lo
	}
	return -1
}
