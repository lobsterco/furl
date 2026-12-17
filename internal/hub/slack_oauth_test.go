package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
	"github.com/lobsterco/furl/internal/store"
)

func TestSlackOAuthWebAndCLIEndToEndWithCSRFAndReplayProtection(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "slack-oauth-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}

	var exchangeCount int
	slackMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/oauth.v2.access" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		if r.FormValue("client_id") != "slack-client-123" || r.FormValue("client_secret") != "slack-secret-xyz" {
			http.Error(w, "bad client credentials", http.StatusUnauthorized)
			return
		}
		exchangeCount++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"team": map[string]any{
				"id":   "T123",
				"name": "Lobster Computer",
			},
			"incoming_webhook": map[string]any{
				"channel":    "#eng-alerts",
				"channel_id": "C123",
				"url":        "https://hooks.slack.com/services/T123/B456/secret789",
			},
		})
	}))
	t.Cleanup(slackMock.Close)

	srv, err := hub.New(hub.Config{
		DB:                 pg,
		ManagedStore:       blobRoot,
		SecretKey:          []byte("slack-oauth-test-secret-key-32b!"),
		InviteOnly:         true,
		SlackClientID:      "slack-client-123",
		SlackClientSecret:  "slack-secret-xyz",
		SlackOAuthEndpoint: slackMock.URL,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	env := &seed.Env{DB: pg, ManagedStore: blobRoot, BaseURL: ts.URL, PrimaryAdminHandle: "taylor", Now: time.Now().UTC()}
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		t.Fatalf("EnsureTeam: %v", err)
	}
	rb, err := env.RecreateRepo(ctx, team.Owner, "ocean", "Ocean repo", "private")
	if err != nil {
		t.Fatalf("RecreateRepo: %v", err)
	}
	ownerTok, oPre, oHash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: team.Owner.ID, Name: "owner", TokenPrefix: oPre, TokenHash: oHash, Scopes: "repo:write"}); err != nil {
		t.Fatalf("CreateAPIToken owner: %v", err)
	}
	aliceTok, aPre, aHash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: team.Alice.ID, Name: "alice", TokenPrefix: aPre, TokenHash: aHash, Scopes: "repo:write"}); err != nil {
		t.Fatalf("CreateAPIToken alice: %v", err)
	}
	scopedTok, sPre, sHash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: team.Owner.ID, Name: "scoped", TokenPrefix: sPre, TokenHash: sHash, Scopes: "repo:write", RepoID: rb.Repo.ID}); err != nil {
		t.Fatalf("CreateAPIToken scoped: %v", err)
	}
	sessTok, sessHash := hub.NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, team.Owner.ID, "test", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	ownerCookie := &http.Cookie{Name: "furl_hub_session", Value: sessTok}

	// 1. Non-admin and repo-scoped tokens cannot start Slack OAuth.
	if code, _ := tokenAPIRequest(t, noRedir, http.MethodPost, ts.URL+"/api/v1/repos/taylor/ocean/integrations/slack/oauth/start", aliceTok, nil); code != http.StatusNotFound && code != http.StatusForbidden {
		t.Fatalf("non-admin start = %d, want 403/404", code)
	}
	if code, _ := tokenAPIRequest(t, noRedir, http.MethodPost, ts.URL+"/api/v1/repos/taylor/ocean/integrations/slack/oauth/start", scopedTok, nil); code != http.StatusForbidden {
		t.Fatalf("repo-scoped start = %d, want 403", code)
	}

	// 2. CLI OAuth flow: start -> browser /auth/slack/start -> CSRF reject -> valid callback -> replay reject -> poll completed.
	sendTestFalse := false
	code, startBody := tokenAPIRequest(t, noRedir, http.MethodPost, ts.URL+"/api/v1/repos/taylor/ocean/integrations/slack/oauth/start", ownerTok, map[string]any{
		"events":        []string{"push", "pull_request"},
		"branch_filter": "main",
		"send_test":     &sendTestFalse,
	})
	if code != http.StatusCreated {
		t.Fatalf("POST slack oauth start = %d: %s", code, string(startBody))
	}
	var started struct {
		OAuthEnabled bool   `json:"oauth_enabled"`
		FlowID       string `json:"flow_id"`
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := json.Unmarshal(startBody, &started); err != nil || !started.OAuthEnabled || started.FlowID == "" {
		t.Fatalf("unexpected start response: %s", string(startBody))
	}

	aliceSessTok, aliceSessHash := hub.NewSessionToken()
	if err := pg.CreateSession(ctx, aliceSessHash, team.Alice.ID, "test", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession alice: %v", err)
	}
	aliceCookie := &http.Cookie{Name: "furl_hub_session", Value: aliceSessTok}

	// Unauthenticated /auth/slack/start redirects to /login?next=... without setting state cookie.
	unauthStart, err := noRedir.Get(started.AuthorizeURL)
	if err != nil {
		t.Fatalf("unauth GET authorize_url: %v", err)
	}
	_ = unauthStart.Body.Close()
	if unauthStart.StatusCode != http.StatusSeeOther || !strings.HasPrefix(unauthStart.Header.Get("Location"), "/login?next=") {
		t.Fatalf("unauth GET authorize_url = (%d, %q), want 303 /login?next=...", unauthStart.StatusCode, unauthStart.Header.Get("Location"))
	}

	// Wrong-user /auth/slack/start is rejected with 403 (prevents flow hijacking).
	wrongStartReq, _ := http.NewRequest(http.MethodGet, started.AuthorizeURL, nil)
	wrongStartReq.AddCookie(aliceCookie)
	wrongStartResp, err := noRedir.Do(wrongStartReq)
	if err != nil {
		t.Fatalf("wrong-user GET authorize_url: %v", err)
	}
	_ = wrongStartResp.Body.Close()
	if wrongStartResp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong-user GET authorize_url = %d, want 403", wrongStartResp.StatusCode)
	}

	// Authenticated owner visits authorize_url -> sets HttpOnly state cookie and redirects to Slack.
	startReq, _ := http.NewRequest(http.MethodGet, started.AuthorizeURL, nil)
	startReq.AddCookie(ownerCookie)
	startResp, err := noRedir.Do(startReq)
	if err != nil {
		t.Fatalf("GET authorize_url: %v", err)
	}
	_ = startResp.Body.Close()
	if startResp.StatusCode != http.StatusFound {
		t.Fatalf("GET authorize_url = %d, want 302", startResp.StatusCode)
	}
	loc, err := url.Parse(startResp.Header.Get("Location"))
	if err != nil || loc.Path != "/oauth/v2/authorize" || loc.Query().Get("scope") != "incoming-webhook" {
		t.Fatalf("unexpected Slack authorize redirect: %q", startResp.Header.Get("Location"))
	}
	stateParam := loc.Query().Get("state")
	var stateCookie *http.Cookie
	for _, c := range startResp.Cookies() {
		if c.Name == "furl_hub_slack_oauth_state" {
			stateCookie = c
		}
	}
	if stateCookie == nil || !stateCookie.HttpOnly || stateCookie.Value != stateParam {
		t.Fatalf("missing or invalid state cookie: %+v", stateCookie)
	}

	// CSRF guard: callback without state cookie MUST fail with 400 and not consume the flow.
	csrfReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/auth/slack/callback?code=abc&state="+url.QueryEscape(stateParam), nil)
	csrfReq.AddCookie(ownerCookie)
	csrfResp, err := noRedir.Do(csrfReq)
	if err != nil {
		t.Fatalf("CSRF callback: %v", err)
	}
	_ = csrfResp.Body.Close()
	if csrfResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("CSRF callback without cookie = %d, want 400", csrfResp.StatusCode)
	}

	// Session binding guard: callback without matching Hub session cookie MUST fail with 403.
	noSessReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/auth/slack/callback?code=validcode&state="+url.QueryEscape(stateParam), nil)
	noSessReq.AddCookie(stateCookie)
	noSessResp, err := noRedir.Do(noSessReq)
	if err != nil {
		t.Fatalf("no-session callback: %v", err)
	}
	_ = noSessResp.Body.Close()
	if noSessResp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-session callback = %d, want 403", noSessResp.StatusCode)
	}

	// Valid callback with both owner session cookie AND state cookie completes flow and creates Slack integration.
	cbReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/auth/slack/callback?code=validcode&state="+url.QueryEscape(stateParam), nil)
	cbReq.AddCookie(ownerCookie)
	cbReq.AddCookie(stateCookie)
	cbResp, err := noRedir.Do(cbReq)
	if err != nil {
		t.Fatalf("valid callback: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("valid CLI callback = %d, want 200", cbResp.StatusCode)
	}

	// Replay guard: second callback with same cookies MUST fail with 400 and not duplicate integration.
	replayReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/auth/slack/callback?code=validcode&state="+url.QueryEscape(stateParam), nil)
	replayReq.AddCookie(ownerCookie)
	replayReq.AddCookie(stateCookie)
	replayResp, err := noRedir.Do(replayReq)
	if err != nil {
		t.Fatalf("replay callback: %v", err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("replay callback = %d, want 400", replayResp.StatusCode)
	}
	if exchangeCount != 1 {
		t.Fatalf("Slack token exchange called %d times, want 1", exchangeCount)
	}

	// Web connect requires POST + same-origin (GET rejected with 405; POST returns 200 meta-refresh interstitial).
	getConnReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/ocean/settings/integrations/slack/connect", nil)
	getConnReq.AddCookie(ownerCookie)
	getConnResp, err := noRedir.Do(getConnReq)
	if err != nil {
		t.Fatalf("GET web connect: %v", err)
	}
	_ = getConnResp.Body.Close()
	if getConnResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET web connect = %d, want 405", getConnResp.StatusCode)
	}
	postConnReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/ocean/settings/integrations/slack/connect", nil)
	postConnReq.Header.Set("Origin", ts.URL)
	postConnReq.AddCookie(ownerCookie)
	postConnResp, err := noRedir.Do(postConnReq)
	if err != nil {
		t.Fatalf("POST web connect: %v", err)
	}
	_ = postConnResp.Body.Close()
	if postConnResp.StatusCode != http.StatusOK {
		t.Fatalf("POST web connect = %d, want 200 meta-refresh interstitial", postConnResp.StatusCode)
	}
	var webStateCookie *http.Cookie
	for _, c := range postConnResp.Cookies() {
		if c.Name == "furl_hub_slack_oauth_state" {
			webStateCookie = c
		}
	}
	if webStateCookie == nil {
		t.Fatal("POST web connect missing state cookie")
	}
	// Slack access_denied on web flow redirects back to settings with error message cleanly.
	cancelWebReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/auth/slack/callback?error=access_denied&state="+url.QueryEscape(webStateCookie.Value), nil)
	cancelWebReq.AddCookie(ownerCookie)
	cancelWebReq.AddCookie(webStateCookie)
	cancelWebResp, err := noRedir.Do(cancelWebReq)
	if err != nil {
		t.Fatalf("web access_denied callback: %v", err)
	}
	_ = cancelWebResp.Body.Close()
	if cancelWebResp.StatusCode != http.StatusSeeOther || !strings.Contains(cancelWebResp.Header.Get("Location"), "/taylor/ocean/settings?err=") {
		t.Fatalf("web access_denied = (%d, %q), want 303 settings?err=...", cancelWebResp.StatusCode, cancelWebResp.Header.Get("Location"))
	}

	// Poll returns completed with channel, team, and created integration_id.
	code, pollBody := tokenAPIRequest(t, noRedir, http.MethodGet, ts.URL+"/api/v1/repos/taylor/ocean/integrations/slack/oauth/poll/"+started.FlowID, ownerTok, nil)
	if code != http.StatusOK || !strings.Contains(string(pollBody), `"status":"completed"`) || !strings.Contains(string(pollBody), `"channel":"#eng-alerts"`) || !strings.Contains(string(pollBody), `"team":"Lobster Computer"`) {
		t.Fatalf("poll completed = %d: %s", code, string(pollBody))
	}

	// Settings page displays "Add to Slack ->" button and the newly created #eng-alerts integration.
	settingsResp, settingsHTML := getBody(t, noRedir, ts.URL+"/taylor/ocean/settings", ownerCookie)
	if settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings = %d, want 200", settingsResp.StatusCode)
	}
	for _, want := range []string{"Add to Slack →", "#eng-alerts", "hooks.slack.com/services/T123/B456/secret789"} {
		if !strings.Contains(settingsHTML, want) {
			t.Fatalf("settings HTML missing %q", want)
		}
	}

	// 3. Hub without Slack OAuth configured returns oauth_enabled=false cleanly.
	unconfSrv, err := hub.New(hub.Config{DB: pg, ManagedStore: blobRoot, SecretKey: []byte("slack-oauth-test-secret-key-32b!")})
	if err != nil {
		t.Fatalf("hub.New unconfigured: %v", err)
	}
	unconfTS := httptest.NewServer(unconfSrv)
	t.Cleanup(unconfTS.Close)
	code, unconfBody := tokenAPIRequest(t, noRedir, http.MethodPost, unconfTS.URL+"/api/v1/repos/taylor/ocean/integrations/slack/oauth/start", ownerTok, nil)
	if code != http.StatusOK || !strings.Contains(string(unconfBody), `"oauth_enabled":false`) {
		t.Fatalf("unconfigured start = %d: %s", code, string(unconfBody))
	}
}
