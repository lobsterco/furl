package repo

import (
	"bytes"
	"context"
	"unicode/utf8"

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

const maxDirIndexReadmePreview = 128 << 10

// attachReadmePreview reads a small README preview from readSt using the
// already-resolved chunk locations and embeds it in the dirs v2 sidecar.
func attachReadmePreview(ctx context.Context, readSt store.Store, idx *manifest.DirIndex, cipher *furlcrypto.Cipher, lookup func(string) (chunk.Location, bool)) {
	if idx == nil || idx.ReadmeEntry == nil || idx.ReadmeEntry.IsSymlink() || lookup == nil {
		return
	}
	e := idx.ReadmeEntry
	if e.Size <= 0 || e.Size > maxDirIndexReadmePreview || len(e.Chunks) == 0 {
		return
	}
	var buf bytes.Buffer
	var total int64
	for _, h := range e.Chunks {
		loc, ok := lookup(h)
		if !ok {
			return
		}
		raw, err := chunk.ReadChunkWithCipher(ctx, readSt, loc.PackHash, chunk.PackEntry{
			Hash:        h,
			Offset:      loc.Offset,
			StoredLen:   loc.StoredLen,
			RawLen:      loc.RawLen,
			Compression: loc.Compression,
		}, cipher)
		if err != nil {
			return
		}
		if total+int64(len(raw)) > maxDirIndexReadmePreview {
			raw = raw[:maxDirIndexReadmePreview-total]
		}
		buf.Write(raw)
		total += int64(len(raw))
		if total >= maxDirIndexReadmePreview {
			break
		}
	}
	if buf.Len() > 0 && utf8.Valid(buf.Bytes()) {
		idx.ReadmeContent = buf.String()
	}
}

// writeManifestAccelerators persists the immutable dirs/ v2 and leaf
// accelerator v2 sidecars for built using lookup to resolve chunk locations.
func writeManifestAccelerators(ctx context.Context, readSt, writeSt store.Store, built *manifest.Built, entries []manifest.Entry, cipher *furlcrypto.Cipher, lookup func(string) (chunk.Location, bool)) error {
	if built == nil {
		return nil
	}
	if entries == nil && len(built.Root.Entries) > 0 {
		entries = built.Root.Entries
	}
	idx := manifest.BuildDirIndex(built.RootHash, entries)
	idx.SetReadmeLeafFromPages(built.Root.Pages)
	attachReadmePreview(ctx, readSt, idx, cipher, lookup)
	if err := manifest.WriteDirIndexV2Sealed(ctx, writeSt, idx, cipher); err != nil {
		return err
	}
	// Dual-write the v1 sidecar for backwards compatibility with older Hub/CLI
	// readers; new readers prefer v2 (one GET) and old readers stay functional.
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
		return writeManifestAccelerators(ctx, readSt, writeSt, built, root.Entries, cipher, lookup)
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
	return writeManifestAccelerators(ctx, readSt, writeSt, built, all, cipher, lookup)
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
