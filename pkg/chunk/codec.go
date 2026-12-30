package chunk

// Canonical binary encodings for chunk indexes and chunk pack footers.
//
// Chunk indexes list every chunk in a pack (~227k chunks / ~11 MB compressed
// JSON for the ocean repository) and are parsed on every index sync, clone,
// check/clean, and old-commit chunk lookup. Pack footers are parsed when
// recovering lost indexes or compacting. Both format families previously used
// zstd-compressed JSON; v2 replaces them with deterministic little-endian
// records with an explicit 8-byte magic and u32 version.
//
// Hash strings (pack hashes and chunk hashes):
//
//	u8 tag
//	  0 = empty string
//	  1 = 32 raw digest bytes (canonical lowercase 64-char hex on the Go side)
//	  2 = u32 len + raw UTF-8 string (only for non-canonical/synthetic values)
//
// Tag 2 must never contain a value that would encode as tag 1 (decoders reject
// that), so every value has exactly one canonical encoding.
//
// Chunk index payload (chunks/indexes/<hash>.idx; the wire object is zstd of
// these bytes, then sealed with DomainMeta/"index" when the repo has a cipher):
//
//	offset size  field
//	0      8     magic "FURLCHIX"
//	8      4     format version (u32 = IndexVersion = 2)
//	12     4     flags (must be zero)
//	16     4     pack_count (u32)
//	20     4     reserved (must be zero)
//	24     ...   pack_count pack records:
//	               hash-string pack_hash
//	               u64 pack_size (int64)
//	               u32 chunk_count
//	               chunk_count chunk records sorted by hash ascending
//	                 (strictly increasing; duplicates are rejected)
//	                 u8 compression (0 none, 1 zstd)
//
//	Chunk record:
//	               hash-string hash
//	               uvarint offset
//	               uvarint stored_len
//	               uvarint raw_len
//	               u8 compression
//
//	Chunk pack footer (the trailing bytes before the pack trailer; sealed with
//	DomainChunk/"pack-footer" when encrypted, not zstd-compressed):
//
//	offset size  field
//	0      8     magic "FURLCPFT"
//	8      4     format version (u32 = PackFooterVersion = 2)
//	12     4     reserved (must be zero)
//	16     4     entry_count (u32)
//	20     ...   entry_count chunk records sorted by hash ascending
//	             (same record layout as the index, with pack_size bounds
//	             checked by the reader)
//
// All counts are validated against remaining input before allocation, every
// string is UTF-8 validated, trailing bytes are rejected, and decoded strings
// are owned by the returned value (decoders build hex digests in an arena).

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
	"unsafe"
)

const (
	chunkIndexMagic = "FURLCHIX"
	indexHeaderSize = 24

	chunkFooterMagic = "FURLCPFT"
	footerHeaderSize = 20

	chunkHashTagEmpty  = 0
	chunkHashTagDigest = 1
	chunkHashTagString = 2

	// Minimum encoded sizes used only to bound counts before allocation.
	minChunkRecordBytes = 1 + 1 + 1 + 1 + 1 // hash tag + 3 uvarints + compression
	minChunkPackBytes   = 1 + 8 + 4         // empty hash tag + pack_size + chunk_count
)

// IndexVersion is the canonical chunk index format version (magic FURLCHIX).
const IndexVersion = 2

// PackFooterVersion is the canonical chunk pack footer format version (magic
// FURLCPFT). The pack body header version (chunkPackVersion) matches it.
const PackFooterVersion = 2

func chunkHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

func chunkDecodeCanonicalHash(s string) ([32]byte, bool) {
	var out [32]byte
	if len(s) != 64 {
		return out, false
	}
	for i := 0; i < 32; i++ {
		hi, ok := chunkHexNibble(s[2*i])
		if !ok {
			return out, false
		}
		lo, ok := chunkHexNibble(s[2*i+1])
		if !ok {
			return out, false
		}
		out[i] = hi<<4 | lo
	}
	return out, true
}

type chunkArena struct {
	cur  []byte
	size int
}

const chunkArenaBlock = 64 << 10

