package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
	"golang.org/x/sync/errgroup"
)

// BranchInfo describes one branch and where it is checked out locally.
type BranchInfo struct {
	Name     string   `json:"name"`
	Snapshot string   `json:"snapshot"`
	Dirs     []string `json:"dirs,omitempty"`
	Dirty    bool     `json:"dirty,omitempty"`
	Current  bool     `json:"current,omitempty"`
}

// BranchListOptions configures branch listing. SkipDirty avoids scanning every
// checkout for uncommitted changes, which is much faster on large workspaces or
// immediately after a state-cache wipe.
type BranchListOptions struct {
	SkipDirty bool
}

// Branches lists local and remote branches with their local checkouts. A
// branch may be checked out in more than one directory (the primary root and
// worktrees), so every directory is reported.
func (r *Repo) Branches(ctx context.Context) ([]BranchInfo, error) {
	return r.BranchesWithOptions(ctx, BranchListOptions{})
}

// BranchesWithOptions is Branches with explicit listing options.
func (r *Repo) BranchesWithOptions(ctx context.Context, opts BranchListOptions) ([]BranchInfo, error) {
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
	rowDirty := make([]bool, len(rows))
	if !opts.SkipDirty {
		limit := runtime.GOMAXPROCS(0)
		if limit > 4 {
			limit = 4
		}
		if limit < 1 {
			limit = 1
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(limit)
		for i := range rows {
			row := &rows[i]
			fi, statErr := os.Stat(row.DirPath)
			if statErr != nil || !fi.IsDir() {
				continue
			}
			co, loadErr := workspace.LoadCheckoutFile(row.DirPath)
			if loadErr != nil {
				continue
			}
			idx, rowCopy, infoCopy := i, *row, *co
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				// Reuse the parent repo's stores/DB/config instead of reopening a
				// full Repo (and remote/cipher) for every checkout.
				sub := &Repo{
					RepoRoot: r.RepoRoot,
					Dir:      rowCopy.DirPath,
					Cfg:      r.Cfg,
					Info:     infoCopy,
					Local:    r.Local,
					Remote:   r.Remote,
					Content:  r.Content,
					DB:       r.DB,
					Cache:    r.Cache,
					Cipher:   r.Cipher,
				}
				dirty, dirtyErr := sub.isDirty(gctx)
				if dirtyErr != nil {
					return dirtyErr
				}
				rowDirty[idx] = dirty
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}
	byBranch := map[string][]int{}
	for i := range rows {
		row := rows[i]
		byBranch[row.Branch] = append(byBranch[row.Branch], i)
	}

	var out []BranchInfo
	for name, ref := range refs {
		info := BranchInfo{Name: name, Snapshot: ref.Snapshot}
		for _, idx := range byBranch[name] {
			row := rows[idx]
			info.Dirs = append(info.Dirs, row.DirPath)
			if samePath(row.DirPath, r.Dir) {
				info.Current = true
			}
			if rowDirty[idx] {
				info.Dirty = true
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
			if cached, cerr := readCachedRemoteBranchRef(ctx, r.Local, r.defaultRemoteName(), branch); cerr == nil {
				return cached.Snapshot, nil
			}
			return "", err
		}
		obj, _, err := manifest.ReadRef(ctx, st, branch)
		if err != nil {
			if cached, cerr := readCachedRemoteBranchRef(ctx, r.Local, canonical, branch); cerr == nil {
				return cached.Snapshot, nil
			}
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
			if cached, cerr := readCachedRemoteBranchRef(ctx, r.Local, remoteName, branch); cerr == nil {
				return cached.Snapshot, nil
			}
			return "", err
		}
		obj, _, err := manifest.ReadRef(ctx, st, branch)
		if err != nil {
			if cached, cerr := readCachedRemoteBranchRef(ctx, r.Local, canonical, branch); cerr == nil {
				return cached.Snapshot, nil
			}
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
	if cached, err := readCachedRemoteBranchRef(ctx, r.Local, r.defaultRemoteName(), trimmed); err == nil {
		return cached.Snapshot, nil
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
	objs, err := st.List(ctx, "commits/"+prefix)
	if err != nil {
		if ctx.Err() != nil {
			return "", true, ctx.Err()
		}
		return "", false, nil
	}
	seen := make(map[string]struct{}, len(objs))
	var matches []string
	for _, o := range objs {
		if !strings.HasPrefix(o.Key, "commits/") || !strings.HasSuffix(o.Key, ".json") {
			continue
		}
		hash := strings.TrimSuffix(strings.TrimPrefix(o.Key, "commits/"), ".json")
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

// ensureNewBranchName refuses to create a branch whose local ref, live
// checkout, or default-remote ref already exists.
func (r *Repo) ensureNewBranchName(ctx context.Context, name string) error {
	if _, _, err := manifest.ReadRef(ctx, r.Local, name); err == nil {
		return fmt.Errorf("repo: branch %q already exists; choose a new branch name", name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Branch != name {
			continue
		}
		if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr == nil {
			return fmt.Errorf("repo: branch %q already has a checkout at %s; choose a new branch name", name, row.DirPath)
		} else if os.IsNotExist(statErr) {
			_ = r.DB.DeleteCheckout(row.CheckoutID)
		}
	}
	if r.Remote != nil {
		if _, _, rerr := manifest.ReadRef(ctx, r.Remote, name); rerr == nil {
			remoteName := r.Cfg.DefaultRemote
			if remoteName == "" {
				remoteName = workspace.DefaultRemoteName
			}
			return fmt.Errorf("repo: branch %q already exists on remote %q; use `furl branch cd %q` to check it out, or choose a new branch name", name, remoteName, name)
		}
		// A transport/auth error on the remote must not prevent local branch
		// creation; only a positive remote match blocks the new name.
	}
	return nil
}

// createLocalRef creates a brand-new local branch ref using create-once
// semantics so concurrent branch creation cannot overwrite an existing ref.
func (r *Repo) createLocalRef(ctx context.Context, branch, snap string) error {
	if err := r.FlushHistory(ctx); err != nil {
		return err
	}
	now := time.Now().UTC()
	by := r.Config().AuthorDisplay()
	ref := manifest.Ref{Snapshot: snap, UpdatedAt: now, UpdatedBy: by}
	if s, err := manifest.ReadSnapshotSealed(ctx, r.Content, snap, r.Cipher); err == nil {
		ref = manifest.RefForSnapshot(snap, s, now, by)
	}
	_, err := manifest.WriteRef(ctx, r.Local, branch, ref, "")
	if errors.Is(err, store.ErrAlreadyExists) {
		return fmt.Errorf("repo: branch %q already exists; choose a new branch name", branch)
	}
	return err
}

// validateNewCheckoutTarget accepts a missing path or an existing empty
// directory, and refuses files, symlinks, and non-empty directories.
func validateNewCheckoutTarget(abs string) error {
	fi, statErr := os.Lstat(abs)
	if os.IsNotExist(statErr) {
		return nil
	}
	if statErr != nil {
		return statErr
	}
	if !fi.IsDir() {
		return fmt.Errorf("repo: %s exists and is not a directory", abs)
	}
	entries, rerr := os.ReadDir(abs)
	if rerr != nil {
		return rerr
	}
	if len(entries) > 0 {
		return fmt.Errorf("repo: refusing to create a checkout in non-empty directory %s", abs)
	}
	return nil
}

// createCheckoutAt builds a complete checkout in a private temporary sibling
// directory and atomically renames it into abs. Concurrent creators can never
// observe or delete each other's in-progress checkout.
func (r *Repo) createCheckoutAt(abs string, build func(tmpDir string) error) error {
	if err := validateNewCheckoutTarget(abs); err != nil {
		return err
	}
	parent := filepath.Dir(abs)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".furl-checkout-*")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if err := build(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, abs); err != nil {
		// Some platforms refuse to rename over an existing empty directory;
		// remove it only if it is still an empty directory, then retry.
		if fi, statErr := os.Lstat(abs); statErr == nil && fi.IsDir() {
			if entries, rerr := os.ReadDir(abs); rerr == nil && len(entries) == 0 {
				if rmErr := os.Remove(abs); rmErr == nil || os.IsNotExist(rmErr) {
					if retryErr := os.Rename(tmp, abs); retryErr == nil {
						cleanup = false
						return nil
					} else {
						err = retryErr
					}
				}
			}
		}
		return fmt.Errorf("repo: create checkout at %s: %w", abs, err)
	}
	cleanup = false
	return nil
}

func (r *Repo) prepareNewBranch(ctx context.Context, name, from, op string) (target, parentBranch string, err error) {
	if err := store.ValidateRefName(name); err != nil {
		return "", "", fmt.Errorf("repo: invalid branch name %q", name)
	}
	if err := r.ensureNoPendingMerge(op); err != nil {
		return "", "", err
	}
	if from = strings.TrimSpace(from); from != "" {
		if _, _, rerr := manifest.ReadRef(ctx, r.Local, from); rerr == nil {
			if err := r.ensureBranchNotMerging(from, op); err != nil {
				return "", "", err
			}
		}
	}
	if err := r.ensureNewBranchName(ctx, name); err != nil {
		return "", "", err
	}
	parentBranch = r.newBranchParent(ctx, from)
	if parentBranch == name {
		parentBranch = ""
	}
	target, err = r.resolveSnapshot(ctx, from)
	if err != nil {
		return "", "", err
	}
	return target, parentBranch, nil
}

// CreateBranch creates a local branch ref at HEAD (or from) without creating
// a worktree. Use Switch in the primary checkout or NewWorktree for a worktree.
func (r *Repo) CreateBranch(ctx context.Context, name, from string) error {
	if err := store.ValidateRefName(name); err != nil {
		return fmt.Errorf("repo: invalid branch name %q", name)
	}
	unlock, err := r.lockBranch(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	target, parentBranch, err := r.prepareNewBranch(ctx, name, from, "branch create")
	if err != nil {
		return err
	}
	if err := r.createLocalRef(ctx, name, target); err != nil {
		return err
	}
	if parentBranch != "" {
		_ = r.SetBranchParent(name, parentBranch)
	}
	return nil
}

// NewWorktree creates a branch and materializes it in its own worktree
// directory under .furl/work/, returning that directory.
func (r *Repo) NewWorktree(ctx context.Context, name, from string, spec view.ViewSpec) (string, error) {
	if err := store.ValidateRefName(name); err != nil {
		return "", fmt.Errorf("repo: invalid branch name %q", name)
	}
	unlock, err := r.lockBranch(ctx, name)
	if err != nil {
		return "", err
	}
	defer unlock()
	target, parentBranch, err := r.prepareNewBranch(ctx, name, from, "branch new")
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

	abs := filepath.Join(workspace.WorkDir(r.RepoRoot), sanitizeDirName(name))
	if _, statErr := os.Stat(workspace.CheckoutPath(abs)); statErr == nil {
		return "", fmt.Errorf("repo: %s already has a checkout", abs)
	}
	// Claim the branch ref first; this serializes concurrent creations of the
	// same branch so no two processes can build/remove the same worktree.
	if err := r.createLocalRef(ctx, name, target); err != nil {
		return "", err
	}
	cleanupRef := func() {
		// Under the per-branch lock no concurrent NewWorktree/EnsureCheckout can
		// own this branch; still verify no live checkout exists before deleting.
		homeOn, worktreeRows, derr := r.branchCheckouts(name)
		if derr != nil || homeOn || len(worktreeRows) > 0 {
			return
		}
		if _, lerr := workspace.LoadCheckoutFile(abs); lerr == nil {
			return
		}
		_ = r.Local.Delete(ctx, "refs/branches/"+name)
		_ = r.RemoveBranchParent(name)
	}

	info := workspace.CheckoutInfo{
		CheckoutID:   workspace.NewID("chk"),
		RepoRoot:     r.RepoRoot,
		Branch:       name,
		Head:         target,
		ParentBranch: parentBranch,
		View:         spec,
	}
	err = r.createCheckoutAt(abs, func(tmp string) error {
		if err := r.hydrateViewDefsAt(ctx, tmp, entries, nil); err != nil {
			return err
		}
		if err := workspace.SaveCheckout(tmp, info); err != nil {
			return err
		}
		matcher, err := matcherFor(tmp, spec)
		if err != nil {
			return err
		}
		return r.writeEntries(ctx, tmp, matcher, entries, r.Dir)
	})
	if err != nil {
		cleanupRef()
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
		cleanupRef()
		_ = os.RemoveAll(abs)
		return "", err
	}
	if parentBranch != "" {
		_ = r.SetBranchParent(name, parentBranch)
	}
	return abs, nil
}

// SwitchOptions controls `furl branch switch`.
type SwitchOptions struct {
	// Drop removes a clean worktree that currently owns the target branch
	// before switching the primary checkout onto it.
	Drop bool
	// Force discards uncommitted changes in that dropped worktree. It is only
	// valid together with Drop and never discards changes in the primary checkout.
	Force bool
}

// Switch moves the primary (root) checkout onto another branch or snapshot.
//
// Worktrees under .furl/work/ are permanently bound to their branch; only the
// primary checkout can switch. A branch already open in a worktree is refused
// unless opts.Drop is set (which drops that worktree, keeping the branch ref).
// Switching to a raw snapshot hash puts the primary checkout in detached state.
func (r *Repo) Switch(ctx context.Context, target string, spec view.ViewSpec) error {
	return r.SwitchWithOptions(ctx, target, spec, SwitchOptions{})
}

// SwitchWithOptions is Switch with --drop/--force worktree handling.
func (r *Repo) SwitchWithOptions(ctx context.Context, target string, spec view.ViewSpec, opts SwitchOptions) error {
	if opts.Force && !opts.Drop {
		return fmt.Errorf("repo: --force requires --drop")
	}
	if !samePath(r.Dir, r.RepoRoot) {
		return fmt.Errorf("repo: branch switch only works in the primary checkout %s; from a worktree use `furl cd <branch>` or `furl branch new <name>`", r.RepoRoot)
	}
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
	unlock, err := r.lockBranch(ctx, target)
	if err != nil {
		return err
	}
	defer unlock()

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

	if opts.Drop && !isBranch {
		return fmt.Errorf("repo: --drop requires an existing branch target (got snapshot or unknown ref %q)", target)
	}
	snap, err := r.resolveSnapshot(ctx, target)
	if err != nil {
		return err
	}

	if isBranch {
		if err := r.ensureBranchNotMerging(target, "branch switch"); err != nil {
			return err
		}
		rows, err := r.DB.ListCheckouts()
		if err != nil {
			return err
		}
		var openDirs []string
		for _, row := range rows {
			if row.Branch != target {
				continue
			}
			if samePath(row.DirPath, r.RepoRoot) {
				continue
			}
			if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr != nil {
				continue
			}
			openDirs = append(openDirs, row.DirPath)
		}
		if len(openDirs) > 0 {
			if !opts.Drop {
				return fmt.Errorf("repo: branch %q is already open at %s; run `furl cd %s`, or pass --drop to remove that worktree and switch the primary checkout", target, openDirs[0], target)
			}
			if len(openDirs) > 1 {
				return fmt.Errorf("repo: branch %q is open in multiple worktrees (%s); drop the extras with `furl branch drop %s` first", target, strings.Join(openDirs, ", "), target)
			}
			if _, err := r.dropWorktreeLocked(ctx, target, opts.Force); err != nil {
				return err
			}
		}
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
		return nil, fmt.Errorf("repo: cannot reset a detached checkout; switch to a branch first (`furl branch switch <name>`)")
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
	// old HEAD and target snapshot (applySnapshot only rewrites manifest diffs),
	// and remove untracked files so the discard prompt is truthful.
	if force && res.WasDirty {
		st, serr := r.Status(ctx)
		if serr != nil {
			return nil, serr
		}
		var dirtyTracked []string
		var untracked []string
		for _, ch := range st.Changes {
			switch ch.Status {
			case StatusModified, StatusDeleted:
				dirtyTracked = append(dirtyTracked, ch.Path)
			case StatusAdded:
				untracked = append(untracked, ch.Path)
			}
		}
		if len(dirtyTracked) > 0 {
			n, rerr := r.Restore(ctx, "HEAD", dirtyTracked)
			if rerr != nil {
				return nil, rerr
			}
			res.Discarded += n
		}
		var untrackedDeleted []string
		for _, p := range untracked {
			abs, aerr := safeJoinRepo(r.Dir, p)
			if aerr != nil {
				return nil, aerr
			}
			removeFileAndEmptyParents(r.Dir, abs)
			untrackedDeleted = append(untrackedDeleted, p)
			res.Discarded++
		}
		if len(untrackedDeleted) > 0 {
			_ = r.DB.DeleteStats(r.checkoutID(), untrackedDeleted)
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
	unlock, err := r.lockBranch(ctx, branch)
	if err != nil {
		return "", err
	}
	defer unlock()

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
			if os.IsNotExist(statErr) {
				// Prune stale registry rows whose checkout metadata is gone so a
				// fresh checkout in the same directory can be registered.
				_ = r.DB.DeleteCheckout(row.CheckoutID)
			}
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
				return "", fmt.Errorf("repo: branch %q not found locally or on remote (use `furl branch new %s` to create it)", branch, branch)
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
		return "", fmt.Errorf("repo: branch %q not found (use `furl branch new %s` to create it)", branch, branch)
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
	info := workspace.CheckoutInfo{
		CheckoutID: workspace.NewID("chk"),
		RepoRoot:   r.RepoRoot,
		Branch:     branch,
		Head:       snapHash,
		View:       spec,
	}
	err = r.createCheckoutAt(abs, func(tmp string) error {
		if err := r.hydrateViewDefsAt(ctx, tmp, entries, nil); err != nil {
			return err
		}
		if err := workspace.SaveCheckout(tmp, info); err != nil {
			return err
		}
		matcher, err := matcherFor(tmp, spec)
		if err != nil {
			return err
		}
		return r.writeEntries(ctx, tmp, matcher, entries, r.Dir)
	})
	if err != nil {
		// A concurrent EnsureCheckout may have completed the same branch; reuse
		// its checkout instead of failing.
		if co, lerr := workspace.LoadCheckoutFile(abs); lerr == nil && co.Branch == branch {
			return abs, nil
		}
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
		_ = os.RemoveAll(abs)
		return "", err
	}
	return abs, nil
}

func (r *Repo) branchCheckouts(branch string) (homeOn bool, worktreeRows []workspace.CheckoutRow, err error) {
	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return false, nil, err
	}
	for _, row := range rows {
		if row.Branch != branch {
			continue
		}
		if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr != nil {
			continue
		}
		if samePath(row.DirPath, r.RepoRoot) {
			homeOn = true
			continue
		}
		worktreeRows = append(worktreeRows, row)
	}
	return homeOn, worktreeRows, nil
}

func (r *Repo) worktreeDirty(ctx context.Context, dir string) (bool, error) {
	co, err := workspace.LoadCheckoutFile(dir)
	if err != nil {
		return false, err
	}
	sub, err := openRepo(co.RepoRoot, dir, *co)
	if err != nil {
		return false, err
	}
	defer sub.Close()
	return sub.isDirty(ctx)
}

func validateBranchOpName(branch, op string) (string, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return "", fmt.Errorf("repo: %s requires a branch name", op)
	}
	if err := store.ValidateRefName(branch); err != nil {
		return "", fmt.Errorf("repo: invalid branch name %q", branch)
	}
	return branch, nil
}

// DropWorktree removes a non-current worktree directory while keeping the
// branch ref. It never removes the primary/current checkout.
func (r *Repo) DropWorktree(ctx context.Context, branch string, force bool) (string, error) {
	branch, err := validateBranchOpName(branch, "branch drop")
	if err != nil {
		return "", err
	}
	unlock, err := r.lockBranch(ctx, branch)
	if err != nil {
		return "", err
	}
	defer unlock()
	return r.dropWorktreeLocked(ctx, branch, force)
}

func (r *Repo) dropWorktreeLocked(ctx context.Context, branch string, force bool) (string, error) {
	if err := r.ensureNoPendingMerge("branch drop"); err != nil {
		return "", err
	}
	if err := r.ensureBranchNotMerging(branch, "branch drop"); err != nil {
		return "", err
	}
	if r.Info.Branch == branch && !samePath(r.Dir, r.RepoRoot) {
		return "", fmt.Errorf("repo: refusing to remove the current checkout %s; switch away first", r.Dir)
	}
	homeOn, worktreeRows, err := r.branchCheckouts(branch)
	if err != nil {
		return "", err
	}
	for _, row := range worktreeRows {
		if samePath(row.DirPath, r.Dir) {
			return "", fmt.Errorf("repo: refusing to remove the current checkout %s; switch away first", row.DirPath)
		}
	}
	if len(worktreeRows) == 0 {
		if homeOn {
			return "", fmt.Errorf("repo: branch %q is checked out in the primary checkout %s; use `furl branch switch` to change the root branch", branch, r.RepoRoot)
		}
		return "", fmt.Errorf("repo: branch %q has no worktree to drop", branch)
	}
	if len(worktreeRows) > 1 {
		dirs := make([]string, 0, len(worktreeRows))
		for _, row := range worktreeRows {
			dirs = append(dirs, row.DirPath)
		}
		return "", fmt.Errorf("repo: branch %q is open in multiple worktrees (%s); drop the extras first", branch, strings.Join(dirs, ", "))
	}
	worktreeRow := worktreeRows[0]
	if !force {
		dirty, derr := r.worktreeDirty(ctx, worktreeRow.DirPath)
		if derr != nil {
			return "", derr
		}
		if dirty {
			return "", fmt.Errorf("repo: %s has uncommitted changes; use --force to discard", worktreeRow.DirPath)
		}
	}
	if err := os.RemoveAll(worktreeRow.DirPath); err != nil {
		return "", err
	}
	if err := r.DB.DeleteCheckout(worktreeRow.CheckoutID); err != nil {
		return "", err
	}
	return worktreeRow.DirPath, nil
}

// DeleteBranch deletes a local branch ref and removes its non-current worktree
// if one exists. It refuses if the branch is the current checkout or remains
// open in any other checkout; force only discards changes in the removed worktree.
func (r *Repo) DeleteBranch(ctx context.Context, branch string, force bool) (string, error) {
	branch, err := validateBranchOpName(branch, "branch delete")
	if err != nil {
		return "", err
	}
	unlock, err := r.lockBranch(ctx, branch)
	if err != nil {
		return "", err
	}
	defer unlock()
	return r.deleteBranchLocked(ctx, branch, force)
}

func (r *Repo) deleteBranchLocked(ctx context.Context, branch string, force bool) (string, error) {
	if err := r.ensureNoPendingMerge("branch delete"); err != nil {
		return "", err
	}
	if err := r.ensureBranchNotMerging(branch, "branch delete"); err != nil {
		return "", err
	}
	if r.Info.Branch == branch {
		return "", fmt.Errorf("repo: branch %q is currently open at %s; switch away first", branch, r.Dir)
	}
	homeOn, worktreeRows, err := r.branchCheckouts(branch)
	if err != nil {
		return "", err
	}
	for _, row := range worktreeRows {
		if samePath(row.DirPath, r.Dir) {
			return "", fmt.Errorf("repo: refusing to delete branch %q while checked out in the current checkout %s", branch, r.Dir)
		}
	}
	if homeOn {
		return "", fmt.Errorf("repo: branch %q is currently open in the primary checkout %s; switch away first", branch, r.RepoRoot)
	}
	if len(worktreeRows) > 1 {
		dirs := make([]string, 0, len(worktreeRows))
		for _, row := range worktreeRows {
			dirs = append(dirs, row.DirPath)
		}
		return "", fmt.Errorf("repo: branch %q is open in multiple worktrees (%s); drop the extras first", branch, strings.Join(dirs, ", "))
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, branch); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("repo: branch %q not found", branch)
		}
		return "", err
	}
	removedDir := ""
	if len(worktreeRows) == 1 {
		worktreeRow := worktreeRows[0]
		if !force {
			dirty, derr := r.worktreeDirty(ctx, worktreeRow.DirPath)
			if derr != nil {
				return "", derr
			}
			if dirty {
				return "", fmt.Errorf("repo: %s has uncommitted changes; use --force to discard", worktreeRow.DirPath)
			}
		}
		if err := os.RemoveAll(worktreeRow.DirPath); err != nil {
			return "", err
		}
		if err := r.DB.DeleteCheckout(worktreeRow.CheckoutID); err != nil {
			return "", err
		}
		removedDir = worktreeRow.DirPath
	}
	if err := r.Local.Delete(ctx, "refs/branches/"+branch); err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	r.reparentChildrenAfterDelete(branch)
	if removedDir != "" {
		return removedDir, nil
	}
	return "branch " + branch, nil
}

// Drop is the legacy branch rm helper: deleteBranch=false drops the worktree,
// deleteBranch=true deletes the branch ref (and its non-current worktree).
func (r *Repo) Drop(ctx context.Context, branch string, deleteBranch, force bool) (string, error) {
	if deleteBranch {
		return r.DeleteBranch(ctx, branch, force)
	}
	return r.DropWorktree(ctx, branch, force)
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return aa == bb
}
