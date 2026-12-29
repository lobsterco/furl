// Package history implements the packed VCS-history object layout.
//
// Immutable history metadata (commit records, manifests, derived dir/loc
// accelerators, and commit-log chunks) is stored as members of immutable
// content-addressed packs (deterministic bytes for unencrypted repos; encrypted
// footers use randomized AEAD sealing) under history/packs/ instead of as loose objects. A small
// content-addressed index under history/indexes/ maps logical object keys to
// (pack, offset, length) so reads stay single-range GETs. Mutable/control
// objects (config.json, keys/, refs/, events/) stay loose and pass through to
// the underlying store unchanged.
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
	"sync"

	"github.com/klauspost/compress/zstd"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

const (
	PackMagic        = "FURLHIST"
	packTrailerMagic = "TSIHLRUF"
	PackVersion      = uint16(1)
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
)

// Logical-kind names stored in pack footers and indexes.
const (
	KindCommit   = "commit"
	KindManifest = "manifest"
	KindRecipe   = "recipe"
	KindDir      = "dir"
	KindLoc      = "loc"
	KindLog      = "log"
)

// ErrCorruptPack means a pack or index failed structural or hash validation.
var ErrCorruptPack = errors.New("history: corrupt history pack")

// Entry locates one logical history object inside a pack. Key is the logical
// object key (for example snapshots/<hash>.json) callers use with store.Store;
// Kind and Hash are redundant, validated metadata used for reconstruction.
type Entry struct {
	Key       string `json:"key"`
	Kind      string `json:"kind"`
	Hash      string `json:"hash"`
	Offset    int64  `json:"offset"`
	StoredLen int64  `json:"stored_len"`
	RawLen    int64  `json:"raw_len"`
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

// LogicalKey returns the logical object key for a content kind/hash pair.
func LogicalKey(kind, hash string) string {
	switch kind {
	case KindCommit:
		return "commits/" + hash + ".json"
	case KindManifest:
		return "manifests/" + hash + ".zst"
	case KindRecipe:
		return "manifests/" + hash + ".rcp"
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
	switch {
	case len(key) > len("commits/")+len(".json") && key[:len("commits/")] == "commits/" && key[len(key)-len(".json"):] == ".json":
		return KindCommit, key[len("commits/") : len(key)-len(".json")], true
	case len(key) > len("manifests/")+len(".zst") && key[:len("manifests/")] == "manifests/" && key[len(key)-len(".zst"):] == ".zst":
		return KindManifest, key[len("manifests/") : len(key)-len(".zst")], true
	case len(key) > len("manifests/")+len(".rcp") && key[:len("manifests/")] == "manifests/" && key[len(key)-len(".rcp"):] == ".rcp":
		return KindRecipe, key[len("manifests/") : len(key)-len(".rcp")], true
	case len(key) > len("dirs/")+len(".zst") && key[:len("dirs/")] == "dirs/" && key[len(key)-len(".zst"):] == ".zst":
		return KindDir, key[len("dirs/") : len(key)-len(".zst")], true
	case len(key) > len("locs/")+len(".zst") && key[:len("locs/")] == "locs/" && key[len(key)-len(".zst"):] == ".zst":
		return KindLoc, key[len("locs/") : len(key)-len(".zst")], true
	case len(key) > len("logs/")+len(".zst") && key[:len("logs/")] == "logs/" && key[len(key)-len(".zst"):] == ".zst":
		return KindLog, key[len("logs/") : len(key)-len(".zst")], true
	}
	return "", "", false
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
	if packLen > 0 && e.Offset+e.StoredLen > packLen-packTrailerLen {
		return fmt.Errorf("%w: entry %q out of bounds (offset=%d len=%d packLen=%d)", ErrCorruptPack, e.Key, e.Offset, e.StoredLen, packLen)
	}
	return nil
}

// encodePack builds a canonical history pack from members in the provided
// order (callers sort by logical key before calling). Bytes are deterministic
// for unencrypted repos; encrypted footers are sealed with a fresh nonce.
func encodePack(members []member, cipher *furlcrypto.Cipher) ([]byte, PackInfo, error) {
	var buf bytes.Buffer
	buf.Grow(PackHeaderLen + 1024)
	buf.WriteString(PackMagic)
	_ = binary.Write(&buf, binary.LittleEndian, PackVersion)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	entries := make([]Entry, 0, len(members))
	for _, m := range members {
		if len(m.data) == 0 {
			// Empty members are valid objects (for example an empty JSON
			// document); still write a zero-length payload entry.
		}
		entry := Entry{
			Key:       m.key,
			Kind:      m.kind,
			Hash:      m.hash,
			Offset:    int64(buf.Len()),
			StoredLen: int64(len(m.data)),
			RawLen:    int64(len(m.data)),
		}
		buf.Write(m.data)
		entries = append(entries, entry)
	}
	footerJSON, err := json.Marshal(packFooter{Version: int(PackVersion), Entries: entries})
	if err != nil {
		return nil, PackInfo{}, err
	}
	// The footer is compressed to keep per-pack bytes small and sealed on
	// encrypted repositories so pack listings do not reveal member layout.
	footer, err := zstdCompress(footerJSON)
	if err != nil {
		return nil, PackInfo{}, err
	}
	footerOff := int64(buf.Len())
	if cipher != nil {
		footer, err = cipher.Seal(furlcrypto.DomainMeta, "history-pack-footer", footer)
		if err != nil {
			return nil, PackInfo{}, err
		}
	}
	if len(footer) > int(^uint32(0)) {
		return nil, PackInfo{}, fmt.Errorf("history: pack footer too large")
	}
	buf.Write(footer)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(footer)))
	buf.WriteString(packTrailerMagic)
	raw := buf.Bytes()
	sum := blake3.Sum256(raw)
	hash := fmt.Sprintf("%x", sum[:])

	// Rebase stored offsets to the final pack bytes (they already are) and
	// validate the footer bounds against the complete object.
	packLen := int64(len(raw))
	for i := range entries {
		if entries[i].Offset < PackHeaderLen || entries[i].Offset+entries[i].StoredLen > footerOff {
			return nil, PackInfo{}, fmt.Errorf("%w: member %q out of payload bounds", ErrCorruptPack, entries[i].Key)
		}
	}
	return raw, PackInfo{PackHash: hash, PackSize: packLen, Entries: entries}, nil
}

type member struct {
	key  string
	kind string
	hash string
	data []byte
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

// validateEntrySet validates entry bounds against the payload end and rejects
// overlapping members (sorted by offset).
func validateEntrySet(entries []Entry, payloadEnd int64) error {
	sorted := append([]Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Offset != sorted[j].Offset {
			return sorted[i].Offset < sorted[j].Offset
		}
		return sorted[i].Key < sorted[j].Key
	})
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
	}
	return nil
}

// ReadPackFooter recovers a pack's member table from its trailing footer using
// two small range reads, allowing history indexes to be rebuilt if lost.
func ReadPackFooter(ctx context.Context, st store.Store, packHash string, packSize int64, cipher *furlcrypto.Cipher) ([]Entry, error) {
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
