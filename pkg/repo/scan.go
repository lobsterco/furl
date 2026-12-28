package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/view"
)

// StatusEntry is one reported working-tree state.
type StatusEntry struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

// Status values.
const (
	StatusAdded     = "added"
	StatusDeleted   = "deleted"
	StatusModified  = "modified"
	StatusCollision = "collision"
)

type scanResult struct {
	entries          []manifest.Entry
	changes          []StatusEntry
	fileChanges      []manifest.FileChange
	collisions       []string
	addedOutsideView []string
	knownChunks      map[string]struct{}
}

const scanStreamBatch = 256

type scanBatch[T any] struct {
	items []T
}

type scanBatchPool[T any] struct {
	pool sync.Pool
}

func (p *scanBatchPool[T]) get() *scanBatch[T] {
	if v := p.pool.Get(); v != nil {
		b := v.(*scanBatch[T])
		b.items = b.items[:0]
		return b
	}
	return &scanBatch[T]{items: make([]T, 0, scanStreamBatch)}
}

func (p *scanBatchPool[T]) put(b *scanBatch[T]) {
	if b == nil || cap(b.items) != scanStreamBatch {
		return
	}
	clear(b.items)
	b.items = b.items[:0]
	p.pool.Put(b)
}

var (
	scanEntryBatchPool scanBatchPool[manifest.Entry]
	scanStatBatchPool  scanBatchPool[workspace.StatRow]
	scanFSBatchPool    scanBatchPool[scanFSEntry]
)

// IsIgnored reports whether a repo-relative path (file or directory) is ignored
// by the active .furlignore, .gitignore, and global exclude rules.
func (r *Repo) IsIgnored(relPath string) (bool, error) {
	cfg := r.Config()
	respectGit := r.Cfg.ShouldRespectGitignore() && cfg.RespectGitignore
	ignore, err := manifest.LoadIgnoreTree(manifest.IgnoreOptions{
		CheckoutDir:      r.Dir,
		RepoRoot:         r.RepoRoot,
		RespectGitignore: respectGit,
		GlobalIgnoreFile: furlconfig.GlobalIgnorePath(),
		GitExcludesFile:  cfg.GitExcludesFile,
		GitRoot:          furlconfig.FindEnclosingGitRoot(r.RepoRoot),
		GitCommonDir:     furlconfig.FindEnclosingGitCommonDir(r.RepoRoot),
	})
	if err != nil {
		return false, err
	}
	rel := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(relPath)), "./")
	rel = strings.TrimSuffix(rel, "/")
	if rel == "" || rel == "." {
		return false, nil
	}
	if abs, err := safeJoinRepo(r.Dir, rel); err == nil {
		if fi, statErr := os.Lstat(abs); statErr == nil && fi.IsDir() {
			return ignore.MatchDir(rel), nil
		}
	}
	return ignore.Match(rel), nil
}

