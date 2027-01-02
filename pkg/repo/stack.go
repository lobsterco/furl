package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

// stackFile is the on-disk shape of .furl/stack.json. It is strictly local
// metadata (never uploaded to a remote store).
type stackFile struct {
	Version int               `json:"version"`
	Parents map[string]string `json:"parents"`
}

func loadStackFile(repoRoot string) (*stackFile, error) {
	sf := &stackFile{Version: 1, Parents: map[string]string{}}
	data, err := os.ReadFile(workspace.StackPath(repoRoot))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sf, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return sf, nil
	}
	if err := json.Unmarshal(data, sf); err != nil {
		return nil, fmt.Errorf("repo: parse %s: %w", workspace.StackPath(repoRoot), err)
	}
	if sf.Version == 0 {
		sf.Version = 1
	}
	if sf.Parents == nil {
		sf.Parents = map[string]string{}
	}
	return sf, nil
}

func saveStackFile(repoRoot string, sf *stackFile) error {
	sf.Version = 1
	if sf.Parents == nil {
		sf.Parents = map[string]string{}
	}
	if err := os.MkdirAll(workspace.Dir(repoRoot), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := workspace.StackPath(repoRoot)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".stack-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("repo: write %s: %w", path, err)
	}
	return nil
}

// BranchParent returns the tracked parent branch for branch ("" when none).
func (r *Repo) BranchParent(branch string) string {
	sf, err := loadStackFile(r.RepoRoot)
	if err != nil {
		return ""
	}
	return sf.Parents[strings.TrimSpace(branch)]
}

// SetBranchParent records parent as branch's parent ("" clears it). Cycles and
// self-parenting are rejected.
func (r *Repo) SetBranchParent(branch, parent string) error {
	branch = strings.TrimSpace(branch)
	parent = strings.TrimSpace(parent)
	if branch == "" {
		return fmt.Errorf("repo: branch name is required")
	}
	if err := store.ValidateRefName(branch); err != nil {
		return fmt.Errorf("repo: invalid branch name %q", branch)
	}
	if parent != "" {
		if err := store.ValidateRefName(parent); err != nil {
			return fmt.Errorf("repo: invalid parent branch name %q", parent)
		}
		if parent == branch {
			return fmt.Errorf("repo: branch %q cannot be its own parent", branch)
		}
	}
	sf, err := loadStackFile(r.RepoRoot)
	if err != nil {
		return err
	}
	if parent == "" {
		delete(sf.Parents, branch)
		return saveStackFile(r.RepoRoot, sf)
	}
	// Cycle check: walk parent's ancestors; reaching branch means a cycle.
	for cur, steps := parent, 0; cur != "" && steps < 1024; steps++ {
		if cur == branch {
			return fmt.Errorf("repo: setting parent of %q to %q would create a cycle", branch, parent)
		}
		cur = sf.Parents[cur]
	}
	sf.Parents[branch] = parent
	return saveStackFile(r.RepoRoot, sf)
}

// RemoveBranchParent clears branch's parent tracking entry.
func (r *Repo) RemoveBranchParent(branch string) error {
	sf, err := loadStackFile(r.RepoRoot)
	if err != nil {
		return err
	}
	delete(sf.Parents, strings.TrimSpace(branch))
	return saveStackFile(r.RepoRoot, sf)
}

// StackTree returns a copy of the tracked branch -> parent mapping.
func (r *Repo) StackTree() (map[string]string, error) {
	sf, err := loadStackFile(r.RepoRoot)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(sf.Parents))
	for k, v := range sf.Parents {
		out[k] = v
	}
	return out, nil
}

// reparentChildrenAfterDelete removes branch from stack.json and reparents any
// children of branch onto branch's former parent.
func (r *Repo) reparentChildrenAfterDelete(branch string) {
	sf, err := loadStackFile(r.RepoRoot)
	if err != nil {
		return
	}
	deletedParent := sf.Parents[branch]
	changed := false
	if _, ok := sf.Parents[branch]; ok {
		delete(sf.Parents, branch)
		changed = true
	}
	for child, parent := range sf.Parents {
		if parent != branch {
			continue
		}
		if deletedParent == "" || deletedParent == child {
			delete(sf.Parents, child)
		} else {
			sf.Parents[child] = deletedParent
		}
		changed = true
	}
	if changed {
		_ = saveStackFile(r.RepoRoot, sf)
	}
}

