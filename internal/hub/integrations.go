package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
)

var integrationEventNames = []string{"push", "pull_request", "pull_request_comment", "commit_status"}

var githubRepoSlugRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func validateGitHubRepoSlug(raw string) error {
	slug := strings.TrimSpace(raw)
	if !githubRepoSlugRE.MatchString(slug) {
		return fmt.Errorf("expected <owner/repo> using letters, digits, '.', '_' or '-'")
	}
	for _, seg := range strings.Split(slug, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return fmt.Errorf("invalid path segment in %q", raw)
		}
	}
	return nil
}

func (s *Server) githubAPIBaseURL() string {
	base := strings.TrimSpace(s.cfg.GitHubAPIBaseURL)
	if base == "" {
		base = "https://api.github.com"
	}
	return strings.TrimRight(base, "/")
}

// buildGitHubDispatchPayload renders the GitHub repository_dispatch body.
// GitHub rejects client_payload objects with more than 10 top-level keys, so
// only the bounded set below is ever emitted.
func buildGitHubDispatchPayload(baseURL string, rp *db.Repo, eventType, action string, fields map[string]any) ([]byte, error) {
	if rp == nil {
		return nil, errors.New("nil repo")
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://hub.furl.sh"
	}
	repoLabel := fmt.Sprintf("%s/%s", rp.OwnerHandle, rp.Name)
	branch := strings.TrimSpace(fieldString(fields, "branch"))
	if branch == "" {
		branch = strings.TrimSpace(fieldString(fields, "ref"))
	}
	if branch == "" {
		branch = strings.TrimSpace(fieldString(fields, "head_branch"))
	}
	baseBranch := strings.TrimSpace(fieldString(fields, "base_branch"))
	snapshot := strings.TrimSpace(fieldString(fields, "snapshot"))
	if snapshot == "" {
		if prMap := fieldMap(fields, "pull_request"); prMap != nil {
			snapshot = strings.TrimSpace(fieldString(prMap, "head_snapshot"))
		}
	}
	prNumber := 0
	if raw := strings.TrimSpace(fieldString(fields, "number")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			prNumber = n
		}
	}
	sender := strings.TrimSpace(fieldString(fields, "sender"))
	if sender == "" {
		sender = strings.TrimSpace(fieldString(fields, "author"))
	}

	clientPayload := map[string]any{
		"event":    eventType,
		"action":   action,
		"repo":     repoLabel,
		"hub_url":  base,
		"branch":   branch,
		"snapshot": snapshot,
	}
	if baseBranch != "" {
		clientPayload["base_branch"] = baseBranch
	}
	if prNumber > 0 {
		clientPayload["pr_number"] = prNumber
	}
	if snapshot != "" {
		clientPayload["status_url"] = fmt.Sprintf("%s/api/v1/repos/%s/%s/statuses/%s", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(snapshot))
	}
	if sender != "" {
		clientPayload["sender"] = sender
	}
	payload := map[string]any{
		"event_type":     "furl." + eventType,
		"client_payload": clientPayload,
	}
	return json.Marshal(payload)
}

func isValidIntegrationEvent(name string) bool {
	for _, ev := range integrationEventNames {
		if ev == name {
			return true
		}
	}
	return false
}

func fieldString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return s
	case fmt.Stringer:
		return s.String()
	case int:
		return fmt.Sprintf("%d", s)
	case int64:
		return fmt.Sprintf("%d", s)
	case float64:
		if s == float64(int64(s)) {
			return fmt.Sprintf("%d", int64(s))
		}
		return fmt.Sprintf("%g", s)
	default:
		return fmt.Sprint(s)
	}
}

func fieldMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

func slackSectionBlock(text string) map[string]any {
	return map[string]any{
		"type": "section",
		"text": map[string]any{"type": "mrkdwn", "text": truncateUTF8(text, 2900)},
	}
}

