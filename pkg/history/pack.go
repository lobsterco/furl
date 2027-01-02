// Package history implements the packed VCS-history object layout.
//
// Immutable history metadata (commit records, manifests, derived dir/loc
// accelerators, chunk-list recipes, and commit-log chunks) is stored as members
// of immutable content-addressed packs under history/packs/. A content-addressed
// index under history/indexes/ maps logical object keys to (pack, offset,
// length) so reads stay single-range GETs. Mutable/control objects (config.json,
// keys/, refs/, events/) stay loose and pass through to the underlying store.
//
// Pack v2 stores canonical *plaintext* member bytes (not already-compressed
// object wire frames) with per-member compression metadata, optional delta
// encoding against another member in the same pack, and per-member AEAD sealing
// on encrypted repositories. Readers reconstruct canonical plaintext or wire
// bytes on demand, verifying content-addressed member hashes.
package history

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

const (
	PackMagic        = "FURLHIST"
	packTrailerMagic = "TSIHLRUF"
	PackVersion      = uint16(2)
	PackHeaderLen    = 12
	packTrailerLen   = 12

	// PacksPrefix and IndexesPrefix are the physical namespaces for packed
	// history metadata.
	PacksPrefix      = "history/packs/"
	IndexesPrefix    = "history/indexes/"
	TombstonesPrefix = "history/tombstones/"

	// DefaultPackTargetBytes bounds memory buffered before an online commit's
	// metadata pack is flushed. Bulk import batches fill packs of this size.
	DefaultPackTargetBytes = 64 << 20
	MinPackTargetBytes     = 1 << 20
	MaxPackTargetBytes     = 256 << 20

	// Entry payload encodings (Entry.Codec).
	memberCodecRaw       uint8 = 0 // payload is canonical plaintext bytes
	memberCodecZstd      uint8 = 1 // payload is zstd(plaintext)
	memberCodecDeltaZstd uint8 = 2 // payload is zstd(dict=base plaintext)(plaintext)
	memberCodecOpaque    uint8 = 3 // payload is opaque wire bytes (legacy/fallback)

	// Entry.Flags bits.
	entryFlagSealed uint8 = 1 << 0

	// Delta encoding bounds. Delta operates on canonical plaintext and bases
	// are always earlier members in the same pack, giving a bounded acyclic
	// chain.
	MaxDeltaChainDepth = 4
	MaxDeltaBaseBytes  = 512 << 10
	deltaDictID        = 1

	// MaxMemberPlainBytes caps decoded member size to prevent decompression
	// amplification from a corrupt/malicious footer/index.
	MaxMemberPlainBytes = 512 << 20
)

// Logical-kind names stored in pack footers and indexes.
const (
	KindCommit      = "commit"
	KindManifest    = "manifest"
	KindRecipe      = "recipe"
	KindFileContent = "filecontent"
	KindDir         = "dir"
	KindLoc         = "loc"
	KindLog         = "log"
)

// ErrCorruptPack means a pack or index failed structural or hash validation.
var ErrCorruptPack = errors.New("history: corrupt history pack")

// commitKeyPrefix is the logical object-key prefix for commit records. Commit
// keys are bare hashes (commits/<hash>); the removed ".json" suffix is not
// recognized.
const commitKeyPrefix = "commits/"

// Entry locates one logical history object inside a pack. Key is the logical
// object key (for example commits/<hash>) callers use with store.Store;
// Kind and Hash are redundant, validated metadata used for reconstruction.
//
// Offset/StoredLen describe the encoded payload bytes inside the pack; RawLen
// is the canonical plaintext length. Codec describes payload framing, Flags
// records AEAD sealing, BaseOffset names the earlier delta base member's offset
// in the same pack, and Hint is a content-similarity hint used only to cluster
// delta candidates during compaction.
type Entry struct {
	Key        string `json:"key"`
	Kind       string `json:"kind"`
	Hash       string `json:"hash"`
	Offset     int64  `json:"offset"`
	StoredLen  int64  `json:"stored_len"`
	RawLen     int64  `json:"raw_len"`
	Codec      uint8  `json:"codec,omitempty"`
	Flags      uint8  `json:"flags,omitempty"`
	BaseOffset int64  `json:"base_offset,omitempty"`
	Hint       uint64 `json:"hint,omitempty"`
}

