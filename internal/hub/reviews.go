package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/lobsterco/furl/internal/hub/db"
)

// PRReviewSummary is the latest-per-reviewer verdict tally for a pull request.
type PRReviewSummary struct {
	ApprovedCount         int `json:"approved_count"`
	ChangesRequestedCount int `json:"changes_requested_count"`
}

// summarizePRReviews computes each reviewer's latest non-commented verdict.
// Reviews from deleted reviewers (empty reviewer ID) do not count.
func summarizePRReviews(reviews []db.PRReview) PRReviewSummary {
	ordered := make([]db.PRReview, len(reviews))
	copy(ordered, reviews)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
			return ordered[i].ID < ordered[j].ID
		}
		return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
	})
	latest := make(map[string]string)
	for _, rev := range ordered {
		if rev.ReviewerID == "" {
			continue
		}
		if rev.State == "approved" || rev.State == "changes_requested" {
			latest[rev.ReviewerID] = rev.State
		}
	}
	var summary PRReviewSummary
	for _, state := range latest {
		switch state {
		case "approved":
			summary.ApprovedCount++
		case "changes_requested":
			summary.ChangesRequestedCount++
		}
	}
	return summary
}

// ruleRequiresPR reports whether a branch rule permits direct pushes. A rule
// with required_approvals > 0 or require_ci implicitly requires a pull request
// so direct pushes can never bypass approval or CI gating.
func ruleRequiresPR(rule db.BranchRule) bool {
	return rule.RequirePR || rule.RequiredApprovals > 0 || rule.RequireCI
}

func requiredApprovalsForBranch(rules []db.BranchRule, branch string) int {
	maxApprovals := 0
	for _, rule := range rules {
		if matchBranchPattern(rule.Pattern, branch) && rule.RequiredApprovals > maxApprovals {
			maxApprovals = rule.RequiredApprovals
		}
	}
	return maxApprovals
}

func requireCIForBranch(rules []db.BranchRule, branch string) bool {
	for _, rule := range rules {
		if matchBranchPattern(rule.Pattern, branch) && rule.RequireCI {
			return true
		}
	}
	return false
}

// CIGateResult is the outcome of evaluating all RequireCI branch rules that
// match a PR's base branch against the head snapshot's commit statuses.
type CIGateResult struct {
	Required         bool
	Passing          bool
	State            string // "success", "pending", "failing", "missing"
	Reason           string
	MissingChecks    []string
	RequiredContexts map[string]bool
	OptionalContexts map[string]bool
}

// ciGateError is returned when a PR's base branch requires passing CI checks
// and the head snapshot's aggregate status is not success.
type ciGateError struct {
	Branch string
	State  string
	Reason string
}

func (e *ciGateError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	return fmt.Sprintf("base branch %q requires passing CI checks (CI status: %s)", e.Branch, e.State)
}

// normalizeRequiredChecks cleans raw required-check patterns from form input:
// trims whitespace, splits comma/newline-delimited tokens, drops empties and a
// bare "!", de-duplicates case-sensitively preserving order, and caps the list
// at 100 entries of at most 200 bytes each.
func normalizeRequiredChecks(raw []string) []string {
	out := []string{}
	seen := make(map[string]bool)
	for _, entry := range raw {
		tokens := strings.FieldsFunc(entry, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r'
		})
		for _, token := range tokens {
			tok := strings.TrimSpace(token)
			if tok == "" || tok == "!" {
				continue
			}
			if strings.HasPrefix(tok, "!") {
				rest := strings.TrimSpace(strings.TrimPrefix(tok, "!"))
				if rest == "" {
					continue
				}
				tok = "!" + rest
			}
			if len(tok) > 200 {
				tok = strings.TrimSpace(truncateUTF8(tok, 200))
			}
			if tok == "" || tok == "!" {
				continue
			}
			if seen[tok] {
				continue
			}
			seen[tok] = true
			out = append(out, tok)
			if len(out) >= 100 {
				return out
			}
		}
	}
	return out
}

