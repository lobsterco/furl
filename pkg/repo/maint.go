package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// DefaultCleanGrace is the minimum age an unreachable object must reach before
// `furl clean` deletes it, preventing races with concurrent in-flight pushes.
const DefaultCleanGrace = 24 * time.Hour

// CheckOptions configures `furl check`.
type CheckOptions struct {
	Remote     bool   // verify the remote bucket instead of local/layered storage
	RemoteName string // optional named remote (implies Remote=true)
	Deep       bool   // re-decompress and verify BLAKE3 digests of every reachable chunk
}

// CheckReport summarizes repository integrity verification.
type CheckReport struct {
	Target    string   `json:"target"`
	Deep      bool     `json:"deep"`
	OK        bool     `json:"ok"`
	Branches  int      `json:"branches"`
	Commits   int      `json:"commits"`
	Manifests int      `json:"manifests"`
	Chunks    int      `json:"chunks"`
	Errors    []string `json:"errors,omitempty"`
}

// CleanOptions configures `furl clean`.
type CleanOptions struct {
	Remote     bool          // garbage-collect unreferenced objects in the remote bucket
	RemoteName string        // optional named remote (implies Remote=true)
	Cache      bool          // clear the local read-through chunk cache (.furl/cache/)
	OlderThan  time.Duration // grace window; negative uses DefaultCleanGrace (24h), 0 disables grace
	DryRun     bool          // report what would be deleted without removing anything
}

// CleanReport summarizes what `furl clean` removed (or would remove in dry-run).
type CleanReport struct {
	Target         string   `json:"target"`
	DryRun         bool     `json:"dry_run"`
	OlderThan      string   `json:"older_than,omitempty"`
	DeletedObjects int      `json:"deleted_objects"`
	FreedBytes     int64    `json:"freed_bytes"`
	SkippedGrace   int      `json:"skipped_grace,omitempty"`
	DeletedKeys    []string `json:"deleted_keys,omitempty"`
}

type indexedChunk struct {
	packHash string
	entry    chunk.PackEntry
}

func loadStoreChunkIndex(ctx context.Context, st store.Store, cipher *furlcrypto.Cipher) (map[string]indexedChunk, map[string]*chunk.Index, []string) {
	chunks := map[string]indexedChunk{}
	indexes := map[string]*chunk.Index{}
	var errs []string

	infos, err := st.List(ctx, "chunks/indexes/")
	if err != nil {
		return chunks, indexes, []string{fmt.Sprintf("list indexes: %v", err)}
	}
	if len(infos) == 0 {
		return chunks, indexes, errs
	}
	if pf := store.AsGetPrefetcher(st); pf != nil && len(infos) > 1 {
		keys := make([]string, len(infos))
		for i, info := range infos {
			keys[i] = info.Key
		}
		_ = pf.PrefetchGetURLs(ctx, keys)
	}
	parsed := make([]*chunk.Index, len(infos))
	parseErrs := make([]string, len(infos))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for i, info := range infos {
		i, info := i, info
		g.Go(func() error {
			rc, _, err := st.Get(gctx, info.Key)
			if err != nil {
				parseErrs[i] = fmt.Sprintf("read %s: %v", info.Key, err)
				return nil
			}
			data, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				parseErrs[i] = fmt.Sprintf("read %s: %v", info.Key, readErr)
				return nil
			}
			idx, err := chunk.ParseIndexWithCipher(data, cipher)
			if err != nil {
				parseErrs[i] = fmt.Sprintf("parse %s: %v", info.Key, err)
				return nil
			}
			parsed[i] = idx
			return nil
		})
	}
	_ = g.Wait()
	for i, info := range infos {
		if parseErrs[i] != "" {
			errs = append(errs, parseErrs[i])
			continue
		}
		idx := parsed[i]
		if idx == nil {
			continue
		}
		indexes[info.Key] = idx
		for _, p := range idx.Packs {
			for _, c := range p.Chunks {
				if _, exists := chunks[c.Hash]; !exists {
					chunks[c.Hash] = indexedChunk{packHash: p.PackHash, entry: c}
				}
			}
		}
	}
	return chunks, indexes, errs
}

func listAllRefs(ctx context.Context, st store.Store) (map[string]manifest.Ref, error) {
	return listAllRefsWithCachedRemote(ctx, st, false)
}

