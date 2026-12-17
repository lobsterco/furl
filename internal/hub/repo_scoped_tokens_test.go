package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
)

func tokenAPIRequest(t *testing.T, client *http.Client, method, rawURL, bearer string, payload any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, rawURL, rd)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func TestRepoScopedTokensSecurityMatrixAndAPI(t *testing.T) {
	ctx := context.Background()
	st := newStackedTestEnv(t)

	ocean, err := st.env.RecreateRepo(ctx, st.team.Owner, "ocean", "Private ocean repo", "private")
	if err != nil {
		t.Fatalf("RecreateRepo ocean: %v", err)
	}
	snap, err := ocean.Commit(ctx, "main", st.team.Owner, "init", nil, seed.FileTree{}.SetString("README.md", "# ocean\n"))
	if err != nil {
		t.Fatalf("Commit ocean: %v", err)
	}
	featSnap, err := ocean.Commit(ctx, "feat/pr", st.team.Owner, "feat", []string{snap}, seed.FileTree{}.SetString("README.md", "# ocean v2\n"))
	if err != nil {
		t.Fatalf("Commit feat: %v", err)
	}
	_ = featSnap
	if _, err := ocean.OpenPR(ctx, st.team.Owner, "Test PR", "body", "feat/pr", "main", ""); err != nil {
		t.Fatalf("OpenPR ocean: %v", err)
	}
	if _, err := st.env.RecreateRepo(ctx, st.team.Owner, "other-private", "Other private repo", "private"); err != nil {
		t.Fatalf("RecreateRepo other-private: %v", err)
	}
	if _, err := st.env.RecreateRepo(ctx, st.team.Owner, "other-public", "Other public repo", "public"); err != nil {
		t.Fatalf("RecreateRepo other-public: %v", err)
	}

	mint := func(name, repoSlug, scope string) (tokID, plain string) {
		t.Helper()
		code, body := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/tokens", st.token, map[string]string{
			"name":  name,
			"repo":  repoSlug,
			"scope": scope,
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /api/v1/tokens(%s,%s,%s) = %d: %s", name, repoSlug, scope, code, string(body))
		}
		var out struct {
			ID    string `json:"id"`
			Token string `json:"token"`
			Scope string `json:"scope"`
			Repo  string `json:"repo"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.Token == "" || out.ID == "" {
			t.Fatalf("decode minted token: %v body=%s", err, string(body))
		}
		if out.Scope != scope || out.Repo != repoSlug {
			t.Fatalf("minted token mismatch: got scope=%q repo=%q want (%q,%q)", out.Scope, out.Repo, scope, repoSlug)
		}
		return out.ID, out.Token
	}

	ciID, ciTok := mint("ocean-ci", "taylor/ocean", "ci")
	_, writeTok := mint("ocean-mirror", "taylor/ocean", "repo:write")
	_, readTok := mint("ocean-reader", "taylor/ocean", "repo:read")

	// 1. `ci` repo-scoped token: allowed on whoami, ocean read, and ocean status POST; blocked everywhere else.
	code, body := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/whoami", ciTok, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"token_scope":"ci"`) || !strings.Contains(string(body), `"token_repo":"taylor/ocean"`) {
		t.Fatalf("whoami(ciTok) = %d: %s", code, string(body))
	}
	if code, body := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/repos/taylor/ocean", ciTok, nil); code != http.StatusOK {
		t.Fatalf("GET ocean(ciTok) = %d: %s", code, string(body))
	}
	if code, body := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/repos/taylor/ocean/statuses/"+snap, ciTok, map[string]string{
		"context":     "github-actions",
		"state":       "success",
		"description": "Blacksmith CI passed",
		"target_url":  "https://github.com/lobsterco/ocean/actions/runs/1",
	}); code != http.StatusOK {
		t.Fatalf("POST status(ciTok) = %d: %s", code, string(body))
	}
	// Blocked writes, sign-batch put, PR review/patch/comment, other repos (including private admin oracle), admin, and account routes:
	for _, tc := range []struct {
		method   string
		path     string
		body     any
		wantCode int
	}{
		{http.MethodPost, "/api/v1/repos/taylor/ocean/preflight", map[string]any{"branch": "main"}, http.StatusForbidden},
		{http.MethodPost, "/api/v1/repos/taylor/ocean/objects/sign-batch", map[string]any{"op": "put", "keys": []string{"config.json"}}, http.StatusForbidden},
		{http.MethodPost, "/api/v1/repos/taylor/ocean/pulls/1/reviews", map[string]any{"state": "approved"}, http.StatusForbidden},
		{http.MethodPatch, "/api/v1/repos/taylor/ocean/pulls/1", map[string]any{"title": "pwned"}, http.StatusForbidden},
		{http.MethodPost, "/api/v1/repos/taylor/ocean/pulls/1/comments", map[string]any{"body": "pwned"}, http.StatusForbidden},
		{http.MethodGet, "/api/v1/repos/taylor/other-private", nil, http.StatusNotFound},
		{http.MethodPatch, "/api/v1/repos/taylor/other-private", map[string]any{"description": "probe"}, http.StatusNotFound},
		{http.MethodGet, "/api/v1/repos/taylor/other-public", nil, http.StatusForbidden},
		{http.MethodGet, "/api/v1/repos/taylor/ocean/integrations", nil, http.StatusForbidden},
		{http.MethodPost, "/api/v1/tokens", map[string]string{"name": "escalate"}, http.StatusForbidden},
		{http.MethodPost, "/api/v1/repos", map[string]string{"name": "escalate-repo"}, http.StatusForbidden},
		{http.MethodGet, "/api/v1/user/keys", nil, http.StatusForbidden},
		{http.MethodGet, "/settings/tokens", nil, http.StatusForbidden},
		{http.MethodPost, "/api/v1/repos/taylor/ocean/../../../tokens", map[string]string{"name": "dotdot"}, http.StatusForbidden},
	} {
		got, respBody := tokenAPIRequest(t, st.client, tc.method, st.ts.URL+tc.path, ciTok, tc.body)
		if got != tc.wantCode {
			t.Fatalf("ciTok %s %s = %d (want %d): %s", tc.method, tc.path, got, tc.wantCode, string(respBody))
		}
	}

	// 2. `repo:write` repo-scoped token: allowed push preflight + status on ocean, blocked on admin, admin object delete, & other repos.
	if code, body := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/repos/taylor/ocean/preflight", writeTok, map[string]any{"branch": "main"}); code != http.StatusOK {
		t.Fatalf("preflight(writeTok) = %d: %s", code, string(body))
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodDelete, st.ts.URL+"/api/v1/repos/taylor/ocean/objects/config.json", writeTok, nil); code != http.StatusForbidden {
		t.Fatalf("DELETE config.json(writeTok) = %d, want 403", code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/repos/taylor/ocean/integrations", writeTok, nil); code != http.StatusForbidden {
		t.Fatalf("integrations(writeTok) = %d, want 403", code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/repos/taylor/other-public", writeTok, nil); code != http.StatusForbidden {
		t.Fatalf("other-public(writeTok) = %d, want 403", code)
	}

	// 3. `repo:read` repo-scoped token: allowed read on ocean, blocked on status POST, push preflight, sign-batch put, and PR mutations.
	if code, _ := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/repos/taylor/ocean", readTok, nil); code != http.StatusOK {
		t.Fatalf("GET ocean(readTok) = %d, want 200", code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/repos/taylor/ocean/statuses/"+snap, readTok, map[string]string{"context": "ci", "state": "success"}); code != http.StatusForbidden {
		t.Fatalf("POST status(readTok) = %d, want 403", code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/repos/taylor/ocean/preflight", readTok, map[string]any{"branch": "main"}); code != http.StatusForbidden {
		t.Fatalf("preflight(readTok) = %d, want 403", code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/repos/taylor/ocean/objects/sign-batch", readTok, map[string]any{"op": "put", "keys": []string{"config.json"}}); code != http.StatusForbidden {
		t.Fatalf("sign-batch put(readTok) = %d, want 403", code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/repos/taylor/ocean/pulls/1/reviews", readTok, map[string]any{"state": "approved"}); code != http.StatusForbidden {
		t.Fatalf("PR review(readTok) = %d, want 403", code)
	}

	// 4. User-wide `repo:read` token cannot escalate via API OR Web HTML routes (e.g. POST /settings/tokens with Origin).
	plainRO, preRO, hashRO := hub.NewAPIToken()
	if _, err := st.pg.CreateAPIToken(ctx, db.APIToken{UserID: st.team.Owner.ID, Name: "ro-user", TokenPrefix: preRO, TokenHash: hashRO, Scopes: "repo:read"}); err != nil {
		t.Fatalf("CreateAPIToken ro-user: %v", err)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/tokens", plainRO, map[string]string{"name": "esc"}); code != http.StatusForbidden {
		t.Fatalf("user-wide repo:read POST /api/v1/tokens = %d, want 403", code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodPost, st.ts.URL+"/api/v1/repos", plainRO, map[string]string{"name": "esc"}); code != http.StatusForbidden {
		t.Fatalf("user-wide repo:read POST /api/v1/repos = %d, want 403", code)
	}
	webEscReq, _ := http.NewRequest(http.MethodPost, st.ts.URL+"/settings/tokens", strings.NewReader("name=pwn&scope=repo:write&repo="))
	webEscReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	webEscReq.Header.Set("Origin", st.ts.URL)
	webEscReq.Header.Set("Authorization", "Bearer "+plainRO)
	webEscResp, err := st.client.Do(webEscReq)
	if err != nil {
		t.Fatalf("web escalation request: %v", err)
	}
	_ = webEscResp.Body.Close()
	if webEscResp.StatusCode != http.StatusForbidden {
		t.Fatalf("user-wide repo:read POST /settings/tokens = %d, want 403", webEscResp.StatusCode)
	}

	// 5. Listing + revoking tokens works and immediately invalidates the revoked token.
	if code, body := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/tokens", st.token, nil); code != http.StatusOK || !strings.Contains(string(body), "ocean-ci") || !strings.Contains(string(body), "taylor/ocean") {
		t.Fatalf("GET /api/v1/tokens = %d: %s", code, string(body))
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodDelete, st.ts.URL+"/api/v1/tokens/"+ciID, st.token, nil); code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/tokens/%s = %d, want 200", ciID, code)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/whoami", ciTok, nil); code != http.StatusUnauthorized {
		t.Fatalf("revoked ciTok whoami = %d, want 401", code)
	}

	// 6. Web UI /settings/tokens creates a repo-scoped token and displays its scope + repo pills.
	form := url.Values{
		"name":  {"web-ocean-ci"},
		"repo":  {"taylor/ocean"},
		"scope": {"ci"},
	}
	req, _ := http.NewRequest(http.MethodPost, st.ts.URL+"/settings/tokens", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", st.ts.URL)
	req.AddCookie(st.cookie)
	resp, err := st.client.Do(req)
	if err != nil {
		t.Fatalf("POST /settings/tokens: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /settings/tokens = %d, want 200", resp.StatusCode)
	}
	_, htmlBody := getBody(t, st.client, st.ts.URL+"/settings/tokens", st.cookie)
	for _, want := range []string{"web-ocean-ci", "taylor/ocean", ">ci<"} {
		if !strings.Contains(htmlBody, want) {
			t.Fatalf("GET /settings/tokens missing %q", want)
		}
	}
}
