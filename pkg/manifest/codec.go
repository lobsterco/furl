package manifest

// Canonical binary encoding for manifests, directory indexes, leaf
// accelerators, and chunk-list recipes.
//
// Why binary: manifests and sidecars are large, high-frequency objects whose
// JSON encoding/decoding showed up as the top allocation source during
// commit/status. All formats below are deterministic little-endian byte
// layouts with an explicit 8-byte magic and u32 format version. Strings are
// UTF-8 bytes with a u32 length prefix. Decoders validate every length/offset
// and UTF-8 before returning zero-copy string views into the input buffer
// (the caller must keep the input buffer immutable while results are used).
//
// Hash-string encoding (used for all digest fields in v2+ formats):
//
//	u8 tag
//	  0 = empty string
//	  1 = 32 raw digest bytes (canonical lowercase 64-char hex on the Go side)
//	  2 = u32 len + raw UTF-8 string (only for non-canonical/synthetic values)
//
// Tag 1 is only used for canonical lowercase 64-char hex digests; tag 2 must
// never contain a value that would encode as tag 1 (decoders reject that so
// every value has exactly one canonical encoding). Decoding a tag-1 digest
// hex-encodes it into a per-decode arena (one block allocation, not one per
// hash) so public string slices still hold zero-copy views.
//
// Chunk hash list encoding (entries and recipes):
//
//	u8 mode (when count > 0)
//	  0 = count * 32 raw digest bytes
//	  1 = count hash-strings (used only when at least one value is not a
//	      canonical 64-char hex digest)
//
// Manifest objects (manifests/<hash>.zst after zstd/decompression):
//
//	offset size  field
//	0      8     magic "FURLMFMT"
//	8      4     format version (u32 = 3)
//	12     1     kind (0 = root, 1 = leaf, 2 = internal)
//	13     3     reserved (must be zero)
//	16     8     total_files (u64)
//	24     8     total_bytes (i64)
//	32     4     entry_count (u32)
//	36     4     page_count (u32)
//	40     ...   page_count PageRef records
//	...    ...   entry_count Entry records
//
// PageRef record:
//
//	u32 first_path_len | u32 last_path_len | hash-string hash |
//	u8 kind (0 = leaf, 1 = internal) |
//	u64 file_count | i64 total_bytes |
//	first_path bytes | last_path bytes
//
// Manifests form a deterministic content-defined B-tree: a root either inlines
// entries (small repos), references leaf pages, or references internal pages
// whose children are internal or leaf pages. Leaf pages hold entries; internal
// pages reference child page ranges. Page references carry FirstPath/LastPath
// bounds so prefix lookups and diffs descend only overlapping subtrees.
//
// Entry record:
//
//	u32 path_len | u32 mode | i64 size | u32 kind_len | u32 link_target_len |
//	u8 flags | u32 chunk_count |
//	path bytes | kind bytes | link_target bytes |
//	optional hash-string file_hash (omitted when flags bit 1 is set) |
//	hash-string recipe_hash (when flags bit 0 is set) OR chunk hash list
//
//	flags bit 0 = chunk list is stored in a recipe object (chunk_count must
//	              be zero; recipe_hash is a canonical tag-1 digest)
//	flags bit 1 = file_hash is elided and derived on decode:
//	              BLAKE3 over the concatenated 32-byte chunk digests for
//	              inline chunk lists, or BLAKE3(link_target) for entries with
//	              no chunks (empty files and symlinks). Never combined with
//	              bit 0 (recipe-backed entries store file_hash explicitly).
//	flags bits 2-7 must be zero.
//
// The manifest hash is BLAKE3 over these exact uncompressed bytes.
//
// Chunk-list recipe objects (manifests/<hash>.rcp, kind "recipe", stored
// uncompressed as canonical binary; AAD "recipe:<hash>" when encrypted):
//
//	offset size  field
//	0      8     magic "FURLRCPE"
//	8      4     format version (u32 = 1)
//	12     4     reserved (must be zero)
//	16     4     chunk_count (u32, must be > 0)
//	20     ...   chunk hash list (mode + data as above)
//
// File-content records (files/<fileHash>.flc, kind "filecontent", stored
// uncompressed as canonical binary; AAD "file:<fileHash>" when encrypted):
//
//	offset size  field
//	0      8     magic "FURLFLST"
//	8      4     format version (u32 = 1)
//	12     4     reserved (must be zero)
//	16     4     chunk_count (u32, must be > 0)
//	20     ...   chunk hash list (mode + data as above)
//
// The record key is the file Merkle root: BLAKE3 over the concatenated raw
// 32-byte chunk digests (the same derived file hash manifests store). Chunks
// are listed in file order; repeated identical chunks are valid. The record
// bytes are not hashed to derive the key, so readers verify the decoded chunk
// list against the requested fileHash.
//
// Directory index sidecars (dirs/<manifestHash>.zst):
//
//	offset size  field
//	0      8     magic "FURLDIRM"
//	8      4     format version (u32 = 3)
//	12     4     flags (bit 0 = readme_entry present; other bits zero)
//	16     8     total_files (u64)
//	24     8     total_bytes (i64)
//	32     4     view_count (u32)
//	36     4     dir_count (u32)
//	40     ...   manifest_hash hash-string, readme_path string,
//	             readme_leaf_hash hash-string, optional Entry record
//	             (readme_entry, always inline chunks),
//	             view_count strings (each u32 len + bytes),
//	             dir_count records:
//	               dir_path string, uvarint child_count,
//	               child_count * DirChild records
//
// DirChild record (v2): name string, kind u8 (0=dir,1=file,2=symlink),
// uvarint size, uvarint files. Path is not stored; it is reconstructed as
// parent dir path + "/" + name (trimming a directory name's trailing slash).
//
// Leaf accelerator sidecars (locs/<leafHash>.zst):
//
//	offset size  field
//	0      8     magic "FURLLOCA"
//	8      4     format version (u32 = 3)
//	12     4     reserved (must be zero)
//	16     ...   hash hash-string — leaf/root hash
//	...          u32 pack_count | u32 chunk_count
//	...          pack_count hash-strings (sorted pack hashes)
//	...          chunk_count records:
//	               chunk_hash hash-string |
//	               uvarint pack_idx | uvarint offset | uvarint stored_len |
//	               uvarint raw_len | u8 compression
//	             (records sorted by chunk hash bytes)
//
// Leaf accelerators contain chunk locations only; entries live in the
// canonical manifest leaf so sidecars no longer duplicate them. All strings
// must be valid UTF-8. All counts are validated against remaining input before
// allocation.

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"unsafe"

	"github.com/zeebo/blake3"
)