// PackInfo describes one finished history pack.
type PackInfo struct {
	PackHash string
	PackSize int64
	Entries  []Entry
}

type packFooter struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

var (
	zstdEncoderPool = sync.Pool{New: func() any {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil
		}
		return enc
	}}
	zstdDecoderPool = sync.Pool{New: func() any {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20))
		if err != nil {
			return nil
		}
		return dec
	}}
)

func zstdCompress(data []byte) ([]byte, error) {
	if enc, _ := zstdEncoderPool.Get().(*zstd.Encoder); enc != nil {
		defer zstdEncoderPool.Put(enc)
		return enc.EncodeAll(data, nil), nil
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil), nil
}

func zstdDecompress(data []byte) ([]byte, error) {
	if dec, _ := zstdDecoderPool.Get().(*zstd.Decoder); dec != nil {
		defer zstdDecoderPool.Put(dec)
		return dec.DecodeAll(data, nil)
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	return dec.DecodeAll(data, nil)
}

// zstdCompressDict compresses plain using base plaintext as a raw zstd
// dictionary. Delta operates on canonical uncompressed plaintext bytes.
func zstdCompressDict(plain, base []byte) ([]byte, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderDictRaw(deltaDictID, base))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(plain, nil), nil
}

func zstdDecompressDict(payload, base []byte) ([]byte, error) {
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20), zstd.WithDecoderDictRaw(deltaDictID, base))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	return dec.DecodeAll(payload, nil)
}

// contentHint computes a deterministic similarity hint from sampled fixed
// windows of canonical plaintext. Members with the same hint are clustered
// together for delta encoding; it is purely an optimization hint and is never
// trusted for correctness.
func contentHint(b []byte) uint64 {
	if len(b) == 0 {
		return 0
	}
	const window = 64
	const samples = 16
	if len(b) < window {
		return hash64(b)
	}
	var best uint64
	first := true
	consider := func(off int) {
		if off < 0 {
			off = 0
		}
		if off+window > len(b) {
			off = len(b) - window
		}
		h := hash64(b[off : off+window])
		if first || h < best {
			best = h
			first = false
		}
	}
	// Sample fixed offsets from the start and from the end so in-place field
	// updates leave most sampled windows identical.
	step := 256
	for i := 0; i < samples/2; i++ {
		consider(i * step)
		consider(len(b) - (i+1)*step)
	}
	return best
}

func hash64(b []byte) uint64 {
	sum := blake3.Sum256(b)
	return binary.LittleEndian.Uint64(sum[:8])
}

// commitKey returns the logical key for a commit hash.
func commitKey(hash string) string { return commitKeyPrefix + hash }

// parseCommitKey extracts a commit hash from a logical commit key, rejecting
// nested paths and the removed ".json" suffix.
func parseCommitKey(key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, commitKeyPrefix)
	if !ok || rest == "" || strings.Contains(rest, "/") || strings.HasSuffix(rest, ".json") {
		return "", false
	}
	return rest, true
}

// LogicalKey returns the logical object key for a content kind/hash pair.
func LogicalKey(kind, hash string) string {
	switch kind {
	case KindCommit:
		return commitKey(hash)
	case KindManifest:
		return "manifests/" + hash + ".zst"
	case KindRecipe:
		return "manifests/" + hash + ".rcp"
	case KindFileContent:
		return "files/" + hash + ".flc"
	case KindDir:
		return "dirs/" + hash + ".zst"
	case KindLoc:
		return "locs/" + hash + ".zst"
	case KindLog:
		return "logs/" + hash + ".zst"
	default:
		return ""
	}
}

