package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/glob"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
)

// MergeOptions controls how `furl merge` merges Ref into the current checkout.
type MergeOptions struct {
	Ref     string
	Message string // optional merge commit message (default "Merge <ref>")
	DryRun  bool   // report only: do not write files, persist state, or commit
}

// MergeItem describes one non-conflicting incoming change from Ref.
type MergeItem struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Applied bool   `json:"applied,omitempty"`
}

// MergeConflict describes a path changed differently on both sides since base.
type MergeConflict struct {
	Path         string `json:"path"`
	OursStatus   string `json:"ours_status"`
	TheirsStatus string `json:"theirs_status"`
	BaseFile     string `json:"base_file,omitempty"`
	OursFile     string `json:"ours_file,omitempty"`
	TheirsFile   string `json:"theirs_file,omitempty"`
}

// MergeReport is the structured result of `furl merge`.
type MergeReport struct {
	Ref       string          `json:"ref"`
	Base      string          `json:"base,omitempty"`
	Ours      string          `json:"ours"`
	Theirs    string          `json:"theirs"`
	Message   string          `json:"message,omitempty"`
	Committed bool            `json:"committed,omitempty"`
	Commit    string          `json:"commit,omitempty"`
	Pending   bool            `json:"pending,omitempty"`
	OursOnly  int             `json:"ours_only"`
	Incoming  []MergeItem     `json:"incoming"`
	Conflicts []MergeConflict `json:"conflicts"`
}

// ResolveMergeReport is the structured result of `furl merge --resolve`.
type ResolveMergeReport struct {
	Ref       string   `json:"ref"`
	Resolved  []string `json:"resolved"`
	Remaining []string `json:"remaining"`
	Committed bool     `json:"committed,omitempty"`
	Commit    string   `json:"commit,omitempty"`
	Message   string   `json:"message,omitempty"`
}

// AbortMergeReport is the structured result of `furl merge --abort`.
type AbortMergeReport struct {
	Ref              string   `json:"ref,omitempty"`
	Restored         []string `json:"restored,omitempty"`
	Removed          []string `json:"removed,omitempty"`
	ClearedOverrides int      `json:"cleared_overrides,omitempty"`
	Legacy           bool     `json:"legacy,omitempty"`
}

// resolveMergeRef resolves a ref for merge, including `remote/<branch>` and
// `<remote>/<branch>` to reconcile diverged remote branches cleanly.
func (r *Repo) resolveMergeRef(ctx context.Context, ref string) (string, error) {
	trimmed := strings.Trim(ref, " \t\r\n\v\f")
	commit, err := r.resolveCommit(ctx, trimmed)
	if err != nil {
		return "", err
	}
	if r.Remote != nil {
		if remoteName, _, ok := r.splitRemoteRef(trimmed); ok && (remoteName == "" || remoteName == r.Cfg.DefaultRemote) {
			if err := r.SyncIndexes(ctx); err != nil {
				return "", err
			}
		} else {
			_ = r.SyncIndexes(ctx)
		}
	}
	return commit, nil
}

