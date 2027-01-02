package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

// FetchHistoryOptions selects history metadata and optional content to copy
// from the remote into the durable local store. Depth counts the selected ref
// tip as 1; 0 means all reachable ancestors. With no path selectors the active
// checkout view is used (or the whole tree for a full checkout).
type FetchHistoryOptions struct {
	Refs         []string
	AllRefs      bool
	Depth        int
	AllPaths     bool
	Views        []string
	Paths        []string
	MetadataOnly bool
}

// FetchHistoryReport summarizes one history fetch.
type FetchHistoryReport struct {
	Refs         int   `json:"refs"`
	Commits      int   `json:"snapshots"`
	Manifests    int   `json:"manifests"`
	Chunks       int   `json:"chunks,omitempty"`
	ChunksCopied int   `json:"chunks_copied,omitempty"`
	BytesCopied  int64 `json:"bytes_copied,omitempty"`
	MetadataOnly bool  `json:"metadata_only,omitempty"`
}

// historyPathSelection evaluates which paths participate in a history fetch.
type historyPathSelection struct {
	all           bool
	patterns      []string
	viewMatcher   *view.Matcher
	needAllLeaves bool
}

func (s *historyPathSelection) Match(path string) bool {
	if s == nil || s.all {
		return true
	}
	if s.viewMatcher != nil && s.viewMatcher.Match(path) {
		return true
	}
	for _, pat := range s.patterns {
		if pathMatchesArg(pat, path) {
			return true
		}
	}
	return false
}

func (s *historyPathSelection) pageMayMatch(page manifest.PageRef) bool {
	if s == nil || s.all || s.needAllLeaves {
		return true
	}
	if page.FirstPath == "" || page.LastPath == "" {
		return true
	}
	for _, pat := range s.patterns {
		if rangeOverlapsHistoryPath(page.FirstPath, page.LastPath, pat) {
			return true
		}
	}
	return false
}

// rangeOverlapsHistoryPath conservatively reports whether the sorted manifest
// page range can contain pat or a descendant of pat.
func rangeOverlapsHistoryPath(first, last, pat string) bool {
	if pat == "" {
		return true
	}
	lower := pat
	upper := pat + string([]byte{0xff})
	if last < lower || first > upper {
		return false
	}
	return true
}

func (r *Repo) newHistoryPathSelection(opts FetchHistoryOptions) (*historyPathSelection, bool, error) {
	if opts.AllPaths {
		return &historyPathSelection{all: true}, false, nil
	}
	explicit := len(opts.Paths) > 0 || len(opts.Views) > 0
	sel := &historyPathSelection{}
	for _, p := range opts.Paths {
		p = strings.Trim(strings.TrimSpace(p), "/")
		if p == "" || p == "." {
			sel.all = true
			return sel, explicit, nil
		}
		if strings.ContainsAny(p, "*?[") {
			sel.needAllLeaves = true
		}
		sel.patterns = append(sel.patterns, p)
	}
	if len(opts.Views) > 0 {
		m, err := matcherFor(r.viewRoot(), view.ViewSpec{Views: opts.Views})
		if err != nil {
			return nil, explicit, err
		}
		sel.viewMatcher = m
		sel.needAllLeaves = true
	}
	if !explicit {
		m, err := r.Matcher()
		if err != nil {
			return nil, false, err
		}
		if m.IsFull() {
			return &historyPathSelection{all: true}, false, nil
		}
		sel.viewMatcher = m
		sel.needAllLeaves = true
	}
	return sel, explicit, nil
}

type historyRefTarget struct {
	Label  string
	Commit string
}