// ParseLogicalKey classifies a logical metadata key.
func ParseLogicalKey(key string) (kind, hash string, ok bool) {
	if h, ok := parseCommitKey(key); ok {
		return KindCommit, h, true
	}
	switch {
	case len(key) > len("manifests/")+len(".zst") && key[:len("manifests/")] == "manifests/" && key[len(key)-len(".zst"):] == ".zst":
		return KindManifest, key[len("manifests/") : len(key)-len(".zst")], true
	case len(key) > len("manifests/")+len(".rcp") && key[:len("manifests/")] == "manifests/" && key[len(key)-len(".rcp"):] == ".rcp":
		return KindRecipe, key[len("manifests/") : len(key)-len(".rcp")], true
	case len(key) > len("files/")+len(".flc") && key[:len("files/")] == "files/" && key[len(key)-len(".flc"):] == ".flc":
		return KindFileContent, key[len("files/") : len(key)-len(".flc")], true
	case len(key) > len("dirs/")+len(".zst") && key[:len("dirs/")] == "dirs/" && key[len(key)-len(".zst"):] == ".zst":
		return KindDir, key[len("dirs/") : len(key)-len(".zst")], true
	case len(key) > len("locs/")+len(".zst") && key[:len("locs/")] == "locs/" && key[len(key)-len(".zst"):] == ".zst":
		return KindLoc, key[len("locs/") : len(key)-len(".zst")], true
	case len(key) > len("logs/")+len(".zst") && key[:len("logs/")] == "logs/" && key[len(key)-len(".zst"):] == ".zst":
		return KindLog, key[len("logs/") : len(key)-len(".zst")], true
	}
	return "", "", false
}

// aadFor derives the per-object AEAD associated data from kind/hash, matching
// the canonical metadata writers (manifest:<hash>, dirs:<hash>, locs:<hash>,
// logs:v1:<anchor>, commit:<hash>, recipe:<hash>, file:<fileHash>).
func aadFor(kind, hash string) string {
	switch kind {
	case KindManifest:
		return "manifest:" + hash
	case KindRecipe:
		return "recipe:" + hash
	case KindFileContent:
		return "file:" + hash
	case KindDir:
		return "dirs:" + hash
	case KindLoc:
		return "locs:" + hash
	case KindLog:
		return "logs:v1:" + hash
	case KindCommit:
		return "commit:" + hash
	}
	return ""
}

// logicalCompressed reports whether the object's wire frame is zstd-compressed
// before optional sealing.
func logicalCompressed(kind string) bool {
	switch kind {
	case KindManifest, KindDir, KindLoc, KindLog:
		return true
	}
	return false
}

// isContentAddressed reports whether the member hash equals BLAKE3 (or keyed
// BLAKE3) of its canonical plaintext bytes. File-content records are keyed by
// their file Merkle root over chunk digests, not a plaintext hash, so their
// integrity is verified by the manifest decoder (ReadFileContentSealed)
// instead of the pack layer.
func isContentAddressed(kind string) bool {
	switch kind {
	case KindCommit, KindManifest, KindRecipe:
		return true
	}
	return false
}

