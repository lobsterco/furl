package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/view"
)

func TestBuildGitHubDispatchPayloadCapsClientPayloadProps(t *testing.T) {
	if err := validateGitHubRepoSlug("taylor/furl-ci"); err != nil {
		t.Fatalf("valid slug rejected: %v", err)
	}
	for _, bad := range []string{"", "noslash", "owner/../evil", "../x/y", "a/b/c", "owner/repo with space"} {
		if err := validateGitHubRepoSlug(bad); err == nil {
			t.Fatalf("validateGitHubRepoSlug(%q) unexpectedly succeeded", bad)
		}
	}

	rp := &db.Repo{OwnerHandle: "taylor", Name: "reef"}
	raw, err := buildGitHubDispatchPayload("https://hub.example.test/", rp, "pull_request", "opened", map[string]any{
		"number":      7,
		"title":       "Ship it",
		"head_branch": "feat/ci",
		"base_branch": "main",
		"snapshot":    "abcdef123456",
		"sender":      "taylor",
		"branch":      "feat/ci",
		"extra":       "ignored",
	})
	if err != nil {
		t.Fatalf("buildGitHubDispatchPayload: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("payload not JSON: %v", err)
	}
	if payload["event_type"] != "furl.pull_request" {
		t.Fatalf("event_type = %v", payload["event_type"])
	}
	cp, ok := payload["client_payload"].(map[string]any)
	if !ok {
		t.Fatalf("client_payload not object: %T", payload["client_payload"])
	}
	if len(cp) > 10 {
		t.Fatalf("client_payload has %d keys (>10): %+v", len(cp), cp)
	}
	want := map[string]any{
		"event":       "pull_request",
		"action":      "opened",
		"repo":        "taylor/reef",
		"hub_url":     "https://hub.example.test",
		"branch":      "feat/ci",
		"base_branch": "main",
		"snapshot":    "abcdef123456",
		"pr_number":   float64(7),
		"status_url":  "https://hub.example.test/api/v1/repos/taylor/reef/statuses/abcdef123456",
		"sender":      "taylor",
	}
	for k, v := range want {
		if cp[k] != v {
			t.Fatalf("client_payload[%q] = %#v, want %#v (all=%+v)", k, cp[k], v, cp)
		}
	}
	if _, exists := cp["extra"]; exists {
		t.Fatalf("client_payload leaked extra key: %+v", cp)
	}
	if _, exists := cp["title"]; exists {
		t.Fatalf("client_payload leaked title key: %+v", cp)
	}

	// Minimal payload still omits empty optional fields and stays <=10 keys.
	minRaw, err := buildGitHubDispatchPayload("https://hub.example.test", rp, "test", "test", map[string]any{})
	if err != nil {
		t.Fatalf("buildGitHubDispatchPayload minimal: %v", err)
	}
	var minPayload struct {
		EventType     string         `json:"event_type"`
		ClientPayload map[string]any `json:"client_payload"`
	}
	if err := json.Unmarshal(minRaw, &minPayload); err != nil {
		t.Fatalf("minimal payload JSON: %v", err)
	}
	if minPayload.EventType != "furl.test" || len(minPayload.ClientPayload) > 10 {
		t.Fatalf("unexpected minimal payload: %s", string(minRaw))
	}
	for _, k := range []string{"base_branch", "pr_number", "status_url", "sender"} {
		if _, exists := minPayload.ClientPayload[k]; exists {
			t.Fatalf("minimal payload unexpectedly included %q: %s", k, string(minRaw))
		}
	}
}

type ghDispatchCapture struct {
	Header http.Header
	Body   []byte
}

type ghDispatchRecorder struct {
	mu       sync.Mutex
	captures []ghDispatchCapture
}

func (r *ghDispatchRecorder) handle(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	r.mu.Lock()
	r.captures = append(r.captures, ghDispatchCapture{Header: req.Header.Clone(), Body: body})
	r.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (r *ghDispatchRecorder) snapshot() []ghDispatchCapture {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]ghDispatchCapture, len(r.captures))
	copy(out, r.captures)
	return out
}

