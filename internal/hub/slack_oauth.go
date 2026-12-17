package hub

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
)

const (
	slackOAuthStateCookieName = "furl_hub_slack_oauth_state"
	slackOAuthFlowTTL         = 10 * time.Minute
	slackOAuthPollIntervalSec = 2
)

func (s *Server) slackEnabled() bool {
	return strings.TrimSpace(s.cfg.SlackClientID) != "" && strings.TrimSpace(s.cfg.SlackClientSecret) != ""
}

func (s *Server) slackOAuthBase() string {
	if ep := strings.TrimRight(strings.TrimSpace(s.cfg.SlackOAuthEndpoint), "/"); ep != "" {
		return ep
	}
	return "https://slack.com"
}

func newSlackOAuthNonce() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Server) setSlackOAuthStateCookie(w http.ResponseWriter, r *http.Request, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     slackOAuthStateCookieName,
		Value:    value,
		Path:     "/auth/slack/callback",
		MaxAge:   int(slackOAuthFlowTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearSlackOAuthStateCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     slackOAuthStateCookieName,
		Value:    "",
		Path:     "/auth/slack/callback",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) slackAuthorizeRedirectURL(r *http.Request, state string) string {
	q := url.Values{
		"client_id":    {strings.TrimSpace(s.cfg.SlackClientID)},
		"scope":        {"incoming-webhook"},
		"redirect_uri": {s.baseURL(r) + "/auth/slack/callback"},
		"state":        {state},
	}
	return s.slackOAuthBase() + "/oauth/v2/authorize?" + q.Encode()
}

// handleRepoSlackConnect starts a 1-click Slack OAuth flow directly from the
// repository Settings page ("Add to Slack ->"). Uses POST + verifySameOrigin
// to prevent cross-site OAuth initiation, and returns a same-origin meta-refresh
// interstitial so strict `form-action 'self'` CSP is preserved in all browsers.
func (s *Server) handleRepoSlackConnect(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, u, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	if u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(fmt.Sprintf("/%s/%s/settings", rp.OwnerHandle, rp.Name)), http.StatusSeeOther)
		return
	}
	if !s.slackEnabled() {
		s.redirectSettings(w, r, rp, "err", "Slack OAuth is not configured on this Hub")
		return
	}
	nonce, err := newSlackOAuthNonce()
	if err != nil {
		s.redirectSettings(w, r, rp, "err", "Could not start Slack OAuth")
		return
	}
	flow, err := s.db.CreateSlackOAuthFlow(r.Context(), db.SlackOAuthFlow{
		RepoID:    rp.ID,
		UserID:    u.ID,
		Mode:      "web",
		Events:    append([]string(nil), integrationEventNames...),
		SendTest:  true,
		StateHash: HashToken(nonce),
		ExpiresAt: time.Now().UTC().Add(slackOAuthFlowTTL),
	})
	if err != nil {
		s.redirectSettings(w, r, rp, "err", "Could not start Slack OAuth")
		return
	}
	state := flow.ID + "." + nonce
	s.setSlackOAuthStateCookie(w, r, state)
	target := s.slackAuthorizeRedirectURL(r, state)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	esc := html.EscapeString(target)
	fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta http-equiv="refresh" content="0;url=%s">
  <title>Redirecting to Slack · furl hub</title>
</head>
<body style="margin:0;padding:40px 20px;background:#FBF7EE;color:#14213D;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;">
  <main style="max-width:460px;margin:48px auto;padding:24px;background:#FFFDF8;border:2.5px solid #14213D;border-radius:14px;box-shadow:5px 5px 0 #14213D;">
    <h1 style="margin:0 0 8px;font-size:20px;">Opening Slack channel picker…</h1>
    <p style="margin:0 0 14px;color:#475569;font-size:14px;">Connecting <strong>%s/%s</strong> to Slack (<code>incoming-webhook</code> scope only).</p>
    <a href="%s" style="display:inline-block;padding:8px 14px;background:#14213D;color:#FFFDF8;border-radius:8px;text-decoration:none;font-weight:700;font-size:13.5px;">Continue to Slack →</a>
  </main>
