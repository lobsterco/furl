package history

// Canonical binary encoding for history metadata indexes (history/indexes/).
//
// Why binary: a cumulative compacted index for a large repository lists every
// history member (~140k entries in the ocean repo), and every cold process
// parses it before it can resolve a single old-commit metadata read. The v2
// zstd-JSON index cost ~75-90 ms of JSON decode + validation per process,
// which dominated cold `cat`/`log`/`tree` wall time on old commits (docs/12
// §6.2.1). The v3 layout below is a deterministic little-endian record format
// with explicit 8-byte magic and u32 version; decode is a single linear pass
// with bounded counts, no reflection, and one arena allocation for entry keys.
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
// stored: they are a pure function of (kind, hash) via LogicalKey, so the
// decoder reconstructs them (validating the derivation against ParseLogicalKey)
// and slices Hash out of the reconstructed key.
//
// Layout of the uncompressed index payload (the wire object is zstd of these
// bytes, then sealed with DomainMeta/"history-index" when the repo has a
// cipher):
//
//	offset size  field
//	0      8     magic "FURLHIDX"
//	8      4     format version (u32 = IndexVersion = 3)
//	12     4     flags (must be zero)
//	16     4     supersedes_count (u32)
//	20     4     supersedes_packs_count (u32)
//	24     4     pack_count (u32)
//	28     4     reserved (must be zero)
//	32     ...   supersedes_count strings (u32 len + UTF-8 bytes)
//	...          supersedes_packs_count strings
//	...          pack_count pack records:
//	               hash-string pack_hash
//	               u64 pack_size (int64)
//	               u32 entry_count
//	               entry_count entry records sorted by offset ascending
//	                 (offsets strictly increasing; overlapping/duplicate
//	                 offsets are rejected by the decoder)
//
//	String: u32 length + UTF-8 bytes (validated, bounded by remaining input).
//
//	Entry record:
//	               u8 kind (0 commit, 1 manifest, 2 recipe, 3 dir, 4 loc,
//	                        5 log)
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
// All counts are validated against remaining input before allocation, trailing
// bytes are rejected, and every string is UTF-8 validated. The public
// ParseIndex clones no input views: keys live in a per-decode arena.

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"unicode/utf8"
	"unsafe"
)