func (r *Repo) newBranchParent(ctx context.Context, from string) string {
	from = strings.TrimSpace(from)
	if from == "" || from == "HEAD" {
		return r.Info.Branch
	}
	if strings.HasPrefix(from, "remote/") {
		return ""
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, from); err == nil {
		return from
	}
	if r.Remote != nil {
		if _, _, err := manifest.ReadRef(ctx, r.Remote, from); err == nil {
			return from
		}
	}
	return ""
}

// StackNode describes one branch in the local branch stack.
type StackNode struct {
	Branch        string   `json:"branch"`
	Parent        string   `json:"parent,omitempty"`
	Head          string   `json:"head"`
	AheadOfParent int      `json:"ahead_of_parent"`
	NeedsSync     bool     `json:"needs_sync"`
	IsCurrent     bool     `json:"is_current,omitempty"`
	Children      []string `json:"children,omitempty"`
	Depth         int      `json:"depth"`
}

func stackAncestorSet(ctx context.Context, r *Repo, head string, max int) map[string]struct{} {
	out := map[string]struct{}{}
	if head == "" {
		return out
	}
	out[head] = struct{}{}
	queue := []string{head}
	for len(queue) > 0 && len(out) < max {
		cur := queue[0]
		queue = queue[1:]
		commit, err := manifest.ReadCommitSealed(ctx, r.Content, cur, r.Cipher)
		if err != nil {
			continue
		}
		for _, p := range commit.Parents {
			if p == "" {
				continue
			}
			if _, ok := out[p]; ok {
				continue
			}
			if len(out) >= max {
				break
			}
			out[p] = struct{}{}
			queue = append(queue, p)
		}
	}
	return out
}

func stackAheadCount(ctx context.Context, r *Repo, branchHead string, parentAnc map[string]struct{}, max int) int {
	count := 0
	cur := branchHead
	seen := map[string]struct{}{}
	for cur != "" && count < max {
		if _, ok := parentAnc[cur]; ok {
			break
		}
		if _, dup := seen[cur]; dup {
			break
		}
		seen[cur] = struct{}{}
		count++
		commit, err := manifest.ReadCommitSealed(ctx, r.Content, cur, r.Cipher)
		if err != nil {
			break
		}
		if len(commit.Parents) == 0 {
			break
		}
		cur = commit.Parents[0]
	}
	return count
}

// stackTopoOrder returns all branch names ordered roots-first, parents before
// children, deterministic alphabetical among siblings, cycle-safe.
func stackTopoOrder(branches map[string]manifest.Ref, parents map[string]string) []string {
	names := make([]string, 0, len(branches))
	exists := map[string]bool{}
	for n := range branches {
		names = append(names, n)
		exists[n] = true
	}
	sort.Strings(names)
	children := map[string][]string{}
	roots := make([]string, 0, len(names))
	for _, n := range names {
		p := parents[n]
		if p != "" && exists[p] && p != n {
			children[p] = append(children[p], n)
		} else {
			roots = append(roots, n)
		}
	}
	for p := range children {
		sort.Strings(children[p])
	}
	sort.Strings(roots)
	var out []string
	visited := map[string]bool{}
	var walk func(string)
	walk = func(n string) {
		if visited[n] {
			return
		}
		visited[n] = true
		out = append(out, n)
		for _, c := range children[n] {
			walk(c)
		}
	}
	for _, r := range roots {
		walk(r)
	}
	// Any remaining nodes are part of a cycle; append deterministically.
	for _, n := range names {
		walk(n)
	}
	return out
}

