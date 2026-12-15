// Package manifest defines furl's immutable snapshot graph: the two-level
// Prolly manifest, snapshots, refs, and ignore rules.
package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
)

// Manifest layout constants.
const (
	InlineMaxEntries = 2048
	splitMask        = 2047
	MaxLeafEntries   = 4096
	Version          = 1

	KindRoot = "root"
	KindLeaf = "leaf"
)

// Entry is one tracked path.
type Entry struct {
	Path       string   `json:"path"`
	Kind       string   `json:"kind,omitempty"`
	Mode       uint32   `json:"mode"`
	Size       int64    `json:"size"`
	FileHash   string   `json:"file_hash"`
	Chunks     []string `json:"chunks,omitempty"`
	LinkTarget string   `json:"link_target,omitempty"`
}

// IsSymlink reports whether the entry is a symbolic link.
func (e Entry) IsSymlink() bool { return e.Kind == "symlink" }

// NormalizedKind returns the canonical entry kind ("file" when Kind is empty,
// matching the omitempty JSON contract in docs/03-manifest-and-snapshots.md).
func (e Entry) NormalizedKind() string {
	if e.Kind == "" {
		return "file"
	}
	return e.Kind
}

// PageRef points at one leaf of a multi-page manifest.
type PageRef struct {
	FirstPath  string `json:"first_path"`
	LastPath   string `json:"last_path"`
	Hash       string `json:"hash"`
	FileCount  int    `json:"file_count"`
	TotalBytes int64  `json:"total_bytes"`
}

// Manifest is either a whole snapshot (root, possibly with inlined entries)
// or one leaf page.
type Manifest struct {
	Version    int       `json:"version"`
	Kind       string    `json:"kind"`
	TotalFiles int       `json:"total_files,omitempty"`
	TotalBytes int64     `json:"total_bytes,omitempty"`
	Entries    []Entry   `json:"entries,omitempty"`
	Pages      []PageRef `json:"pages,omitempty"`
}

// Leaf is a built leaf page awaiting persistence.
type Leaf struct {
	Hash     string
	Manifest Manifest
}

// Built is the result of building a manifest from entries.
type Built struct {
	Root     Manifest
	RootHash string
	Leaves   []Leaf
}

// ValidateEntryPath rejects repo-relative paths that would escape the
// checkout, reference reserved metadata directories, or use non-portable
// separators. Only the explicitly tracked repository configuration under
// .furl/ (.furl/views/**, .furl/diff.toml, .furl/allowed_signers) is allowed.
func ValidateEntryPath(p string) error {
	if p == "" {
		return fmt.Errorf("manifest: invalid entry path %q: empty path", p)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("manifest: invalid entry path %q: leading or trailing slash", p)
	}
	if strings.ContainsRune(p, '\\') || strings.ContainsRune(p, 0) {
		return fmt.Errorf("manifest: invalid entry path %q: forbidden character", p)
	}
	segments := strings.Split(p, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("manifest: invalid entry path %q: invalid path segment", p)
		}
	}
	first := strings.ToLower(segments[0])
	if first == ".git" {
		return fmt.Errorf("manifest: invalid entry path %q: .git is reserved", p)
	}
	if first == ".furl" {
		if len(segments) == 1 {
			return fmt.Errorf("manifest: invalid entry path %q: .furl is reserved", p)
		}
		rel := strings.Join(segments[1:], "/")
		switch {
		case len(segments) == 2 && (segments[1] == "diff.toml" || segments[1] == "allowed_signers"):
			return nil
		case len(segments) >= 3 && strings.EqualFold(segments[1], "views"):
			return nil
		default:
			return fmt.Errorf("manifest: invalid entry path %q: .furl/%s is not tracked", p, rel)
		}
	}
	return nil
}

// Encode renders a manifest as canonical JSON.
func Encode(m Manifest) ([]byte, error) {
	if m.Entries == nil {
		m.Entries = nil
	}
	if m.Pages == nil {
		m.Pages = nil
	}
	return json.Marshal(m)
}