func slackContextBlock(text string) map[string]any {
	return map[string]any{
		"type": "context",
		"elements": []map[string]any{
			{"type": "mrkdwn", "text": truncateUTF8(text, 2900)},
		},
	}
}

func slackRepoURL(baseURL string, rp *db.Repo) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://hub.furl.sh"
	}
	return fmt.Sprintf("%s/%s/%s", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name))
}

var slackMrkdwnReplacer = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
)

func escapeSlackMrkdwn(s string) string {
	return slackMrkdwnReplacer.Replace(s)
}

func escapeSlackLinkLabel(s string) string {
	return strings.ReplaceAll(escapeSlackMrkdwn(s), "|", "∣")
}

// buildSlackPayload renders a compact Block Kit message for an integration
// event. All user-controlled strings are escaped for Slack mrkdwn so special
// tokens (e.g. <!channel>, <url|spoof>) cannot inject links or mentions.
func buildSlackPayload(baseURL string, rp *db.Repo, eventType, action string, fields map[string]any) ([]byte, error) {
	repoLabel := fmt.Sprintf("%s/%s", rp.OwnerHandle, rp.Name)
	repoURL := slackRepoURL(baseURL, rp)
	repoLink := fmt.Sprintf("<%s|%s>", repoURL, escapeSlackLinkLabel(repoLabel))
	var fallback string
	var blocks []map[string]any

	switch eventType {
	case "push":
		branch := strings.TrimSpace(fieldString(fields, "branch"))
		if branch == "" {
			branch = strings.TrimSpace(fieldString(fields, "ref"))
		}
		after := strings.TrimSpace(fieldString(fields, "after"))
		sender := strings.TrimSpace(fieldString(fields, "sender"))
		headline := fmt.Sprintf("*%s* push to `%s`", repoLink, escapeSlackMrkdwn(branch))
		if sender != "" {
			headline = fmt.Sprintf("*%s* pushed to `%s`", escapeSlackMrkdwn(sender), escapeSlackMrkdwn(branch))
		}
		fallback = fmt.Sprintf("%s: push to %s", repoLabel, branch)
		blocks = append(blocks, slackSectionBlock(headline))
		ctxParts := []string{fmt.Sprintf("repository %s", repoLink)}
		if after != "" {
			ctxParts = append(ctxParts, fmt.Sprintf("commit `%s`", escapeSlackMrkdwn(shortHash(after))))
		}
		if msg := strings.TrimSpace(fieldString(fields, "message")); msg != "" {
			ctxParts = append(ctxParts, escapeSlackMrkdwn(truncateUTF8(msg, 240)))
		}
		blocks = append(blocks, slackContextBlock(strings.Join(ctxParts, " · ")))

	case "pull_request":
		num := fieldString(fields, "number")
		title := strings.TrimSpace(fieldString(fields, "title"))
		author := strings.TrimSpace(fieldString(fields, "author"))
		if author == "" {
			author = strings.TrimSpace(fieldString(fields, "sender"))
		}
		head := strings.TrimSpace(fieldString(fields, "head_branch"))
		base := strings.TrimSpace(fieldString(fields, "base_branch"))
		prURL := fmt.Sprintf("%s/pull/%s", repoURL, url.PathEscape(num))
		prLink := fmt.Sprintf("<%s|#%s %s>", prURL, escapeSlackLinkLabel(num), escapeSlackLinkLabel(title))
		fallback = fmt.Sprintf("PR #%s %s: %s (%s)", num, action, title, repoLabel)
		line := fmt.Sprintf("*%s* %s %s", repoLink, escapeSlackMrkdwn(action), prLink)
		blocks = append(blocks, slackSectionBlock(line))
		ctxParts := []string{}
		if head != "" || base != "" {
			ctxParts = append(ctxParts, fmt.Sprintf("`%s` → `%s`", escapeSlackMrkdwn(head), escapeSlackMrkdwn(base)))
		}
		if author != "" {
			ctxParts = append(ctxParts, "@"+escapeSlackMrkdwn(author))
		}
		if state := strings.TrimSpace(fieldString(fields, "state")); state != "" {
			ctxParts = append(ctxParts, escapeSlackMrkdwn(state))
		}
		if len(ctxParts) > 0 {
			blocks = append(blocks, slackContextBlock(strings.Join(ctxParts, " · ")))
		}

	case "pull_request_comment":
		num := fieldString(fields, "number")
		title := strings.TrimSpace(fieldString(fields, "title"))
		comment := fieldMap(fields, "comment")
		body := strings.TrimSpace(fieldString(comment, "body"))
		author := strings.TrimSpace(fieldString(comment, "author"))
		if author == "" {
			author = strings.TrimSpace(fieldString(fields, "sender"))
		}
		prURL := fmt.Sprintf("%s/pull/%s", repoURL, url.PathEscape(num))
		prLink := fmt.Sprintf("<%s|#%s %s>", prURL, escapeSlackLinkLabel(num), escapeSlackLinkLabel(title))
		fallback = fmt.Sprintf("New comment on PR #%s in %s", num, repoLabel)
		blocks = append(blocks, slackSectionBlock(fmt.Sprintf("*%s* commented on %s:\n>%s", escapeSlackMrkdwn(author), prLink, escapeSlackMrkdwn(truncateUTF8(body, 1200)))))
		blocks = append(blocks, slackContextBlock(fmt.Sprintf("repository %s", repoLink)))

	case "commit_status":
		state := action
		status := fieldMap(fields, "status")
		if state == "" {
			state = fieldString(status, "state")
		}
		contextName := strings.TrimSpace(fieldString(status, "context"))
		description := strings.TrimSpace(fieldString(status, "description"))
		snapshot := strings.TrimSpace(fieldString(fields, "snapshot"))
		if snapshot == "" {
			snapshot = strings.TrimSpace(fieldString(status, "snapshot"))
		}
		emoji := ":white_circle:"
		switch state {
		case "success":
			emoji = ":large_green_circle:"
		case "failure", "error":
			emoji = ":red_circle:"
		case "pending":
			emoji = ":large_yellow_circle:"
		}
		fallback = fmt.Sprintf("%s %s: %s on %s", emoji, contextName, state, repoLabel)
		line := fmt.Sprintf("%s *%s* %s on %s", emoji, escapeSlackMrkdwn(contextName), escapeSlackMrkdwn(state), repoLink)
		if description != "" {
			line += "\n" + escapeSlackMrkdwn(truncateUTF8(description, 240))
		}
		blocks = append(blocks, slackSectionBlock(line))
		ctxParts := []string{fmt.Sprintf("repository %s", repoLink)}
		if snapshot != "" {
			ctxParts = append(ctxParts, fmt.Sprintf("commit `%s`", escapeSlackMrkdwn(shortHash(snapshot))))
		}
		blocks = append(blocks, slackContextBlock(strings.Join(ctxParts, " · ")))

	default:
		msg := strings.TrimSpace(fieldString(fields, "message"))
		if eventType == "test" && msg == "" {
			msg = fmt.Sprintf("Test event from %s", repoLabel)
		}
		if msg == "" {
			msg = fmt.Sprintf("%s event from %s", eventType, repoLabel)
		}
		fallback = msg
		blocks = append(blocks, slackSectionBlock(fmt.Sprintf("*%s* %s", repoLink, escapeSlackMrkdwn(msg))))
		blocks = append(blocks, slackContextBlock(fmt.Sprintf("repository %s", repoLink)))
	}

	payload := map[string]any{
		"text":   escapeSlackMrkdwn(fallback),
		"blocks": blocks,
	}
	return json.Marshal(payload)
}