// isValidPackHash reports whether s is a canonical lowercase 64-char hex digest.
func isValidPackHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validateEntry(e Entry, packLen int64) error {
	if e.Key == "" || e.Kind == "" || e.Hash == "" {
		return fmt.Errorf("%w: entry missing key/kind/hash", ErrCorruptPack)
	}
	if k, h, ok := ParseLogicalKey(e.Key); !ok || k != e.Kind || h != e.Hash {
		return fmt.Errorf("%w: entry %q kind/hash mismatch", ErrCorruptPack, e.Key)
	}
	if e.Offset < PackHeaderLen {
		return fmt.Errorf("%w: entry %q offset %d before payload", ErrCorruptPack, e.Key, e.Offset)
	}
	if e.StoredLen < 0 || e.RawLen < 0 {
		return fmt.Errorf("%w: entry %q negative length", ErrCorruptPack, e.Key)
	}
	if e.RawLen > MaxMemberPlainBytes {
		return fmt.Errorf("%w: entry %q raw length %d too large", ErrCorruptPack, e.Key, e.RawLen)
	}
	if packLen > 0 && e.Offset+e.StoredLen > packLen-packTrailerLen {
		return fmt.Errorf("%w: entry %q out of bounds (offset=%d len=%d packLen=%d)", ErrCorruptPack, e.Key, e.Offset, e.StoredLen, packLen)
	}
	if e.Codec > memberCodecOpaque {
		return fmt.Errorf("%w: entry %q unsupported codec %d", ErrCorruptPack, e.Key, e.Codec)
	}
	if e.Flags&^entryFlagSealed != 0 {
		return fmt.Errorf("%w: entry %q unsupported flags %d", ErrCorruptPack, e.Key, e.Flags)
	}
	if e.Codec == memberCodecDeltaZstd {
		if e.BaseOffset <= 0 {
			return fmt.Errorf("%w: entry %q delta without base", ErrCorruptPack, e.Key)
		}
		if e.BaseOffset >= e.Offset {
			return fmt.Errorf("%w: entry %q delta base offset %d not before offset %d", ErrCorruptPack, e.Key, e.BaseOffset, e.Offset)
		}
	} else if e.BaseOffset != 0 {
		return fmt.Errorf("%w: entry %q non-delta with base offset", ErrCorruptPack, e.Key)
	}
	return nil
}

func validateEntrySet(entries []Entry, payloadEnd int64) error {
	sorted := append([]Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Offset != sorted[j].Offset {
			return sorted[i].Offset < sorted[j].Offset
		}
		return sorted[i].Key < sorted[j].Key
	})
	byOffset := make(map[int64]Entry, len(sorted))
	var prevEnd int64
	for _, e := range sorted {
		if err := validateEntry(e, 0); err != nil {
			return err
		}
		if e.Offset < PackHeaderLen || e.StoredLen < 0 || e.Offset+e.StoredLen > payloadEnd {
			return fmt.Errorf("%w: entry %q out of payload bounds (offset=%d len=%d payloadEnd=%d)", ErrCorruptPack, e.Key, e.Offset, e.StoredLen, payloadEnd)
		}
		if prevEnd > e.Offset {
			return fmt.Errorf("%w: overlapping entry %q", ErrCorruptPack, e.Key)
		}
		prevEnd = e.Offset + e.StoredLen
		if _, dup := byOffset[e.Offset]; dup {
			return fmt.Errorf("%w: duplicate entry offset %d", ErrCorruptPack, e.Offset)
		}
		byOffset[e.Offset] = e
	}
	// Validate delta chains: every base exists in this pack, is not opaque, and
	// the chain depth stays bounded (and acyclic by offset ordering).
	depthMemo := make(map[int64]int, len(sorted))
	var depth func(e Entry, seen map[int64]bool) (int, error)
	depth = func(e Entry, seen map[int64]bool) (int, error) {
		if d, ok := depthMemo[e.Offset]; ok {
			return d, nil
		}
		if e.Codec != memberCodecDeltaZstd {
			depthMemo[e.Offset] = 0
			return 0, nil
		}
		if seen[e.Offset] {
			return 0, fmt.Errorf("%w: delta cycle at %q", ErrCorruptPack, e.Key)
		}
		seen[e.Offset] = true
		defer delete(seen, e.Offset)
		base, ok := byOffset[e.BaseOffset]
		if !ok {
			return 0, fmt.Errorf("%w: entry %q missing delta base at %d", ErrCorruptPack, e.Key, e.BaseOffset)
		}
		if base.Codec == memberCodecOpaque {
			return 0, fmt.Errorf("%w: entry %q delta base is opaque", ErrCorruptPack, e.Key)
		}
		if base.RawLen > MaxDeltaBaseBytes {
			return 0, fmt.Errorf("%w: entry %q delta base %q exceeds %d bytes", ErrCorruptPack, e.Key, base.Key, MaxDeltaBaseBytes)
		}
		d, err := depth(base, seen)
		if err != nil {
			return 0, err
		}
		if d+1 > MaxDeltaChainDepth {
			return 0, fmt.Errorf("%w: entry %q delta chain exceeds %d", ErrCorruptPack, e.Key, MaxDeltaChainDepth)
		}
		depthMemo[e.Offset] = d + 1
		return d + 1, nil
	}
	for _, e := range sorted {
		if _, err := depth(e, map[int64]bool{}); err != nil {
			return err
		}
	}
	return nil
}

