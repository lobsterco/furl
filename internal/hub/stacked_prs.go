package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

// PRStackNode is one pull request in a stacked-PR chain or tree.
type PRStackNode struct {
	Number                int    `json:"number"`
	Title                 string `json:"title"`
	HeadBranch            string `json:"head_branch"`
	BaseBranch            string `json:"base_branch"`
	State                 string `json:"state"`
	IsCurrent             bool   `json:"is_current,omitempty"`
	Depth                 int    `json:"depth"`
	ParentNumber          int    `json:"parent_number,omitempty"`
	TreePrefix            string `json:"-"`
	CIState               string `json:"ci_state,omitempty"`
	ApprovedCount         int    `json:"approved_count,omitempty"`
	ChangesRequestedCount int    `json:"changes_requested_count,omitempty"`
}

// PRStackBranch is a recursive tree node used to render horizontal-first
// linear chains that fork downward only where a PR has 2+ children.
type PRStackBranch struct {
	Node     PRStackNode      `json:"node"`
	Children []*PRStackBranch `json:"children,omitempty"`
}

// PRStackView describes the stack (linear chain or fan-out tree) a PR belongs to.
type PRStackView struct {
	RootBranch string         `json:"root_branch"`
	IsTree     bool           `json:"is_tree,omitempty"`
	Root       *PRStackBranch `json:"root,omitempty"`
	Nodes      []PRStackNode  `json:"nodes"`
	ParentPR   *PRStackNode   `json:"parent_pr,omitempty"`
	ChildPRs   []PRStackNode  `json:"child_prs,omitempty"`
}

func stackMoreRecentMerged(a, b db.PullRequest) bool {
	at, bt := a.MergedAt, b.MergedAt
	switch {
	case at != nil && bt == nil:
		return true
	case at == nil && bt != nil:
		return false
	case at != nil && bt != nil && !at.Equal(*bt):
		return at.After(*bt)
	}
	return a.Number > b.Number
}