const (
	manifestFormatMagic     = "FURLMFMT"
	dirIndexFormatMagic     = "FURLDIRM"
	acceleratorFormatMagic  = "FURLLOCA"
	recipeFormatMagic       = "FURLRCPE"
	fileContentFormatMagic  = "FURLFLST"
	manifestCodecVersion    = 3
	dirIndexCodecVersion    = 3
	acceleratorCodecVersion = 3
	recipeCodecVersion      = 1
	fileContentCodecVersion = 1
	manifestHeaderSize      = 40
	dirIndexHeaderSize      = 40
	recipeHeaderSize        = 20
	fileContentHeaderSize   = 20
	pageRefHeaderSize       = 26
	entryHeaderSize         = 29
	dirChildHeaderSize      = 28

	hashTagEmpty  = 0
	hashTagDigest = 1
	hashTagString = 2

	entryFlagRecipe        = 1 << 0
	entryFlagFileHashElide = 1 << 1

	chunkListDigests = 0
	chunkListStrings = 1
)

// manifestStringArena bump-allocates []string blocks and hex-byte blocks for
// decoded chunk lists/hashes so binary decoding does not allocate one slice or
// string per entry/hash. Returned strings are immutable views into blocks that
// the GC keeps alive while any string points at them.
type manifestStringArena struct {
	block     []string
	blockSize int
	hexBlock  []byte
	hexSize   int
}

const (
	manifestChunkArenaBlock = 1024
	manifestHexArenaBlock   = 64 << 10
)

func (a *manifestStringArena) alloc(n int) []string {
	if n == 0 {
		return []string{}
	}
	if a.blockSize == 0 {
		a.blockSize = manifestChunkArenaBlock
	}
	if n > a.blockSize {
		return make([]string, n)
	}
	if cap(a.block)-len(a.block) < n {
		a.block = make([]string, 0, a.blockSize)
	}
	start := len(a.block)
	a.block = a.block[:start+n]
	return a.block[start : start+n : start+n]
}

func (a *manifestStringArena) allocHex(n int) []byte {
	if n == 0 {
		return nil
	}
	if a.hexSize == 0 {
		a.hexSize = manifestHexArenaBlock
	}
	if n > a.hexSize {
		return make([]byte, n)
	}
	if cap(a.hexBlock)-len(a.hexBlock) < n {
		a.hexBlock = make([]byte, 0, a.hexSize)
	}
	start := len(a.hexBlock)
	a.hexBlock = a.hexBlock[:start+n]
	return a.hexBlock[start : start+n : start+n]
}

func (a *manifestStringArena) digestString(d [32]byte) string {
	b := a.allocHex(64)
	hex.Encode(b, d[:])
	return bytesViewString(b)
}

func bytesViewString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// decodeCanonicalHash decodes a canonical lowercase 64-char hex digest.
func decodeCanonicalHash(s string) ([32]byte, bool) {
	var out [32]byte
	if len(s) != 64 {
		return out, false
	}
	for i := 0; i < 32; i++ {
		hi, ok := lowerHexNibble(s[2*i])
		if !ok {
			return out, false
		}
		lo, ok := lowerHexNibble(s[2*i+1])
		if !ok {
			return out, false
		}
		out[i] = hi<<4 | lo
	}
	return out, true
}

func lowerHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

func allCanonicalHashes(chunks []string) bool {
	for _, c := range chunks {
		if len(c) != 64 {
			return false
		}
		for i := 0; i < len(c); i++ {
			if _, ok := lowerHexNibble(c[i]); !ok {
				return false
			}
		}
	}
	return true
}

// derivedFileHash returns BLAKE3 over the concatenated 32-byte chunk digests.
// ok is false if any chunk hash is not a canonical digest.
func derivedFileHash(chunks []string) ([32]byte, bool) {
	var zero [32]byte
	if len(chunks) == 0 {
		return zero, false
	}
	if len(chunks) <= 16 {
		var buf [16 * 32]byte
		for i, c := range chunks {
			d, ok := decodeCanonicalHash(c)
			if !ok {
				return zero, false
			}
			copy(buf[i*32:(i+1)*32], d[:])
		}
		return blake3.Sum256(buf[:len(chunks)*32]), true
	}
	buf := make([]byte, len(chunks)*32)
	for i, c := range chunks {
		d, ok := decodeCanonicalHash(c)
		if !ok {
			return zero, false
		}
		copy(buf[i*32:(i+1)*32], d[:])
	}
	return blake3.Sum256(buf), true
}

type binaryWriter struct {
	buf []byte
}

func (w *binaryWriter) u8(v uint8)         { w.buf = append(w.buf, v) }
func (w *binaryWriter) u32(v uint32)       { w.buf = binary.LittleEndian.AppendUint32(w.buf, v) }
func (w *binaryWriter) u64(v uint64)       { w.buf = binary.LittleEndian.AppendUint64(w.buf, v) }
func (w *binaryWriter) uvarint(v uint64)   { w.buf = binary.AppendUvarint(w.buf, v) }
func (w *binaryWriter) i64(v int64)        { w.u64(uint64(v)) }
func (w *binaryWriter) raw(b []byte)       { w.buf = append(w.buf, b...) }
func (w *binaryWriter) str(s string)       { w.u32(uint32(len(s))); w.buf = append(w.buf, s...) }
func (w *binaryWriter) rawString(s string) { w.buf = append(w.buf, s...) }

func (w *binaryWriter) hashString(s string) error {
	if s == "" {
		w.u8(hashTagEmpty)
		return nil
	}
	if d, ok := decodeCanonicalHash(s); ok {
		w.u8(hashTagDigest)
		w.raw(d[:])
		return nil
	}
	if len(s) > math.MaxUint32 || !validUTF8(s) {
		return fmt.Errorf("manifest: invalid hash string")
	}
	w.u8(hashTagString)
	w.u32(uint32(len(s)))
	w.rawString(s)
	return nil
}

func (w *binaryWriter) digestString(s string) error {
	d, ok := decodeCanonicalHash(s)
	if !ok {
		return fmt.Errorf("manifest: hash must be a canonical digest")
	}
	w.u8(hashTagDigest)
	w.raw(d[:])
	return nil
}