// Merge merges Ref into HEAD via their lowest common ancestor.
//
// A clean merge applies non-conflicting incoming changes and auto-commits a
// merge commit with parents [HEAD, Ref]. A conflicted merge applies incoming
// changes, leaves conflict paths at ours on disk (no conflict markers), writes
// clean base/theirs copies under .furl/merge/<ref>/, persists PendingMerge in
// checkout.json, and returns a report with Pending=true. Resolution happens via
// ResolveMerge; AbortMerge rolls the whole merge back.
func (r *Repo) Merge(ctx context.Context, opts MergeOptions) (*MergeReport, error) {
	ref := strings.Trim(opts.Ref, " \t\r\n\v\f")
	if ref == "" {
		return nil, fmt.Errorf("repo: merge requires a ref")
	}
	if pm := r.Info.PendingMerge; pm != nil {
		return nil, pendingMergeInProgressError(pm, "merge")
	}
	if len(r.Info.Merging) > 0 {
		return nil, fmt.Errorf("repo: legacy pending merge links exist; run `furl commit` to finalize them or `furl merge --abort` to discard")
	}
	if err := r.otherCheckoutMergeError(r.Info.Branch, "merge"); err != nil {
		return nil, err
	}

	theirsCommit, err := r.resolveMergeRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	oursCommit := r.Info.Head

	baseCommit, err := manifest.FindLCASealed(ctx, r.Content, oursCommit, theirsCommit, r.Cipher)
	if err != nil {
		return nil, err
	}

	baseManifest, baseHash, err := r.manifestAndHash(ctx, baseCommit)
	if err != nil {
		return nil, err
	}
	oursManifest, oursHash, err := r.manifestAndHash(ctx, oursCommit)
	if err != nil {
		return nil, err
	}
	theirsManifest, theirsHash, err := r.manifestAndHash(ctx, theirsCommit)
	if err != nil {
		return nil, err
	}

	oursDiff, err := manifest.DiffManifestsSealed(ctx, r.Content, baseManifest, oursManifest, baseHash, oursHash, r.Cipher)
	if err != nil {
		return nil, err
	}
	theirsDiff, err := manifest.DiffManifestsSealed(ctx, r.Content, baseManifest, theirsManifest, baseHash, theirsHash, r.Cipher)
	if err != nil {
		return nil, err
	}

	oursByPath := make(map[string]manifest.FileChange, len(oursDiff))
	for _, c := range oursDiff {
		oursByPath[c.Path] = c
	}
	theirsByPath := make(map[string]manifest.FileChange, len(theirsDiff))
	for _, c := range theirsDiff {
		theirsByPath[c.Path] = c
	}

	message := strings.Trim(opts.Message, " \t\r\n\v\f")
	if message == "" {
		message = "Merge " + ref
	}
	report := &MergeReport{
		Ref:     ref,
		Base:    baseCommit,
		Ours:    oursCommit,
		Theirs:  theirsCommit,
		Message: message,
	}

	matcher, err := r.Matcher()
	if err != nil {
		return nil, err
	}

	for path := range oursByPath {
		if _, ok := theirsByPath[path]; !ok {
			report.OursOnly++
		}
	}

	var incomingChanges []manifest.FileChange
	type conflictPair struct {
		ours   manifest.FileChange
		theirs manifest.FileChange
	}
	var conflictPairs []conflictPair

	for _, tc := range theirsDiff {
		oc, both := oursByPath[tc.Path]
		if !both {
			incomingChanges = append(incomingChanges, tc)
			continue
		}
		if sameFinalEntry(oc.New, tc.New) {
			continue
		}
		conflictPairs = append(conflictPairs, conflictPair{ours: oc, theirs: tc})
	}

	sort.Slice(incomingChanges, func(i, j int) bool { return incomingChanges[i].Path < incomingChanges[j].Path })
	sort.Slice(conflictPairs, func(i, j int) bool { return conflictPairs[i].theirs.Path < conflictPairs[j].theirs.Path })

	for _, ic := range incomingChanges {
		report.Incoming = append(report.Incoming, MergeItem{
			Path:   ic.Path,
			Status: string(ic.Kind),
		})
	}
	for _, cp := range conflictPairs {
		report.Conflicts = append(report.Conflicts, MergeConflict{
			Path:         cp.theirs.Path,
			OursStatus:   string(cp.ours.Kind),
			TheirsStatus: string(cp.theirs.Kind),
		})
	}

	// If theirs is already an ancestor of ours (base == theirs), there is
	// nothing to apply or commit.
	if baseCommit == theirsCommit {
		return report, nil
	}
	if opts.DryRun {
		return report, nil
	}

	if err := r.requireCleanTreeForMerge(ctx); err != nil {
		return nil, err
	}

	pending := &workspace.PendingMerge{
		Ref:     ref,
		Commit:  theirsCommit,
		Base:    baseCommit,
		Message: message,
	}
	for _, cp := range conflictPairs {
		pending.Conflicts = append(pending.Conflicts, workspace.MergeConflictState{
			Path:         cp.theirs.Path,
			OursStatus:   string(cp.ours.Kind),
			TheirsStatus: string(cp.theirs.Kind),
		})
	}
	for _, ic := range incomingChanges {
		pending.Applied = append(pending.Applied, ic.Path)
	}

	if err := r.beginPendingMerge(pending); err != nil {
		return nil, err
	}

	applied := make(map[string]bool, len(incomingChanges))
	applyOne := func(ic manifest.FileChange) error {
		if !matcher.Match(ic.Path) {
			r.setPendingOverrideFromChange(ic)
			applied[ic.Path] = true
			return nil
		}
		if err := r.applyChangeToDisk(ctx, ic); err != nil {
			return fmt.Errorf("repo: apply incoming %s: %w (merge state preserved; run `furl merge --abort`)", ic.Path, err)
		}
		applied[ic.Path] = true
		return nil
	}
	// Apply deletions before writes (mirrors applyCommit) so file<->directory
	// transitions cannot prune a directory that was just replaced by a file.
	for _, ic := range incomingChanges {
		if ic.Kind != manifest.ChangeDeleted {
			continue
		}
		if err := applyOne(ic); err != nil {
			return nil, err
		}
	}
	for _, ic := range incomingChanges {
		if ic.Kind == manifest.ChangeDeleted {
			continue
		}
		if err := applyOne(ic); err != nil {
			return nil, err
		}
	}
	for i := range report.Incoming {
		if applied[report.Incoming[i].Path] {
			report.Incoming[i].Applied = true
		}
	}
	// Persist PendingOverrides (and any view state) written while applying
	// incoming changes before writing conflict copies or awaiting resolution.
	if err := r.saveMergeState(); err != nil {
		return nil, err
	}

	if len(conflictPairs) > 0 {
		mergeRoot := filepath.Join(workspace.MergeDir(r.Dir), sanitizeDirName(ref))
		for i, cp := range conflictPairs {
			c := &report.Conflicts[i]
			if cp.theirs.Old != nil {
				dst, err := safeJoinRepo(filepath.Join(mergeRoot, "base"), cp.theirs.Path)
				if err != nil {
					return nil, err
				}
				if err := r.writeEntryFile(ctx, dst, *cp.theirs.Old); err != nil {
					return nil, fmt.Errorf("repo: write base conflict copy for %s: %w (merge state preserved; run `furl merge --abort`)", cp.theirs.Path, err)
				}
				c.BaseFile = dst
			}
			if cp.theirs.New != nil {
				dst, err := safeJoinRepo(filepath.Join(mergeRoot, "theirs"), cp.theirs.Path)
				if err != nil {
					return nil, err
				}
				if err := r.writeEntryFile(ctx, dst, *cp.theirs.New); err != nil {
					return nil, fmt.Errorf("repo: write theirs conflict copy for %s: %w (merge state preserved; run `furl merge --abort`)", cp.theirs.Path, err)
				}
				c.TheirsFile = dst
			}
			oursDisk, err := safeJoinRepo(r.Dir, cp.theirs.Path)
			if err != nil {
				return nil, err
			}
			if fi, statErr := os.Lstat(oursDisk); statErr == nil {
				c.OursFile = oursDisk
				if fi.Mode().IsRegular() {
					mode := uint32(0o644)
					if fi.Mode()&0o111 != 0 {
						mode = 0o755
					}
					state := &pending.Conflicts[i]
					state.MtimeNS = fi.ModTime().UnixNano()
					state.CtimeNS = workspace.FileChangeTimeNS(fi)
					state.Size = fi.Size()
					state.Inode = workspace.FileInode(fi)
					state.Mode = mode
				}
			}
		}
		// Persist the conflict-file stamps so status can skip hashing untouched
		// conflict files.
		if err := r.saveMergeState(); err != nil {
			return nil, err
		}
		report.Pending = true
		return report, nil
	}

	// Clean merge: finalize immediately with a two-parent merge commit.
	hash, err := r.commitMerge(ctx, pending)
	if err != nil {
		return nil, err
	}
	report.Committed = true
	report.Commit = hash
	return report, nil
}