// buildPRStack walks ancestors (parent.HeadBranch == cur.BaseBranch, preferring
// an open PR and falling back to the most recently merged PR on that branch)
// and open descendants (child.BaseBranch == cur.HeadBranch) with strict cycle
// protection. Returns nil for standalone PRs (fewer than 2 nodes).
func buildPRStack(allPRs []db.PullRequest, current *db.PullRequest) *PRStackView {
	if current == nil {
		return nil
	}
	// Ensure current is present in the candidate list even if omitted/capped.
	prs := allPRs
	foundCurrent := false
	for _, p := range allPRs {
		if p.Number == current.Number {
			foundCurrent = true
			break
		}
	}
	if !foundCurrent {
		prs = append(append([]db.PullRequest{}, allPRs...), *current)
	}

	findParent := func(baseBranch string, exclude map[int]bool) (db.PullRequest, bool) {
		var openBest *db.PullRequest
		var mergedBest *db.PullRequest
		for i := range prs {
			p := prs[i]
			if p.HeadBranch != baseBranch || exclude[p.Number] {
				continue
			}
			switch p.State {
			case "open":
				if openBest == nil || p.Number < openBest.Number {
					cp := p
					openBest = &cp
				}
			case "merged":
				if mergedBest == nil || stackMoreRecentMerged(p, *mergedBest) {
					cp := p
					mergedBest = &cp
				}
			}
		}
		if openBest != nil {
			return *openBest, true
		}
		if mergedBest != nil {
			return *mergedBest, true
		}
		return db.PullRequest{}, false
	}

	visitedPR := map[int]bool{current.Number: true}
	visitedBranch := map[string]bool{current.HeadBranch: true}
	var ancestors []db.PullRequest
	cur := *current
	for i := 0; i < 64; i++ {
		if cur.BaseBranch == "" || visitedBranch[cur.BaseBranch] {
			break
		}
		parent, ok := findParent(cur.BaseBranch, visitedPR)
		if !ok {
			break
		}
		if visitedPR[parent.Number] || (parent.HeadBranch != "" && visitedBranch[parent.HeadBranch]) {
			break
		}
		ancestors = append([]db.PullRequest{parent}, ancestors...)
		visitedPR[parent.Number] = true
		if parent.HeadBranch != "" {
			visitedBranch[parent.HeadBranch] = true
		}
		cur = parent
	}

	// Keep the direct ancestor chain from root -> current so even merged/closed
	// PRs along the active path stay included when walking from the root PR down.
	activePath := make([]db.PullRequest, 0, len(ancestors)+1)
	activePath = append(activePath, ancestors...)
	activePath = append(activePath, *current)
	activePathPR := make(map[int]bool, len(activePath))
	for _, p := range activePath {
		activePathPR[p.Number] = true
	}

	rootPR := activePath[0]
	treeVisitedPR := map[int]bool{rootPR.Number: true}

	collectChildren := func(parent db.PullRequest, pathBranches map[string]bool) []db.PullRequest {
		var out []db.PullRequest
		for _, p := range prs {
			if treeVisitedPR[p.Number] {
				continue
			}
			// Always include open children plus any merged/closed node on the
			// currently-viewed ancestor chain.
			if p.State != "open" && !activePathPR[p.Number] {
				continue
			}
			if p.HeadBranch == p.BaseBranch || p.BaseBranch != parent.HeadBranch {
				continue
			}
			if p.HeadBranch != "" && pathBranches[p.HeadBranch] {
				continue
			}
			out = append(out, p)
		}
		sort.Slice(out, func(i, j int) bool {
			// When duplicate head branches share the same parent, prioritize
			// the node on the active ancestor->current path so current is never
			// shadowed by a sibling sharing the same head branch.
			ai, aj := activePathPR[out[i].Number], activePathPR[out[j].Number]
			if ai != aj {
				return ai
			}
			return out[i].Number < out[j].Number
		})
		// Deduplicate duplicate head branches under the same parent (keeping
		// active-path first, then lowest PR number) while restoring Number order.
		seenHead := map[string]bool{}
		dedup := make([]db.PullRequest, 0, len(out))
		for _, ch := range out {
			if ch.HeadBranch != "" && seenHead[ch.HeadBranch] {
				continue
			}
			if ch.HeadBranch != "" {
				seenHead[ch.HeadBranch] = true
			}
			dedup = append(dedup, ch)
		}
		sort.Slice(dedup, func(i, j int) bool { return dedup[i].Number < dedup[j].Number })
		return dedup
	}

	toNode := func(p db.PullRequest, depth, parentNum int, prefix string) PRStackNode {
		return PRStackNode{
			Number:       p.Number,
			Title:        p.Title,
			HeadBranch:   p.HeadBranch,
			BaseBranch:   p.BaseBranch,
			State:        p.State,
			IsCurrent:    p.Number == current.Number,
			Depth:        depth,
			ParentNumber: parentNum,
			TreePrefix:   prefix,
		}
	}

	nodes := make([]PRStackNode, 0, len(activePath)+2)
	parentOf := map[int]int{}
	isTree := false

	var walkTree func(p db.PullRequest, depth, parentNum int, ancestorPrefix string, isLast bool, pathBranches map[string]bool) *PRStackBranch
	walkTree = func(p db.PullRequest, depth, parentNum int, ancestorPrefix string, isLast bool, pathBranches map[string]bool) *PRStackBranch {
		connector := "├─ "
		if isLast {
			connector = "└─ "
		}
		node := toNode(p, depth, parentNum, ancestorPrefix+connector)
		nodes = append(nodes, node)
		branch := &PRStackBranch{Node: node}

		children := collectChildren(p, pathBranches)
		accepted := make([]db.PullRequest, 0, len(children))
		for _, ch := range children {
			if treeVisitedPR[ch.Number] {
				continue
			}
			treeVisitedPR[ch.Number] = true
			parentOf[ch.Number] = p.Number
			accepted = append(accepted, ch)
		}
		if len(accepted) > 1 {
			isTree = true
		}
		childIndent := ancestorPrefix + "│  "
		if isLast {
			childIndent = ancestorPrefix + "   "
		}
		for i, ch := range accepted {
			nextPath := make(map[string]bool, len(pathBranches)+1)
			for k, v := range pathBranches {
				nextPath[k] = v
			}
			if ch.HeadBranch != "" {
				nextPath[ch.HeadBranch] = true
			}
			branch.Children = append(branch.Children, walkTree(ch, depth+1, p.Number, childIndent, i == len(accepted)-1, nextPath))
		}
		return branch
	}
	rootBranches := map[string]bool{}
	if rootPR.HeadBranch != "" {
		rootBranches[rootPR.HeadBranch] = true
	}
	rootTree := walkTree(rootPR, 0, 0, "", true, rootBranches)

	if len(nodes) < 2 {
		return nil
	}

	view := &PRStackView{
		RootBranch: rootPR.BaseBranch,
		IsTree:     isTree,
		Root:       rootTree,
		Nodes:      nodes,
	}
	if len(ancestors) > 0 {
		parentNum := ancestors[len(ancestors)-1].Number
		for i := range nodes {
			if nodes[i].Number == parentNum {
				cp := nodes[i]
				view.ParentPR = &cp
				break
			}
		}
	}
	for i := range nodes {
		if parentOf[nodes[i].Number] == current.Number {
			view.ChildPRs = append(view.ChildPRs, nodes[i])
		}
	}
	return view
}

