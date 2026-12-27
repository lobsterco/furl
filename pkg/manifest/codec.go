package manifest

// Canonical binary encoding for manifests, directory indexes, and leaf
// accelerators.
//
// Why binary: manifests and sidecars are large, high-frequency objects whose
// JSON encoding/decoding showed up as the top allocation source during
// commit/status. All formats below are deterministic little-endian byte
// layouts with an explicit 8-byte magic and u32 format version. Strings are
// UTF-8 bytes with a u32 length prefix. Decoders validate every length/offset
// and UTF-8 before returning zero-copy string views into the input buffer
// (the caller must keep the input buffer immutable while results are used).
//
// Manifest objects (manifests/<hash>.zst after zstd/decompression):
//
//	offset size  field
//	0      8     magic "FURLMFMT"
//	8      4     format version (u32 = 1)
//	12     1     kind (0 = root, 1 = leaf)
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
//	u32 first_path_len | u32 last_path_len | u32 hash_len |
//	u64 file_count | i64 total_bytes |
//	first_path bytes | last_path bytes | hash bytes
//
// Entry record:
//
//	u32 path_len | u32 mode | i64 size | u32 kind_len | u32 link_target_len |
//	u32 file_hash_len | u32 chunk_count |
//	path bytes | kind bytes | link_target bytes | file_hash bytes |
//	chunk_count * (u32 len | chunk hash bytes)
//
// The manifest hash is BLAKE3 over these exact uncompressed bytes.
//
// Directory index sidecars (dirs/<manifestHash>.zst):
//
//	offset size  field
//	0      8     magic "FURLDIRM"
//	8      4     format version (u32 = 2)
//	12     4     flags (bit 0 = readme_entry present; other bits zero)
//	16     8     total_files (u64)
//	24     8     total_bytes (i64)
//	32     4     view_count (u32)
//	36     4     dir_count (u32)
//	40     ...   manifest_hash string, readme_path string,
//	             readme_leaf_hash string, optional Entry record (readme_entry),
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
//	8      4     format version (u32 = 2)
//	12     4     reserved (must be zero)
//	16     ...   hash string (u32 len + bytes) — leaf/root hash
//	...          u32 pack_count | u32 chunk_count
//	...          pack_count strings (sorted pack hashes)
//	...          chunk_count records:
//	               u32 chunk_hash_len | chunk_hash bytes |
//	               uvarint pack_idx | uvarint offset | uvarint stored_len |
//	               uvarint raw_len | u8 compression
//	             (records sorted by chunk hash bytes)
//
// Leaf accelerators v2 contain chunk locations only; entries live in the
// canonical manifest leaf so sidecars no longer duplicate them. All strings
// must be valid UTF-8. All counts are validated against remaining input before
// allocation.

import (
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"unsafe"
)

const (
	manifestFormatMagic     = "FURLMFMT"
	dirIndexFormatMagic     = "FURLDIRM"
	acceleratorFormatMagic  = "FURLLOCA"
	codecVersion            = 1
	dirIndexCodecVersion    = 2
	acceleratorCodecVersion = 2
	manifestHeaderSize      = 40
	dirIndexHeaderSize      = 40
	pageRefHeaderSize       = 28
	entryHeaderSize         = 32
	dirChildHeaderSize      = 28
)

// manifestStringArena bump-allocates []string blocks for decoded chunk lists so
// binary decoding does not allocate one slice per entry.
type manifestStringArena struct {
	block     []string
	blockSize int
}

const manifestChunkArenaBlock = 1024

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

func bytesViewString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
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

