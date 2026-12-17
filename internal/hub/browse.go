// Boundary contract (docs/07-hub-and-store-boundary.md): Hub web browsing MUST
// reuse internal/manifest and internal/chunk rather than re-implementing Prolly
// manifest, snapshot, or pack logic. Encrypted repos without a trusted server
// key cannot be inspected here and should be flagged explicitly in the UI/API.

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lobsterco/furl/internal/chunk"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
	"golang.org/x/sync/errgroup"
)

type BrowseBranch struct {
	Name      string
	Snapshot  string
	Manifest  string
	ShortHash string
	UpdatedAt time.Time
	UpdatedBy string
	Protected bool
}

type BrowseTag struct {
	Name      string
	Snapshot  string
	Manifest  string
	ShortHash string
	UpdatedAt time.Time
	UpdatedBy string
}

type BrowseEntry struct {
	Name  string
	Path  string
	Kind  string // "dir" | "file" | "symlink"
	Size  int64
	Files int
}

type BrowseCommit struct {
	Hash             string
	ShortHash        string
	Parents          []string
	Message          string
	Author           string
	CreatedAt        time.Time
	Signed           bool
	SignedUnverified bool
	IsSyncMerge      bool `json:",omitempty"`
	Tags             []string
	Meta             map[string]string
	Statuses         []db.CommitStatus
}

// CommitMetaKV is a single key/value metadata pair rendered in the commit
// metadata modal.
type CommitMetaKV struct {
	Key   string
	Value string
}

