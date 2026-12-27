package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

// LeafAcceleratorVersion is the logical payload version reported by the
// decoder (the struct's Version field). The on-disk binary layout version is
// codecVersion in codec.go (magic "FURLLOCA").
const LeafAcceleratorVersion = 2

// CompactLoc is a compact chunk location within a leaf's pack list.
type CompactLoc struct {
	PackIdx     int   `json:"p"`
	Offset      int64 `json:"o"`
	StoredLen   int64 `json:"s"`
	RawLen      int64 `json:"r"`
	Compression uint8 `json:"c"`
}

// LeafAcceleratorKey returns the content-addressed key for a leaf's combined
// entries + chunk-location accelerator (binary format in codec.go).
func LeafAcceleratorKey(hash string) string { return "locs/" + hash + ".zst" }

// LeafAccelerator combines a leaf's entries with their resolved chunk locations.
type LeafAccelerator struct {
	Version int                   `json:"version"`
	Hash    string                `json:"hash"`
	Packs   []string              `json:"packs"`
	Chunks  map[string]CompactLoc `json:"chunks,omitempty"`
	Entries []Entry               `json:"entries,omitempty"`
}

// BuildLeafAccelerator builds a combined entries+locs accelerator for one leaf
// (or inline root). Returns nil when there are no entries and no resolved chunks.
func BuildLeafAccelerator(hash string, entries []Entry, lookup func(chunkHash string) (chunk.Location, bool)) *LeafAccelerator {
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
	return &LeafAccelerator{
		Version: LeafAcceleratorVersion,
		Hash:    hash,
		Packs:   packs,
		Chunks:  chunks,
		Entries: append([]Entry(nil), entries...),
	}
}

// WriteLeafAcceleratorSealed persists a binary leaf accelerator sidecar.
func WriteLeafAcceleratorSealed(ctx context.Context, st store.Store, acc *LeafAccelerator, cipher *furlcrypto.Cipher) error {
	if acc == nil {
		return nil
	}
	v2 := *acc
	v2.Version = LeafAcceleratorVersion
	plain, err := encodeLeafAccelerator(&v2)
	if err != nil {
		return err
	}
	blob, err := compress(plain)
	if err != nil {
		return err
	}
	if cipher != nil {
		blob, err = cipher.Seal(furlcrypto.DomainMeta, "locs:"+v2.Hash, blob)
		if err != nil {
			return err
		}
	}
	if _, err := st.PutIfAbsent(ctx, LeafAcceleratorKey(v2.Hash), bytes.NewReader(blob)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}

// ReadLeafAcceleratorSealed loads and validates a binary leaf accelerator.
func ReadLeafAcceleratorSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (*LeafAccelerator, error) {
	rc, _, err := st.Get(ctx, LeafAcceleratorKey(hash))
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
		return nil, fmt.Errorf("manifest: decrypt leaf accelerator %s: %w", hash, err)
	}
	plain, err := decompress(blob)
	if err != nil {
		return nil, fmt.Errorf("manifest: decompress leaf accelerator %s: %w", hash, err)
	}
	accp, err := decodeLeafAcceleratorBinary(plain)
	if err != nil {
		return nil, fmt.Errorf("manifest: decode leaf accelerator %s: %w", hash, err)
	}
	acc := *accp
	if acc.Version != LeafAcceleratorVersion {
		return nil, fmt.Errorf("manifest: leaf accelerator %s unsupported version %d", hash, acc.Version)
	}
	if acc.Hash != hash {
		return nil, fmt.Errorf("manifest: leaf accelerator %s hash mismatch %q", hash, acc.Hash)
	}
	for _, p := range acc.Packs {
		if p == "" {
			return nil, fmt.Errorf("manifest: leaf accelerator %s has empty pack hash", hash)
		}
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
	return &acc, nil
}

func (a *LeafAccelerator) locations() map[string]chunk.Location {
	if a == nil || len(a.Chunks) == 0 {
		return nil
	}
	out := make(map[string]chunk.Location, len(a.Chunks))
	for chunkHash, c := range a.Chunks {
		out[chunkHash] = chunk.Location{
			PackHash:    a.Packs[c.PackIdx],
			Offset:      c.Offset,
			StoredLen:   c.StoredLen,
			RawLen:      c.RawLen,
			Compression: int(c.Compression),
		}
	}
	return out
}

// ReadLeafChunkLocs reads chunk locations from the binary leaf accelerator.
func ReadLeafChunkLocs(ctx context.Context, st store.Store, hash string) (map[string]chunk.Location, error) {
	return ReadLeafChunkLocsSealed(ctx, st, hash, nil)
}

// ReadLeafChunkLocsSealed reads chunk locations from the encrypted binary leaf
// accelerator. Any corruption returns an error so callers fall back to indexes.
func ReadLeafChunkLocsSealed(ctx context.Context, st store.Store, hash string, cipher *furlcrypto.Cipher) (map[string]chunk.Location, error) {
	acc, err := ReadLeafAcceleratorSealed(ctx, st, hash, cipher)
	if err != nil {
		return nil, err
	}
	return acc.locations(), nil
}