// scan walks the working tree, reconciles it against the head manifest while
// honouring the checkout's sparse scope, and (when w is non-nil) stages new
// chunk data. When filterPaths is non-empty, only paths matching filterPaths
// are included as changes; all other paths carry forward unchanged from HEAD.
//
// The three inputs (working tree, parent manifest, stat cache) are all yielded
// in byte-wise path order and merged as streams: no full parent entry slice,
// parent path map, or stat-cache map is materialized. For status scans,
// manifest leaf pages that cannot affect the active view or path filter are
// skipped sequentially, while on-disk paths still resolve their parent entry
// lazily so collision and unchanged semantics stay exact.
func (r *Repo) scan(ctx context.Context, w *chunk.PackWriter, filterPaths []string, needEntries, overwriteUnmaterialized, collectFileChanges bool) (*scanResult, error) {
	if collectFileChanges {
		needEntries = true
	}
	head, err := r.HeadManifest(ctx)
	if err != nil {
		return nil, err
	}
	matchesFilter := func(p string) bool {
		if len(filterPaths) == 0 {
			return true
		}
		for _, fp := range filterPaths {
			if pathMatchesArg(fp, p) {
				return true
			}
		}
		return false
	}
	// Status queries with a path filter do not need to carry forward entries
	// outside that scope or descend into unrelated directories.
	pruneToFilters := len(filterPaths) > 0 && !needEntries
	if w != nil {
		needEntries = true
	}
	filterAllowsDir := func(dir string) bool {
		if !pruneToFilters || dir == "" {
			return true
		}
		for _, fp := range filterPaths {
			fp = strings.TrimSuffix(fp, "/")
			if fp == "" {
				return true
			}
			if idx := strings.IndexAny(fp, "*?"); idx >= 0 {
				prefix := fp[:idx]
				if slash := strings.LastIndexByte(prefix, '/'); slash >= 0 {
					prefix = prefix[:slash]
				} else {
					prefix = ""
				}
				if prefix == "" || dir == prefix || strings.HasPrefix(dir, prefix+"/") || strings.HasPrefix(prefix, dir+"/") {
					return true
				}
				continue
			}
			if dir == fp || strings.HasPrefix(fp, dir+"/") || strings.HasPrefix(dir, fp+"/") {
				return true
			}
		}
		return false
	}

	matcher, err := r.Matcher()
	if err != nil {
		return nil, err
	}
	cfg := r.Config()
	respectGit := r.Cfg.ShouldRespectGitignore() && cfg.RespectGitignore
	ignore, err := manifest.LoadIgnoreTree(manifest.IgnoreOptions{
		CheckoutDir:      r.Dir,
		RepoRoot:         r.RepoRoot,
		RespectGitignore: respectGit,
		GlobalIgnoreFile: furlconfig.GlobalIgnorePath(),
		GitExcludesFile:  cfg.GitExcludesFile,
		GitRoot:          furlconfig.FindEnclosingGitRoot(r.RepoRoot),
		GitCommonDir:     furlconfig.FindEnclosingGitCommonDir(r.RepoRoot),
	})
	if err != nil {
		return nil, err
	}

	var knownChunks map[string]struct{}
	if w != nil {
		knownChunks, err = r.DB.KnownChunks()
		if err != nil {
			return nil, err
		}
	}

	overrides := make(map[string]workspace.ManifestOverride, len(r.Info.PendingOverrides))
	overridePaths := make([]string, 0, len(r.Info.PendingOverrides))
	for _, ov := range r.Info.PendingOverrides {
		if matchesFilter(ov.Path) {
			overrides[ov.Path] = ov
			overridePaths = append(overridePaths, ov.Path)
		}
	}

	var skipLeaf func(manifest.PageRef) bool
	if !needEntries {
		skipLeaf = func(p manifest.PageRef) bool {
			first, last := p.FirstPath, p.LastPath
			if len(filterPaths) > 0 && !filterPathsMayMatchRange(filterPaths, first, last) {
				return true
			}
			if !matcher.MayMatchRange(first, last) && !rangeContainsAnyPath(overridePaths, first, last) {
				return true
			}
			return false
		}
	}

	scanCtx, cancelScan := context.WithCancel(ctx)
	var prodWG sync.WaitGroup
	var stopOnce sync.Once
	stopProducers := func() {
		stopOnce.Do(func() {
			cancelScan()
			prodWG.Wait()
		})
	}
	defer stopProducers()

	entries := manifest.NewEntryStream(scanCtx, r.Content, head, r.Cipher, skipLeaf)
	entryCh := make(chan *scanBatch[manifest.Entry], 4)
	prodWG.Add(1)
	go func() {
		defer prodWG.Done()
		defer close(entryCh)
		batch := scanEntryBatchPool.get()
		for entries.Next() {
			batch.items = append(batch.items, entries.Entry())
			if len(batch.items) == cap(batch.items) {
				select {
				case entryCh <- batch:
					batch = scanEntryBatchPool.get()
				case <-scanCtx.Done():
					scanEntryBatchPool.put(batch)
					return
				}
			}
		}
		if len(batch.items) > 0 {
			select {
			case entryCh <- batch:
			case <-scanCtx.Done():
				scanEntryBatchPool.put(batch)
			}
		} else {
			scanEntryBatchPool.put(batch)
		}
	}()
	parent := &entryCursor{ch: entryCh, stream: entries, pool: &scanEntryBatchPool}

	// Prefetch local caches before opening the stat stream. The stream reads
	// the checkout's stat snapshot + log into memory at open time.
	var statStream *workspace.StatStream
	if w == nil {
		statStream, err = r.DB.OpenStatStreamSlim(r.checkoutID())
	} else {
		statStream, err = r.DB.OpenStatStream(r.checkoutID())
	}
	if err != nil {
		return nil, err
	}
	statCh := make(chan *scanBatch[workspace.StatRow], 4)
	statErrCh := make(chan error, 1)
	prodWG.Add(1)
	go func() {
		defer prodWG.Done()
		var batch *scanBatch[workspace.StatRow]
		defer func() {
			scanStatBatchPool.put(batch)
			if err := statStream.Err(); err != nil {
				select {
				case statErrCh <- err:
				default:
				}
			}
			_ = statStream.Close()
			close(statCh)
		}()
		batch = scanStatBatchPool.get()
		for statStream.Next() {
			batch.items = append(batch.items, statStream.Row())
			if len(batch.items) == cap(batch.items) {
				sent := batch
				batch = nil
				select {
				case statCh <- sent:
					batch = scanStatBatchPool.get()
				case <-scanCtx.Done():
					scanStatBatchPool.put(sent)
					return
				}
			}
		}
		if len(batch.items) > 0 {
			sent := batch
			batch = nil
			select {
			case statCh <- sent:
			case <-scanCtx.Done():
				scanStatBatchPool.put(sent)
			}
		}
	}()
	stats := workspace.NewStatBuffer()
	stat := &statCursor{ch: statCh, errCh: statErrCh, stream: statStream, pool: &scanStatBatchPool}

	out := &scanWorkerOut{collectFileChanges: collectFileChanges}
	if needEntries && len(filterPaths) == 0 && head != nil && head.TotalFiles > 0 {
		// TotalFiles is advisory metadata from a possibly corrupt/hostile root
		// manifest; cap the preallocation hint so a bogus count cannot OOM.
		capHint := head.TotalFiles
		if capHint > 1<<16 {
			capHint = 1 << 16
		}
		out.entries = make([]manifest.Entry, 0, capHint+len(overrides))
	}
	handleParentOnly := func(e manifest.Entry) {
		if !matchesFilter(e.Path) {
			if needEntries {
				out.entries = append(out.entries, e)
			}
			return
		}
		if matcher.Match(e.Path) {
			out.changes = append(out.changes, StatusEntry{Path: e.Path, Status: StatusDeleted})
			if out.collectFileChanges {
				appendDeletedChange(out, e)
			}
			return
		}
		if ov, has := overrides[e.Path]; has {
			delete(overrides, e.Path)
			if ov.Deleted {
				out.changes = append(out.changes, StatusEntry{Path: e.Path, Status: StatusDeleted})
				if out.collectFileChanges {
					appendDeletedChange(out, e)
				}
				return
			}
			overrideEntry := entryFromOverride(ov)
			if needEntries {
				out.entries = append(out.entries, overrideEntry)
			}
			out.changes = append(out.changes, StatusEntry{Path: e.Path, Status: StatusModified})
			if out.collectFileChanges {
				appendModifiedChange(out, e, overrideEntry)
			}
			return
		}
		if needEntries {
			out.entries = append(out.entries, e)
		}
	}

	// parentContainsDir is called for every directory that ignore rules would
	// prune. Memoize the manifest prefix lookups (and short-circuit descendants
	// of a directory already known to contain no tracked paths) so an ignored
	// tree with many subdirectories does not decode manifest leaves repeatedly.
	parentPrefixCache := make(map[string]bool)
	parentContainsDir := func(dir string) (bool, error) {
		// Walk top-down, querying the first unknown ancestor. A negative result
		// for `ignored/` proves every nested directory below it is untracked,
		// so only one manifest prefix lookup is needed for a whole ignored tree.
		start := 0
		for {
			cut := strings.IndexByte(dir[start:], '/')
			end := len(dir)
			if cut >= 0 {
				end = start + cut
			}
			p := dir[:end]
			if p != "" {
				if tracked, ok := parentPrefixCache[p]; ok {
					if !tracked {
						return false, nil
					}
				} else {
					var match func(string) bool
					if pruneToFilters {
						match = matchesFilter
					}
					tracked, err := manifest.HasPathPrefixMatchingSealed(scanCtx, r.Content, head, p+"/", r.Cipher, match)
					if err != nil {
						return false, err
					}
					parentPrefixCache[p] = tracked
					if !tracked {
						return false, nil
					}
				}
			}
			if cut < 0 {
				break
			}
			start = end + 1
		}
		return true, nil
	}
	dirWalkCache, cacheErr := r.DB.LoadDirWalk()
	if cacheErr != nil {
		dirWalkCache = map[string]workspace.DirWalkEntry{}
	}
	walker := newScanWalker(scanCtx, scanWalkOptions{
		rootDir:           r.Dir,
		rootScope:         ignore.RootScope(),
		pruneToFilters:    pruneToFilters,
		matchesFilter:     matchesFilter,
		filterAllowsDir:   filterAllowsDir,
		parentContainsDir: parentContainsDir,
		dirCache:          dirWalkCache,
	})
	defer func() {
		stopProducers()
		walker.pruneDirCache()
		if walker.dirCacheDirty {
			_ = r.DB.SaveDirWalk(walker.dirCache)
		}
	}()
	fsCh := make(chan *scanBatch[scanFSEntry], 4)
	prodWG.Add(1)
	go func() {
		defer prodWG.Done()
		defer close(fsCh)
		batch := scanFSBatchPool.get()
		for {
			fe, ok := walker.Next()
			if !ok {
				break
			}
			batch.items = append(batch.items, fe)
			if len(batch.items) == cap(batch.items) {
				select {
				case fsCh <- batch:
					batch = scanFSBatchPool.get()
				case <-scanCtx.Done():
					scanFSBatchPool.put(batch)
					return
				}
			}
		}
		if len(batch.items) > 0 {
			select {
			case fsCh <- batch:
			case <-scanCtx.Done():
				scanFSBatchPool.put(batch)
			}
		} else {
			scanFSBatchPool.put(batch)
		}
	}()
	fs := &fsCursor{ch: fsCh, walker: walker, pool: &scanFSBatchPool}

	type scanPending struct {
		rel       string
		dirAbs    string
		name      string
		meta      scanFileMeta
		cached    workspace.StatRow
		hasCached bool
		parent    manifest.Entry
		inParent  bool
	}
	const scanReadBatch = 128
	// Opening/hashing files saturates directory metadata locks quickly; 4
	// workers is the measured sweet spot on APFS (16 workers regressed badly),
	// while 2-4 workers still overlap opens/reads on slower filesystems.
	// repo.json perf.scan_read_workers overrides this per machine.
	readWorkers := r.PerfConfig().ScanReadWorkers
	if readWorkers <= 0 {
		readWorkers = 4
	}
	if readWorkers > runtime.GOMAXPROCS(0) {
		readWorkers = runtime.GOMAXPROCS(0)
	}
	if readWorkers < 1 {
		readWorkers = 1
	}
	var pending []scanPending
	pending = make([]scanPending, 0, scanReadBatch)
	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		type scanResult struct {
			entry manifest.Entry
			row   *workspace.StatRow
		}
		results := make([]scanResult, len(pending))
		err := runScanPendingBatch(scanCtx, readWorkers, len(pending), func(fctx context.Context, i int) error {
			j := pending[i]
			var cachedPtr *workspace.StatRow
			if j.hasCached {
				c := j.cached
				cachedPtr = &c
			}
			entry, row, err := r.scanFileEntry(fctx, j.rel, j.dirAbs, j.name, j.meta, nil, cachedPtr, nil)
			if err != nil {
				return err
			}
			results[i] = scanResult{entry: entry, row: row}
			return nil
		})
		if err != nil {
			return err
		}
		for i := range pending {
			j := pending[i]
			res := results[i]
			if res.row != nil {
				stats.Add(*res.row)
			}
			recordScannedEntryWithParent(j.rel, res.entry, j.parent, j.inParent, matcher, needEntries, overwriteUnmaterialized, out)
		}
		pending = pending[:0]
		return nil
	}

	for {
		fe, ok, ferr := fs.next()
		if ferr != nil {
			return nil, ferr
		}
		if !ok {
			break
		}
		rel := fe.rel
		parentEntry, inParent, err := parent.parentFor(rel, handleParentOnly)
		if err != nil {
			return nil, err
		}
		if fe.ignored && !inParent {
			continue
		}
		cached, hasCached, err := stat.rowFor(rel)
		if err != nil {
			return nil, err
		}
		var cachedPtr *workspace.StatRow
		if hasCached {
			cachedPtr = &cached
		}
		meta, err := fe.de.fileMeta(fe.dirAbs, fe.name)
		if err != nil {
			return nil, err
		}
		if w == nil && !meta.isSymlink && !scanStatMatches(cachedPtr, meta) {
			if _, has := overrides[rel]; has {
				delete(overrides, rel)
			}
			pending = append(pending, scanPending{
				rel:       rel,
				dirAbs:    fe.dirAbs,
				name:      fe.name,
				meta:      meta,
				cached:    cached,
				hasCached: hasCached,
				parent:    parentEntry,
				inParent:  inParent,
			})
			if len(pending) == scanReadBatch {
				if err := flushPending(); err != nil {
					return nil, err
				}
			}
			continue
		}
		entry, statRow, err := r.scanFileEntry(ctx, rel, fe.dirAbs, fe.name, meta, w, cachedPtr, knownChunks)
		if err != nil {
			return nil, err
		}
		if statRow != nil {
			stats.Add(*statRow)
		}
		if _, has := overrides[rel]; has {
			delete(overrides, rel)
		}
		recordScannedEntryWithParent(rel, entry, parentEntry, inParent, matcher, needEntries, overwriteUnmaterialized, out)
	}
	if err := flushPending(); err != nil {
		return nil, err
	}

	// Drain parent-only entries after the filesystem stream ends.
	for {
		pe, ok, err := parent.peek()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		parent.next()
		handleParentOnly(pe)
	}
	// Carry forward brand-new unmaterialized files brought from another branch.
	for _, ov := range overrides {
		if ov.Deleted {
			continue
		}
		overrideEntry := entryFromOverride(ov)
		if needEntries {
			out.entries = append(out.entries, overrideEntry)
		}
		out.changes = append(out.changes, StatusEntry{Path: ov.Path, Status: StatusAdded})
		if out.collectFileChanges {
			appendAddedChange(out, overrideEntry)
		}
	}

	stopProducers()
	if rows := stats.Rows(); len(rows) > 0 {
		if err := r.DB.FlushStats(rows); err != nil {
			return nil, err
		}
	}

	res := &scanResult{
		entries:          out.entries,
		changes:          out.changes,
		fileChanges:      out.fileChanges,
		collisions:       out.collisions,
		addedOutsideView: out.addedOutsideView,
		knownChunks:      knownChunks,
	}
	sort.Slice(res.changes, func(i, j int) bool { return res.changes[i].Path < res.changes[j].Path })
	if collectFileChanges {
		sort.Slice(res.fileChanges, func(i, j int) bool { return res.fileChanges[i].Path < res.fileChanges[j].Path })
	}
	sort.Slice(res.collisions, func(i, j int) bool { return res.collisions[i] < res.collisions[j] })
	if needEntries {
		sort.Slice(res.entries, func(i, j int) bool { return res.entries[i].Path < res.entries[j].Path })
	}
	return res, nil
}