// FetchHistory copies selected history metadata (and by default the referenced
// file content) into the local store without changing the working tree.
func (r *Repo) FetchHistory(ctx context.Context, opts FetchHistoryOptions) (*FetchHistoryReport, error) {
	if opts.AllPaths && (len(opts.Paths) > 0 || len(opts.Views) > 0) {
		return nil, fmt.Errorf("repo: --all-paths cannot be combined with paths or --view")
	}
	if opts.AllRefs && len(opts.Refs) > 0 {
		return nil, fmt.Errorf("repo: --all-refs cannot be combined with explicit --ref values")
	}
	if opts.Depth < 0 {
		return nil, fmt.Errorf("repo: history depth must be >= 0")
	}
	if err := r.ensureNoPendingMerge("fetch"); err != nil {
		return nil, err
	}
	sel, explicitPaths, err := r.newHistoryPathSelection(opts)
	if err != nil {
		return nil, err
	}
	targets, err := r.collectHistoryRefs(ctx, opts)
	if err != nil {
		return nil, err
	}
	f := &historyFetcher{
		r:                 r,
		sel:               sel,
		metadataOnly:      opts.MetadataOnly,
		selectedCommits:   map[string]struct{}{},
		selectedManifests: map[string]struct{}{},
		chunks:            map[string]struct{}{},
		chunkLocs:         map[string]chunk.Location{},
	}
	for _, target := range targets {
		if err := f.fetchRef(ctx, target.Commit, opts.Depth); err != nil {
			return nil, err
		}
	}
	if explicitPaths && !f.matched {
		return nil, fmt.Errorf("repo: selected paths/views matched no tracked files in the selected history")
	}
	var copied int
	var bytesCopied int64
	if !opts.MetadataOnly && len(f.chunks) > 0 {
		copied, bytesCopied, err = f.copyContent(ctx)
		if err != nil {
			return nil, err
		}
	}
	if err := r.FlushHistory(ctx); err != nil {
		return nil, err
	}
	return &FetchHistoryReport{
		Refs:         len(targets),
		Commits:      len(f.selectedCommits),
		Manifests:    len(f.selectedManifests),
		Chunks:       len(f.chunks),
		ChunksCopied: copied,
		BytesCopied:  bytesCopied,
		MetadataOnly: opts.MetadataOnly,
	}, nil
}

func (r *Repo) defaultRemoteName() string {
	name := strings.TrimSpace(r.Cfg.DefaultRemote)
	if name == "" {
		name = workspace.DefaultRemoteName
	}
	return name
}

func (r *Repo) resolveHistoryRef(ctx context.Context, label string) (string, error) {
	commit, err := r.ResolveRef(ctx, label)
	if err != nil {
		return "", err
	}
	base := strings.TrimSpace(label)
	if b, _, ok := splitRelativeRef(base); ok {
		base = b
	}
	switch base {
	case "", "HEAD":
		return commit, nil
	}
	if strings.HasPrefix(base, "remote/") {
		branch := strings.TrimPrefix(base, "remote/")
		if r.Remote != nil {
			if obj, _, rerr := manifest.ReadRef(ctx, r.Remote, branch); rerr == nil {
				if err := writeCachedRemoteBranchRef(ctx, r.Local, r.defaultRemoteName(), branch, *obj); err != nil {
					return "", err
				}
			}
		}
		return commit, nil
	}
	if remoteName, branch, ok := r.splitRemoteRef(base); ok {
		if st, canonical, err := r.openRemoteByName(ctx, remoteName); err == nil {
			if obj, _, rerr := manifest.ReadRef(ctx, st, branch); rerr == nil {
				if err := writeCachedRemoteBranchRef(ctx, r.Local, canonical, branch, *obj); err != nil {
					return "", err
				}
			}
		}
		return commit, nil
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, base); err == nil {
		return commit, nil
	}
	if _, _, err := manifest.ReadTag(ctx, r.Local, base); err == nil {
		return commit, nil
	}
	if r.Remote != nil {
		if obj, _, rerr := manifest.ReadRef(ctx, r.Remote, base); rerr == nil {
			if err := writeCachedRemoteBranchRef(ctx, r.Local, r.defaultRemoteName(), base, *obj); err != nil {
				return "", err
			}
			return commit, nil
		}
		if obj, _, rerr := manifest.ReadTag(ctx, r.Remote, base); rerr == nil {
			if err := manifest.PutTag(ctx, r.Local, base, *obj, false); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
				return "", err
			}
			return commit, nil
		}
	}
	return commit, nil
}