const (
	indexFormatMagic = "FURLHIDX"
	indexHeaderSize  = 32

	indexKindCommit   = 0
	indexKindManifest = 1
	indexKindRecipe   = 2
	indexKindDir      = 3
	indexKindLoc      = 4
	indexKindLog      = 5

	indexHashTagEmpty  = 0
	indexHashTagDigest = 1
	indexHashTagString = 2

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
		return "commits/", ".json", true
	case KindManifest:
		return "manifests/", ".zst", true
	case KindRecipe:
		return "manifests/", ".rcp", true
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

type indexWriter struct {
	buf []byte
}

func (w *indexWriter) u8(v uint8)   { w.buf = append(w.buf, v) }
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

// encodeIndexBinary deterministically encodes an IndexDoc into the canonical
// binary layout. It rejects documents whose entries cannot be represented
// canonically (unknown kind, or a key that is not LogicalKey(kind, hash));
// other structural validation happens in ParseIndex so malformed payloads
// remain expressible for decoder tests.
func encodeIndexBinary(doc IndexDoc) ([]byte, error) {
	if len(doc.Supersedes) > math.MaxUint32 || len(doc.SupersedesPacks) > math.MaxUint32 || len(doc.Packs) > math.MaxUint32 {
		return nil, fmt.Errorf("history: index has too many records")
	}
	w := indexWriter{buf: make([]byte, 0, indexHeaderSize+256)}
	w.buf = append(w.buf, indexFormatMagic...)
	w.u32(uint32(doc.Version))
	w.u32(0) // flags
	w.u32(uint32(len(doc.Supersedes)))
	w.u32(uint32(len(doc.SupersedesPacks)))
	w.u32(uint32(len(doc.Packs)))
	w.u32(0) // reserved
	for _, s := range doc.Supersedes {
		if len(s) > math.MaxUint32 || !utf8.ValidString(s) {
			return nil, fmt.Errorf("history: invalid supersedes key")
		}
		w.str(s)
	}
	for _, s := range doc.SupersedesPacks {
		if len(s) > math.MaxUint32 || !utf8.ValidString(s) {
			return nil, fmt.Errorf("history: invalid supersedes pack")
		}
		w.str(s)
	}
	// Sort entries by offset for the canonical record order without mutating
	// the caller's slices.
	for i := range doc.Packs {
		p := &doc.Packs[i]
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
			kindCode, ok := indexKindCode(e.Kind)
			if !ok {
				return nil, fmt.Errorf("history: index entry %q has unknown kind %q", e.Key, e.Kind)
			}
			if e.Key != LogicalKey(e.Kind, e.Hash) {
				return nil, fmt.Errorf("history: index entry key %q does not match kind/hash", e.Key)
			}
			w.u8(kindCode)
			w.u8(e.Codec)
			w.u8(e.Flags)
			w.u8(0) // reserved
			if err := w.hashString(e.Hash); err != nil {
				return nil, err
			}
			if e.Offset < 0 || e.StoredLen < 0 || e.RawLen < 0 || e.BaseOffset < 0 {
				return nil, fmt.Errorf("history: index entry %q has negative field", e.Key)
			}
			w.buf = indexAppendUvarint(w.buf, uint64(e.Offset))
			w.buf = indexAppendUvarint(w.buf, uint64(e.StoredLen))
			w.buf = indexAppendUvarint(w.buf, uint64(e.RawLen))
			w.buf = indexAppendUvarint(w.buf, uint64(e.BaseOffset))
			w.u64(e.Hint)
		}
	}
	return w.buf, nil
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

// decodeIndexBinary decodes the canonical binary index layout into an
// IndexDoc. Structural shape (magic/version/flags/reserved, bounded counts,
// UTF-8, strictly increasing pack offsets, trailing bytes) is validated here;
// semantic validation (entry kinds, pack hashes, delta chains) happens in
// ParseIndex.
func decodeIndexBinary(data []byte) (*IndexDoc, error) {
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
	supCount, ok2 := r.u32()
	supPackCount, ok3 := r.u32()
	packCount, ok4 := r.u32()
	reserved, ok5 := r.u32()
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return nil, fmt.Errorf("%w: truncated index header", ErrCorruptPack)
	}
	if flags != 0 || reserved != 0 {
		return nil, fmt.Errorf("%w: unsupported index flags %d", ErrCorruptPack, flags)
	}
	if int64(supCount)+int64(supPackCount) > int64(r.remaining()/minIndexStringSize) {
		return nil, fmt.Errorf("%w: index string counts exceed payload", ErrCorruptPack)
	}
	if int64(packCount) > int64(r.remaining()/minIndexPackBytes) {
		return nil, fmt.Errorf("%w: index pack count exceeds payload", ErrCorruptPack)
	}
	doc := &IndexDoc{Version: IndexVersion}
	if supCount > 0 {
		doc.Supersedes = make([]string, supCount)
		for i := range doc.Supersedes {
			s, ok := r.str()
			if !ok {
				return nil, fmt.Errorf("%w: invalid index supersedes string", ErrCorruptPack)
			}
			doc.Supersedes[i] = string([]byte(s))
		}
	}
	if supPackCount > 0 {
		doc.SupersedesPacks = make([]string, supPackCount)
		for i := range doc.SupersedesPacks {
			s, ok := r.str()
			if !ok {
				return nil, fmt.Errorf("%w: invalid index supersedes pack string", ErrCorruptPack)
			}
			doc.SupersedesPacks[i] = string([]byte(s))
		}
	}
	if packCount > 0 {
		doc.Packs = make([]IndexPack, packCount)
	}
	arena := &indexStringArena{}
	for pi := range doc.Packs {
		p := &doc.Packs[pi]
		packHash, ok := r.hashString()
		if !ok {
			return nil, fmt.Errorf("%w: invalid index pack hash encoding", ErrCorruptPack)
		}
		p.PackHash = packHash
		packSize, ok := r.u64()
		if !ok {
			return nil, fmt.Errorf("%w: truncated index pack record", ErrCorruptPack)
		}
		p.PackSize = int64(packSize)
		entryCount, ok := r.u32()
		if !ok {
			return nil, fmt.Errorf("%w: truncated index pack record", ErrCorruptPack)
		}
		if int64(entryCount)*minIndexEntryBytes > int64(r.remaining()) {
			return nil, fmt.Errorf("%w: index entry count exceeds payload", ErrCorruptPack)
		}
		p.Entries = make([]Entry, entryCount)
		var prevOffset int64
		for ei := range p.Entries {
			e := &p.Entries[ei]
			kindCode, ok1 := r.u8()
			codec, ok2 := r.u8()
			entryFlags, ok3 := r.u8()
			reserved, ok4 := r.u8()
			if !ok1 || !ok2 || !ok3 || !ok4 {
				return nil, fmt.Errorf("%w: truncated index entry", ErrCorruptPack)
			}
			if reserved != 0 {
				return nil, fmt.Errorf("%w: index entry reserved byte set", ErrCorruptPack)
			}
			kind, ok := indexKindString(kindCode)
			if !ok {
				return nil, fmt.Errorf("%w: unsupported index entry kind %d", ErrCorruptPack, kindCode)
			}
			prefix, suffix, ok := indexKeyLayout(kind)
			if !ok {
				return nil, fmt.Errorf("%w: unsupported index entry kind %q", ErrCorruptPack, kind)
			}
			tag, ok := r.u8()
			if !ok {
				return nil, fmt.Errorf("%w: truncated index entry hash", ErrCorruptPack)
			}
			var hash string
			switch tag {
			case indexHashTagEmpty:
				hash = ""
			case indexHashTagDigest:
				digest, ok := r.bytes(32)
				if !ok {
					return nil, fmt.Errorf("%w: truncated index entry hash", ErrCorruptPack)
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
					return nil, fmt.Errorf("%w: invalid index entry hash string", ErrCorruptPack)
				}
				if _, canonical := indexDecodeCanonicalHash(s); canonical {
					return nil, fmt.Errorf("%w: non-canonical index entry hash encoding", ErrCorruptPack)
				}
				hashBytes := arena.alloc(len(s))
				copy(hashBytes, s)
				hash = indexBytesView(hashBytes)
			default:
				return nil, fmt.Errorf("%w: unsupported index hash tag %d", ErrCorruptPack, tag)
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
				return nil, fmt.Errorf("%w: truncated index entry offset", ErrCorruptPack)
			}
			storedLen, ok := r.uvarint()
			if !ok {
				return nil, fmt.Errorf("%w: truncated index entry length", ErrCorruptPack)
			}
			rawLen, ok := r.uvarint()
			if !ok {
				return nil, fmt.Errorf("%w: truncated index entry length", ErrCorruptPack)
			}
			baseOffset, ok := r.uvarint()
			if !ok {
				return nil, fmt.Errorf("%w: truncated index entry base offset", ErrCorruptPack)
			}
			hint, ok := r.u64()
			if !ok {
				return nil, fmt.Errorf("%w: truncated index entry hint", ErrCorruptPack)
			}
			if offset > math.MaxInt64 || storedLen > math.MaxInt64 || rawLen > math.MaxInt64 || baseOffset > math.MaxInt64 {
				return nil, fmt.Errorf("%w: index entry field overflow", ErrCorruptPack)
			}
			e.Offset = int64(offset)
			e.StoredLen = int64(storedLen)
			e.RawLen = int64(rawLen)
			e.BaseOffset = int64(baseOffset)
			e.Hint = hint
			if ei > 0 && e.Offset <= prevOffset {
				return nil, fmt.Errorf("%w: index entries not sorted by offset", ErrCorruptPack)
			}
			prevOffset = e.Offset
		}
	}
	if r.remaining() != 0 {
		return nil, fmt.Errorf("%w: trailing index bytes (%d)", ErrCorruptPack, r.remaining())
	}
	return doc, nil
}

// encodeIndexPayload encodes an IndexDoc into the wire payload: canonical
// binary bytes compressed with zstd.
func encodeIndexPayload(doc IndexDoc) ([]byte, error) {
	plain, err := encodeIndexBinary(doc)
	if err != nil {
		return nil, err
	}
	return zstdCompress(plain)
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