// runScanPendingBatch runs run(ctx, i) for i in [0,total) with at most
// workers concurrent goroutines. It always reports context cancellation from
// the parent context even when workers exit via the top-of-loop check, so a
// canceled scan can never return partially-populated results as success.
func runScanPendingBatch(ctx context.Context, workers, total int, run func(context.Context, int) error) error {
	if total == 0 {
		return nil
	}
	if workers > total {
		workers = total
	}
	if workers <= 1 || total == 1 {
		for i := 0; i < total; i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := run(ctx, i); err != nil {
				return err
			}
		}
		return nil
	}
	batchCtx, cancel := context.WithCancel(ctx)
	var next atomic.Int64
	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if batchCtx.Err() != nil {
					return
				}
				i := int(next.Add(1)) - 1
				if i >= total {
					return
				}
				if err := run(batchCtx, i); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	cancel()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// entryCursor iterates the parent manifest batches in path order, keeping
// lookahead for the sorted merge.
type entryCursor struct {
	ch     <-chan *scanBatch[manifest.Entry]
	batch  *scanBatch[manifest.Entry]
	idx    int
	stream *manifest.EntryStream
	pool   *scanBatchPool[manifest.Entry]
	cur    manifest.Entry
	valid  bool
	done   bool
}

func (c *entryCursor) peek() (manifest.Entry, bool, error) {
	if c.valid {
		return c.cur, true, nil
	}
	if c.done {
		return manifest.Entry{}, false, nil
	}
	for {
		if c.batch != nil && c.idx < len(c.batch.items) {
			c.cur = c.batch.items[c.idx]
			c.idx++
			c.valid = true
			return c.cur, true, nil
		}
		if c.batch != nil {
			c.pool.put(c.batch)
			c.batch = nil
		}
		batch, ok := <-c.ch
		if !ok {
			c.done = true
			if err := c.stream.Err(); err != nil {
				return manifest.Entry{}, false, err
			}
			return manifest.Entry{}, false, nil
		}
		c.batch = batch
		c.idx = 0
	}
}