func (r *Repo) collectHistoryRefs(ctx context.Context, opts FetchHistoryOptions) ([]historyRefTarget, error) {
	if !opts.AllRefs {
		refs := opts.Refs
		if len(refs) == 0 {
			refs = []string{"HEAD"}
		}
		out := make([]historyRefTarget, 0, len(refs))
		for _, raw := range refs {
			label := strings.TrimSpace(raw)
			if label == "" {
				label = "HEAD"
			}
			commit, err := r.resolveHistoryRef(ctx, label)
			if err != nil {
				return nil, err
			}
			if commit == "" {
				return nil, fmt.Errorf("repo: ref %q has no commits yet", label)
			}
			out = append(out, historyRefTarget{Label: label, Commit: commit})
		}
		return out, nil
	}

	var out []historyRefTarget
	addMap := func(prefix string, refs map[string]manifest.Ref) {
		names := make([]string, 0, len(refs))
		for name := range refs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			ref := refs[name]
			if ref.Commit == "" {
				continue
			}
			out = append(out, historyRefTarget{Label: prefix + name, Commit: ref.Commit})
		}
	}

	localBranches, err := manifest.ListBranches(ctx, r.Local)
	if err != nil {
		return nil, err
	}
	addMap("", localBranches)
	localTags, err := manifest.ListTags(ctx, r.Local)
	if err != nil {
		return nil, err
	}
	addMap("tag:", localTags)

	if r.Remote != nil {
		remoteName := r.defaultRemoteName()
		remoteBranches, err := manifest.ListBranches(ctx, r.Remote)
		if err != nil {
			return nil, err
		}
		addMap("remote/", remoteBranches)
		for name, ref := range remoteBranches {
			if err := writeCachedRemoteBranchRef(ctx, r.Local, remoteName, name, ref); err != nil {
				return nil, err
			}
		}
		remoteTags, err := manifest.ListTags(ctx, r.Remote)
		if err != nil {
			return nil, err
		}
		if len(remoteTags) > 0 {
			if err := manifest.CopyMissingTags(ctx, r.Remote, r.Local); err != nil {
				return nil, err
			}
			addMap("tag:", remoteTags)
		}
	}
	return out, nil
}

type historyFetcher struct {
	r            *Repo
	sel          *historyPathSelection
	metadataOnly bool

	selectedCommits   map[string]struct{}
	selectedManifests map[string]struct{}
	matched           bool
	chunks            map[string]struct{}
	chunkLocs         map[string]chunk.Location
}

func (f *historyFetcher) fetchRef(ctx context.Context, commitHash string, depth int) error {
	type queued struct {
		hash  string
		level int
	}
	queue := []queued{{hash: commitHash, level: 1}}
	seen := map[string]struct{}{}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := queue[0]
		queue = queue[1:]
		if _, dup := seen[item.hash]; dup {
			continue
		}
		seen[item.hash] = struct{}{}
		commit, err := f.loadCommit(ctx, item.hash)
		if err != nil {
			return err
		}
		if _, processed := f.selectedCommits[item.hash]; !processed {
			f.selectedCommits[item.hash] = struct{}{}
			if err := f.processTree(ctx, item.hash, commit); err != nil {
				return err
			}
		}
		if depth == 0 || item.level < depth {
			for _, parent := range commit.Parents {
				if parent != "" {
					queue = append(queue, queued{hash: parent, level: item.level + 1})
				}
			}
		}
	}
	return nil
}

func (f *historyFetcher) loadCommit(ctx context.Context, hash string) (*manifest.Commit, error) {
	if _, err := f.copyObject(ctx, "commits/"+hash+".json", true); err != nil {
		return nil, err
	}
	commit, err := manifest.ReadCommitSealed(ctx, f.r.Local, hash, f.r.Cipher)
	if err != nil {
		return nil, err
	}
	if _, err := f.copyObject(ctx, manifest.CommitLogChunkKey(hash), false); err != nil {
		return nil, err
	}
	return commit, nil
}

