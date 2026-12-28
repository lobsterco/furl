package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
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
func prepareTargetParent(root, parent string) error {
	if root != "" {
		rel, err := filepath.Rel(root, parent)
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
	return os.MkdirAll(parent, 0o755)
}

func prepareTargetPath(root, abs string) error {
	if fi, statErr := os.Lstat(abs); statErr == nil && fi.IsDir() {
		if err := os.RemoveAll(abs); err != nil {
			return err
		}
	}
	return prepareTargetParent(root, filepath.Dir(abs))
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

const (
	maxPrefetchBytes         = 128 << 20
	materializeBatchBytes    = 64 << 20
	smallRangeThreshold      = 256 << 10
	maxSmallRangeConcurrency = 128
	// Compressed chunks are small and sparsely referenced inside historical
	// packs; a 64 KiB coalescing gap downloads ~2x the bytes this checkout
	// actually needs. 16 KiB keeps writes efficient without multiplying range
	// requests excessively on large multi-pack clones.
	materializeCoalesceGap     = 16 << 10
	materializeCoalesceMaxRead = 4 << 20
	// Large single files use larger streaming windows so one batch spans
	// multiple range-concurrency waves instead of one wave with a tail barrier.
	materializeLargeWindowBytes = 128 << 20
	// maxCarryBytes bounds cross-batch shared-chunk retention. Chunks beyond
	// this budget are simply fetched again through the per-chunk fallback.
	maxCarryBytes = maxPrefetchBytes
)

type materializeTarget struct {
	entry      manifest.Entry
	abs        string
	reflinkSrc string
}

type chunkFetchPlan struct {
	locs       map[string]chunk.Location
	sources    map[string]string
	totalItems int64
	totalBytes int64
}

type chunkFetchProgress struct {
	ctx       context.Context
	plan      *chunkFetchPlan
	doneItems atomic.Int64
	doneBytes atomic.Int64
	mu        sync.Mutex
	counted   map[string]struct{}
}

func (p *chunkFetchProgress) markDone(hashes []string) {
	var items, bytes int64
	p.mu.Lock()
	for _, h := range hashes {
		if _, ok := p.counted[h]; ok {
			continue
		}
		p.counted[h] = struct{}{}
		items++
		bytes += p.plan.locs[h].RawLen
	}
	p.mu.Unlock()
	if items == 0 {
		return
	}
	reportProgress(p.ctx, ProgressEvent{
		Phase:      "fetch",
		Label:      "chunks",
		DoneItems:  p.doneItems.Add(items),
		TotalItems: p.plan.totalItems,
		DoneBytes:  p.doneBytes.Add(bytes),
		TotalBytes: p.plan.totalBytes,
	})
}

// planChunkFetch resolves locations for every uncached chunk referenced by
// entries, syncing remote indexes once if any locations are still unknown.
func (r *Repo) planChunkFetch(ctx context.Context, entries []manifest.Entry) (*chunkFetchPlan, error) {
	return r.planChunkFetchWithSeed(ctx, entries, nil, "")
}

// planChunkFetchWithSeed resolves prefetched chunk locations from seed first
// (clone passes its in-memory leaf locs so materialization never waits on the
// pack index populate), then falls back to the local index/cache as
// before for any remaining hashes.
func (r *Repo) planChunkFetchWithSeed(ctx context.Context, entries []manifest.Entry, seed map[string]chunk.Location, seedSource string) (*chunkFetchPlan, error) {
	plan := &chunkFetchPlan{
		locs:    map[string]chunk.Location{},
		sources: map[string]string{},
	}
	seenHashes := make(map[string]struct{})
	var pendingHashes []string
	for _, e := range entries {
		if e.IsSymlink() {
			continue
		}
		for _, h := range e.Chunks {
			if _, ok := seenHashes[h]; ok {
				continue
			}
			seenHashes[h] = struct{}{}
			if seed != nil {
				if loc, ok := seed[h]; ok {
					plan.locs[h] = loc
					plan.sources[h] = seedSource
					plan.totalItems++
					plan.totalBytes += loc.RawLen
					continue
				}
			}
			if _, ok := r.getVerifiedCachedChunk(h); ok {
				continue
			}
			pendingHashes = append(pendingHashes, h)
		}
	}
	if len(pendingHashes) == 0 {
		return plan, nil
	}
	located, err := r.DB.ChunkLocationsWithSource(pendingHashes)
	if err != nil {
		return nil, err
	}
	// If any chunk is absent from the local index, sync remote indexes once and
	// re-resolve only the still-missing hashes.
	var missing []string
	for _, h := range pendingHashes {
		if _, ok := located[h]; !ok {
			missing = append(missing, h)
		}
	}
	if len(missing) > 0 && r.Remote != nil {
		if syncErr := r.SyncIndexes(ctx); syncErr == nil {
			more, merr := r.DB.ChunkLocationsWithSource(missing)
			if merr != nil {
				return nil, merr
			}
			for h, rec := range more {
				located[h] = rec
			}
		}
	}
	for _, h := range pendingHashes {
		rec, ok := located[h]
		if !ok {
			continue
		}
		plan.locs[h] = rec.Location
		plan.sources[h] = rec.Source
		plan.totalItems++
		plan.totalBytes += rec.Location.RawLen
	}
	return plan, nil
}

// fetchChunksBatch resolves and downloads the requested chunks from plan using
// coalesced pack range reads. Callers bound memory by grouping entries into
// batches; a single giant file is additionally capped at maxPrefetchBytes with
// any tail falling back to streaming fetchChunk.
func (r *Repo) fetchChunksBatch(ctx context.Context, plan *chunkFetchPlan, hashes []string, progress *chunkFetchProgress) (map[string][]byte, error) {
	if plan == nil || len(hashes) == 0 {
		return nil, nil
	}
	selected := make([]string, 0, len(hashes))
	selectedSet := make(map[string]struct{}, len(hashes))
	var planned int64
	for _, h := range hashes {
		if _, dup := selectedSet[h]; dup {
			continue
		}
		loc, ok := plan.locs[h]
		if !ok {
			continue
		}
		if planned+loc.RawLen > maxPrefetchBytes && len(selected) > 0 {
			continue
		}
		selected = append(selected, h)
		selectedSet[h] = struct{}{}
		planned += loc.RawLen
	}
	if len(selected) == 0 {
		return nil, nil
	}

	type sourcedRange struct {
		st store.Store
		rg chunk.Range
	}
	bySource := map[string]map[string]chunk.Location{}
	for _, h := range selected {
		src := plan.sources[h]
		if bySource[src] == nil {
			bySource[src] = map[string]chunk.Location{}
		}
		bySource[src][h] = plan.locs[h]
	}
	var ranges []sourcedRange
	for src, srcLocs := range bySource {
		st := r.storeForSource(ctx, src)
		coalesced := chunk.CoalesceTuned(srcLocs, materializeCoalesceGap, materializeCoalesceMaxRead)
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
	// Tiny pack ranges are RTT-bound; fan them out wider than the configured
	// worker count while capping in-flight range memory (<=256 KiB * 128).
	smallConc := conc
	if conc > 1 {
		smallConc = conc * 8
		if smallConc < 32 {
			smallConc = 32
		}
		if smallConc > maxSmallRangeConcurrency {
			smallConc = maxSmallRangeConcurrency
		}
	}
	var small, large []sourcedRange
	for _, sr := range ranges {
		if sr.rg.Length <= smallRangeThreshold {
			small = append(small, sr)
		} else {
			large = append(large, sr)
		}
	}

	out := make(map[string][]byte, len(selected))
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	fetchGroup := func(group []sourcedRange, limit int) error {
		if len(group) == 0 {
			return nil
		}
		wg, wctx := errgroup.WithContext(gctx)
		wg.SetLimit(limit)
		for _, sr := range group {
			sr := sr
			rg := sr.rg
			wg.Go(func() error {
				rc, err := sr.st.GetRange(wctx, "packs/"+rg.PackHash+".pack", rg.Offset, rg.Length)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						// Stale locs/index entry pointing at a pruned pack: leave
						// these chunks out of the batch and let writeBlobWithMem's
						// per-chunk fetch recover the live location via indexes.
						return nil
					}
					return err
				}
				buf, readErr := io.ReadAll(rc)
				_ = rc.Close()
				if readErr != nil {
					return readErr
				}
				local := make(map[string][]byte, len(rg.Hashes))
				for _, h := range rg.Hashes {
					loc := plan.locs[h]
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
				}
				mu.Lock()
				for k, v := range local {
					out[k] = v
				}
				mu.Unlock()
				progress.markDone(rg.Hashes)
				return nil
			})
		}
		return wg.Wait()
	}
	g.Go(func() error { return fetchGroup(large, conc) })
	g.Go(func() error { return fetchGroup(small, smallConc) })
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// writeEntries materializes every entry matching the matcher into dir.
// When srcDir is set and already holds a regular file at the same path, the
// file is cloned with a copy-on-write reflink instead of being re-downloaded.
func (r *Repo) writeEntries(ctx context.Context, dir string, matcher *view.Matcher, entries []manifest.Entry, srcDir string) error {
	return r.writeEntriesOpts(ctx, dir, matcher, entries, srcDir, true, true)
}

func (r *Repo) writeEntriesOpts(ctx context.Context, dir string, matcher *view.Matcher, entries []manifest.Entry, srcDir string, cachePrefetched, recordStats bool) error {
	return r.writeEntriesWithSeed(ctx, dir, matcher, entries, srcDir, cachePrefetched, recordStats, nil, "", false)
}

// writeEntriesWithSeed is writeEntriesOpts with an optional pre-resolved chunk
// location map (clone uses the leaf locs read during metadata resolution so
// materialization can begin before the local pack index cache is flushed).
func (r *Repo) writeEntriesWithSeed(ctx context.Context, dir string, matcher *view.Matcher, entries []manifest.Entry, srcDir string, cachePrefetched, recordStats bool, seedLocs map[string]chunk.Location, seededSource string, freshTargets bool) error {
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
			return st.MtimeNS == fi.ModTime().UnixNano() && st.CtimeNS == workspace.FileChangeTimeNS(fi) &&
				st.Size == fi.Size() && st.FileHash == e.FileHash
		}
		return false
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
		target := materializeTarget{entry: e, abs: abs}
		if !e.IsSymlink() {
			if srcDir != "" {
				if srcAbs, jerr := safeJoinRepo(srcDir, e.Path); jerr == nil && canReflink(srcAbs, e) {
					target.reflinkSrc = srcAbs
				}
			}
			if target.reflinkSrc == "" {
				toFetch = append(toFetch, e)
			}
		}
		targets = append(targets, target)
	}

	var plan *chunkFetchPlan
	var progress *chunkFetchProgress
	if len(toFetch) > 1 || (len(toFetch) == 1 && len(toFetch[0].Chunks) > 1) {
		var err error
		plan, err = r.planChunkFetchWithSeed(ctx, toFetch, seedLocs, seededSource)
		if err != nil {
			return err
		}
		if plan.totalItems > 0 {
			progress = &chunkFetchProgress{ctx: ctx, plan: plan, counted: map[string]struct{}{}}
			reportProgress(ctx, ProgressEvent{
				Phase:      "fetch",
				Label:      "chunks",
				TotalItems: plan.totalItems,
				TotalBytes: plan.totalBytes,
			})
		}
	}

	// Group targets by pack locality before batching. Path order scatters
	// chunks from the same pack across every batch, turning a few dozen pack
	// reads into thousands of tiny range requests; pack order keeps nearby
	// chunks together and avoids fetching shared chunks in multiple batches.
	if plan != nil && len(plan.locs) > 0 && len(targets) > 1 {
		firstLoc := func(e manifest.Entry) (string, int64, bool) {
			for _, h := range e.Chunks {
				if loc, ok := plan.locs[h]; ok {
					return loc.PackHash, loc.Offset, true
				}
			}
			return "", 0, false
		}
		sort.SliceStable(targets, func(i, j int) bool {
			pi, oi, oki := firstLoc(targets[i].entry)
			pj, oj, okj := firstLoc(targets[j].entry)
			if oki != okj {
				return oki
			}
			if oki && pi != pj {
				return pi < pj
			}
			if oki && oi != oj {
				return oi < oj
			}
			return targets[i].entry.Path < targets[j].entry.Path
		})
	}

	// Prepare unique parent directories once instead of issuing per-file
	// Lstat/MkdirAll chains for every entry in a huge tree.
	parentDirs := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		parentDirs[filepath.Dir(target.abs)] = struct{}{}
	}
	parents := make([]string, 0, len(parentDirs))
	for parent := range parentDirs {
		parents = append(parents, parent)
	}
	sort.Slice(parents, func(i, j int) bool {
		if len(parents[i]) != len(parents[j]) {
			return len(parents[i]) < len(parents[j])
		}
		return parents[i] < parents[j]
	})
	for _, parent := range parents {
		if err := prepareTargetParent(dir, parent); err != nil {
			return err
		}
	}

	conc := r.Cfg.Concurrency
	if conc <= 0 {
		conc = workspace.DefaultConcurrency
	}
	if conc > 16 {
		conc = 16
	}
	if len(targets) < 2 {
		conc = 1
	}
	var (
		statsMu sync.Mutex
		stats   []workspace.StatRow
	)
	recordStatInfo := func(e manifest.Entry, abs string, fi os.FileInfo, mode uint32) {
		if r.DB == nil || !recordStats {
			return
		}
		if fi == nil {
			var err error
			fi, err = os.Lstat(abs)
			if err != nil || fi.Mode()&os.ModeSymlink != 0 {
				return
			}
			mode = 0o644
			if fi.Mode()&0o111 != 0 {
				mode = 0o755
			}
		}
		statsMu.Lock()
		stats = append(stats, workspace.StatRow{
			CheckoutID: r.checkoutID(),
			Path:       e.Path,
			MtimeNS:    fi.ModTime().UnixNano(),
			CtimeNS:    workspace.FileChangeTimeNS(fi),
			Size:       fi.Size(),
			Inode:      workspace.FileInode(fi),
			Mode:       mode,
			FileHash:   e.FileHash,
			Chunks:     e.Chunks,
		})
		statsMu.Unlock()
	}
	recordStat := func(e manifest.Entry, abs string) {
		recordStatInfo(e, abs, nil, 0)
	}

	// A single file larger than a batch is streamed in chunk windows so it
	// still gets pipelined coalesced range reads instead of falling off the
	// maxPrefetchBytes cap into serial per-chunk fetches.
	var normalTargets, largeTargets []materializeTarget
	for _, target := range targets {
		if plan != nil && len(plan.locs) > 0 && target.reflinkSrc == "" && !target.entry.IsSymlink() &&
			target.entry.Size > maxPrefetchBytes && len(target.entry.Chunks) > 1 {
			largeTargets = append(largeTargets, target)
		} else {
			normalTargets = append(normalTargets, target)
		}
	}

	type materializeBatch struct {
		targets     []materializeTarget
		fetchHashes []string
	}
	var (
		planLocs   map[string]chunk.Location
		firstBatch = map[string]int{}
		lastBatch  = map[string]int{}
	)
	if plan != nil {
		planLocs = plan.locs
	} else {
		planLocs = map[string]chunk.Location{}
	}
	var batches []materializeBatch
	for start := 0; start < len(normalTargets); {
		end := start
		var batchBytes int64
		for end < len(normalTargets) {
			sz := normalTargets[end].entry.Size
			if sz < 0 {
				sz = 0
			}
			if end > start && batchBytes+sz > materializeBatchBytes {
				break
			}
			batchBytes += sz
			end++
		}
		batch := materializeBatch{targets: normalTargets[start:end]}
		idx := len(batches)
		for _, target := range batch.targets {
			if target.reflinkSrc != "" || target.entry.IsSymlink() {
				continue
			}
			for _, h := range target.entry.Chunks {
				if _, ok := planLocs[h]; !ok {
					continue
				}
				if _, ok := firstBatch[h]; !ok {
					firstBatch[h] = idx
					batch.fetchHashes = append(batch.fetchHashes, h)
				}
				lastBatch[h] = idx
			}
		}
		batches = append(batches, batch)
		start = end
	}

	// Fetch the next batch while the current one is being written. The
	// previous implementation waited for every range in a 64 MiB batch, wrote
	// all files, and only then started the next fetch, leaving the network
	// idle for seconds at each batch boundary.
	type fetchResult struct {
		prefetched map[string][]byte
		err        error
	}
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()
	fetchCh := make(chan fetchResult)
	var fetchWG sync.WaitGroup
	fetchWG.Add(1)
	go func() {
		defer fetchWG.Done()
		defer close(fetchCh)
		for i := range batches {
			var (
				data map[string][]byte
				ferr error
			)
			if hashes := batches[i].fetchHashes; len(hashes) > 0 && progress != nil {
				data, ferr = r.fetchChunksBatch(fetchCtx, plan, hashes, progress)
			}
			select {
			case fetchCh <- fetchResult{prefetched: data, err: ferr}:
			case <-fetchCtx.Done():
				return
			}
			if ferr != nil {
				return
			}
		}
	}()
	fail := func(err error) error {
		cancelFetch()
		fetchWG.Wait()
		return err
	}

	var carry map[string][]byte
	for bi, batch := range batches {
		res, ok := <-fetchCh
		if !ok {
			return fail(fmt.Errorf("repo: materialize %s: fetch pipeline closed early", dir))
		}
		if res.err != nil {
			return fail(res.err)
		}
		prefetched := res.prefetched
		if cachePrefetched && len(prefetched) > 0 {
			if err := r.Cache.PutBatch(prefetched); err != nil {
				return fail(err)
			}
		}
		if len(carry) > 0 {
			if prefetched == nil {
				prefetched = make(map[string][]byte, len(carry))
			}
			for h, data := range carry {
				prefetched[h] = data
			}
		}

		g, gctx := errgroup.WithContext(ctx)
		// File creation contends heavily on directory metadata locks; 4
		// concurrent writers is much faster than the network fetch limit on
		// APFS (16 writers measured >2x slower for large clones).
		writeConc := conc
		if writeConc > 4 {
			writeConc = 4
		}
		g.SetLimit(writeConc)
		for _, target := range batch.targets {
			target := target
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				e, abs := target.entry, target.abs
				fresh := freshTargets
				if !fresh {
					if fi, statErr := os.Lstat(abs); statErr == nil {
						if fi.IsDir() {
							if err := os.RemoveAll(abs); err != nil {
								return err
							}
							fresh = true
						}
					} else if errors.Is(statErr, os.ErrNotExist) {
						fresh = true
					}
				}
				if e.IsSymlink() {
					_ = os.Remove(abs)
					return os.Symlink(e.LinkTarget, abs)
				}
				if target.reflinkSrc != "" {
					if err := workspace.CloneOrCopy(target.reflinkSrc, abs); err == nil {
						recordStat(e, abs)
						return nil
					}
				}
				mode := uint32(0o644)
				if e.Mode&0o111 != 0 {
					mode = 0o755
				}
				fi, err := r.writeBlobWithMemFreshInfo(gctx, abs, e, prefetched, fresh)
				if err != nil {
					return err
				}
				recordStatInfo(e, abs, fi, mode)
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return fail(err)
		}
		if len(lastBatch) > 0 {
			nextCarry := make(map[string][]byte)
			var carried int64
			for h, data := range prefetched {
				if last, ok := lastBatch[h]; ok && last > bi {
					if carried+int64(len(data)) > maxCarryBytes {
						continue
					}
					nextCarry[h] = data
					carried += int64(len(data))
				}
			}
			carry = nextCarry
		}
	}
	fetchWG.Wait()
	for _, target := range largeTargets {
		if err := r.materializeLargeTarget(ctx, target, plan, progress, conc, cachePrefetched, materializeLargeWindowBytes); err != nil {
			return err
		}
		recordStat(target.entry, target.abs)
	}
	if progress != nil {
		reportProgress(ctx, ProgressEvent{
			Phase:      "fetch",
			Label:      "chunks",
			DoneItems:  plan.totalItems,
			TotalItems: plan.totalItems,
			DoneBytes:  plan.totalBytes,
			TotalBytes: plan.totalBytes,
			Done:       true,
		})
	}
	if len(stats) > 0 {
		if err := r.DB.FlushStats(stats); err != nil {
			return fmt.Errorf("flush materialized stats (%d rows, checkout %q): %w", len(stats), r.checkoutID(), err)
		}
	}
	return nil
}

