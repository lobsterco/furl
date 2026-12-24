package repo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"context"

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
	collisions       []string
	addedOutsideView []string
	knownChunks      map[string]struct{}
	parentByPath     map[string]manifest.Entry
}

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
func (r *Repo) scan(ctx context.Context, w *chunk.PackWriter, filterPaths []string, needEntries, overwriteUnmaterialized bool) (*scanResult, error) {
	head, err := r.HeadManifest(ctx)
	if err != nil {
		return nil, err
	}
	parentEntries, err := manifest.EntriesSealed(ctx, r.Content, head, r.Cipher)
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
	// outside that scope or descend into unrelated directories. Keep a full
	// parent map for statusMergeInfo (merge conflicts are not path-filtered).
	parentByPath := make(map[string]manifest.Entry, len(parentEntries))
	for _, e := range parentEntries {
		parentByPath[e.Path] = e
	}
	pruneToFilters := len(filterPaths) > 0 && !needEntries
	if pruneToFilters {
		filtered := parentEntries[:0]
		for _, e := range parentEntries {
			if matchesFilter(e.Path) {
				filtered = append(filtered, e)
			}
		}
		parentEntries = filtered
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
	parentDirSet := make(map[string]struct{})
	for _, e := range parentEntries {
		for dir := e.Path; ; {
			i := strings.LastIndexByte(dir, '/')
			if i < 0 {
				break
			}
			dir = dir[:i]
			parentDirSet[dir] = struct{}{}
		}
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

	// Prefetch local caches once up front so the tree walk does in-memory map
	// lookups instead of issuing 1-2 SQLite queries per file.
	cachedStats, err := r.DB.LoadStats(r.checkoutID())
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

	res := &scanResult{knownChunks: knownChunks, parentByPath: parentByPath}
	onDisk := make(map[string]struct{}, len(parentEntries))
	stats := workspace.NewStatBuffer()

	// Parallel directory walk across CPU cores using lock-free per-worker
	// accumulators and ReadDir-guided ignore scopes (zero wasted open() calls
	// for nonexistent .gitignore/.furlignore files).
	type dirJob struct {
		rel   string
		abs   string
		scope *manifest.IgnoreScope
	}
	type stageTask struct {
		rel string
		abs string
	}

	numWorkers := runtime.GOMAXPROCS(0)
	if numWorkers < 2 {
		numWorkers = 2
	}
	if numWorkers > 16 {
		numWorkers = 16
	}

	var (
		qMu     sync.Mutex
		qCond   = sync.NewCond(&qMu)
		queue   = []dirJob{{rel: "", abs: r.Dir, scope: ignore.RootScope()}}
		active  = 0
		walkErr error
	)
	setErr := func(e error) {
		qMu.Lock()
		if walkErr == nil {
			walkErr = e
		}
		qCond.Broadcast()
		qMu.Unlock()
	}

	if w != nil {
		needEntries = true
	}
	workerResults := make([]scanWorkerOut, numWorkers)
	workerStages := make([][]stageTask, numWorkers)

	var wg sync.WaitGroup
	for wi := 0; wi < numWorkers; wi++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			out := &workerResults[idx]
			for {
				qMu.Lock()
				for len(queue) == 0 && active > 0 && walkErr == nil {
					qCond.Wait()
				}
				if walkErr != nil || (len(queue) == 0 && active == 0) {
					qMu.Unlock()
					return
				}
				job := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				active++
				qMu.Unlock()

				if err := ctx.Err(); err != nil {
					setErr(err)
					qMu.Lock()
					active--
					qCond.Broadcast()
					qMu.Unlock()
					return
				}

				dirEntries, rerr := readScanDir(job.abs)
				if rerr != nil {
					setErr(rerr)
					qMu.Lock()
					active--
					qCond.Broadcast()
					qMu.Unlock()
					return
				}

				scope := job.scope
				if job.rel != "" {
					hasGit, hasFurl := false, false
					for _, de := range dirEntries {
						switch de.name {
						case ".gitignore":
							hasGit = true
						case ".furlignore":
							hasFurl = true
						}
					}
					if hasGit || hasFurl {
						nextScope, derr := scope.Descend(job.rel, job.abs, hasGit, hasFurl)
						if derr != nil {
							setErr(derr)
							qMu.Lock()
							active--
							qCond.Broadcast()
							qMu.Unlock()
							return
						}
						scope = nextScope
					}
				}

				var childDirs []dirJob
				for i := range dirEntries {
					de := &dirEntries[i]
					name := de.name
					rel := name
					if job.rel != "" {
						rel = job.rel + "/" + name
					}
					if de.isDir {
						abs := filepath.Join(job.abs, name)
						switch rel {
						case ".git", ".furl/cache", ".furl/local-store", ".furl/work", ".furl/merge", ".furl/locks":
							continue
						}
						if !filterAllowsDir(rel) {
							continue
						}
						if scope.MayPrune(rel) {
							// Tracked files override ignore rules (as in git): keep
							// descending when an ignored directory holds tracked paths.
							if _, tracked := parentDirSet[rel]; !tracked {
								continue
							}
						}
						childDirs = append(childDirs, dirJob{rel: rel, abs: abs, scope: scope})
						continue
					}
					if !matchesFilter(rel) {
						continue
					}
					if scope.MatchFile(rel) {
						if _, tracked := parentByPath[rel]; !tracked {
							continue
						}
					}

					entry, staged, ferr := r.fastEntryForFile(ctx, rel, job.abs, name, de, w != nil, cachedStats, knownChunks, &out.stats)
					if ferr != nil {
						setErr(ferr)
						break
					}
					if !staged {
						workerStages[idx] = append(workerStages[idx], stageTask{rel: rel, abs: filepath.Join(job.abs, name)})
						continue
					}
					out.onDisk = append(out.onDisk, rel)
					recordScannedEntry(rel, entry, parentByPath, matcher, needEntries, overwriteUnmaterialized, out)
				}

				qMu.Lock()
				if len(childDirs) > 0 && walkErr == nil {
					queue = append(queue, childDirs...)
				}
				active--
				qCond.Broadcast()
				qMu.Unlock()
			}
		}(wi)
	}
	wg.Wait()
	if walkErr != nil {
		return nil, walkErr
	}

	var allStage []stageTask
	for i := range workerResults {
		wo := &workerResults[i]
		for _, p := range wo.onDisk {
			onDisk[p] = struct{}{}
		}
		if needEntries {
			res.entries = append(res.entries, wo.entries...)
		}
		res.changes = append(res.changes, wo.changes...)
		res.collisions = append(res.collisions, wo.collisions...)
		res.addedOutsideView = append(res.addedOutsideView, wo.addedOutsideView...)
		for _, row := range wo.stats {
			stats.Add(row)
		}
		allStage = append(allStage, workerStages[i]...)
	}

	// Stage any new/modified files into the sequential PackWriter.
	if len(allStage) > 0 {
		sort.Slice(allStage, func(i, j int) bool { return allStage[i].rel < allStage[j].rel })
		var stageOut scanWorkerOut
		for _, task := range allStage {
			entry, ferr := r.entryForFile(ctx, task.rel, task.abs, w, stats, cachedStats, knownChunks)
			if ferr != nil {
				return nil, ferr
			}
			onDisk[task.rel] = struct{}{}
			recordScannedEntry(task.rel, entry, parentByPath, matcher, needEntries, overwriteUnmaterialized, &stageOut)
		}
		if needEntries {
			res.entries = append(res.entries, stageOut.entries...)
		}
		res.changes = append(res.changes, stageOut.changes...)
		res.collisions = append(res.collisions, stageOut.collisions...)
		res.addedOutsideView = append(res.addedOutsideView, stageOut.addedOutsideView...)
	}

	if rows := stats.Rows(); len(rows) > 0 {
		if err := r.DB.FlushStats(rows); err != nil {
			return nil, err
		}
	}

	overrides := make(map[string]workspace.ManifestOverride, len(r.Info.PendingOverrides))
	for _, ov := range r.Info.PendingOverrides {
		if matchesFilter(ov.Path) {
			overrides[ov.Path] = ov
		}
	}

	for _, parent := range parentEntries {
		if _, ok := onDisk[parent.Path]; ok {
			continue
		}
		if !matchesFilter(parent.Path) {
			// Outside selective commit scope: carry forward parent entry untouched.
			res.entries = append(res.entries, parent)
			continue
		}
		if matcher.Match(parent.Path) {
			res.changes = append(res.changes, StatusEntry{Path: parent.Path, Status: StatusDeleted})
			continue
		}
		if ov, hasOv := overrides[parent.Path]; hasOv {
			delete(overrides, parent.Path)
			if ov.Deleted {
				res.changes = append(res.changes, StatusEntry{Path: parent.Path, Status: StatusDeleted})
				continue
			}
			res.entries = append(res.entries, manifest.Entry{
				Path:       ov.Path,
				Kind:       ov.Kind,
				Mode:       ov.Mode,
				Size:       ov.Size,
				FileHash:   ov.FileHash,
				Chunks:     ov.Chunks,
				LinkTarget: ov.LinkTarget,
			})
			res.changes = append(res.changes, StatusEntry{Path: ov.Path, Status: StatusModified})
			continue
		}
		res.entries = append(res.entries, parent)
	}
	// Carry forward brand-new unmaterialized files brought from another branch.
	for _, ov := range overrides {
		if ov.Deleted {
			continue
		}
		if _, ok := onDisk[ov.Path]; ok {
			continue
		}
		res.entries = append(res.entries, manifest.Entry{
			Path:       ov.Path,
			Kind:       ov.Kind,
			Mode:       ov.Mode,
			Size:       ov.Size,
			FileHash:   ov.FileHash,
			Chunks:     ov.Chunks,
			LinkTarget: ov.LinkTarget,
		})
		res.changes = append(res.changes, StatusEntry{Path: ov.Path, Status: StatusAdded})
	}

	sort.Slice(res.changes, func(i, j int) bool { return res.changes[i].Path < res.changes[j].Path })
	sort.Slice(res.collisions, func(i, j int) bool { return res.collisions[i] < res.collisions[j] })
	if needEntries {
		sort.Slice(res.entries, func(i, j int) bool { return res.entries[i].Path < res.entries[j].Path })
	}
	return res, nil
}