func (f *historyFetcher) processTree(ctx context.Context, commitHash string, commit *manifest.Commit) error {
	rootHash := commit.Manifest
	if _, err := f.copyObject(ctx, "manifests/"+rootHash+".zst", true); err != nil {
		return err
	}
	f.selectedManifests[rootHash] = struct{}{}
	if _, err := f.copyObject(ctx, manifest.DirIndexKey(rootHash), false); err != nil {
		return err
	}
	root, err := manifest.LoadSealed(ctx, f.r.Local, rootHash, f.r.Cipher)
	if err != nil {
		return err
	}
	return f.processManifestNode(ctx, rootHash, root)
}

// processManifestNode copies selected pages of a manifest tree node and
// descends internal pages until leaf pages are reached.
func (f *historyFetcher) processManifestNode(ctx context.Context, nodeHash string, node *manifest.Manifest) error {
	if len(node.Pages) == 0 {
		return f.processEntriesForLeaf(ctx, nodeHash, node.Entries)
	}
	for _, page := range node.Pages {
		if !f.sel.pageMayMatch(page) {
			continue
		}
		if _, err := f.copyObject(ctx, "manifests/"+page.Hash+".zst", true); err != nil {
			return err
		}
		f.selectedManifests[page.Hash] = struct{}{}
		child, err := manifest.LoadSealed(ctx, f.r.Local, page.Hash, f.r.Cipher)
		if err != nil {
			return err
		}
		if page.Kind == manifest.KindInternal || child.Kind == manifest.KindInternal || (len(child.Pages) > 0 && len(child.Entries) == 0) {
			if err := f.processManifestNode(ctx, page.Hash, child); err != nil {
				return err
			}
			continue
		}
		if err := f.processEntriesForLeaf(ctx, page.Hash, child.Entries); err != nil {
			return err
		}
	}
	return nil
}

