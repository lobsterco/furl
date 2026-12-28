package repo

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/view"
)

func jsonMarshal(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (r *Repo) guardFetchOverwrites(ctx context.Context, toWrite []manifest.Entry, force bool) error {
	if force || len(toWrite) == 0 {
		return nil
	}
	var existing []string
	// A nil map on load failure preserves entryForFile's per-path GetStat fallback.
	cachedStats, _ := r.DB.LoadStats(r.checkoutID())
	for _, e := range toWrite {
		abs, err := safeJoinRepo(r.Dir, e.Path)
		if err != nil {
			return err
		}
		fi, statErr := os.Lstat(abs)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil {
			existing = append(existing, e.Path)
			continue
		}
		// An identical clean copy already on disk is safe to leave/replace.
		if e.IsSymlink() {
			if fi.Mode()&os.ModeSymlink != 0 {
				if target, lerr := os.Readlink(abs); lerr == nil && target == e.LinkTarget {
					continue
				}
			}
			existing = append(existing, e.Path)
			continue
		}
		if !fi.Mode().IsRegular() || fi.Size() != e.Size {
			existing = append(existing, e.Path)
			continue
		}
		disk, ferr := r.entryForFile(ctx, e.Path, abs, nil, nil, cachedStats, nil)
		if ferr != nil || disk.FileHash != e.FileHash || disk.NormalizedKind() != e.NormalizedKind() || disk.Mode != e.Mode {
			existing = append(existing, e.Path)
		}
	}
	if len(existing) == 0 {
		return nil
	}
	sort.Strings(existing)
	return fmt.Errorf("repo: refusing to overwrite existing local files while fetching: %s (pass --force to replace)", strings.Join(existing, ", "))
}

// Fetch materializes more of the current commit into the working tree. Target
// is either a named view (when asView is true or a matching .view exists) or a
// path/glob to include. Also cancels any pending remote-only deletion for
// newly fetched paths.
func (r *Repo) Fetch(ctx context.Context, target string, asView bool) (int, error) {
	return r.FetchWithOptions(ctx, target, asView, false)
}

func (r *Repo) FetchWithOptions(ctx context.Context, target string, asView, force bool) (int, error) {
	if target == "" {
		return r.FetchFullWithOptions(ctx, force)
	}
	if asView || viewExists(r.viewRoot(), target) {
		return r.FetchPaths(ctx, nil, []string{target}, false, force)
	}
	return r.FetchPaths(ctx, []string{target}, nil, false, force)
}

// FetchPaths expands the checkout view with the union of paths and named views
// and materializes any newly matched current-HEAD files. allPaths replaces the
// view and path selectors with the full repository tree. Literal directory
// paths also include their descendants.
func (r *Repo) FetchPaths(ctx context.Context, paths, views []string, allPaths, force bool) (int, error) {
	if allPaths && (len(paths) > 0 || len(views) > 0) {
		return 0, fmt.Errorf("repo: --all-paths cannot be combined with paths or --view")
	}
	if !allPaths && len(paths) == 0 && len(views) == 0 {
		return 0, fmt.Errorf("repo: fetch needs a path/glob, --view <name>, or --all-paths")
	}
	if err := r.ensureNoPendingMerge("fetch"); err != nil {
		return 0, err
	}
	oldMatcher, err := r.Matcher()
	if err != nil {
		return 0, err
	}

	spec := r.Info.View
	if allPaths {
		spec = view.FullSpec()
	} else {
		for _, v := range views {
			spec.Views = appendUnique(spec.Views, v)
		}
		for _, p := range paths {
			p = strings.Trim(strings.TrimSpace(p), "/")
			if p == "" || p == "." {
				spec = view.FullSpec()
				break
			}
			spec.ExpandInclude(p)
			if !strings.ContainsAny(p, "*?[") {
				spec.ExpandInclude(p + "/**")
			}
		}
	}

	newMatcher, err := matcherFor(r.viewRoot(), spec)
	if err != nil {
		return 0, err
	}

	m, _, err := r.manifestAndHash(ctx, r.Info.Head)
	if err != nil {
		return 0, err
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		return 0, err
	}
	if len(paths) > 0 && !allPaths {
		for _, p := range paths {
			p = strings.Trim(strings.TrimSpace(p), "/")
			if p == "" || p == "." {
				continue
			}
			matched := false
			for _, e := range entries {
				if pathMatchesArg(p, e.Path) {
					matched = true
					break
				}
			}
			if !matched {
				return 0, fmt.Errorf("repo: path %q did not match any tracked file", p)
			}
		}
	}

	var toWrite []manifest.Entry
	matched := false
	for _, e := range entries {
		if newMatcher.Match(e.Path) {
			matched = true
			if !oldMatcher.Match(e.Path) {
				toWrite = append(toWrite, e)
			}
		}
	}
	if !matched && len(paths) > 0 {
		return 0, fmt.Errorf("repo: paths %q did not match any tracked file", strings.Join(paths, ", "))
	}
	if err := r.guardFetchOverwrites(ctx, toWrite, force); err != nil {
		return 0, err
	}
	if err := r.writeEntries(ctx, r.Dir, newMatcher, toWrite, r.Dir); err != nil {
		return 0, err
	}

	// Cancel any pending remote deletion for paths that are now materialized.
	if len(r.Info.PendingOverrides) > 0 {
		var kept []workspace.ManifestOverride
		for _, ov := range r.Info.PendingOverrides {
			if ov.Deleted && newMatcher.Match(ov.Path) {
				continue
			}
			kept = append(kept, ov)
		}
		r.Info.PendingOverrides = kept
	}

	r.Info.View = spec
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return 0, err
	}
	if err := r.register(); err != nil {
		return 0, err
	}
	return len(toWrite), nil
}