type scanWorkerOut struct {
	entries          []manifest.Entry
	onDisk           []string
	changes          []StatusEntry
	collisions       []string
	addedOutsideView []string
	stats            []workspace.StatRow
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
	materialized := matcher.Match(rel)
	if inParent && !materialized {
		if parent.FileHash != entry.FileHash || parent.NormalizedKind() != entry.NormalizedKind() {
			out.collisions = append(out.collisions, rel)
			out.changes = append(out.changes, StatusEntry{Path: rel, Status: StatusCollision})
			if needEntries {
				if overwriteUnmaterialized {
					out.entries = append(out.entries, entry)
				} else {
					out.entries = append(out.entries, parent)
				}
			}
			return
		}
		if needEntries {
			out.entries = append(out.entries, parent)
		}
		return
	}

	switch {
	case !inParent:
		out.changes = append(out.changes, StatusEntry{Path: rel, Status: StatusAdded})
		if !materialized {
			out.addedOutsideView = append(out.addedOutsideView, rel)
		}
	case parent.FileHash != entry.FileHash || parent.NormalizedKind() != entry.NormalizedKind() || parent.Mode != entry.Mode:
		out.changes = append(out.changes, StatusEntry{Path: rel, Status: StatusModified})
	}
	if needEntries {
		out.entries = append(out.entries, entry)
	}
}