// Decode parses a manifest.
func Decode(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Version != Version {
		return nil, fmt.Errorf("manifest: unsupported version %d", m.Version)
	}
	for _, e := range m.Entries {
		if err := ValidateEntryPath(e.Path); err != nil {
			return nil, err
		}
	}
	for _, p := range m.Pages {
		if p.FirstPath != "" {
			if err := ValidateEntryPath(p.FirstPath); err != nil {
				return nil, err
			}
		}
		if p.LastPath != "" && p.LastPath != "\xff" {
			if err := ValidateEntryPath(p.LastPath); err != nil {
				return nil, err
			}
		}
	}
	return &m, nil
}

// Manifests are addressed by the (optionally keyed) BLAKE3 digest of their canonical JSON.
func hashOf(m Manifest, cipher *furlcrypto.Cipher) (string, error) {
	b, err := Encode(m)
	if err != nil {
		return "", err
	}
	return chunk.Hex(cipher.ChunkID(b)), nil
}

func isSplitBoundary(path string) bool {
	h := chunk.HashBytes([]byte(path))
	v := uint16(h[0]) | uint16(h[1])<<8
	return v&splitMask == 0
}

// Build sorts entries, rejects duplicates, and produces either a single
// inlined root (small repos) or a two-level Prolly tree.
func Build(entries []Entry) (*Built, error) {
	return BuildWithCipher(entries, nil)
}

// BuildWithCipher builds a manifest whose hashes use cipher's keyed BLAKE3 when non-nil.
func BuildWithCipher(entries []Entry, cipher *furlcrypto.Cipher) (*Built, error) {
	sorted := make([]Entry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })

	var totalBytes int64
	for i, e := range sorted {
		if err := ValidateEntryPath(e.Path); err != nil {
			return nil, err
		}
		if i > 0 && sorted[i-1].Path == e.Path {
			return nil, fmt.Errorf("manifest: duplicate path %q", e.Path)
		}
		totalBytes += e.Size
	}

	if len(sorted) <= InlineMaxEntries {
		root := Manifest{
			Version:    Version,
			Kind:       KindRoot,
			TotalFiles: len(sorted),
			TotalBytes: totalBytes,
			Entries:    sorted,
		}
		hash, err := hashOf(root, cipher)
		if err != nil {
			return nil, err
		}
		return &Built{Root: root, RootHash: hash}, nil
	}

	var leaves []Leaf
	var pages []PageRef
	start := 0
	for i := 0; i < len(sorted); i++ {
		last := i == len(sorted)-1
		boundary := isSplitBoundary(sorted[i].Path)
		size := i - start + 1
		if !last && !boundary && size < MaxLeafEntries {
			continue
		}
		pageEntries := sorted[start : i+1]
		leaf := Manifest{Version: Version, Kind: KindLeaf, Entries: pageEntries}
		hash, err := hashOf(leaf, cipher)
		if err != nil {
			return nil, err
		}
		leaves = append(leaves, Leaf{Hash: hash, Manifest: leaf})
		pages = append(pages, PageRef{
			FirstPath:  pageEntries[0].Path,
			LastPath:   pageEntries[len(pageEntries)-1].Path,
			Hash:       hash,
			FileCount:  len(pageEntries),
			TotalBytes: sumSizes(pageEntries),
		})
		start = i + 1
	}

	root := Manifest{
		Version:    Version,
		Kind:       KindRoot,
		TotalFiles: len(sorted),
		TotalBytes: totalBytes,
		Pages:      pages,
	}
	hash, err := hashOf(root, cipher)
	if err != nil {
		return nil, err
	}
	return &Built{Root: root, RootHash: hash, Leaves: leaves}, nil
}

func sumSizes(entries []Entry) int64 {
	var n int64
	for _, e := range entries {
		n += e.Size
	}
	return n
}

func compress(data []byte) ([]byte, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil), nil
}

var zstdDecoderPool = sync.Pool{
	New: func() any {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20))
		if err != nil {
			return nil
		}
		return dec
	},
}

func decompress(data []byte) ([]byte, error) {
	dec, _ := zstdDecoderPool.Get().(*zstd.Decoder)
	if dec == nil {
		var err error
		dec, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20))
		if err != nil {
			return nil, err
		}
	}
	defer zstdDecoderPool.Put(dec)
	return dec.DecodeAll(data, nil)
}