// listAllRefsForGC returns the same refs as listAllRefs plus locally cached
// remote branch pointers, so local garbage collection preserves history that
// was explicitly fetched for offline use.
func listAllRefsForGC(ctx context.Context, st store.Store) (map[string]manifest.Ref, error) {
	return listAllRefsWithCachedRemote(ctx, st, true)
}

func listAllRefsWithCachedRemote(ctx context.Context, st store.Store, includeCachedRemote bool) (map[string]manifest.Ref, error) {
	out := map[string]manifest.Ref{}
	branches, err := manifest.ListBranches(ctx, st)
	if err != nil {
		return nil, err
	}
	for name, ref := range branches {
		out["refs/branches/"+name] = ref
	}
	tags, err := manifest.ListTags(ctx, st)
	if err != nil {
		return nil, err
	}
	for name, ref := range tags {
		out["refs/tags/"+name] = ref
	}
	if includeCachedRemote {
		if cached, rerr := listCachedRemoteBranchRefs(ctx, st); rerr == nil {
			for key, ref := range cached {
				out[key] = ref
			}
		}
	}
	return out, nil
}

// Check verifies reachability and integrity of every branch, commit,
// manifest, and chunk directly against object storage (without trusting
// .furl/state/). With Deep set, every reachable chunk is decompressed and checked
// against its BLAKE3 digest.
func (r *Repo) Check(ctx context.Context, opts CheckOptions) (*CheckReport, error) {
	var (
		refStore store.Store
		objStore store.Store
		target   string
	)
	isRemote := opts.Remote || opts.RemoteName != ""
	if isRemote {
		st, canonical, err := r.openRemoteByName(ctx, opts.RemoteName)
		if err != nil {
			return nil, err
		}
		refStore = st
		objStore = st
		if opts.RemoteName != "" {
			target = "remote:" + canonical
		} else {
			target = "remote"
		}
	} else {
		refStore = r.Local
		objStore = r.Content
		target = "local"
	}

	report := &CheckReport{Target: target, Deep: opts.Deep}

	refs, err := listAllRefs(ctx, refStore)
	if err != nil {
		return nil, err
	}
	report.Branches = len(refs)

	chunkIdx, _, idxErrs := loadStoreChunkIndex(ctx, objStore, r.Cipher)
	report.Errors = append(report.Errors, idxErrs...)

	seenCommits := map[string]struct{}{}
	seenManifests := map[string]struct{}{}
	seenChunks := map[string]struct{}{}
	seenFiles := map[string]struct{}{}
	filePaths := map[string]string{} // file hash -> first path (for error messages)
	var unresolvedEntries []manifest.Entry
	var unresolvedFilePaths []string

	checkChunks := func(path string, chunks []string) {
		for _, ch := range chunks {
			if _, ok := seenChunks[ch]; ok {
				continue
			}
			seenChunks[ch] = struct{}{}
			loc, ok := chunkIdx[ch]
			if !ok {
				report.Errors = append(report.Errors, fmt.Sprintf("missing chunk %s (file %s)", ch, path))
				continue
			}
			if opts.Deep {
				if _, err := chunk.ReadChunkWithCipher(ctx, objStore, loc.packHash, loc.entry, r.Cipher); err != nil {
					report.Errors = append(report.Errors, fmt.Sprintf("corrupt chunk %s in pack %s (file %s): %v", ch, loc.packHash, path, err))
				}
			}
		}
	}

	var queue []string
	for _, ref := range refs {
		if ref.Commit != "" {
			queue = append(queue, ref.Commit)
		}
	}
	if !isRemote && r.Info.Head != "" {
		queue = append(queue, r.Info.Head)
	}

	for len(queue) > 0 {
		commitHash := queue[0]
		queue = queue[1:]
		if _, ok := seenCommits[commitHash]; ok {
			continue
		}
		seenCommits[commitHash] = struct{}{}

		commit, err := manifest.ReadCommitSealed(ctx, objStore, commitHash, r.Cipher)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("commit %s: %v", commitHash, err))
			continue
		}
		if commit.Signature != nil {
			if vr := commit.Verify(nil); !vr.Valid {
				report.Errors = append(report.Errors, fmt.Sprintf("commit %s: invalid signature: %s", commitHash, vr.Reason))
			}
		} else if r.Cfg.RequireSigned && len(commit.Parents) > 0 {
			report.Errors = append(report.Errors, fmt.Sprintf("commit %s: unsigned commit (repository requires signed commits)", commitHash))
		}
		for _, p := range commit.Parents {
			if p != "" {
				queue = append(queue, p)
			}
		}

		if _, ok := seenManifests[commit.Manifest]; ok {
			continue
		}
		seenManifests[commit.Manifest] = struct{}{}

		root, err := manifest.LoadSealed(ctx, objStore, commit.Manifest, r.Cipher)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("manifest %s (commit %s): %v", commit.Manifest, commitHash, err))
			continue
		}

		var entries []manifest.Entry
		if len(root.Pages) == 0 {
			entries = root.Entries
		} else {
			var werr error
			entries, werr = walkManifestTree(ctx, objStore, root, r.Cipher, seenManifests, func(page manifest.PageRef, lerr error) error {
				report.Errors = append(report.Errors, fmt.Sprintf("manifest page %s: %v", page.Hash, lerr))
				return nil
			})
			if werr != nil {
				report.Errors = append(report.Errors, fmt.Sprintf("manifest %s: %v", commit.Manifest, werr))
				continue
			}
		}

		for _, e := range entries {
			if manifest.EntryHasFileContent(e) {
				if _, ok := seenFiles[e.FileHash]; !ok {
					seenFiles[e.FileHash] = struct{}{}
					filePaths[e.FileHash] = e.Path
				}
				if len(e.Chunks) == 0 {
					unresolvedEntries = append(unresolvedEntries, e)
					unresolvedFilePaths = append(unresolvedFilePaths, e.Path)
					continue
				}
			}
			checkChunks(e.Path, e.Chunks)
		}
	}

	// File-content records are required core metadata: every manifest file
	// entry must have a readable record whose chunks derive its file hash.
	for _, h := range sortedStringSet(seenFiles) {
		if _, err := manifest.ReadFileContentSealed(ctx, objStore, h, r.Cipher); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("file content %s (file %s): %v", h, filePaths[h], err))
		}
	}
	if len(unresolvedEntries) > 0 {
		if err := manifest.ResolveEntryChunksSealed(ctx, objStore, unresolvedEntries, r.Cipher); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("resolve file content: %v", err))
		} else {
			for i := range unresolvedEntries {
				checkChunks(unresolvedFilePaths[i], unresolvedEntries[i].Chunks)
			}
		}
	}

	report.Commits = len(seenCommits)
	report.Manifests = len(seenManifests)
	report.Chunks = len(seenChunks)
	report.OK = len(report.Errors) == 0
	return report, nil
}

