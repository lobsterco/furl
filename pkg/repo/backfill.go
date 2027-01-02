package repo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// BackfillOptions configures `furl backfill`, which batch-adds/upgrades
// derived immutable accelerator sidecars without rewriting canonical VCS
// objects.
type BackfillOptions struct {
	Remote      bool     // target the remote bucket instead of local storage
	RemoteName  string   // optional named remote (implies Remote=true)
	AllCommits  bool     // upgrade every commit instead of branch/tag tips
	Objects     []string // subset of dirs,locs,logs (nil/empty = all)
	DryRun      bool
	Concurrency int // default 8
}

// BackfillReport summarizes one backfill run.
type BackfillReport struct {
	Target      string   `json:"target"`
	DryRun      bool     `json:"dry_run,omitempty"`
	Commits     int      `json:"snapshots"`
	Manifests   int      `json:"manifests"`
	DirsWritten int      `json:"dirs_written"`
	DirsPresent int      `json:"dirs_present"`
	LocsWritten int      `json:"locs_written"`
	LocsPresent int      `json:"locs_present"`
	LogsWritten int      `json:"logs_written"`
	LogsPresent int      `json:"logs_present"`
	DurationMS  int64    `json:"duration_ms"`
	Errors      []string `json:"errors,omitempty"`
}

const backfillWorkerConcurrency = 8