// stackParentByPRNumber maps each open PR that targets another open PR's head
// branch to that parent PR number (for the compact `stacked on #N` badge).
func stackParentByPRNumber(openPRs []db.PullRequest) map[int]int {
	openByHead := map[string]db.PullRequest{}
	for _, p := range openPRs {
		if p.State != "open" {
			continue
		}
		if cur, ok := openByHead[p.HeadBranch]; !ok || p.Number < cur.Number {
			openByHead[p.HeadBranch] = p
		}
	}
	out := map[int]int{}
	for _, p := range openPRs {
		if p.State != "open" || p.BaseBranch == "" {
			continue
		}
		parent, ok := openByHead[p.BaseBranch]
		if !ok || parent.Number == p.Number || parent.HeadBranch == p.HeadBranch {
			continue
		}
		out[p.Number] = parent.Number
	}
	return out
}

func summarizeCIStatuses(statuses []db.CommitStatus) string {
	if len(statuses) == 0 {
		return ""
	}
	state := "success"
	for _, s := range statuses {
		switch s.State {
		case "failure", "error":
			return "failure"
		case "pending":
			state = "pending"
		}
	}
	return state
}

// populateStackMetrics hydrates CI and review counts on each stack node.
func (s *Server) populateStackMetrics(ctx context.Context, rp *db.Repo, prs []db.PullRequest, current *db.PullRequest, view *PRStackView) {
	if view == nil || s == nil || s.db == nil {
		return
	}
	byNum := map[int]db.PullRequest{}
	for _, p := range prs {
		byNum[p.Number] = p
	}
	if current != nil {
		byNum[current.Number] = *current
	}
	var (
		repoStore    store.Store
		liveBranches map[string]manifest.Ref
	)
	if rp != nil {
		if st, serr := s.repoStoreFor(ctx, rp); serr == nil {
			repoStore = st
			if meta, merr := s.getRepoMeta(ctx, st, rp); merr == nil {
				liveBranches = meta.Branches
			}
		}
	}
	headSnapshot := func(p db.PullRequest) string {
		if p.State != "open" {
			return p.HeadSnapshot
		}
		if ref, ok := liveBranches[p.HeadBranch]; ok && ref.Snapshot != "" {
			return ref.Snapshot
		}
		if repoStore != nil && p.HeadBranch != "" {
			if ref, _, rerr := manifest.ReadRef(ctx, repoStore, p.HeadBranch); rerr == nil && ref.Snapshot != "" {
				return ref.Snapshot
			}
		}
		return p.HeadSnapshot
	}
	metrics := map[int]PRStackNode{}
	for i := range view.Nodes {
		p, ok := byNum[view.Nodes[i].Number]
		if !ok {
			continue
		}
		if statuses, err := s.db.ListCommitStatuses(ctx, rp.ID, headSnapshot(p)); err == nil {
			view.Nodes[i].CIState = summarizeCIStatuses(statuses)
		}
		if reviews, err := s.db.ListBindingPRReviews(ctx, rp.ID, p.ID); err == nil {
			sum := summarizePRReviews(reviews)
			view.Nodes[i].ApprovedCount = sum.ApprovedCount
			view.Nodes[i].ChangesRequestedCount = sum.ChangesRequestedCount
		}
		metrics[view.Nodes[i].Number] = view.Nodes[i]
	}
	if view.ParentPR != nil {
		if m, ok := metrics[view.ParentPR.Number]; ok {
			cp := m
			view.ParentPR = &cp
		}
	}
	for i := range view.ChildPRs {
		if m, ok := metrics[view.ChildPRs[i].Number]; ok {
			view.ChildPRs[i] = m
		}
	}
	if view.Root != nil {
		var syncBranch func(b *PRStackBranch)
		syncBranch = func(b *PRStackBranch) {
			if b == nil {
				return
			}
			if m, ok := metrics[b.Node.Number]; ok {
				b.Node = m
			}
			for _, ch := range b.Children {
				syncBranch(ch)
			}
		}
		syncBranch(view.Root)
	}
}