func (w *binaryWriter) chunkHashes(chunks []string) error {
	if len(chunks) == 0 {
		return nil
	}
	if allCanonicalHashes(chunks) {
		w.u8(chunkListDigests)
		for _, c := range chunks {
			d, _ := decodeCanonicalHash(c)
			w.raw(d[:])
		}
		return nil
	}
	w.u8(chunkListStrings)
	for _, c := range chunks {
		if err := w.hashString(c); err != nil {
			return err
		}
	}
	return nil
}

func entryFileHashElided(e *Entry) bool {
	want, ok := decodeCanonicalHash(e.FileHash)
	if !ok {
		return false
	}
	var got [32]byte
	if len(e.Chunks) == 0 {
		got = blake3.Sum256([]byte(e.LinkTarget))
	} else {
		var okChunks bool
		got, okChunks = derivedFileHash(e.Chunks)
		if !okChunks {
			return false
		}
	}
	return got == want
}

func (w *binaryWriter) entry(e *Entry, recipeRef string) error {
	if len(e.Path) > math.MaxUint32 || len(e.Kind) > math.MaxUint32 || len(e.LinkTarget) > math.MaxUint32 || len(e.FileHash) > math.MaxUint32 || len(e.Chunks) > math.MaxUint32 {
		return fmt.Errorf("manifest: entry field too large")
	}
	if !validUTF8(e.Path) || !validUTF8(e.Kind) || !validUTF8(e.LinkTarget) {
		return fmt.Errorf("manifest: entry contains invalid UTF-8")
	}
	if recipeRef != "" {
		if _, ok := decodeCanonicalHash(recipeRef); !ok {
			return fmt.Errorf("manifest: invalid recipe reference")
		}
	}
	elide := false
	chunkCount := len(e.Chunks)
	var singleDigest [32]byte
	singleCanonical := false
	if recipeRef != "" {
		chunkCount = 0
	} else if len(e.Chunks) == 0 {
		if want, ok := decodeCanonicalHash(e.FileHash); ok {
			elide = want == blake3.Sum256([]byte(e.LinkTarget))
		}
	} else if len(e.Chunks) == 1 {
		if d, ok := decodeCanonicalHash(e.Chunks[0]); ok {
			singleDigest = d
			singleCanonical = true
			if want, ok := decodeCanonicalHash(e.FileHash); ok {
				elide = want == blake3.Sum256(d[:])
			}
		}
	} else {
		elide = entryFileHashElided(e)
	}
	var flags uint8
	if recipeRef != "" {
		flags |= entryFlagRecipe
	}
	if elide {
		flags |= entryFlagFileHashElide
	}
	w.u32(uint32(len(e.Path)))
	w.u32(e.Mode)
	w.i64(e.Size)
	w.u32(uint32(len(e.Kind)))
	w.u32(uint32(len(e.LinkTarget)))
	w.u8(flags)
	w.u32(uint32(chunkCount))
	w.rawString(e.Path)
	w.rawString(e.Kind)
	w.rawString(e.LinkTarget)
	if !elide {
		if err := w.hashString(e.FileHash); err != nil {
			return err
		}
	}
	if recipeRef != "" {
		return w.digestString(recipeRef)
	}
	if len(e.Chunks) == 0 {
		return nil
	}
	if singleCanonical {
		w.u8(chunkListDigests)
		w.raw(singleDigest[:])
		return nil
	}
	return w.chunkHashes(e.Chunks)
}

func validUTF8(s string) bool {
	return utf8ValidString(s)
}

type binaryReader struct {
	data []byte
	pos  int
}

func (r *binaryReader) remaining() int  { return len(r.data) - r.pos }
func (r *binaryReader) need(n int) bool { return n >= 0 && n <= r.remaining() }
func (r *binaryReader) u8() (uint8, bool) {
	if !r.need(1) {
		return 0, false
	}
	v := r.data[r.pos]
	r.pos++
	return v, true
}
func (r *binaryReader) u32() (uint32, bool) {
	if !r.need(4) {
		return 0, false
	}
	v := binary.LittleEndian.Uint32(r.data[r.pos : r.pos+4])
	r.pos += 4
	return v, true
}
func (r *binaryReader) u64() (uint64, bool) {
	if !r.need(8) {
		return 0, false
	}
	v := binary.LittleEndian.Uint64(r.data[r.pos : r.pos+8])
	r.pos += 8
	return v, true
}