func (a *chunkArena) alloc(n int) []byte {
	if n == 0 {
		return nil
	}
	if a.size == 0 {
		a.size = chunkArenaBlock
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

func chunkBytesView(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

type chunkWriter struct {
	buf []byte
}

func (w *chunkWriter) u8(v uint8)   { w.buf = append(w.buf, v) }
func (w *chunkWriter) u32(v uint32) { w.buf = binary.LittleEndian.AppendUint32(w.buf, v) }
func (w *chunkWriter) u64(v uint64) { w.buf = binary.LittleEndian.AppendUint64(w.buf, v) }
func (w *chunkWriter) uvarint(v uint64) {
	w.buf = binary.AppendUvarint(w.buf, v)
}

func (w *chunkWriter) str(s string) error {
	if len(s) > math.MaxUint32 || !utf8.ValidString(s) {
		return fmt.Errorf("chunk: invalid string field")
	}
	w.u32(uint32(len(s)))
	w.buf = append(w.buf, s...)
	return nil
}

// validChunkPackHash rejects empty or path-like pack hashes. Chunk indexes and
// pack footers are used to build chunk object keys ("chunks/packs/<hash>.pack"),
// so a corrupt index must never be able to escape that namespace.
func validChunkPackHash(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return !strings.Contains(s, "..")
}

func (w *chunkWriter) hashString(s string) error {
	if s == "" {
		w.u8(chunkHashTagEmpty)
		return nil
	}
	if d, ok := chunkDecodeCanonicalHash(s); ok {
		w.u8(chunkHashTagDigest)
		w.buf = append(w.buf, d[:]...)
		return nil
	}
	if len(s) > math.MaxUint32 || !utf8.ValidString(s) {
		return fmt.Errorf("chunk: invalid hash string")
	}
	w.u8(chunkHashTagString)
	w.u32(uint32(len(s)))
	w.buf = append(w.buf, s...)
	return nil
}

type chunkReader struct {
	data []byte
	pos  int
}

func (r *chunkReader) remaining() int  { return len(r.data) - r.pos }
func (r *chunkReader) need(n int) bool { return n >= 0 && n <= r.remaining() }

func (r *chunkReader) u8() (uint8, bool) {
	if !r.need(1) {
		return 0, false
	}
	v := r.data[r.pos]
	r.pos++
	return v, true
}

func (r *chunkReader) u32() (uint32, bool) {
	if !r.need(4) {
		return 0, false
	}
	v := binary.LittleEndian.Uint32(r.data[r.pos : r.pos+4])
	r.pos += 4
	return v, true
}

func (r *chunkReader) u64() (uint64, bool) {
	if !r.need(8) {
		return 0, false
	}
	v := binary.LittleEndian.Uint64(r.data[r.pos : r.pos+8])
	r.pos += 8
	return v, true
}

func (r *chunkReader) uvarint() (uint64, bool) {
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

func (r *chunkReader) bytesN(n int) ([]byte, bool) {
	if !r.need(n) {
		return nil, false
	}
	b := r.data[r.pos : r.pos+n]
	r.pos += n
	return b, true
}

func (r *chunkReader) hashString(arena *chunkArena) (string, bool) {
	tag, ok := r.u8()
	if !ok {
		return "", false
	}
	switch tag {
	case chunkHashTagEmpty:
		return "", true
	case chunkHashTagDigest:
		b, ok := r.bytesN(32)
		if !ok {
			return "", false
		}
		out := arena.alloc(64)
		hex.Encode(out, b)
		return chunkBytesView(out), true
	case chunkHashTagString:
		n, ok := r.u32()
		if !ok {
			return "", false
		}
		b, ok := r.bytesN(int(n))
		if !ok || !utf8.Valid(b) {
			return "", false
		}
		s := chunkBytesView(b)
		if s == "" {
			return "", false
		}
		if _, canonical := chunkDecodeCanonicalHash(s); canonical {
			return "", false
		}
		dst := arena.alloc(len(b))
		copy(dst, b)
		return chunkBytesView(dst), true
	}
	return "", false
}

func (r *chunkReader) packEntry(arena *chunkArena) (PackEntry, bool) {
	hash, okHash := r.hashString(arena)
	offset, okOff := r.uvarint()
	storedLen, okStored := r.uvarint()
	rawLen, okRaw := r.uvarint()
	compression, okComp := r.u8()
	if !okHash || !okOff || !okStored || !okRaw || !okComp {
		return PackEntry{}, false
	}
	if offset > math.MaxInt64 || storedLen > math.MaxInt64 || rawLen > math.MaxInt64 {
		return PackEntry{}, false
	}
	return PackEntry{
		Hash:        hash,
		Offset:      int64(offset),
		StoredLen:   int64(storedLen),
		RawLen:      int64(rawLen),
		Compression: int(compression),
	}, true
}

func (w *chunkWriter) packEntry(e PackEntry) error {
	if e.Offset < 0 || e.StoredLen < 0 || e.RawLen < 0 {
		return fmt.Errorf("chunk: negative chunk entry field")
	}
	if err := w.hashString(e.Hash); err != nil {
		return err
	}
	w.uvarint(uint64(e.Offset))
	w.uvarint(uint64(e.StoredLen))
	w.uvarint(uint64(e.RawLen))
	if e.Compression < 0 || e.Compression > 255 {
		return fmt.Errorf("chunk: invalid compression %d", e.Compression)
	}
	w.u8(uint8(e.Compression))
	return nil
}

func validateChunkEntry(e *PackEntry, packLen int64) error {
	if e.Hash == "" {
		return fmt.Errorf("%w: index entry missing hash", ErrCorruptChunk)
	}
	if e.Offset < 0 || e.StoredLen < 0 {
		return fmt.Errorf("%w: index entry %s negative length/offset", ErrCorruptChunk, e.Hash)
	}
	if e.RawLen < 0 {
		return fmt.Errorf("%w: index entry %s negative raw length", ErrCorruptChunk, e.Hash)
	}
	if e.Compression != CompressionNone && e.Compression != CompressionZstd {
		return fmt.Errorf("%w: index entry %s unknown compression %d", ErrCorruptChunk, e.Hash, e.Compression)
	}
	if packLen > 0 && e.Offset+e.StoredLen > packLen-packTrailerLen {
		return fmt.Errorf("%w: index entry %s out of pack bounds", ErrCorruptChunk, e.Hash)
	}
	return nil
}

// encodeIndexBinary deterministically encodes a chunk Index. Entries within
// each pack are sorted by chunk hash; the caller's slice order is not mutated.
func encodeIndexBinary(idx Index) ([]byte, error) {
	if len(idx.Packs) > math.MaxUint32 {
		return nil, fmt.Errorf("chunk: index has too many packs")
	}
	w := chunkWriter{buf: make([]byte, 0, indexHeaderSize+256)}
	w.buf = append(w.buf, chunkIndexMagic...)
	w.u32(IndexVersion)
	w.u32(0) // flags
	w.u32(uint32(len(idx.Packs)))
	w.u32(0) // reserved
	for i := range idx.Packs {
		p := &idx.Packs[i]
		if len(p.Chunks) > math.MaxUint32 {
			return nil, fmt.Errorf("chunk: index pack has too many chunks")
		}
		if !validChunkPackHash(p.PackHash) {
			return nil, fmt.Errorf("chunk: invalid index pack hash %q", p.PackHash)
		}
		if err := w.hashString(p.PackHash); err != nil {
			return nil, err
		}
		w.u64(uint64(p.PackSize))
		w.u32(uint32(len(p.Chunks)))
		order := make([]int, len(p.Chunks))
		for j := range order {
			order[j] = j
		}
		sort.SliceStable(order, func(a, b int) bool {
			return p.Chunks[order[a]].Hash < p.Chunks[order[b]].Hash
		})
		for _, j := range order {
			if err := w.packEntry(p.Chunks[j]); err != nil {
				return nil, err
			}
		}
	}
	return w.buf, nil
}

// encodePackFooterBinary deterministically encodes a chunk pack footer.
func encodePackFooterBinary(entries []PackEntry) ([]byte, error) {
	if len(entries) > math.MaxUint32 {
		return nil, fmt.Errorf("chunk: pack footer has too many entries")
	}
	w := chunkWriter{buf: make([]byte, 0, footerHeaderSize+len(entries)*40)}
	w.buf = append(w.buf, chunkFooterMagic...)
	w.u32(PackFooterVersion)
	w.u32(0) // reserved
	w.u32(uint32(len(entries)))
	order := make([]int, len(entries))
	for j := range order {
		order[j] = j
	}
	sort.SliceStable(order, func(a, b int) bool {
		return entries[order[a]].Hash < entries[order[b]].Hash
	})
	for _, j := range order {
		if err := w.packEntry(entries[j]); err != nil {
			return nil, err
		}
	}
	return w.buf, nil
}

// decodeChunkIndexBinary decodes the canonical binary chunk index payload.
func decodeChunkIndexBinary(data []byte) (*Index, error) {
	if len(data) < indexHeaderSize {
		return nil, fmt.Errorf("%w: chunk index too small", ErrCorruptChunk)
	}
	if string(data[:8]) != chunkIndexMagic {
		return nil, fmt.Errorf("%w: bad chunk index magic", ErrCorruptChunk)
	}
	r := &chunkReader{data: data, pos: 8}
	version, ok1 := r.u32()
	flags, ok2 := r.u32()
	packCount, ok3 := r.u32()
	reserved, ok4 := r.u32()
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, fmt.Errorf("%w: truncated chunk index header", ErrCorruptChunk)
	}
	if version != IndexVersion {
		return nil, fmt.Errorf("%w: unsupported chunk index version %d", ErrCorruptChunk, version)
	}
	if flags != 0 || reserved != 0 {
		return nil, fmt.Errorf("%w: unsupported chunk index flags %d", ErrCorruptChunk, flags)
	}
	if int64(packCount) > int64(r.remaining()/minChunkPackBytes) {
		return nil, fmt.Errorf("%w: chunk index pack count exceeds payload", ErrCorruptChunk)
	}
	idx := &Index{Version: IndexVersion}
	if packCount > 0 {
		idx.Packs = make([]IndexPack, packCount)
	}
	arena := &chunkArena{}
	for pi := range idx.Packs {
		p := &idx.Packs[pi]
		packHash, ok := r.hashString(arena)
		if !ok || !validChunkPackHash(packHash) {
			return nil, fmt.Errorf("%w: invalid chunk index pack hash", ErrCorruptChunk)
		}
		p.PackHash = packHash
		packSize, ok := r.u64()
		if !ok {
			return nil, fmt.Errorf("%w: truncated chunk index pack record", ErrCorruptChunk)
		}
		p.PackSize = int64(packSize)
		if p.PackSize < 0 {
			return nil, fmt.Errorf("%w: chunk index pack %s negative size", ErrCorruptChunk, packHash)
		}
		count, ok := r.u32()
		if !ok {
			return nil, fmt.Errorf("%w: truncated chunk index pack record", ErrCorruptChunk)
		}
		if int64(count)*minChunkRecordBytes > int64(r.remaining()) {
			return nil, fmt.Errorf("%w: chunk index entry count exceeds payload", ErrCorruptChunk)
		}
		if count > 0 {
			p.Chunks = make([]PackEntry, count)
		}
		for ci := range p.Chunks {
			e, ok := r.packEntry(arena)
			if !ok {
				return nil, fmt.Errorf("%w: invalid chunk index entry", ErrCorruptChunk)
			}
			if err := validateChunkEntry(&e, p.PackSize); err != nil {
				return nil, err
			}
			if ci > 0 && e.Hash <= p.Chunks[ci-1].Hash {
				return nil, fmt.Errorf("%w: chunk index entries not sorted by hash", ErrCorruptChunk)
			}
			p.Chunks[ci] = e
		}
	}
	if r.remaining() != 0 {
		return nil, fmt.Errorf("%w: trailing chunk index bytes (%d)", ErrCorruptChunk, r.remaining())
	}
	return idx, nil
}

// decodePackFooterBinary decodes a canonical binary chunk pack footer payload.
func decodePackFooterBinary(data []byte) ([]PackEntry, error) {
	if len(data) < footerHeaderSize {
		return nil, fmt.Errorf("%w: chunk pack footer too small", ErrCorruptChunk)
	}
	if string(data[:8]) != chunkFooterMagic {
		return nil, fmt.Errorf("%w: bad chunk pack footer magic", ErrCorruptChunk)
	}
	r := &chunkReader{data: data, pos: 8}
	version, ok1 := r.u32()
	reserved, ok2 := r.u32()
	count, ok3 := r.u32()
	if !ok1 || !ok2 || !ok3 {
		return nil, fmt.Errorf("%w: truncated chunk pack footer header", ErrCorruptChunk)
	}
	if version != PackFooterVersion {
		return nil, fmt.Errorf("%w: unsupported chunk pack footer version %d", ErrCorruptChunk, version)
	}
	if reserved != 0 {
		return nil, fmt.Errorf("%w: unsupported chunk pack footer flags", ErrCorruptChunk)
	}
	if int64(count)*minChunkRecordBytes > int64(r.remaining()) {
		return nil, fmt.Errorf("%w: chunk pack footer count exceeds payload", ErrCorruptChunk)
	}
	var entries []PackEntry
	if count > 0 {
		entries = make([]PackEntry, count)
	}
	arena := &chunkArena{}
	for i := range entries {
		e, ok := r.packEntry(arena)
		if !ok {
			return nil, fmt.Errorf("%w: invalid chunk pack footer entry", ErrCorruptChunk)
		}
		if i > 0 && e.Hash <= entries[i-1].Hash {
			return nil, fmt.Errorf("%w: chunk pack footer entries not sorted by hash", ErrCorruptChunk)
		}
		entries[i] = e
	}
	if r.remaining() != 0 {
		return nil, fmt.Errorf("%w: trailing chunk pack footer bytes (%d)", ErrCorruptChunk, r.remaining())
	}
	return entries, nil
}