// ResolveMerge accepts the current working-tree contents for unresolved
// conflict paths matching patterns (paths, globs, or directory prefixes). An
// empty patterns list accepts all remaining conflicts. Accepting the last
// unresolved conflict auto-commits the merge.
func (r *Repo) ResolveMerge(ctx context.Context, patterns []string) (*ResolveMergeReport, error) {
	pm := r.Info.PendingMerge
	if pm == nil {
		if len(r.Info.Merging) > 0 {
			return nil, fmt.Errorf("repo: legacy pending merge links exist; run `furl commit` to finalize them or `furl merge --abort` to discard")
		}
		return nil, fmt.Errorf("repo: no merge in progress")
	}
	unresolved := pm.UnresolvedPaths()
	sort.Strings(unresolved)
	if len(unresolved) == 0 && len(patterns) > 0 {
		return nil, fmt.Errorf("repo: all conflicts are already resolved; run `furl merge --resolve .` to finalize the merge")
	}

	matchedSet := make(map[string]struct{})
	var matched []string
	if len(patterns) == 0 {
		for _, p := range unresolved {
			matchedSet[p] = struct{}{}
			matched = append(matched, p)
		}
	} else {
		for _, pat := range patterns {
			found := false
			for _, p := range unresolved {
				if pathMatchesArg(pat, p) {
					found = true
					if _, seen := matchedSet[p]; !seen {
						matchedSet[p] = struct{}{}
						matched = append(matched, p)
					}
				}
			}
			if !found {
				return nil, fmt.Errorf("repo: no unresolved conflict matches %q", pat)
			}
		}
	}
	sort.Strings(matched)

	for i := range pm.Conflicts {
		if _, ok := matchedSet[pm.Conflicts[i].Path]; ok {
			pm.Conflicts[i].Resolved = true
		}
	}
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return nil, err
	}
	if err := r.register(); err != nil {
		return nil, err
	}

	remaining := pm.UnresolvedPaths()
	sort.Strings(remaining)
	report := &ResolveMergeReport{
		Ref:       pm.Ref,
		Resolved:  matched,
		Remaining: remaining,
		Message:   pm.Message,
	}
	if len(remaining) == 0 {
		hash, err := r.commitMerge(ctx, pm)
		if err != nil {
			return nil, err
		}
		report.Committed = true
		report.Commit = hash
	}
	return report, nil
}