// Evict drops clean, materialized paths from local disk while keeping them in
// the repository and in future commits.
func (r *Repo) Evict(ctx context.Context, target string, force bool) (int, error) {
	if err := r.ensureNoPendingMerge("evict"); err != nil {
		return 0, err
	}
	oldMatcher, err := r.Matcher()
	if err != nil {
		return 0, err
	}
	spec := r.Info.View
	spec.Shrink(target)

	newMatcher, err := matcherFor(r.viewRoot(), spec)
	if err != nil {
		return 0, err
	}

	m, _, err := r.manifestAndHash(ctx, r.Info.Head)
	if err != nil {
		return 0, err
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		return 0, err
	}

	type removeItem struct {
		path string
		abs  string
	}
	var (
		dirty    []string
		toRemove []removeItem
		matched  bool
	)
	var cachedStats map[string]workspace.StatRow
	if !force {
		cachedStats, _ = r.DB.LoadStats(r.checkoutID())
	}
	for _, e := range entries {
		if !pathMatchesArg(target, e.Path) {
			continue
		}
		matched = true
		if !oldMatcher.Match(e.Path) || newMatcher.Match(e.Path) {
			continue
		}
		abs, err := safeJoinRepo(r.Dir, e.Path)
		if err != nil {
			return 0, err
		}
		if _, statErr := os.Lstat(abs); statErr != nil {
			continue
		}
		if !force {
			disk, ferr := r.entryForFile(ctx, e.Path, abs, nil, nil, cachedStats, nil)
			if ferr != nil {
				return 0, ferr
			}
			if disk.FileHash != e.FileHash {
				dirty = append(dirty, e.Path)
				continue
			}
		}
		toRemove = append(toRemove, removeItem{path: e.Path, abs: abs})
	}
	if !matched {
		return 0, fmt.Errorf("repo: path %q did not match any tracked file", target)
	}
	if len(dirty) > 0 {
		sort.Strings(dirty)
		return 0, fmt.Errorf("repo: refusing to evict modified files: %v (pass --force to discard)", dirty)
	}
	removedPaths := make([]string, 0, len(toRemove))
	for _, item := range toRemove {
		removeFileAndEmptyParents(r.Dir, item.abs)
		removedPaths = append(removedPaths, item.path)
	}
	if len(removedPaths) > 0 {
		_ = r.DB.DeleteStats(r.checkoutID(), removedPaths)
	}
	removed := len(toRemove)

	r.Info.View = spec
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return 0, err
	}
	if err := r.register(); err != nil {
		return 0, err
	}
	return removed, nil
}

