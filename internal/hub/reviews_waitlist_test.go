package hub_test

import (
	"bytes"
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
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/view"
)

type rwEnv struct {
	pg     *db.Store
	srv    *hub.Server
	ts     *httptest.Server
	mailer *captureMailer
	client *http.Client
}

func newRWEnv(t *testing.T, inviteOnly bool) *rwEnv {
	t.Helper()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "rw-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	mailer := &captureMailer{}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("rw-e2e-test-secret-key-32-bytes!"),
		InviteOnly:   inviteOnly,
		Mailer:       mailer,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &rwEnv{pg: pg, srv: srv, ts: ts, mailer: mailer, client: client}
}

func rwPostForm(t *testing.T, client *http.Client, baseURL, path string, cookie *http.Cookie, headers map[string]string, form url.Values) (*http.Response, string) {
	t.Helper()
	var body io.Reader = strings.NewReader("")
	contentType := ""
	if form != nil {
		body = strings.NewReader(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+path, body)
	if err != nil {
		t.Fatalf("new POST %s: %v", path, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func rwPostJSON(t *testing.T, client *http.Client, baseURL, path, token string, payload any) (*http.Response, []byte) {
	t.Helper()
	var raw []byte
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new POST %s: %v", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, b
}

func rwGet(t *testing.T, client *http.Client, baseURL, path string, cookie *http.Cookie, token string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		t.Fatalf("new GET %s: %v", path, err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func rwQueryParam(t *testing.T, resp *http.Response, key string) string {
	t.Helper()
	loc := resp.Header.Get("Location")
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse Location %q: %v", loc, err)
	}
	return u.Query().Get(key)
}

func TestPRReviewsVerdictsAndRequiredApprovals(t *testing.T) {
	env := newRWEnv(t, true)
	ctx := context.Background()

	pwHash, err := hub.HashPassword("password1234")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	taylor, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	if err != nil {
		t.Fatalf("CreateUser taylor: %v", err)
	}
	alice, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "alice", Email: "alice@example.com", EmailVerified: true, PasswordHash: pwHash})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "bob", Email: "bob@example.com", EmailVerified: true, PasswordHash: pwHash})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	rp, err := env.pg.CreateRepo(ctx, db.Repo{OwnerID: taylor.ID, Name: "reef", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if err := env.pg.UpsertCollaborator(ctx, rp.ID, alice.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator alice: %v", err)
	}
	if err := env.pg.UpsertCollaborator(ctx, rp.ID, bob.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator bob: %v", err)
	}
	if _, err := env.pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:            rp.ID,
		Pattern:           "main",
		RequirePR:         true,
		AllowForcePush:    false,
		RequiredApprovals: 1,
	}); err != nil {
		t.Fatalf("UpsertBranchRule: %v", err)
	}

	// Tokens + sessions.
	tTok, tPre, tHash := hub.NewAPIToken()
	if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{UserID: taylor.ID, Name: "cli", TokenPrefix: tPre, TokenHash: tHash}); err != nil {
		t.Fatalf("CreateAPIToken taylor: %v", err)
	}
	aTok, aPre, aHash := hub.NewAPIToken()
	if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{UserID: alice.ID, Name: "cli", TokenPrefix: aPre, TokenHash: aHash}); err != nil {
		t.Fatalf("CreateAPIToken alice: %v", err)
	}
	bTok, bPre, bHash := hub.NewAPIToken()
	if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{UserID: bob.ID, Name: "cli", TokenPrefix: bPre, TokenHash: bHash}); err != nil {
		t.Fatalf("CreateAPIToken bob: %v", err)
	}
	tSess, tSessHash := hub.NewSessionToken()
	if err := env.pg.CreateSession(ctx, tSessHash, taylor.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession taylor: %v", err)
	}
	aSess, aSessHash := hub.NewSessionToken()
	if err := env.pg.CreateSession(ctx, aSessHash, alice.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession alice: %v", err)
	}
	tCookie := &http.Cookie{Name: "furl_hub_session", Value: tSess}
	aCookie := &http.Cookie{Name: "furl_hub_session", Value: aSess}

	// Initialize repo + two feature branches.
	t.Setenv("FURL_HUB_TOKEN", tTok)
	remoteURI := env.ts.URL + "/taylor/reef"
	dir := filepath.Join(t.TempDir(), "reef")
	r, err := repo.Init(dir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Reef\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if _, err := r.Commit(ctx, "initial", map[string]string{}, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}

	if _, err := r.Fork(ctx, "feat-web", "main", "", true, view.FullSpec()); err != nil {
		t.Fatalf("Fork feat-web: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "web.txt"), []byte("web change\n"), 0o644); err != nil {
		t.Fatalf("write web.txt: %v", err)
	}
	if _, err := r.Commit(ctx, "web change", map[string]string{}, false); err != nil {
		t.Fatalf("Commit feat-web: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push feat-web: %v", err)
	}

	if _, err := r.Fork(ctx, "feat-api", "main", "", true, view.FullSpec()); err != nil {
		t.Fatalf("Fork feat-api: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "api.txt"), []byte("api change\n"), 0o644); err != nil {
		t.Fatalf("write api.txt: %v", err)
	}
	if _, err := r.Commit(ctx, "api change", map[string]string{}, false); err != nil {
		t.Fatalf("Commit feat-api: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push feat-api: %v", err)
	}

	// Open PR #1 (web) and PR #2 (API).
	for _, spec := range []struct {
		title string
		head  string
	}{
		{"Web PR", "feat-web"},
		{"API PR", "feat-api"},
	} {
		resp, raw := rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls", tTok, map[string]string{
			"title":       spec.title,
			"head_branch": spec.head,
			"base_branch": "main",
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create PR %s = %d %s, want 201", spec.head, resp.StatusCode, raw)
		}
	}

	// 1. Merge blocked before any approvals: Web and JSON API.
	resp, _ := rwPostForm(t, env.client, env.ts.URL, "/taylor/reef/pull/1/merge", tCookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("web merge before approval = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "err"); !strings.Contains(got, "requires 1 approval(s) (have 0)") {
		t.Fatalf("web merge before approval err = %q, want approval requirement", got)
	}
	resp, raw := rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/1/merge", tTok, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("API merge before approval = %d %s, want 400", resp.StatusCode, raw)
	}
	var apiErr struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &apiErr)
	if !strings.Contains(apiErr.Error, "requires 1 approval(s) (have 0)") {
		t.Fatalf("API merge before approval error = %q, want approval requirement", apiErr.Error)
	}

	// 2. Self-approval and self-changes-requested rejected (Web and JSON API), no review persisted.
	for _, state := range []string{"approved", "changes_requested"} {
		resp, _ = rwPostForm(t, env.client, env.ts.URL, "/taylor/reef/pull/1/reviews", tCookie, nil, url.Values{
			"state": {state},
			"body":  {"reviewing my own work"},
		})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("self-%s web = %d, want 303", state, resp.StatusCode)
		}
		if got := rwQueryParam(t, resp, "err"); got != "You cannot approve or request changes on your own pull request" {
			t.Fatalf("self-%s web err = %q, want exact self-review message", state, got)
		}
		resp, raw = rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/1/reviews", tTok, map[string]string{"state": state})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("self-%s API = %d %s, want 403", state, resp.StatusCode, raw)
		}
		_ = json.Unmarshal(raw, &apiErr)
		if apiErr.Error != "You cannot approve or request changes on your own pull request" {
			t.Fatalf("self-%s API error = %q", state, apiErr.Error)
		}
	}
	reviews, err := env.pg.ListPRReviews(ctx, mustPR(t, env.pg, rp.ID, 1).ID)
	if err != nil {
		t.Fatalf("ListPRReviews: %v", err)
	}
	if len(reviews) != 0 {
		t.Fatalf("self-approval persisted %d reviews, want 0", len(reviews))
	}

	// 3. Collaborator approval accepted via JSON API.
	resp, raw = rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/1/reviews", bTok, map[string]string{
		"state": "approved",
		"body":  "LGTM via API",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bob API approve = %d %s, want 201", resp.StatusCode, raw)
	}
	var created db.PRReview
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode review: %v", err)
	}
	if created.State != "approved" || created.ReviewerHandle != "bob" {
		t.Fatalf("created review = %+v, want approved by bob", created)
	}

	// 4. changes_requested blocks merge even with an approval present.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/taylor/reef/pull/1/reviews", aCookie, nil, url.Values{
		"state": {"changes_requested"},
		"body":  {"Please fix tests"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("alice changes_requested = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "msg"); got != "Review submitted" {
		t.Fatalf("review submit msg = %q", got)
	}
	resp, html := rwGet(t, env.client, env.ts.URL, "/taylor/reef/pull/1", aCookie, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /pull/1 = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{"✓ 1 approved", "✕ 1 changes requested", "Please fix tests", "Submit review", "@bob", "@alice", `id="submit-review-modal"`, `disabled title="cannot merge while changes are requested"`} {
		if !strings.Contains(html, want) {
			t.Fatalf("GET /pull/1 missing %q", want)
		}
	}
	if !strings.Contains(html, `<option value="approved">Approve</option>`) {
		t.Fatalf("non-author write review form should offer Approve option")
	}
	if !strings.Contains(html, `<option value="changes_requested">Request changes</option>`) {
		t.Fatalf("non-author write review form should offer Request changes option")
	}
	_, authorHTML := rwGet(t, env.client, env.ts.URL, "/taylor/reef/pull/1", tCookie, "")
	if strings.Contains(authorHTML, `<option value="approved">Approve</option>`) {
		t.Fatalf("PR author page should hide Approve option")
	}
	if strings.Contains(authorHTML, `value="changes_requested"`) {
		t.Fatalf("PR author page should hide Request changes option")
	}
	if !strings.Contains(authorHTML, `<option value="commented">Comment</option>`) {
		t.Fatalf("PR author page should still offer Comment option")
	}

	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/taylor/reef/pull/1/merge", tCookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("web merge while changes requested = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "err"); got != "cannot merge while changes are requested" {
		t.Fatalf("web merge while changes requested err = %q", got)
	}
	resp, raw = rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/1/merge", tTok, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("API merge while changes requested = %d %s, want 400", resp.StatusCode, raw)
	}
	_ = json.Unmarshal(raw, &apiErr)
	if apiErr.Error != "cannot merge while changes are requested" {
		t.Fatalf("API merge while changes requested error = %q", apiErr.Error)
	}

	// 5. Re-approving clears changes_requested (latest verdict per reviewer wins).
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/taylor/reef/pull/1/reviews", aCookie, nil, url.Values{
		"state": {"approved"},
		"body":  {"Fixed"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("alice re-approve = %d, want 303", resp.StatusCode)
	}
	resp, bodyStr := rwGet(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/1/reviews", nil, tTok)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET reviews = %d %s, want 200", resp.StatusCode, bodyStr)
	}
	var listResp struct {
		Reviews []db.PRReview       `json:"reviews"`
		Summary hub.PRReviewSummary `json:"summary"`
	}
	if err := json.Unmarshal([]byte(bodyStr), &listResp); err != nil {
		t.Fatalf("decode reviews list: %v", err)
	}
	if len(listResp.Reviews) != 3 {
		t.Fatalf("reviews count = %d, want 3", len(listResp.Reviews))
	}
	if listResp.Summary.ApprovedCount != 2 || listResp.Summary.ChangesRequestedCount != 0 {
		t.Fatalf("summary after re-approve = %+v, want 2 approved / 0 changes requested", listResp.Summary)
	}
	_, html = rwGet(t, env.client, env.ts.URL, "/taylor/reef/pull/1", aCookie, "")
	if !strings.Contains(html, "✓ 2 approved") {
		t.Fatalf("GET /pull/1 missing updated approval pill ✓ 2 approved")
	}
	if strings.Contains(html, "✕ 1 changes requested") {
		t.Fatalf("GET /pull/1 still shows stale changes requested pill")
	}

	// 6. Web merge succeeds once approvals satisfy required_approvals.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/taylor/reef/pull/1/merge", tCookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("web merge success = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "msg"); got != "Merged into main" {
		t.Fatalf("web merge success msg = %q, want Merged into main", got)
	}
	pr1, err := env.pg.GetPullRequestByNumber(ctx, rp.ID, 1)
	if err != nil || pr1.State != "merged" {
		t.Fatalf("PR #1 after web merge = (%+v, %v), want merged", pr1, err)
	}

	// 7. JSON API merge path: blocked before approval, succeeds after approval.
	resp, raw = rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/2/merge", tTok, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("API merge PR#2 before approval = %d %s, want 400", resp.StatusCode, raw)
	}
	_ = json.Unmarshal(raw, &apiErr)
	if !strings.Contains(apiErr.Error, "requires 1 approval(s) (have 0)") {
		t.Fatalf("API merge PR#2 before approval error = %q", apiErr.Error)
	}
	resp, raw = rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/2/reviews", aTok, map[string]string{"state": "approved"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("alice API approve PR#2 = %d %s, want 201", resp.StatusCode, raw)
	}
	resp, raw = rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/2/merge", tTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("API merge PR#2 after approval = %d %s, want 200", resp.StatusCode, raw)
	}
	var mergeResp struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &mergeResp); err != nil {
		t.Fatalf("decode merge response: %v", err)
	}
	if mergeResp.State != "merged" {
		t.Fatalf("API merge state = %q, want merged", mergeResp.State)
	}
	pr2, err := env.pg.GetPullRequestByNumber(ctx, rp.ID, 2)
	if err != nil || pr2.State != "merged" {
		t.Fatalf("PR #2 after API merge = (%+v, %v), want merged", pr2, err)
	}
}