// packMember is the canonical input to a pack writer: either plaintext (the
// normal path) or opaque wire bytes (fallback for non-canonical writes).
type packMember struct {
	key    string
	kind   string
	hash   string
	plain  []byte
	wire   []byte
	opaque bool
}

// packWriter incrementally encodes members into one or more deterministic
// content-addressed packs. Payload order follows the order add is called;
// footer entries are sorted by logical key. When delta is enabled, adjacent
// members sharing a (kind, hint) group are delta-encoded against a bounded
// chain of earlier members in the same pack.
type packWriter struct {
	cipher *furlcrypto.Cipher
	target int64
	delta  bool
	emit   func(raw []byte, info PackInfo) error

	buf      bytes.Buffer
	entries  []Entry
	seenKeys map[string]struct{}

	chainSet   bool
	chainKind  string
	chainHint  uint64
	chainPlain []byte
	chainOff   int64
	chainDepth int
}

func newPackWriter(cipher *furlcrypto.Cipher, target int64, delta bool, emit func([]byte, PackInfo) error) *packWriter {
	if target <= 0 {
		target = DefaultPackTargetBytes
	}
	return &packWriter{cipher: cipher, target: target, delta: delta, emit: emit}
}

func (w *packWriter) resetChain() {
	w.chainSet = false
	w.chainPlain = nil
	w.chainOff = 0
	w.chainDepth = 0
}

func (w *packWriter) resetPack() {
	w.buf.Reset()
	w.entries = w.entries[:0]
	clear(w.seenKeys)
	w.resetChain()
}

// add encodes one member into the current pack, flushing the pack first if the
// target size would be exceeded.
func (w *packWriter) add(m packMember) error {
	if w.seenKeys == nil {
		w.seenKeys = map[string]struct{}{}
	}
	if _, dup := w.seenKeys[m.key]; dup {
		return fmt.Errorf("history: duplicate entry %q in pack", m.key)
	}
	w.seenKeys[m.key] = struct{}{}
	if w.buf.Len() == 0 {
		w.buf.WriteString(PackMagic)
		_ = binary.Write(&w.buf, binary.LittleEndian, PackVersion)
		_ = binary.Write(&w.buf, binary.LittleEndian, uint16(0))
	}
	if w.buf.Len() >= PackHeaderLen && int64(w.buf.Len()) >= w.target && len(w.entries) > 0 {
		if err := w.flush(); err != nil {
			return err
		}
		w.buf.WriteString(PackMagic)
		_ = binary.Write(&w.buf, binary.LittleEndian, PackVersion)
		_ = binary.Write(&w.buf, binary.LittleEndian, uint16(0))
	}
	entry := Entry{
		Key:  m.key,
		Kind: m.kind,
		Hash: m.hash,
	}
	offset := int64(w.buf.Len())
	entry.Offset = offset
	var (
		payload []byte
		codec   uint8
		baseOff int64
		hint    uint64
		err     error
	)
	if m.opaque {
		codec = memberCodecOpaque
		payload = m.wire
		entry.RawLen = int64(len(m.wire))
	} else {
		plain := m.plain
		entry.RawLen = int64(len(plain))
		hint = contentHint(plain)
		full, cerr := zstdCompress(plain)
		if cerr != nil {
			return cerr
		}
		payload = full
		codec = memberCodecZstd
		if len(plain) < len(full) {
			payload = plain
			codec = memberCodecRaw
		}
		if w.delta && w.chainSet && w.chainKind == m.kind && w.chainHint == hint &&
			w.chainDepth < MaxDeltaChainDepth && len(w.chainPlain) > 0 && len(w.chainPlain) <= MaxDeltaBaseBytes &&
			len(plain) > 0 {
			if dict, derr := zstdCompressDict(plain, w.chainPlain); derr == nil && len(dict) < len(payload) {
				payload = dict
				codec = memberCodecDeltaZstd
				baseOff = w.chainOff
			}
		}
		if w.cipher != nil {
			payload, err = w.cipher.Seal(furlcrypto.DomainMeta, aadFor(m.kind, m.hash), payload)
			if err != nil {
				return err
			}
			entry.Flags |= entryFlagSealed
		}
	}
	if err != nil {
		return err
	}
	entry.StoredLen = int64(len(payload))
	entry.Codec = codec
	entry.BaseOffset = baseOff
	entry.Hint = hint
	w.buf.Write(payload)
	w.entries = append(w.entries, entry)
	if !m.opaque {
		if codec == memberCodecDeltaZstd {
			w.chainSet = true
			w.chainKind = m.kind
			w.chainHint = hint
			w.chainPlain = m.plain
			w.chainOff = offset
			w.chainDepth++
		} else {
			w.chainSet = true
			w.chainKind = m.kind
			w.chainHint = hint
			w.chainPlain = m.plain
			w.chainOff = offset
			w.chainDepth = 0
		}
	} else {
		w.resetChain()
	}
	return nil
}