// matchCheckWildcard reports whether s matches pattern, where "*" matches any
// sequence of characters (including "/"). Exact match is used when pattern has
// no wildcard. Never uses path.Match, so patterns like "ci/*" match slashes.
func matchCheckWildcard(pattern, s string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == s
	}
	p, si := 0, 0
	star := -1
	match := 0
	for si < len(s) {
		switch {
		case p < len(pattern) && pattern[p] == s[si]:
			p++
			si++
		case p < len(pattern) && pattern[p] == '*':
			star = p
			p++
			match = si
		case star != -1:
			p = star + 1
			match++
			si = match
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// countMatchingCheckContexts counts how many known repo status contexts match
// pattern after stripping a leading "!" negation marker.
func countMatchingCheckContexts(pattern string, known []string) int {
	p := strings.TrimSpace(pattern)
	p = strings.TrimPrefix(p, "!")
	p = strings.TrimSpace(p)
	if p == "" {
		return 0
	}
	count := 0
	for _, ctx := range known {
		if matchCheckWildcard(p, ctx) {
			count++
		}
	}
	return count
}

func splitCheckPatterns(patterns []string) (positives, negatives []string) {
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p == "" || p == "!" {
			continue
		}
		if strings.HasPrefix(p, "!") {
			neg := strings.TrimSpace(strings.TrimPrefix(p, "!"))
			if neg != "" {
				negatives = append(negatives, neg)
			}
			continue
		}
		positives = append(positives, p)
	}
	return positives, negatives
}

func matchesAnyCheckPattern(patterns []string, context string) bool {
	for _, p := range patterns {
		if matchCheckWildcard(p, context) {
			return true
		}
	}
	return false
}

// isCheckRequiredByPatterns reports whether a single check context is
// blocking under one rule's pattern list. Negation always excludes; an empty
// or negation-only list requires every non-excluded check.
func isCheckRequiredByPatterns(patterns []string, context string) bool {
	positives, negatives := splitCheckPatterns(patterns)
	if matchesAnyCheckPattern(negatives, context) {
		return false
	}
	if len(positives) == 0 {
		return true
	}
	return matchesAnyCheckPattern(positives, context)
}

func ciGateStateRank(state string) int {
	switch state {
	case "failing":
		return 3
	case "pending":
		return 2
	case "missing":
		return 1
	default:
		return 0
	}
}

func maxCIGateState(a, b string) string {
	if ciGateStateRank(b) > ciGateStateRank(a) {
		return b
	}
	return a
}

func sortedCheckKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// evaluateCIGate evaluates every RequireCI branch rule matching branch against
// the head snapshot's reported commit statuses. Multiple matching rules combine
// strictly: a check is blocking if any matching rule requires it, and the
// overall state takes the worst rule state (failing > pending > missing >
// success).
func evaluateCIGate(rules []db.BranchRule, branch string, statuses []db.CommitStatus, statusErr error) CIGateResult {
	var matching []db.BranchRule
	for _, rule := range rules {
		if rule.RequireCI && matchBranchPattern(rule.Pattern, branch) {
			matching = append(matching, rule)
		}
	}
	if len(matching) == 0 {
		return CIGateResult{Required: false, Passing: true}
	}
	res := CIGateResult{
		Required:         true,
		RequiredContexts: make(map[string]bool),
		OptionalContexts: make(map[string]bool),
	}
	if statusErr != nil {
		statuses = nil
	}
	reported := make(map[string]db.CommitStatus, len(statuses))
	for _, st := range statuses {
		reported[st.Context] = st
	}

	for _, st := range statuses {
		required := false
		for _, rule := range matching {
			if isCheckRequiredByPatterns(rule.RequiredChecks, st.Context) {
				required = true
				break
			}
		}
		if required {
			res.RequiredContexts[st.Context] = true
		} else {
			res.OptionalContexts[st.Context] = true
		}
	}

	missingSet := make(map[string]bool)
	failingSet := make(map[string]bool)
	pendingSet := make(map[string]bool)
	overall := "success"

	for _, rule := range matching {
		positives, negatives := splitCheckPatterns(rule.RequiredChecks)
		nonNegated := make([]db.CommitStatus, 0, len(statuses))
		for _, st := range statuses {
			if !matchesAnyCheckPattern(negatives, st.Context) {
				nonNegated = append(nonNegated, st)
			}
		}

		ruleState := "success"
		if len(positives) == 0 {
			if len(nonNegated) == 0 {
				ruleState = maxCIGateState(ruleState, "missing")
			}
		} else {
			activePositives := 0
			for _, p := range positives {
				if matchesAnyCheckPattern(negatives, p) {
					continue
				}
				activePositives++
				if strings.Contains(p, "*") {
					matched := false
					for _, st := range nonNegated {
						if matchCheckWildcard(p, st.Context) {
							matched = true
							break
						}
					}
					if !matched {
						if p != "*" {
							missingSet[p] = true
							res.RequiredContexts[p] = true
						}
						ruleState = maxCIGateState(ruleState, "missing")
					}
					continue
				}
				if _, ok := reported[p]; !ok {
					missingSet[p] = true
					res.RequiredContexts[p] = true
					ruleState = maxCIGateState(ruleState, "missing")
				}
			}
			// Fail closed if every positive pattern was shadowed by a negation
			// (e.g. ["*", "!*"] or ["ci/a", "!ci/*"]).
			if activePositives == 0 {
				ruleState = maxCIGateState(ruleState, "missing")
			}
		}

		for _, st := range nonNegated {
			if !isCheckRequiredByPatterns(rule.RequiredChecks, st.Context) {
				continue
			}
			switch st.State {
			case "failure", "error":
				failingSet[st.Context] = true
				ruleState = maxCIGateState(ruleState, "failing")
			case "pending":
				pendingSet[st.Context] = true
				ruleState = maxCIGateState(ruleState, "pending")
			}
		}
		overall = maxCIGateState(overall, ruleState)
	}

	res.State = overall
	res.Passing = overall == "success"
	res.MissingChecks = sortedCheckKeys(missingSet)
	switch overall {
	case "failing":
		if names := sortedCheckKeys(failingSet); len(names) > 0 {
			res.Reason = fmt.Sprintf("base branch %q requires passing CI checks (CI status: failing: %s)", branch, strings.Join(names, ", "))
		} else {
			res.Reason = fmt.Sprintf("base branch %q requires passing CI checks (CI status: failing)", branch)
		}
	case "pending":
		if names := sortedCheckKeys(pendingSet); len(names) > 0 {
			res.Reason = fmt.Sprintf("base branch %q requires passing CI checks (CI status: pending: %s)", branch, strings.Join(names, ", "))
		} else {
			res.Reason = fmt.Sprintf("base branch %q requires passing CI checks (CI status: pending)", branch)
		}
	case "missing":
		if len(res.MissingChecks) > 0 {
			res.Reason = fmt.Sprintf("base branch %q requires passing CI checks (waiting for: %s)", branch, strings.Join(res.MissingChecks, ", "))
		} else {
			res.Reason = fmt.Sprintf("base branch %q requires passing CI checks (CI status: missing)", branch)
		}
	}
	return res
}

func normalizeReviewState(raw string) string {
	switch strings.TrimSpace(raw) {
	case "approved", "changes_requested", "commented":
		return strings.TrimSpace(raw)
	default:
		return ""
	}
}

// handleRepoPullReview accepts a web review verdict (approve / request changes /
// comment) from a signed-in viewer with read access to the repository.
func (s *Server) handleRepoPullReview(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if userFromContext(r.Context()) == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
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
	r.Body = http.MaxBytesReader(w, r.Body, maxPRFormBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "review body too large or invalid form", http.StatusBadRequest)
		return
	}
	state := normalizeReviewState(r.FormValue("state"))
	if state == "" {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Invalid review state"), http.StatusSeeOther)
		return
	}
	if state == "approved" || state == "changes_requested" {
		if pr.AuthorID == u.ID {
			http.Redirect(w, r, prURL+"?err="+url.QueryEscape("You cannot approve or request changes on your own pull request"), http.StatusSeeOther)
			return
		}
		if !roleAtLeast(role, "write") {
			http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Only collaborators with write access can approve or request changes"), http.StatusSeeOther)
			return
		}
	}
	body := strings.TrimSpace(r.FormValue("body"))
	if state == "commented" && body == "" {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Review comment cannot be empty"), http.StatusSeeOther)
		return
	}
	snapshotHash := truncateUTF8(strings.TrimSpace(r.FormValue("snapshot_hash")), 128)
	if snapshotHash == "" {
		snapshotHash = pr.HeadSnapshot
	}
	if _, err := s.db.CreatePRReview(r.Context(), db.PRReview{
		PRID:         pr.ID,
		ReviewerID:   u.ID,
		State:        state,
		Body:         body,
		SnapshotHash: snapshotHash,
	}); err != nil {
		http.Redirect(w, r, prURL+"?err="+url.QueryEscape("Could not save review"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, prURL+"?msg="+url.QueryEscape("Review submitted"), http.StatusSeeOther)
}

// handleAPIListPullReviews returns all reviews on a pull request plus the
// latest-per-reviewer verdict summary.
func (s *Server) handleAPIListPullReviews(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "read")
	if !ok {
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
	reviews, err := s.db.ListPRReviews(r.Context(), pr.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list pull request reviews")
		return
	}
	if reviews == nil {
		reviews = []db.PRReview{}
	}
	binding, err := s.db.ListBindingPRReviews(r.Context(), rp.ID, pr.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list pull request reviews")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reviews": reviews,
		"summary": summarizePRReviews(binding),
	})
}

// handleAPIAddPullReview records a review verdict through the JSON API.
func (s *Server) handleAPIAddPullReview(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		State        string `json:"state"`
		Body         string `json:"body"`
		SnapshotHash string `json:"snapshot_hash"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	state := normalizeReviewState(body.State)
	if state == "" {
		writeJSONError(w, http.StatusBadRequest, "state must be approved, changes_requested, or commented")
		return
	}
	if state == "approved" || state == "changes_requested" {
		if pr.AuthorID == u.ID {
			writeJSONError(w, http.StatusForbidden, "You cannot approve or request changes on your own pull request")
			return
		}
		if !roleAtLeast(role, "write") {
			writeJSONError(w, http.StatusForbidden, "Only collaborators with write access can approve or request changes")
			return
		}
	}
	commentBody := strings.TrimSpace(body.Body)
	if state == "commented" && commentBody == "" {
		writeJSONError(w, http.StatusBadRequest, "review comment body is required")
		return
	}
	snapshotHash := truncateUTF8(strings.TrimSpace(body.SnapshotHash), 128)
	if snapshotHash == "" {
		snapshotHash = pr.HeadSnapshot
	}
	review, err := s.db.CreatePRReview(r.Context(), db.PRReview{
		PRID:         pr.ID,
		ReviewerID:   u.ID,
		State:        state,
		Body:         commentBody,
		SnapshotHash: snapshotHash,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "could not save review")
		return
	}
	writeJSON(w, http.StatusCreated, review)
}

// --- Early-Access Waitlist ---

func (s *Server) handleWaitlistSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !s.checkRateLimit(w, r, s.emailRequestLimiter, "waitlist-ip:"+clientIP(r), false) {
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	note := truncateUTF8(strings.TrimSpace(r.FormValue("note")), 500)
	if !isValidEmail(email) {
		http.Redirect(w, r, "/register?err="+url.QueryEscape("Please enter a valid email address."), http.StatusSeeOther)
		return
	}
	if _, err := s.db.UpsertWaitlistRequest(r.Context(), email, note); err != nil {
		log.Printf("hub: waitlist upsert %s: %v", email, err)
		http.Redirect(w, r, "/register?err="+url.QueryEscape("Could not save your waitlist request; please try again."), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/register?msg="+url.QueryEscape("Thanks! You're on the early-access waitlist — we'll email you when an invite is ready."), http.StatusSeeOther)
}

func (s *Server) handleAdminWaitlistInvite(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	req, err := s.db.GetWaitlistRequest(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Waitlist request not found"), http.StatusSeeOther)
		return
	}
	if req.Status != "pending" {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Waitlist request is no longer pending"), http.StatusSeeOther)
		return
	}
	if existing, err := s.db.GetUserByEmail(r.Context(), req.Email); err == nil && existing != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape(req.Email+" already has a Hub account"), http.StatusSeeOther)
		return
	}
	_, inv, err := s.db.ApproveWaitlistAndCreateInvite(r.Context(), req.ID, u.ID, "")
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Waitlist request is no longer pending"), http.StatusSeeOther)
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Waitlist request not found"), http.StatusSeeOther)
			return
		}
		http.Error(w, "could not approve waitlist request", http.StatusInternalServerError)
		return
	}
	deliveryFailed := false
	if err := s.sendInviteEmail(r.Context(), s.baseURL(r), req.Email, u.Handle, inv.Code, ""); err != nil {
		log.Printf("hub: send waitlist invite email to %s: %v", req.Email, err)
		deliveryFailed = true
	}
	if deliveryFailed {
		http.Redirect(w, r, "/admin/invites?new="+url.QueryEscape(inv.Code)+"&err="+url.QueryEscape("Invite created, but email delivery failed"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/invites?new="+url.QueryEscape(inv.Code)+"&msg="+url.QueryEscape("Invited "+req.Email+" from waitlist"), http.StatusSeeOther)
}

func (s *Server) handleAdminWaitlistDismiss(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.db.MarkWaitlistDismissed(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrConflict) {
			http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Waitlist request is no longer pending"), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Waitlist request not found"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/invites?msg="+url.QueryEscape("Dismissed waitlist request"), http.StatusSeeOther)
}
