package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

// BranchInfo describes one branch and where it is checked out locally.
type BranchInfo struct {
	Name     string   `json:"name"`
	Snapshot string   `json:"snapshot"`
	Dirs     []string `json:"dirs,omitempty"`
	Dirty    bool     `json:"dirty,omitempty"`
	Current  bool     `json:"current,omitempty"`
}

// Branches lists local and remote branches with their local checkouts. A
// branch may be checked out in more than one directory (the primary root and
// one or more forks), so every directory is reported.
func (r *Repo) Branches(ctx context.Context) ([]BranchInfo, error) {
	refs, err := manifest.ListBranches(ctx, r.Local)
	if err != nil {
		return nil, err
	}
	if r.Remote != nil {
		remoteRefs, err := manifest.ListBranches(ctx, r.Remote)
		if err == nil {
			for name, ref := range remoteRefs {
				if _, ok := refs[name]; !ok {
					refs[name] = ref
				}
			}
		}
	}

	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return nil, err
	}
	byBranch := map[string][]workspace.CheckoutRow{}
	for _, row := range rows {
		byBranch[row.Branch] = append(byBranch[row.Branch], row)
	}

	var out []BranchInfo
	for name, ref := range refs {
		info := BranchInfo{Name: name, Snapshot: ref.Snapshot}
		for _, row := range byBranch[name] {
			info.Dirs = append(info.Dirs, row.DirPath)
			if samePath(row.DirPath, r.Dir) {
				info.Current = true
			}
			fi, statErr := os.Stat(row.DirPath)
			if statErr != nil || !fi.IsDir() {
				continue
			}
			if co, loadErr := workspace.LoadCheckoutFile(row.DirPath); loadErr == nil {
				sub, openErr := openRepo(co.RepoRoot, row.DirPath, *co)
				if openErr != nil {
					return nil, openErr
				}
				dirty, dirtyErr := sub.isDirty(ctx)
				_ = sub.Close()
				if dirtyErr != nil {
					return nil, dirtyErr
				}
				if dirty {
					info.Dirty = true
				}
			}
		}
		sort.Strings(info.Dirs)
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// resolveSnapshot turns a branch name, `remote/<branch>`, `<remote>/<branch>`,
// full or abbreviated snapshot hash (4–64 hex chars), HEAD, or relative parent
// syntax (`HEAD~1`, `HEAD^`, `main~2`, `<short-hash>~1`) into a full snapshot hash.
func (r *Repo) resolveSnapshot(ctx context.Context, ref string) (string, error) {
	trimmed := strings.Trim(ref, " \t\r\n\v\f")
	switch trimmed {
	case "", "HEAD":
		return r.Info.Head, nil
	}
	if base, steps, ok := splitRelativeRef(trimmed); ok {
		// Check exact local branch before relative traversal so a local branch
		// literally containing '~' or '^' is never shadowed, while preserving
		// the reserved `remote/<branch>` namespace.
		if !strings.HasPrefix(trimmed, "remote/") {
			if obj, _, err := manifest.ReadRef(ctx, r.Local, trimmed); err == nil {
				return obj.Snapshot, nil
			}
		}
		cur, err := r.resolveDirectSnapshot(ctx, base)
		if err != nil {
			return "", err
		}
		if cur == "" {
			return "", fmt.Errorf("repo: ref %q has no snapshots yet", base)
		}
		for i := 0; i < steps; i++ {
			snap, err := manifest.ReadSnapshotSealed(ctx, r.Content, cur, r.Cipher)
			if err != nil {
				return "", fmt.Errorf("repo: resolve parent of %s: %w", shortSnap(cur), err)
			}
			if len(snap.Parents) == 0 {
				return "", fmt.Errorf("repo: ref %q has no parent at step %d (reached root snapshot %s)", ref, i+1, shortSnap(cur))
			}
			cur = snap.Parents[0]
		}
		return cur, nil
	}
	return r.resolveDirectSnapshot(ctx, trimmed)
}

func (r *Repo) resolveDirectSnapshot(ctx context.Context, trimmed string) (string, error) {
	switch trimmed {
	case "", "HEAD":
		return r.Info.Head, nil
	}
	// Reserved `remote/<branch>` always targets the default remote first.
	if strings.HasPrefix(trimmed, "remote/") {
		branch := strings.TrimPrefix(trimmed, "remote/")
		st, canonical, err := r.openRemoteByName(ctx, "")
		if err != nil {
			return "", err
		}
		obj, _, err := manifest.ReadRef(ctx, st, branch)
		if err != nil {
			return "", fmt.Errorf("repo: read remote %s branch %q: %w", canonical, branch, err)
		}
		return obj.Snapshot, nil
	}
	// Check exact local branch before `<remote>/<branch>` so slash-delimited
	// local branches (e.g. `feature/login`) are never shadowed by a remote name.
	if obj, _, err := manifest.ReadRef(ctx, r.Local, trimmed); err == nil {
		return obj.Snapshot, nil
	}
	if remoteName, branch, ok := r.splitRemoteRef(trimmed); ok {
		st, canonical, err := r.openRemoteByName(ctx, remoteName)
		if err != nil {
			return "", err
		}
		obj, _, err := manifest.ReadRef(ctx, st, branch)
		if err != nil {
			return "", fmt.Errorf("repo: read remote %s branch %q: %w", canonical, branch, err)
		}
		if st != r.Remote {
			if err := r.syncIndexesFromRemote(ctx, st, canonical); err != nil {
				return "", err
			}
			if err := r.cacheRemoteMetadata(ctx, st, obj.Snapshot); err != nil {
				return "", err
			}
		}
		return obj.Snapshot, nil
	}
	lower := strings.ToLower(trimmed)
	if len(lower) == 64 && isHexString(lower) {
		if _, err := manifest.ReadSnapshotSealed(ctx, r.Content, lower, r.Cipher); err == nil {
			return lower, nil
		}
	}
	// Resolve short hex snapshot prefixes (4..63 chars, e.g. 12-char `furl log`
	// hashes) locally first to stay offline and fast.
	isShortHex := len(lower) >= 4 && len(lower) < 64 && isHexString(lower)
	if isShortHex {
		if full, matched, err := resolveSnapshotPrefix(ctx, r.Local, lower, trimmed); matched {
			return full, err
		}
	}
	if r.Remote != nil {
		if obj, _, err := manifest.ReadRef(ctx, r.Remote, trimmed); err == nil {
			return obj.Snapshot, nil
		}
		if isShortHex {
			if full, matched, err := resolveSnapshotPrefix(ctx, r.Remote, lower, trimmed); matched {
				return full, err
			}
		}
	}
	return "", fmt.Errorf("repo: unknown ref %q", trimmed)
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func shortSnap(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func resolveSnapshotPrefix(ctx context.Context, st store.Store, prefix, rawRef string) (string, bool, error) {
	objs, err := st.List(ctx, "snapshots/"+prefix)
	if err != nil {
		if ctx.Err() != nil {
			return "", true, ctx.Err()
		}
		return "", false, nil
	}
	seen := make(map[string]struct{}, len(objs))
	var matches []string
	for _, o := range objs {
		if !strings.HasPrefix(o.Key, "snapshots/") || !strings.HasSuffix(o.Key, ".json") {
			continue
		}
		hash := strings.TrimSuffix(strings.TrimPrefix(o.Key, "snapshots/"), ".json")
		if len(hash) != 64 || !isHexString(hash) || !strings.HasPrefix(hash, prefix) {
			continue
		}
		if _, dup := seen[hash]; dup {
			continue
		}
		seen[hash] = struct{}{}
		matches = append(matches, hash)
	}
	switch len(matches) {
	case 0:
		return "", false, nil
	case 1:
		return matches[0], true, nil
	default:
		sort.Strings(matches)
		limit := len(matches)
		if limit > 4 {
			limit = 4
		}
		shown := make([]string, limit)
		for i := 0; i < limit; i++ {
			shown[i] = shortSnap(matches[i])
		}
		suffix := ""
		if len(matches) > limit {
			suffix = ", ..."
		}
		return "", true, fmt.Errorf("repo: ambiguous ref %q matches %d snapshots (%s%s)", rawRef, len(matches), strings.Join(shown, ", "), suffix)
	}
}

// splitRelativeRef peels trailing `~[N]` and `^` first-parent modifiers off s.
// Returns ok=false if s has no valid trailing modifier or leaves an empty base.
func splitRelativeRef(s string) (base string, steps int, ok bool) {
	cur := s
	found := false
	for len(cur) > 0 {
		if cur[len(cur)-1] == '^' {
			steps++
			if steps > 1_000_000 {
				return "", 0, false
			}
			cur = cur[:len(cur)-1]
			found = true
			continue
		}
		// Check for trailing `~` or `~<digits>`.
		i := len(cur)
		for i > 0 && cur[i-1] >= '0' && cur[i-1] <= '9' {
			i--
		}
		if i > 0 && cur[i-1] == '~' {
			digits := cur[i:]
			n := 1
			if digits != "" {
				parsed, err := strconv.Atoi(digits)
				if err != nil || parsed < 0 || parsed > 1_000_000 {
					return "", 0, false
				}
				n = parsed
			}
			steps += n
			if steps > 1_000_000 {
				return "", 0, false
			}
			cur = cur[:i-1]
			found = true
			continue
		}
		break
	}
	if !found || cur == "" {
		return "", 0, false
	}
	return cur, steps, true
}

func sanitizeDirName(name string) string {
	return strings.NewReplacer("/", "-", "\\", "-").Replace(name)
}

// Fork creates a branch and, unless here is set, materializes it in its own
// directory, returning that directory.
func (r *Repo) Fork(ctx context.Context, name, from, dir string, here bool, spec view.ViewSpec) (string, error) {
	if err := store.ValidateRefName(name); err != nil {
		return "", fmt.Errorf("repo: invalid branch name %q", name)
	}
	if err := r.ensureNoPendingMerge("branch new"); err != nil {
		return "", err
	}
	if from = strings.TrimSpace(from); from != "" {
		if _, _, rerr := manifest.ReadRef(ctx, r.Local, from); rerr == nil {
			if err := r.ensureBranchNotMerging(from, "branch new"); err != nil {
				return "", err
			}
		}
	}
	parentBranch := r.forkParentBranch(ctx, from)
	if parentBranch == name {
		parentBranch = ""
	}
	target, err := r.resolveSnapshot(ctx, from)
	if err != nil {
		return "", err
	}

	m, _, err := r.manifestAndHash(ctx, target)
	if err != nil {
		return "", err
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		return "", err
	}
	spec = r.resolveCheckoutView(spec, r.Info.View, entries)

	if here {
		if err := r.setLocalRef(ctx, name, target); err != nil {
			return "", err
		}
		if err := r.applySnapshot(ctx, target, spec, r.Dir); err != nil {
			return "", err
		}
		r.Info.Branch = name
		r.Info.ParentBranch = parentBranch
		if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
			return "", err
		}
		if err := r.register(); err != nil {
			return "", err
		}
		if parentBranch != "" {
			_ = r.SetBranchParent(name, parentBranch)
		}
		return r.Dir, nil
	}

	if dir == "" {
		dir = filepath.Join(workspace.WorkDir(r.RepoRoot), sanitizeDirName(name))
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Stat(workspace.CheckoutPath(abs)); statErr == nil {
		return "", fmt.Errorf("repo: %s already has a checkout", abs)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	if err := r.hydrateViewDefsAt(ctx, abs, entries, nil); err != nil {
		return "", err
	}

	info := workspace.CheckoutInfo{
		CheckoutID:   workspace.NewID("chk"),
		RepoRoot:     r.RepoRoot,
		Branch:       name,
		Head:         target,
		ParentBranch: parentBranch,
		View:         spec,
	}
	if err := workspace.SaveCheckout(abs, info); err != nil {
		return "", err
	}
	if err := r.setLocalRef(ctx, name, target); err != nil {
		return "", err
	}
	if parentBranch != "" {
		_ = r.SetBranchParent(name, parentBranch)
	}

	matcher, err := matcherFor(abs, spec)
	if err != nil {
		return "", err
	}
	if err := r.writeEntries(ctx, abs, matcher, entries, r.Dir); err != nil {
		return "", err
	}

	vj, _ := jsonMarshal(spec)
	if err := r.DB.UpsertCheckout(workspace.CheckoutRow{
		CheckoutID: info.CheckoutID,
		DirPath:    abs,
		Branch:     name,
		Head:       target,
		ViewJSON:   vj,
	}); err != nil {
		return "", err
	}
	return abs, nil
}

// Switch moves the current checkout onto another branch or snapshot.
//
// Enforces 1 branch = at most 1 active checkout directory: if target is a
// branch already open in another folder, Switch refuses and points to `furl cd`.
// Switching to a raw snapshot hash puts the checkout in detached state.
func (r *Repo) Switch(ctx context.Context, target string, spec view.ViewSpec) error {
	if err := r.ensureNoPendingMerge("branch switch"); err != nil {
		return err
	}
	dirty, err := r.isDirty(ctx)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("repo: working tree has uncommitted changes; commit or discard them first")
	}

	isBranch := false
	if _, _, err := manifest.ReadRef(ctx, r.Local, target); err == nil {
		isBranch = true
	} else if r.Remote != nil {
		if ref, _, rerr := manifest.ReadRef(ctx, r.Remote, target); rerr == nil {
			if err := r.SyncIndexes(ctx); err != nil {
				return err
			}
			if err := r.setLocalRef(ctx, target, ref.Snapshot); err != nil {
				return err
			}
			isBranch = true
		}
	}

	if isBranch {
		if err := r.ensureBranchNotMerging(target, "branch switch"); err != nil {
			return err
		}
		rows, err := r.DB.ListCheckouts()
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Branch != target || samePath(row.DirPath, r.Dir) {
				continue
			}
			if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr == nil {
				return fmt.Errorf("repo: branch %q is already open at %s; run `furl cd %s` (or `furl branch rm %s` first)", target, row.DirPath, target, target)
			}
		}
	}

	snap, err := r.resolveSnapshot(ctx, target)
	if err != nil {
		return err
	}
	if spec.IsUnspecified() {
		spec = r.Info.View
	}
	if err := r.applySnapshot(ctx, snap, spec, r.Dir); err != nil {
		return err
	}
	if isBranch {
		r.Info.Branch = target
	} else {
		r.Info.Branch = ""
	}
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return err
	}
	return r.register()
}

// ResetResult summarizes a branch reset operation (or preview before confirmation).
type ResetResult struct {
	Branch    string `json:"branch"`
	From      string `json:"from"`
	To        string `json:"to"`
	ToMessage string `json:"to_message,omitempty"`
	Soft      bool   `json:"soft"`
	WasDirty  bool   `json:"was_dirty,omitempty"`
	Discarded int    `json:"discarded,omitempty"`
}

// ResolveResetTarget validates that the checkout can be reset to ref (not
// detached, ref exists, working tree clean unless soft or force) without
// mutating refs or files. Used by CLI confirmation prompts and Reset.
func (r *Repo) ResolveResetTarget(ctx context.Context, ref string, soft, force bool) (*ResetResult, error) {
	if err := r.ensureNoPendingMerge("reset"); err != nil {
		return nil, err
	}
	if r.Info.Branch == "" {
		return nil, fmt.Errorf("repo: cannot reset a detached checkout; switch to a branch first (`furl branch switch <name>` or `furl branch new <name> --here`)")
	}
	trimmed := strings.Trim(ref, " \t\r\n\v\f")
	if trimmed == "" {
		return nil, fmt.Errorf("repo: reset requires a target ref (e.g. `furl reset remote/%s` or a snapshot hash)", r.Info.Branch)
	}
	targetSnap, err := r.resolveSnapshot(ctx, trimmed)
	if err != nil {
		return nil, err
	}
	if targetSnap == "" {
		return nil, fmt.Errorf("repo: ref %q has no snapshots yet", trimmed)
	}
	dirty, err := r.isDirty(ctx)
	if err != nil {
		return nil, err
	}
	if dirty && !soft && !force {
		return nil, fmt.Errorf("repo: working tree has uncommitted changes; commit them, pass --soft to keep edits on disk, or pass -f/--force to discard")
	}
	msg := ""
	if snap, serr := manifest.ReadSnapshotSealed(ctx, r.Content, targetSnap, r.Cipher); serr == nil {
		msg = snap.Message
	}
	return &ResetResult{
		Branch:    r.Info.Branch,
		From:      r.Info.Head,
		To:        targetSnap,
		ToMessage: msg,
		Soft:      soft,
		WasDirty:  dirty,
	}, nil
}

// Reset moves the current local branch ref to targetRef (supporting
// `remote/<branch>`, `<remote>/<branch>`, branch names, or snapshot hashes).
//
// With soft=false (default), updates the working tree to match targetRef
// (requiring a clean tree unless force=true, in which case tracked dirty edits
// are discarded). With soft=true, moves only the branch ref and HEAD while
// keeping working-tree files on disk intact.
func (r *Repo) Reset(ctx context.Context, targetRef string, soft, force bool) (*ResetResult, error) {
	res, err := r.ResolveResetTarget(ctx, targetRef, soft, force)
	if err != nil {
		return nil, err
	}

	if soft {
		if err := r.setLocalRef(ctx, res.Branch, res.To); err != nil {
			return nil, err
		}
		prevHead := r.Info.Head
		prevMerging := r.Info.Merging
		prevOverrides := r.Info.PendingOverrides
		r.Info.Head = res.To
		r.Info.Merging = nil
		r.Info.PendingOverrides = nil
		if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
			r.Info.Head = prevHead
			r.Info.Merging = prevMerging
			r.Info.PendingOverrides = prevOverrides
			return nil, err
		}
		if err := r.register(); err != nil {
			return nil, err
		}
		return res, nil
	}

	prevMerging := r.Info.Merging
	prevOverrides := r.Info.PendingOverrides
	r.Info.Merging = nil
	r.Info.PendingOverrides = nil
	if err := r.applySnapshot(ctx, res.To, r.Info.View, r.Dir); err != nil {
		r.Info.Merging = prevMerging
		r.Info.PendingOverrides = prevOverrides
		return nil, err
	}
	if err := r.setLocalRef(ctx, res.Branch, res.To); err != nil {
		return nil, err
	}

	// When --force is passed on a dirty checkout, also restore any tracked
	// files that were modified/deleted on disk despite being unchanged between
	// old HEAD and target snapshot (applySnapshot only rewrites manifest diffs).
	if force && res.WasDirty {
		st, serr := r.Status(ctx)
		if serr != nil {
			return nil, serr
		}
		var dirtyTracked []string
		for _, ch := range st.Changes {
			if ch.Status == StatusModified || ch.Status == StatusDeleted {
				dirtyTracked = append(dirtyTracked, ch.Path)
			}
		}
		if len(dirtyTracked) > 0 {
			n, rerr := r.Restore(ctx, "HEAD", dirtyTracked)
			if rerr != nil {
				return nil, rerr
			}
			res.Discarded = n
		}
	}

	return res, nil
}