// flush finalizes the current pack, invokes the emit callback, and resets the
// writer for the next pack.
func (w *packWriter) flush() error {
	if len(w.entries) == 0 {
		return nil
	}
	entries := append([]Entry(nil), w.entries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	footerJSON, err := json.Marshal(packFooter{Version: int(PackVersion), Entries: entries})
	if err != nil {
		return err
	}
	footer, err := zstdCompress(footerJSON)
	if err != nil {
		return err
	}
	footerOff := int64(w.buf.Len())
	if w.cipher != nil {
		footer, err = w.cipher.Seal(furlcrypto.DomainMeta, "history-pack-footer", footer)
		if err != nil {
			return err
		}
	}
	if len(footer) > int(^uint32(0)) {
		return fmt.Errorf("history: pack footer too large")
	}
	w.buf.Write(footer)
	_ = binary.Write(&w.buf, binary.LittleEndian, uint32(len(footer)))
	w.buf.WriteString(packTrailerMagic)
	raw := w.buf.Bytes()
	packLen := int64(len(raw))
	// Re-validate the offsets we just wrote before publishing bytes.
	sortedByOffset := append([]Entry(nil), entries...)
	sort.Slice(sortedByOffset, func(i, j int) bool { return sortedByOffset[i].Offset < sortedByOffset[j].Offset })
	var prevEnd int64
	for _, e := range sortedByOffset {
		if e.Offset < PackHeaderLen || e.Offset+e.StoredLen > footerOff {
			return fmt.Errorf("%w: member %q out of payload bounds", ErrCorruptPack, e.Key)
		}
		if prevEnd > e.Offset {
			return fmt.Errorf("%w: overlapping member %q", ErrCorruptPack, e.Key)
		}
		prevEnd = e.Offset + e.StoredLen
	}
	if err := validateEntrySet(entries, footerOff); err != nil {
		return err
	}
	sum := blake3.Sum256(raw)
	info := PackInfo{
		PackHash: fmt.Sprintf("%x", sum[:]),
		PackSize: packLen,
		Entries:  entries,
	}
	// Copy the bytes for the callback; resetPack reuses the buffer.
	rawCopy := append([]byte(nil), raw...)
	if err := w.emit(rawCopy, info); err != nil {
		return err
	}
	w.resetPack()
	return nil
}

// finish flushes any buffered pack.
func (w *packWriter) finish() error {
	if len(w.entries) == 0 {
		return nil
	}
	return w.flush()
}

// encodePack builds a single canonical history pack from members (sorted by
// key) without delta encoding. Retained for simple tests and small flushes.
func encodePack(members []packMember, cipher *furlcrypto.Cipher) ([]byte, PackInfo, error) {
	sorted := append([]packMember(nil), members...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].key < sorted[j].key })
	var (
		gotRaw  []byte
		gotInfo PackInfo
		called  bool
	)
	w := newPackWriter(cipher, int64(^uint64(0)>>1), false, func(raw []byte, info PackInfo) error {
		gotRaw = raw
		gotInfo = info
		called = true
		return nil
	})
	for _, m := range sorted {
		if err := w.add(m); err != nil {
			return nil, PackInfo{}, err
		}
	}
	if err := w.finish(); err != nil {
		return nil, PackInfo{}, err
	}
	if !called {
		// Empty pack: still emit a valid header/footer.
		return nil, PackInfo{}, fmt.Errorf("history: cannot encode empty pack")
	}
	return gotRaw, gotInfo, nil
}