func (c *entryCursor) next() { c.valid = false }

// parentFor advances the merged parent stream to rel, handing any parent-only
// entries strictly before rel to handle (deletions, carry-forward, overrides).
// If rel falls in a manifest leaf skipped by the sequential stream, it is
// resolved lazily so on-disk paths outside the view still see their parent.
func (c *entryCursor) parentFor(rel string, handle func(manifest.Entry)) (manifest.Entry, bool, error) {
	for {
		pe, ok, err := c.peek()
		if err != nil {
			return manifest.Entry{}, false, err
		}
		if !ok {
			break
		}
		if pe.Path < rel {
			c.next()
			handle(pe)
			continue
		}
		if pe.Path == rel {
			c.next()
			return pe, true, nil
		}
		break
	}
	if c.stream.CouldBeSkipped(rel) {
		e, ok, err := c.stream.Lookup(rel)
		if err != nil {
			return manifest.Entry{}, false, err
		}
		if ok {
			return e, true, nil
		}
	}
	return manifest.Entry{}, false, nil
}

// fsCursor consumes batches from the sorted filesystem walker producer.
type fsCursor struct {
	ch     <-chan *scanBatch[scanFSEntry]
	batch  *scanBatch[scanFSEntry]
	idx    int
	walker *scanWalker
	pool   *scanBatchPool[scanFSEntry]
	done   bool
}