// sortedStringSet returns set keys in deterministic order so verification
// errors stay stable across runs.
func sortedStringSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Clean reclaims either the local read-through chunk cache (--cache) or
// unreferenced commits, manifests, packs, and indexes older than the grace
// window (local-store by default, or --remote for S3/GCS).
//
// Fail-closed: if any reachable ref, commit, manifest, or index cannot be
// read while marking live objects, Clean aborts without deleting anything.
func (r *Repo) Clean(ctx context.Context, opts CleanOptions) (*CleanReport, error) {
	if opts.Cache {
		if opts.Remote || opts.RemoteName != "" {
			return nil, fmt.Errorf("clean: cannot combine --cache with --remote or a remote name")
		}
		return r.cleanCache(opts.DryRun)
	}

	grace := opts.OlderThan
	if grace < 0 {
		grace = DefaultCleanGrace
	}

	var (
		st     store.Store
		target string
	)
	isRemote := opts.Remote || opts.RemoteName != ""
	if isRemote {
		remoteSt, canonical, err := r.openRemoteByName(ctx, opts.RemoteName)
		if err != nil {
			return nil, err
		}
		st = remoteSt
		if opts.RemoteName != "" {
			target = "remote:" + canonical
		} else {
			target = "remote"
		}
	} else {
		st = r.Local
		target = "local"
	}

	refs, err := listAllRefsForGC(ctx, st)
	if err != nil {
		return nil, fmt.Errorf("clean: aborting before delete (could not list refs): %w", err)
	}

	// Mark every reachable commit, manifest (root + leaf), chunk-list recipe,
	// file-content record, and chunk hash.
	liveCommits := map[string]struct{}{}
	liveManifests := map[string]struct{}{}
	liveRecipes := map[string]struct{}{}
	liveFiles := map[string]struct{}{}
	liveChunks := map[string]struct{}{}
	var unresolvedEntries []manifest.Entry

	var queue []string
	for _, ref := range refs {
		if ref.Commit != "" {
			queue = append(queue, ref.Commit)
		}
	}
	if !isRemote {
		// Also protect heads of every registered local checkout (including detached HEADs).
		if rows, err := r.DB.ListCheckouts(); err == nil {
			for _, row := range rows {
				if row.Head != "" {
					queue = append(queue, row.Head)
				}
			}
		}
		if r.Info.Head != "" {
			queue = append(queue, r.Info.Head)
		}
		for _, m := range r.Info.Merging {
			if m.Commit != "" {
				queue = append(queue, m.Commit)
			}
		}
		if pm := r.Info.PendingMerge; pm != nil {
			if pm.Commit != "" {
				queue = append(queue, pm.Commit)
			}
			if pm.Base != "" {
				queue = append(queue, pm.Base)
			}
		}
	}

	// Ancestry may extend into remote-only commits on a cloned repo. Walk it
	// through the read-through Content store rather than the local tier alone.
	ancestryStore := st
	if !isRemote {
		ancestryStore = r.Content
	}

	for len(queue) > 0 {
		commitHash := queue[0]
		queue = queue[1:]
		if _, ok := liveCommits[commitHash]; ok {
			continue
		}
		liveCommits[commitHash] = struct{}{}

		commit, err := manifest.ReadCommitSealed(ctx, ancestryStore, commitHash, r.Cipher)
		if err != nil {
			if !isRemote && r.Remote != nil && errors.Is(err, store.ErrNotFound) {
				// Local GC never aborts because history extends beyond local data.
				continue
			}
			return nil, fmt.Errorf("clean: aborting before delete (unreadable commit %s): %w", commitHash, err)
		}
		for _, p := range commit.Parents {
			if p != "" {
				queue = append(queue, p)
			}
		}

		if _, ok := liveManifests[commit.Manifest]; ok {
			continue
		}
		liveManifests[commit.Manifest] = struct{}{}

		root, err := manifest.LoadSealed(ctx, ancestryStore, commit.Manifest, r.Cipher)
		if err != nil {
			return nil, fmt.Errorf("clean: aborting before delete (unreadable manifest %s): %w", commit.Manifest, err)
		}
		var entries []manifest.Entry
		if len(root.Pages) == 0 {
			entries = root.Entries
		} else {
			var werr error
			entries, werr = walkManifestTree(ctx, ancestryStore, root, r.Cipher, liveManifests, func(page manifest.PageRef, lerr error) error {
				return fmt.Errorf("clean: aborting before delete (unreadable manifest page %s): %w", page.Hash, lerr)
			})
			if werr != nil {
				return nil, werr
			}
		}
		for _, e := range entries {
			if rh := e.RecipeHash(); rh != "" {
				liveRecipes[rh] = struct{}{}
			}
			if manifest.EntryHasFileContent(e) {
				liveFiles[e.FileHash] = struct{}{}
				if len(e.Chunks) == 0 {
					// Lean (slice 5) manifests omit inline chunks: walk
					// commits -> manifests -> file-content records -> chunks.
					unresolvedEntries = append(unresolvedEntries, e)
					continue
				}
			}
			for _, ch := range e.Chunks {
				liveChunks[ch] = struct{}{}
			}
		}
	}
	if len(unresolvedEntries) > 0 {
		if err := manifest.ResolveEntryChunksSealed(ctx, ancestryStore, unresolvedEntries, r.Cipher); err != nil {
			return nil, fmt.Errorf("clean: aborting before delete (unresolvable file content): %w", err)
		}
		for _, e := range unresolvedEntries {
			for _, ch := range e.Chunks {
				liveChunks[ch] = struct{}{}
			}
		}
	}

	// Mark live packs and live indexes from all index objects.
	_, indexes, idxErrs := loadStoreChunkIndex(ctx, st, r.Cipher)
	if len(idxErrs) > 0 {
		return nil, fmt.Errorf("clean: aborting before delete (index error): %s", idxErrs[0])
	}
	livePacks := map[string]struct{}{}
	liveIndexes := map[string]struct{}{}
	for idxKey, idx := range indexes {
		idxLive := false
		for _, p := range idx.Packs {
			packLive := false
			for _, c := range p.Chunks {
				if _, ok := liveChunks[c.Hash]; ok {
					packLive = true
					break
				}
			}
			if packLive {
				livePacks[p.PackHash] = struct{}{}
				idxLive = true
			}
		}
		if idxLive {
			liveIndexes[idxKey] = struct{}{}
		}
	}

	isLive := func(key string) bool {
		switch {
		case strings.HasPrefix(key, manifest.CommitKeyPrefix):
			h, ok := manifest.ParseCommitKey(key)
			if !ok {
				return false
			}
			_, live := liveCommits[h]
			return live
		case strings.HasPrefix(key, "manifests/") && strings.HasSuffix(key, ".rcp"):
			h := strings.TrimSuffix(strings.TrimPrefix(key, "manifests/"), ".rcp")
			_, ok := liveRecipes[h]
			return ok
		case strings.HasPrefix(key, "manifests/"):
			h := strings.TrimSuffix(strings.TrimPrefix(key, "manifests/"), ".zst")
			_, ok := liveManifests[h]
			return ok
		case strings.HasPrefix(key, "files/"):
			h := strings.TrimSuffix(strings.TrimPrefix(key, "files/"), ".flc")
			_, ok := liveFiles[h]
			return ok
		case strings.HasPrefix(key, "chunks/packs/"):
			h := strings.TrimSuffix(strings.TrimPrefix(key, "chunks/packs/"), ".pack")
			_, ok := livePacks[h]
			return ok
		case strings.HasPrefix(key, "chunks/indexes/"):
			_, ok := liveIndexes[key]
			return ok
		case strings.HasPrefix(key, "dirs/"):
			h := strings.TrimSuffix(strings.TrimPrefix(key, "dirs/"), ".zst")
			_, ok := liveManifests[h]
			return ok
		case strings.HasPrefix(key, "locs/"):
			h := strings.TrimSuffix(strings.TrimPrefix(key, "locs/"), ".zst")
			_, ok := liveManifests[h]
			return ok
		case strings.HasPrefix(key, "logs/"):
			h := strings.TrimSuffix(strings.TrimPrefix(key, "logs/"), ".zst")
			_, ok := liveCommits[h]
			return ok
		default:
			return true
		}
	}

	now := time.Now()
	rep := &CleanReport{
		Target:    target,
		DryRun:    opts.DryRun,
		OlderThan: grace.String(),
	}

	for _, prefix := range []string{manifest.CommitKeyPrefix, "manifests/", "files/", "chunks/packs/", "chunks/indexes/", "dirs/", "locs/", "logs/"} {
		objs, err := st.List(ctx, prefix)
		if err != nil {
			return nil, err
		}
		for _, obj := range objs {
			if isLive(obj.Key) {
				continue
			}
			if grace > 0 && !obj.LastModified.IsZero() && now.Sub(obj.LastModified) < grace {
				rep.SkippedGrace++
				continue
			}
			if !opts.DryRun {
				if err := st.Delete(ctx, obj.Key); err != nil {
					return nil, fmt.Errorf("clean: delete %s: %w", obj.Key, err)
				}
				if !isRemote {
					if strings.HasPrefix(obj.Key, "chunks/packs/") {
						h := strings.TrimSuffix(strings.TrimPrefix(obj.Key, "chunks/packs/"), ".pack")
						_ = r.DB.DeletePackIndex(h)
					} else if strings.HasPrefix(obj.Key, "chunks/indexes/") {
						_ = r.DB.DeleteIngestedIndex(obj.Key)
					}
				}
			}
			rep.DeletedObjects++
			rep.FreedBytes += obj.Size
			rep.DeletedKeys = append(rep.DeletedKeys, obj.Key)
		}
	}
	sort.Strings(rep.DeletedKeys)
	return rep, nil
}

func (r *Repo) cleanCache(dryRun bool) (*CleanReport, error) {
	cacheDir := workspace.CacheDir(r.RepoRoot)
	rep := &CleanReport{Target: "cache", DryRun: dryRun}
	err := filepath.Walk(cacheDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		rep.DeletedObjects++
		rep.FreedBytes += info.Size()
		if !dryRun {
			_ = os.Remove(path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !dryRun {
		if err := r.Cache.Clear(); err != nil {
			return nil, err
		}
	}
	return rep, nil
}