// EnsureCheckout returns the local directory for branch, creating and
// materializing a checkout under .furl/work/<branch> if none exists yet (and
// fetching from the remote when the branch only exists remotely). An empty
// branch returns the primary repository root.
func (r *Repo) EnsureCheckout(ctx context.Context, branch string, spec view.ViewSpec) (string, error) {
	branch = strings.Trim(branch, " \t\r\n\v\f")
	if branch == "" {
		return r.RepoRoot, nil
	}
	if err := store.ValidateRefName(branch); err != nil {
		return "", fmt.Errorf("repo: invalid branch name %q", branch)
	}

	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return "", err
	}
	var fallbackDir string
	for _, row := range rows {
		if row.Branch != branch {
			continue
		}
		if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr != nil {
			continue
		}
		if samePath(row.DirPath, r.RepoRoot) {
			return row.DirPath, nil
		}
		if fallbackDir == "" {
			fallbackDir = row.DirPath
		}
	}
	if fallbackDir != "" {
		return fallbackDir, nil
	}

	// Not checked out locally yet: resolve local ref first, then remote.
	var snapHash string
	if ref, _, err := manifest.ReadRef(ctx, r.Local, branch); err == nil {
		snapHash = ref.Snapshot
	} else if r.Remote != nil {
		ref, _, rerr := manifest.ReadRef(ctx, r.Remote, branch)
		if rerr != nil {
			if errors.Is(rerr, store.ErrNotFound) {
				return "", fmt.Errorf("repo: branch %q not found locally or on remote (use `furl branch fork %s` to create it)", branch, branch)
			}
			return "", rerr
		}
		if err := r.SyncIndexes(ctx); err != nil {
			return "", err
		}
		if err := r.setLocalRef(ctx, branch, ref.Snapshot); err != nil {
			return "", err
		}
		snapHash = ref.Snapshot
	} else {
		return "", fmt.Errorf("repo: branch %q not found (use `furl branch fork %s` to create it)", branch, branch)
	}

	m, _, err := r.manifestAndHash(ctx, snapHash)
	if err != nil {
		return "", err
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		return "", err
	}
	spec = r.resolveCheckoutView(spec, view.FullSpec(), entries)

	abs := filepath.Join(workspace.WorkDir(r.RepoRoot), sanitizeDirName(branch))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	if err := r.hydrateViewDefsAt(ctx, abs, entries, nil); err != nil {
		return "", err
	}
	info := workspace.CheckoutInfo{
		CheckoutID: workspace.NewID("chk"),
		RepoRoot:   r.RepoRoot,
		Branch:     branch,
		Head:       snapHash,
		View:       spec,
	}
	if err := workspace.SaveCheckout(abs, info); err != nil {
		return "", err
	}
	matcher, err := matcherFor(abs, spec)
	if err != nil {
		return "", err
	}
	if err := r.writeEntries(ctx, abs, matcher, entries, r.Dir); err != nil {
		return "", err
	}
	vj, _ := jsonMarshal(spec)
	if err := r.DB.UpsertCheckout(workspace.CheckoutRow{
		CheckoutID: info.CheckoutID,
		DirPath:    abs,
		Branch:     branch,
		Head:       snapHash,
		ViewJSON:   vj,
	}); err != nil {
		return "", err
	}
	return abs, nil
}