func (c *fsCursor) next() (scanFSEntry, bool, error) {
	if c.done {
		return scanFSEntry{}, false, nil
	}
	for {
		if c.batch != nil && c.idx < len(c.batch.items) {
			fe := c.batch.items[c.idx]
			c.idx++
			if c.idx == len(c.batch.items) {
				c.pool.put(c.batch)
				c.batch = nil
			}
			return fe, true, nil
		}
		if c.batch != nil {
			c.pool.put(c.batch)
			c.batch = nil
		}
		batch, ok := <-c.ch
		if !ok {
			c.done = true
			if err := c.walker.Err(); err != nil {
				return scanFSEntry{}, false, err
			}
			return scanFSEntry{}, false, nil
		}
		c.batch = batch
		c.idx = 0
	}
}

// statCursor streams stat-cache rows in primary-key (path) order to match the
// sorted filesystem walk.
type statCursor struct {
	ch     <-chan *scanBatch[workspace.StatRow]
	batch  *scanBatch[workspace.StatRow]
	idx    int
	errCh  <-chan error
	stream *workspace.StatStream
	pool   *scanBatchPool[workspace.StatRow]
	cur    workspace.StatRow
	valid  bool
	done   bool
	err    error
}

func (c *statCursor) rowFor(rel string) (workspace.StatRow, bool, error) {
	if c.err != nil {
		return workspace.StatRow{}, false, c.err
	}
	for {
		if !c.valid {
			if c.done {
				return workspace.StatRow{}, false, nil
			}
			if c.batch == nil || c.idx >= len(c.batch.items) {
				if c.batch != nil {
					c.pool.put(c.batch)
					c.batch = nil
				}
				batch, ok := <-c.ch
				if !ok {
					c.done = true
					select {
					case err := <-c.errCh:
						if err != nil {
							c.err = err
							return workspace.StatRow{}, false, err
						}
					default:
					}
					return workspace.StatRow{}, false, nil
				}
				c.batch = batch
				c.idx = 0
				if len(batch.items) == 0 {
					c.pool.put(c.batch)
					c.batch = nil
					continue
				}
			}
			c.cur = c.batch.items[c.idx]
			c.idx++
			c.valid = true
		}
		if c.cur.Path < rel {
			c.valid = false
			continue
		}
		if c.cur.Path == rel {
			row := c.cur
			c.valid = false
			return row, true, nil
		}
		return workspace.StatRow{}, false, nil
	}
}