func TestPRReviewsAccessControlAndAuthorDeadlock(t *testing.T) {
	env := newRWEnv(t, true)
	ctx := context.Background()

	pwHash, err := hub.HashPassword("password1234")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	taylor, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	if err != nil {
		t.Fatalf("CreateUser taylor: %v", err)
	}
	alice, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "alice", Email: "alice@example.com", EmailVerified: true, PasswordHash: pwHash})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "bob", Email: "bob@example.com", EmailVerified: true, PasswordHash: pwHash})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	eve, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "eve", Email: "eve@example.com", EmailVerified: true, PasswordHash: pwHash})
	if err != nil {
		t.Fatalf("CreateUser eve: %v", err)
	}
	rp, err := env.pg.CreateRepo(ctx, db.Repo{OwnerID: taylor.ID, Name: "pub", Visibility: "public", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if err := env.pg.UpsertCollaborator(ctx, rp.ID, alice.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator alice: %v", err)
	}
	if err := env.pg.UpsertCollaborator(ctx, rp.ID, bob.ID, "read"); err != nil {
		t.Fatalf("UpsertCollaborator bob: %v", err)
	}
	pr, err := env.pg.CreatePullRequest(ctx, db.PullRequest{
		RepoID:       rp.ID,
		Title:        "Auth PR",
		AuthorID:     alice.ID,
		HeadBranch:   "feat-auth",
		BaseBranch:   "main",
		HeadSnapshot: "snap-head",
		BaseSnapshot: "snap-base",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}

	makeToken := func(u *db.User) string {
		tok, pre, hash := hub.NewAPIToken()
		if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{UserID: u.ID, Name: "cli", TokenPrefix: pre, TokenHash: hash}); err != nil {
			t.Fatalf("CreateAPIToken %s: %v", u.Handle, err)
		}
		return tok
	}
	makeSession := func(u *db.User) *http.Cookie {
		sess, hash := hub.NewSessionToken()
		if err := env.pg.CreateSession(ctx, hash, u.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
			t.Fatalf("CreateSession %s: %v", u.Handle, err)
		}
		return &http.Cookie{Name: "furl_hub_session", Value: sess}
	}
	aTok := makeToken(alice)
	bTok := makeToken(bob)
	eTok := makeToken(eve)
	aCookie := makeSession(alice)
	bCookie := makeSession(bob)

	reviewsPath := fmt.Sprintf("/api/v1/repos/taylor/pub/pulls/%d/reviews", pr.Number)
	var apiErr struct {
		Error string `json:"error"`
	}

	// Read-only collaborator may comment, but cannot approve or request changes.
	for _, state := range []string{"approved", "changes_requested"} {
		resp, raw := rwPostJSON(t, env.client, env.ts.URL, reviewsPath, bTok, map[string]string{"state": state, "body": "nope"})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("read-only bob %s = %d %s, want 403", state, resp.StatusCode, raw)
		}
	}
	resp, raw := rwPostJSON(t, env.client, env.ts.URL, reviewsPath, bTok, map[string]string{"state": "commented", "body": "just a note"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("read-only bob commented = %d %s, want 201", resp.StatusCode, raw)
	}

	// Public-repo non-collaborator (effective read) is likewise rejected from binding verdicts.
	for _, state := range []string{"approved", "changes_requested"} {
		resp, raw := rwPostJSON(t, env.client, env.ts.URL, reviewsPath, eTok, map[string]string{"state": state, "body": "nope"})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("public non-collaborator eve %s = %d %s, want 403", state, resp.StatusCode, raw)
		}
	}

	// PR author cannot approve or request changes (prevents self-deadlock).
	for _, state := range []string{"approved", "changes_requested"} {
		resp, raw := rwPostJSON(t, env.client, env.ts.URL, reviewsPath, aTok, map[string]string{"state": state})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("PR author %s API = %d %s, want 403", state, resp.StatusCode, raw)
		}
		if err := json.Unmarshal(raw, &apiErr); err != nil || apiErr.Error != "You cannot approve or request changes on your own pull request" {
			t.Fatalf("PR author %s API error = %q (err=%v)", state, apiErr.Error, err)
		}
		resp, _ = rwPostForm(t, env.client, env.ts.URL, fmt.Sprintf("/taylor/pub/pull/%d/reviews", pr.Number), aCookie, nil, url.Values{
			"state": {state},
			"body":  {"self review"},
		})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("PR author %s web = %d, want 303", state, resp.StatusCode)
		}
		if got := rwQueryParam(t, resp, "err"); got != "You cannot approve or request changes on your own pull request" {
			t.Fatalf("PR author %s web err = %q", state, got)
		}
	}

	// Read-only web submit is rejected with a clear error.
	for _, state := range []string{"approved", "changes_requested"} {
		resp, _ = rwPostForm(t, env.client, env.ts.URL, fmt.Sprintf("/taylor/pub/pull/%d/reviews", pr.Number), bCookie, nil, url.Values{
			"state": {state},
			"body":  {"nope"},
		})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("read-only bob web %s = %d, want 303", state, resp.StatusCode)
		}
		if got := rwQueryParam(t, resp, "err"); got != "Only collaborators with write access can approve or request changes" {
			t.Fatalf("read-only bob web %s err = %q", state, got)
		}
	}

	// Only the commented review persisted.
	all, err := env.pg.ListPRReviews(ctx, pr.ID)
	if err != nil {
		t.Fatalf("ListPRReviews: %v", err)
	}
	if len(all) != 1 || all[0].State != "commented" {
		t.Fatalf("reviews after rejected attempts = %+v, want single commented review", all)
	}
	binding, err := env.pg.ListBindingPRReviews(ctx, rp.ID, pr.ID)
	if err != nil {
		t.Fatalf("ListBindingPRReviews: %v", err)
	}
	if len(binding) != 0 {
		t.Fatalf("binding reviews = %+v, want 0", binding)
	}

	// Review form hides binding options for read-only viewers and the PR author.
	for _, tc := range []struct {
		name   string
		cookie *http.Cookie
	}{
		{"read-only bob", bCookie},
		{"author alice", aCookie},
	} {
		resp, html := rwGet(t, env.client, env.ts.URL, fmt.Sprintf("/taylor/pub/pull/%d", pr.Number), tc.cookie, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET pull as %s = %d, want 200", tc.name, resp.StatusCode)
		}
		if strings.Contains(html, `<option value="approved">`) {
			t.Fatalf("%s page should hide Approve option", tc.name)
		}
		if strings.Contains(html, `value="changes_requested"`) {
			t.Fatalf("%s page should hide Request changes option", tc.name)
		}
		if !strings.Contains(html, `<option value="commented">Comment</option>`) {
			t.Fatalf("%s page should still offer Comment option", tc.name)
		}
	}
}

