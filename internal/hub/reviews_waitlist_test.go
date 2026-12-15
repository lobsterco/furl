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
	if err := env.pg.UpsertCollaborator(ctx, rp.ID, bob.ID, "read"); err != nil {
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

	// 2. Self-approval rejected (Web and JSON API), no review persisted.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, "/taylor/reef/pull/1/reviews", tCookie, nil, url.Values{
		"state": {"approved"},
		"body":  {"approving my own work"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("self-approval web = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "err"); got != "You cannot approve your own pull request" {
		t.Fatalf("self-approval web err = %q, want exact self-approval message", got)
	}
	resp, raw = rwPostJSON(t, env.client, env.ts.URL, "/api/v1/repos/taylor/reef/pulls/1/reviews", tTok, map[string]string{"state": "approved"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("self-approval API = %d %s, want 403", resp.StatusCode, raw)
	}
	_ = json.Unmarshal(raw, &apiErr)
	if apiErr.Error != "You cannot approve your own pull request" {
		t.Fatalf("self-approval API error = %q", apiErr.Error)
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
	for _, want := range []string{"✓ 1 approved", "✕ 1 changes requested", "Please fix tests", "Submit review", "@bob", "@alice"} {
		if !strings.Contains(html, want) {
			t.Fatalf("GET /pull/1 missing %q", want)
		}
	}
	if !strings.Contains(html, `<option value="approved">Approve</option>`) {
		t.Fatalf("non-author review form should offer Approve option")
	}
	_, authorHTML := rwGet(t, env.client, env.ts.URL, "/taylor/reef/pull/1", tCookie, "")
	if strings.Contains(authorHTML, `<option value="approved">Approve</option>`) {
		t.Fatalf("PR author page should hide Approve option")
	}
	if !strings.Contains(authorHTML, `value="changes_requested"`) {
		t.Fatalf("PR author page should still offer Request changes option")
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