func (r *ghDispatchRecorder) waitFor(t *testing.T, desc string, match func(ghDispatchCapture) bool) ghDispatchCapture {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, c := range r.snapshot() {
			if match(c) {
				return c
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for GitHub dispatch %s (captured %d)", desc, len(r.snapshot()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestGitHubActionsIntegrationAPIRESTAndDispatch(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "gha-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	recorder := &ghDispatchRecorder{}
	ghTS := httptest.NewServer(http.HandlerFunc(recorder.handle))
	t.Cleanup(ghTS.Close)

	secretKey := []byte("gha-test-secret-key-32-bytes!!!!!")
	srv, err := New(Config{
		DB:                  pg,
		ManagedStore:        blobRoot,
		SecretKey:           secretKey,
		BaseURL:             "https://hub.example.test",
		WebhookURLValidator: func(string) error { return nil },
		WebhookHTTPClient:   &http.Client{Timeout: 5 * time.Second},
		GitHubAPIBaseURL:    ghTS.URL,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	pwHash, _ := HashPassword("password1234")
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	alice, err := pg.CreateUser(ctx, db.CreateUserParams{Handle: "alice", Email: "alice@example.com", EmailVerified: true, PasswordHash: pwHash})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: owner.ID, Name: "reef", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if err := pg.UpdateRepoSettings(ctx, rp.ID, "", "private", "main", "https://legacy.example.test/hook"); err != nil {
		t.Fatalf("UpdateRepoSettings: %v", err)
	}
	if err := pg.UpdateRepoWebhookSecret(ctx, rp.ID, "legacy-secret"); err != nil {
		t.Fatalf("UpdateRepoWebhookSecret: %v", err)
	}
	if err := pg.UpsertCollaborator(ctx, rp.ID, alice.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator: %v", err)
	}
	adminTok, adminPrefix, adminHash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: owner.ID, Name: "cli", TokenPrefix: adminPrefix, TokenHash: adminHash}); err != nil {
		t.Fatalf("CreateAPIToken admin: %v", err)
	}
	writeTok, writePrefix, writeHash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: alice.ID, Name: "cli", TokenPrefix: writePrefix, TokenHash: writeHash}); err != nil {
		t.Fatalf("CreateAPIToken alice: %v", err)
	}
	sess, sessHash := NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, owner.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sess}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	integrationsURL := ts.URL + "/api/v1/repos/taylor/reef/integrations"
	status, body := apiJSONRequest(t, ts.Client(), http.MethodGet, integrationsURL, adminTok, nil)
	if status != http.StatusOK {
		t.Fatalf("GET integrations = %d: %s", status, string(body))
	}
	var listResp struct {
		Integrations []maskedRepoIntegration `json:"integrations"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil || len(listResp.Integrations) != 0 {
		t.Fatalf("initial integrations = %s (err=%v)", string(body), err)
	}
	// Non-admin write collaborators cannot manage integrations.
	if status, _ := apiJSONRequest(t, ts.Client(), http.MethodGet, integrationsURL, writeTok, nil); status != http.StatusForbidden {
		t.Fatalf("non-admin GET integrations = %d, want 403", status)
	}
	if status, _ := apiJSONRequest(t, ts.Client(), http.MethodPost, integrationsURL, writeTok, map[string]any{
		"kind": "github_actions", "github_repo": "taylor/furl-ci", "secret": "pat_x",
	}); status != http.StatusForbidden {
		t.Fatalf("non-admin POST integrations = %d, want 403", status)
	}

	// Validation rejects traversal slugs and missing PATs.
	if status, _ := apiJSONRequest(t, ts.Client(), http.MethodPost, integrationsURL, adminTok, map[string]any{
		"kind": "github_actions", "github_repo": "taylor/../evil", "secret": "pat_x",
	}); status != http.StatusBadRequest {
		t.Fatalf("POST traversal slug = %d, want 400", status)
	}
	if status, _ := apiJSONRequest(t, ts.Client(), http.MethodPost, integrationsURL, adminTok, map[string]any{
		"kind": "github_actions", "github_repo": "taylor/furl-ci",
	}); status != http.StatusBadRequest {
		t.Fatalf("POST missing secret = %d, want 400", status)
	}

	const pat = "github_pat_test_secret_123"
	status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, integrationsURL, adminTok, map[string]any{
		"kind":          "github_actions",
		"name":          "CI",
		"github_repo":   "taylor/furl-ci",
		"secret":        pat,
		"branch_filter": "main",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST integration = %d: %s", status, string(body))
	}
	if strings.Contains(string(body), pat) || strings.Contains(string(body), "secret_enc") {
		t.Fatalf("POST integration leaked secret: %s", string(body))
	}
	var created maskedRepoIntegration
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode created integration: %v (%s)", err, string(body))
	}
	wantTarget := ghTS.URL + "/repos/taylor/furl-ci/dispatches"
	if created.ID == "" || created.Kind != "github_actions" || created.TargetURL != wantTarget || !created.HasSecret || !created.Enabled {
		t.Fatalf("unexpected created integration: %+v", created)
	}
	if created.BranchFilter != "main" || len(created.Events) != 2 || created.Events[0] != "push" || created.Events[1] != "pull_request" {
		t.Fatalf("unexpected events/filter: %+v (want push,pull_request)", created)
	}

	integs, err := pg.ListRepoIntegrations(ctx, rp.ID)
	if err != nil || len(integs) != 1 {
		t.Fatalf("ListRepoIntegrations = (%+v, %v)", integs, err)
	}
	integ := integs[0]
	if !strings.HasPrefix(integ.SecretEnc, "enc:v1:") || strings.Contains(integ.SecretEnc, pat) {
		t.Fatalf("PAT not sealed: %q", integ.SecretEnc)
	}
	if plain, err := OpenSecret(secretKey, integ.SecretEnc); err != nil || plain != pat {
		t.Fatalf("OpenSecret(PAT) = (%q, %v)", plain, err)
	}

	status, body = apiJSONRequest(t, ts.Client(), http.MethodGet, integrationsURL, adminTok, nil)
	if status != http.StatusOK {
		t.Fatalf("GET integrations after create = %d: %s", status, string(body))
	}
	if strings.Contains(string(body), pat) || strings.Contains(string(body), "secret_enc") {
		t.Fatalf("GET integrations leaked secret: %s", string(body))
	}
	if err := json.Unmarshal(body, &listResp); err != nil || len(listResp.Integrations) != 1 || !listResp.Integrations[0].HasSecret {
		t.Fatalf("GET integrations list = %s (err=%v)", string(body), err)
	}

	// Synchronous Test endpoint sends a furl.test repository_dispatch with Bearer auth.
	status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, integrationsURL+"/"+integ.ID+"/test", adminTok, nil)
	if status != http.StatusOK {
		t.Fatalf("POST test = %d: %s", status, string(body))
	}
	var testResp struct {
		ID         string `json:"id"`
		StatusCode int    `json:"status_code"`
		ErrorText  string `json:"error_text"`
		DurationMS int64  `json:"duration_ms"`
	}
	if err := json.Unmarshal(body, &testResp); err != nil {
		t.Fatalf("decode test response: %v (%s)", err, string(body))
	}
	if testResp.ID == "" || testResp.StatusCode != http.StatusNoContent || testResp.ErrorText != "" {
		t.Fatalf("unexpected test response: %+v", testResp)
	}
	testCap := recorder.waitFor(t, "furl.test", func(c ghDispatchCapture) bool {
		var m map[string]any
		return json.Unmarshal(c.Body, &m) == nil && m["event_type"] == "furl.test"
	})
	assertGitHubDispatchHeaders(t, testCap, pat)
	testPayload := decodePayloadMap(t, testCap.Body)
	if cp, _ := testPayload["client_payload"].(map[string]any); len(cp) > 10 {
		t.Fatalf("test client_payload > 10 keys: %+v", cp)
	}
	waitWebhookDelivery(t, pg, rp.ID, "github_actions test delivery", func(d db.WebhookDelivery) bool {
		return d.EventType == "test" && d.IntegrationID == integ.ID && d.Kind == "github_actions" && d.StatusCode == http.StatusNoContent
	})

	// Repository events dispatch furl.<event> with <=10 client_payload keys.
	srv.emitWebhook(rp, "pull_request", "opened", map[string]any{
		"number":      7,
		"title":       "Ship CI",
		"head_branch": "feat/ci",
		"base_branch": "main",
		"snapshot":    "abcdef123456",
		"sender":      "taylor",
	})
	evCap := recorder.waitFor(t, "furl.pull_request", func(c ghDispatchCapture) bool {
		var m map[string]any
		return json.Unmarshal(c.Body, &m) == nil && m["event_type"] == "furl.pull_request"
	})
	assertGitHubDispatchHeaders(t, evCap, pat)
	evPayload := decodePayloadMap(t, evCap.Body)
	cp, _ := evPayload["client_payload"].(map[string]any)
	if len(cp) > 10 || cp["pr_number"] != float64(7) || cp["branch"] != "feat/ci" || cp["base_branch"] != "main" {
		t.Fatalf("unexpected pull_request client_payload: %+v", cp)
	}
	// End-to-end verification: POSTing a status payload directly to the
	// dispatched client_payload.status_url succeeds with HTTP 200 and records
	// the commit status on Hub.
	dispatchedStatusURL, _ := cp["status_url"].(string)
	wantStatusURL := "https://hub.example.test/api/v1/repos/taylor/reef/statuses/abcdef123456"
	if dispatchedStatusURL != wantStatusURL {
		t.Fatalf("dispatched status_url = %q, want %q", dispatchedStatusURL, wantStatusURL)
	}
	liveStatusURL := strings.Replace(dispatchedStatusURL, "https://hub.example.test", ts.URL, 1)
	stCode, stBody := apiJSONRequest(t, ts.Client(), http.MethodPost, liveStatusURL, adminTok, map[string]string{
		"context":     "github-actions",
		"state":       "success",
		"description": "GitHub Actions CI passed",
		"target_url":  "https://github.com/taylor/furl-ci/actions/runs/123",
	})
	if stCode != http.StatusOK {
		t.Fatalf("POST dispatched status_url = %d: %s", stCode, string(stBody))
	}
	recordedStatuses, err := pg.ListCommitStatuses(ctx, rp.ID, "abcdef123456")
	if err != nil || len(recordedStatuses) != 1 || recordedStatuses[0].State != "success" || recordedStatuses[0].Context != "github-actions" {
		t.Fatalf("ListCommitStatuses after POST to status_url = (%+v, %v)", recordedStatuses, err)
	}
	waitWebhookDelivery(t, pg, rp.ID, "github_actions PR delivery", func(d db.WebhookDelivery) bool {
		return d.EventType == "pull_request" && d.IntegrationID == integ.ID && d.Kind == "github_actions" && d.StatusCode == http.StatusNoContent
	})

	// Settings page points to CLI one-liners, shows github_actions pill, never leaks PAT.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/settings", nil)
	req.AddCookie(cookie)
	settingsResp, err := ts.Client().Do(req)
	if err != nil || settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings = (%v, %v)", settingsResp, err)
	}
	settingsBody, _ := io.ReadAll(settingsResp.Body)
	_ = settingsResp.Body.Close()
	settingsHTML := string(settingsBody)
	for _, want := range []string{
		"GitHub Actions / Blacksmith CI",
		"furl hub ci setup --github owner/furl-ci --runner blacksmith-4vcpu-ubuntu-2404",
		"furl hub mirror setup --github owner/repo",
		"github_actions",
	} {
		if !strings.Contains(settingsHTML, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if strings.Contains(settingsHTML, pat) || strings.Contains(settingsHTML, integ.SecretEnc) {
		t.Fatalf("settings page leaked GitHub PAT")
	}

	// Replay uses the live integration's PAT and never legacy HMAC signing.
	testDel := waitWebhookDelivery(t, pg, rp.ID, "stored test delivery", func(d db.WebhookDelivery) bool {
		return d.EventType == "test" && d.IntegrationID == integ.ID && d.Kind == "github_actions"
	})
	beforeReplay := len(recorder.snapshot())
	resp := postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/webhooks/"+testDel.ID+"/replay", cookie, nil)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Replayed") {
		t.Fatalf("replay redirect = %q", loc)
	}
	replayCap := recorder.waitFor(t, "replayed furl.test", func(c ghDispatchCapture) bool {
		var m map[string]any
		return len(recorder.snapshot()) > beforeReplay && json.Unmarshal(c.Body, &m) == nil && m["event_type"] == "furl.test" && c.Header.Get("Authorization") == "Bearer "+pat
	})
	assertGitHubDispatchHeaders(t, replayCap, pat)

	// Delete integration via REST API, then replay must fail closed (no outbound POST).
	status, body = apiJSONRequest(t, ts.Client(), http.MethodDelete, integrationsURL+"/"+integ.ID, adminTok, nil)
	if status != http.StatusNoContent {
		t.Fatalf("DELETE integration = %d: %s", status, string(body))
	}
	if status, _ := apiJSONRequest(t, ts.Client(), http.MethodDelete, integrationsURL+"/"+integ.ID, adminTok, nil); status != http.StatusNotFound {
		t.Fatalf("DELETE missing integration = %d, want 404", status)
	}
	beforeFailClosed := len(recorder.snapshot())
	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/webhooks/"+testDel.ID+"/replay", cookie, nil)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=") || !strings.Contains(loc, "no+longer+exists") {
		t.Fatalf("replay after delete redirect = %q, want err", loc)
	}
	time.Sleep(60 * time.Millisecond)
	if got := len(recorder.snapshot()); got != beforeFailClosed {
		t.Fatalf("replay after delete sent %d unexpected dispatches", got-beforeFailClosed)
	}
	// A github_actions delivery with no integration id must never fall back to legacy secret or unauth send.
	badDel := &db.WebhookDelivery{
		ID:          "whd_orphan",
		RepoID:      rp.ID,
		Kind:        "github_actions",
		EventType:   "test",
		TargetURL:   ghTS.URL + "/repos/taylor/furl-ci/dispatches",
		PayloadJSON: `{"event_type":"furl.test","client_payload":{"event":"test"}}`,
	}
	if _, err := srv.replayWebhook(ctx, rp, badDel); err == nil {
		t.Fatalf("replayWebhook accepted github_actions delivery without integration id")
	}
	if got := len(recorder.snapshot()); got != beforeFailClosed {
		t.Fatalf("orphan github_actions replay sent %d dispatches", got-beforeFailClosed)
	}
}

func assertGitHubDispatchHeaders(t *testing.T, c ghDispatchCapture, pat string) {
	t.Helper()
	if got := c.Header.Get("Authorization"); got != "Bearer "+pat {
		t.Fatalf("Authorization = %q, want Bearer PAT", got)
	}
	if got := c.Header.Get("Accept"); got != "application/vnd.github+json" {
		t.Fatalf("Accept = %q", got)
	}
	if got := c.Header.Get("X-GitHub-Api-Version"); got != "2022-11-28" {
		t.Fatalf("X-GitHub-Api-Version = %q", got)
	}
	if got := c.Header.Get("User-Agent"); got != webhookUserAgent {
		t.Fatalf("User-Agent = %q", got)
	}
	if got := c.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := c.Header.Get("X-Furl-Signature-256"); got != "" {
		t.Fatalf("github_actions dispatch sent X-Furl-Signature-256 = %q", got)
	}
}

func decodePayloadMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode payload: %v (%s)", err, body)
	}
	return m
}

func TestRequireCIAloneBlocksDirectPush(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "ci-push-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("ci-push-test-secret-key-32-bytes!!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	pwHash, _ := HashPassword("password1234")
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: owner.ID, Name: "cipush", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	tok, prefix, hash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: owner.ID, Name: "cli", TokenPrefix: prefix, TokenHash: hash}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	sess, sessHash := NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, owner.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sess}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	t.Setenv("FURL_HUB_TOKEN", tok)
	dir := filepath.Join(t.TempDir(), "cipush")
	r, err := repo.Init(dir, ts.URL+"/taylor/cipush", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# CI Push\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if _, err := r.Commit(ctx, "initial", map[string]string{}, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}

	// A rule with require_ci=true but require_pr=false must still block direct pushes.
	if _, err := pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:    rp.ID,
		Pattern:   "main",
		RequirePR: false,
		RequireCI: true,
	}); err != nil {
		t.Fatalf("UpsertBranchRule: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "more.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatalf("write more.txt: %v", err)
	}
	if _, err := r.Commit(ctx, "direct change", map[string]string{}, false); err != nil {
		t.Fatalf("Commit direct change: %v", err)
	}
	if err := r.Push(ctx); err == nil {
		t.Fatalf("direct push to RequireCI branch succeeded, want rejection")
	} else if !strings.Contains(err.Error(), "direct pushes are disabled") {
		t.Fatalf("direct push error = %v, want direct pushes are disabled", err)
	}

	// Saving a rule via the web form with only require_ci=on also sets require_pr.
	resp := postFormNoRedirect(t, noRedir, ts.URL+"/taylor/cipush/settings/branches", cookie, url.Values{
		"pattern":    {"release/*"},
		"require_ci": {"on"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST settings/branches = %d, want 303", resp.StatusCode)
	}
	rules, err := pg.ListBranchRules(ctx, rp.ID)
	if err != nil {
		t.Fatalf("ListBranchRules: %v", err)
	}
	found := false
	for _, rule := range rules {
		if rule.Pattern == "release/*" {
			found = true
			if !rule.RequireCI || !rule.RequirePR {
				t.Fatalf("saved rule = %+v, want RequireCI=true RequirePR=true", rule)
			}
		}
	}
	if !found {
		t.Fatalf("release/* rule not saved; rules = %+v", rules)
	}
}

func TestRequireCIBranchProtectionBlocksWebAndAPIMerge(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "ci-gate-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("ci-gate-test-secret-key-32-bytes!!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	pwHash, _ := HashPassword("password1234")
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: owner.ID, Name: "gated", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	tok, prefix, hash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: owner.ID, Name: "cli", TokenPrefix: prefix, TokenHash: hash}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	sess, sessHash := NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, owner.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sess}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Web form saves require_ci and settings renders checkbox + badge.
	resp := postFormNoRedirect(t, noRedir, ts.URL+"/taylor/gated/settings/branches", cookie, url.Values{
		"pattern":    {"main"},
		"require_pr": {"on"},
		"require_ci": {"on"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST settings/branches = %d", resp.StatusCode)
	}
	rules, err := pg.ListBranchRules(ctx, rp.ID)
	if err != nil || len(rules) != 1 || !rules[0].RequireCI || !rules[0].RequirePR {
		t.Fatalf("saved branch rule = %+v (err=%v)", rules, err)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/gated/settings", nil)
	req.AddCookie(cookie)
	settingsResp, err := ts.Client().Do(req)
	if err != nil || settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings = (%v, %v)", settingsResp, err)
	}
	settingsBody, _ := io.ReadAll(settingsResp.Body)
	_ = settingsResp.Body.Close()
	for _, want := range []string{"Require passing CI status checks before merging PRs", "name=\"require_ci\"", "require CI"} {
		if !strings.Contains(string(settingsBody), want) {
			t.Fatalf("settings page missing %q", want)
		}
	}

	t.Setenv("FURL_HUB_TOKEN", tok)
	dir := filepath.Join(t.TempDir(), "gated")
	r, err := repo.Init(dir, ts.URL+"/taylor/gated", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Gated\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if _, err := r.Commit(ctx, "initial", map[string]string{}, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}
	for _, branch := range []string{"feat-ci-1", "feat-ci-2"} {
		if _, err := r.Fork(ctx, branch, "main", "", true, view.FullSpec()); err != nil {
			t.Fatalf("Fork %s: %v", branch, err)
		}
		if err := os.WriteFile(filepath.Join(dir, branch+".txt"), []byte(branch+"\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", branch, err)
		}
		if _, err := r.Commit(ctx, "work on "+branch, map[string]string{}, false); err != nil {
			t.Fatalf("Commit %s: %v", branch, err)
		}
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push %s: %v", branch, err)
		}
	}
	for _, spec := range []struct{ title, head string }{{"CI PR 1", "feat-ci-1"}, {"CI PR 2", "feat-ci-2"}} {
		if status, body := apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/gated/pulls", tok, map[string]string{
			"title": spec.title, "head_branch": spec.head, "base_branch": "main",
		}); status != http.StatusCreated {
			t.Fatalf("create PR %s = %d: %s", spec.head, status, string(body))
		}
	}
	pr1, err := pg.GetPullRequestByNumber(ctx, rp.ID, 1)
	if err != nil {
		t.Fatalf("GetPullRequest 1: %v", err)
	}
	pr2, err := pg.GetPullRequestByNumber(ctx, rp.ID, 2)
	if err != nil {
		t.Fatalf("GetPullRequest 2: %v", err)
	}
	if pr1.HeadSnapshot == "" || pr2.HeadSnapshot == "" {
		t.Fatalf("missing head snapshots: %+v %+v", pr1, pr2)
	}

	apiMerge := func(number int) (int, string) {
		status, raw := apiJSONRequest(t, ts.Client(), http.MethodPost, fmt.Sprintf("%s/api/v1/repos/taylor/gated/pulls/%d/merge", ts.URL, number), tok, nil)
		var er struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &er)
		return status, er.Error
	}
	webMerge := func(number int) string {
		resp := postFormNoRedirect(t, noRedir, fmt.Sprintf("%s/taylor/gated/pull/%d/merge", ts.URL, number), cookie, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("web merge PR %d = %d, want 303", number, resp.StatusCode)
		}
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if msg := loc.Query().Get("msg"); msg != "" {
			return ""
		}
		return loc.Query().Get("err")
	}
	setStatus := func(snap, state string) {
		if status, body := apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/gated/statuses/"+snap, tok, map[string]string{
			"context": "furl-ci", "state": state, "description": "ci " + state,
		}); status != http.StatusOK {
			t.Fatalf("POST status %s = %d: %s", state, status, string(body))
		}
	}
	detailHTML := func(number int) string {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/taylor/gated/pull/%d", ts.URL, number), nil)
		req.AddCookie(cookie)
		resp, err := ts.Client().Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET PR %d detail = (%v, %v)", number, resp, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return string(b)
	}

	// 1. Missing CI blocks Web + API merges and renders the blocked gate.
	if status, errMsg := apiMerge(1); status != http.StatusConflict || !strings.Contains(errMsg, `"main"`) || !strings.Contains(errMsg, "missing") {
		t.Fatalf("API merge missing CI = %d %q, want 409 main/missing", status, errMsg)
	}
	if errMsg := webMerge(1); !strings.Contains(errMsg, `"main"`) || !strings.Contains(errMsg, "missing") {
		t.Fatalf("web merge missing CI err = %q, want main/missing", errMsg)
	}
	pr1HTML := detailHTML(1)
	if !strings.Contains(pr1HTML, "CI required") || !strings.Contains(pr1HTML, "missing") || !strings.Contains(pr1HTML, "disabled") {
		t.Fatalf("PR detail missing blocked CI gate UI")
	}

	// 2. Pending blocks merges.
	setStatus(pr1.HeadSnapshot, "pending")
	if status, errMsg := apiMerge(1); status != http.StatusConflict || !strings.Contains(errMsg, "pending") {
		t.Fatalf("API merge pending CI = %d %q, want 409 pending", status, errMsg)
	}
	if errMsg := webMerge(1); !strings.Contains(errMsg, "pending") {
		t.Fatalf("web merge pending CI err = %q", errMsg)
	}

	// 3. Failing blocks merges.
	setStatus(pr1.HeadSnapshot, "failure")
	if status, errMsg := apiMerge(1); status != http.StatusConflict || !strings.Contains(errMsg, "failing") {
		t.Fatalf("API merge failing CI = %d %q, want 409 failing", status, errMsg)
	}
	if errMsg := webMerge(1); !strings.Contains(errMsg, "failing") {
		t.Fatalf("web merge failing CI err = %q", errMsg)
	}

	// 4. Success unblocks web merge and renders passing gate.
	setStatus(pr1.HeadSnapshot, "success")
	if pr1HTML = detailHTML(1); !strings.Contains(pr1HTML, "CI passing") {
		t.Fatalf("PR detail missing CI passing pill after success")
	}
	if errMsg := webMerge(1); errMsg != "" {
		t.Fatalf("web merge with passing CI err = %q, want success", errMsg)
	}
	if done, err := pg.GetPullRequestByNumber(ctx, rp.ID, 1); err != nil || done.State != "merged" {
		t.Fatalf("PR 1 after web merge = (%+v, %v)", done, err)
	}

	// 5. Success also unblocks API merge; statuses are per snapshot.
	if status, errMsg := apiMerge(2); status != http.StatusConflict || !strings.Contains(errMsg, "missing") {
		t.Fatalf("API merge PR2 missing CI = %d %q, want 409 missing", status, errMsg)
	}
	setStatus(pr2.HeadSnapshot, "success")
	if status, errMsg := apiMerge(2); status != http.StatusOK {
		t.Fatalf("API merge PR2 with passing CI = %d %q, want 200", status, errMsg)
	}
	if done, err := pg.GetPullRequestByNumber(ctx, rp.ID, 2); err != nil || done.State != "merged" {
		t.Fatalf("PR 2 after API merge = (%+v, %v)", done, err)
	}
}