// StackNodes returns every local branch with its parent, sync state, and
// topological ordering from roots down.
func (r *Repo) StackNodes(ctx context.Context) ([]StackNode, error) {
	refs, err := manifest.ListBranches(ctx, r.Local)
	if err != nil {
		return nil, err
	}
	sf, err := loadStackFile(r.RepoRoot)
	if err != nil {
		return nil, err
	}
	parents := map[string]string{}
	for b, p := range sf.Parents {
		if _, ok := refs[b]; !ok {
			continue
		}
		if _, ok := refs[p]; !ok || p == b {
			continue
		}
		parents[b] = p
	}
	children := map[string][]string{}
	for b, p := range parents {
		children[p] = append(children[p], b)
	}
	for p := range children {
		sort.Strings(children[p])
	}
	order := stackTopoOrder(refs, parents)
	depth := map[string]int{}
	for _, b := range order {
		if p := parents[b]; p != "" {
			depth[b] = depth[p] + 1
		}
	}
	out := make([]StackNode, 0, len(order))
	for _, b := range order {
		ref := refs[b]
		node := StackNode{
			Branch:    b,
			Parent:    parents[b],
			Head:      ref.Commit,
			IsCurrent: r.Info.Branch == b,
			Children:  append([]string(nil), children[b]...),
			Depth:     depth[b],
		}
		if p := parents[b]; p != "" {
			parentHead := refs[p].Commit
			node.AheadOfParent = stackAheadCount(ctx, r, ref.Commit, stackAncestorSet(ctx, r, parentHead, 1024), 500)
			if isAnc, aerr := manifest.IsAncestorSealed(ctx, r.Content, parentHead, ref.Commit, r.Cipher); aerr == nil {
				node.NeedsSync = !isAnc
			}
		}
		out = append(out, node)
	}
	return out, nil
}

// StackSyncOptions configures a bottom-up local stack sync.
type StackSyncOptions struct {
	// Branch optionally restricts syncing to the ancestor-to-descendant chain
	// containing this branch.
	Branch string
}

// StackSyncConflictError reports genuine file conflicts discovered during a
// stack sync. The affected branch and its descendants are left untouched.
type StackSyncConflictError struct {
	Branch string
	Parent string
	Paths  []string
}

func (e *StackSyncConflictError) Error() string {
	return fmt.Sprintf("stack sync conflict on %q (from %q): %s", e.Branch, e.Parent, strings.Join(e.Paths, ", "))
}

// StackSyncDirtyError reports a dirty working tree on a branch that needs sync.
type StackSyncDirtyError struct {
	Branch string
	Dir    string
}

func (e *StackSyncDirtyError) Error() string {
	return fmt.Sprintf("stack sync: branch %q has uncommitted changes in %s; commit or discard them first", e.Branch, e.Dir)
}

// StackSyncedBranch summarizes one branch merged forward by StackSync.
type StackSyncedBranch struct {
	Branch       string `json:"branch"`
	Parent       string `json:"parent,omitempty"`
	From         string `json:"from,omitempty"`
	To           string `json:"to,omitempty"`
	ParentCommit string `json:"parent_commit,omitempty"`
	Message      string `json:"message,omitempty"`
}

// StackSyncResult summarizes what StackSync did.
type StackSyncResult struct {
	Synced   []StackSyncedBranch `json:"synced"`
	UpToDate []string            `json:"up_to_date,omitempty"`
	Conflict *StackSyncConflictError
}