// retargetStackedChildPRs moves open child PRs that targeted mergedPR's head
// branch onto mergedPR's base branch, adds a timeline comment, and clears the
// compare cache so the retargeted PR diffs against the new base immediately.
func (s *Server) retargetStackedChildPRs(ctx context.Context, rp *db.Repo, mergedPR *db.PullRequest, actor *db.User, mergedSnap string) {
	if s == nil || s.db == nil || rp == nil || mergedPR == nil {
		return
	}
	children, err := s.db.RetargetOpenChildPullRequests(ctx, rp.ID, mergedPR.HeadBranch, mergedPR.BaseBranch, mergedSnap)
	if err != nil || len(children) == 0 {
		return
	}
	actorID := ""
	if actor != nil {
		actorID = actor.ID
	}
	for _, child := range children {
		body := fmt.Sprintf("Automatically retargeted base branch from `%s` to `%s` after PR #%d merged.", mergedPR.HeadBranch, mergedPR.BaseBranch, mergedPR.Number)
		_, _ = s.db.CreatePRComment(ctx, child.ID, actorID, body)
	}
	if s.compareCache != nil {
		s.compareCache.Clear()
	}
}

// handleRepoPullBase updates an open PR's base branch from the web UI.
func (s *Server) handleRepoPullBase(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	if u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	prURL := fmt.Sprintf("/%s/%s/pull/%d", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)
	if !roleAtLeast(role, "write") && (pr.AuthorID == "" || pr.AuthorID != u.ID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if pr.State != "open" {
		http.Redirect(w, r, prURL+"?err=Pull+request+is+not+open", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPRFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "request body too large or invalid form", http.StatusBadRequest)
		return
	}
	newBase := strings.TrimSpace(r.FormValue("base_branch"))
	if err := store.ValidateRefName(newBase); err != nil {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Invalid base branch."), http.StatusSeeOther)
		return
	}
	if newBase == pr.HeadBranch {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Base branch cannot equal head branch."), http.StatusSeeOther)
		return
	}
	if newBase == pr.BaseBranch {
		http.Redirect(w, r, prURL+"?msg=Base+branch+updated", http.StatusSeeOther)
		return
	}
	st, serr := s.repoStoreFor(r.Context(), rp)
	if serr != nil {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Could not access repository storage."), http.StatusSeeOther)
		return
	}
	baseRef, _, rerr := manifest.ReadRef(r.Context(), st, newBase)
	if rerr != nil {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape(fmt.Sprintf("Base branch %q does not exist.", newBase)), http.StatusSeeOther)
		return
	}
	if err := s.db.UpdatePullRequestBaseBranch(r.Context(), pr.ID, newBase, baseRef.Snapshot); err != nil {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Could not update base branch."), http.StatusSeeOther)
		return
	}
	_, _ = s.db.CreatePRComment(r.Context(), pr.ID, u.ID, fmt.Sprintf("Changed base branch from `%s` to `%s`.", pr.BaseBranch, newBase))
	if s.compareCache != nil {
		s.compareCache.Clear()
	}
	http.Redirect(w, r, prURL+"?msg=Base+branch+updated", http.StatusSeeOther)
}