func (r *binaryReader) uvarint() (uint64, bool) {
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
func (r *binaryReader) i64() (int64, bool) {
	v, ok := r.u64()
	return int64(v), ok
}
func (r *binaryReader) bytes(n int) ([]byte, bool) {
	if !r.need(n) {
		return nil, false
	}
	b := r.data[r.pos : r.pos+n]
	r.pos += n
	return b, true
}
func (r *binaryReader) str() (string, bool) {
	n, ok := r.u32()
	if !ok {
		return "", false
	}
	nbytes, ok := r.bytes(int(n))
	if !ok || !utf8ValidBytes(nbytes) {
		return "", false
	}
	return bytesViewString(nbytes), true
}

func (r *binaryReader) hashString(arena *manifestStringArena) (string, bool) {
	tag, ok := r.u8()
	if !ok {
		return "", false
	}
	switch tag {
	case hashTagEmpty:
		return "", true
	case hashTagDigest:
		b, ok := r.bytes(32)
		if !ok {
			return "", false
		}
		if arena == nil {
			var d [32]byte
			copy(d[:], b)
			return hex.EncodeToString(d[:]), true
		}
		out := arena.allocHex(64)
		hex.Encode(out, b)
		return bytesViewString(out), true
	case hashTagString:
		n, ok := r.u32()
		if !ok {
			return "", false
		}
		b, ok := r.bytes(int(n))
		if !ok || !utf8ValidBytes(b) {
			return "", false
		}
		s := bytesViewString(b)
		if s == "" {
			return "", false
		}
		if _, canonical := decodeCanonicalHash(s); canonical {
			return "", false
		}
		return s, true
	}
	return "", false
}

func (r *binaryReader) digestString(arena *manifestStringArena) (string, bool) {
	tag, ok := r.u8()
	if !ok || tag != hashTagDigest {
		return "", false
	}
	b, ok := r.bytes(32)
	if !ok {
		return "", false
	}
	if arena == nil {
		var d [32]byte
		copy(d[:], b)
		return hex.EncodeToString(d[:]), true
	}
	out := arena.allocHex(64)
	hex.Encode(out, b)
	return bytesViewString(out), true
}

func (r *binaryReader) chunkHashes(arena *manifestStringArena, count uint32) (chunks []string, rawDigests []byte, ok bool) {
	mode, ok := r.u8()
	if !ok {
		return nil, nil, false
	}
	if arena == nil {
		arena = &manifestStringArena{}
	}
	switch mode {
	case chunkListDigests:
		if uint64(count)*32 > uint64(r.remaining()) {
			return nil, nil, false
		}
		raw, ok := r.bytes(int(uint64(count) * 32))
		if !ok {
			return nil, nil, false
		}
		chunks = arena.alloc(int(count))
		for i := range chunks {
			out := arena.allocHex(64)
			hex.Encode(out, raw[i*32:(i+1)*32])
			chunks[i] = bytesViewString(out)
		}
		return chunks, raw, true
	case chunkListStrings:
		if uint64(count) > uint64(r.remaining()) {
			return nil, nil, false
		}
		chunks = arena.alloc(int(count))
		allCanonical := true
		for i := range chunks {
			s, ok := r.hashString(arena)
			if !ok {
				return nil, nil, false
			}
			if _, canonical := decodeCanonicalHash(s); !canonical {
				allCanonical = false
			}
			chunks[i] = s
		}
		if allCanonical {
			return nil, nil, false
		}
		return chunks, nil, true
	default:
		return nil, nil, false
	}
}

func (r *binaryReader) entry(arena *manifestStringArena) (Entry, bool) {
	if !r.need(entryHeaderSize) {
		return Entry{}, false
	}
	if arena == nil {
		arena = &manifestStringArena{}
	}
	pathLen, ok1 := r.u32()
	mode, ok2 := r.u32()
	size, ok3 := r.i64()
	kindLen, ok4 := r.u32()
	linkLen, ok5 := r.u32()
	flags, ok6 := r.u8()
	chunkCount, ok7 := r.u32()
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7) {
		return Entry{}, false
	}
	if flags&^(entryFlagRecipe|entryFlagFileHashElide) != 0 {
		return Entry{}, false
	}
	recipeRef := flags&entryFlagRecipe != 0
	elide := flags&entryFlagFileHashElide != 0
	if recipeRef && chunkCount != 0 {
		return Entry{}, false
	}
	path, ok := r.strRawBytesFor(pathLen)
	if !ok {
		return Entry{}, false
	}
	kind, ok := r.strRawBytesFor(kindLen)
	if !ok {
		return Entry{}, false
	}
	link, ok := r.strRawBytesFor(linkLen)
	if !ok {
		return Entry{}, false
	}
	var fileHash string
	if !elide {
		var ok bool
		fileHash, ok = r.hashString(arena)
		if !ok {
			return Entry{}, false
		}
	}
	var (
		chunks     []string
		rawDigests []byte
		recipeHash string
	)
	if recipeRef {
		if elide {
			return Entry{}, false
		}
		var ok bool
		recipeHash, ok = r.digestString(arena)
		if !ok {
			return Entry{}, false
		}
	} else if chunkCount > 0 {
		var ok bool
		chunks, rawDigests, ok = r.chunkHashes(arena, chunkCount)
		if !ok {
			return Entry{}, false
		}
	}
	if elide {
		if recipeRef {
			return Entry{}, false
		}
		if chunkCount > 0 {
			if rawDigests == nil {
				return Entry{}, false
			}
			fileHash = arena.digestString(blake3.Sum256(rawDigests))
		} else {
			fileHash = arena.digestString(blake3.Sum256([]byte(link)))
		}
	}
	return Entry{
		Path:       path,
		Mode:       mode,
		Size:       size,
		Kind:       kind,
		LinkTarget: link,
		FileHash:   fileHash,
		Chunks:     chunks,
		recipeHash: recipeHash,
	}, true
}

func (r *binaryReader) strRawBytesFor(n uint32) (string, bool) {
	b, ok := r.bytes(int(n))
	if !ok || !utf8ValidBytes(b) {
		return "", false
	}
	return bytesViewString(b), true
}

type manifestEncodeOpts struct {
	// recipeIndex maps a manifest entry index (offset by recipeBase) to a
	// recipe hash generated by Build. When non-nil it is authoritative and
	// Entry.recipeHash is ignored.
	recipeIndex map[int]string
	recipeBase  int
	// entryRecipes preserves Entry.recipeHash values (Decode->Encode and
	// public Encode round trips).
	entryRecipes bool
}

func encodeManifest(m Manifest) ([]byte, error) {
	return encodeManifestWithRecipes(m, manifestEncodeOpts{entryRecipes: true})
}

func encodeManifestWithRecipes(m Manifest, opts manifestEncodeOpts) ([]byte, error) {
	if m.Version != Version {
		return nil, fmt.Errorf("manifest: unsupported version %d", m.Version)
	}
	if err := validateManifestShape(&m); err != nil {
		return nil, err
	}
	var kind byte
	switch m.Kind {
	case KindRoot:
		kind = 0
	case KindLeaf:
		kind = 1
	case KindInternal:
		kind = 2
	default:
		return nil, fmt.Errorf("manifest: unsupported kind %q", m.Kind)
	}
	if len(m.Entries) > math.MaxUint32 || len(m.Pages) > math.MaxUint32 || m.TotalFiles < 0 {
		return nil, fmt.Errorf("manifest: manifest too large")
	}
	// Typical file entry encodes to ~120 bytes in v2 (binary digests, elided
	// file hash, one binary chunk digest); reserve enough to avoid repeated
	// buffer growth without over-allocating.
	w := binaryWriter{buf: make([]byte, 0, manifestHeaderSize+len(m.Pages)*80+len(m.Entries)*160)}
	w.rawString(manifestFormatMagic)
	w.u32(manifestCodecVersion)
	w.u8(kind)
	w.buf = append(w.buf, 0, 0, 0)
	w.u64(uint64(m.TotalFiles))
	w.i64(m.TotalBytes)
	w.u32(uint32(len(m.Entries)))
	w.u32(uint32(len(m.Pages)))
	for _, p := range m.Pages {
		if len(p.FirstPath) > math.MaxUint32 || len(p.LastPath) > math.MaxUint32 {
			return nil, fmt.Errorf("manifest: page field too large")
		}
		if !utf8ValidString(p.FirstPath) || !utf8ValidString(p.LastPath) || !utf8ValidString(p.Hash) {
			return nil, fmt.Errorf("manifest: page contains invalid UTF-8")
		}
		if p.FileCount < 0 {
			return nil, fmt.Errorf("manifest: negative file count")
		}
		var pkind byte
		switch p.Kind {
		case "", KindLeaf:
			pkind = 0
		case KindInternal:
			pkind = 1
		default:
			return nil, fmt.Errorf("manifest: unsupported page kind %q", p.Kind)
		}
		w.u32(uint32(len(p.FirstPath)))
		w.u32(uint32(len(p.LastPath)))
		if err := w.hashString(p.Hash); err != nil {
			return nil, err
		}
		w.u8(pkind)
		w.u64(uint64(p.FileCount))
		w.i64(p.TotalBytes)
		w.rawString(p.FirstPath)
		w.rawString(p.LastPath)
	}
	for i := range m.Entries {
		var recipe string
		if opts.recipeIndex != nil {
			recipe = opts.recipeIndex[opts.recipeBase+i]
		} else if opts.entryRecipes {
			recipe = m.Entries[i].recipeHash
		}
		if err := w.entry(&m.Entries[i], recipe); err != nil {
			return nil, err
		}
	}
	return w.buf, nil
}