func (w *binaryWriter) entry(e *Entry) error {
	if len(e.Path) > math.MaxUint32 || len(e.Kind) > math.MaxUint32 || len(e.LinkTarget) > math.MaxUint32 || len(e.FileHash) > math.MaxUint32 || len(e.Chunks) > math.MaxUint32 {
		return fmt.Errorf("manifest: entry field too large")
	}
	if !validUTF8(e.Path) || !validUTF8(e.Kind) || !validUTF8(e.LinkTarget) || !validUTF8(e.FileHash) {
		return fmt.Errorf("manifest: entry contains invalid UTF-8")
	}
	w.u32(uint32(len(e.Path)))
	w.u32(e.Mode)
	w.i64(e.Size)
	w.u32(uint32(len(e.Kind)))
	w.u32(uint32(len(e.LinkTarget)))
	w.u32(uint32(len(e.FileHash)))
	w.u32(uint32(len(e.Chunks)))
	w.rawString(e.Path)
	w.rawString(e.Kind)
	w.rawString(e.LinkTarget)
	w.rawString(e.FileHash)
	for _, c := range e.Chunks {
		if len(c) > math.MaxUint32 || !validUTF8(c) {
			return fmt.Errorf("manifest: invalid chunk hash")
		}
		w.str(c)
	}
	return nil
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

func (r *binaryReader) entry(arena *manifestStringArena) (Entry, bool) {
	if !r.need(entryHeaderSize) {
		return Entry{}, false
	}
	pathLen, ok1 := r.u32()
	mode, ok2 := r.u32()
	size, ok3 := r.i64()
	kindLen, ok4 := r.u32()
	linkLen, ok5 := r.u32()
	hashLen, ok6 := r.u32()
	chunkCount, ok7 := r.u32()
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7) {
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
	hash, ok := r.strRawBytesFor(hashLen)
	if !ok {
		return Entry{}, false
	}
	if chunkCount > uint32(r.remaining()/4) {
		return Entry{}, false
	}
	var chunks []string
	if chunkCount > 0 {
		chunks = arena.alloc(int(chunkCount))
		for i := range chunks {
			c, ok := r.str()
			if !ok {
				return Entry{}, false
			}
			chunks[i] = c
		}
	}
	return Entry{
		Path:       path,
		Mode:       mode,
		Size:       size,
		Kind:       kind,
		LinkTarget: link,
		FileHash:   hash,
		Chunks:     chunks,
	}, true
}

func (r *binaryReader) strRawBytesFor(n uint32) (string, bool) {
	b, ok := r.bytes(int(n))
	if !ok || !utf8ValidBytes(b) {
		return "", false
	}
	return bytesViewString(b), true
}

func encodeManifest(m Manifest) ([]byte, error) {
	if m.Version != Version {
		return nil, fmt.Errorf("manifest: unsupported version %d", m.Version)
	}
	var kind byte
	switch m.Kind {
	case KindRoot:
		kind = 0
	case KindLeaf:
		kind = 1
	default:
		return nil, fmt.Errorf("manifest: unsupported kind %q", m.Kind)
	}
	if len(m.Entries) > math.MaxUint32 || len(m.Pages) > math.MaxUint32 || m.TotalFiles < 0 {
		return nil, fmt.Errorf("manifest: manifest too large")
	}
	// Typical file entry encodes to ~190 bytes (64-byte hash + path + one
	// 64-byte chunk hash); reserve enough to avoid repeated buffer growth.
	w := binaryWriter{buf: make([]byte, 0, manifestHeaderSize+len(m.Pages)*96+len(m.Entries)*224)}
	w.rawString(manifestFormatMagic)
	w.u32(codecVersion)
	w.u8(kind)
	w.buf = append(w.buf, 0, 0, 0)
	w.u64(uint64(m.TotalFiles))
	w.i64(m.TotalBytes)
	w.u32(uint32(len(m.Entries)))
	w.u32(uint32(len(m.Pages)))
	for _, p := range m.Pages {
		if len(p.FirstPath) > math.MaxUint32 || len(p.LastPath) > math.MaxUint32 || len(p.Hash) > math.MaxUint32 {
			return nil, fmt.Errorf("manifest: page field too large")
		}
		if !utf8ValidString(p.FirstPath) || !utf8ValidString(p.LastPath) || !utf8ValidString(p.Hash) {
			return nil, fmt.Errorf("manifest: page contains invalid UTF-8")
		}
		if p.FileCount < 0 {
			return nil, fmt.Errorf("manifest: negative file count")
		}
		w.u32(uint32(len(p.FirstPath)))
		w.u32(uint32(len(p.LastPath)))
		w.u32(uint32(len(p.Hash)))
		w.u64(uint64(p.FileCount))
		w.i64(p.TotalBytes)
		w.rawString(p.FirstPath)
		w.rawString(p.LastPath)
		w.rawString(p.Hash)
	}
	for i := range m.Entries {
		if err := w.entry(&m.Entries[i]); err != nil {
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
	if ver != codecVersion {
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
	var pages []PageRef
	if pageCount > 0 {
		pages = make([]PageRef, pageCount)
		for i := range pages {
			if !r.need(pageRefHeaderSize) {
				return nil, fmt.Errorf("manifest: truncated page header")
			}
			firstLen, _ := r.u32()
			lastLen, _ := r.u32()
			hashLen, _ := r.u32()
			fileCount, _ := r.u64()
			totalBytes, _ := r.i64()
			first, ok1 := r.strRawBytesFor(firstLen)
			last, ok2 := r.strRawBytesFor(lastLen)
			hash, ok3 := r.strRawBytesFor(hashLen)
			if !ok1 || !ok2 || !ok3 || fileCount > math.MaxInt {
				return nil, fmt.Errorf("manifest: invalid page record")
			}
			pages[i] = PageRef{FirstPath: first, LastPath: last, Hash: hash, FileCount: int(fileCount), TotalBytes: totalBytes}
		}
	}
	var entries []Entry
	if entryCount > 0 {
		entries = make([]Entry, entryCount)
		arena := &manifestStringArena{blockSize: manifestChunkArenaBlock}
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
	default:
		return nil, fmt.Errorf("manifest: unsupported kind %d", kind)
	}
	m := &Manifest{
		Version:    codecVersion,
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
	if m.Version != Version {
		return fmt.Errorf("manifest: unsupported version %d", m.Version)
	}
	for _, e := range m.Entries {
		if err := ValidateEntryPath(e.Path); err != nil {
			return err
		}
	}
	for _, p := range m.Pages {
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
	w.str(idx.ManifestHash)
	w.str(idx.ReadmePath)
	w.str(idx.ReadmeLeafHash)
	if idx.ReadmeEntry != nil {
		if err := w.entry(idx.ReadmeEntry); err != nil {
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
	manifestHash, ok := r.str()
	if !ok {
		return nil, fmt.Errorf("manifest: truncated dir index")
	}
	readmePath, ok := r.str()
	if !ok {
		return nil, fmt.Errorf("manifest: truncated dir index")
	}
	readmeLeaf, ok := r.str()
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
		arena := &manifestStringArena{blockSize: manifestChunkArenaBlock}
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
	w := binaryWriter{buf: make([]byte, 0, 64+len(packs)*96+len(chunkKeys)*96)}
	w.rawString(acceleratorFormatMagic)
	w.u32(acceleratorCodecVersion)
	w.u32(0)
	w.str(acc.Hash)
	w.u32(uint32(len(packs)))
	w.u32(uint32(len(chunkKeys)))
	for _, p := range packs {
		w.str(p)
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
		w.str(k)
		w.uvarint(uint64(pi))
		w.uvarint(uint64(c.Offset))
		w.uvarint(uint64(c.StoredLen))
		w.uvarint(uint64(c.RawLen))
		w.u8(c.Compression)
	}
	return w.buf, nil
}

func decodeLeafAcceleratorBinary(data []byte) (*LeafAccelerator, error) {
	if len(data) < 28 || string(data[0:8]) != acceleratorFormatMagic {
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
	hash, ok := r.str()
	if !ok {
		return nil, fmt.Errorf("manifest: truncated leaf accelerator")
	}
	packCount, ok1 := r.u32()
	chunkCount, ok2 := r.u32()
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("manifest: truncated leaf accelerator counts")
	}
	// Each chunk record needs at least its 4-byte key length + five varint/u8
	// fields = 9 bytes.
	const minAccelChunkRecord = 9
	if uint64(packCount) > uint64(r.remaining()/4+1) || uint64(chunkCount) > uint64(r.remaining()/minAccelChunkRecord+1) {
		return nil, fmt.Errorf("manifest: impossible leaf accelerator counts")
	}
	packs := make([]string, packCount)
	for i := range packs {
		p, ok := r.str()
		if !ok {
			return nil, fmt.Errorf("manifest: invalid pack hash")
		}
		packs[i] = p
	}
	chunks := make(map[string]CompactLoc, chunkCount)
	for i := uint32(0); i < chunkCount; i++ {
		k, ok := r.str()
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