func TestPRReviewsDemotionAndSuspendedReviewersNoLongerCount(t *testing.T) {
	env := newRWEnv(t, true)
	ctx := context.Background()

	pwHash, err := hub.HashPassword("password1234")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	taylor, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	if err != nil {
		t.Fatalf("CreateUser taylor: %v", err)
	}
	users := map[string]*db.User{"taylor": taylor}
	for _, handle := range []string{"alice", "bob", "carol", "dave"} {
		u, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: handle, Email: handle + "@example.com", EmailVerified: true, PasswordHash: pwHash})
		if err != nil {
			t.Fatalf("CreateUser %s: %v", handle, err)
		}
		users[handle] = u
	}
	rp, err := env.pg.CreateRepo(ctx, db.Repo{OwnerID: taylor.ID, Name: "gate", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	for _, handle := range []string{"alice", "bob", "carol", "dave"} {
		if err := env.pg.UpsertCollaborator(ctx, rp.ID, users[handle].ID, "write"); err != nil {
			t.Fatalf("UpsertCollaborator %s: %v", handle, err)
		}
	}
	if _, err := env.pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:            rp.ID,
		Pattern:           "main",
		RequirePR:         true,
		RequiredApprovals: 2,
	}); err != nil {
		t.Fatalf("UpsertBranchRule: %v", err)
	}

	makeToken := func(u *db.User) string {
		tok, pre, hash := hub.NewAPIToken()
		if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{UserID: u.ID, Name: "cli", TokenPrefix: pre, TokenHash: hash}); err != nil {
			t.Fatalf("CreateAPIToken %s: %v", u.Handle, err)
		}
		return tok
	}
	tokens := map[string]string{}
	for _, handle := range []string{"taylor", "alice", "bob", "carol", "dave"} {
		tokens[handle] = makeToken(users[handle])
	}

	t.Setenv("FURL_HUB_TOKEN", tokens["taylor"])
	dir := filepath.Join(t.TempDir(), "gate")
	r, err := repo.Init(dir, env.ts.URL+"/taylor/gate", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Gate\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if _, err := r.Commit(ctx, "initial", map[string]string{}, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}
	if _, err := r.Fork(ctx, "feat-gate", "main", "", true, view.FullSpec()); err != nil {
		t.Fatalf("Fork feat-gate: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gate.txt"), []byte("gate\n"), 0o644); err != nil {
		t.Fatalf("write gate.txt: %v", err)
	}
	if _, err := r.Commit(ctx, "gate", map[string]string{}, false); err != nil {
		t.Fatalf("Commit feat-gate: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push feat-gate: %v", err)
	}
	resp, raw := rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/gate/pulls", tokens["taylor"], map[string]string{
		"title":       "Gate PR",
		"head_branch": "feat-gate",
		"base_branch": "main",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create PR = %d %s, want 201", resp.StatusCode, raw)
	}
	pr := mustPR(t, env.pg, rp.ID, 1)

	reviewsURL := fmt.Sprintf("/api/v1/repos/taylor/gate/pulls/%d/reviews", pr.Number)
	mergeURL := fmt.Sprintf("/api/v1/repos/taylor/gate/pulls/%d/merge", pr.Number)
	postReview := func(handle, state string) {
		t.Helper()
		resp, raw := rwPostJSON(t, env.client, env.ts.URL, reviewsURL, tokens[handle], map[string]string{"state": state, "body": "verdict"})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s review %s = %d %s, want 201", handle, state, resp.StatusCode, raw)
		}
	}
	getSummary := func() hub.PRReviewSummary {
		t.Helper()
		resp, body := rwGet(t, env.client, env.ts.URL, reviewsURL, nil, tokens["taylor"])
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET reviews = %d %s, want 200", resp.StatusCode, body)
		}
		var out struct {
			Summary hub.PRReviewSummary `json:"summary"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("decode reviews summary: %v", err)
		}
		return out.Summary
	}
	mergeErr := func() string {
		t.Helper()
		resp, raw := rwPostJSON(t, env.client, env.ts.URL, mergeURL, tokens["taylor"], nil)
		if resp.StatusCode == http.StatusOK {
			return ""
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("merge = %d %s, want 200 or 400", resp.StatusCode, raw)
		}
		var out struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &out)
		return out.Error
	}

	// Two write collaborators approve.
	postReview("bob", "approved")
	postReview("carol", "approved")
	if got := getSummary(); got.ApprovedCount != 2 || got.ChangesRequestedCount != 0 {
		t.Fatalf("summary after 2 approvals = %+v, want 2 approved", got)
	}

	// Removing carol immediately drops her approval from the merge tally.
	if err := env.pg.RemoveCollaborator(ctx, rp.ID, users["carol"].ID); err != nil {
		t.Fatalf("RemoveCollaborator carol: %v", err)
	}
	if got := getSummary(); got.ApprovedCount != 1 || got.ChangesRequestedCount != 0 {
		t.Fatalf("summary after removing carol = %+v, want 1 approved", got)
	}
	if errMsg := mergeErr(); !strings.Contains(errMsg, "requires 2 approval(s) (have 1)") {
		t.Fatalf("merge after removing carol err = %q, want requires 2 (have 1)", errMsg)
	}

	// Re-adding carol and re-approving restores the second approval.
	if err := env.pg.UpsertCollaborator(ctx, rp.ID, users["carol"].ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator carol: %v", err)
	}
	postReview("carol", "approved")
	if got := getSummary(); got.ApprovedCount != 2 || got.ChangesRequestedCount != 0 {
		t.Fatalf("summary after re-approval = %+v, want 2 approved", got)
	}

	// bob requests changes -> blocks merge while he is an active collaborator.
	postReview("bob", "changes_requested")
	if got := getSummary(); got.ApprovedCount != 1 || got.ChangesRequestedCount != 1 {
		t.Fatalf("summary after bob changes_requested = %+v, want 1 approved / 1 changes requested", got)
	}
	if errMsg := mergeErr(); errMsg != "cannot merge while changes are requested" {
		t.Fatalf("merge while active changes_requested err = %q", errMsg)
	}

	// Suspending bob drops his changes_requested immediately (no longer blocking) and his verdict stops counting.
	if err := env.pg.SetUserSuspended(ctx, users["bob"].ID, true); err != nil {
		t.Fatalf("SetUserSuspended bob: %v", err)
	}
	if got := getSummary(); got.ApprovedCount != 1 || got.ChangesRequestedCount != 0 {
		t.Fatalf("summary after suspending bob = %+v, want 1 approved / 0 changes requested", got)
	}
	if errMsg := mergeErr(); !strings.Contains(errMsg, "requires 2 approval(s) (have 1)") {
		t.Fatalf("merge after suspending bob err = %q, want requires 2 (have 1)", errMsg)
	}

	// A suspended collaborator's prior approval also stops counting on merge.
	postReview("dave", "approved")
	if got := getSummary(); got.ApprovedCount != 2 || got.ChangesRequestedCount != 0 {
		t.Fatalf("summary with dave approved = %+v, want 2 approved", got)
	}
	if err := env.pg.SetUserSuspended(ctx, users["dave"].ID, true); err != nil {
		t.Fatalf("SetUserSuspended dave: %v", err)
	}
	if got := getSummary(); got.ApprovedCount != 1 || got.ChangesRequestedCount != 0 {
		t.Fatalf("summary after suspending dave = %+v, want 1 approved", got)
	}
	if errMsg := mergeErr(); !strings.Contains(errMsg, "requires 2 approval(s) (have 1)") {
		t.Fatalf("merge after suspending dave err = %q, want requires 2 (have 1)", errMsg)
	}

	// A new active write approval satisfies the requirement and merge succeeds.
	postReview("alice", "approved")
	if errMsg := mergeErr(); errMsg != "" {
		t.Fatalf("merge after alice approval err = %q, want success", errMsg)
	}
	done := mustPR(t, env.pg, rp.ID, 1)
	if done.State != "merged" {
		t.Fatalf("PR state = %q, want merged", done.State)
	}
}

func TestPRReviewsRequiredApprovalsBlockDirectPush(t *testing.T) {
	env := newRWEnv(t, true)
	ctx := context.Background()

	pwHash, err := hub.HashPassword("password1234")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	taylor, err := env.pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	if err != nil {
		t.Fatalf("CreateUser taylor: %v", err)
	}
	rp, err := env.pg.CreateRepo(ctx, db.Repo{OwnerID: taylor.ID, Name: "prot", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	tTok, tPre, tHash := hub.NewAPIToken()
	if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{UserID: taylor.ID, Name: "cli", TokenPrefix: tPre, TokenHash: tHash}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	sess, sessHash := hub.NewSessionToken()
	if err := env.pg.CreateSession(ctx, sessHash, taylor.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sess}

	t.Setenv("FURL_HUB_TOKEN", tTok)
	dir := filepath.Join(t.TempDir(), "prot")
	r, err := repo.Init(dir, env.ts.URL+"/taylor/prot", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Prot\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if _, err := r.Commit(ctx, "initial", map[string]string{}, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}

	// A rule with required_approvals > 0 but require_pr=false must still block direct pushes.
	if _, err := env.pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:            rp.ID,
		Pattern:           "main",
		RequirePR:         false,
		RequiredApprovals: 1,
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
		t.Fatalf("direct push to branch with required_approvals>0 succeeded, want rejection")
	} else if !strings.Contains(err.Error(), "direct pushes are disabled") {
		t.Fatalf("direct push error = %v, want direct pushes are disabled", err)
	}

	// Adding a branch rule via the web form with required_approvals > 0 automatically sets require_pr.
	resp, _ := rwPostForm(t, env.client, env.ts.URL, "/taylor/prot/settings/branches", cookie, nil, url.Values{
		"pattern":            {"release/*"},
		"required_approvals": {"1"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST settings/branches = %d, want 303", resp.StatusCode)
	}
	rules, err := env.pg.ListBranchRules(ctx, rp.ID)
	if err != nil {
		t.Fatalf("ListBranchRules: %v", err)
	}
	found := false
	for _, rule := range rules {
		if rule.Pattern == "release/*" {
			found = true
			if !rule.RequirePR || rule.RequiredApprovals != 1 {
				t.Fatalf("saved rule = %+v, want RequirePR=true RequiredApprovals=1", rule)
			}
		}
	}
	if !found {
		t.Fatalf("release/* rule not saved; rules = %+v", rules)
	}
}

func mustPR(t *testing.T, pg *db.Store, repoID string, number int) *db.PullRequest {
	t.Helper()
	pr, err := pg.GetPullRequestByNumber(context.Background(), repoID, number)
	if err != nil {
		t.Fatalf("GetPullRequestByNumber(%d): %v", number, err)
	}
	return pr
}

func TestWaitlistRequestsAndAdminOneClickInvite(t *testing.T) {
	env := newRWEnv(t, true)
	ctx := context.Background()

	pwHash, err := hub.HashPassword("adminpass123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	admin, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "owner",
		Email:         "admin@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
		IsAdmin:       true,
	})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	adminSess, adminHash := hub.NewSessionToken()
	if err := env.pg.CreateSession(ctx, adminHash, admin.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession admin: %v", err)
	}
	adminCookie := &http.Cookie{Name: "furl_hub_session", Value: adminSess}

	// Public register/login pages advertise early-access waitlist in invite-only mode.
	_, regBody := rwGet(t, env.client, env.ts.URL, "/register", nil, "")
	for _, want := range []string{`action="/waitlist"`, "Don't have an invite? Request early access", "Request early access"} {
		if !strings.Contains(regBody, want) {
			t.Fatalf("GET /register missing %q", want)
		}
	}
	_, loginBody := rwGet(t, env.client, env.ts.URL, "/login", nil, "")
	if !strings.Contains(loginBody, "Request early access") {
		t.Fatalf("GET /login missing early-access link")
	}
	_, flashBody := rwGet(t, env.client, env.ts.URL, "/register?msg=Waitlist+confirmed", nil, "")
	if !strings.Contains(flashBody, "Waitlist confirmed") {
		t.Fatalf("GET /register should render msg flash")
	}

	// Anonymous waitlist submission persists normalized email and truncates note to 500 bytes.
	longNote := strings.Repeat("x", 600)
	resp, _ := rwPostForm(t, env.client, env.ts.URL, "/waitlist", nil, nil, url.Values{
		"email": {"Early@Example.com"},
		"note":  {longNote},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /waitlist = %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/register?msg=") {
		t.Fatalf("POST /waitlist Location = %q, want /register?msg=...", loc)
	}
	if rwQueryParam(t, resp, "msg") == "" {
		t.Fatalf("POST /waitlist missing confirmation msg")
	}
	rows, err := env.pg.ListWaitlistRequests(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListWaitlistRequests = (%+v, %v), want 1 row", rows, err)
	}
	first := rows[0]
	if first.Email != "early@example.com" || first.Status != "pending" || first.InvitedAt != nil {
		t.Fatalf("waitlist row = %+v, want normalized pending request", first)
	}
	if len(first.Note) != 500 {
		t.Fatalf("waitlist note length = %d, want truncated to 500 bytes", len(first.Note))
	}

	// Invalid email is rejected without persisting.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/waitlist", nil, nil, url.Values{
		"email": {"not-an-email"},
		"note":  {"hi"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /waitlist invalid = %d, want 303", resp.StatusCode)
	}
	if rwQueryParam(t, resp, "err") == "" {
		t.Fatalf("POST /waitlist invalid email should redirect with err=")
	}
	rows, _ = env.pg.ListWaitlistRequests(ctx)
	if len(rows) != 1 {
		t.Fatalf("invalid email changed waitlist row count to %d, want 1", len(rows))
	}

	// Cross-origin form POST is rejected by CSRF check.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/waitlist", nil, map[string]string{
		"Origin":          "https://evil.example",
		"X-Forwarded-For": "203.0.113.43",
	}, url.Values{
		"email": {"evil@example.com"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST /waitlist = %d, want 403", resp.StatusCode)
	}

	// Admin sees pending request with 1-click approve + dismiss controls.
	resp, adminBody := rwGet(t, env.client, env.ts.URL, "/admin/invites", adminCookie, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/invites = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{"Early-Access Waitlist", "early@example.com", "/admin/waitlist/" + first.ID + "/invite", "/admin/waitlist/" + first.ID + "/dismiss", "Approve &amp; Send Invite"} {
		if !strings.Contains(adminBody, want) {
			t.Fatalf("GET /admin/invites missing %q", want)
		}
	}

	// 1-click approve: creates invite, sends Resend email via mailer, marks row invited.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/admin/waitlist/"+first.ID+"/invite", adminCookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST waitlist approve = %d, want 303", resp.StatusCode)
	}
	if msg := rwQueryParam(t, resp, "msg"); !strings.Contains(msg, "Invited early@example.com") {
		t.Fatalf("waitlist approve msg = %q", msg)
	}
	updated, err := env.pg.GetWaitlistRequest(ctx, first.ID)
	if err != nil {
		t.Fatalf("GetWaitlistRequest: %v", err)
	}
	if updated.Status != "invited" || updated.InvitedAt == nil {
		t.Fatalf("approved waitlist row = %+v, want status invited with invited_at", updated)
	}
	invites, err := env.pg.ListInvites(ctx)
	if err != nil || len(invites) != 1 {
		t.Fatalf("ListInvites after approve = (%+v, %v), want 1 invite", invites, err)
	}
	if invites[0].TargetHint != "early@example.com" || invites[0].MaxUses != 1 {
		t.Fatalf("created invite = %+v, want single-use early@example.com invite", invites[0])
	}
	if env.mailer.count() != 1 {
		t.Fatalf("approve sent %d emails, want 1", env.mailer.count())
	}
	sent := env.mailer.last()
	if sent.To != "early@example.com" {
		t.Fatalf("invite email To = %q, want early@example.com", sent.To)
	}
	if !strings.Contains(sent.Text, "/invite/"+invites[0].Code) {
		t.Fatalf("invite email missing invite link /invite/%s:\n%s", invites[0].Code, sent.Text)
	}

	// Repeated approve / dismiss-after-invite are rejected and never mint duplicate invites or overwrite 'invited'.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/admin/waitlist/"+first.ID+"/invite", adminCookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("second POST waitlist approve = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "err"); !strings.Contains(got, "no longer pending") {
		t.Fatalf("second waitlist approve err = %q, want no longer pending", got)
	}
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/admin/waitlist/"+first.ID+"/dismiss", adminCookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("dismiss after invite = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "err"); !strings.Contains(got, "no longer pending") {
		t.Fatalf("dismiss after invite err = %q, want no longer pending", got)
	}
	if _, _, err := env.pg.ApproveWaitlistAndCreateInvite(ctx, first.ID, admin.ID, ""); err != db.ErrConflict {
		t.Fatalf("ApproveWaitlistAndCreateInvite on invited row err = %v, want ErrConflict", err)
	}
	if err := env.pg.MarkWaitlistDismissed(ctx, first.ID); err != db.ErrConflict {
		t.Fatalf("MarkWaitlistDismissed on invited row err = %v, want ErrConflict", err)
	}
	if invites, _ := env.pg.ListInvites(ctx); len(invites) != 1 {
		t.Fatalf("re-approve minted duplicate invites; invites = %d", len(invites))
	}
	if env.mailer.count() != 1 {
		t.Fatalf("re-approve sent extra email; count = %d", env.mailer.count())
	}
	stillInvited, err := env.pg.GetWaitlistRequest(ctx, first.ID)
	if err != nil || stillInvited.Status != "invited" {
		t.Fatalf("waitlist row after stale dismiss = (%+v, %v), want invited", stillInvited, err)
	}

	// Approved request leaves the pending waitlist controls.
	_, adminBody = rwGet(t, env.client, env.ts.URL, "/admin/invites", adminCookie, "")
	if strings.Contains(adminBody, "/admin/waitlist/"+first.ID+"/invite") {
		t.Fatalf("approved waitlist request still rendered as pending")
	}

	// Second request: dismiss marks row dismissed without creating an invite or email.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/waitlist", nil, nil, url.Values{
		"email": {"later@example.com"},
		"note":  {"maybe next week"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /waitlist second = %d, want 303", resp.StatusCode)
	}
	rows, _ = env.pg.ListWaitlistRequests(ctx)
	var second db.WaitlistRequest
	for _, row := range rows {
		if row.Email == "later@example.com" {
			second = row
		}
	}
	if second.ID == "" || second.Status != "pending" {
		t.Fatalf("second waitlist request not pending: %+v", rows)
	}
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/admin/waitlist/"+second.ID+"/dismiss", adminCookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST waitlist dismiss = %d, want 303", resp.StatusCode)
	}
	dismissed, err := env.pg.GetWaitlistRequest(ctx, second.ID)
	if err != nil || dismissed.Status != "dismissed" || dismissed.InvitedAt != nil {
		t.Fatalf("dismissed waitlist row = (%+v, %v), want dismissed with nil invited_at", dismissed, err)
	}
	if invites, _ := env.pg.ListInvites(ctx); len(invites) != 1 {
		t.Fatalf("dismiss created extra invite; invites = %d", len(invites))
	}
	if env.mailer.count() != 1 {
		t.Fatalf("dismiss sent extra email; count = %d", env.mailer.count())
	}

	// Rate limiting bounds public waitlist spam per IP.
	spamStatuses := make([]int, 0, 11)
	var limitedResp *http.Response
	for i := 0; i < 11; i++ {
		resp, _ := rwPostForm(t, env.client, env.ts.URL, "/waitlist", nil, map[string]string{
			"X-Forwarded-For": "203.0.113.42",
		}, url.Values{
			"email": {fmt.Sprintf("spam%d@example.com", i)},
		})
		spamStatuses = append(spamStatuses, resp.StatusCode)
		if resp.StatusCode == http.StatusTooManyRequests {
			limitedResp = resp
		}
	}
	for i := 0; i < 10; i++ {
		if spamStatuses[i] != http.StatusSeeOther {
			t.Fatalf("waitlist request %d status = %d, want 303 (all=%v)", i, spamStatuses[i], spamStatuses)
		}
	}
	if spamStatuses[10] != http.StatusTooManyRequests {
		t.Fatalf("11th waitlist request status = %d, want 429 (all=%v)", spamStatuses[10], spamStatuses)
	}
	if limitedResp == nil || limitedResp.Header.Get("Retry-After") == "" {
		t.Fatalf("rate-limited waitlist response missing Retry-After")
	}
}