// Remove marks tracked files for deletion in the next commit. Materialized
// [local] files are deleted from disk (refusing if modified unless force);
// unmaterialized [remote] files are queued via PendingOverrides so an 8 GB
// remote file can be deleted without downloading a byte.
func (r *Repo) Remove(ctx context.Context, target string, force bool) (int, error) {
	if err := r.ensureNoPendingMerge("rm"); err != nil {
		return 0, err
	}
	matcher, err := r.Matcher()
	if err != nil {
		return 0, err
	}
	m, _, err := r.manifestAndHash(ctx, r.Info.Head)
	if err != nil {
		return 0, err
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		return 0, err
	}

	type removeItem struct {
		path string
		abs  string
	}
	var (
		dirty    []string
		toRemove []removeItem
		pending  []string
		removed  int
	)
	var cachedStats map[string]workspace.StatRow
	if !force {
		cachedStats, _ = r.DB.LoadStats(r.checkoutID())
	}
	for _, e := range entries {
		if !pathMatchesArg(target, e.Path) {
			continue
		}
		if matcher.Match(e.Path) {
			abs, err := safeJoinRepo(r.Dir, e.Path)
			if err != nil {
				return 0, err
			}
			if _, statErr := os.Lstat(abs); statErr == nil {
				if !force {
					disk, ferr := r.entryForFile(ctx, e.Path, abs, nil, nil, cachedStats, nil)
					if ferr != nil {
						return 0, ferr
					}
					if disk.FileHash != e.FileHash {
						dirty = append(dirty, e.Path)
						continue
					}
				}
				toRemove = append(toRemove, removeItem{path: e.Path, abs: abs})
			}
			removed++
			continue
		}
		// Unmaterialized [remote] file: record manifest-level deletion with zero download.
		pending = append(pending, e.Path)
		removed++
	}
	if len(dirty) > 0 {
		sort.Strings(dirty)
		return 0, fmt.Errorf("repo: refusing to remove modified files: %v (pass --force to discard)", dirty)
	}
	if removed == 0 {
		return 0, fmt.Errorf("repo: path %q did not match any tracked file", target)
	}
	removedPaths := make([]string, 0, len(toRemove))
	for _, item := range toRemove {
		removeFileAndEmptyParents(r.Dir, item.abs)
		removedPaths = append(removedPaths, item.path)
	}
	if len(removedPaths) > 0 {
		_ = r.DB.DeleteStats(r.checkoutID(), removedPaths)
	}
	for _, p := range pending {
		r.setPendingOverride(workspace.ManifestOverride{Path: p, Deleted: true})
	}

	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return 0, err
	}
	if err := r.register(); err != nil {
		return 0, err
	}
	return removed, nil
}

func isViewDefPath(p string) bool {
	return strings.HasPrefix(p, ".furl/views/")
}

func viewDefEntriesFrom(entries []manifest.Entry) ([]manifest.Entry, map[string]struct{}) {
	var views []manifest.Entry
	paths := map[string]struct{}{}
	for _, e := range entries {
		if isViewDefPath(e.Path) && !e.IsSymlink() {
			views = append(views, e)
			paths[e.Path] = struct{}{}
		}
	}
	return views, paths
}

func viewDefHashes(views []manifest.Entry) map[string]string {
	out := make(map[string]string, len(views))
	for _, e := range views {
		out[e.Path] = e.FileHash
	}
	return out
}

func (r *Repo) viewDefsFromManifest(ctx context.Context, m *manifest.Manifest) ([]manifest.Entry, map[string]struct{}, error) {
	entries, err := manifest.WalkPrefixSealed(ctx, r.Content, m, ".furl/views/", r.Cipher)
	if err != nil {
		return nil, nil, err
	}
	views, paths := viewDefEntriesFrom(entries)
	return views, paths, nil
}

// viewRoot returns the checkout directory whose .furl/views definitions should
// be used. Each checkout keeps its own historical view files; legacy worktrees
// without a hydrated .furl/views directory fall back to the shared repo root.
func (r *Repo) viewRoot() string {
	if r.Dir != "" {
		if r.Dir == r.RepoRoot {
			return r.Dir
		}
		if fi, err := os.Stat(view.ViewsDir(r.Dir)); err == nil && fi.IsDir() {
			return r.Dir
		}
		if r.RepoRoot != "" {
			return r.RepoRoot
		}
		return r.Dir
	}
	return r.RepoRoot
}

// effectiveViewDefContents returns the view-file bytes that will be on disk
// after syncing target into targetDir. Unchanged tracked view files that have
// local uncommitted edits are preserved and their on-disk bytes are returned.
func (r *Repo) effectiveViewDefContents(ctx context.Context, targetDir string, target []manifest.Entry, oldHashes map[string]string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(target))
	for _, e := range target {
		if oldHashes != nil {
			if oldHash, ok := oldHashes[e.Path]; ok && oldHash == e.FileHash {
				if abs, err := safeJoinRepo(targetDir, e.Path); err == nil {
					if fi, statErr := os.Lstat(abs); statErr == nil && fi.Mode().IsRegular() {
						if data, rerr := os.ReadFile(abs); rerr == nil {
							out[e.Path] = data
							continue
						}
					}
				}
			}
		}
		data, err := r.ReadEntry(ctx, e)
		if err != nil {
			return nil, fmt.Errorf("read view %s: %w", e.Path, err)
		}
		out[e.Path] = data
	}
	return out, nil
}