// StackSync merges parent branch updates forward into stacked branches
// bottom-up using append-only 2-parent merge commits. Existing commits are
// never mutated and no force-push is ever required.
func (r *Repo) StackSync(ctx context.Context, opts StackSyncOptions) (*StackSyncResult, error) {
	if err := r.ensureNoPendingMerge("stack sync"); err != nil {
		return nil, err
	}
	refs, err := manifest.ListBranches(ctx, r.Local)
	if err != nil {
		return nil, err
	}
	sf, err := loadStackFile(r.RepoRoot)
	if err != nil {
		return nil, err
	}
	parents := map[string]string{}
	for b, p := range sf.Parents {
		if _, ok := refs[b]; !ok {
			continue
		}
		if _, ok := refs[p]; !ok || p == b {
			continue
		}
		parents[b] = p
	}

	targets := map[string]bool{}
	if strings.TrimSpace(opts.Branch) != "" {
		target := strings.TrimSpace(opts.Branch)
		if _, ok := refs[target]; !ok {
			return nil, fmt.Errorf("repo: branch %q not found locally", target)
		}
		// Ancestors of target up to the root.
		for cur, steps := target, 0; cur != "" && steps < 1024; steps++ {
			targets[cur] = true
			cur = parents[cur]
		}
		// All descendants of target.
		children := map[string][]string{}
		for b, p := range parents {
			children[p] = append(children[p], b)
		}
		queue := []string{target}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, ch := range children[cur] {
				if targets[ch] {
					continue
				}
				targets[ch] = true
				queue = append(queue, ch)
			}
		}
	} else {
		for b := range parents {
			targets[b] = true
		}
	}

	order := stackTopoOrder(refs, parents)
	res := &StackSyncResult{}
	for _, branch := range order {
		if !targets[branch] {
			continue
		}
		parent := parents[branch]
		if parent == "" {
			continue
		}
		if err := r.ensureBranchNotMerging(branch, "stack sync"); err != nil {
			return res, err
		}
		if err := r.ensureBranchNotMerging(parent, "stack sync"); err != nil {
			return res, err
		}
		parentRef, _, err := manifest.ReadRef(ctx, r.Local, parent)
		if err != nil {
			continue
		}
		childRef, _, err := manifest.ReadRef(ctx, r.Local, branch)
		if err != nil {
			continue
		}
		childHead := childRef.Commit
		parentHead := parentRef.Commit
		if childHead == parentHead {
			res.UpToDate = append(res.UpToDate, branch)
			continue
		}
		isAnc, aerr := manifest.IsAncestorSealed(ctx, r.Content, parentHead, childHead, r.Cipher)
		if aerr != nil {
			return res, aerr
		}
		if isAnc {
			res.UpToDate = append(res.UpToDate, branch)
			continue
		}

		// Refuse to touch a dirty checked-out branch.
		checkouts, derr := r.stackCheckoutsForBranch(ctx, branch)
		if derr != nil {
			return res, derr
		}
		checkDirty := func() error {
			defer func() {
				for _, co := range checkouts {
					co.close()
				}
			}()
			for _, co := range checkouts {
				dirty, dirtyErr := co.dirty(ctx)
				if dirtyErr != nil {
					return dirtyErr
				}
				if dirty {
					return &StackSyncDirtyError{Branch: branch, Dir: co.dir}
				}
			}
			return nil
		}
		if derr := checkDirty(); derr != nil {
			return res, derr
		}

		newCommit, conflicts, mergeErr := r.stackMergeForward(ctx, branch, childHead, parent, parentHead)
		if mergeErr != nil {
			return res, mergeErr
		}
		if len(conflicts) > 0 {
			sort.Strings(conflicts)
			cerr := &StackSyncConflictError{Branch: branch, Parent: parent, Paths: conflicts}
			res.Conflict = cerr
			return res, cerr
		}

		// CAS-move the local branch ref from childHead to the merge commit.
		curRef, etag, rerr := manifest.ReadRef(ctx, r.Local, branch)
		if rerr != nil {
			return res, rerr
		}
		if curRef.Commit != childHead {
			return res, fmt.Errorf("repo: branch %q changed concurrently; retry `furl stack sync`", branch)
		}
		newRef := manifest.Ref{Commit: newCommit, UpdatedAt: time.Now().UTC(), UpdatedBy: r.Config().AuthorDisplay()}
		if commit, serr := manifest.ReadCommitSealed(ctx, r.Content, newCommit, r.Cipher); serr == nil {
			newRef = manifest.RefForCommit(newCommit, commit, newRef.UpdatedAt, newRef.UpdatedBy)
		}
		if ferr := r.FlushHistory(ctx); ferr != nil {
			return nil, ferr
		}
		if _, werr := manifest.WriteRef(ctx, r.Local, branch, newRef, etag); werr != nil {
			return res, fmt.Errorf("repo: update branch %q: %w", branch, werr)
		}

		// Refresh every checkout of the branch so it stays clean against the
		// new merge commit.
		if uerr := r.stackRefreshCheckouts(ctx, branch, newCommit); uerr != nil {
			return res, uerr
		}

		res.Synced = append(res.Synced, StackSyncedBranch{
			Branch:       branch,
			Parent:       parent,
			From:         childHead,
			To:           newCommit,
			ParentCommit: parentHead,
			Message:      fmt.Sprintf("Merge branch '%s' into %s (sync)", parent, branch),
		})
	}
	return res, nil
}