func rangeContainsAnyPath(paths []string, first, last string) bool {
	if first > last {
		return true
	}
	for _, p := range paths {
		if first <= p && p <= last {
			return true
		}
	}
	return false
}

func entryFromOverride(ov workspace.ManifestOverride) manifest.Entry {
	return manifest.Entry{
		Path:       ov.Path,
		Kind:       ov.Kind,
		Mode:       ov.Mode,
		Size:       ov.Size,
		FileHash:   ov.FileHash,
		Chunks:     ov.Chunks,
		LinkTarget: ov.LinkTarget,
	}
}

type scanWorkerOut struct {
	entries            []manifest.Entry
	changes            []StatusEntry
	fileChanges        []manifest.FileChange
	collectFileChanges bool
	collisions         []string
	addedOutsideView   []string
}

func appendAddedChange(out *scanWorkerOut, entry manifest.Entry) {
	e := entry
	out.fileChanges = append(out.fileChanges, manifest.FileChange{Path: e.Path, Kind: manifest.ChangeAdded, New: &e})
}

func appendDeletedChange(out *scanWorkerOut, entry manifest.Entry) {
	e := entry
	out.fileChanges = append(out.fileChanges, manifest.FileChange{Path: e.Path, Kind: manifest.ChangeDeleted, Old: &e})
}

func appendModifiedChange(out *scanWorkerOut, oldEntry, newEntry manifest.Entry) {
	if !manifest.EntriesDiffer(oldEntry, newEntry) {
		return
	}
	o, n := oldEntry, newEntry
	out.fileChanges = append(out.fileChanges, manifest.FileChange{Path: o.Path, Kind: manifest.ChangeModified, Old: &o, New: &n})
}

func recordScannedEntry(
	rel string,
	entry manifest.Entry,
	parentByPath map[string]manifest.Entry,
	matcher *view.Matcher,
	needEntries, overwriteUnmaterialized bool,
	out *scanWorkerOut,
) {
	parent, inParent := parentByPath[rel]
	recordScannedEntryWithParent(rel, entry, parent, inParent, matcher, needEntries, overwriteUnmaterialized, out)
}

func recordScannedEntryWithParent(
	rel string,
	entry manifest.Entry,
	parent manifest.Entry,
	inParent bool,
	matcher *view.Matcher,
	needEntries, overwriteUnmaterialized bool,
	out *scanWorkerOut,
) {
	materialized := matcher.Match(rel)
	if inParent && !materialized {
		if parent.FileHash != entry.FileHash || parent.NormalizedKind() != entry.NormalizedKind() {
			out.collisions = append(out.collisions, rel)
			out.changes = append(out.changes, StatusEntry{Path: rel, Status: StatusCollision})
			if needEntries {
				final := parent
				if overwriteUnmaterialized {
					final = entry
				}
				out.entries = append(out.entries, final)
				if out.collectFileChanges {
					appendModifiedChange(out, parent, final)
				}
			}
			return
		}
		if needEntries {
			out.entries = append(out.entries, parent)
		}
		return
	}

	if !inParent {
		out.changes = append(out.changes, StatusEntry{Path: rel, Status: StatusAdded})
		if !materialized {
			out.addedOutsideView = append(out.addedOutsideView, rel)
		}
		if out.collectFileChanges {
			appendAddedChange(out, entry)
		}
	} else {
		if parent.FileHash != entry.FileHash || parent.NormalizedKind() != entry.NormalizedKind() || parent.Mode != entry.Mode {
			out.changes = append(out.changes, StatusEntry{Path: rel, Status: StatusModified})
		}
		if out.collectFileChanges {
			appendModifiedChange(out, parent, entry)
		}
	}
	if needEntries {
		out.entries = append(out.entries, entry)
	}
}

// scanFileEntry resolves one working-tree file for the sorted scan. It reuses
// the stat cache row when disk metadata matches; when staging (w != nil), it
// verifies cached chunks are already known in the writer or local indexes and
// otherwise re-reads the file to stage missing chunks. When w == nil it hashes
// uncached files and buffers a stat row.
func scanStatMatches(cached *workspace.StatRow, meta scanFileMeta) bool {
	return cached != nil && cached.MtimeNS == meta.mtimeNS && cached.CtimeNS == meta.ctimeNS &&
		cached.Size == meta.size && cached.Inode == meta.inode && cached.Mode == meta.mode
}

