package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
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
	entry, leafHash, accelLocs, err := manifest.FindEntryAcceleratedSealed(ctx, r.Content, m, snap.Manifest, p, r.Cipher)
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
	// Fast path: coalesce the file's chunk range reads in bounded windows using
	// the leaf accelerator/locs sidecar (one range GET per contiguous group).
	if len(accelLocs) > 0 && len(entry.Chunks) > 0 {
		wrote, werr := r.writeCatChunksCoalesced(ctx, w, entry.Chunks, accelLocs, locHash)
		if werr == nil {
			return nil
		}
		if wrote {
			return fmt.Errorf("repo: cat %s: %w", p, werr)
		}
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

func (r *Repo) writeCatChunksCoalesced(ctx context.Context, w io.Writer, hashes []string, locs map[string]chunk.Location, locHash string) (wrote bool, err error) {
	const (
		maxWindowChunks = 128
		maxWindowRaw    = 32 << 20
	)
	for start := 0; start < len(hashes); {
		end := start
		var windowRaw int64
		for end < len(hashes) && end-start < maxWindowChunks {
			loc, ok := locs[hashes[end]]
			if !ok {
				return wrote, fmt.Errorf("missing location for chunk %s", hashes[end])
			}
			if end > start && windowRaw+loc.RawLen > maxWindowRaw {
				break
			}
			windowRaw += loc.RawLen
			end++
		}
		window := hashes[start:end]
		chunks, coalesceErr := chunk.ReadChunksCoalesced(ctx, r.Content, locs, window, r.Cipher, 8)
		if coalesceErr != nil {
			// Recover this window (and all later chunks) through the
			// dead-pack-aware per-chunk path; never replay already-written windows.
			var sidecarLocs map[string]chunk.Location
			sidecarLoaded := false
			for _, h := range window {
				data, ferr := r.fetchChunkForLeaf(ctx, h, locHash, &sidecarLocs, &sidecarLoaded)
				if ferr != nil {
					return wrote, ferr
				}
				if _, werr := w.Write(data); werr != nil {
					return wrote, werr
				}
				wrote = true
			}
			start = end
			continue
		}
		for _, h := range window {
			data, ok := chunks[h]
			if !ok {
				return wrote, fmt.Errorf("chunk %s missing from coalesced read", h)
			}
			if err := r.Cache.Put(h, data); err != nil {
				return wrote, err
			}
			if _, err := w.Write(data); err != nil {
				return wrote, err
			}
			wrote = true
		}
		start = end
	}
	return wrote, nil
}

// fetchChunkForLeaf resolves one chunk through the cache, local index DB,
// the leaf's immutable locs/ sidecar, then a lazy remote index sync.
func (r *Repo) fetchChunkForLeaf(ctx context.Context, hash, locHash string, sidecarLocs *map[string]chunk.Location, sidecarLoaded *bool) ([]byte, error) {
	if data, ok := r.getVerifiedCachedChunk(hash); ok {
		return data, nil
	}
	deadPacks := map[string]struct{}{}
	readLoc := func(loc chunk.Location, source string) ([]byte, error) {
		return chunk.ReadChunkWithCipher(ctx, r.storeForSource(ctx, source), loc.PackHash, chunk.PackEntry{
			Hash:        hash,
			Offset:      loc.Offset,
			StoredLen:   loc.StoredLen,
			RawLen:      loc.RawLen,
			Compression: loc.Compression,
		}, r.Cipher)
	}
	readCandidate := func(loc chunk.Location, source string) ([]byte, bool, error) {
		if _, dead := deadPacks[loc.PackHash]; dead {
			return nil, false, nil
		}
		data, rerr := readLoc(loc, source)
		if rerr == nil {
			return data, true, nil
		}
		if !errors.Is(rerr, store.ErrNotFound) {
			return nil, false, rerr
		}
		deadPacks[loc.PackHash] = struct{}{}
		if derr := r.DB.DeleteChunkLocation(hash); derr != nil {
			return nil, false, derr
		}
		return nil, false, nil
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
		if data, hit, rerr := readCandidate(loc, source); rerr != nil {
			return nil, rerr
		} else if hit {
			return save(data)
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
			if data, hit, rerr := readCandidate(loc, ""); rerr != nil {
				return nil, rerr
			} else if hit {
				return save(data)
			}
		}
	}
	if syncErr := r.SyncIndexes(ctx); syncErr == nil {
		if loc, source, ok, serr := r.DB.ChunkLocationWithSource(hash); serr == nil && ok {
			if data, hit, rerr := readCandidate(loc, source); rerr != nil {
				return nil, rerr
			} else if hit {
				return save(data)
			}
		}
	}
	if data, ok, err := r.scanIndexesForChunk(ctx, hash, deadPacks); err != nil {
		return nil, err
	} else if ok {
		return save(data)
	}
	return nil, fmt.Errorf("repo: chunk %s is unknown; run `furl pull`", hash)
}

// scanIndexesForChunk scans every index object visible through r.Content
// (local + remote, compacted c-* first) for a live pack holding hash. It
// recovers chunks whose state.db location points at a pruned pack when no
// uningested index will arrive to re-point the row, repairing the cached
// location via UpsertChunkLocation for subsequent reads.
func (r *Repo) scanIndexesForChunk(ctx context.Context, hash string, deadPacks map[string]struct{}) ([]byte, bool, error) {
	infos, err := r.Content.List(ctx, "indexes/")
	if err != nil {
		return nil, false, nil
	}
	sort.SliceStable(infos, func(i, j int) bool {
		ci := strings.HasPrefix(strings.TrimPrefix(infos[i].Key, "indexes/"), "c-")
		cj := strings.HasPrefix(strings.TrimPrefix(infos[j].Key, "indexes/"), "c-")
		if ci != cj {
			return ci
		}
		return infos[i].Key < infos[j].Key
	})
	for _, info := range infos {
		if !strings.HasSuffix(info.Key, ".idx") {
			continue
		}
		rc, _, gerr := r.Content.Get(ctx, info.Key)
		if gerr != nil {
			continue
		}
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			continue
		}
		idx, perr := chunk.ParseIndexWithCipher(data, r.Cipher)
		if perr != nil {
			continue
		}
		for _, p := range idx.Packs {
			if _, dead := deadPacks[p.PackHash]; dead {
				continue
			}
			for _, c := range p.Chunks {
				if c.Hash != hash {
					continue
				}
				liveLoc := chunk.Location{
					PackHash:    p.PackHash,
					Offset:      c.Offset,
					StoredLen:   c.StoredLen,
					RawLen:      c.RawLen,
					Compression: c.Compression,
				}
				out, rerr := chunk.ReadChunkWithCipher(ctx, r.Content, liveLoc.PackHash, chunk.PackEntry{
					Hash:        hash,
					Offset:      liveLoc.Offset,
					StoredLen:   liveLoc.StoredLen,
					RawLen:      liveLoc.RawLen,
					Compression: liveLoc.Compression,
				}, r.Cipher)
				if rerr != nil {
					if errors.Is(rerr, store.ErrNotFound) {
						deadPacks[p.PackHash] = struct{}{}
						if derr := r.DB.DeleteChunkLocation(hash); derr != nil {
							return nil, false, derr
						}
						continue
					}
					return nil, false, rerr
				}
				_ = r.DB.UpsertChunkLocation(hash, liveLoc, "")
				return out, true, nil
			}
		}
	}
	return nil, false, nil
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