// Backfill batch-adds/upgrades derived accumulator sidecars (dir indexes,
// combined leaf accelerators, and compact commit-log window chunks). It is
// idempotent and safe to run concurrently or resume after interruption.
func (r *Repo) Backfill(ctx context.Context, opts BackfillOptions) (*BackfillReport, error) {
	started := time.Now()
	opts = normalizeBackfillOptions(opts)
	if err := ValidateBackfillObjects(opts.Objects); err != nil {
		return nil, err
	}
	rep := &BackfillReport{Target: "local", DryRun: opts.DryRun}
	var repMu sync.Mutex
	addErr := func(format string, args ...any) {
		repMu.Lock()
		rep.Errors = append(rep.Errors, fmt.Sprintf(format, args...))
		repMu.Unlock()
	}
	defer func() { rep.DurationMS = time.Since(started).Milliseconds() }()

	want := map[string]bool{}
	for _, o := range opts.Objects {
		want[o] = true
	}

	var target store.Store
	if opts.Remote || opts.RemoteName != "" {
		st, canonical, err := r.openRemoteByName(ctx, opts.RemoteName)
		if err != nil {
			return nil, err
		}
		target = st
		if opts.RemoteName != "" {
			rep.Target = "remote:" + canonical
		} else {
			rep.Target = "remote"
		}
	} else {
		target = r.Local
	}

	// 1. Discover target commits (ref tips, or every commits/ object).
	refs, err := listAllRefs(ctx, target)
	if err != nil {
		return nil, err
	}
	commitSet := map[string]struct{}{}
	for _, ref := range refs {
		if ref.Commit != "" {
			commitSet[ref.Commit] = struct{}{}
		}
	}
	if opts.AllCommits {
		infos, lerr := target.List(ctx, "commits/")
		if lerr != nil {
			return nil, lerr
		}
		for _, info := range infos {
			if !strings.HasSuffix(info.Key, ".json") {
				continue
			}
			h := strings.TrimSuffix(strings.TrimPrefix(info.Key, "commits/"), ".json")
			if h != "" {
				commitSet[h] = struct{}{}
			}
		}
	}
	commitHashes := make([]string, 0, len(commitSet))
	for h := range commitSet {
		commitHashes = append(commitHashes, h)
	}
	sort.Strings(commitHashes)
	rep.Commits = len(commitHashes)

	// 2. List existing sidecar keys once per prefix.
	existingDirs := map[string]struct{}{}
	existingLocs := map[string]struct{}{}
	existingLogs := map[string]struct{}{}
	if want["dirs"] {
		if infos, lerr := target.List(ctx, "dirs/"); lerr != nil {
			return nil, lerr
		} else {
			for _, info := range infos {
				existingDirs[info.Key] = struct{}{}
			}
		}
	}
	if want["locs"] {
		if infos, lerr := target.List(ctx, "locs/"); lerr != nil {
			return nil, lerr
		} else {
			for _, info := range infos {
				existingLocs[info.Key] = struct{}{}
			}
		}
	}
	if want["logs"] {
		if infos, lerr := target.List(ctx, "logs/"); lerr != nil {
			return nil, lerr
		} else {
			for _, info := range infos {
				existingLogs[info.Key] = struct{}{}
			}
		}
	}

	// 3. Read target commits in bounded parallel batches, collecting unique
	// manifest roots.
	manifestSet := map[string]struct{}{}
	for start := 0; start < len(commitHashes); start += 256 {
		end := start + 256
		if end > len(commitHashes) {
			end = len(commitHashes)
		}
		reportProgress(ctx, ProgressEvent{
			Phase:      "backfill",
			Label:      "commits",
			DoneItems:  int64(start),
			TotalItems: int64(len(commitHashes)),
		})
		hashes := commitHashes[start:end]
		if pf := store.AsGetPrefetcher(target); pf != nil && len(hashes) > 1 {
			keys := make([]string, len(hashes))
			for i, h := range hashes {
				keys[i] = "commits/" + h + ".json"
			}
			_ = pf.PrefetchGetURLs(ctx, keys)
		}
		commits := make([]*manifest.Commit, len(hashes))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for i, h := range hashes {
			i, h := i, h
			g.Go(func() error {
				s, serr := manifest.ReadCommitSealed(gctx, target, h, r.Cipher)
				if serr != nil {
					return serr
				}
				commits[i] = s
				return nil
			})
		}
		if werr := g.Wait(); werr != nil {
			addErr("read commits: %v", werr)
			reportProgress(ctx, ProgressEvent{
				Phase:      "backfill",
				Label:      "commits",
				DoneItems:  int64(end),
				TotalItems: int64(len(commitHashes)),
			})
			continue
		}
		for i := range hashes {
			s := commits[i]
			if s == nil {
				continue
			}
			if s.Manifest != "" {
				manifestSet[s.Manifest] = struct{}{}
			}
		}
		reportProgress(ctx, ProgressEvent{
			Phase:      "backfill",
			Label:      "commits",
			DoneItems:  int64(end),
			TotalItems: int64(len(commitHashes)),
		})
	}

	// 4. Build chunk-location lookup only when leaf accelerators need it.
	var chunkLookup func(string) (chunk.Location, bool)
	if want["locs"] {
		indexed, _, idxErrs := loadStoreChunkIndex(ctx, target, r.Cipher)
		for _, e := range idxErrs {
			addErr("%s", e)
		}
		chunkLookup = func(hash string) (chunk.Location, bool) {
			ic, ok := indexed[hash]
			if !ok {
				return chunk.Location{}, false
			}
			return chunk.Location{
				PackHash:    ic.packHash,
				Offset:      ic.entry.Offset,
				StoredLen:   ic.entry.StoredLen,
				RawLen:      ic.entry.RawLen,
				Compression: ic.entry.Compression,
			}, true
		}
	} else {
		chunkLookup = func(string) (chunk.Location, bool) { return chunk.Location{}, false }
	}

	// 5. Upgrade every unique manifest root (dirs + leaf accelerators).
	manifestHashes := make([]string, 0, len(manifestSet))
	for mh := range manifestSet {
		manifestHashes = append(manifestHashes, mh)
	}
	sort.Strings(manifestHashes)
	rep.Manifests = len(manifestHashes)
	for mi, mh := range manifestHashes {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		reportProgress(ctx, ProgressEvent{
			Phase:      "backfill",
			Label:      "manifests",
			DoneItems:  int64(mi),
			TotalItems: int64(len(manifestHashes)),
		})
		root, rerr := manifest.LoadSealed(ctx, target, mh, r.Cipher)
		if rerr != nil {
			addErr("read manifest %s: %v", mh, rerr)
			continue
		}
		dirV1Key := manifest.DirIndexKey(mh)
		needDirs := want["dirs"] && !hasKey(existingDirs, dirV1Key)
		leafRefs, lerr := manifest.LeafRefsSealed(ctx, target, root, r.Cipher)
		if lerr != nil {
			addErr("read manifest tree %s: %v", mh, lerr)
			continue
		}
		leafHashes := make([]string, 0, len(leafRefs))
		if len(root.Pages) == 0 {
			leafHashes = append(leafHashes, mh)
		} else {
			for _, p := range leafRefs {
				leafHashes = append(leafHashes, p.Hash)
			}
		}
		missingLeaf := make([]string, 0, len(leafHashes))
		if want["locs"] {
			for _, lh := range leafHashes {
				if !hasKey(existingLocs, manifest.LeafAcceleratorKey(lh)) {
					missingLeaf = append(missingLeaf, lh)
				}
			}
		}
		if !needDirs && len(missingLeaf) == 0 {
			if want["dirs"] && hasKey(existingDirs, dirV1Key) {
				rep.DirsPresent++
			}
			if want["locs"] {
				for _, lh := range leafHashes {
					if hasKey(existingLocs, manifest.LeafAcceleratorKey(lh)) {
						rep.LocsPresent++
					}
				}
			}
			continue
		}

		// Load all leaves if dirs is needed; otherwise load only the leaf
		// manifests whose accelerator is missing (for entries).
		needLeafSet := map[string]bool{}
		if needDirs && len(root.Pages) > 0 {
			for _, p := range leafRefs {
				needLeafSet[p.Hash] = true
			}
		}
		for _, lh := range missingLeaf {
			if len(root.Pages) > 0 {
				needLeafSet[lh] = true
			}
		}
		needHashes := make([]string, 0, len(needLeafSet))
		for h := range needLeafSet {
			needHashes = append(needHashes, h)
		}
		sort.Strings(needHashes)
		leaves := make(map[string]*manifest.Manifest, len(needHashes))
		if len(needHashes) > 0 {
			if pf := store.AsGetPrefetcher(target); pf != nil && len(needHashes) > 1 {
				keys := make([]string, len(needHashes))
				for i, h := range needHashes {
					keys[i] = "manifests/" + h + ".zst"
				}
				_ = pf.PrefetchGetURLs(ctx, keys)
			}
			loaded := make([]*manifest.Manifest, len(needHashes))
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(opts.Concurrency)
			for i, h := range needHashes {
				i, h := i, h
				g.Go(func() error {
					leaf, lerr := manifest.LoadSealed(gctx, target, h, r.Cipher)
					if lerr != nil {
						return lerr
					}
					loaded[i] = leaf
					return nil
				})
			}
			if lerr := g.Wait(); lerr != nil {
				addErr("read leaves for %s: %v", mh, lerr)
				continue
			}
			for i, h := range needHashes {
				leaves[h] = loaded[i]
			}
		}

		// Build entries list for dirs.
		var allEntries []manifest.Entry
		if len(root.Pages) == 0 {
			allEntries = root.Entries
		} else if needDirs {
			for _, p := range leafRefs {
				if leaf := leaves[p.Hash]; leaf != nil {
					allEntries = append(allEntries, leaf.Entries...)
				}
			}
		}

		type writeTask struct {
			kind string
			key  string
			run  func() error
		}
		var tasks []writeTask
		var putKeys []string
		if want["locs"] {
			for _, lh := range leafHashes {
				locV2Key := manifest.LeafAcceleratorKey(lh)
				if hasKey(existingLocs, locV2Key) {
					rep.LocsPresent++
					continue
				}
				var entries []manifest.Entry
				if len(root.Pages) == 0 {
					entries = root.Entries
				} else if leaf := leaves[lh]; leaf != nil {
					entries = leaf.Entries
				}
				acc := manifest.BuildLeafAccelerator(lh, entries, chunkLookup)
				if acc == nil {
					continue
				}
				if opts.DryRun {
					rep.LocsWritten++
					existingLocs[locV2Key] = struct{}{}
					continue
				}
				putKeys = append(putKeys, locV2Key)
				tasks = append(tasks, writeTask{kind: "locs", key: locV2Key, run: func() error {
					if err := manifest.WriteLeafAcceleratorSealed(ctx, target, acc, r.Cipher); err != nil && !isAlreadyExists(err) {
						return err
					}
					repMu.Lock()
					rep.LocsWritten++
					repMu.Unlock()
					return nil
				}})
				existingLocs[locV2Key] = struct{}{}
			}
		}
		if needDirs {
			idx := manifest.BuildDirIndex(mh, allEntries)
			idx.SetReadmeLeafFromPages(leafRefs)
			if opts.DryRun {
				rep.DirsWritten++
			} else {
				putKeys = append(putKeys, dirV1Key)
				idx := idx
				tasks = append(tasks, writeTask{kind: "dirs", key: dirV1Key, run: func() error {
					if err := manifest.WriteDirIndexSealed(ctx, target, idx, r.Cipher); err != nil && !isAlreadyExists(err) {
						return err
					}
					repMu.Lock()
					rep.DirsWritten++
					repMu.Unlock()
					return nil
				}})
			}
			existingDirs[dirV1Key] = struct{}{}
		}
		if want["dirs"] && !needDirs {
			rep.DirsPresent++
		}
		if len(tasks) > 0 {
			if pf := store.AsPutPrefetcher(target); pf != nil && len(putKeys) > 0 {
				_ = pf.PrefetchPutURLs(ctx, putKeys)
			}
			var g errgroup.Group
			g.SetLimit(opts.Concurrency)
			for _, task := range tasks {
				task := task
				g.Go(func() error {
					if err := task.run(); err != nil {
						addErr("write %s %s: %v", task.kind, task.key, err)
					}
					return nil
				})
			}
			_ = g.Wait()
		}
	}

	// 7. Optional compact commit-log window chunks for branch/tag tip histories.
	if want["logs"] {
		refTipSet := map[string]struct{}{}
		for _, ref := range refs {
			if ref.Commit != "" {
				refTipSet[ref.Commit] = struct{}{}
			}
		}
		tips := make([]string, 0, len(refTipSet))
		for h := range refTipSet {
			tips = append(tips, h)
		}
		sort.Strings(tips)
		seenAnchor := map[string]bool{}
		for _, tip := range tips {
			anchor := tip
			for anchor != "" {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if seenAnchor[anchor] {
					break
				}
				seenAnchor[anchor] = true
				key := manifest.CommitLogChunkKey(anchor)
				if hasKey(existingLogs, key) {
					chunk, rerr := manifest.ReadCommitLogChunkSealed(ctx, target, anchor, r.Cipher)
					if rerr == nil {
						rep.LogsPresent++
						anchor = chunk.Next
						continue
					}
					if errors.Is(rerr, manifest.ErrUnsupportedCommitLogChunkVersion) {
						addErr("read log chunk %s: %v (leaving newer format untouched)", anchor, rerr)
						break
					}
					// Corrupt/incompatible derived sidecar: rebuild and replace it.
					repaired, berr := BuildCommitLogChunk(ctx, target, anchor, r.Cipher)
					if berr != nil {
						addErr("repair log chunk %s (read error %v): %v", anchor, rerr, berr)
						break
					}
					if opts.DryRun {
						rep.LogsWritten++
						existingLogs[key] = struct{}{}
						anchor = repaired.Next
						continue
					}
					if derr := target.Delete(ctx, key); derr != nil && !errors.Is(derr, store.ErrNotFound) {
						addErr("delete corrupt log chunk %s: %v", anchor, derr)
						break
					}
					if werr := manifest.WriteCommitLogChunkSealed(ctx, target, repaired, r.Cipher); werr != nil && !isAlreadyExists(werr) {
						addErr("rewrite log chunk %s: %v", anchor, werr)
						break
					}
					rep.LogsWritten++
					existingLogs[key] = struct{}{}
					anchor = repaired.Next
					continue
				}
				chunk, berr := BuildCommitLogChunk(ctx, target, anchor, r.Cipher)
				if berr != nil {
					addErr("build log chunk %s: %v", anchor, berr)
					break
				}
				if opts.DryRun {
					rep.LogsWritten++
					existingLogs[key] = struct{}{}
					anchor = chunk.Next
					continue
				}
				if werr := manifest.WriteCommitLogChunkSealed(ctx, target, chunk, r.Cipher); werr != nil && !isAlreadyExists(werr) {
					addErr("write log chunk %s: %v", anchor, werr)
					break
				}
				rep.LogsWritten++
				existingLogs[key] = struct{}{}
				anchor = chunk.Next
			}
		}
	}

	if len(commitHashes) > 0 {
		reportProgress(ctx, ProgressEvent{
			Phase:      "backfill",
			Label:      "commits",
			DoneItems:  int64(len(commitHashes)),
			TotalItems: int64(len(commitHashes)),
			Done:       true,
		})
	}
	if len(manifestHashes) > 0 {
		reportProgress(ctx, ProgressEvent{
			Phase:      "backfill",
			Label:      "manifests",
			DoneItems:  int64(len(manifestHashes)),
			TotalItems: int64(len(manifestHashes)),
			Done:       true,
		})
	}
	if !opts.DryRun {
		if ferr := history.FlushStore(ctx, target); ferr != nil {
			return nil, ferr
		}
	}
	rep.DurationMS = time.Since(started).Milliseconds()
	return rep, nil
}

func normalizeBackfillOptions(opts BackfillOptions) BackfillOptions {
	if opts.Concurrency <= 0 {
		opts.Concurrency = backfillWorkerConcurrency
	}
	if len(opts.Objects) == 0 {
		opts.Objects = []string{"dirs", "locs", "logs"}
	}
	var cleaned []string
	seen := map[string]bool{}
	for _, raw := range opts.Objects {
		for _, part := range strings.Split(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			cleaned = append(cleaned, name)
		}
	}
	opts.Objects = cleaned
	return opts
}

func ValidateBackfillObjects(objs []string) error {
	for _, o := range normalizeBackfillOptions(BackfillOptions{Objects: objs}).Objects {
		switch o {
		case "dirs", "locs", "logs":
		default:
			return fmt.Errorf("unknown backfill target %q (allowed: dirs, locs, logs)", o)
		}
	}
	return nil
}

func hasKey(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}

func isAlreadyExists(err error) bool {
	return err != nil && (errors.Is(err, store.ErrAlreadyExists) || errors.Is(err, store.ErrPreconditionFailed))
}
