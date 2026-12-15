package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/glob"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/workspace"
)

// MergeOptions controls how `furl merge` inspects or pulls changes from Ref.
type MergeOptions struct {
	Ref      string
	Incoming bool     // copy all non-conflicting incoming changes into working tree
	All      bool     // make working tree match Ref's exact state (within view)
	Paths    []string // copy specific paths/globs from Ref into working tree
	DryRun   bool     // report only: do not write files and do not link Ref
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
	Applied      bool   `json:"applied,omitempty"`
}

// MergeReport is the structured result of `furl merge`.
type MergeReport struct {
	Ref       string          `json:"ref"`
	Base      string          `json:"base,omitempty"`
	Ours      string          `json:"ours"`
	Theirs    string          `json:"theirs"`
	Linked    bool            `json:"linked"`
	OursOnly  int             `json:"ours_only"`
	Incoming  []MergeItem     `json:"incoming"`
	Conflicts []MergeConflict `json:"conflicts"`
}

// resolveMergeRef resolves a ref for merge, including `remote/<branch>` and
// `<remote>/<branch>` to reconcile diverged remote branches cleanly.
func (r *Repo) resolveMergeRef(ctx context.Context, ref string) (string, error) {
	trimmed := strings.Trim(ref, " \t\r\n\v\f")
	snap, err := r.resolveSnapshot(ctx, trimmed)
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
	return snap, nil
}

// Merge compares Ref against HEAD via their lowest common ancestor, optionally
// copies files into the working tree (never auto-committing, never writing
// conflict markers), materializes clean base/theirs copies under .furl/merge/,
// and links Ref as a pending secondary parent unless DryRun is set.
func (r *Repo) Merge(ctx context.Context, opts MergeOptions) (*MergeReport, error) {
	if strings.Trim(opts.Ref, " \t\r\n\v\f") == "" {
		return nil, fmt.Errorf("repo: merge requires a ref")
	}
	theirsSnap, err := r.resolveMergeRef(ctx, opts.Ref)
	if err != nil {
		return nil, err
	}
	oursSnap := r.Info.Head

	baseSnap, err := manifest.FindLCASealed(ctx, r.Content, oursSnap, theirsSnap, r.Cipher)
	if err != nil {
		return nil, err
	}

	baseManifest, baseHash, err := r.manifestAndHash(ctx, baseSnap)
	if err != nil {
		return nil, err
	}
	oursManifest, oursHash, err := r.manifestAndHash(ctx, oursSnap)
	if err != nil {
		return nil, err
	}
	theirsManifest, theirsHash, err := r.manifestAndHash(ctx, theirsSnap)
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

	report := &MergeReport{
		Ref:    opts.Ref,
		Base:   baseSnap,
		Ours:   oursSnap,
		Theirs: theirsSnap,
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

	mergeRoot := filepath.Join(workspace.MergeDir(r.Dir), sanitizeDirName(opts.Ref))
	for _, cp := range conflictPairs {
		c := MergeConflict{
			Path:         cp.theirs.Path,
			OursStatus:   string(cp.ours.Kind),
			TheirsStatus: string(cp.theirs.Kind),
		}
		if !opts.DryRun {
			if cp.theirs.Old != nil {
				dst, err := safeJoinRepo(filepath.Join(mergeRoot, "base"), cp.theirs.Path)
				if err != nil {
					return nil, err
				}
				if err := r.writeEntryFile(ctx, dst, *cp.theirs.Old); err != nil {
					return nil, err
				}
				c.BaseFile = dst
			}
			if cp.theirs.New != nil {
				dst, err := safeJoinRepo(filepath.Join(mergeRoot, "theirs"), cp.theirs.Path)
				if err != nil {
					return nil, err
				}
				if err := r.writeEntryFile(ctx, dst, *cp.theirs.New); err != nil {
					return nil, err
				}
				c.TheirsFile = dst
			}
			oursDisk, err := safeJoinRepo(r.Dir, cp.theirs.Path)
			if err != nil {
				return nil, err
			}
			if _, statErr := os.Lstat(oursDisk); statErr == nil {
				c.OursFile = oursDisk
			}
		}
		report.Conflicts = append(report.Conflicts, c)
	}

	for _, ic := range incomingChanges {
		report.Incoming = append(report.Incoming, MergeItem{
			Path:   ic.Path,
			Status: string(ic.Kind),
		})
	}

	if opts.DryRun {
		return report, nil
	}

	// Apply requested file operations into the working tree. For paths outside
	// the checkout's sparse view, record manifest-level PendingOverrides so the
	// next `furl commit` preserves incoming updates with zero blob downloads.
	applied := map[string]bool{}
	switch {
	case opts.All:
		oursToTheirs, err := manifest.DiffManifestsSealed(ctx, r.Content, oursManifest, theirsManifest, oursHash, theirsHash, r.Cipher)
		if err != nil {
			return nil, err
		}
		for _, ch := range oursToTheirs {
			if !matcher.Match(ch.Path) {
				r.setPendingOverrideFromChange(ch)
				applied[ch.Path] = true
				continue
			}
			if err := r.applyChangeToDisk(ctx, ch); err != nil {
				return nil, err
			}
			applied[ch.Path] = true
		}
	case opts.Incoming:
		for _, ic := range incomingChanges {
			if !matcher.Match(ic.Path) {
				r.setPendingOverrideFromChange(ic)
				applied[ic.Path] = true
				continue
			}
			if err := r.applyChangeToDisk(ctx, ic); err != nil {
				return nil, err
			}
			applied[ic.Path] = true
		}
	}

	if len(opts.Paths) > 0 {
		theirsEntries, err := manifest.EntriesSealed(ctx, r.Content, theirsManifest, r.Cipher)
		if err != nil {
			return nil, err
		}
		theirsMap := make(map[string]manifest.Entry, len(theirsEntries))
		for _, e := range theirsEntries {
			theirsMap[e.Path] = e
		}
		oursEntries, err := manifest.EntriesSealed(ctx, r.Content, oursManifest, r.Cipher)
		if err != nil {
			return nil, err
		}
		oursMap := make(map[string]manifest.Entry, len(oursEntries))
		for _, e := range oursEntries {
			oursMap[e.Path] = e
		}

		viewChanged := false
		for _, rawPattern := range opts.Paths {
			matchedAny := false
			for _, e := range theirsEntries {
				if !pathMatchesArg(rawPattern, e.Path) {
					continue
				}
				matchedAny = true
				dst, err := safeJoinRepo(r.Dir, e.Path)
				if err != nil {
					return nil, err
				}
				if err := r.writeEntryFile(ctx, dst, e); err != nil {
					return nil, err
				}
				if !matcher.Match(e.Path) {
					r.Info.View.ExpandInclude(e.Path)
					viewChanged = true
				}
				applied[e.Path] = true
			}
			for p := range oursMap {
				if !pathMatchesArg(rawPattern, p) {
					continue
				}
				if _, stillThere := theirsMap[p]; !stillThere {
					matchedAny = true
					abs, err := safeJoinRepo(r.Dir, p)
					if err != nil {
						return nil, err
					}
					removeFileAndEmptyParents(r.Dir, abs)
					applied[p] = true
				}
			}
			if !matchedAny {
				return nil, fmt.Errorf("repo: path %q not found in %q", rawPattern, opts.Ref)
			}
		}
		if viewChanged {
			if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
				return nil, err
			}
		}
	}

	for i := range report.Incoming {
		if applied[report.Incoming[i].Path] {
			report.Incoming[i].Applied = true
		}
	}
	for i := range report.Conflicts {
		if applied[report.Conflicts[i].Path] {
			report.Conflicts[i].Applied = true
		}
	}

	if theirsSnap != oursSnap {
		r.addMergeLink(workspace.MergeRef{Ref: opts.Ref, Snapshot: theirsSnap})
		if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
			return nil, err
		}
		if err := r.register(); err != nil {
			return nil, err
		}
		report.Linked = true
	}
	return report, nil
}