func decodeManifestBinary(data []byte) (*Manifest, error) {
	if len(data) < manifestHeaderSize || string(data[0:8]) != manifestFormatMagic {
		return nil, fmt.Errorf("manifest: invalid binary header")
	}
	ver := binary.LittleEndian.Uint32(data[8:12])
	if ver != manifestCodecVersion {
		return nil, fmt.Errorf("manifest: unsupported version %d", ver)
	}
	kind := data[12]
	if data[13] != 0 || data[14] != 0 || data[15] != 0 {
		return nil, fmt.Errorf("manifest: nonzero reserved header bytes")
	}
	totalFiles := binary.LittleEndian.Uint64(data[16:24])
	totalBytes := int64(binary.LittleEndian.Uint64(data[24:32]))
	entryCount := binary.LittleEndian.Uint32(data[32:36])
	pageCount := binary.LittleEndian.Uint32(data[36:40])
	if totalFiles > math.MaxInt {
		return nil, fmt.Errorf("manifest: total_files overflow")
	}
	r := binaryReader{data: data, pos: manifestHeaderSize}
	if uint64(pageCount) > uint64(r.remaining()/pageRefHeaderSize+1) {
		return nil, fmt.Errorf("manifest: impossible page count")
	}
	if uint64(entryCount) > uint64(r.remaining()/entryHeaderSize+1) {
		return nil, fmt.Errorf("manifest: impossible entry count")
	}
	arena := &manifestStringArena{blockSize: manifestChunkArenaBlock}
	var pages []PageRef
	if pageCount > 0 {
		pages = make([]PageRef, pageCount)
		for i := range pages {
			if !r.need(pageRefHeaderSize) {
				return nil, fmt.Errorf("manifest: truncated page header")
			}
			firstLen, ok1 := r.u32()
			lastLen, ok2 := r.u32()
			h, ok3 := r.hashString(arena)
			pk, okp := r.u8()
			fileCount, ok4 := r.u64()
			totalBytes, ok5 := r.i64()
			first, ok6 := r.strRawBytesFor(firstLen)
			last, ok7 := r.strRawBytesFor(lastLen)
			if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 && okp) || fileCount > math.MaxInt {
				return nil, fmt.Errorf("manifest: invalid page record")
			}
			var pkind string
			switch pk {
			case 0:
				pkind = KindLeaf
			case 1:
				pkind = KindInternal
			default:
				return nil, fmt.Errorf("manifest: unsupported page kind %d", pk)
			}
			pages[i] = PageRef{FirstPath: first, LastPath: last, Hash: h, Kind: pkind, FileCount: int(fileCount), TotalBytes: totalBytes}
		}
	}
	var entries []Entry
	if entryCount > 0 {
		entries = make([]Entry, entryCount)
		for i := range entries {
			e, ok := r.entry(arena)
			if !ok {
				return nil, fmt.Errorf("manifest: invalid entry record")
			}
			entries[i] = e
		}
	}
	if r.pos != len(data) {
		return nil, fmt.Errorf("manifest: trailing bytes after manifest")
	}
	var kindStr string
	switch kind {
	case 0:
		kindStr = KindRoot
	case 1:
		kindStr = KindLeaf
	case 2:
		kindStr = KindInternal
	default:
		return nil, fmt.Errorf("manifest: unsupported kind %d", kind)
	}
	m := &Manifest{
		Version:    Version,
		Kind:       kindStr,
		TotalFiles: int(totalFiles),
		TotalBytes: totalBytes,
		Entries:    entries,
		Pages:      pages,
	}
	if err := validateManifest(m); err != nil {
		return nil, err
	}
	return m, nil
}

func validateManifest(m *Manifest) error {
	if err := validateManifestShape(m); err != nil {
		return err
	}
	for _, e := range m.Entries {
		if err := ValidateEntryPath(e.Path); err != nil {
			return err
		}
	}
	return nil
}

func validateManifestShape(m *Manifest) error {
	if m.Version != Version {
		return fmt.Errorf("manifest: unsupported version %d", m.Version)
	}
	switch m.Kind {
	case KindRoot:
		if len(m.Entries) > 0 && len(m.Pages) > 0 {
			return fmt.Errorf("manifest: root cannot mix inline entries and pages")
		}
	case KindLeaf:
		if len(m.Pages) > 0 {
			return fmt.Errorf("manifest: leaf page cannot reference child pages")
		}
	case KindInternal:
		if len(m.Entries) > 0 || len(m.Pages) == 0 {
			return fmt.Errorf("manifest: internal page must have child pages only")
		}
	default:
		return fmt.Errorf("manifest: unsupported kind %q", m.Kind)
	}
	pageKind := ""
	for i, p := range m.Pages {
		if p.Hash == "" {
			return fmt.Errorf("manifest: page %d missing hash", i)
		}
		k := p.Kind
		if k == "" {
			k = KindLeaf
		}
		if k != KindLeaf && k != KindInternal {
			return fmt.Errorf("manifest: page %d unsupported kind %q", i, p.Kind)
		}
		if pageKind == "" {
			pageKind = k
		} else if pageKind != k {
			return fmt.Errorf("manifest: page level mixes leaf and internal refs")
		}
		if p.FileCount < 0 {
			return fmt.Errorf("manifest: page %d negative file count", i)
		}
		if p.FirstPath != "" {
			if err := ValidateEntryPath(p.FirstPath); err != nil {
				return err
			}
		}
		if p.LastPath != "" && p.LastPath != "\xff" {
			if err := ValidateEntryPath(p.LastPath); err != nil {
				return err
			}
		}
		if p.FirstPath != "" && p.LastPath != "" && p.LastPath != "\xff" && p.FirstPath > p.LastPath {
			return fmt.Errorf("manifest: page %d first path exceeds last path", i)
		}
		if i > 0 {
			prev := m.Pages[i-1]
			if prev.FirstPath >= p.FirstPath {
				return fmt.Errorf("manifest: page paths not strictly sorted")
			}
			if prev.LastPath != "" && prev.LastPath != "\xff" && p.FirstPath != "" && prev.LastPath >= p.FirstPath {
				return fmt.Errorf("manifest: overlapping page ranges")
			}
		}
	}
	return nil
}