func (r *Repo) scanFileEntry(
	ctx context.Context,
	rel, dirAbs, name string,
	meta scanFileMeta,
	w *chunk.PackWriter,
	cached *workspace.StatRow,
	knownChunks map[string]struct{},
) (manifest.Entry, *workspace.StatRow, error) {
	mode := meta.mode
	if meta.isSymlink {
		target, err := os.Readlink(filepath.Join(dirAbs, name))
		if err != nil {
			return manifest.Entry{}, nil, err
		}
		sum := chunk.HashBytes([]byte(target))
		return manifest.Entry{
			Path:       rel,
			Kind:       "symlink",
			Mode:       0,
			Size:       0,
			FileHash:   chunk.Hex(sum),
			LinkTarget: target,
		}, nil, nil
	}

	mtime := meta.mtimeNS
	ctime := meta.ctimeNS
	size := meta.size
	inode := meta.inode

	if cached != nil && cached.MtimeNS == mtime && cached.CtimeNS == ctime && cached.Size == size && cached.Inode == inode && cached.Mode == mode {
		if w == nil {
			// Status only compares FileHash/Kind/Mode; skip chunk parsing.
			return manifest.Entry{
				Path:     rel,
				Kind:     "file",
				Mode:     mode,
				Size:     size,
				FileHash: cached.FileHash,
			}, nil, nil
		}
		cachedChunks := cached.Chunks
		allKnown := true
		for _, h := range cachedChunks {
			if w.Has(h) {
				continue
			}
			if _, ok := knownChunks[h]; !ok {
				allKnown = false
				break
			}
		}
		if allKnown {
			return entryFromCache(cached, rel, mode, size, cachedChunks), nil, nil
		}
		// The stat cache knows chunk hashes, but a previous `furl status`
		// computed them without staging bytes. Re-read to stage chunks.
	}

	if err := ctx.Err(); err != nil {
		return manifest.Entry{}, nil, err
	}
	f, err := os.Open(filepath.Join(dirAbs, name))
	if err != nil {
		return manifest.Entry{}, nil, err
	}
	defer f.Close()

	var hashes []string
	sink := func(hash [32]byte, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		h := chunk.Hex(hash)
		hashes = append(hashes, h)
		if w == nil {
			return nil
		}
		if w.Has(h) {
			return nil
		}
		if knownChunks != nil {
			if _, ok := knownChunks[h]; ok {
				return nil
			}
		}
		return w.Add(hash, raw)
	}
	fileHash, total, err := chunk.ChunkReader(f, r.chunkOptions(), sink)
	if err != nil {
		return manifest.Entry{}, nil, err
	}
	fileHashHex := chunk.Hex(fileHash)
	statSize := total
	if w != nil {
		statSize = size
	}
	row := workspace.StatRow{
		CheckoutID: r.checkoutID(),
		Path:       rel,
		MtimeNS:    mtime,
		CtimeNS:    ctime,
		Size:       statSize,
		Inode:      inode,
		Mode:       mode,
		FileHash:   fileHashHex,
		Chunks:     hashes,
	}
	if w != nil && total != size {
		return manifest.Entry{}, nil, fmt.Errorf("repo: %s changed while scanning", rel)
	}
	return manifest.Entry{
		Path:     rel,
		Kind:     "file",
		Mode:     mode,
		Size:     statSize,
		FileHash: fileHashHex,
		Chunks:   hashes,
	}, &row, nil
}

// entryForFile builds a manifest entry, reusing the stat cache when the file
// is unchanged since the last scan.
func (r *Repo) entryForFile(
	ctx context.Context,
	rel, abs string,
	w *chunk.PackWriter,
	stats *workspace.StatBuffer,
	cachedStats map[string]workspace.StatRow,
	knownChunks map[string]struct{},
) (manifest.Entry, error) {
	info, err := os.Lstat(abs)
	if err != nil {
		return manifest.Entry{}, err
	}
	mode := uint32(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}

	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(abs)
		if err != nil {
			return manifest.Entry{}, err
		}
		sum := chunk.HashBytes([]byte(target))
		return manifest.Entry{
			Path:       rel,
			Kind:       "symlink",
			Mode:       0,
			Size:       0,
			FileHash:   chunk.Hex(sum),
			LinkTarget: target,
		}, nil
	}

	mtime := info.ModTime().UnixNano()
	ctime := workspace.FileChangeTimeNS(info)
	size := info.Size()
	inode := workspace.FileInode(info)

	var (
		cached workspace.StatRow
		hasHit bool
	)
	if cachedStats != nil {
		cached, hasHit = cachedStats[rel]
	} else if row, ok, err := r.DB.GetStat(r.checkoutID(), rel); err == nil && ok {
		cached, hasHit = *row, true
	}

	chunkKnown := func(h string) (bool, error) {
		if knownChunks != nil {
			_, ok := knownChunks[h]
			return ok, nil
		}
		_, ok, err := r.DB.ChunkLocation(h)
		return ok, err
	}

	if hasHit && cached.MtimeNS == mtime && cached.CtimeNS == ctime && cached.Size == size && cached.Inode == inode && cached.Mode == mode {
		cachedChunks := cached.Chunks
		if w == nil {
			return entryFromCache(&cached, rel, mode, size, cachedChunks), nil
		}
		staged := true
		for _, h := range cachedChunks {
			if w.Has(h) {
				continue
			}
			known, err := chunkKnown(h)
			if err != nil {
				return manifest.Entry{}, err
			}
			if !known {
				staged = false
				break
			}
		}
		if staged {
			return entryFromCache(&cached, rel, mode, size, cachedChunks), nil
		}
		// The stat cache knows the chunk hashes but a previous `furl status`
		// (which does not stage) computed them without ever storing the
		// bytes. Fall through and re-read so the snapshot stays complete.
	}

	f, err := os.Open(abs)
	if err != nil {
		return manifest.Entry{}, err
	}
	defer f.Close()

	var hashes []string
	sink := func(hash [32]byte, raw []byte) error {
		h := chunk.Hex(hash)
		hashes = append(hashes, h)
		if w == nil {
			return nil
		}
		if w.Has(h) {
			return nil
		}
		known, err := chunkKnown(h)
		if err != nil {
			return err
		}
		if known {
			return nil
		}
		return w.Add(hash, raw)
	}
	fileHash, total, err := chunk.ChunkReader(f, r.chunkOptions(), sink)
	if err != nil {
		return manifest.Entry{}, err
	}

	row := workspace.StatRow{
		CheckoutID: r.checkoutID(),
		Path:       rel,
		MtimeNS:    mtime,
		CtimeNS:    ctime,
		Size:       size,
		Inode:      inode,
		Mode:       mode,
		FileHash:   chunk.Hex(fileHash),
		Chunks:     hashes,
	}
	if stats != nil {
		stats.Add(row)
	} else if err := r.DB.PutStat(row); err != nil {
		return manifest.Entry{}, err
	}

	if total != size {
		return manifest.Entry{}, fmt.Errorf("repo: %s changed while scanning", rel)
	}
	return manifest.Entry{
		Path:     rel,
		Kind:     "file",
		Mode:     mode,
		Size:     size,
		FileHash: chunk.Hex(fileHash),
		Chunks:   hashes,
	}, nil
}

