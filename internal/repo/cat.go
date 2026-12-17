package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/lobsterco/furl/internal/chunk"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

// Cat streams the contents of relPath at ref (default "HEAD") to w without
// touching the working tree. Chunks are fetched lazily through fetchChunk so
// sparse/evicted files can be read straight from remote packs.
func (r *Repo) Cat(ctx context.Context, ref, relPath string, w io.Writer) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "HEAD"
	}
	p := normalizeCatPath(relPath)
	if p == "" {
		return fmt.Errorf("repo: cat requires a file path")
	}
	if err := manifest.ValidateEntryPath(p); err != nil {
		return fmt.Errorf("repo: cat %q: %w", relPath, err)
	}
	snapHash, err := r.ResolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if snapHash == "" {
		return fmt.Errorf("repo: ref %q has no snapshots yet", ref)
	}
	snap, err := manifest.ReadSnapshotSealed(ctx, r.Content, snapHash, r.Cipher)
	if err != nil {
		return err
	}
	m, err := manifest.LoadSealed(ctx, r.Content, snap.Manifest, r.Cipher)
	if err != nil {
		return err
	}
	entry, leafHash, err := manifest.FindEntrySealed(ctx, r.Content, m, p, r.Cipher)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if entry == nil {
		entries, werr := manifest.WalkPrefixSealed(ctx, r.Content, m, p+"/", r.Cipher)
		if werr == nil && len(entries) > 0 {
			return fmt.Errorf("repo: path %q is a directory at %s", p, ref)
		}
		return fmt.Errorf("repo: path %q not found at %s: %w", p, ref, store.ErrNotFound)
	}
	if entry.IsSymlink() {
		return fmt.Errorf("repo: path %q is a symlink -> %s", p, entry.LinkTarget)
	}
	if w == nil {
		return nil
	}
	locHash := leafHash
	if locHash == "" {
		locHash = snap.Manifest
	}
	var sidecarLocs map[string]chunk.Location
	sidecarLoaded := false
	for _, h := range entry.Chunks {
		data, err := r.fetchChunkForLeaf(ctx, h, locHash, &sidecarLocs, &sidecarLoaded)
		if err != nil {
			return fmt.Errorf("repo: cat %s: %w", p, err)
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	return nil
}

// fetchChunkForLeaf resolves one chunk through the cache, local index DB,
// the leaf's immutable locs/ sidecar, then a lazy remote index sync.
func (r *Repo) fetchChunkForLeaf(ctx context.Context, hash, locHash string, sidecarLocs *map[string]chunk.Location, sidecarLoaded *bool) ([]byte, error) {
	if data, ok := r.getVerifiedCachedChunk(hash); ok {
		return data, nil
	}
	readLoc := func(loc chunk.Location, source string) ([]byte, error) {
		return chunk.ReadChunkWithCipher(ctx, r.storeForSource(ctx, source), loc.PackHash, chunk.PackEntry{
			Hash:        hash,
			Offset:      loc.Offset,
			StoredLen:   loc.StoredLen,
			RawLen:      loc.RawLen,
			Compression: loc.Compression,
		}, r.Cipher)
	}
	save := func(data []byte) ([]byte, error) {
		if err := r.Cache.Put(hash, data); err != nil {
			return nil, err
		}
		return data, nil
	}
	if loc, source, ok, err := r.DB.ChunkLocationWithSource(hash); err != nil {
		return nil, err
	} else if ok {
		data, rerr := readLoc(loc, source)
		if rerr == nil {
			return save(data)
		}
		if !errors.Is(rerr, store.ErrNotFound) {
			return nil, rerr
		}
		if derr := r.DB.DeleteChunkLocation(hash); derr != nil {
			return nil, derr
		}
	}
	if locHash != "" {
		if !*sidecarLoaded {
			*sidecarLoaded = true
			if locs, lerr := manifest.ReadLeafChunkLocsSealed(ctx, r.Content, locHash, r.Cipher); lerr == nil {
				*sidecarLocs = locs
			}
		}
		if loc, ok := (*sidecarLocs)[hash]; ok {
			data, rerr := readLoc(loc, "")
			if rerr == nil {
				return save(data)
			}
			if !errors.Is(rerr, store.ErrNotFound) {
				return nil, rerr
			}
		}
	}
	if r.Remote != nil {
		if syncErr := r.SyncIndexes(ctx); syncErr == nil {
			if loc, source, ok, serr := r.DB.ChunkLocationWithSource(hash); serr == nil && ok {
				data, rerr := readLoc(loc, source)
				if rerr == nil {
					return save(data)
				}
				if !errors.Is(rerr, store.ErrNotFound) {
					return nil, rerr
				}
			}
		}
	}
	return nil, fmt.Errorf("repo: chunk %s is unknown; run `furl pull`", hash)
}

func normalizeCatPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimRight(p, "/")
	return p
}