func (s *Server) integrationValidator() func(string) error {
	if s.cfg.WebhookURLValidator != nil {
		return s.cfg.WebhookURLValidator
	}
	return webhookURLValidator
}

func (s *Server) redirectSettings(w http.ResponseWriter, r *http.Request, rp *db.Repo, key, msg string) {
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?%s=%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), key, url.QueryEscape(msg)), http.StatusSeeOther)
}

type integrationInput struct {
	Kind         string
	Name         string
	GitHubRepo   string
	TargetURL    string
	Secret       string
	Events       []string
	BranchFilter string
}

func (s *Server) prepareIntegration(repoID string, in integrationInput) (db.RepoIntegration, error) {
	kind := strings.TrimSpace(in.Kind)
	if kind != "slack" && kind != "webhook" && kind != "github_actions" {
		return db.RepoIntegration{}, errors.New("Integration kind must be slack, webhook, or github_actions")
	}
	events := in.Events
	var cleaned []string
	seen := map[string]struct{}{}
	for _, raw := range events {
		ev := strings.TrimSpace(raw)
		if ev == "" {
			continue
		}
		if !isValidIntegrationEvent(ev) {
			return db.RepoIntegration{}, fmt.Errorf("Invalid integration event: %s", ev)
		}
		if _, dup := seen[ev]; dup {
			continue
		}
		seen[ev] = struct{}{}
		cleaned = append(cleaned, ev)
	}
	if len(cleaned) == 0 {
		if kind == "github_actions" {
			cleaned = []string{"push", "pull_request"}
		} else {
			cleaned = append([]string(nil), integrationEventNames...)
		}
	}

	targetURL := strings.TrimSpace(in.TargetURL)
	githubRepo := strings.TrimSpace(in.GitHubRepo)
	secret := strings.TrimSpace(in.Secret)
	secretEnc := ""
	if kind == "github_actions" {
		if githubRepo != "" {
			if err := validateGitHubRepoSlug(githubRepo); err != nil {
				return db.RepoIntegration{}, fmt.Errorf("Invalid github_repo: %w", err)
			}
			if targetURL == "" {
				targetURL = s.githubAPIBaseURL() + "/repos/" + githubRepo + "/dispatches"
			}
		}
		if targetURL == "" {
			return db.RepoIntegration{}, errors.New("github_repo or target_url is required")
		}
		if err := s.integrationValidator()(targetURL); err != nil {
			return db.RepoIntegration{}, fmt.Errorf("Invalid target URL: %w", err)
		}
		if secret == "" {
			return db.RepoIntegration{}, errors.New("GitHub token (secret) is required")
		}
		sealed, err := SealSecret(s.integrationSealKey(), secret)
		if err != nil {
			return db.RepoIntegration{}, fmt.Errorf("Could not seal secret: %w", err)
		}
		secretEnc = sealed
	} else {
		if targetURL == "" {
			return db.RepoIntegration{}, errors.New("Target URL is required")
		}
		if err := s.integrationValidator()(targetURL); err != nil {
			return db.RepoIntegration{}, fmt.Errorf("Invalid target URL: %w", err)
		}
		if kind != "slack" && secret != "" {
			sealed, err := SealSecret(s.integrationSealKey(), secret)
			if err != nil {
				return db.RepoIntegration{}, fmt.Errorf("Could not seal secret: %w", err)
			}
			secretEnc = sealed
		}
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		switch kind {
		case "slack":
			name = "Slack"
		case "github_actions":
			if githubRepo != "" {
				name = githubRepo
			} else {
				name = "GitHub Actions"
			}
		default:
			name = "Webhook"
		}
	}
	return db.RepoIntegration{
		RepoID:       repoID,
		Kind:         kind,
		Name:         name,
		TargetURL:    targetURL,
		SecretEnc:    secretEnc,
		Events:       cleaned,
		BranchFilter: strings.TrimSpace(in.BranchFilter),
		Enabled:      true,
	}, nil
}