// compileViewMatcherFromContents compiles spec against view contents without
// touching the checkout's .furl/views directory.
func compileViewMatcherFromContents(spec view.ViewSpec, contents map[string][]byte) (*view.Matcher, error) {
	if len(spec.Views) == 0 {
		return view.NewMatcher("", spec)
	}
	dir, err := os.MkdirTemp("", "furl-views-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for p, data := range contents {
		if !strings.HasPrefix(p, ".furl/views/") {
			continue
		}
		abs, err := safeJoinRepo(dir, p)
		if err != nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			return nil, err
		}
	}
	return view.NewMatcher(dir, spec)
}

// syncViewDefs makes targetDir/.furl/views match target (the tracked view
// files at the checkout's snapshot), restoring/updating present definitions and
// deleting previously tracked views that disappeared from the snapshot. View
// files unchanged since oldHashes are left alone so uncommitted local edits
// survive pull; missing files are still materialized. View definitions are
// always synced regardless of the active sparse view.
func (r *Repo) syncViewDefs(ctx context.Context, targetDir string, target []manifest.Entry, oldPaths map[string]struct{}, oldHashes map[string]string) error {
	viewsDir := view.ViewsDir(targetDir)
	if err := os.MkdirAll(viewsDir, 0o755); err != nil {
		return err
	}
	targetSet := make(map[string]struct{}, len(target))
	toWrite := make([]manifest.Entry, 0, len(target))
	for _, e := range target {
		targetSet[e.Path] = struct{}{}
		if oldHashes != nil {
			if oldHash, ok := oldHashes[e.Path]; ok && oldHash == e.FileHash {
				if abs, err := safeJoinRepo(targetDir, e.Path); err == nil {
					if fi, statErr := os.Lstat(abs); statErr == nil && fi.Mode().IsRegular() {
						continue
					}
				}
			}
		}
		toWrite = append(toWrite, e)
	}
	if len(toWrite) > 0 {
		if err := r.writeEntriesOpts(ctx, targetDir, nil, toWrite, "", true, false); err != nil {
			return err
		}
	}
	for p := range oldPaths {
		if _, keep := targetSet[p]; keep {
			continue
		}
		abs, err := safeJoinRepo(targetDir, p)
		if err != nil {
			continue
		}
		_ = os.Remove(abs)
		parent := filepath.Dir(abs)
		for parent != viewsDir && strings.HasPrefix(parent, viewsDir+string(filepath.Separator)) {
			if err := os.Remove(parent); err != nil {
				break
			}
			parent = filepath.Dir(parent)
		}
	}
	return nil
}

// hydrateViewDefsAt writes tracked .furl/views/** files for entries into dir.
func (r *Repo) hydrateViewDefsAt(ctx context.Context, dir string, entries []manifest.Entry, oldPaths map[string]struct{}) error {
	views, _ := viewDefEntriesFrom(entries)
	return r.syncViewDefs(ctx, dir, views, oldPaths, nil)
}

func hasDefaultViewEntry(entries []manifest.Entry) bool {
	for _, e := range entries {
		if e.Path == ".furl/views/"+view.DefaultViewName+".view" && !e.IsSymlink() {
			return true
		}
	}
	return false
}

// resolveCheckoutView picks the effective view when the user did not specify
// --view, --only, or --all-paths: prefer .furl/views/default.view from the target
// snapshot when present, otherwise fall back to fallback.
func (r *Repo) resolveCheckoutView(spec, fallback view.ViewSpec, entries []manifest.Entry) view.ViewSpec {
	if !spec.IsUnspecified() {
		return spec
	}
	if hasDefaultViewEntry(entries) {
		return view.ViewSpec{Views: []string{view.DefaultViewName}}
	}
	if !fallback.IsUnspecified() {
		return fallback
	}
	return view.FullSpec()
}

// FetchFull expands the checkout to the full repository and materializes any
// remaining files.
func (r *Repo) FetchFull(ctx context.Context) (int, error) {
	return r.FetchFullWithOptions(ctx, false)
}

func (r *Repo) FetchFullWithOptions(ctx context.Context, force bool) (int, error) {
	return r.FetchPaths(ctx, nil, nil, true, force)
}