type stackCheckout struct {
	dir    string
	sub    *Repo
	isSelf bool
}

func (c stackCheckout) dirty(ctx context.Context) (bool, error) {
	return c.sub.isDirty(ctx)
}

func (c stackCheckout) close() {
	if !c.isSelf && c.sub != nil {
		_ = c.sub.Close()
	}
}

func (r *Repo) stackCheckoutsForBranch(ctx context.Context, branch string) ([]stackCheckout, error) {
	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return nil, err
	}
	var out []stackCheckout
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Branch != branch {
			continue
		}
		if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr != nil {
			continue
		}
		if samePath(row.DirPath, r.Dir) {
			if !seen[r.Dir] {
				seen[r.Dir] = true
				out = append(out, stackCheckout{dir: r.Dir, sub: r, isSelf: true})
			}
			continue
		}
		abs, _ := filepath.Abs(row.DirPath)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		co, loadErr := workspace.LoadCheckoutFile(row.DirPath)
		if loadErr != nil {
			continue
		}
		sub, openErr := openRepo(co.RepoRoot, row.DirPath, *co)
		if openErr != nil {
			continue
		}
		out = append(out, stackCheckout{dir: row.DirPath, sub: sub})
	}
	if r.Info.Branch == branch && len(out) == 0 {
		out = append(out, stackCheckout{dir: r.Dir, sub: r, isSelf: true})
	}
	return out, nil
}

func (r *Repo) stackRefreshCheckouts(ctx context.Context, branch, newCommit string) error {
	rows, err := r.DB.ListCheckouts()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Branch != branch {
			continue
		}
		if _, statErr := os.Stat(workspace.CheckoutPath(row.DirPath)); statErr != nil {
			continue
		}
		abs, _ := filepath.Abs(row.DirPath)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		if samePath(row.DirPath, r.Dir) {
			if err := r.applyCommit(ctx, newCommit, r.Info.View, ""); err != nil {
				return err
			}
			r.Info.Head = newCommit
			if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
				return err
			}
			if err := r.register(); err != nil {
				return err
			}
			continue
		}
		co, loadErr := workspace.LoadCheckoutFile(row.DirPath)
		if loadErr != nil {
			continue
		}
		sub, openErr := openRepo(co.RepoRoot, row.DirPath, *co)
		if openErr != nil {
			continue
		}
		if err := sub.applyCommit(ctx, newCommit, sub.Info.View, ""); err != nil {
			_ = sub.Close()
			return err
		}
		sub.Info.Head = newCommit
		if err := workspace.SaveCheckout(sub.Dir, sub.Info); err != nil {
			_ = sub.Close()
			return err
		}
		if err := sub.register(); err != nil {
			_ = sub.Close()
			return err
		}
		_ = sub.Close()
	}
	if abs, _ := filepath.Abs(r.Dir); r.Info.Branch == branch && !seen[abs] {
		if err := r.applyCommit(ctx, newCommit, r.Info.View, ""); err != nil {
			return err
		}
		r.Info.Head = newCommit
		return workspace.SaveCheckout(r.Dir, r.Info)
	}
	return nil
}

func stackPathCollisions(byPath map[string]manifest.Entry) []string {
	var collisions []string
	for p := range byPath {
		for idx := strings.IndexByte(p, '/'); idx >= 0; {
			anc := p[:idx]
			if _, ok := byPath[anc]; ok {
				collisions = append(collisions, anc, p)
				break
			}
			next := strings.IndexByte(p[idx+1:], '/')
			if next < 0 {
				break
			}
			idx = idx + 1 + next
		}
	}
	if len(collisions) == 0 {
		return nil
	}
	sort.Strings(collisions)
	return collisions
}

