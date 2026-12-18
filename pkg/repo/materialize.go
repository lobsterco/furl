package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
	"golang.org/x/sync/errgroup"
)

// prepareTargetPath clears file<->directory collisions along the path from
// root to abs before writing a regular file or symlink at abs.
func prepareTargetPath(root, abs string) error {
	if root != "" {
		rel, err := filepath.Rel(root, filepath.Dir(abs))
		if err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			cur := root
			for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
				cur = filepath.Join(cur, seg)
				fi, statErr := os.Lstat(cur)
				if statErr == nil && !fi.IsDir() {
					if err := os.Remove(cur); err != nil {
						return err
					}
				}
			}
		}
	}
	if fi, statErr := os.Lstat(abs); statErr == nil && fi.IsDir() {
		if err := os.RemoveAll(abs); err != nil {
			return err
		}
	}
	return os.MkdirAll(filepath.Dir(abs), 0o755)
}

// removeFileAndEmptyParents removes abs and prunes any empty parent
// directories up to (but never including) root.
func removeFileAndEmptyParents(root, abs string) {
	_ = os.Remove(abs)
	cur := filepath.Dir(abs)
	for cur != root && len(cur) > len(root) {
		if err := os.Remove(cur); err != nil {
			break
		}
		cur = filepath.Dir(cur)
	}
}