</body>
</html>`, esc, html.EscapeString(rp.OwnerHandle), html.EscapeString(rp.Name), esc)
}

// handleAPISlackOAuthStart creates a short-lived CLI Slack OAuth flow so
// `furl hub slack setup` can pop Slack's native channel picker in the browser
// without copy-pasting webhook URLs.
func (s *Server) handleAPISlackOAuthStart(w http.ResponseWriter, r *http.Request) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	if !s.slackEnabled() {
		writeJSON(w, http.StatusOK, map[string]any{
			"oauth_enabled": false,
		})
		return
	}
	var body struct {
		Name         string   `json:"name"`
		Events       []string `json:"events"`
		BranchFilter string   `json:"branch_filter"`
		SendTest     *bool    `json:"send_test"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
	}
	var events []string
	seenEv := map[string]struct{}{}
	for _, rawEv := range body.Events {
		ev := strings.TrimSpace(rawEv)
		if ev == "" {
			continue
		}
		if !isValidIntegrationEvent(ev) {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Invalid integration event: %s", ev))
			return
		}
		if _, dup := seenEv[ev]; dup {
			continue
		}
		seenEv[ev] = struct{}{}
		events = append(events, ev)
	}
	if len(events) == 0 {
		events = append([]string(nil), integrationEventNames...)
	}
	branchFilter := strings.TrimSpace(body.BranchFilter)
	if len(branchFilter) > 120 {
		writeJSONError(w, http.StatusBadRequest, "branch_filter is too long (max 120 characters)")
		return
	}
	name := strings.TrimSpace(body.Name)
	if len(name) > 80 {
		writeJSONError(w, http.StatusBadRequest, "integration name is too long (max 80 characters)")
		return
	}
	sendTest := true
	if body.SendTest != nil {
		sendTest = *body.SendTest
	}
	flow, err := s.db.CreateSlackOAuthFlow(r.Context(), db.SlackOAuthFlow{
		RepoID:       rp.ID,
		UserID:       u.ID,
		Mode:         "cli",
		Name:         name,
		Events:       events,
		BranchFilter: branchFilter,
		SendTest:     sendTest,
		ExpiresAt:    time.Now().UTC().Add(slackOAuthFlowTTL),
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not start Slack OAuth flow")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"oauth_enabled": true,
		"flow_id":       flow.ID,
		"authorize_url": fmt.Sprintf("%s/auth/slack/start?flow=%s", s.baseURL(r), url.QueryEscape(flow.ID)),
		"expires_in":    int(slackOAuthFlowTTL.Seconds()),
		"interval":      slackOAuthPollIntervalSec,
	})
}

// handleAPISlackOAuthPoll reports the status of a CLI Slack OAuth flow.
func (s *Server) handleAPISlackOAuthPoll(w http.ResponseWriter, r *http.Request) {
	rp, u, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	flowID := strings.TrimSpace(r.PathValue("flowID"))
	if flowID == "" {
		writeJSONError(w, http.StatusNotFound, "Slack OAuth flow not found")
		return
	}
	flow, err := s.db.GetSlackOAuthFlow(r.Context(), flowID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "Slack OAuth flow not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not load Slack OAuth flow")
		return
	}
	if flow.RepoID != rp.ID || flow.UserID != u.ID {
		writeJSONError(w, http.StatusNotFound, "Slack OAuth flow not found")
		return
	}
	status := flow.Status
	if (status == "pending" || status == "completing") && time.Now().After(flow.ExpiresAt) {
		status = "expired"
	}
	if status == "completing" {
		status = "pending"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         status,
		"integration_id": flow.IntegrationID,
		"channel":        flow.ChannelName,
		"team":           flow.TeamName,
		"events":         flow.Events,
		"branch_filter":  flow.BranchFilter,
		"error":          flow.ErrorText,
	})
}

// handleSlackOAuthStart binds the authenticated Hub admin's browser to a
// CLI-initiated Slack OAuth flow via an HttpOnly CSRF state cookie and
// redirects to Slack. Requiring an active browser session matching flow.UserID
// guarantees an observed flow ID can never be hijacked by another user.
func (s *Server) handleSlackOAuthStart(w http.ResponseWriter, r *http.Request) {
	if !s.slackEnabled() {
		http.Error(w, "Slack OAuth is not configured on this Hub", http.StatusNotFound)
		return
	}
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	flowID := strings.TrimSpace(r.URL.Query().Get("flow"))
	if flowID == "" {
		http.Error(w, "missing Slack OAuth flow", http.StatusBadRequest)
		return
	}
	flow, err := s.db.GetSlackOAuthFlow(r.Context(), flowID)
	if err != nil || flow.Mode != "cli" || flow.Status != "pending" || time.Now().After(flow.ExpiresAt) {
		http.Error(w, "Slack OAuth link is invalid or expired; run `furl hub slack setup` again.", http.StatusBadRequest)
		return
	}
	if flow.UserID != u.ID {
		http.Error(w, "this Slack OAuth flow belongs to a different Hub account", http.StatusForbidden)
		return
	}
	nonce, err := newSlackOAuthNonce()
	if err != nil {
		http.Error(w, "could not initialize Slack OAuth state", http.StatusInternalServerError)
		return
	}
	updated, err := s.db.SetSlackOAuthFlowState(r.Context(), flow.ID, HashToken(nonce))
	if err != nil || !updated {
		http.Error(w, "Slack OAuth link is no longer active; run `furl hub slack setup` again.", http.StatusBadRequest)
		return
	}
	state := flow.ID + "." + nonce
	s.setSlackOAuthStateCookie(w, r, state)
	http.Redirect(w, r, s.slackAuthorizeRedirectURL(r, state), http.StatusFound)
}

type slackOAuthAccessResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Team  struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"team"`
	IncomingWebhook struct {
		Channel    string `json:"channel"`
		ChannelID  string `json:"channel_id"`
		ConfigURL  string `json:"configuration_url"`
		WebhookURL string `json:"url"`
	} `json:"incoming_webhook"`
}

func (s *Server) exchangeSlackOAuthCode(ctx context.Context, code, redirectURI string) (*slackOAuthAccessResponse, error) {
	form := url.Values{
		"client_id":     {strings.TrimSpace(s.cfg.SlackClientID)},
		"client_secret": {strings.TrimSpace(s.cfg.SlackClientSecret)},
		"code":          {code},
		"redirect_uri":  {redirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.slackOAuthBase()+"/api/oauth.v2.access", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Slack token exchange failed (HTTP %d)", resp.StatusCode)
	}
	var out slackOAuthAccessResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("invalid Slack OAuth response")
	}
	if !out.OK {
		msg := strings.TrimSpace(out.Error)
		if msg == "" {
			msg = "unknown error"
		}
		return nil, fmt.Errorf("Slack OAuth error: %s", msg)
	}
	if strings.TrimSpace(out.IncomingWebhook.WebhookURL) == "" {
		return nil, fmt.Errorf("Slack OAuth response did not include an incoming webhook URL")
	}
	return &out, nil
}

func writeSlackOAuthResultPage(w http.ResponseWriter, status int, ok bool, title, detail string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	badge := "✓"
	color := "#2A9D8F"
	if !ok {
		badge = "✕"
		color = "#E63946"
	}
	fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s · furl hub</title></head>
<body style="margin:0;padding:40px 20px;background:#FBF7EE;color:#14213D;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;">
  <main style="max-width:480px;margin:48px auto;padding:28px;background:#FFFDF8;border:2.5px solid #14213D;border-radius:14px;box-shadow:5px 5px 0 #14213D;">
    <div style="display:inline-flex;align-items:center;justify-content:center;width:36px;height:36px;border-radius:999px;background:%s;color:#FFFDF8;font-weight:900;font-size:18px;border:2px solid #14213D;margin-bottom:14px;">%s</div>
    <h1 style="margin:0 0 8px;font-size:22px;">%s</h1>
    <p style="margin:0;color:#475569;font-size:14.5px;line-height:1.5;">%s</p>
  </main>
</body>
</html>`,
		html.EscapeString(title), color, badge, html.EscapeString(title), html.EscapeString(detail),
	)
}