func decodeFooter(footerBytes []byte, cipher *furlcrypto.Cipher) ([]Entry, error) {
	if cipher != nil {
		opened, err := cipher.Open(furlcrypto.DomainMeta, "history-pack-footer", footerBytes)
		if err != nil {
			return nil, err
		}
		footerBytes = opened
	}
	plain, err := zstdDecompress(footerBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: decode footer: %v", ErrCorruptPack, err)
	}
	var f packFooter
	if err := json.Unmarshal(plain, &f); err != nil {
		return nil, fmt.Errorf("%w: parse footer: %v", ErrCorruptPack, err)
	}
	if f.Version != int(PackVersion) {
		return nil, fmt.Errorf("%w: unsupported footer version %d", ErrCorruptPack, f.Version)
	}
	seen := make(map[string]struct{}, len(f.Entries))
	for _, e := range f.Entries {
		if err := validateEntry(e, 0); err != nil {
			return nil, err
		}
		if _, dup := seen[e.Key]; dup {
			return nil, fmt.Errorf("%w: duplicate entry %q", ErrCorruptPack, e.Key)
		}
		seen[e.Key] = struct{}{}
	}
	return f.Entries, nil
}

// ReadPackFooter recovers a pack's member table from its trailing footer using
// two small range reads, allowing history indexes to be rebuilt if lost.
func ReadPackFooter(ctx context.Context, st store.Store, packHash string, packSize int64, cipher *furlcrypto.Cipher) ([]Entry, error) {
	if !isValidPackHash(packHash) {
		return nil, fmt.Errorf("%w: invalid pack hash %q", ErrCorruptPack, packHash)
	}
	packKey := PacksPrefix + packHash + ".pack"
	if packSize < PackHeaderLen+packTrailerLen {
		return nil, fmt.Errorf("%w: pack %s too small", ErrCorruptPack, packHash)
	}
	tail, err := readRangeAll(ctx, st, packKey, packSize-packTrailerLen, packTrailerLen)
	if err != nil {
		return nil, err
	}
	if len(tail) != packTrailerLen {
		return nil, fmt.Errorf("%w: short trailer read (%d/%d bytes)", ErrCorruptPack, len(tail), packTrailerLen)
	}
	if string(tail[4:12]) != packTrailerMagic {
		return nil, fmt.Errorf("%w: bad trailer magic", ErrCorruptPack)
	}
	footerLen := int64(binary.LittleEndian.Uint32(tail[:4]))
	if footerLen <= 0 || footerLen > packSize-PackHeaderLen-packTrailerLen {
		return nil, fmt.Errorf("%w: invalid footer length %d", ErrCorruptPack, footerLen)
	}
	footer, err := readRangeAll(ctx, st, packKey, packSize-packTrailerLen-footerLen, footerLen)
	if err != nil {
		return nil, err
	}
	if int64(len(footer)) != footerLen {
		return nil, fmt.Errorf("%w: short footer read (%d/%d bytes)", ErrCorruptPack, len(footer), footerLen)
	}
	entries, err := decodeFooter(footer, cipher)
	if err != nil {
		return nil, err
	}
	payloadEnd := packSize - packTrailerLen - footerLen
	if err := validateEntrySet(entries, payloadEnd); err != nil {
		return nil, err
	}
	return entries, nil
}

func readRangeAll(ctx context.Context, st store.Store, key string, off, n int64) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	rc, err := st.GetRange(ctx, key, off, n)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, n))
}