// prefetchChunks resolves and downloads all chunks needed for a batch of
// entries using coalesced pack range reads across a bounded worker pool.
// Returns a map of chunk hash -> verified uncompressed bytes (capped to avoid
// unbounded RAM on multi-GB checkouts; any uncached tail falls back to
// streaming fetchChunk).
func (r *Repo) prefetchChunks(ctx context.Context, entries []manifest.Entry) (map[string][]byte, error) {
	const maxPrefetchBytes = 128 << 20
	locs := make(map[string]chunk.Location)
	sources := make(map[string]string)
	var plannedBytes int64
	syncedOnce := false
	for _, e := range entries {
		if e.IsSymlink() {
			continue
		}
		for _, h := range e.Chunks {
			if _, ok := locs[h]; ok {
				continue
			}
			if _, ok := r.getVerifiedCachedChunk(h); ok {
				continue
			}
			loc, source, ok, err := r.DB.ChunkLocationWithSource(h)
			if err != nil {
				return nil, err
			}
			if !ok && r.Remote != nil && !syncedOnce {
				syncedOnce = true
				if syncErr := r.SyncIndexes(ctx); syncErr == nil {
					loc, source, ok, err = r.DB.ChunkLocationWithSource(h)
					if err != nil {
						return nil, err
					}
				}
			}
			if !ok {
				continue
			}
			if plannedBytes+loc.RawLen > maxPrefetchBytes {
				break
			}
			locs[h] = loc
			sources[h] = source
			plannedBytes += loc.RawLen
		}
	}
	if len(locs) == 0 {
		return nil, nil
	}

	// Group locations by source store and pre-resolve each source store BEFORE
	// launching worker goroutines (avoids redundant lookups and concurrent config access).
	type sourcedRange struct {
		st store.Store
		rg chunk.Range
	}
	bySource := map[string]map[string]chunk.Location{}
	for h, loc := range locs {
		src := sources[h]
		if bySource[src] == nil {
			bySource[src] = map[string]chunk.Location{}
		}
		bySource[src][h] = loc
	}
	var ranges []sourcedRange
	for src, srcLocs := range bySource {
		st := r.storeForSource(ctx, src)
		coalesced := chunk.Coalesce(srcLocs)
		if src != "local" {
			if pf := store.AsGetPrefetcher(st); pf != nil && len(coalesced) > 0 {
				seenPacks := make(map[string]struct{}, len(coalesced))
				packKeys := make([]string, 0, len(coalesced))
				for _, rg := range coalesced {
					key := "packs/" + rg.PackHash + ".pack"
					if _, ok := seenPacks[key]; ok {
						continue
					}
					seenPacks[key] = struct{}{}
					packKeys = append(packKeys, key)
				}
				_ = pf.PrefetchGetURLs(ctx, packKeys)
			}
		}
		for _, rg := range coalesced {
			ranges = append(ranges, sourcedRange{st: st, rg: rg})
		}
	}
	conc := r.Cfg.Concurrency
	if conc <= 0 {
		conc = workspace.DefaultConcurrency
	}

	out := make(map[string][]byte, len(locs))
	var mu sync.Mutex
	var doneBytes atomic.Int64
	var doneChunks atomic.Int64
	totalChunks := int64(len(locs))
	reportProgress(ctx, ProgressEvent{
		Phase:      "fetch",
		Label:      "chunks",
		TotalItems: totalChunks,
		TotalBytes: plannedBytes,
	})
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(conc)

	for _, sr := range ranges {
		sr := sr
		rg := sr.rg
		g.Go(func() error {
			rc, err := sr.st.GetRange(gctx, "packs/"+rg.PackHash+".pack", rg.Offset, rg.Length)
			if err != nil {
				return err
			}
			buf, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				return readErr
			}
			local := make(map[string][]byte, len(rg.Hashes))
			var rangeRaw int64
			for _, h := range rg.Hashes {
				loc := locs[h]
				relOff := loc.Offset - rg.Offset
				if relOff < 0 || relOff+loc.StoredLen > int64(len(buf)) {
					return fmt.Errorf("repo: coalesced range out of bounds for chunk %s", h)
				}
				plain, err := chunk.DecodeChunkBytesWithCipher(buf[relOff:relOff+loc.StoredLen], chunk.PackEntry{
					Hash:        h,
					Offset:      loc.Offset,
					StoredLen:   loc.StoredLen,
					RawLen:      loc.RawLen,
					Compression: loc.Compression,
				}, r.Cipher)
				if err != nil {
					return err
				}
				local[h] = plain
				rangeRaw += loc.RawLen
				_ = r.Cache.Put(h, plain)
			}
			mu.Lock()
			for k, v := range local {
				out[k] = v
			}
			mu.Unlock()
			reportProgress(ctx, ProgressEvent{
				Phase:      "fetch",
				Label:      "chunks",
				DoneItems:  doneChunks.Add(int64(len(rg.Hashes))),
				TotalItems: totalChunks,
				DoneBytes:  doneBytes.Add(rangeRaw),
				TotalBytes: plannedBytes,
			})
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	reportProgress(ctx, ProgressEvent{
		Phase:      "fetch",
		Label:      "chunks",
		DoneItems:  totalChunks,
		TotalItems: totalChunks,
		DoneBytes:  plannedBytes,
		TotalBytes: plannedBytes,
		Done:       true,
	})
	return out, nil
}

// writeEntries materializes every entry matching the matcher into dir.
// When srcDir is set and already holds a regular file at the same path, the
// file is cloned with a copy-on-write reflink instead of being re-downloaded.
func (r *Repo) writeEntries(ctx context.Context, dir string, matcher *view.Matcher, entries []manifest.Entry, srcDir string) error {
	var srcStats map[string]workspace.StatRow
	if srcDir != "" && srcDir != dir && srcDir == r.Dir {
		srcStats, _ = r.DB.LoadStats(r.checkoutID())
	}

	canReflink := func(srcAbs string, e manifest.Entry) bool {
		if srcDir == "" || srcDir == dir {
			return false
		}
		fi, err := os.Lstat(srcAbs)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != e.Size {
			return false
		}
		// Only reflink when the source file on disk is proven to match the
		// committed manifest entry — never leak uncommitted dirty edits from
		// the parent checkout into a freshly forked branch.
		if st, ok := srcStats[e.Path]; ok {
			return st.MtimeNS == fi.ModTime().UnixNano() && st.Size == fi.Size() && st.FileHash == e.FileHash
		}
		return false
	}

	type materializeTarget struct {
		entry manifest.Entry
		abs   string
	}
	var toFetch []manifest.Entry
	var targets []materializeTarget
	for _, e := range entries {
		if matcher != nil && !matcher.Match(e.Path) {
			continue
		}
		abs, err := safeJoinRepo(dir, e.Path)
		if err != nil {
			return err
		}
		targets = append(targets, materializeTarget{entry: e, abs: abs})
		if !e.IsSymlink() {
			canClone := false
			if srcDir != "" {
				if srcAbs, jerr := safeJoinRepo(srcDir, e.Path); jerr == nil {
					canClone = canReflink(srcAbs, e)
				}
			}
			if !canClone {
				toFetch = append(toFetch, e)
			}
		}
	}

	var prefetched map[string][]byte
	if len(toFetch) > 1 || (len(toFetch) == 1 && len(toFetch[0].Chunks) > 1) {
		var err error
		prefetched, err = r.prefetchChunks(ctx, toFetch)
		if err != nil {
			return err
		}
	}

	for _, target := range targets {
		e, abs := target.entry, target.abs
		if err := prepareTargetPath(dir, abs); err != nil {
			return err
		}
		if e.IsSymlink() {
			_ = os.Remove(abs)
			if err := os.Symlink(e.LinkTarget, abs); err != nil {
				return err
			}
			continue
		}
		if srcDir != "" {
			if srcAbs, err := safeJoinRepo(srcDir, e.Path); err == nil && canReflink(srcAbs, e) {
				if err := workspace.CloneOrCopy(srcAbs, abs); err == nil {
					continue
				}
			}
		}
		if err := r.writeBlobWithMem(ctx, abs, e, prefetched); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) writeBlob(ctx context.Context, abs string, e manifest.Entry) error {
	return r.writeBlobWithMem(ctx, abs, e, nil)
}

func (r *Repo) writeBlobWithMem(ctx context.Context, abs string, e manifest.Entry, mem map[string][]byte) error {
	if err := prepareTargetPath("", abs); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()

	for _, hash := range e.Chunks {
		data, ok := mem[hash]
		if !ok {
			data, err = r.fetchChunk(ctx, hash)
			if err != nil {
				_ = tmp.Close()
				return fmt.Errorf("repo: materialize %s: %w", e.Path, err)
			}
		}
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if e.Mode&0o111 != 0 {
		mode = 0o755
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	return os.Rename(name, abs)
}

// applySnapshot moves the current checkout to target, writing only the files
// that actually differ and pruning paths that left the scope.
func (r *Repo) applySnapshot(ctx context.Context, targetSnap string, spec view.ViewSpec, srcDir string) error {
	oldManifest, oldHash, err := r.manifestAndHash(ctx, r.Info.Head)
	if err != nil {
		return err
	}
	newManifest, newHash, err := r.manifestAndHash(ctx, targetSnap)
	if err != nil {
		return err
	}

	oldMatcher, err := matcherFor(r.RepoRoot, r.Info.View)
	if err != nil {
		return err
	}
	newMatcher, err := matcherFor(r.RepoRoot, spec)
	if err != nil {
		return err
	}

	changes, err := manifest.DiffManifestsSealed(ctx, r.Content, oldManifest, newManifest, oldHash, newHash, r.Cipher)
	if err != nil {
		return err
	}

	// Compute the set of materialized paths in the target snapshot & view so
	// ALL deletions and scope prunings run BEFORE any writes. Running removals
	// before writes prevents BOTH file<->directory collisions AND case-only
	// rename clobbering (e.g. readme.md -> README.md) on case-insensitive
	// filesystems like macOS APFS.
	//
	// Same-view moves need no full manifest walk: every old path absent from
	// the target snapshot is already reported as a deletion change.
	var prune []string
	if !reflect.DeepEqual(r.Info.View, spec) {
		newEntries, err := manifest.EntriesSealed(ctx, r.Content, newManifest, r.Cipher)
		if err != nil {
			return err
		}
		keepSet := make(map[string]struct{}, len(newEntries))
		for _, e := range newEntries {
			if newMatcher.Match(e.Path) {
				keepSet[e.Path] = struct{}{}
			}
		}
		oldEntries, err := manifest.EntriesSealed(ctx, r.Content, oldManifest, r.Cipher)
		if err != nil {
			return err
		}
		for _, e := range oldEntries {
			if _, ok := keepSet[e.Path]; ok {
				continue
			}
			if oldMatcher.Match(e.Path) {
				prune = append(prune, e.Path)
			}
		}
	}
	for _, c := range changes {
		if c.Kind == manifest.ChangeDeleted {
			abs, err := safeJoinRepo(r.Dir, c.Path)
			if err != nil {
				return err
			}
			removeFileAndEmptyParents(r.Dir, abs)
		}
	}
	for _, path := range prune {
		abs, err := safeJoinRepo(r.Dir, path)
		if err != nil {
			return err
		}
		removeFileAndEmptyParents(r.Dir, abs)
	}

	var toWrite []manifest.Entry
	for _, c := range changes {
		switch c.Kind {
		case manifest.ChangeAdded, manifest.ChangeModified:
			toWrite = append(toWrite, *c.New)
		}
	}
	if len(toWrite) > 0 {
		if err := r.writeEntries(ctx, r.Dir, newMatcher, toWrite, srcDir); err != nil {
			return err
		}
	}

	r.Info.Head = targetSnap
	r.Info.View = spec
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return err
	}
	return r.register()
}

func (r *Repo) manifestAndHash(ctx context.Context, snapHash string) (*manifest.Manifest, string, error) {
	if snapHash == "" {
		m, err := manifest.BuildWithCipher(nil, r.Cipher)
		if err != nil {
			return nil, "", err
		}
		hash, err := manifest.PersistAllSealed(ctx, r.Content, m, r.Cipher)
		return &m.Root, hash, err
	}
	snap, err := manifest.ReadSnapshotSealed(ctx, r.Content, snapHash, r.Cipher)
	if err != nil {
		return nil, "", err
	}
	m, err := manifest.LoadSealed(ctx, r.Content, snap.Manifest, r.Cipher)
	if err != nil {
		return nil, "", err
	}
	return m, snap.Manifest, nil
}

// isDirty reports whether the working tree differs from head.
func (r *Repo) isDirty(ctx context.Context) (bool, error) {
	res, err := r.Status(ctx)
	if err != nil {
		return false, err
	}
	return len(res.Changes) > 0, nil
}

// setLocalRef writes the local branch ref to snap, creating it if needed.
func (r *Repo) setLocalRef(ctx context.Context, branch, snap string) error {
	now := time.Now().UTC()
	by := r.Config().AuthorDisplay()
	ref := manifest.Ref{Snapshot: snap, UpdatedAt: now, UpdatedBy: by}
	if s, err := manifest.ReadSnapshotSealed(ctx, r.Content, snap, r.Cipher); err == nil {
		ref = manifest.RefForSnapshot(snap, s, now, by)
	}
	if _, etag, err := manifest.ReadRef(ctx, r.Local, branch); err == nil {
		_, err = manifest.WriteRef(ctx, r.Local, branch, ref, etag)
		return err
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, err := manifest.WriteRef(ctx, r.Local, branch, ref, "")
	if errors.Is(err, store.ErrAlreadyExists) {
		_, etag, readErr := manifest.ReadRef(ctx, r.Local, branch)
		if readErr != nil {
			return readErr
		}
		_, err = manifest.WriteRef(ctx, r.Local, branch, ref, etag)
	}
	return err
}

// copyChunksForEntries makes sure every chunk of entries is available locally.
func (r *Repo) ensureChunks(ctx context.Context, entries []manifest.Entry) error {
	for _, e := range entries {
		for _, hash := range e.Chunks {
			if _, ok := r.Cache.Get(hash); ok {
				continue
			}
			if _, err := r.fetchChunk(ctx, hash); err != nil {
				return err
			}
		}
	}
	return nil
}

var _ io.Reader