func (s *Server) sendIntegrationTest(ctx context.Context, rp *db.Repo, integ *db.RepoIntegration) (*db.WebhookDelivery, error) {
	fields := map[string]any{
		"message": fmt.Sprintf("Test event from %s/%s", rp.OwnerHandle, rp.Name),
	}
	var sendBody []byte
	switch integ.Kind {
	case "slack":
		slackBody, err := buildSlackPayload(s.defaultBaseURL(), rp, "test", "test", fields)
		if err != nil {
			return nil, errors.New("Could not build Slack test payload")
		}
		sendBody = slackBody
	case "github_actions":
		ghBody, err := buildGitHubDispatchPayload(s.defaultBaseURL(), rp, "test", "test", fields)
		if err != nil {
			return nil, errors.New("Could not build GitHub Actions test payload")
		}
		sendBody = ghBody
	default:
		payload := map[string]any{
			"event":     "test",
			"action":    "test",
			"owner":     rp.OwnerHandle,
			"repo":      rp.Name,
			"timestamp": time.Now().UTC(),
		}
		for k, v := range fields {
			payload[k] = v
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, errors.New("Could not build test payload")
		}
		sendBody = body
	}
	return s.sendIntegrationPayload(ctx, rp, integ, "test", strings.TrimSpace(integ.TargetURL), sendBody), nil
}

