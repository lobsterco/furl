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
	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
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
	plain    []byte
}

// Built is the result of building a manifest from entries.
type Built struct {
	Root      Manifest
	RootHash  string
	Leaves    []Leaf
	rootPlain []byte
	cipher    *furlcrypto.Cipher
}

// ValidateEntryPath rejects repo-relative paths that would escape the
// checkout, reference reserved metadata directories, or use non-portable
// separators. Only the explicitly tracked repository configuration under
// .furl/ (.furl/views/**, .furl/diff.toml, .furl/allowed_signers) is allowed.
func ValidateEntryPath(p string) error {
	if p == "" {
		return fmt.Errorf("manifest: invalid entry path %q: empty path", p)
	}
	if p[0] == '/' || p[len(p)-1] == '/' {
		return fmt.Errorf("manifest: invalid entry path %q: leading or trailing slash", p)
	}
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' || p[i] == 0 {
			return fmt.Errorf("manifest: invalid entry path %q: forbidden character", p)
		}
	}
	segCount := 0
	var first, second string
	for start := 0; start < len(p); {
		end := strings.IndexByte(p[start:], '/')
		if end < 0 {
			end = len(p)
		} else {
			end += start
		}
		seg := p[start:end]
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("manifest: invalid entry path %q: invalid path segment", p)
		}
		if segCount == 0 {
			first = seg
		} else if segCount == 1 {
			second = seg
		}
		segCount++
		start = end + 1
	}
	if strings.EqualFold(first, ".git") {
		return fmt.Errorf("manifest: invalid entry path %q: .git is reserved", p)
	}
	if strings.EqualFold(first, ".furl") {
		if segCount == 1 {
			return fmt.Errorf("manifest: invalid entry path %q: .furl is reserved", p)
		}
		switch {
		case segCount == 2 && (second == "diff.toml" || second == "allowed_signers"):
			return nil
		case segCount >= 3 && strings.EqualFold(second, "views"):
			return nil
		default:
			return fmt.Errorf("manifest: invalid entry path %q: .furl/%s is not tracked", p, p[len(first)+1:])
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

// Decode parses a manifest. Decoded strings are independent of data.
func Decode(data []byte) (*Manifest, error) {
	return decodeManifest(bytes.Clone(data))
}

// decodeManifest parses a manifest whose decoded strings may alias data. Hot
// callers such as LoadSealed pass a freshly decompressed buffer.
func decodeManifest(data []byte) (*Manifest, error) {
	m, ok := decodeManifestFast(data)
	if !ok {
		var ref Manifest
		if err := json.Unmarshal(data, &ref); err != nil {
			return nil, err
		}
		m = &ref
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
	return m, nil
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
	return BuildIncrementalWithCipher(entries, nil, cipher)
}

// BuildIncrementalWithCipher builds a manifest identical to BuildWithCipher,
// reusing leaf hashes (and skipping redundant JSON encoding + BLAKE3 hashing)
// for any Prolly leaf page whose entries exactly match a leaf in prev.
func BuildIncrementalWithCipher(entries []Entry, prev *Built, cipher *furlcrypto.Cipher) (*Built, error) {
	sorted := entries
	if !entriesAlreadySorted(entries) {
		sorted = make([]Entry, len(entries))
		copy(sorted, entries)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	}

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
		plain, hash, err := encodeAndHash(root, cipher)
		if err != nil {
			return nil, err
		}
		return &Built{Root: root, RootHash: hash, rootPlain: plain, cipher: cipher}, nil
	}

	// Index prev leaves by FirstPath for O(1) exact-match reuse on unchanged Prolly pages.
	var prevByFirst map[string]Leaf
	if prev != nil && prev.cipher == cipher && len(prev.Leaves) > 0 {
		prevByFirst = make(map[string]Leaf, len(prev.Leaves))
		for _, pl := range prev.Leaves {
			if len(pl.Manifest.Entries) > 0 {
				prevByFirst[pl.Manifest.Entries[0].Path] = pl
			}
		}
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
		var (
			hash  string
			plain []byte
			leaf  Manifest
		)
		if prevLeaf, ok := prevByFirst[pageEntries[0].Path]; ok && entriesEqual(pageEntries, prevLeaf.Manifest.Entries) {
			hash = prevLeaf.Hash
			plain = prevLeaf.plain
			// Bind the leaf to the current commit's sorted slice so prior
			// commits' backing arrays become immediately GC-eligible.
			leaf = Manifest{Version: Version, Kind: KindLeaf, Entries: pageEntries}
		} else {
			leaf = Manifest{Version: Version, Kind: KindLeaf, Entries: pageEntries}
			var err error
			plain, hash, err = encodeAndHash(leaf, cipher)
			if err != nil {
				return nil, err
			}
		}
		leaves = append(leaves, Leaf{Hash: hash, Manifest: leaf, plain: plain})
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
	rootPlain, hash, err := encodeAndHash(root, cipher)
	if err != nil {
		return nil, err
	}
	return &Built{Root: root, RootHash: hash, Leaves: leaves, rootPlain: rootPlain, cipher: cipher}, nil
}

func entriesAlreadySorted(entries []Entry) bool {
	for i := 1; i < len(entries); i++ {
		if entries[i-1].Path >= entries[i].Path {
			return false
		}
	}
	return true
}

func encodeAndHash(m Manifest, cipher *furlcrypto.Cipher) ([]byte, string, error) {
	plain, err := Encode(m)
	if err != nil {
		return nil, "", err
	}
	return plain, chunk.Hex(cipher.ChunkID(plain)), nil
}

func entriesEqual(a, b []Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Path != b[i].Path ||
			a[i].Kind != b[i].Kind ||
			a[i].Mode != b[i].Mode ||
			a[i].Size != b[i].Size ||
			a[i].FileHash != b[i].FileHash ||
			a[i].LinkTarget != b[i].LinkTarget ||
			len(a[i].Chunks) != len(b[i].Chunks) {
			return false
		}
		for j := range a[i].Chunks {
			if a[i].Chunks[j] != b[i].Chunks[j] {
				return false
			}
		}
	}
	return true
}

func sumSizes(entries []Entry) int64 {
	var n int64
	for _, e := range entries {
		n += e.Size
	}
	return n
}

var (
	zstdEncoderMu sync.Mutex
	zstdEncoder   *zstd.Encoder
)

// compress reuses one persistent encoder. Keeping the encoder (and its
// ~window-sized history buffer) alive avoids sync.Pool eviction causing a
// multi-megabyte reallocation on nearly every commit's dir-index compression.
func compress(data []byte) ([]byte, error) {
	zstdEncoderMu.Lock()
	defer zstdEncoderMu.Unlock()
	if zstdEncoder == nil {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		zstdEncoder = enc
	}
	return zstdEncoder.EncodeAll(data, nil), nil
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

func writeEncodedSealed(ctx context.Context, st store.Store, plain []byte, hash string, cipher *furlcrypto.Cipher) (string, error) {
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

// WriteSealed persists and optionally encrypts a manifest object.
func WriteSealed(ctx context.Context, st store.Store, m Manifest, cipher *furlcrypto.Cipher) (string, error) {
	plain, err := Encode(m)
	if err != nil {
		return "", err
	}
	hash := chunk.Hex(cipher.ChunkID(plain))
	return writeEncodedSealed(ctx, st, plain, hash, cipher)
}

// PersistAll writes every leaf plus the root, returning the root hash.
func PersistAll(ctx context.Context, st store.Store, b *Built) (string, error) {
	return PersistAllSealedKnown(ctx, st, b, nil, nil)
}

// PersistAllSealed writes and optionally encrypts every leaf plus the root.
func PersistAllSealed(ctx context.Context, st store.Store, b *Built, cipher *furlcrypto.Cipher) (string, error) {
	return PersistAllSealedKnown(ctx, st, b, cipher, nil)
}

// PersistAllSealedKnown persists leaves and root, skipping any hash already
// present in written (when non-nil) and recording each newly persisted hash in
// written. Uses pre-encoded bytes from Build* to avoid double JSON encoding.
func PersistAllSealedKnown(ctx context.Context, st store.Store, b *Built, cipher *furlcrypto.Cipher, written map[string]struct{}) (string, error) {
	cipherMatches := b.cipher == cipher
	if !cipherMatches && len(b.Leaves) > 0 {
		return "", fmt.Errorf("manifest: Built cipher does not match PersistAllSealedKnown cipher for multi-leaf manifest")
	}
	for _, l := range b.Leaves {
		if cipherMatches && written != nil && l.Hash != "" {
			if _, ok := written[l.Hash]; ok {
				continue
			}
		}
		var (
			hash string
			err  error
		)
		if cipherMatches && len(l.plain) > 0 && l.Hash != "" {
			hash, err = writeEncodedSealed(ctx, st, l.plain, l.Hash, cipher)
		} else {
			hash, err = WriteSealed(ctx, st, l.Manifest, cipher)
		}
		if err != nil {
			return "", err
		}
		if written != nil {
			written[hash] = struct{}{}
		}
	}
	if cipherMatches && written != nil && b.RootHash != "" {
		if _, ok := written[b.RootHash]; ok {
			return b.RootHash, nil
		}
	}
	var (
		rootHash string
		err      error
	)
	if cipherMatches && len(b.rootPlain) > 0 && b.RootHash != "" {
		rootHash, err = writeEncodedSealed(ctx, st, b.rootPlain, b.RootHash, cipher)
	} else {
		rootHash, err = WriteSealed(ctx, st, b.Root, cipher)
	}
	if err != nil {
		return "", err
	}
	if written != nil {
		written[rootHash] = struct{}{}
	}
	return rootHash, nil
}

// LoadBuiltSealed reconstructs a Built (root + leaves with their canonical
// plaintext bytes) from persisted manifest objects so incremental builders can
// reuse unchanged Prolly leaf pages across commits.
func LoadBuiltSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (*Built, error) {
	root, rootPlain, err := loadSealedRaw(ctx, st, hash, cipher)
	if err != nil {
		return nil, err
	}
	built := &Built{Root: *root, RootHash: hash, rootPlain: rootPlain, cipher: cipher}
	if len(root.Pages) == 0 {
		return built, nil
	}
	built.Leaves = make([]Leaf, 0, len(root.Pages))
	for _, p := range root.Pages {
		leaf, plain, lerr := loadSealedRaw(ctx, st, p.Hash, cipher)
		if lerr != nil {
			return nil, lerr
		}
		built.Leaves = append(built.Leaves, Leaf{Hash: p.Hash, Manifest: *leaf, plain: plain})
	}
	return built, nil
}

// Load reads an unencrypted manifest by hash.
func Load(ctx context.Context, st store.Store, hash string) (*Manifest, error) {
	return LoadSealed(ctx, st, hash, nil)
}

// LoadSealed reads and optionally decrypts a manifest by hash.
func LoadSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (*Manifest, error) {
	m, _, err := loadSealedRaw(ctx, st, hash, cipher)
	return m, err
}

// loadSealedRaw returns both the decoded manifest and its canonical plaintext
// bytes so incremental builders can reuse leaf plaintext without re-encoding.
func loadSealedRaw(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (*Manifest, []byte, error) {
	rc, _, err := st.Get(ctx, "manifests/"+hash+".zst")
	if err != nil {
		return nil, nil, err
	}
	defer rc.Close()
	blob, err := readAll(rc)
	if err != nil {
		return nil, nil, err
	}
	blob, err = cipher.Open(furlcrypto.DomainMeta, "manifest:"+hash, blob)
	if err != nil {
		return nil, nil, fmt.Errorf("manifest: decrypt %s: %w", hash, err)
	}
	plain, err := decompress(blob)
	if err != nil {
		return nil, nil, fmt.Errorf("manifest: decompress %s: %w", hash, err)
	}
	m, err := decodeManifest(plain)
	if err != nil {
		return nil, nil, err
	}
	return m, plain, nil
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
	pageEntries := make([][]Entry, len(m.Pages))
	if len(m.Pages) > 1 {
		if pf := store.AsGetPrefetcher(st); pf != nil {
			leafKeys := make([]string, len(m.Pages))
			for i, p := range m.Pages {
				leafKeys[i] = "manifests/" + p.Hash + ".zst"
			}
			_ = pf.PrefetchGetURLs(ctx, leafKeys)
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for i, p := range m.Pages {
		i, p := i, p
		g.Go(func() error {
			leaf, err := LoadSealed(gctx, st, p.Hash, cipher)
			if err != nil {
				return err
			}
			pageEntries[i] = leaf.Entries
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	total := 0
	for _, pe := range pageEntries {
		total += len(pe)
	}
	if total == 0 {
		return nil, nil
	}
	out := make([]Entry, 0, total)
	for _, pe := range pageEntries {
		out = append(out, pe...)
	}
	return out, nil
}

// EntriesAndChunkLocsSealed loads all entries plus any leaf chunk-location
// sidecars in parallel. Missing or corrupt sidecars are tolerated: the returned
// locations map contains whatever resolved locations were available, and
// callers can fall back to indexes/ for missing chunks. rootHash is the root
// manifest hash used to locate the sidecar for single-page (inline) manifests.
func EntriesAndChunkLocsSealed(ctx context.Context, st store.Store, m *Manifest, rootHash string, cipher *furlcrypto.Cipher) ([]Entry, map[string]chunk.Location, error) {
	if len(m.Pages) == 0 {
		locs, err := ReadLeafChunkLocsSealed(ctx, st, rootHash, cipher)
		if err != nil && ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return m.Entries, locs, nil
	}
	pageEntries := make([][]Entry, len(m.Pages))
	pageLocs := make([]map[string]chunk.Location, len(m.Pages))
	if len(m.Pages) > 1 {
		if pf := store.AsGetPrefetcher(st); pf != nil {
			leafKeys := make([]string, len(m.Pages))
			locsKeys := make([]string, 0, len(m.Pages)*2)
			for i, p := range m.Pages {
				leafKeys[i] = "manifests/" + p.Hash + ".zst"
				locsKeys = append(locsKeys, ChunkLocsKey(p.Hash), LeafAcceleratorKey(p.Hash))
			}
			_ = pf.PrefetchGetURLs(ctx, leafKeys)
			_ = pf.PrefetchGetURLs(ctx, locsKeys)
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for i, p := range m.Pages {
		i, p := i, p
		g.Go(func() error {
			leaf, err := LoadSealed(gctx, st, p.Hash, cipher)
			if err != nil {
				return err
			}
			pageEntries[i] = leaf.Entries
			if locs, lerr := ReadLeafChunkLocsSealed(gctx, st, p.Hash, cipher); lerr == nil {
				pageLocs[i] = locs
			} else if gctx.Err() != nil {
				return gctx.Err()
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	total := 0
	for _, pe := range pageEntries {
		total += len(pe)
	}
	var out []Entry
	if total > 0 {
		out = make([]Entry, 0, total)
		for _, pe := range pageEntries {
			out = append(out, pe...)
		}
	}
	var locs map[string]chunk.Location
	for _, pl := range pageLocs {
		if len(pl) == 0 {
			continue
		}
		if locs == nil {
			locs = make(map[string]chunk.Location, len(pl))
		}
		for h, loc := range pl {
			if _, exists := locs[h]; !exists {
				locs[h] = loc
			}
		}
	}
	return out, locs, nil
}

// FindEntry returns the tracked entry for filePath along with the hash of the
// leaf page that holds it (empty when the manifest is inlined).
func FindEntry(ctx context.Context, st store.Store, m *Manifest, filePath string) (*Entry, string, error) {
	return FindEntrySealed(ctx, st, m, filePath, nil)
}

// FindEntrySealed locates a single path, loading at most one leaf page and
// decrypting with cipher when non-nil.
func FindEntrySealed(ctx context.Context, st store.Store, m *Manifest, filePath string, cipher *furlcrypto.Cipher) (*Entry, string, error) {
	if len(m.Pages) == 0 {
		i := sort.Search(len(m.Entries), func(i int) bool { return m.Entries[i].Path >= filePath })
		if i < len(m.Entries) && m.Entries[i].Path == filePath {
			e := m.Entries[i]
			return &e, "", nil
		}
		return nil, "", store.ErrNotFound
	}
	idx := sort.Search(len(m.Pages), func(i int) bool { return m.Pages[i].FirstPath > filePath }) - 1
	if idx < 0 || idx >= len(m.Pages) {
		return nil, "", store.ErrNotFound
	}
	page := m.Pages[idx]
	if filePath < page.FirstPath || filePath > page.LastPath {
		return nil, "", store.ErrNotFound
	}
	leaf, err := LoadSealed(ctx, st, page.Hash, cipher)
	if err != nil {
		return nil, page.Hash, err
	}
	i := sort.Search(len(leaf.Entries), func(i int) bool { return leaf.Entries[i].Path >= filePath })
	if i < len(leaf.Entries) && leaf.Entries[i].Path == filePath {
		e := leaf.Entries[i]
		return &e, page.Hash, nil
	}
	return nil, page.Hash, store.ErrNotFound
}

// FindEntryAcceleratedSealed locates a path and returns its leaf hash plus
// any chunk-location map available from a v2 leaf accelerator (one GET),
// falling back to separate leaf + locs sidecar reads on miss. Missing locs
// sidecars are reported as nil (not an error) so callers can fall back to
// indexes/.
func FindEntryAcceleratedSealed(ctx context.Context, st store.Store, m *Manifest, rootHash, filePath string, cipher *furlcrypto.Cipher) (*Entry, string, map[string]chunk.Location, error) {
	if len(m.Pages) == 0 {
		i := sort.Search(len(m.Entries), func(i int) bool { return m.Entries[i].Path >= filePath })
		if i >= len(m.Entries) || m.Entries[i].Path != filePath {
			return nil, "", nil, store.ErrNotFound
		}
		e := m.Entries[i]
		if acc, err := ReadLeafAcceleratorSealed(ctx, st, rootHash, cipher); err == nil {
			return &e, "", acc.locations(), nil
		}
		if locs, err := ReadLeafChunkLocsSealed(ctx, st, rootHash, cipher); err == nil {
			return &e, "", locs, nil
		}
		return &e, "", nil, nil
	}
	idx := sort.Search(len(m.Pages), func(i int) bool { return m.Pages[i].FirstPath > filePath }) - 1
	if idx < 0 || idx >= len(m.Pages) {
		return nil, "", nil, store.ErrNotFound
	}
	page := m.Pages[idx]
	if filePath < page.FirstPath || filePath > page.LastPath {
		return nil, page.Hash, nil, store.ErrNotFound
	}
	if acc, err := ReadLeafAcceleratorSealed(ctx, st, page.Hash, cipher); err == nil {
		i := sort.Search(len(acc.Entries), func(i int) bool { return acc.Entries[i].Path >= filePath })
		if i < len(acc.Entries) && acc.Entries[i].Path == filePath {
			e := acc.Entries[i]
			return &e, page.Hash, acc.locations(), nil
		}
		return nil, page.Hash, acc.locations(), store.ErrNotFound
	}
	leaf, err := LoadSealed(ctx, st, page.Hash, cipher)
	if err != nil {
		return nil, page.Hash, nil, err
	}
	i := sort.Search(len(leaf.Entries), func(i int) bool { return leaf.Entries[i].Path >= filePath })
	if i >= len(leaf.Entries) || leaf.Entries[i].Path != filePath {
		return nil, page.Hash, nil, store.ErrNotFound
	}
	var locs map[string]chunk.Location
	if l, lerr := ReadLeafChunkLocsSealed(ctx, st, page.Hash, cipher); lerr == nil {
		locs = l
	}
	e := leaf.Entries[i]
	return &e, page.Hash, locs, nil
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
	var matching []PageRef
	for _, p := range m.Pages {
		if p.LastPath < prefix || (prefix != "" && p.FirstPath > prefix+"\xff") {
			continue
		}
		matching = append(matching, p)
	}
	if len(matching) == 0 {
		return nil, nil
	}
	pageEntries := make([][]Entry, len(matching))
	if len(matching) > 1 {
		if pf := store.AsGetPrefetcher(st); pf != nil {
			leafKeys := make([]string, len(matching))
			for i, p := range matching {
				leafKeys[i] = "manifests/" + p.Hash + ".zst"
			}
			_ = pf.PrefetchGetURLs(ctx, leafKeys)
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for i, p := range matching {
		i, p := i, p
		g.Go(func() error {
			leaf, err := LoadSealed(gctx, st, p.Hash, cipher)
			if err != nil {
				return err
			}
			var filtered []Entry
			for _, e := range leaf.Entries {
				if strings.HasPrefix(e.Path, prefix) {
					filtered = append(filtered, e)
				}
			}
			pageEntries[i] = filtered
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var out []Entry
	for _, pe := range pageEntries {
		out = append(out, pe...)
	}
	return out, nil
}