func (r *Repo) commitMerge(ctx context.Context, pm *workspace.PendingMerge) (string, error) {
	if pm == nil {
		return "", fmt.Errorf("repo: no merge in progress")
	}
	if unresolved := pm.UnresolvedPaths(); len(unresolved) > 0 {
		sort.Strings(unresolved)
		return "", fmt.Errorf("repo: cannot finalize merge: %d unresolved conflict(s): %s", len(unresolved), strings.Join(unresolved, ", "))
	}
	message := strings.Trim(pm.Message, " \t\r\n\v\f")
	if message == "" {
		message = "Merge " + pm.Ref
	}
	hash, err := r.CommitWithOptions(ctx, CommitOptions{
		Message:                 message,
		OverwriteUnmaterialized: true,
		finalizeMerge:           true,
	})
	if err != nil {
		return "", fmt.Errorf("repo: merge commit failed: %w (merge state preserved; retry with `furl merge --resolve .` or `furl merge --abort`)", err)
	}
	return hash, nil
}

// AbortMerge rolls back an in-progress merge to the pre-merge HEAD state:
// merge-touched paths are restored (or removed if incoming-added), merge-added
// manifest overrides are cleared, .furl/merge is deleted, and pending state is
// cleared. Legacy pending merge links from older versions are discarded.
func (r *Repo) AbortMerge(ctx context.Context) (*AbortMergeReport, error) {
	pm := r.Info.PendingMerge
	if pm == nil {
		if len(r.Info.Merging) == 0 {
			return nil, fmt.Errorf("repo: no merge in progress")
		}
		report := &AbortMergeReport{Legacy: true}
		if len(r.Info.Merging) > 0 {
			report.Ref = r.Info.Merging[0].Ref
		}
		r.Info.Merging = nil
		r.Info.PendingOverrides = nil
		_ = os.RemoveAll(workspace.MergeDir(r.Dir))
		if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
			return nil, err
		}
		if err := r.register(); err != nil {
			return nil, err
		}
		return report, nil
	}

	report := &AbortMergeReport{Ref: pm.Ref}
	matcher, err := r.Matcher()
	if err != nil {
		return nil, err
	}
	headEntries, err := r.headEntryMap(ctx)
	if err != nil {
		return nil, err
	}
	touched := pm.TouchedPaths()
	sort.Strings(touched)
	touchedSet := make(map[string]struct{}, len(touched))
	var restoredStats []string
	for _, p := range touched {
		touchedSet[p] = struct{}{}
		abs, jerr := safeJoinRepo(r.Dir, p)
		if jerr != nil {
			return nil, jerr
		}
		entry, inHead := headEntries[p]
		inView := matcher.Match(p)
		if inView && inHead {
			if werr := r.writeEntryFile(ctx, abs, entry); werr != nil {
				return nil, fmt.Errorf("repo: restore %s: %w", p, werr)
			}
			restoredStats = append(restoredStats, p)
			report.Restored = append(report.Restored, p)
			continue
		}
		// Either the path did not exist in HEAD or it sits outside the active
		// sparse view (pre-merge state was absent on disk).
		if _, statErr := os.Lstat(abs); statErr == nil {
			removeFileAndEmptyParents(r.Dir, abs)
			report.Removed = append(report.Removed, p)
		}
	}

	if len(restoredStats) > 0 {
		_ = r.DB.DeleteStats(r.checkoutID(), restoredStats)
	}

	if len(r.Info.PendingOverrides) > 0 {
		var kept []workspace.ManifestOverride
		for _, ov := range r.Info.PendingOverrides {
			if _, ok := touchedSet[ov.Path]; ok {
				report.ClearedOverrides++
				continue
			}
			kept = append(kept, ov)
		}
		r.Info.PendingOverrides = kept
	}

	r.Info.PendingMerge = nil
	r.Info.Merging = nil
	_ = os.RemoveAll(workspace.MergeDir(r.Dir))
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return nil, err
	}
	if err := r.register(); err != nil {
		return nil, err
	}
	return report, nil
}