func (s *Server) handleRepoIntegrationCreate(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()
	integ, err := s.prepareIntegration(rp.ID, integrationInput{
		Kind:         r.FormValue("kind"),
		Name:         r.FormValue("name"),
		GitHubRepo:   r.FormValue("github_repo"),
		TargetURL:    r.FormValue("target_url"),
		Secret:       r.FormValue("secret"),
		Events:       r.Form["events"],
		BranchFilter: r.FormValue("branch_filter"),
	})
	if err != nil {
		s.redirectSettings(w, r, rp, "err", err.Error())
		return
	}
	if _, err := s.db.CreateRepoIntegration(r.Context(), integ); err != nil {
		s.redirectSettings(w, r, rp, "err", "Could not create integration: "+err.Error())
		return
	}
	s.redirectSettings(w, r, rp, "msg", "Integration added")
}

func (s *Server) handleRepoIntegrationTest(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	integ, err := s.db.GetRepoIntegration(r.Context(), rp.ID, r.PathValue("id"))
	if err != nil || integ == nil {
		s.redirectSettings(w, r, rp, "err", "Integration not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rec, err := s.sendIntegrationTest(ctx, rp, integ)
	if err != nil {
		s.redirectSettings(w, r, rp, "err", err.Error())
		return
	}
	if rec.ErrorText != "" {
		s.redirectSettings(w, r, rp, "err", "Test delivery failed: "+rec.ErrorText)
		return
	}
	if rec.StatusCode >= 400 {
		s.redirectSettings(w, r, rp, "err", fmt.Sprintf("Test delivery failed: HTTP %d", rec.StatusCode))
		return
	}
	s.redirectSettings(w, r, rp, "msg", fmt.Sprintf("Test delivery sent (%d)", rec.StatusCode))
}

type maskedRepoIntegration struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Name         string    `json:"name"`
	TargetURL    string    `json:"target_url"`
	Events       []string  `json:"events"`
	BranchFilter string    `json:"branch_filter"`
	Enabled      bool      `json:"enabled"`
	HasSecret    bool      `json:"has_secret"`
	CreatedAt    time.Time `json:"created_at"`
}

func maskRepoIntegration(in db.RepoIntegration) maskedRepoIntegration {
	events := in.Events
	if events == nil {
		events = []string{}
	}
	return maskedRepoIntegration{
		ID:           in.ID,
		Kind:         in.Kind,
		Name:         in.Name,
		TargetURL:    in.TargetURL,
		Events:       events,
		BranchFilter: in.BranchFilter,
		Enabled:      in.Enabled,
		HasSecret:    strings.TrimSpace(in.SecretEnc) != "",
		CreatedAt:    in.CreatedAt,
	}
}

func (s *Server) handleAPIListIntegrations(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	integs, err := s.db.ListRepoIntegrations(r.Context(), rp.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list integrations")
		return
	}
	out := make([]maskedRepoIntegration, 0, len(integs))
	for _, in := range integs {
		out = append(out, maskRepoIntegration(in))
	}
	writeJSON(w, http.StatusOK, map[string]any{"integrations": out})
}

func (s *Server) handleAPICreateIntegration(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	var body struct {
		Kind         string   `json:"kind"`
		Name         string   `json:"name"`
		GitHubRepo   string   `json:"github_repo"`
		TargetURL    string   `json:"target_url"`
		Secret       string   `json:"secret"`
		Events       []string `json:"events"`
		BranchFilter string   `json:"branch_filter"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	integ, err := s.prepareIntegration(rp.ID, integrationInput{
		Kind:         body.Kind,
		Name:         body.Name,
		GitHubRepo:   body.GitHubRepo,
		TargetURL:    body.TargetURL,
		Secret:       body.Secret,
		Events:       body.Events,
		BranchFilter: body.BranchFilter,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := s.db.CreateRepoIntegration(r.Context(), integ)
	if err != nil {
		if errors.Is(err, db.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, "invalid integration")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not create integration")
		return
	}
	writeJSON(w, http.StatusCreated, maskRepoIntegration(*created))
}

func (s *Server) handleAPITestIntegration(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	integ, err := s.db.GetRepoIntegration(r.Context(), rp.ID, r.PathValue("id"))
	if err != nil || integ == nil {
		writeJSONError(w, http.StatusNotFound, "integration not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rec, err := s.sendIntegrationTest(ctx, rp, integ)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":          rec.ID,
		"status_code": rec.StatusCode,
		"error_text":  rec.ErrorText,
		"duration_ms": rec.DurationMS,
	})
}

func (s *Server) handleAPIToggleIntegration(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	integ, err := s.db.GetRepoIntegration(r.Context(), rp.ID, r.PathValue("id"))
	if err != nil || integ == nil {
		writeJSONError(w, http.StatusNotFound, "integration not found")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || body.Enabled == nil {
		writeJSONError(w, http.StatusBadRequest, "enabled boolean is required")
		return
	}
	if err := s.db.ToggleRepoIntegration(r.Context(), rp.ID, integ.ID, *body.Enabled); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "integration not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not update integration")
		return
	}
	integ.Enabled = *body.Enabled
	writeJSON(w, http.StatusOK, maskRepoIntegration(*integ))
}

func (s *Server) handleAPIDeleteIntegration(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	if err := s.db.DeleteRepoIntegration(r.Context(), rp.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "integration not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not delete integration")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRepoIntegrationToggle(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()
	integ, err := s.db.GetRepoIntegration(r.Context(), rp.ID, r.PathValue("id"))
	if err != nil || integ == nil {
		s.redirectSettings(w, r, rp, "err", "Integration not found")
		return
	}
	enabled := !integ.Enabled
	if raw := strings.TrimSpace(r.FormValue("enabled")); raw != "" {
		enabled = raw == "on" || raw == "true" || raw == "1" || raw == "yes"
	}
	if err := s.db.ToggleRepoIntegration(r.Context(), rp.ID, integ.ID, enabled); err != nil {
		s.redirectSettings(w, r, rp, "err", "Could not update integration")
		return
	}
	if enabled {
		s.redirectSettings(w, r, rp, "msg", "Integration enabled")
	} else {
		s.redirectSettings(w, r, rp, "msg", "Integration disabled")
	}
}

func (s *Server) handleRepoIntegrationDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	if err := s.db.DeleteRepoIntegration(r.Context(), rp.ID, r.PathValue("id")); err != nil {
		s.redirectSettings(w, r, rp, "err", "Integration not found")
		return
	}
	s.redirectSettings(w, r, rp, "msg", "Integration removed")
}