// ClearMerge removes one (or all, when ref == "") pending merge links and
// deletes their scratch copies under .furl/merge/.
func (r *Repo) ClearMerge(ref string) (int, error) {
	ref = strings.Trim(ref, " \t\r\n\v\f")
	if ref == "" {
		removed := len(r.Info.Merging)
		r.Info.Merging = nil
		r.Info.PendingOverrides = nil
		_ = os.RemoveAll(workspace.MergeDir(r.Dir))
		if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
			return 0, err
		}
		return removed, r.register()
	}

	var kept []workspace.MergeRef
	removed := 0
	for _, m := range r.Info.Merging {
		if m.Ref == ref || m.Snapshot == ref || strings.HasPrefix(m.Snapshot, ref) {
			removed++
			_ = os.RemoveAll(filepath.Join(workspace.MergeDir(r.Dir), sanitizeDirName(m.Ref)))
			continue
		}
		kept = append(kept, m)
	}
	if removed == 0 {
		return 0, fmt.Errorf("repo: no pending merge link matching %q", ref)
	}
	r.Info.Merging = kept
	if len(kept) == 0 {
		_ = os.RemoveAll(workspace.MergeDir(r.Dir))
	}
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return 0, err
	}
	return removed, r.register()
}

func (r *Repo) addMergeLink(link workspace.MergeRef) {
	for i, existing := range r.Info.Merging {
		if existing.Snapshot == link.Snapshot || existing.Ref == link.Ref {
			r.Info.Merging[i] = link
			return
		}
	}
	r.Info.Merging = append(r.Info.Merging, link)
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