// materializeLargeTarget streams one file larger than a materialize batch in
// bounded chunk windows, fetching window N+1 while writing window N. Sequential
// chunks coalesce into large pack ranges, avoiding the serial per-chunk
// fallback that a single giant file would otherwise hit past maxPrefetchBytes.
func (r *Repo) materializeLargeTarget(ctx context.Context, target materializeTarget, plan *chunkFetchPlan, progress *chunkFetchProgress, conc int, cachePrefetched bool, windowBytes int64) error {
	if windowBytes <= 0 {
		windowBytes = materializeBatchBytes
	}
	e, abs := target.entry, target.abs
	if fi, err := os.Lstat(abs); err == nil && fi.IsDir() {
		if err := os.RemoveAll(abs); err != nil {
			return err
		}
	}
	chunks := e.Chunks
	avg := int64(0)
	if len(chunks) > 0 && e.Size > 0 {
		avg = e.Size / int64(len(chunks))
		if avg <= 0 {
			avg = 1
		}
	}
	type windowBounds struct {
		start, end int
	}
	var bounds []windowBounds
	for start := 0; start < len(chunks); {
		end := start
		var raw int64
		for end < len(chunks) {
			sz := avg
			if plan != nil {
				if loc, ok := plan.locs[chunks[end]]; ok && loc.RawLen > 0 {
					sz = loc.RawLen
				}
			}
			if end > start && raw+sz > windowBytes {
				break
			}
			raw += sz
			end++
		}
		bounds = append(bounds, windowBounds{start: start, end: end})
		start = end
	}

	type largeWindow struct {
		bounds      windowBounds
		fetchHashes []string
	}
	windows := make([]largeWindow, len(bounds))
	firstWindow := make(map[string]int, len(chunks))
	lastWindow := make(map[string]int, len(chunks))
	for wi, b := range bounds {
		windows[wi].bounds = b
		for idx := b.start; idx < b.end; idx++ {
			h := chunks[idx]
			if plan == nil {
				continue
			}
			if _, ok := plan.locs[h]; !ok {
				continue
			}
			if _, ok := firstWindow[h]; !ok {
				firstWindow[h] = wi
				windows[wi].fetchHashes = append(windows[wi].fetchHashes, h)
			}
			lastWindow[h] = wi
		}
	}

	tmp, err := os.CreateTemp(filepath.Dir(abs), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	tmpClosed := false
	renamed := false
	defer func() {
		if !tmpClosed {
			_ = tmp.Close()
		}
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	type fetchResult struct {
		prefetched map[string][]byte
		err        error
	}
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()
	fetchCh := make(chan fetchResult)
	var fetchWG sync.WaitGroup
	fetchWG.Add(1)
	go func() {
		defer fetchWG.Done()
		defer close(fetchCh)
		for i := range windows {
			var (
				data map[string][]byte
				ferr error
			)
			if hashes := windows[i].fetchHashes; len(hashes) > 0 && progress != nil {
				data, ferr = r.fetchChunksBatch(fetchCtx, plan, hashes, progress)
			}
			select {
			case fetchCh <- fetchResult{prefetched: data, err: ferr}:
			case <-fetchCtx.Done():
				return
			}
			if ferr != nil {
				return
			}
		}
	}()
	fail := func(err error) error {
		cancelFetch()
		fetchWG.Wait()
		return err
	}

	var carry map[string][]byte
	for wi, win := range windows {
		res, ok := <-fetchCh
		if !ok {
			return fail(fmt.Errorf("repo: materialize %s: fetch pipeline closed early", e.Path))
		}
		if res.err != nil {
			return fail(res.err)
		}
		prefetched := res.prefetched
		if cachePrefetched && len(prefetched) > 0 {
			if err := r.Cache.PutBatch(prefetched); err != nil {
				return fail(err)
			}
		}
		if len(carry) > 0 {
			if prefetched == nil {
				prefetched = make(map[string][]byte, len(carry))
			}
			for h, data := range carry {
				prefetched[h] = data
			}
		}
		for idx := win.bounds.start; idx < win.bounds.end; idx++ {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			h := chunks[idx]
			data, ok := prefetched[h]
			if !ok {
				var ferr error
				data, ferr = r.fetchChunk(ctx, h)
				if ferr != nil {
					return fail(fmt.Errorf("repo: materialize %s: %w", e.Path, ferr))
				}
			}
			if _, err := tmp.Write(data); err != nil {
				return fail(err)
			}
		}
		if len(lastWindow) > 0 {
			nextCarry := make(map[string][]byte)
			var carried int64
			for h, data := range prefetched {
				if last, ok := lastWindow[h]; ok && last > wi {
					if carried+int64(len(data)) > maxCarryBytes {
						continue
					}
					nextCarry[h] = data
					carried += int64(len(data))
				}
			}
			carry = nextCarry
		}
	}
	fetchWG.Wait()
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return err
	}
	tmpClosed = true
	mode := os.FileMode(0o644)
	if e.Mode&0o111 != 0 {
		mode = 0o755
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		return err
	}
	renamed = true
	return nil
}

func (r *Repo) writeBlob(ctx context.Context, abs string, e manifest.Entry) error {
	if err := prepareTargetPath("", abs); err != nil {
		return err
	}
	return r.writeBlobWithMem(ctx, abs, e, nil)
}

// writeBlobWithMemFresh writes a brand-new regular file directly to its final
// path when fresh is true (clone/fresh checkout), avoiding temp-file creation
// and rename syscalls per file. Existing targets still take the atomic
// temp+rename path. On any error the partially written file is removed.
func (r *Repo) writeBlobWithMemFresh(ctx context.Context, abs string, e manifest.Entry, mem map[string][]byte, fresh bool) error {
	_, err := r.writeBlobWithMemFreshInfo(ctx, abs, e, mem, fresh)
	return err
}

// writeBlobWithMemFreshInfo writes a fresh file (or delegates to the atomic
// temp+rename path when not fresh) and returns the open file's stat info so the
// caller can populate the stat cache without an extra path Lstat.
func (r *Repo) writeBlobWithMemFreshInfo(ctx context.Context, abs string, e manifest.Entry, mem map[string][]byte, fresh bool) (os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !fresh {
		return nil, r.writeBlobWithMem(ctx, abs, e, mem)
	}
	mode := os.FileMode(0o644)
	if e.Mode&0o111 != 0 {
		mode = 0o755
	}
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, r.writeBlobWithMem(ctx, abs, e, mem)
		}
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(abs)
		}
	}()
	for _, hash := range e.Chunks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, exists := mem[hash]
		if !exists {
			data, err = r.fetchChunk(ctx, hash)
			if err != nil {
				return nil, fmt.Errorf("repo: materialize %s: %w", e.Path, err)
			}
		}
		if _, err := f.Write(data); err != nil {
			return nil, err
		}
	}
	fi, statErr := f.Stat()
	if statErr != nil || fi.Mode().Perm() != mode {
		if err := f.Chmod(mode); err != nil {
			return nil, err
		}
		if statErr == nil {
			// Chmod updates ctime; refresh the returned stat metadata so the
			// caller's stat-cache row matches disk.
			if fi2, err := f.Stat(); err == nil {
				fi = fi2
			}
		}
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	ok = true
	if statErr != nil {
		return nil, nil
	}
	return fi, nil
}