// stackMergeForward builds a 2-parent merge commit merging parentHead into
// childHead without mutating existing commits. Returns conflict paths when
// both sides changed the same path differently.
func (r *Repo) stackMergeForward(ctx context.Context, branch, childHead, parent, parentHead string) (string, []string, error) {
	lcaHash, err := manifest.FindLCASealed(ctx, r.Content, childHead, parentHead, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	if lcaHash == "" {
		return "", nil, fmt.Errorf("repo: branches %q and %q do not share a common ancestor", branch, parent)
	}
	lcaCommit, err := manifest.ReadCommitSealed(ctx, r.Content, lcaHash, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	childCommit, err := manifest.ReadCommitSealed(ctx, r.Content, childHead, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	parentCommit, err := manifest.ReadCommitSealed(ctx, r.Content, parentHead, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	lcaM, err := manifest.LoadSealed(ctx, r.Content, lcaCommit.Manifest, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	childM, err := manifest.LoadSealed(ctx, r.Content, childCommit.Manifest, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	parentM, err := manifest.LoadSealed(ctx, r.Content, parentCommit.Manifest, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	childChanges, err := manifest.DiffManifestsSealed(ctx, r.Content, lcaM, childM, lcaCommit.Manifest, childCommit.Manifest, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	parentChanges, err := manifest.DiffManifestsSealed(ctx, r.Content, lcaM, parentM, lcaCommit.Manifest, parentCommit.Manifest, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	childByPath := make(map[string]manifest.FileChange, len(childChanges))
	for _, ch := range childChanges {
		childByPath[ch.Path] = ch
	}
	var conflicts []string
	for _, pc := range parentChanges {
		if cc, both := childByPath[pc.Path]; both && !sameFinalEntry(cc.New, pc.New) {
			conflicts = append(conflicts, pc.Path)
		}
	}

	childEntries, err := manifest.EntriesSealed(ctx, r.Content, childM, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	byPath := make(map[string]manifest.Entry, len(childEntries))
	for _, e := range childEntries {
		byPath[e.Path] = e
	}
	for _, pc := range parentChanges {
		if pc.Kind == manifest.ChangeDeleted || pc.New == nil {
			delete(byPath, pc.Path)
		} else {
			byPath[pc.Path] = *pc.New
		}
	}
	if collisions := stackPathCollisions(byPath); len(collisions) > 0 {
		conflicts = append(conflicts, collisions...)
	}
	if len(conflicts) > 0 {
		return "", conflicts, nil
	}

	mergedEntries := make([]manifest.Entry, 0, len(byPath))
	for _, e := range byPath {
		mergedEntries = append(mergedEntries, e)
	}
	built, err := manifest.BuildWithCipher(mergedEntries, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	// Write file-content records for content introduced by the merge, skipping
	// hashes already present in the child entries (the parent side's changed
	// files are incoming content and may not have a local record yet).
	skipFileContent := fileContentSkipFromEntries(childEntries)
	if err := manifest.WriteFileContentsSealed(ctx, r.Content, mergedEntries, skipFileContent, r.Cipher); err != nil {
		return "", nil, err
	}
	manifestHash, err := manifest.PersistAllSealed(ctx, r.Content, built, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	if err := writeManifestAccelerators(ctx, r.Content, built, mergedEntries, r.Cipher, r.batchedLookupChunk); err != nil {
		return "", nil, err
	}
	cfg := r.Config()
	msg := fmt.Sprintf("Merge branch '%s' into %s (sync)", parent, branch)
	commit := manifest.Commit{
		Version:     1,
		Parents:     []string{childHead, parentHead},
		Manifest:    manifestHash,
		CreatedAt:   time.Now().UTC(),
		Author:      cfg.AuthorDisplay(),
		AuthorName:  cfg.UserName,
		AuthorEmail: cfg.UserEmail,
		Message:     msg,
		Meta:        childCommit.Meta,
	}
	shouldSign := r.Cfg.RequireSigned || cfg.CommitSign
	if shouldSign {
		keySpec := cfg.SigningKey
		if err := commit.Sign(keySpec); err != nil {
			return "", nil, fmt.Errorf("repo: sign sync commit: %w", err)
		}
	}
	commitHash, err := manifest.WriteCommitSealed(ctx, r.Content, commit, r.Cipher)
	if err != nil {
		return "", nil, err
	}
	if err := r.FlushHistory(ctx); err != nil {
		return "", nil, err
	}
	return commitHash, nil, nil
}
