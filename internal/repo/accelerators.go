package repo

import (
	"context"

	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

func (r *Repo) lookupChunk(hash string) (chunk.Location, bool) {
	loc, _, ok, err := r.DB.ChunkLocationWithSource(hash)
	if err != nil {
		return chunk.Location{}, false
	}
	return loc, ok
}

// writeManifestAccelerators persists the immutable dirs/ and locs/ sidecars
// for built using lookup to resolve each entry chunk's pack location.
func writeManifestAccelerators(ctx context.Context, st store.Store, built *manifest.Built, entries []manifest.Entry, cipher *furlcrypto.Cipher, lookup func(string) (chunk.Location, bool)) error {
	if built == nil {
		return nil
	}
	idx := manifest.BuildDirIndex(built.RootHash, entries)
	idx.SetReadmeLeafFromPages(built.Root.Pages)
	if err := manifest.WriteDirIndexSealed(ctx, st, idx, cipher); err != nil {
		return err
	}
	if len(built.Leaves) == 0 {
		if locs := manifest.BuildLeafChunkLocs(built.RootHash, entries, lookup); locs != nil {
			if err := manifest.WriteLeafChunkLocsSealed(ctx, st, locs, cipher); err != nil {
				return err
			}
		}
		return nil
	}
	for _, leaf := range built.Leaves {
		if locs := manifest.BuildLeafChunkLocs(leaf.Hash, leaf.Manifest.Entries, lookup); locs != nil {
			if err := manifest.WriteLeafChunkLocsSealed(ctx, st, locs, cipher); err != nil {
				return err
			}
		}
	}
	return nil
}

// WriteAcceleratorsForManifest loads an already-persisted manifest from st and
// writes its dirs/ and locs/ sidecars. Used by bulk importers that cannot
// retain every built leaf in memory.
func WriteAcceleratorsForManifest(ctx context.Context, st store.Store, manifestHash string, cipher *furlcrypto.Cipher, lookup func(string) (chunk.Location, bool)) error {
	root, err := manifest.LoadSealed(ctx, st, manifestHash, cipher)
	if err != nil {
		return err
	}
	if len(root.Pages) == 0 {
		built := &manifest.Built{Root: *root, RootHash: manifestHash}
		return writeManifestAccelerators(ctx, st, built, root.Entries, cipher, lookup)
	}
	built := &manifest.Built{Root: *root, RootHash: manifestHash}
	var all []manifest.Entry
	for _, p := range root.Pages {
		leaf, lerr := manifest.LoadSealed(ctx, st, p.Hash, cipher)
		if lerr != nil {
			return lerr
		}
		built.Leaves = append(built.Leaves, manifest.Leaf{Hash: p.Hash, Manifest: *leaf})
		all = append(all, leaf.Entries...)
	}
	return writeManifestAccelerators(ctx, st, built, all, cipher, lookup)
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
