package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
)

var integrationEventNames = []string{"push", "pull_request", "pull_request_comment", "commit_status"}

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
	kind := strings.TrimSpace(r.FormValue("kind"))
	if kind != "slack" && kind != "webhook" {
		s.redirectSettings(w, r, rp, "err", "Integration kind must be slack or webhook")
		return
	}
	targetURL := strings.TrimSpace(r.FormValue("target_url"))
	if targetURL == "" {
		s.redirectSettings(w, r, rp, "err", "Target URL is required")
		return
	}
	if err := s.integrationValidator()(targetURL); err != nil {
		s.redirectSettings(w, r, rp, "err", "Invalid target URL: "+err.Error())
		return
	}
	events := r.Form["events"]
	var cleaned []string
	seen := map[string]struct{}{}
	for _, raw := range events {
		ev := strings.TrimSpace(raw)
		if ev == "" {
			continue
		}
		if !isValidIntegrationEvent(ev) {
			s.redirectSettings(w, r, rp, "err", "Invalid integration event: "+ev)
			return
		}
		if _, dup := seen[ev]; dup {
			continue
		}
		seen[ev] = struct{}{}
		cleaned = append(cleaned, ev)
	}
	if len(cleaned) == 0 {
		cleaned = append([]string(nil), integrationEventNames...)
	}
	secretEnc := ""
	if kind != "slack" {
		if secret := strings.TrimSpace(r.FormValue("secret")); secret != "" {
			sealed, err := SealSecret(s.integrationSealKey(), secret)
			if err != nil {
				s.redirectSettings(w, r, rp, "err", "Could not seal secret: "+err.Error())
				return
			}
			secretEnc = sealed
		}
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		if kind == "slack" {
			name = "Slack"
		} else {
			name = "Webhook"
		}
	}
	integ := db.RepoIntegration{
		RepoID:       rp.ID,
		Kind:         kind,
		Name:         name,
		TargetURL:    targetURL,
		SecretEnc:    secretEnc,
		Events:       cleaned,
		BranchFilter: strings.TrimSpace(r.FormValue("branch_filter")),
		Enabled:      true,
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
	fields := map[string]any{
		"message": fmt.Sprintf("Test event from %s/%s", rp.OwnerHandle, rp.Name),
	}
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
		s.redirectSettings(w, r, rp, "err", "Could not build test payload")
		return
	}
	sendBody := body
	if integ.Kind == "slack" {
		slackBody, serr := buildSlackPayload(s.defaultBaseURL(), rp, "test", "test", fields)
		if serr != nil {
			s.redirectSettings(w, r, rp, "err", "Could not build Slack test payload")
			return
		}
		sendBody = slackBody
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rec := s.sendIntegrationPayload(ctx, rp, integ, "test", strings.TrimSpace(integ.TargetURL), sendBody)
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
