package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
)

// ChunkLocsVersion is the current chunk locator sidecar format version.
const ChunkLocsVersion = 1

// CompactLoc is a compact chunk location within a leaf's pack list.
type CompactLoc struct {
	PackIdx     int   `json:"p"`
	Offset      int64 `json:"o"`
	StoredLen   int64 `json:"s"`
	RawLen      int64 `json:"r"`
	Compression uint8 `json:"c"`
}

// LeafChunkLocs maps every chunk referenced by one manifest leaf (or inline
// root) to its pack location. It never participates in the manifest hash.
type LeafChunkLocs struct {
	Version int                   `json:"version"`
	Hash    string                `json:"hash"` // leaf hash (or root hash for inline manifests)
	Packs   []string              `json:"packs"`
	Chunks  map[string]CompactLoc `json:"chunks"`
}

// ChunkLocsKey returns the content-addressed store key for a leaf's chunk locators.
func ChunkLocsKey(hash string) string { return "locs/" + hash + ".zst" }

// BuildLeafChunkLocs records every lookupable entry chunk for one leaf,
// deterministically ordering pack hashes. Returns nil when no chunks resolve.
func BuildLeafChunkLocs(hash string, entries []Entry, lookup func(chunkHash string) (chunk.Location, bool)) *LeafChunkLocs {
	if lookup == nil {
		return nil
	}
	found := map[string]chunk.Location{}
	seen := map[string]struct{}{}
	for _, e := range entries {
		for _, h := range e.Chunks {
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			if loc, ok := lookup(h); ok && loc.PackHash != "" {
				found[h] = loc
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	packSet := map[string]struct{}{}
	for _, loc := range found {
		packSet[loc.PackHash] = struct{}{}
	}
	packs := make([]string, 0, len(packSet))
	for p := range packSet {
		packs = append(packs, p)
	}
	sort.Strings(packs)
	packIdx := make(map[string]int, len(packs))
	for i, p := range packs {
		packIdx[p] = i
	}
	chunks := make(map[string]CompactLoc, len(found))
	for h, loc := range found {
		chunks[h] = CompactLoc{
			PackIdx:     packIdx[loc.PackHash],
			Offset:      loc.Offset,
			StoredLen:   loc.StoredLen,
			RawLen:      loc.RawLen,
			Compression: uint8(loc.Compression),
		}
	}
	return &LeafChunkLocs{
		Version: ChunkLocsVersion,
		Hash:    hash,
		Packs:   packs,
		Chunks:  chunks,
	}
}

// WriteLeafChunkLocs persists an unencrypted chunk locator sidecar.
func WriteLeafChunkLocs(ctx context.Context, st store.Store, locs *LeafChunkLocs) error {
	return WriteLeafChunkLocsSealed(ctx, st, locs, nil)
}

// WriteLeafChunkLocsSealed persists an optionally encrypted chunk locator sidecar.
func WriteLeafChunkLocsSealed(ctx context.Context, st store.Store, locs *LeafChunkLocs, cipher *furlcrypto.Cipher) error {
	plain, err := json.Marshal(locs)
	if err != nil {
		return err
	}
	blob, err := compress(plain)
	if err != nil {
		return err
	}
	if cipher != nil {
		blob, err = cipher.Seal(furlcrypto.DomainMeta, "locs:"+locs.Hash, blob)
		if err != nil {
			return err
		}
	}
	if _, err := st.PutIfAbsent(ctx, ChunkLocsKey(locs.Hash), bytes.NewReader(blob)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

// ReadLeafChunkLocs loads an unencrypted chunk locator sidecar.
func ReadLeafChunkLocs(ctx context.Context, st store.Store, hash string) (map[string]chunk.Location, error) {
	return ReadLeafChunkLocsSealed(ctx, st, hash, nil)
}

// ReadLeafChunkLocsSealed loads and validates an optionally encrypted chunk
// locator sidecar into a chunk hash -> location map. Any corruption returns
// an error so callers can fall back to indexes/.
func ReadLeafChunkLocsSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (map[string]chunk.Location, error) {
	rc, _, err := st.Get(ctx, ChunkLocsKey(hash))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	blob, err := readAll(rc)
	if err != nil {
		return nil, err
	}
	blob, err = cipher.Open(furlcrypto.DomainMeta, "locs:"+hash, blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decrypt locs %s: %w", hash, err)
	}
	plain, err := decompress(blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decompress locs %s: %w", hash, err)
	}
	var locs LeafChunkLocs
	if err := json.Unmarshal(plain, &locs); err != nil {
		return nil, fmt.Errorf("manifest: decode locs %s: %w", hash, err)
	}
	if locs.Version != ChunkLocsVersion {
		return nil, fmt.Errorf("manifest: locs %s unsupported version %d", hash, locs.Version)
	}
	if locs.Hash != hash {
		return nil, fmt.Errorf("manifest: locs %s hash mismatch %q", hash, locs.Hash)
	}
	for _, p := range locs.Packs {
		if p == "" {
			return nil, fmt.Errorf("manifest: locs %s has empty pack hash", hash)
		}
	}
	out := make(map[string]chunk.Location, len(locs.Chunks))
	for chunkHash, c := range locs.Chunks {
		if chunkHash == "" {
			return nil, fmt.Errorf("manifest: locs %s has empty chunk hash", hash)
		}
		if c.PackIdx < 0 || c.PackIdx >= len(locs.Packs) {
			return nil, fmt.Errorf("manifest: locs %s chunk %s pack index %d out of range (%d packs)", hash, chunkHash, c.PackIdx, len(locs.Packs))
		}
		if c.Offset < 0 || c.StoredLen <= 0 || c.RawLen < 0 {
			return nil, fmt.Errorf("manifest: locs %s chunk %s invalid bounds (offset=%d stored=%d raw=%d)", hash, chunkHash, c.Offset, c.StoredLen, c.RawLen)
		}
		out[chunkHash] = chunk.Location{
			PackHash:    locs.Packs[c.PackIdx],
			Offset:      c.Offset,
			StoredLen:   c.StoredLen,
			RawLen:      c.RawLen,
			Compression: int(c.Compression),
		}
	}
	return out, nil
}