// Write persists an unencrypted manifest object and returns its hash.
func Write(ctx context.Context, st store.Store, m Manifest) (string, error) {
	return WriteSealed(ctx, st, m, nil)
}

// WriteSealed persists and optionally encrypts a manifest object.
func WriteSealed(ctx context.Context, st store.Store, m Manifest, cipher *furlcrypto.Cipher) (string, error) {
	plain, err := Encode(m)
	if err != nil {
		return "", err
	}
	hash := chunk.Hex(cipher.ChunkID(plain))
	blob, err := compress(plain)
	if err != nil {
		return "", err
	}
	if cipher != nil {
		blob, err = cipher.Seal(furlcrypto.DomainMeta, "manifest:"+hash, blob)
		if err != nil {
			return "", err
		}
	}
	key := "manifests/" + hash + ".zst"
	if _, err := st.PutIfAbsent(ctx, key, bytes.NewReader(blob)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return "", err
	}
	return hash, nil
}

// PersistAll writes every leaf plus the root, returning the root hash.
func PersistAll(ctx context.Context, st store.Store, b *Built) (string, error) {
	return PersistAllSealed(ctx, st, b, nil)
}

// PersistAllSealed writes and optionally encrypts every leaf plus the root.
func PersistAllSealed(ctx context.Context, st store.Store, b *Built, cipher *furlcrypto.Cipher) (string, error) {
	for _, l := range b.Leaves {
		if _, err := WriteSealed(ctx, st, l.Manifest, cipher); err != nil {
			return "", err
		}
	}
	return WriteSealed(ctx, st, b.Root, cipher)
}

// Load reads an unencrypted manifest by hash.
func Load(ctx context.Context, st store.Store, hash string) (*Manifest, error) {
	return LoadSealed(ctx, st, hash, nil)
}

// LoadSealed reads and optionally decrypts a manifest by hash.
func LoadSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (*Manifest, error) {
	rc, _, err := st.Get(ctx, "manifests/"+hash+".zst")
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	blob, err := readAll(rc)
	if err != nil {
		return nil, err
	}
	blob, err = cipher.Open(furlcrypto.DomainMeta, "manifest:"+hash, blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decrypt %s: %w", hash, err)
	}
	plain, err := decompress(blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decompress %s: %w", hash, err)
	}
	return Decode(plain)
}

// Entries returns the full tracked set for a manifest, loading leaves as needed.
func Entries(ctx context.Context, st store.Store, m *Manifest) ([]Entry, error) {
	return EntriesSealed(ctx, st, m, nil)
}

// EntriesSealed loads all entries, decrypting leaf manifests with cipher when non-nil.
func EntriesSealed(ctx context.Context, st store.Store, m *Manifest, cipher *furlcrypto.Cipher) ([]Entry, error) {
	if len(m.Pages) == 0 {
		return m.Entries, nil
	}
	var out []Entry
	for _, p := range m.Pages {
		leaf, err := LoadSealed(ctx, st, p.Hash, cipher)
		if err != nil {
			return nil, err
		}
		out = append(out, leaf.Entries...)
	}
	return out, nil
}

// WalkPrefix returns the entries whose path begins with prefix.
func WalkPrefix(ctx context.Context, st store.Store, m *Manifest, prefix string) ([]Entry, error) {
	return WalkPrefixSealed(ctx, st, m, prefix, nil)
}

// WalkPrefixSealed walks matching entries, decrypting leaves with cipher when non-nil.
func WalkPrefixSealed(ctx context.Context, st store.Store, m *Manifest, prefix string, cipher *furlcrypto.Cipher) ([]Entry, error) {
	if len(m.Pages) == 0 {
		var out []Entry
		for _, e := range m.Entries {
			if strings.HasPrefix(e.Path, prefix) {
				out = append(out, e)
			}
		}
		return out, nil
	}
	var out []Entry
	for _, p := range m.Pages {
		if p.LastPath < prefix || (prefix != "" && p.FirstPath > prefix+"\xff") {
			continue
		}
		leaf, err := LoadSealed(ctx, st, p.Hash, cipher)
		if err != nil {
			return nil, err
		}
		for _, e := range leaf.Entries {
			if strings.HasPrefix(e.Path, prefix) {
				out = append(out, e)
			}
		}
	}
	return out, nil
}