// sortedCommitMeta returns all metadata pairs on a commit sorted by key so the
// commit metadata modal renders deterministically.
func sortedCommitMeta(meta map[string]string) []CommitMetaKV {
	if len(meta) == 0 {
		return nil
	}
	out := make([]CommitMetaKV, 0, len(meta))
	for k, v := range meta {
		out = append(out, CommitMetaKV{Key: k, Value: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Subject returns the first line of the commit message.
func (c BrowseCommit) Subject() string {
	msg := strings.ReplaceAll(c.Message, "\r\n", "\n")
	subj, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
	return subj
}

// Body returns the extended commit message after the first line (trimmed), or "".
func (c BrowseCommit) Body() string {
	msg := strings.ReplaceAll(c.Message, "\r\n", "\n")
	_, rest, ok := strings.Cut(strings.TrimSpace(msg), "\n")
	if !ok {
		return ""
	}
	return strings.TrimSpace(rest)
}

type BrowseView struct {
	Name string
	Path string
}

type RepoBrowseState struct {
	Empty         bool
	Encrypted     bool
	Branch        string
	Snapshot      *manifest.Snapshot
	SnapshotHash  string
	Branches      []BrowseBranch
	Tags          []BrowseTag
	Entries       []BrowseEntry
	TotalFiles    int
	TotalBytes    int64
	Views         []BrowseView
	ReadmeName    string
	ReadmeContent string
	DirPath       string
	Breadcrumbs   []Breadcrumb
}

type Breadcrumb struct {
	Name string
	Path string
}

func shortHash(h string) string {
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// checkRepoEncrypted reads config.json and reports whether client-side
// encryption is enabled. store.ErrNotFound means unencrypted (no error); any
// other storage or JSON decode error is returned so callers never cache a
// degraded "unencrypted" result on transient backend errors.
func checkRepoEncrypted(ctx context.Context, st store.Store) (bool, error) {
	rc, _, err := st.Get(ctx, "config.json")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = rc.Close() }()
	var cfg struct {
		Encryption json.RawMessage `json:"encryption"`
	}
	if err := json.NewDecoder(io.LimitReader(rc, 64<<10)).Decode(&cfg); err != nil {
		return false, err
	}
	raw := strings.TrimSpace(string(cfg.Encryption))
	return raw != "" && raw != "null", nil
}

// isRepoEncrypted returns true if the repo has client-side encryption configured.
func isRepoEncrypted(ctx context.Context, st store.Store) bool {
	enc, err := checkRepoEncrypted(ctx, st)
	return err == nil && enc
}

// getRepoMeta returns a repo's branches, tags, and encryption flag from the
// server's short-TTL write-through-invalidated metaCache, fetching all three in
// parallel on miss. Transient config/tag errors never poison metaCache.
func (s *Server) getRepoMeta(ctx context.Context, st store.Store, rp *db.Repo) (cachedRepoMeta, error) {
	if s.metaCache != nil {
		if hit, ok := s.metaCache.Get(rp.ID); ok {
			return hit, nil
		}
	}
	var (
		encrypted bool
		encErr    error
		branches  map[string]manifest.Ref
		brErr     error
		tags      map[string]manifest.Ref
		tagErr    error
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		encrypted, encErr = checkRepoEncrypted(gctx, st)
		return nil
	})
	g.Go(func() error {
		refs, err := manifest.ListBranches(gctx, st)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			brErr = err
			return err
		}
		branches = refs
		return nil
	})
	g.Go(func() error {
		refs, err := manifest.ListTags(gctx, st)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			tagErr = err
			return nil
		}
		tags = refs
		return nil
	})
	if err := g.Wait(); err != nil && brErr != nil {
		return cachedRepoMeta{}, brErr
	}
	meta := cachedRepoMeta{
		Encrypted: encrypted,
		Branches:  branches,
		Tags:      tags,
	}
	if s.metaCache != nil && ctx.Err() == nil && encErr == nil && tagErr == nil {
		ttl := hubMetaTTLManaged
		if rp.StorageMode != "managed" {
			ttl = hubMetaTTLBYOBS
		}
		s.metaCache.Put(rp.ID, meta, ttl)
	}
	return meta, nil
}

func branchesFromRefs(refs map[string]manifest.Ref, rules []db.BranchRule) []BrowseBranch {
	out := make([]BrowseBranch, 0, len(refs))
	for name, ref := range refs {
		prot := false
		for _, r := range rules {
			if matchBranchPattern(r.Pattern, name) {
				prot = true
				break
			}
		}
		out = append(out, BrowseBranch{
			Name:      name,
			Snapshot:  ref.Snapshot,
			Manifest:  ref.Manifest,
			ShortHash: shortHash(ref.Snapshot),
			UpdatedAt: ref.UpdatedAt,
			UpdatedBy: ref.UpdatedBy,
			Protected: prot,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func tagsFromRefs(refs map[string]manifest.Ref) ([]BrowseTag, map[string][]string) {
	out := make([]BrowseTag, 0, len(refs))
	bySnap := make(map[string][]string, len(refs))
	for name, ref := range refs {
		out = append(out, BrowseTag{
			Name:      name,
			Snapshot:  ref.Snapshot,
			Manifest:  ref.Manifest,
			ShortHash: shortHash(ref.Snapshot),
			UpdatedAt: ref.UpdatedAt,
			UpdatedBy: ref.UpdatedBy,
		})
		bySnap[ref.Snapshot] = append(bySnap[ref.Snapshot], name)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	for k := range bySnap {
		sort.Strings(bySnap[k])
	}
	return out, bySnap
}

func listRepoBranches(ctx context.Context, st store.Store, rules []db.BranchRule) ([]BrowseBranch, error) {
	refs, err := manifest.ListBranches(ctx, st)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return branchesFromRefs(refs, rules), nil
}

func listRepoTags(ctx context.Context, st store.Store) ([]BrowseTag, map[string][]string, error) {
	refs, err := manifest.ListTags(ctx, st)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	out, bySnap := tagsFromRefs(refs)
	return out, bySnap, nil
}

func (s *Server) browseRepoTree(ctx context.Context, st store.Store, rp *db.Repo, reqRef, dirPath string, rules []db.BranchRule) (*RepoBrowseState, error) {
	state := &RepoBrowseState{
		DirPath: strings.Trim(dirPath, "/"),
	}
	meta, err := s.getRepoMeta(ctx, st, rp)
	if err != nil {
		return nil, err
	}
	state.Encrypted = meta.Encrypted
	branches := branchesFromRefs(meta.Branches, rules)
	tags, _ := tagsFromRefs(meta.Tags)
	state.Branches = branches
	state.Tags = tags
	if len(branches) == 0 && len(tags) == 0 {
		state.Empty = true
		return state, nil
	}

	branch := strings.TrimSpace(reqRef)
	if branch == "" {
		branch = rp.DefaultBranch
	}
	var snapHash, manifestHash string
	for _, b := range branches {
		if b.Name == branch {
			snapHash = b.Snapshot
			manifestHash = b.Manifest
			break
		}
	}
	if snapHash == "" {
		for _, tg := range tags {
			if tg.Name == branch {
				snapHash = tg.Snapshot
				manifestHash = tg.Manifest
				break
			}
		}
	}
	if snapHash == "" {
		// Fall back to first available branch (or tag) if default doesn't exist yet.
		if reqRef == "" && len(branches) > 0 {
			branch = branches[0].Name
			snapHash = branches[0].Snapshot
			manifestHash = branches[0].Manifest
		} else if reqRef == "" && len(tags) > 0 {
			branch = tags[0].Name
			snapHash = tags[0].Snapshot
			manifestHash = tags[0].Manifest
		} else {
			// Might be a direct snapshot hash.
			snapHash = branch
		}
	}
	state.Branch = branch
	state.SnapshotHash = snapHash

	if state.Encrypted {
		return state, nil
	}

	var snap *manifest.Snapshot
	var dirIdx *manifest.DirIndex
	if manifestHash != "" {
		var snapErr error
		g, gctx := errgroup.WithContext(ctx)
		g.Go(func() error {
			snap, snapErr = manifest.ReadSnapshot(gctx, st, snapHash)
			return nil
		})
		g.Go(func() error {
			dirIdx, _ = manifest.ReadDirIndex(gctx, st, manifestHash)
			return nil
		})
		_ = g.Wait()
		if snapErr != nil {
			return nil, snapErr
		}
	} else {
		snap, err = manifest.ReadSnapshot(ctx, st, snapHash)
		if err != nil {
			return nil, err
		}
		manifestHash = snap.Manifest
		dirIdx, _ = manifest.ReadDirIndex(ctx, st, manifestHash)
	}
	if snap != nil && snap.Manifest != "" && manifestHash != snap.Manifest {
		manifestHash = snap.Manifest
		dirIdx, _ = manifest.ReadDirIndex(ctx, st, manifestHash)
	}
	state.Snapshot = snap
	if manifestHash == "" {
		manifestHash = snap.Manifest
	}

	if dirIdx != nil {
		if state.DirPath != "" {
			if _, ok := dirIdx.Dirs[state.DirPath]; !ok {
				// Distrust a sidecar that has no record for an existing directory:
				// fall back to the manifest and self-heal.
				dirIdx = nil
			}
		}
	}
	if dirIdx != nil {
		populateBrowseStateFromDirIndex(state, dirIdx)
		if state.DirPath == "" && dirIdx.ReadmeEntry != nil {
			locKey := dirIdx.ReadmeLeafHash
			if locKey == "" {
				locKey = manifestHash
			}
			s.loadReadmePreview(ctx, st, rp, locKey, dirIdx.ReadmeEntry, state)
		}
		return state, nil
	}
	return s.browseRepoTreeFromManifest(ctx, st, rp, snap, state)
}

func populateBrowseStateFromDirIndex(state *RepoBrowseState, dirIdx *manifest.DirIndex) {
	state.TotalFiles = dirIdx.TotalFiles
	state.TotalBytes = dirIdx.TotalBytes
	state.Views = nil
	for _, vp := range dirIdx.Views {
		base := strings.TrimSuffix(path.Base(vp), ".view")
		state.Views = append(state.Views, BrowseView{Name: base, Path: vp})
	}
	children := dirIdx.Dirs[state.DirPath]
	state.Entries = make([]BrowseEntry, 0, len(children))
	for _, c := range children {
		state.Entries = append(state.Entries, BrowseEntry{
			Name:  c.Name,
			Path:  c.Path,
			Kind:  c.Kind,
			Size:  c.Size,
			Files: c.Files,
		})
	}
	state.Breadcrumbs = buildBreadcrumbs(state.DirPath)
}

func (s *Server) browseRepoTreeFromManifest(ctx context.Context, st store.Store, rp *db.Repo, snap *manifest.Snapshot, state *RepoBrowseState) (*RepoBrowseState, error) {
	m, err := manifest.Load(ctx, st, snap.Manifest)
	if err != nil {
		return nil, err
	}
	state.TotalFiles = m.TotalFiles
	state.TotalBytes = m.TotalBytes

	var viewEntries []manifest.Entry
	var rawEntries []manifest.Entry
	if state.DirPath == "" {
		rawEntries, err = manifest.Entries(ctx, st, m)
		if err != nil {
			return nil, err
		}
		for _, e := range rawEntries {
			if strings.HasPrefix(e.Path, ".furl/views/") && strings.HasSuffix(e.Path, ".view") {
				viewEntries = append(viewEntries, e)
			}
		}
	} else {
		g, gctx := errgroup.WithContext(ctx)
		g.Go(func() error {
			entries, verr := manifest.WalkPrefix(gctx, st, m, ".furl/views/")
			if verr == nil {
				viewEntries = entries
			}
			return nil
		})
		g.Go(func() error {
			entries, werr := manifest.WalkPrefix(gctx, st, m, state.DirPath+"/")
			if werr != nil {
				return werr
			}
			rawEntries = entries
			return nil
		})
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}
	for _, ve := range viewEntries {
		if strings.HasSuffix(ve.Path, ".view") {
			base := strings.TrimSuffix(path.Base(ve.Path), ".view")
			state.Views = append(state.Views, BrowseView{Name: base, Path: ve.Path})
		}
	}
	state.Entries = aggregateDirEntries(rawEntries, state.DirPath)
	state.Breadcrumbs = buildBreadcrumbs(state.DirPath)

	if state.DirPath == "" {
		for i := range rawEntries {
			e := &rawEntries[i]
			if e.IsSymlink() {
				continue
			}
			low := strings.ToLower(e.Path)
			if low == "readme.md" || low == "readme" || low == "readme.txt" {
				locKey := leafHashForManifestPath(m, e.Path)
				if locKey == "" {
					locKey = snap.Manifest
				}
				s.loadReadmePreview(ctx, st, rp, locKey, e, state)
				break
			}
		}
	}

	snapManifest := snap.Manifest
	if state.DirPath == "" {
		entriesCopy := make([]manifest.Entry, len(rawEntries))
		copy(entriesCopy, rawEntries)
		pagesCopy := append([]manifest.PageRef(nil), m.Pages...)
		s.enqueueBackfill(rp, "dirs/"+snapManifest, func(bgCtx context.Context, rawStore store.Store) {
			idx := manifest.BuildDirIndex(snapManifest, entriesCopy)
			idx.SetReadmeLeafFromPages(pagesCopy)
			_ = manifest.WriteDirIndex(bgCtx, rawStore, idx)
		})
	} else {
		s.enqueueBackfill(rp, "dirs/"+snapManifest, func(bgCtx context.Context, rawStore store.Store) {
			root, lerr := manifest.Load(bgCtx, rawStore, snapManifest)
			if lerr != nil {
				return
			}
			all, eerr := manifest.Entries(bgCtx, rawStore, root)
			if eerr != nil {
				return
			}
			idx := manifest.BuildDirIndex(snapManifest, all)
			idx.SetReadmeLeafFromPages(root.Pages)
			_ = manifest.WriteDirIndex(bgCtx, rawStore, idx)
		})
	}
	return state, nil
}

func leafHashForManifestPath(m *manifest.Manifest, p string) string {
	if m == nil || len(m.Pages) == 0 {
		return ""
	}
	idx := sort.Search(len(m.Pages), func(i int) bool { return m.Pages[i].FirstPath > p }) - 1
	if idx < 0 || idx >= len(m.Pages) {
		return ""
	}
	page := m.Pages[idx]
	if p < page.FirstPath || p > page.LastPath {
		return ""
	}
	return page.Hash
}

func (s *Server) loadReadmePreview(ctx context.Context, st store.Store, rp *db.Repo, locKeyHash string, e *manifest.Entry, state *RepoBrowseState) {
	if e == nil || e.IsSymlink() {
		return
	}
	cacheKey := ""
	if s.objCache != nil && e.FileHash != "" {
		cacheKey = rp.ID + "/readme/" + e.FileHash
		if cached, _, ok := s.objCache.Get(cacheKey); ok {
			state.ReadmeName = e.Path
			state.ReadmeContent = string(cached)
			return
		}
	}
	if data, rerr := s.readEntryBytesForRepo(ctx, st, rp, locKeyHash, *e, 128<<10); rerr == nil && utf8.Valid(data) {
		state.ReadmeName = e.Path
		state.ReadmeContent = string(data)
		if cacheKey != "" && s.objCache != nil {
			s.objCache.Put(cacheKey, data, e.FileHash)
		}
	}
}

func aggregateDirEntries(entries []manifest.Entry, dirPrefix string) []BrowseEntry {
	prefixSlash := ""
	if dirPrefix != "" {
		prefixSlash = dirPrefix + "/"
	}
	type dirAgg struct {
		name  string
		path  string
		size  int64
		files int
	}
	dirs := map[string]*dirAgg{}
	var files []BrowseEntry

	for _, e := range entries {
		if prefixSlash != "" && !strings.HasPrefix(e.Path, prefixSlash) {
			continue
		}
		rest := strings.TrimPrefix(e.Path, prefixSlash)
		if rest == "" {
			continue
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			name := rest[:slash]
			agg, ok := dirs[name]
			if !ok {
				agg = &dirAgg{
					name: name + "/",
					path: prefixSlash + name,
				}
				dirs[name] = agg
			}
			agg.size += e.Size
			agg.files++
			continue
		}
		kind := "file"
		if e.IsSymlink() {
			kind = "symlink"
		}
		files = append(files, BrowseEntry{
			Name: rest,
			Path: e.Path,
			Kind: kind,
			Size: e.Size,
		})
	}
	out := make([]BrowseEntry, 0, len(dirs)+len(files))
	for _, d := range dirs {
		out = append(out, BrowseEntry{
			Name:  d.name,
			Path:  d.path,
			Kind:  "dir",
			Size:  d.size,
			Files: d.files,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return append(out, files...)
}

func buildBreadcrumbs(dirPath string) []Breadcrumb {
	if dirPath == "" {
		return nil
	}
	parts := strings.Split(dirPath, "/")
	out := make([]Breadcrumb, 0, len(parts))
	cur := ""
	for i, p := range parts {
		if i > 0 {
			cur += "/"
		}
		cur += p
		out = append(out, Breadcrumb{Name: p, Path: cur})
	}
	return out
}

func fetchSnapshotsParallel(ctx context.Context, st store.Store, hashes []string) ([]*manifest.Snapshot, error) {
	snaps := make([]*manifest.Snapshot, len(hashes))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for i, h := range hashes {
		i, h := i, h
		g.Go(func() error {
			sn, err := manifest.ReadSnapshot(gctx, st, h)
			if err != nil {
				return err
			}
			snaps[i] = sn
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return snaps, nil
}

func (s *Server) enqueueAncestorsBackfill(rp *db.Repo, snapHash string, tip *manifest.Snapshot) {
	if tip == nil || len(tip.Parents) == 0 {
		return
	}
	firstParent := tip.Parents[0]
	s.enqueueBackfill(rp, "ancestors/"+snapHash, func(bgCtx context.Context, rawStore store.Store) {
		ancestors := make([]string, 0, manifest.MaxSnapshotAncestors)
		seen := map[string]struct{}{}
		cur := firstParent
		for cur != "" && len(ancestors) < manifest.MaxSnapshotAncestors {
			if _, dup := seen[cur]; dup {
				break
			}
			sn, err := manifest.ReadSnapshot(bgCtx, rawStore, cur)
			if err != nil {
				break
			}
			seen[cur] = struct{}{}
			ancestors = append(ancestors, cur)
			if len(sn.Parents) == 0 {
				break
			}
			cur = sn.Parents[0]
		}
		if len(ancestors) == 0 {
			return
		}
		_ = manifest.WriteAncestors(bgCtx, rawStore, &manifest.AncestorList{
			Version:   manifest.AncestorListVersion,
			Snapshot:  snapHash,
			Ancestors: ancestors,
		})
	})
}

func readRepoLog(ctx context.Context, s *Server, st store.Store, hubDB *db.Store, rp *db.Repo, snapHash string, limit int, tagsBySnap map[string][]string) ([]BrowseCommit, []string, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	metaKeysSet := map[string]struct{}{}
	var out []BrowseCommit
	var hashes []string
	allowed := allowedSignersForRepo(ctx, hubDB, rp)

	if tagsBySnap == nil {
		_, tagsBySnap, _ = listRepoTags(ctx, st)
	}

	seen := map[string]struct{}{}
	addCommit := func(hash string, snap *manifest.Snapshot) {
		for k := range snap.Meta {
			metaKeysSet[k] = struct{}{}
		}
		hashes = append(hashes, hash)
		signed, unverified := verifyCommitSignature(snap, allowed)
		out = append(out, BrowseCommit{
			Hash:             hash,
			ShortHash:        shortHash(hash),
			Parents:          snap.Parents,
			Message:          snap.Message,
			Author:           snap.DisplayAuthor(),
			CreatedAt:        snap.CreatedAt,
			Signed:           signed,
			SignedUnverified: unverified,
			Tags:             tagsBySnap[hash],
			Meta:             snap.Meta,
		})
	}

	tip, err := manifest.ReadSnapshot(ctx, st, snapHash)
	if err != nil {
		return nil, nil, err
	}
	seen[snapHash] = struct{}{}
	addCommit(snapHash, tip)

	ancestors := append([]string(nil), tip.Ancestors...)
	sidecarFound := false
	if len(ancestors) == 0 {
		if list, aerr := manifest.ReadAncestors(ctx, st, snapHash); aerr == nil {
			sidecarFound = true
			ancestors = list
		}
	}
	hasAncestorHints := len(ancestors) > 0 || sidecarFound

	if len(out) < limit && hasAncestorHints && len(ancestors) > 0 {
		want := limit - len(out)
		take := len(ancestors)
		if take > want {
			take = want
		}
		if take > 0 {
			snaps, perr := fetchSnapshotsParallel(ctx, st, ancestors[:take])
			if perr != nil {
				return nil, nil, perr
			}
			var lastSnap *manifest.Snapshot
			stopped := false
			for i := 0; i < take; i++ {
				h := ancestors[i]
				if _, dup := seen[h]; dup {
					stopped = true
					break
				}
				if snaps[i] == nil {
					stopped = true
					break
				}
				seen[h] = struct{}{}
				addCommit(h, snaps[i])
				lastSnap = snaps[i]
				if len(out) >= limit {
					break
				}
			}
			if !stopped && len(out) < limit && take == len(ancestors) && lastSnap != nil && len(lastSnap.Parents) > 0 {
				cur := lastSnap.Parents[0]
				for cur != "" && len(out) < limit {
					if _, dup := seen[cur]; dup {
						break
					}
					seen[cur] = struct{}{}
					sn, rerr := manifest.ReadSnapshot(ctx, st, cur)
					if rerr != nil {
						return nil, nil, rerr
					}
					addCommit(cur, sn)
					if len(sn.Parents) == 0 {
						break
					}
					cur = sn.Parents[0]
				}
			}
		}
	} else if len(out) < limit {
		if !hasAncestorHints && len(tip.Parents) > 0 {
			s.enqueueAncestorsBackfill(rp, snapHash, tip)
		}
		cur := ""
		if len(tip.Parents) > 0 {
			cur = tip.Parents[0]
		}
		for cur != "" && len(out) < limit {
			if _, dup := seen[cur]; dup {
				break
			}
			seen[cur] = struct{}{}
			sn, rerr := manifest.ReadSnapshot(ctx, st, cur)
			if rerr != nil {
				return nil, nil, rerr
			}
			addCommit(cur, sn)
			if len(sn.Parents) == 0 {
				break
			}
			cur = sn.Parents[0]
		}
	}

	if hubDB != nil && rp != nil && len(hashes) > 0 {
		if statusMap, serr := hubDB.ListCommitStatusesForSnapshots(ctx, rp.ID, hashes); serr == nil {
			for i := range out {
				out[i].Statuses = statusMap[out[i].Hash]
			}
		}
	}

	metaKeys := make([]string, 0, len(metaKeysSet))
	for k := range metaKeysSet {
		metaKeys = append(metaKeys, k)
	}
	sort.Strings(metaKeys)
	return out, metaKeys, nil
}

// findEntryAtRef resolves ref (branch, tag, or raw snapshot hash) through the
// cached repo metadata and locates filePath in a single Prolly leaf.
func (s *Server) findEntryAtRef(ctx context.Context, st store.Store, rp *db.Repo, meta cachedRepoMeta, ref, filePath string) (*manifest.Entry, string, string, string, error) {
	ref = strings.TrimSpace(ref)
	var snapHash, manifestHash string
	if br, ok := meta.Branches[ref]; ok {
		snapHash = br.Snapshot
		manifestHash = br.Manifest
	} else if tg, ok := meta.Tags[ref]; ok {
		snapHash = tg.Snapshot
		manifestHash = tg.Manifest
	} else if rf, _, rerr := manifest.ReadRef(ctx, st, ref); rerr == nil {
		snapHash = rf.Snapshot
		manifestHash = rf.Manifest
	} else if tg, _, terr := manifest.ReadTag(ctx, st, ref); terr == nil {
		snapHash = tg.Snapshot
		manifestHash = tg.Manifest
	} else {
		snapHash = ref
	}
	if snapHash == "" {
		return nil, "", "", "", store.ErrNotFound
	}
	if manifestHash == "" {
		snap, err := manifest.ReadSnapshot(ctx, st, snapHash)
		if err != nil {
			return nil, snapHash, "", "", err
		}
		manifestHash = snap.Manifest
	}
	m, err := manifest.Load(ctx, st, manifestHash)
	if err != nil {
		return nil, snapHash, manifestHash, "", err
	}
	filePath = strings.Trim(filePath, "/")
	entry, leafHash, err := manifest.FindEntry(ctx, st, m, filePath)
	if err != nil {
		return nil, snapHash, manifestHash, leafHash, err
	}
	return entry, snapHash, manifestHash, leafHash, nil
}

// repoReadStore carries the server-side context used by readEntryBytes so blob
// viewers transparently use the locs/ chunk-locator fast path.
type repoReadStore struct {
	store.Store
	s          *Server
	rp         *db.Repo
	locKeyHash string
}

// readEntryBytes materializes up to maxBytes of one file entry directly from
// blob storage pack byte ranges without cloning the repository.
func readEntryBytes(ctx context.Context, st store.Store, entry manifest.Entry, maxBytes int64) ([]byte, error) {
	if rs, ok := st.(*repoReadStore); ok {
		return rs.s.readEntryBytesWithLocs(ctx, rs.Store, rs.rp, rs.locKeyHash, entry, maxBytes)
	}
	if entry.Size == 0 || len(entry.Chunks) == 0 {
		return nil, nil
	}
	needed := map[string]struct{}{}
	for _, h := range entry.Chunks {
		needed[h] = struct{}{}
	}
	locs, err := locateChunks(ctx, st, needed)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, h := range entry.Chunks {
		loc, ok := locs[h]
		if !ok {
			return nil, fmt.Errorf("hub: chunk %s not found in pack indexes", shortHash(h))
		}
		raw, err := chunk.ReadChunk(ctx, st, loc.PackHash, chunk.PackEntry{
			Hash:        h,
			Offset:      loc.Offset,
			StoredLen:   loc.StoredLen,
			RawLen:      loc.RawLen,
			Compression: loc.Compression,
		})
		if err != nil {
			return nil, err
		}
		if maxBytes > 0 && int64(buf.Len())+int64(len(raw)) > maxBytes {
			rem := maxBytes - int64(buf.Len())
			if rem > 0 {
				buf.Write(raw[:rem])
			}
			break
		}
		buf.Write(raw)
	}
	return buf.Bytes(), nil
}

func (s *Server) readEntryBytesForRepo(ctx context.Context, st store.Store, rp *db.Repo, locKeyHash string, entry manifest.Entry, maxBytes int64) ([]byte, error) {
	return s.readEntryBytesWithLocsOpt(ctx, st, rp, locKeyHash, entry, maxBytes, false)
}

func (s *Server) enqueueLocsBackfill(rp *db.Repo, locKeyHash string) {
	if locKeyHash == "" {
		return
	}
	s.enqueueBackfill(rp, "locs/"+locKeyHash, func(bgCtx context.Context, rawStore store.Store) {
		m, err := manifest.Load(bgCtx, rawStore, locKeyHash)
		if err != nil {
			return
		}
		needed := map[string]struct{}{}
		for _, e := range m.Entries {
			for _, h := range e.Chunks {
				needed[h] = struct{}{}
			}
		}
		if len(needed) == 0 {
			return
		}
		locs, lerr := locateChunks(bgCtx, rawStore, needed)
		if lerr != nil {
			return
		}
		sidecar := manifest.BuildLeafChunkLocs(locKeyHash, m.Entries, func(h string) (chunk.Location, bool) {
			loc, ok := locs[h]
			return loc, ok
		})
		if sidecar == nil {
			return
		}
		_ = manifest.WriteLeafChunkLocs(bgCtx, rawStore, sidecar)
	})
}

// locateEntryChunks resolves every chunk location for entry through the
// locs/<locKeyHash>.zst sidecar fast path (0 index List/GET calls), falling
// back to pack indexes/ and enqueuing a self-healing backfill on a miss.
func (s *Server) locateEntryChunks(ctx context.Context, st store.Store, rp *db.Repo, locKeyHash string, entry manifest.Entry) (map[string]chunk.Location, error) {
	return s.locateEntryChunksOpt(ctx, st, rp, locKeyHash, entry, true)
}

func (s *Server) locateEntryChunksOpt(ctx context.Context, st store.Store, rp *db.Repo, locKeyHash string, entry manifest.Entry, allowBackfill bool) (map[string]chunk.Location, error) {
	if entry.Size == 0 || len(entry.Chunks) == 0 {
		return nil, nil
	}
	needed := make(map[string]struct{}, len(entry.Chunks))
	for _, h := range entry.Chunks {
		needed[h] = struct{}{}
	}
	if locKeyHash != "" {
		if sidecar, err := manifest.ReadLeafChunkLocs(ctx, st, locKeyHash); err == nil {
			complete := true
			for h := range needed {
				if _, ok := sidecar[h]; !ok {
					complete = false
					break
				}
			}
			if complete {
				out := make(map[string]chunk.Location, len(needed))
				for h := range needed {
					out[h] = sidecar[h]
				}
				return out, nil
			}
		}
	}
	locs, err := locateChunks(ctx, st, needed)
	if err != nil {
		return nil, err
	}
	if allowBackfill {
		s.enqueueLocsBackfill(rp, locKeyHash)
	}
	for _, h := range entry.Chunks {
		if _, ok := locs[h]; !ok {
			return nil, fmt.Errorf("hub: chunk %s not found in pack indexes", shortHash(h))
		}
	}
	return locs, nil
}

func (s *Server) readChunkWithFallback(ctx context.Context, st store.Store, locs map[string]chunk.Location, h string) ([]byte, error) {
	loc, ok := locs[h]
	if !ok {
		return nil, fmt.Errorf("hub: chunk %s not found in pack indexes", shortHash(h))
	}
	raw, err := chunk.ReadChunk(ctx, st, loc.PackHash, chunk.PackEntry{
		Hash:        h,
		Offset:      loc.Offset,
		StoredLen:   loc.StoredLen,
		RawLen:      loc.RawLen,
		Compression: loc.Compression,
	})
	if err == nil {
		return raw, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	found, lerr := locateChunksExcluding(ctx, st, map[string]struct{}{h: {}}, map[string]struct{}{loc.PackHash: {}})
	if lerr != nil {
		return nil, lerr
	}
	retryLoc, ok := found[h]
	if !ok {
		return nil, err
	}
	locs[h] = retryLoc
	return chunk.ReadChunk(ctx, st, retryLoc.PackHash, chunk.PackEntry{
		Hash:        h,
		Offset:      retryLoc.Offset,
		StoredLen:   retryLoc.StoredLen,
		RawLen:      retryLoc.RawLen,
		Compression: retryLoc.Compression,
	})
}

func (s *Server) readEntryBytesWithLocs(ctx context.Context, st store.Store, rp *db.Repo, locKeyHash string, entry manifest.Entry, maxBytes int64) ([]byte, error) {
	return s.readEntryBytesWithLocsOpt(ctx, st, rp, locKeyHash, entry, maxBytes, true)
}

func (s *Server) readEntryBytesWithLocsOpt(ctx context.Context, st store.Store, rp *db.Repo, locKeyHash string, entry manifest.Entry, maxBytes int64, allowBackfill bool) ([]byte, error) {
	if entry.Size == 0 || len(entry.Chunks) == 0 {
		return nil, nil
	}
	locs, err := s.locateEntryChunksOpt(ctx, st, rp, locKeyHash, entry, allowBackfill)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, h := range entry.Chunks {
		raw, err := s.readChunkWithFallback(ctx, st, locs, h)
		if err != nil {
			return nil, err
		}
		if maxBytes > 0 && int64(buf.Len())+int64(len(raw)) > maxBytes {
			rem := maxBytes - int64(buf.Len())
			if rem > 0 {
				buf.Write(raw[:rem])
			}
			break
		}
		buf.Write(raw)
	}
	return buf.Bytes(), nil
}

// prepareEntryChunks locates every chunk for entry up front so HTTP handlers
// can return a proper 500 error before committing response headers.
func (s *Server) prepareEntryChunks(ctx context.Context, st store.Store, rp *db.Repo, locKeyHash string, entry manifest.Entry) (map[string]chunk.Location, error) {
	if entry.Size == 0 || len(entry.Chunks) == 0 {
		return nil, nil
	}
	return s.locateEntryChunks(ctx, st, rp, locKeyHash, entry)
}

// streamEntryBytes streams file chunks directly to w one chunk at a time so
// large raw downloads never buffer the entire file in memory.
func (s *Server) streamEntryBytes(ctx context.Context, st store.Store, entry manifest.Entry, locs map[string]chunk.Location, w io.Writer) error {
	if entry.Size == 0 || len(entry.Chunks) == 0 {
		return nil
	}
	for _, h := range entry.Chunks {
		raw, err := s.readChunkWithFallback(ctx, st, locs, h)
		if err != nil {
			return err
		}
		if _, err := w.Write(raw); err != nil {
			return err
		}
	}
	return nil
}

func isCompactedIndexKey(key string) bool {
	return strings.HasPrefix(key, "indexes/c-")
}

// sortIndexInfosForLookup orders indexes for chunk lookup: compacted
// indexes/c-* objects first (newest LastModified, then largest Size), then
// small uncompacted .idx objects newest first.
func sortIndexInfosForLookup(infos []store.ObjectInfo) []store.ObjectInfo {
	out := append([]store.ObjectInfo(nil), infos...)
	sort.SliceStable(out, func(i, j int) bool {
		ci := isCompactedIndexKey(out[i].Key)
		cj := isCompactedIndexKey(out[j].Key)
		if ci != cj {
			return ci
		}
		if !out[i].LastModified.Equal(out[j].LastModified) {
			return out[i].LastModified.After(out[j].LastModified)
		}
		if ci && out[i].Size != out[j].Size {
			return out[i].Size > out[j].Size
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func locateChunks(ctx context.Context, st store.Store, needed map[string]struct{}) (map[string]chunk.Location, error) {
	return locateChunksExcluding(ctx, st, needed, nil)
}

func locateChunksExcluding(ctx context.Context, st store.Store, needed map[string]struct{}, excludePacks map[string]struct{}) (map[string]chunk.Location, error) {
	if len(needed) == 0 {
		return map[string]chunk.Location{}, nil
	}
	infos, err := st.List(ctx, "indexes/")
	if err != nil {
		return nil, err
	}
	found := make(map[string]chunk.Location, len(needed))
	if len(infos) == 0 {
		return found, nil
	}
	sorted := sortIndexInfosForLookup(infos)

	readIndex := func(rctx context.Context, info store.ObjectInfo) (map[string]chunk.Location, error) {
		rc, _, gerr := st.Get(rctx, info.Key)
		if gerr != nil {
			return nil, gerr
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return nil, rerr
		}
		idx, perr := chunk.ParseIndex(data)
		if perr != nil {
			return nil, nil
		}
		out := make(map[string]chunk.Location)
		for _, p := range idx.Packs {
			if excludePacks != nil {
				if _, skip := excludePacks[p.PackHash]; skip {
					continue
				}
			}
			for _, c := range p.Chunks {
				if _, want := needed[c.Hash]; !want {
					continue
				}
				if _, exists := out[c.Hash]; exists {
					continue
				}
				out[c.Hash] = chunk.Location{
					PackHash:    p.PackHash,
					Offset:      c.Offset,
					StoredLen:   c.StoredLen,
					RawLen:      c.RawLen,
					Compression: c.Compression,
				}
			}
		}
		return out, nil
	}
	merge := func(res map[string]chunk.Location) {
		for h, loc := range res {
			if _, ok := found[h]; !ok {
				found[h] = loc
			}
		}
	}

	// Wave 0: read the highest-priority index alone so a single compacted
	// c-* index satisfies the lookup with exactly one GET and zero other reads.
	res, rerr := readIndex(ctx, sorted[0])
	if rerr != nil {
		return nil, rerr
	}
	merge(res)
	if len(found) == len(needed) {
		return found, nil
	}

	const waveSize = 8
	for start := 1; start < len(sorted) && len(found) < len(needed); start += waveSize {
		end := start + waveSize
		if end > len(sorted) {
			end = len(sorted)
		}
		wave := sorted[start:end]
		results := make([]map[string]chunk.Location, len(wave))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(waveSize)
		for i, info := range wave {
			i, info := i, info
			g.Go(func() error {
				r, err := readIndex(gctx, info)
				if err != nil {
					return err
				}
				results[i] = r
				return nil
			})
		}
		if werr := g.Wait(); werr != nil {
			return nil, werr
		}
		for _, r := range results {
			merge(r)
		}
	}
	return found, nil
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