func (r *Repo) beginPendingMerge(pm *workspace.PendingMerge) error {
	_ = os.RemoveAll(workspace.MergeDir(r.Dir))
	r.Info.PendingMerge = pm
	if err := r.saveMergeState(); err != nil {
		r.Info.PendingMerge = nil
		return err
	}
	return nil
}

func (r *Repo) saveMergeState() error {
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return err
	}
	return r.register()
}

func (r *Repo) requireCleanTreeForMerge(ctx context.Context) error {
	st, err := r.StatusPaths(ctx, nil)
	if err != nil {
		return err
	}
	var paths []string
	for _, c := range st.Changes {
		paths = append(paths, c.Path)
	}
	paths = append(paths, st.Collisions...)
	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)
	// Deduplicate collisions that also appear as changes.
	dedup := paths[:0]
	for i, p := range paths {
		if i > 0 && p == paths[i-1] {
			continue
		}
		dedup = append(dedup, p)
	}
	paths = dedup
	if len(paths) > 10 {
		extra := len(paths) - 10
		paths = append(paths[:10], fmt.Sprintf("... and %d more", extra))
	}
	return fmt.Errorf("repo: merge requires a clean working tree; commit or discard changes first: %s", strings.Join(paths, ", "))
}

func (r *Repo) headEntryMap(ctx context.Context) (map[string]manifest.Entry, error) {
	m, _, err := r.manifestAndHash(ctx, r.Info.Head)
	if err != nil {
		return nil, err
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		return nil, err
	}
	out := make(map[string]manifest.Entry, len(entries))
	for _, e := range entries {
		out[e.Path] = e
	}
	return out, nil
}

// pendingMergeInProgressError describes a pending conflicted merge.
func pendingMergeInProgressError(pm *workspace.PendingMerge, op string) error {
	return fmt.Errorf("repo: cannot %s while merging %s (%s); resolve conflicts with `furl merge --resolve <paths...>` or run `furl merge --abort`", op, pm.Ref, pendingConflictSummary(pm))
}

func pendingConflictSummary(pm *workspace.PendingMerge) string {
	if pm == nil {
		return "merge in progress"
	}
	n := len(pm.UnresolvedPaths())
	if n == 0 {
		return "all conflicts resolved, ready to finalize with `furl merge --resolve .`"
	}
	if n == 1 {
		return "1 conflict remaining"
	}
	return fmt.Sprintf("%d conflicts remaining", n)
}

func legacyMergeLinksSummary(links []workspace.MergeRef) string {
	parts := make([]string, 0, len(links))
	for _, m := range links {
		parts = append(parts, m.Ref)
	}
	return strings.Join(parts, ", ")
}