func (r *Repo) chunkOptions() chunk.Options {
	// config.json's chunker block is authoritative; zero or missing values fall
	// back to the package defaults (chunk.Options.Normalize).
	opts := r.chunker.Normalize()
	if r.Cipher != nil {
		opts.HashFunc = r.Cipher.ChunkID
	}
	return opts
}

// ChunkOptions returns the repository's configured FastCDC parameters (with
// keyed BLAKE3 hashing when the repository is encrypted).
func (r *Repo) ChunkOptions() chunk.Options {
	return r.chunkOptions()
}

// PerfConfig returns the normalized local perf knobs from .furl/repo.json.
func (r *Repo) PerfConfig() workspace.PerfConfig {
	var p workspace.PerfConfig
	if r.Cfg != nil {
		p = r.Cfg.Perf
	}
	p.Normalize()
	return p
}

// viewMatcher is a small helper so callers can reason about scope.
func matcherFor(root string, spec view.ViewSpec) (*view.Matcher, error) {
	return view.NewMatcher(root, spec)
}

// safeJoinRepo joins a validated repo-relative entry path under root and
// verifies the result stays strictly inside root.
func safeJoinRepo(root, rel string) (string, error) {
	if err := manifest.ValidateEntryPath(rel); err != nil {
		return "", err
	}
	if root == "" {
		return "", fmt.Errorf("repo: cannot join %q with empty root", rel)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	rootAbs = filepath.Clean(rootAbs)
	target := filepath.Join(rootAbs, filepath.FromSlash(rel))
	r, err := filepath.Rel(rootAbs, target)
	if err != nil || r == "." || r == ".." || filepath.IsAbs(r) || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("repo: path %q escapes root", rel)
	}
	return target, nil
}

// entryFromCache rebuilds a manifest entry from a stat-cache row.
func entryFromCache(cached *workspace.StatRow, rel string, mode uint32, size int64, chunks []string) manifest.Entry {
	return manifest.Entry{
		Path:     rel,
		Kind:     "file",
		Mode:     mode,
		Size:     size,
		FileHash: cached.FileHash,
		Chunks:   chunks,
	}
}

// verifyStaged fails when a snapshot references a chunk that was never stored.
// This is a correctness backstop: a snapshot whose chunks are missing must
// never be written. If local state cache was rebuilt from scratch on a sparse
// checkout, lazily sync remote pack indexes once before rejecting a carried-
// forward chunk.
func (r *Repo) verifyStaged(ctx context.Context, w *chunk.PackWriter, knownChunks map[string]struct{}, entries []manifest.Entry) error {
	syncedRemote := false
	for _, e := range entries {
		for _, h := range e.Chunks {
			if w.Has(h) {
				continue
			}
			if knownChunks != nil {
				if _, ok := knownChunks[h]; ok {
					continue
				}
			}
			_, known, err := r.DB.ChunkLocation(h)
			if err != nil {
				return err
			}
			if !known && r.Remote != nil && !syncedRemote {
				syncedRemote = true
				if syncErr := r.SyncIndexes(ctx); syncErr == nil {
					_, known, err = r.DB.ChunkLocation(h)
					if err != nil {
						return err
					}
				}
			}
			if known {
				if knownChunks != nil {
					knownChunks[h] = struct{}{}
				}
				continue
			}
			return fmt.Errorf("repo: refusing to snapshot %s: chunk %s was never staged", e.Path, h)
		}
	}
	return ctx.Err()
}