func (f *historyFetcher) processEntriesForLeaf(ctx context.Context, leafHash string, entries []manifest.Entry) error {
	if _, err := f.copyObject(ctx, manifest.LeafAcceleratorKey(leafHash), false); err != nil {
		return err
	}
	var locs map[string]chunk.Location
	if got, err := manifest.ReadLeafChunkLocsSealed(ctx, f.r.Local, leafHash, f.r.Cipher); err == nil {
		locs = got
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	for _, e := range entries {
		if !f.sel.Match(e.Path) {
			continue
		}
		f.matched = true
		if f.metadataOnly {
			continue
		}
		for _, h := range e.Chunks {
			f.chunks[h] = struct{}{}
			if loc, ok := locs[h]; ok {
				f.chunkLocs[h] = loc
			}
		}
	}
	return nil
}

// copyObject copies an object into the durable local store when missing. If
// required is false, a missing source object is ignored. Manifest objects also
// bring their referenced chunk-list recipes into local storage so offline
// manifest reads stay coherent.
func (f *historyFetcher) copyObject(ctx context.Context, key string, required bool) (bool, error) {
	present, err := f.r.localHasObject(ctx, key)
	if err != nil {
		return false, err
	}
	manifestHash, isManifest := manifestObjectHash(key)
	var data []byte
	copied := false
	if present {
		if !isManifest {
			return false, nil
		}
		local, _, lerr := f.r.Local.Get(ctx, key)
		if lerr != nil {
			return false, lerr
		}
		data, err = io.ReadAll(local)
		_ = local.Close()
		if err != nil {
			return false, err
		}
	} else {
		rc, _, gerr := f.r.Content.Get(ctx, key)
		if gerr != nil {
			if !required && errors.Is(gerr, store.ErrNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("repo: fetch history %s: %w", key, gerr)
		}
		data, err = io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return false, err
		}
		if _, err := f.r.Local.PutIfAbsent(ctx, key, bytes.NewReader(data)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			return false, err
		}
		copied = true
	}
	if isManifest {
		if err := f.r.copyManifestRecipeDeps(ctx, f.r.Content, f.r.Local, manifestHash, data); err != nil {
			return copied, err
		}
	}
	return copied, nil
}

func (r *Repo) localHasObject(ctx context.Context, key string) (bool, error) {
	if h, ok := r.Local.(interface{ Has(string) bool }); ok {
		return h.Has(key), nil
	}
	rc, _, err := r.Local.Get(ctx, key)
	if err == nil {
		_ = rc.Close()
		return true, nil
	}
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (r *Repo) localPackAvailable(ctx context.Context, packHash string, cache map[string]bool) bool {
	if cached, ok := cache[packHash]; ok {
		return cached
	}
	available, err := r.localHasObject(ctx, "chunks/packs/"+packHash+".pack")
	if err != nil {
		available = false
	}
	cache[packHash] = available
	return available
}

func (f *historyFetcher) copyContent(ctx context.Context) (int, int64, error) {
	hashes := make([]string, 0, len(f.chunks))
	for h := range f.chunks {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	rows, err := f.r.DB.ChunkLocationsWithSource(hashes)
	if err != nil {
		return 0, 0, err
	}
	packCache := map[string]bool{}
	needed := make([]string, 0, len(hashes))
	for _, h := range hashes {
		if rec, ok := rows[h]; ok && rec.Source == "local" && f.r.localPackAvailable(ctx, rec.Location.PackHash, packCache) {
			continue
		}
		needed = append(needed, h)
	}
	if len(needed) == 0 {
		return 0, 0, nil
	}

	plan := &chunkFetchPlan{
		locs:    map[string]chunk.Location{},
		sources: map[string]string{},
	}
	var missing []string
	for _, h := range needed {
		if rec, ok := rows[h]; ok {
			plan.locs[h] = rec.Location
			plan.sources[h] = rec.Source
			plan.totalItems++
			plan.totalBytes += rec.Location.RawLen
			continue
		}
		if loc, ok := f.chunkLocs[h]; ok {
			plan.locs[h] = loc
			plan.sources[h] = ""
			plan.totalItems++
			plan.totalBytes += loc.RawLen
			continue
		}
		missing = append(missing, h)
	}
	unresolved := append([]string(nil), missing...)
	if len(missing) > 0 && f.r.Remote != nil {
		if syncErr := f.r.SyncIndexes(ctx); syncErr == nil {
			more, _ := f.r.DB.ChunkLocationsWithSource(missing)
			unresolved = unresolved[:0]
			for _, h := range missing {
				if rec, ok := more[h]; ok {
					plan.locs[h] = rec.Location
					plan.sources[h] = rec.Source
					plan.totalItems++
					plan.totalBytes += rec.Location.RawLen
				} else {
					unresolved = append(unresolved, h)
				}
			}
		}
	}

	var progress *chunkFetchProgress
	if plan.totalItems > 0 {
		progress = &chunkFetchProgress{ctx: ctx, plan: plan, counted: map[string]struct{}{}}
		if plan.totalItems > 1 || plan.totalBytes >= 256<<10 {
			reportProgress(ctx, ProgressEvent{
				Phase:      "fetch",
				Label:      "history",
				TotalItems: plan.totalItems,
				TotalBytes: plan.totalBytes,
			})
		}
	}

	w, err := chunk.NewPackWriterWithCipher(f.r.Local, f.r.Cipher)
	if err != nil {
		return 0, 0, err
	}
	w.SetTargetBytes(f.r.PerfConfig().PackTargetBytes)
	defer w.Close()
	addChunk := func(hash string, raw []byte) error {
		h, err := chunk.ParseHex(hash)
		if err != nil {
			return fmt.Errorf("repo: history chunk hash %q: %w", hash, err)
		}
		if w.Has(hash) {
			return nil
		}
		return w.Add(h, raw)
	}

	planned := make([]string, 0, len(plan.locs))
	for h := range plan.locs {
		planned = append(planned, h)
	}
	sort.Strings(planned)
	remaining := planned
	copied := 0
	var bytesCopied int64
	for len(remaining) > 0 {
		got, ferr := f.r.fetchChunksBatch(ctx, plan, remaining, progress)
		if ferr != nil {
			return copied, bytesCopied, ferr
		}
		if len(got) == 0 {
			break
		}
		names := make([]string, 0, len(got))
		for h := range got {
			names = append(names, h)
		}
		sort.Strings(names)
		for _, h := range names {
			raw := got[h]
			if err := addChunk(h, raw); err != nil {
				return copied, bytesCopied, err
			}
			copied++
			bytesCopied += int64(len(raw))
		}
		next := make([]string, 0, len(remaining))
		for _, h := range remaining {
			if _, ok := got[h]; !ok {
				next = append(next, h)
			}
		}
		remaining = next
	}
	// Any chunk without a location from the DB, leaf accelerator, or synced
	// indexes still gets the full per-chunk healing path; if that fails, the
	// error is surfaced rather than silently reporting partial content success.
	remaining = append(remaining, unresolved...)
	for _, h := range remaining {
		raw, ferr := f.r.fetchChunk(ctx, h)
		if ferr != nil {
			return copied, bytesCopied, fmt.Errorf("repo: fetch history chunk %s: %w", h, ferr)
		}
		if err := addChunk(h, raw); err != nil {
			return copied, bytesCopied, err
		}
		copied++
		bytesCopied += int64(len(raw))
	}
	if err := w.Flush(ctx); err != nil {
		return copied, bytesCopied, err
	}
	packs := w.Packs()
	if len(packs) > 0 {
		if err := f.r.indexLocalPacks(ctx, packs); err != nil {
			return copied, bytesCopied, err
		}
	}
	if progress != nil {
		reportProgress(ctx, ProgressEvent{
			Phase:      "fetch",
			Label:      "history",
			DoneItems:  plan.totalItems,
			TotalItems: plan.totalItems,
			DoneBytes:  plan.totalBytes,
			TotalBytes: plan.totalBytes,
			Done:       true,
		})
	}
	return copied, bytesCopied, nil
}

const remoteTrackingRefPrefix = "refs/remotes/"

func remoteTrackingRefKey(remoteName, branch string) string {
	return remoteTrackingRefPrefix + remoteName + "/" + branch
}

func writeCachedRemoteBranchRef(ctx context.Context, st store.Store, remoteName, branch string, ref manifest.Ref) error {
	if err := store.ValidateRefName(branch); err != nil {
		return err
	}
	key := remoteTrackingRefKey(remoteName, branch)
	plain, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 8; attempt++ {
		_, etag, err := st.Get(ctx, key)
		switch {
		case err == nil:
			_, err = st.CompareAndSwap(ctx, key, etag, bytes.NewReader(plain))
		case errors.Is(err, store.ErrNotFound):
			_, err = st.PutIfAbsent(ctx, key, bytes.NewReader(plain))
		default:
			return err
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, store.ErrPreconditionFailed) || errors.Is(err, store.ErrAlreadyExists) {
			continue
		}
		return err
	}
	return fmt.Errorf("repo: cached remote ref %s/%s kept changing; retry", remoteName, branch)
}

func readCachedRemoteBranchRef(ctx context.Context, st store.Store, remoteName, branch string) (*manifest.Ref, error) {
	if err := store.ValidateRefName(branch); err != nil {
		return nil, err
	}
	rc, _, err := st.Get(ctx, remoteTrackingRefKey(remoteName, branch))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var ref manifest.Ref
	if err := json.NewDecoder(rc).Decode(&ref); err != nil {
		return nil, err
	}
	return &ref, nil
}

func listCachedRemoteBranchRefs(ctx context.Context, st store.Store) (map[string]manifest.Ref, error) {
	infos, err := st.List(ctx, remoteTrackingRefPrefix)
	if err != nil {
		return nil, err
	}
	out := make(map[string]manifest.Ref, len(infos))
	for _, info := range infos {
		rc, _, err := st.Get(ctx, info.Key)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, err
		}
		var ref manifest.Ref
		decErr := json.NewDecoder(rc).Decode(&ref)
		_ = rc.Close()
		if decErr != nil {
			return nil, decErr
		}
		out[info.Key] = ref
	}
	return out, nil
}