// ensurePendingMergeInCheckout blocks mutations if this checkout has a pending
// merge. When includeLegacy is false, legacy pending links are allowed (used
// by commit, which still finalizes them for backwards compatibility).
func (r *Repo) ensurePendingMergeInCheckout(op string, includeLegacy bool) error {
	if pm := r.Info.PendingMerge; pm != nil {
		return pendingMergeInProgressError(pm, op)
	}
	if includeLegacy && len(r.Info.Merging) > 0 {
		return fmt.Errorf("repo: cannot %s while legacy pending merge link(s) exist (%s); run `furl commit` to finalize them or `furl merge --abort` to discard", op, legacyMergeLinksSummary(r.Info.Merging))
	}
	return nil
}

// otherCheckoutMergeError blocks mutations when another checkout of branch is
// mid-merge (including legacy pending links).
func (r *Repo) otherCheckoutMergeError(branch, op string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" || r.DB == nil {
		return nil
	}
	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return nil
	}
	for _, row := range rows {
		if row.Branch != branch || samePath(row.DirPath, r.Dir) {
			continue
		}
		if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr != nil {
			continue
		}
		info, lerr := workspace.LoadCheckoutFile(row.DirPath)
		if lerr != nil {
			continue
		}
		if info.PendingMerge != nil {
			return fmt.Errorf("repo: cannot %s: branch %q has a merge in progress in %s (%s); finish or abort it there first", op, branch, row.DirPath, pendingConflictSummary(info.PendingMerge))
		}
		if len(info.Merging) > 0 {
			return fmt.Errorf("repo: cannot %s: branch %q has legacy pending merge link(s) (%s) in %s; finalize or discard them there first", op, branch, legacyMergeLinksSummary(info.Merging), row.DirPath)
		}
	}
	return nil
}

// EnsureNoPendingMerge returns an error while this checkout or another
// checkout of the same branch has a pending merge. CLI callers that mutate refs
// outside pkg/repo can use this to participate in the merge lock.
func (r *Repo) EnsureNoPendingMerge(op string) error {
	return r.ensureNoPendingMerge(op)
}

// ensureNoPendingMerge blocks a mutating operation while this checkout or
// another checkout of the same branch has a pending merge.
func (r *Repo) ensureNoPendingMerge(op string) error {
	if err := r.ensurePendingMergeInCheckout(op, true); err != nil {
		return err
	}
	return r.otherCheckoutMergeError(r.Info.Branch, op)
}

// ensureNoPendingMergeForCommit blocks normal commits while a merge is pending.
// Own legacy pending links are allowed because commit finalizes them.
func (r *Repo) ensureNoPendingMergeForCommit() error {
	if err := r.ensurePendingMergeInCheckout("commit", false); err != nil {
		return err
	}
	return r.otherCheckoutMergeError(r.Info.Branch, "commit")
}

// ensureBranchNotMerging blocks operations that would advance/delete branch.
func (r *Repo) ensureBranchNotMerging(branch, op string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return nil
	}
	if branch == r.Info.Branch {
		if err := r.ensurePendingMergeInCheckout(op, true); err != nil {
			return err
		}
	}
	return r.otherCheckoutMergeError(branch, op)
}

func (r *Repo) setPendingOverrideFromChange(ch manifest.FileChange) {
	ov := workspace.ManifestOverride{Path: ch.Path}
	if ch.Kind == manifest.ChangeDeleted || ch.New == nil {
		ov.Deleted = true
	} else {
		ov.Kind = ch.New.Kind
		ov.Mode = ch.New.Mode
		ov.Size = ch.New.Size
		ov.FileHash = ch.New.FileHash
		ov.Chunks = append([]string(nil), ch.New.Chunks...)
		ov.LinkTarget = ch.New.LinkTarget
	}
	r.setPendingOverride(ov)
}

func (r *Repo) setPendingOverride(ov workspace.ManifestOverride) {
	for i, existing := range r.Info.PendingOverrides {
		if existing.Path == ov.Path {
			r.Info.PendingOverrides[i] = ov
			return
		}
	}
	r.Info.PendingOverrides = append(r.Info.PendingOverrides, ov)
}

func (r *Repo) applyChangeToDisk(ctx context.Context, ch manifest.FileChange) error {
	switch ch.Kind {
	case manifest.ChangeAdded, manifest.ChangeModified:
		dst, err := safeJoinRepo(r.Dir, ch.Path)
		if err != nil {
			return err
		}
		return r.writeEntryFile(ctx, dst, *ch.New)
	case manifest.ChangeDeleted:
		abs, err := safeJoinRepo(r.Dir, ch.Path)
		if err != nil {
			return err
		}
		removeFileAndEmptyParents(r.Dir, abs)
		return nil
	default:
		return nil
	}
}

