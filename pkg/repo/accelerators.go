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

// writeManifestAccelerators persists the immutable dirs/ and dual-write leaf
// accelerator/locs sidecars for built using lookup to resolve chunk locations.
func writeManifestAccelerators(ctx context.Context, writeSt store.Store, built *manifest.Built, entries []manifest.Entry, cipher *furlcrypto.Cipher, lookup func(string) (chunk.Location, bool)) error {
	if built == nil {
		return nil
	}
	if entries == nil && len(built.Root.Entries) > 0 {
		entries = built.Root.Entries
	}
	idx := manifest.BuildDirIndex(built.RootHash, entries)
	idx.SetReadmeLeafFromPages(built.Root.Pages)
	if err := manifest.WriteDirIndexSealed(ctx, writeSt, idx, cipher); err != nil {
		return err
	}
	writeLeaf := func(hash string, entries []manifest.Entry) error {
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
	return manifest.WriteAncestorsSealed(ctx, st, &manifest.AncestorList{
		Version:   manifest.AncestorListVersion,
		Snapshot:  snapHash,
		Ancestors: snap.Ancestors,
	}, cipher)
}
