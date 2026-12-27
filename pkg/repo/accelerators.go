package repo

import (
	"context"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

func (r *Repo) lookupChunk(hash string) (chunk.Location, bool) {
	loc, _, ok, err := r.DB.ChunkLocationWithSource(hash)
	if err != nil {
		return chunk.Location{}, false
	}
	return loc, ok
}

// batchedLookupChunk resolves all entry chunks in one batched pack-index pass instead
// of one query per chunk. Accelerator rebuilds otherwise issue one lookup per
// chunk in the manifest on every commit.
func (r *Repo) batchedLookupChunk(entries []manifest.Entry) func(string) (chunk.Location, bool) {
	seen := make(map[string]struct{})
	hashes := make([]string, 0)
	for _, e := range entries {
		for _, h := range e.Chunks {
			if h == "" {
				continue
			}
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			hashes = append(hashes, h)
		}
	}
	if len(hashes) == 0 {
		return r.lookupChunk
	}
	located, err := r.DB.ChunkLocationsWithSource(hashes)
	if err != nil {
		return r.lookupChunk
	}
	return func(hash string) (chunk.Location, bool) {
		lc, ok := located[hash]
		if !ok {
			return chunk.Location{}, false
		}
		// Match lookupChunk: ok means a pack index entry exists. Callers such as
		// BuildLeafChunkLocs still require a non-empty PackHash.
		return lc.Location, true
	}
}

// writeManifestAccelerators persists the immutable dirs/ and dual-write leaf
// accelerator/locs sidecars for built using lookup to resolve chunk locations.
func writeManifestAccelerators(ctx context.Context, writeSt store.Store, built *manifest.Built, entries []manifest.Entry, cipher *furlcrypto.Cipher, lookup func(string) (chunk.Location, bool)) error {
	if built == nil {
		return nil
	}
	if u, ok := writeSt.(interface{ Unsynced() store.Store }); ok {
		writeSt = u.Unsynced()
	}
	if entries == nil && len(built.Root.Entries) > 0 {
		entries = built.Root.Entries
	}
	idx := manifest.BuildDirIndex(built.RootHash, entries)
	idx.SetReadmeLeafFromPages(built.Root.Pages)
	if err := manifest.WriteDirIndexSealed(ctx, writeSt, idx, cipher); err != nil {
		return err
	}
	keyExists, _ := writeSt.(interface{ Has(string) bool })
	writeLeaf := func(hash string, entries []manifest.Entry) error {
		if keyExists != nil &&
			keyExists.Has(manifest.LeafAcceleratorKey(hash)) &&
			keyExists.Has(manifest.ChunkLocsKey(hash)) {
			return nil
		}
		acc := manifest.BuildLeafAccelerator(hash, entries, lookup)
		if acc == nil {
			return nil
		}
		if err := manifest.WriteLeafAcceleratorSealed(ctx, writeSt, acc, cipher); err != nil {
			return err
		}
		locs := &manifest.LeafChunkLocs{
			Version: manifest.ChunkLocsVersion,
			Hash:    hash,
			Packs:   acc.Packs,
			Chunks:  acc.Chunks,
		}
		return manifest.WriteLeafChunkLocsSealed(ctx, writeSt, locs, cipher)
	}
	if len(built.Leaves) == 0 {
		return writeLeaf(built.RootHash, built.Root.Entries)
	}
	for _, leaf := range built.Leaves {
		if err := writeLeaf(leaf.Hash, leaf.Manifest.Entries); err != nil {
			return err
		}
	}
	return nil
}

// WriteAcceleratorsForManifest loads an already-persisted manifest from readSt
// and writes its dirs/ and locs/ sidecars to writeSt. Used by bulk importers
// that cannot retain every built leaf in memory; readSt may be a layered
// local+remote store so leaves that exist only on the remote still resolve.
func WriteAcceleratorsForManifest(ctx context.Context, readSt, writeSt store.Store, manifestHash string, cipher *furlcrypto.Cipher, lookup func(string) (chunk.Location, bool)) error {
	root, err := manifest.LoadSealed(ctx, readSt, manifestHash, cipher)
	if err != nil {
		return err
	}
	if len(root.Pages) == 0 {
		built := &manifest.Built{Root: *root, RootHash: manifestHash}
		return writeManifestAccelerators(ctx, writeSt, built, root.Entries, cipher, lookup)
	}
	built := &manifest.Built{Root: *root, RootHash: manifestHash}
	var all []manifest.Entry
	for _, p := range root.Pages {
		leaf, lerr := manifest.LoadSealed(ctx, readSt, p.Hash, cipher)
		if lerr != nil {
			return lerr
		}
		built.Leaves = append(built.Leaves, manifest.Leaf{Hash: p.Hash, Manifest: *leaf})
		all = append(all, leaf.Entries...)
	}
	return writeManifestAccelerators(ctx, writeSt, built, all, cipher, lookup)
}

// writeAncestorsSidecar persists the ancestors/<snapHash>.zst sidecar when the
// snapshot carries an ancestor hint.
func writeAncestorsSidecar(ctx context.Context, st store.Store, snapHash string, snap *manifest.Snapshot, cipher *furlcrypto.Cipher) error {
	if snap == nil || len(snap.Ancestors) == 0 {
		return nil
	}
	if u, ok := st.(interface{ Unsynced() store.Store }); ok {
		st = u.Unsynced()
	}
	return manifest.WriteAncestorsSealed(ctx, st, &manifest.AncestorList{
		Version:   manifest.AncestorListVersion,
		Snapshot:  snapHash,
		Ancestors: snap.Ancestors,
	}, cipher)
}