func (r *Repo) writeEntryFile(ctx context.Context, dst string, e manifest.Entry) error {
	if err := prepareTargetPath(r.Dir, dst); err != nil {
		return err
	}
	if e.IsSymlink() {
		_ = os.Remove(dst)
		return os.Symlink(e.LinkTarget, dst)
	}
	return r.writeBlob(ctx, dst, e)
}

func sameFinalEntry(a, b *manifest.Entry) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.NormalizedKind() == b.NormalizedKind() && a.Mode == b.Mode && a.FileHash == b.FileHash && a.LinkTarget == b.LinkTarget
}

func pathMatchesArg(arg, path string) bool {
	if arg == path {
		return true
	}
	trimmed := strings.TrimSuffix(arg, "/")
	if strings.HasPrefix(path, trimmed+"/") {
		return true
	}
	if strings.ContainsAny(arg, "*?") {
		return glob.Match(arg, path)
	}
	return false
}

func mergeConflictArtifactPaths(checkoutDir, ref, path string) (base, theirs string, err error) {
	root := filepath.Join(workspace.MergeDir(checkoutDir), sanitizeDirName(ref))
	base, err = safeJoinRepo(filepath.Join(root, "base"), path)
	if err != nil {
		return "", "", err
	}
	theirs, err = safeJoinRepo(filepath.Join(root, "theirs"), path)
	if err != nil {
		return "", "", err
	}
	return base, theirs, nil
}

// conflictStampMatches reports whether a conflict file still has the exact
// metadata captured when the merge left it at ours, letting status avoid
// hashing an untouched file. ctime catches same-size edits that restore mtime.
// Edited only affects status display, never commit/resolve decisions.
func conflictStampMatches(c *workspace.MergeConflictState, fi os.FileInfo) bool {
	if c == nil || c.Mode == 0 || !fi.Mode().IsRegular() {
		return false
	}
	mode := uint32(0o644)
	if fi.Mode()&0o111 != 0 {
		mode = 0o755
	}
	return c.MtimeNS == fi.ModTime().UnixNano() &&
		c.CtimeNS == workspace.FileChangeTimeNS(fi) &&
		c.Size == fi.Size() &&
		c.Mode == mode &&
		c.Inode == workspace.FileInode(fi)
}

// mergeConflictEdited reports whether path on disk differs from the expected
// pre-merge state of ours (HEAD materialized inside the view, absent outside).
// Untouched regular conflict files hit the persisted metadata stamp and avoid
// hashing their contents; changed files or legacy state fall back to hashing.
func (r *Repo) mergeConflictEdited(ctx context.Context, c *workspace.MergeConflictState, headEntries map[string]manifest.Entry, cachedStats map[string]workspace.StatRow, inView bool) (bool, error) {
	path := c.Path
	entry, inHead := headEntries[path]
	abs, err := safeJoinRepo(r.Dir, path)
	if err != nil {
		return false, err
	}
	fi, statErr := os.Lstat(abs)
	if statErr != nil && !os.IsNotExist(statErr) {
		return false, statErr
	}
	exists := statErr == nil
	if !inHead {
		return exists, nil
	}
	if !exists {
		// In-view files are expected materialized; outside-view paths are
		// expected unmaterialized (ours is carried in HEAD only).
		return inView, nil
	}
	if !inView {
		// Any on-disk file outside the active view is a resolution edit.
		return true, nil
	}
	if entry.IsSymlink() {
		if fi.Mode()&os.ModeSymlink == 0 {
			return true, nil
		}
		target, lerr := os.Readlink(abs)
		if lerr != nil {
			return false, lerr
		}
		return target != entry.LinkTarget, nil
	}
	if !fi.Mode().IsRegular() {
		return true, nil
	}
	if conflictStampMatches(c, fi) {
		return false, nil
	}
	disk, ferr := r.entryForFile(ctx, path, abs, nil, nil, cachedStats, nil)
	if ferr != nil {
		return false, ferr
	}
	return disk.NormalizedKind() != entry.NormalizedKind() || disk.Mode != entry.Mode || disk.FileHash != entry.FileHash, nil
}