func dirChildKindByte(kind string) (byte, bool) {
	switch kind {
	case "dir":
		return 0, true
	case "file", "":
		return 1, true
	case "symlink":
		return 2, true
	}
	return 0, false
}

func dirChildKindString(b byte) (string, bool) {
	switch b {
	case 0:
		return "dir", true
	case 1:
		return "file", true
	case 2:
		return "symlink", true
	}
	return "", false
}

func dirChildPath(dir, name string) string {
	name = strings.TrimSuffix(name, "/")
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func encodeDirIndex(idx *DirIndex) ([]byte, error) {
	if idx == nil {
		return nil, fmt.Errorf("manifest: nil dir index")
	}
	if idx.Version != DirIndexVersion {
		return nil, fmt.Errorf("manifest: dirs unsupported version %d", idx.Version)
	}
	if len(idx.Views) > math.MaxUint32 || len(idx.Dirs) > math.MaxUint32 || idx.TotalFiles < 0 {
		return nil, fmt.Errorf("manifest: dir index too large")
	}
	var flags uint32
	if idx.ReadmeEntry != nil {
		flags |= 1
	}
	totalChildren := 0
	for _, children := range idx.Dirs {
		totalChildren += len(children)
	}
	w := binaryWriter{buf: make([]byte, 0, dirIndexHeaderSize+len(idx.Views)*32+len(idx.Dirs)*64+totalChildren*112)}
	w.rawString(dirIndexFormatMagic)
	w.u32(dirIndexCodecVersion)
	w.u32(flags)
	w.u64(uint64(idx.TotalFiles))
	w.i64(idx.TotalBytes)
	w.u32(uint32(len(idx.Views)))
	w.u32(uint32(len(idx.Dirs)))
	if err := w.hashString(idx.ManifestHash); err != nil {
		return nil, err
	}
	w.str(idx.ReadmePath)
	if err := w.hashString(idx.ReadmeLeafHash); err != nil {
		return nil, err
	}
	if idx.ReadmeEntry != nil {
		if err := w.entry(idx.ReadmeEntry, ""); err != nil {
			return nil, err
		}
	}
	for _, v := range idx.Views {
		w.str(v)
	}
	dirNames := make([]string, 0, len(idx.Dirs))
	for d := range idx.Dirs {
		dirNames = append(dirNames, d)
	}
	sort.Strings(dirNames)
	for _, d := range dirNames {
		children := idx.Dirs[d]
		if len(children) > math.MaxUint32 {
			return nil, fmt.Errorf("manifest: too many dir children")
		}
		w.str(d)
		w.uvarint(uint64(len(children)))
		for i := range children {
			c := &children[i]
			if c.Files < 0 {
				return nil, fmt.Errorf("manifest: negative dir child file count")
			}
			if c.Size < 0 {
				return nil, fmt.Errorf("manifest: negative dir child size")
			}
			kb, ok := dirChildKindByte(c.Kind)
			if !ok {
				return nil, fmt.Errorf("manifest: invalid dir child kind %q", c.Kind)
			}
			w.str(c.Name)
			w.u8(kb)
			w.uvarint(uint64(c.Size))
			w.uvarint(uint64(c.Files))
		}
	}
	return w.buf, nil
}

func decodeDirIndexBinary(data []byte) (*DirIndex, error) {
	if len(data) < dirIndexHeaderSize || string(data[0:8]) != dirIndexFormatMagic {
		return nil, fmt.Errorf("manifest: invalid dir index header")
	}
	ver := binary.LittleEndian.Uint32(data[8:12])
	if ver != dirIndexCodecVersion {
		return nil, fmt.Errorf("manifest: dirs unsupported version %d", ver)
	}
	flags := binary.LittleEndian.Uint32(data[12:16])
	if flags&^uint32(1) != 0 {
		return nil, fmt.Errorf("manifest: unsupported dir index flags %d", flags)
	}
	totalFiles := binary.LittleEndian.Uint64(data[16:24])
	totalBytes := int64(binary.LittleEndian.Uint64(data[24:32]))
	viewCount := binary.LittleEndian.Uint32(data[32:36])
	dirCount := binary.LittleEndian.Uint32(data[36:40])
	if totalFiles > math.MaxInt {
		return nil, fmt.Errorf("manifest: dir index total_files overflow")
	}
	r := binaryReader{data: data, pos: dirIndexHeaderSize}
	arena := &manifestStringArena{blockSize: manifestChunkArenaBlock}
	manifestHash, ok := r.hashString(arena)
	if !ok {
		return nil, fmt.Errorf("manifest: truncated dir index")
	}
	readmePath, ok := r.str()
	if !ok {
		return nil, fmt.Errorf("manifest: truncated dir index")
	}
	readmeLeaf, ok := r.hashString(arena)
	if !ok {
		return nil, fmt.Errorf("manifest: truncated dir index")
	}
	// Validate the attacker-controlled count before using it as a map hint:
	// make(map, hugeHint) eagerly allocates buckets and could OOM on a tiny
	// malicious object. Each dir record needs at least a 4-byte path length.
	if uint64(dirCount) > uint64(r.remaining()/4+1) {
		return nil, fmt.Errorf("manifest: impossible dir count")
	}
	idx := &DirIndex{
		Version:        DirIndexVersion,
		ManifestHash:   manifestHash,
		TotalFiles:     int(totalFiles),
		TotalBytes:     totalBytes,
		ReadmePath:     readmePath,
		ReadmeLeafHash: readmeLeaf,
		Dirs:           make(map[string][]DirChild, dirCount),
	}
	if flags&1 != 0 {
		e, ok := r.entry(arena)
		if !ok {
			return nil, fmt.Errorf("manifest: invalid readme entry")
		}
		idx.ReadmeEntry = &e
	}
	if uint64(viewCount) > uint64(r.remaining()/4+1) {
		return nil, fmt.Errorf("manifest: impossible view count")
	}
	if viewCount > 0 {
		idx.Views = make([]string, viewCount)
		for i := range idx.Views {
			v, ok := r.str()
			if !ok {
				return nil, fmt.Errorf("manifest: invalid view path")
			}
			idx.Views[i] = v
		}
	}
	// DirChild v2 records: name string + kind byte + uvarint size + uvarint
	// files; Path is reconstructed from the parent dir key + name (>= 7 bytes).
	const minDirChildRecord = 7
	for i := uint32(0); i < dirCount; i++ {
		dir, ok := r.str()
		if !ok {
			return nil, fmt.Errorf("manifest: invalid dir path")
		}
		childCount, ok := r.uvarint()
		if !ok || childCount > uint64(r.remaining()/minDirChildRecord+1) {
			return nil, fmt.Errorf("manifest: invalid child count")
		}
		if childCount > uint64(math.MaxInt) {
			return nil, fmt.Errorf("manifest: too many dir children")
		}
		var children []DirChild
		if childCount > 0 {
			children = make([]DirChild, int(childCount))
		}
		for j := range children {
			name, ok1 := r.str()
			kb, ok2 := r.u8()
			size, ok3 := r.uvarint()
			files, ok4 := r.uvarint()
			kind, ok5 := dirChildKindString(kb)
			if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
				return nil, fmt.Errorf("manifest: invalid dir child")
			}
			if size > math.MaxInt64 || files > math.MaxInt {
				return nil, fmt.Errorf("manifest: dir child value overflow")
			}
			children[j] = DirChild{
				Name:  name,
				Path:  dirChildPath(dir, name),
				Kind:  kind,
				Size:  int64(size),
				Files: int(files),
			}
		}
		if _, dup := idx.Dirs[dir]; dup {
			return nil, fmt.Errorf("manifest: duplicate dir %q", dir)
		}
		idx.Dirs[dir] = children
	}
	if r.pos != len(data) {
		return nil, fmt.Errorf("manifest: trailing bytes after dir index")
	}
	if idx.ManifestHash != "" && !utf8ValidString(idx.ManifestHash) {
		return nil, fmt.Errorf("manifest: invalid manifest hash")
	}
	return idx, nil
}