// Restore resets working-tree files matching paths back to their committed
// state in HEAD, or copies their exact contents from fromRef (another branch
// or historical commit) without linking fromRef as a merge parent.
//
// When restoring from HEAD, sparse checkouts skip unmaterialized entries unless
// a path explicitly names them; unchanged on-disk files are skipped cleanly.
// Untracked files are never deleted.
func (r *Repo) Restore(ctx context.Context, fromRef string, paths []string) (int, error) {
	if len(paths) == 0 {
		return 0, fmt.Errorf("repo: restore requires at least one path (pass . to restore the current directory)")
	}
	isHead := fromRef == "" || fromRef == "HEAD"
	entries, err := r.Tree(ctx, fromRef, "")
	if err != nil {
		return 0, err
	}
	matcher, err := r.Matcher()
	if err != nil {
		return 0, err
	}
	cachedStats, err := r.DB.LoadStats(r.checkoutID())
	if err != nil {
		return 0, err
	}

	matchesAny := func(p string) (matched bool, explicit bool) {
		for _, arg := range paths {
			if arg == "" {
				matched = true
				continue
			}
			if arg == p {
				return true, true
			}
			if pathMatchesArg(arg, p) {
				matched = true
			}
		}
		return matched, false
	}

	var toWrite []manifest.Entry
	var expandPaths []string
	anyMatched := false

	for _, e := range entries {
		matched, explicit := matchesAny(e.Path)
		if !matched {
			continue
		}
		inView := matcher.Match(e.Path)
		if isHead && !inView && !explicit {
			// Don't hydrate unmaterialized remote files on `furl restore .`
			continue
		}
		anyMatched = true
		if !inView {
			expandPaths = append(expandPaths, e.Path)
		}

		// Skip files that already match the target entry on disk.
		if inView && r.entryMatchesDisk(e, cachedStats) {
			continue
		}
		toWrite = append(toWrite, e)
	}

	// Clear any matching pending manifest overrides (e.g. undoing `furl rm`).
	clearedOverrides := 0
	if len(r.Info.PendingOverrides) > 0 {
		var kept []workspace.ManifestOverride
		for _, ov := range r.Info.PendingOverrides {
			if m, _ := matchesAny(ov.Path); m {
				clearedOverrides++
				anyMatched = true
				continue
			}
			kept = append(kept, ov)
		}
		if clearedOverrides > 0 {
			r.Info.PendingOverrides = kept
		}
	}

	if !anyMatched {
		if isHead {
			return 0, fmt.Errorf("repo: no tracked paths match %s in HEAD", strings.Join(paths, ", "))
		}
		return 0, fmt.Errorf("repo: no tracked paths match %s in %s", strings.Join(paths, ", "), fromRef)
	}

	if len(toWrite) > 0 {
		if err := r.writeEntries(ctx, r.Dir, nil, toWrite, ""); err != nil {
			return 0, err
		}
	}

	if len(expandPaths) > 0 || clearedOverrides > 0 {
		for _, p := range expandPaths {
			r.Info.View.ExpandInclude(p)
		}
		if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
			return 0, err
		}
		if err := r.register(); err != nil {
			return 0, err
		}
	}

	return len(toWrite) + clearedOverrides, nil
}

func (r *Repo) entryMatchesDisk(e manifest.Entry, cachedStats map[string]workspace.StatRow) bool {
	abs, err := safeJoinRepo(r.Dir, e.Path)
	if err != nil {
		return false
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return false
	}
	if e.IsSymlink() {
		if fi.Mode()&os.ModeSymlink == 0 {
			return false
		}
		target, err := os.Readlink(abs)
		return err == nil && target == e.LinkTarget
	}
	if !fi.Mode().IsRegular() || fi.Size() != e.Size {
		return false
	}
	mode := uint32(0o644)
	if fi.Mode()&0o111 != 0 {
		mode = 0o755
	}
	if mode != e.Mode {
		return false
	}
	if cached, ok := cachedStats[e.Path]; ok {
		if cached.MtimeNS == fi.ModTime().UnixNano() && cached.CtimeNS == workspace.FileChangeTimeNS(fi) &&
			cached.Size == fi.Size() && cached.Inode == workspace.FileInode(fi) && cached.Mode == mode {
			return cached.FileHash == e.FileHash
		}
	}
	return false
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func viewExists(root, name string) bool {
	_, err := os.Stat(view.ViewPath(root, name))
	return err == nil
}