// fastEntryForFile resolves one file in parallel without touching PackWriter.
// When staging is required (staging == true and file missed cache or has
// unstaged chunks), it returns (zero, false, nil) so the caller stages it
// sequentially into PackWriter.
func (r *Repo) fastEntryForFile(
	ctx context.Context,
	rel, dirAbs, name string,
	de *scanDirEntry,
	staging bool,
	cachedStats map[string]workspace.StatRow,
	knownChunks map[string]struct{},
	statsOut *[]workspace.StatRow,
) (manifest.Entry, bool, error) {
	meta, err := de.fileMeta(dirAbs, name)
	if err != nil {
		return manifest.Entry{}, false, err
	}
	mode := meta.mode
	if meta.isSymlink {
		target, err := os.Readlink(filepath.Join(dirAbs, name))
		if err != nil {
			return manifest.Entry{}, false, err
		}
		sum := chunk.HashBytes([]byte(target))
		return manifest.Entry{
			Path:       rel,
			Kind:       "symlink",
			Mode:       0,
			Size:       0,
			FileHash:   chunk.Hex(sum),
			LinkTarget: target,
		}, true, nil
	}

	mtime := meta.mtimeNS
	size := meta.size
	inode := meta.inode

	if cached, ok := cachedStats[rel]; ok && cached.MtimeNS == mtime && cached.Size == size && cached.Inode == inode && cached.Mode == mode {
		if !staging {
			// Status only compares FileHash/Kind/Mode; skip JSON unmarshal of ChunksJSON!
			return manifest.Entry{
				Path:     rel,
				Kind:     "file",
				Mode:     mode,
				Size:     size,
				FileHash: cached.FileHash,
			}, true, nil
		}
		var cachedChunks []string
		if err := json.Unmarshal([]byte(cached.ChunksJSON), &cachedChunks); err != nil {
			return manifest.Entry{}, false, err
		}
		allKnown := true
		for _, h := range cachedChunks {
			if _, ok := knownChunks[h]; !ok {
				allKnown = false
				break
			}
		}
		if allKnown {
			return entryFromCache(&cached, rel, mode, size, cachedChunks), true, nil
		}
		return manifest.Entry{}, false, nil
	}

	if staging {
		return manifest.Entry{}, false, nil
	}

	// Uncached file during status: hash in parallel and record stat row.
	f, err := os.Open(filepath.Join(dirAbs, name))
	if err != nil {
		return manifest.Entry{}, false, err
	}
	defer f.Close()

	var hashes []string
	sink := func(hash [32]byte, _ []byte) error {
		hashes = append(hashes, chunk.Hex(hash))
		return nil
	}
	fileHash, n, err := chunk.ChunkReader(f, r.chunkOptions(), sink)
	if err != nil {
		return manifest.Entry{}, false, err
	}
	fileHashHex := chunk.Hex(fileHash)
	chunksJSON, err := json.Marshal(hashes)
	if err != nil {
		return manifest.Entry{}, false, err
	}
	*statsOut = append(*statsOut, workspace.StatRow{
		CheckoutID: r.checkoutID(),
		Path:       rel,
		MtimeNS:    mtime,
		Size:       n,
		Inode:      inode,
		Mode:       mode,
		FileHash:   fileHashHex,
		ChunksJSON: string(chunksJSON),
	})
	return manifest.Entry{
		Path:     rel,
		Kind:     "file",
		Mode:     mode,
		Size:     n,
		FileHash: fileHashHex,
		Chunks:   hashes,
	}, true, nil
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

	if hasHit && cached.MtimeNS == mtime && cached.Size == size && cached.Inode == inode && cached.Mode == mode {
		var cachedChunks []string
		if err := json.Unmarshal([]byte(cached.ChunksJSON), &cachedChunks); err != nil {
			return manifest.Entry{}, err
		}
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

	chunksJSON, err := json.Marshal(hashes)
	if err != nil {
		return manifest.Entry{}, err
	}
	row := workspace.StatRow{
		CheckoutID: r.checkoutID(),
		Path:       rel,
		MtimeNS:    mtime,
		Size:       size,
		Inode:      inode,
		Mode:       mode,
		FileHash:   chunk.Hex(fileHash),
		ChunksJSON: string(chunksJSON),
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
	opts := chunk.Options{
		MinBytes: chunk.DefaultMinBytes,
		AvgBytes: chunk.DefaultAvgBytes,
		MaxBytes: chunk.DefaultMaxBytes,
	}
	if r.Cipher != nil {
		opts.HashFunc = r.Cipher.ChunkID
	}
	return opts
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
// never be written. If local state.db was rebuilt from scratch on a sparse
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
