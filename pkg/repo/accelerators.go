package repo

import (
	"context"
	"sync"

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
		// BuildLeafAccelerator still require a non-empty PackHash.
		return lc.Location, true
	}
}

// accelLookup resolves chunk locations for the entries that actually need a
// new leaf accelerator, so callers avoid resolving the whole tree on a
// one-leaf change.
type accelLookup func(entries []manifest.Entry) func(string) (chunk.Location, bool)

func staticAccelLookup(lookup func(string) (chunk.Location, bool)) accelLookup {
	return func([]manifest.Entry) func(string) (chunk.Location, bool) { return lookup }
}

// writeManifestAccelerators persists the immutable dirs/ and leaf accelerator
// sidecars for built. lookupFor is invoked only for entries in leaves whose
// accelerator is not already present. The dir index and leaf accelerators are
// independent and built concurrently (writes still serialize in the store).
func writeManifestAccelerators(ctx context.Context, writeSt store.Store, built *manifest.Built, entries []manifest.Entry, cipher *furlcrypto.Cipher, lookupFor accelLookup) error {
	if built == nil {
		return nil
	}
	if u, ok := writeSt.(interface{ Unsynced() store.Store }); ok {
		writeSt = u.Unsynced()
	}
	if entries == nil && len(built.Root.Entries) > 0 {
		entries = built.Root.Entries
	}
	type pendingLeaf struct {
		hash    string
		entries []manifest.Entry
	}
	keyExists, _ := writeSt.(interface{ Has(string) bool })
	var pending []pendingLeaf
	if len(built.Leaves) == 0 {
		if keyExists == nil || !keyExists.Has(manifest.LeafAcceleratorKey(built.RootHash)) {
			pending = append(pending, pendingLeaf{hash: built.RootHash, entries: built.Root.Entries})
		}
	} else {
		for _, leaf := range built.Leaves {
			if keyExists != nil && keyExists.Has(manifest.LeafAcceleratorKey(leaf.Hash)) {
				continue
			}
			pending = append(pending, pendingLeaf{hash: leaf.Hash, entries: leaf.Manifest.Entries})
		}
	}
	var lookupEntries []manifest.Entry
	if len(pending) == 1 {
		lookupEntries = pending[0].entries
	} else if len(pending) > 1 {
		total := 0
		for _, p := range pending {
			total += len(p.entries)
		}
		lookupEntries = make([]manifest.Entry, 0, total)
		for _, p := range pending {
			lookupEntries = append(lookupEntries, p.entries...)
		}
	}

	var (
		wg      sync.WaitGroup
		dirErr  error
		leafErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		idx := manifest.BuildDirIndex(built.RootHash, entries)
		idx.SetReadmeLeafFromPages(built.LeafRefs())
		dirErr = manifest.WriteDirIndexSealed(ctx, writeSt, idx, cipher)
	}()
	if len(pending) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lookup := lookupFor(lookupEntries)
			for _, p := range pending {
				acc := manifest.BuildLeafAccelerator(p.hash, p.entries, lookup)
				if acc == nil {
					continue
				}
				if err := manifest.WriteLeafAcceleratorSealed(ctx, writeSt, acc, cipher); err != nil {
					leafErr = err
					return
				}
			}
		}()
	}
	wg.Wait()
	if dirErr != nil {
		return dirErr
	}
	return leafErr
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
		return writeManifestAccelerators(ctx, writeSt, built, root.Entries, cipher, staticAccelLookup(lookup))
	}
	leafRefs, err := manifest.LeafRefsSealed(ctx, readSt, root, cipher)
	if err != nil {
		return err
	}
	built := &manifest.Built{Root: *root, RootHash: manifestHash, Leaves: make([]manifest.Leaf, 0, len(leafRefs))}
	var all []manifest.Entry
	for _, p := range leafRefs {
		leaf, lerr := manifest.LoadSealed(ctx, readSt, p.Hash, cipher)
		if lerr != nil {
			return lerr
		}
		built.Leaves = append(built.Leaves, manifest.Leaf{Hash: p.Hash, Manifest: *leaf})
		all = append(all, leaf.Entries...)
	}
	return writeManifestAccelerators(ctx, writeSt, built, all, cipher, staticAccelLookup(lookup))
}