// writeBlobWithMem writes a file whose parent directory and target path have
// already been prepared by the caller.
func (r *Repo) writeBlobWithMem(ctx context.Context, abs string, e manifest.Entry, mem map[string][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name)
		}
	}()

	for _, hash := range e.Chunks {
		if err := ctx.Err(); err != nil {
			_ = tmp.Close()
			return err
		}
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
	if err := os.Rename(name, abs); err != nil {
		return err
	}
	renamed = true
	return nil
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

	// Compile the old matcher against the checkout's current (old snapshot)
	// view definitions before syncing the target snapshot's view files.
	oldMatcher, err := matcherFor(r.viewRoot(), r.Info.View)
	if err != nil {
		return err
	}
	oldViewDefs, oldViewPaths, err := r.viewDefsFromManifest(ctx, oldManifest)
	if err != nil {
		return err
	}
	newViewDefs, _, err := r.viewDefsFromManifest(ctx, newManifest)
	if err != nil {
		return err
	}
	oldViewHashes := viewDefHashes(oldViewDefs)
	effectiveViews, err := r.effectiveViewDefContents(ctx, r.Dir, newViewDefs, oldViewHashes)
	if err != nil {
		return err
	}
	newMatcher, err := compileViewMatcherFromContents(spec, effectiveViews)
	if err != nil {
		return err // validate target view spec before mutating disk
	}
	if err := r.syncViewDefs(ctx, r.Dir, newViewDefs, oldViewPaths, oldViewHashes); err != nil {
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
	// The effective scope can change not only when ViewSpec changes but also
	// when tracked .furl/views definitions differ between snapshots.
	viewDefsChanged := !reflect.DeepEqual(oldViewHashes, viewDefHashes(newViewDefs))
	scopeChanged := !reflect.DeepEqual(r.Info.View, spec) || viewDefsChanged
	if oldMatcher.IsFull() && newMatcher.IsFull() {
		scopeChanged = false
	}
	var prune []string
	var newlyIncluded []manifest.Entry
	if scopeChanged {
		newEntries, err := manifest.EntriesSealed(ctx, r.Content, newManifest, r.Cipher)
		if err != nil {
			return err
		}
		keepSet := make(map[string]struct{}, len(newEntries))
		for _, e := range newEntries {
			if newMatcher.Match(e.Path) || isViewDefPath(e.Path) {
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
			if isViewDefPath(e.Path) {
				continue
			}
			if oldMatcher.Match(e.Path) {
				prune = append(prune, e.Path)
			}
		}
		for _, e := range newEntries {
			if isViewDefPath(e.Path) {
				continue
			}
			if newMatcher.Match(e.Path) && !oldMatcher.Match(e.Path) {
				newlyIncluded = append(newlyIncluded, e)
			}
		}
	}
	for _, c := range changes {
		if c.Kind == manifest.ChangeDeleted {
			if isViewDefPath(c.Path) {
				continue // reconciled by syncViewDefs
			}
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
	queued := make(map[string]struct{}, len(changes)+len(newlyIncluded))
	addWrite := func(e manifest.Entry) {
		if isViewDefPath(e.Path) {
			return // already synced as checkout metadata
		}
		if _, dup := queued[e.Path]; dup {
			return
		}
		queued[e.Path] = struct{}{}
		toWrite = append(toWrite, e)
	}
	for _, c := range changes {
		switch c.Kind {
		case manifest.ChangeAdded, manifest.ChangeModified:
			if newMatcher.Match(c.New.Path) {
				addWrite(*c.New)
			}
		}
	}
	for _, e := range newlyIncluded {
		addWrite(e)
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