// handleAPIPatchPull updates title, body, and/or base_branch on a PR.
func (s *Server) handleAPIPatchPull(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
		return
	}
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if allowed, _, reason := tokenAllowsRepoAction(apiTokenFromContext(r.Context()), rp, "write"); !allowed {
		writeJSONError(w, http.StatusForbidden, reason)
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	pr, err := s.db.GetPullRequestByNumber(r.Context(), rp.ID, num)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "pull request not found")
		return
	}
	if !roleAtLeast(role, "write") && (pr.AuthorID == "" || pr.AuthorID != u.ID) {
		writeJSONError(w, http.StatusForbidden, "insufficient permissions to edit this pull request")
		return
	}
	var body struct {
		Title      *string `json:"title"`
		Body       *string `json:"body"`
		BaseBranch *string `json:"base_branch"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	newTitle := pr.Title
	if body.Title != nil {
		newTitle = strings.TrimSpace(*body.Title)
	}
	newBody := pr.Body
	if body.Body != nil {
		newBody = strings.TrimSpace(*body.Body)
	}
	updateMeta := body.Title != nil || body.Body != nil
	if updateMeta && newTitle == "" {
		writeJSONError(w, http.StatusBadRequest, "title cannot be empty")
		return
	}

	var (
		baseChanged bool
		newBase     string
		newBaseSnap string
	)
	if body.BaseBranch != nil {
		newBase = strings.TrimSpace(*body.BaseBranch)
		if err := store.ValidateRefName(newBase); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid base_branch")
			return
		}
		if newBase == pr.HeadBranch {
			writeJSONError(w, http.StatusBadRequest, "base_branch cannot equal head_branch")
			return
		}
		if pr.State != "open" {
			writeJSONError(w, http.StatusConflict, "pull request is not open")
			return
		}
		if newBase != pr.BaseBranch {
			st, serr := s.repoStoreFor(r.Context(), rp)
			if serr != nil {
				writeJSONError(w, http.StatusInternalServerError, serr.Error())
				return
			}
			baseRef, _, rerr := manifest.ReadRef(r.Context(), st, newBase)
			if rerr != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("base branch %q not found", newBase))
				return
			}
			newBaseSnap = baseRef.Snapshot
			baseChanged = true
		}
	}

	// Validation passed for every supplied field; apply DB writes now.
	if updateMeta {
		if err := s.db.UpdatePullRequest(r.Context(), pr.ID, newTitle, newBody); err != nil {
			writeJSONError(w, http.StatusBadRequest, "could not update pull request")
			return
		}
		pr.Title = newTitle
		pr.Body = newBody
	}
	if baseChanged {
		oldBase := pr.BaseBranch
		if err := s.db.UpdatePullRequestBaseBranch(r.Context(), pr.ID, newBase, newBaseSnap); err != nil {
			writeJSONError(w, http.StatusConflict, "could not update base branch")
			return
		}
		pr.BaseBranch = newBase
		pr.BaseSnapshot = newBaseSnap
		_, _ = s.db.CreatePRComment(r.Context(), pr.ID, u.ID, fmt.Sprintf("Changed base branch from `%s` to `%s`.", oldBase, newBase))
		if s.compareCache != nil {
			s.compareCache.Clear()
		}
	}

	allPRs, _ := s.db.ListPullRequests(r.Context(), rp.ID, "all")
	stack := buildPRStack(allPRs, pr)
	s.populateStackMetrics(r.Context(), rp, allPRs, pr, stack)
	writeJSON(w, http.StatusOK, struct {
		*db.PullRequest
		Stack *PRStackView `json:"stack,omitempty"`
		URL   string       `json:"url"`
	}{
		PullRequest: pr,
		Stack:       stack,
		URL:         fmt.Sprintf("%s/%s/%s/pull/%d", s.baseURL(r), rp.OwnerHandle, rp.Name, pr.Number),
	})
}