func (s *Server) handleSlackOAuthCallback(w http.ResponseWriter, r *http.Request) {
	cookie, cerr := r.Cookie(slackOAuthStateCookieName)
	s.clearSlackOAuthStateCookie(w, r)

	if !s.slackEnabled() {
		http.Error(w, "Slack OAuth is not configured on this Hub", http.StatusNotFound)
		return
	}
	rawState := strings.TrimSpace(r.URL.Query().Get("state"))
	if cerr != nil || rawState == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(rawState)) != 1 {
		writeSlackOAuthResultPage(w, http.StatusBadRequest, false, "Invalid Slack OAuth state", "The OAuth session state did not match. Please restart Slack setup from furl.")
		return
	}
	flowID, nonce, hasDot := strings.Cut(rawState, ".")
	if !hasDot || flowID == "" || nonce == "" {
		writeSlackOAuthResultPage(w, http.StatusBadRequest, false, "Invalid Slack OAuth state", "The OAuth state token was malformed. Please restart Slack setup.")
		return
	}
	flow, err := s.db.GetSlackOAuthFlow(r.Context(), flowID)
	if err != nil {
		writeSlackOAuthResultPage(w, http.StatusBadRequest, false, "Slack OAuth expired", "This Slack authorization request was not found or expired. Please start again.")
		return
	}
	sessUser := userFromContext(r.Context())
	if sessUser == nil || sessUser.ID != flow.UserID {
		writeSlackOAuthResultPage(w, http.StatusForbidden, false, "Session mismatch", "Please stay signed in to the same Hub account while authorizing Slack.")
		return
	}
	claimed, err := s.db.ClaimSlackOAuthFlow(r.Context(), flow.ID, HashToken(nonce))
	if err != nil || !claimed {
		writeSlackOAuthResultPage(w, http.StatusBadRequest, false, "Slack OAuth expired", "This Slack authorization link has already been used or expired. Please start again.")
		return
	}

	rp, rerr := s.db.GetRepoByID(r.Context(), flow.RepoID)
	u, uerr := s.db.GetUserByID(r.Context(), flow.UserID)
	if rerr != nil || uerr != nil || u.SuspendedAt != nil {
		_ = s.db.FailSlackOAuthFlow(r.Context(), flow.ID, "repository or user is no longer available")
		writeSlackOAuthResultPage(w, http.StatusForbidden, false, "Authorization denied", "The repository or user is no longer active.")
		return
	}
	role, roleErr := s.db.EffectiveRole(r.Context(), rp, u)
	if roleErr != nil || !roleAtLeast(role, "admin") {
		_ = s.db.FailSlackOAuthFlow(r.Context(), flow.ID, "admin access required")
		writeSlackOAuthResultPage(w, http.StatusForbidden, false, "Admin access required", "You no longer have admin permissions on this repository.")
		return
	}

	finishErr := func(msg string) {
		_ = s.db.FailSlackOAuthFlow(r.Context(), flow.ID, msg)
		if flow.Mode == "web" {
			s.redirectSettings(w, r, rp, "err", msg)
			return
		}
		writeSlackOAuthResultPage(w, http.StatusBadRequest, false, "Slack connection failed", msg)
	}

	if slackErr := strings.TrimSpace(r.URL.Query().Get("error")); slackErr != "" {
		if len(slackErr) > 120 {
			slackErr = slackErr[:120]
		}
		finishErr("Slack authorization cancelled (" + slackErr + ")")
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		finishErr("Slack callback missing authorization code")
		return
	}

	exchCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	access, err := s.exchangeSlackOAuthCode(exchCtx, code, s.baseURL(r)+"/auth/slack/callback")
	if err != nil {
		finishErr(err.Error())
		return
	}

	channel := strings.TrimSpace(access.IncomingWebhook.Channel)
	teamName := strings.TrimSpace(access.Team.Name)
	integName := strings.TrimSpace(flow.Name)
	if integName == "" {
		integName = channel
	}
	if integName == "" {
		integName = "Slack"
	}

	integ, err := s.prepareIntegration(rp.ID, integrationInput{
		Kind:         "slack",
		Name:         integName,
		TargetURL:    access.IncomingWebhook.WebhookURL,
		Events:       flow.Events,
		BranchFilter: flow.BranchFilter,
	})
	if err != nil {
		finishErr(err.Error())
		return
	}
	created, err := s.db.CreateRepoIntegration(r.Context(), integ)
	if err != nil {
		finishErr("Could not save Slack integration")
		return
	}
	if _, cerr := s.db.CompleteSlackOAuthFlow(r.Context(), flow.ID, created.ID, channel, teamName); cerr != nil {
		finishErr("Could not finalize Slack OAuth flow")
		return
	}
	if flow.SendTest {
		tctx, tcancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer tcancel()
		_, _ = s.sendIntegrationTest(tctx, rp, created)
	}

	label := integName
	if teamName != "" && !strings.Contains(label, teamName) {
		label = fmt.Sprintf("%s (%s)", label, teamName)
	}
	if flow.Mode == "web" {
		s.redirectSettings(w, r, rp, "msg", "Connected Slack "+label)
		return
	}
	writeSlackOAuthResultPage(
		w, http.StatusOK, true,
		"Connected Slack "+label,
		fmt.Sprintf("Notifications for %s/%s are now wired to %s. You can close this tab and return to your terminal.", rp.OwnerHandle, rp.Name, label),
	)
}