func encodeLeafAccelerator(acc *LeafAccelerator) ([]byte, error) {
	if acc == nil {
		return nil, fmt.Errorf("manifest: nil leaf accelerator")
	}
	if acc.Version != LeafAcceleratorVersion {
		return nil, fmt.Errorf("manifest: leaf accelerator unsupported version %d", acc.Version)
	}
	if len(acc.Packs) > math.MaxUint32 || len(acc.Chunks) > math.MaxUint32 {
		return nil, fmt.Errorf("manifest: leaf accelerator too large")
	}
	packs := append([]string(nil), acc.Packs...)
	sort.Strings(packs)
	packIdx := make(map[string]uint32, len(packs))
	for i, p := range packs {
		if _, dup := packIdx[p]; dup {
			return nil, fmt.Errorf("manifest: duplicate pack %q", p)
		}
		packIdx[p] = uint32(i)
	}
	chunkKeys := make([]string, 0, len(acc.Chunks))
	for k := range acc.Chunks {
		chunkKeys = append(chunkKeys, k)
	}
	sort.Strings(chunkKeys)
	w := binaryWriter{buf: make([]byte, 0, 40+len(packs)*48+len(chunkKeys)*64)}
	w.rawString(acceleratorFormatMagic)
	w.u32(acceleratorCodecVersion)
	w.u32(0)
	if err := w.hashString(acc.Hash); err != nil {
		return nil, err
	}
	w.u32(uint32(len(packs)))
	w.u32(uint32(len(chunkKeys)))
	for _, p := range packs {
		if err := w.hashString(p); err != nil {
			return nil, err
		}
	}
	for _, k := range chunkKeys {
		c := acc.Chunks[k]
		if c.PackIdx < 0 || c.PackIdx >= len(acc.Packs) || c.Offset < 0 || c.StoredLen <= 0 || c.RawLen < 0 {
			return nil, fmt.Errorf("manifest: invalid chunk locator for %s", k)
		}
		pack := acc.Packs[c.PackIdx]
		pi, ok := packIdx[pack]
		if !ok {
			return nil, fmt.Errorf("manifest: invalid chunk locator for %s", k)
		}
		if err := w.hashString(k); err != nil {
			return nil, err
		}
		w.uvarint(uint64(pi))
		w.uvarint(uint64(c.Offset))
		w.uvarint(uint64(c.StoredLen))
		w.uvarint(uint64(c.RawLen))
		w.u8(c.Compression)
	}
	return w.buf, nil
}