// Drop removes a forked checkout directory (never the primary root) and, when
// deleteBranch is set, deletes the local branch ref even if no folder exists.
func (r *Repo) Drop(ctx context.Context, branch string, deleteBranch, force bool) (string, error) {
	if err := r.ensureNoPendingMerge("branch rm"); err != nil {
		return "", err
	}
	if err := r.ensureBranchNotMerging(branch, "branch rm"); err != nil {
		return "", err
	}
	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return "", err
	}
	var (
		forkRow *workspace.CheckoutRow
		homeOn  bool
	)
	for i := range rows {
		if rows[i].Branch != branch {
			continue
		}
		if samePath(rows[i].DirPath, r.RepoRoot) {
			homeOn = true
			continue
		}
		forkRow = &rows[i]
		break
	}
	if forkRow == nil {
		if !deleteBranch {
			return "", fmt.Errorf("repo: branch %q has no forked checkout to remove (pass -D to delete the branch ref)", branch)
		}
		if homeOn && !force {
			return "", fmt.Errorf("repo: branch %q is currently open in the home folder; switch away first (or pass --force)", branch)
		}
		if _, _, err := manifest.ReadRef(ctx, r.Local, branch); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return "", fmt.Errorf("repo: branch %q not found", branch)
			}
			return "", err
		}
		if err := r.Local.Delete(ctx, "refs/branches/"+branch); err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		r.reparentChildrenAfterDelete(branch)
		return "branch " + branch, nil
	}
	if !force && samePath(forkRow.DirPath, r.Dir) {
		return "", fmt.Errorf("repo: refusing to remove the current checkout")
	}
	if !force {
		if co, loadErr := workspace.LoadCheckoutFile(forkRow.DirPath); loadErr == nil {
			sub, openErr := openRepo(co.RepoRoot, forkRow.DirPath, *co)
			if openErr == nil {
				dirty, dirtyErr := sub.isDirty(ctx)
				_ = sub.Close()
				if dirtyErr != nil {
					return "", dirtyErr
				}
				if dirty {
					return "", fmt.Errorf("repo: %s has uncommitted changes; use --force to discard", forkRow.DirPath)
				}
			}
		}
	}
	if err := os.RemoveAll(forkRow.DirPath); err != nil {
		return "", err
	}
	if err := r.DB.DeleteCheckout(forkRow.CheckoutID); err != nil {
		return "", err
	}
	if deleteBranch {
		if err := r.Local.Delete(ctx, "refs/branches/"+branch); err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		r.reparentChildrenAfterDelete(branch)
	}
	return forkRow.DirPath, nil
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return aa == bb
}