func decodeLeafAcceleratorBinary(data []byte) (*LeafAccelerator, error) {
	if len(data) < 16 || string(data[0:8]) != acceleratorFormatMagic {
		return nil, fmt.Errorf("manifest: invalid leaf accelerator header")
	}
	ver := binary.LittleEndian.Uint32(data[8:12])
	if ver != acceleratorCodecVersion {
		return nil, fmt.Errorf("manifest: leaf accelerator unsupported version %d", ver)
	}
	if binary.LittleEndian.Uint32(data[12:16]) != 0 {
		return nil, fmt.Errorf("manifest: nonzero reserved leaf accelerator header")
	}
	r := binaryReader{data: data, pos: 16}
	arena := &manifestStringArena{blockSize: manifestChunkArenaBlock}
	hash, ok := r.hashString(arena)
	if !ok {
		return nil, fmt.Errorf("manifest: truncated leaf accelerator")
	}
	packCount, ok1 := r.u32()
	chunkCount, ok2 := r.u32()
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("manifest: truncated leaf accelerator counts")
	}
	// Each chunk record needs at least its hash-string tag (1 byte) + four
	// uvarints + compression byte = 6 bytes.
	const minAccelChunkRecord = 6
	// Each pack entry needs at least its hash-string tag (1 byte).
	if uint64(packCount) > uint64(r.remaining()+1) || uint64(chunkCount) > uint64(r.remaining()/minAccelChunkRecord+1) {
		return nil, fmt.Errorf("manifest: impossible leaf accelerator counts")
	}
	packs := make([]string, packCount)
	for i := range packs {
		p, ok := r.hashString(arena)
		if !ok {
			return nil, fmt.Errorf("manifest: invalid pack hash")
		}
		packs[i] = p
	}
	chunks := make(map[string]CompactLoc, chunkCount)
	for i := uint32(0); i < chunkCount; i++ {
		k, ok := r.hashString(arena)
		if !ok {
			return nil, fmt.Errorf("manifest: invalid chunk hash")
		}
		packIdx, ok1 := r.uvarint()
		offset, ok2 := r.uvarint()
		stored, ok3 := r.uvarint()
		raw, ok4 := r.uvarint()
		comp, ok5 := r.u8()
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			return nil, fmt.Errorf("manifest: truncated chunk locator")
		}
		if packIdx > math.MaxInt || offset > math.MaxInt64 || stored > math.MaxInt64 || raw > math.MaxInt64 {
			return nil, fmt.Errorf("manifest: chunk locator overflow")
		}
		if _, dup := chunks[k]; dup {
			return nil, fmt.Errorf("manifest: duplicate chunk locator %q", k)
		}
		chunks[k] = CompactLoc{PackIdx: int(packIdx), Offset: int64(offset), StoredLen: int64(stored), RawLen: int64(raw), Compression: comp}
	}
	if r.pos != len(data) {
		return nil, fmt.Errorf("manifest: trailing bytes after leaf accelerator")
	}
	acc := &LeafAccelerator{
		Version: LeafAcceleratorVersion,
		Hash:    hash,
		Packs:   packs,
		Chunks:  chunks,
	}
	for chunkHash, c := range acc.Chunks {
		if chunkHash == "" {
			return nil, fmt.Errorf("manifest: leaf accelerator %s has empty chunk hash", hash)
		}
		if c.PackIdx < 0 || c.PackIdx >= len(acc.Packs) {
			return nil, fmt.Errorf("manifest: leaf accelerator %s chunk %s pack index %d out of range (%d packs)", hash, chunkHash, c.PackIdx, len(acc.Packs))
		}
		if c.Offset < 0 || c.StoredLen <= 0 || c.RawLen < 0 {
			return nil, fmt.Errorf("manifest: leaf accelerator %s chunk %s invalid bounds", hash, chunkHash)
		}
	}
	return acc, nil
}

func encodeRecipe(chunks []string) ([]byte, error) {
	if len(chunks) == 0 {
		return nil, fmt.Errorf("manifest: recipe requires at least one chunk")
	}
	if len(chunks) > math.MaxUint32 {
		return nil, fmt.Errorf("manifest: recipe too large")
	}
	w := binaryWriter{buf: make([]byte, 0, recipeHeaderSize+1+len(chunks)*33)}
	w.rawString(recipeFormatMagic)
	w.u32(recipeCodecVersion)
	w.u32(0)
	w.u32(uint32(len(chunks)))
	if err := w.chunkHashes(chunks); err != nil {
		return nil, err
	}
	return w.buf, nil
}

func encodeFileContent(chunks []string) ([]byte, error) {
	if len(chunks) == 0 {
		return nil, fmt.Errorf("manifest: file content requires at least one chunk")
	}
	if len(chunks) > math.MaxUint32 {
		return nil, fmt.Errorf("manifest: file content too large")
	}
	for _, c := range chunks {
		if _, ok := decodeCanonicalHash(c); !ok {
			return nil, fmt.Errorf("manifest: file content chunk hash must be a canonical digest")
		}
	}
	w := binaryWriter{buf: make([]byte, 0, fileContentHeaderSize+1+len(chunks)*32)}
	w.rawString(fileContentFormatMagic)
	w.u32(fileContentCodecVersion)
	w.u32(0)
	w.u32(uint32(len(chunks)))
	if err := w.chunkHashes(chunks); err != nil {
		return nil, err
	}
	return w.buf, nil
}

func decodeFileContentBinary(data []byte) ([]string, error) {
	if len(data) < fileContentHeaderSize || string(data[0:8]) != fileContentFormatMagic {
		return nil, fmt.Errorf("manifest: invalid file content header")
	}
	ver := binary.LittleEndian.Uint32(data[8:12])
	if ver != fileContentCodecVersion {
		return nil, fmt.Errorf("manifest: unsupported file content version %d", ver)
	}
	if binary.LittleEndian.Uint32(data[12:16]) != 0 {
		return nil, fmt.Errorf("manifest: nonzero reserved file content header")
	}
	count := binary.LittleEndian.Uint32(data[16:20])
	if count == 0 {
		return nil, fmt.Errorf("manifest: empty file content")
	}
	r := binaryReader{data: data, pos: fileContentHeaderSize}
	arena := &manifestStringArena{blockSize: manifestChunkArenaBlock}
	chunks, _, ok := r.chunkHashes(arena, count)
	if !ok {
		return nil, fmt.Errorf("manifest: invalid file content chunk list")
	}
	if r.pos != len(data) {
		return nil, fmt.Errorf("manifest: trailing bytes after file content")
	}
	for _, c := range chunks {
		if _, ok := decodeCanonicalHash(c); !ok {
			return nil, fmt.Errorf("manifest: non-canonical file content chunk hash")
		}
	}
	return chunks, nil
}

func decodeRecipeBinary(data []byte) ([]string, error) {
	if len(data) < recipeHeaderSize || string(data[0:8]) != recipeFormatMagic {
		return nil, fmt.Errorf("manifest: invalid recipe header")
	}
	ver := binary.LittleEndian.Uint32(data[8:12])
	if ver != recipeCodecVersion {
		return nil, fmt.Errorf("manifest: unsupported recipe version %d", ver)
	}
	if binary.LittleEndian.Uint32(data[12:16]) != 0 {
		return nil, fmt.Errorf("manifest: nonzero reserved recipe header")
	}
	count := binary.LittleEndian.Uint32(data[16:20])
	if count == 0 {
		return nil, fmt.Errorf("manifest: empty recipe")
	}
	r := binaryReader{data: data, pos: recipeHeaderSize}
	arena := &manifestStringArena{blockSize: manifestChunkArenaBlock}
	chunks, _, ok := r.chunkHashes(arena, count)
	if !ok {
		return nil, fmt.Errorf("manifest: invalid recipe chunk list")
	}
	if r.pos != len(data) {
		return nil, fmt.Errorf("manifest: trailing bytes after recipe")
	}
	return chunks, nil
}
