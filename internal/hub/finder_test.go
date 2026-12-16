package hub_test

import (
	"context"
	"encoding/json"
	"io"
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

type finderTestFixture struct {
	ctx      context.Context
	pg       *db.Store
	blobRoot store.Store
	env      *seed.Env
	ts       *httptest.Server
	cookie   *http.Cookie
	noRedir  *http.Client
	taylor   *db.User
}

func newFinderTestFixture(t *testing.T) *finderTestFixture {
	t.Helper()
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "finder-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	env := &seed.Env{
		DB:                 pg,
		ManagedStore:       blobRoot,
		BaseURL:            "https://hub.furl.dev",
		PrimaryAdminHandle: "taylor",
		Now:                time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC),
	}
	if _, err := seed.Run(ctx, env, []string{"large-tree", "branch-protection"}); err != nil {
		t.Fatalf("seed.Run: %v", err)
	}

	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("finder-test-secret-key-32-bytes!!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	taylor, err := pg.GetUserByHandle(ctx, "taylor")
	if err != nil {
		t.Fatalf("GetUserByHandle(taylor): %v", err)
	}
	sessTok, sessHash := hub.NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, taylor.ID, "finder-test", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return &finderTestFixture{
		ctx:      ctx,
		pg:       pg,
		blobRoot: blobRoot,
		env:      env,
		ts:       ts,
		cookie:   &http.Cookie{Name: "furl_hub_session", Value: sessTok},
		noRedir: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		taylor: taylor,
	}
}

func (f *finderTestFixture) get(t *testing.T, path string, cookie *http.Cookie, bearer string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, f.ts.URL+path, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := f.noRedir.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp, body
}

func (f *finderTestFixture) getFiles(t *testing.T, path string, cookie *http.Cookie, bearer string) (int, hub.FinderResponse, []byte) {
	t.Helper()
	resp, body := f.get(t, path, cookie, bearer)
	var out hub.FinderResponse
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET %s Content-Type = %q, want application/json; body=%s", path, ct, string(body))
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v; body=%s", path, err, string(body))
	}
	return resp.StatusCode, out, body
}

func finderPaths(files []hub.FinderFile) map[string]hub.FinderFile {
	out := make(map[string]hub.FinderFile, len(files))
	for _, f := range files {
		out[f.Path] = f
	}
	return out
}

func TestFinderAPIListsMainAndRefactoredRef(t *testing.T) {
	f := newFinderTestFixture(t)

	// Public repo: anonymous caller gets all 80+ files for the default branch.
	status, mainResp, body := f.getFiles(t, "/api/v1/repos/taylor/monorepo-atlas/files", nil, "")
	if status != http.StatusOK {
		t.Fatalf("GET files status = %d, want 200; body=%s", status, string(body))
	}
	if mainResp.Ref != "main" {
		t.Fatalf("Ref = %q, want main", mainResp.Ref)
	}
	if mainResp.Snapshot == "" {
		t.Fatalf("Snapshot is empty")
	}
	if mainResp.Encrypted || mainResp.Truncated {
		t.Fatalf("unexpected flags: encrypted=%v truncated=%v", mainResp.Encrypted, mainResp.Truncated)
	}
	if len(mainResp.Files) < 80 {
		t.Fatalf("main files = %d, want >= 80", len(mainResp.Files))
	}
	mainByPath := finderPaths(mainResp.Files)
	for _, want := range []string{
		"README.md",
		"services/gateway/main.go",
		"ml/pipelines/stage_01/run.py",
		".furl/views/dev.view",
	} {
		if _, ok := mainByPath[want]; !ok {
			t.Fatalf("main files missing %q", want)
		}
	}
	for _, entry := range mainResp.Files {
		if entry.Path == "" || entry.Kind != "file" {
			t.Fatalf("unexpected file entry: %+v", entry)
		}
	}
	if _, legacy := mainByPath["services/gateway/metrics.go"]; legacy {
		t.Fatalf("main should not contain metrics.go (only on feature branch)")
	}

	// Explicit feature branch ref returns its refactored file set.
	q := url.QueryEscape("feat/otel-telemetry-sweep")
	status, featResp, body := f.getFiles(t, "/api/v1/repos/taylor/monorepo-atlas/files?ref="+q, nil, "")
	if status != http.StatusOK {
		t.Fatalf("GET feature files status = %d, want 200; body=%s", status, string(body))
	}
	if featResp.Ref != "feat/otel-telemetry-sweep" {
		t.Fatalf("Ref = %q, want feat/otel-telemetry-sweep", featResp.Ref)
	}
	if featResp.Snapshot == "" || featResp.Snapshot == mainResp.Snapshot {
		t.Fatalf("feature snapshot = %q, want distinct from main %q", featResp.Snapshot, mainResp.Snapshot)
	}
	featByPath := finderPaths(featResp.Files)
	for _, want := range []string{
		"services/gateway/metrics.go",
		"services/notifications/handler.go",
		"web/components/Widget01.tsx",
	} {
		if _, ok := featByPath[want]; !ok {
			t.Fatalf("feature files missing %q", want)
		}
	}
	for _, gone := range []string{
		"docs/rfcs/rfc-001.md",
		"ml/pipelines/stage_01/run.py",
	} {
		if _, ok := featByPath[gone]; ok {
			t.Fatalf("feature files unexpectedly contain deleted path %q", gone)
		}
	}
}

func TestFinderAPIPrivateRepoAuth(t *testing.T) {
	f := newFinderTestFixture(t)
	path := "/api/v1/repos/taylor/release-vault/files"

	// Anonymous caller on private repo: JSON 401/403, never an HTML redirect.
	resp, body := f.get(t, path, nil, "")
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("anonymous private repo status = %d, want 401 or 403; body=%s", resp.StatusCode, string(body))
	}
	if resp.StatusCode == http.StatusSeeOther || resp.StatusCode == http.StatusFound {
		t.Fatalf("anonymous private repo redirected instead of JSON error")
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var errBody map[string]string
	if err := json.Unmarshal(body, &errBody); err != nil || errBody["error"] == "" {
		t.Fatalf("expected JSON error body, got %q (err=%v)", string(body), err)
	}

	// Owner with session cookie is allowed.
	status, ownerResp, ownerBody := f.getFiles(t, path, f.cookie, "")
	if status != http.StatusOK {
		t.Fatalf("owner GET files = %d, want 200; body=%s", status, string(ownerBody))
	}
	if _, ok := finderPaths(ownerResp.Files)["README.md"]; !ok {
		t.Fatalf("owner response missing README.md")
	}

	// Collaborator (carol, read role) with Bearer token is allowed.
	carol, err := f.pg.GetUserByHandle(f.ctx, "carol")
	if err != nil {
		t.Fatalf("GetUserByHandle(carol): %v", err)
	}
	tok, prefix, hash := hub.NewAPIToken()
	if _, err := f.pg.CreateAPIToken(f.ctx, db.APIToken{
		UserID:      carol.ID,
		Name:        "finder-collab",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	status, collabResp, collabBody := f.getFiles(t, path, nil, tok)
	if status != http.StatusOK {
		t.Fatalf("collaborator Bearer GET files = %d, want 200; body=%s", status, string(collabBody))
	}
	if len(collabResp.Files) == 0 {
		t.Fatalf("collaborator response returned no files")
	}
}

func TestFinderAPIEncryptedRepoReturnsFlaggedEmptyList(t *testing.T) {
	f := newFinderTestFixture(t)

	rp, err := f.pg.CreateRepo(f.ctx, db.Repo{
		OwnerID:       f.taylor.ID,
		Name:          "encrypted-vault",
		Description:   "encrypted finder fixture",
		Visibility:    "public",
		StorageMode:   "managed",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	sub, err := store.SubStore(f.blobRoot, rp.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore: %v", err)
	}
	if _, err := sub.PutIfAbsent(f.ctx, "config.json", strings.NewReader(`{"format_version":1,"encryption":{"kind":"age","recipients":["age1test"]}}`)); err != nil {
		t.Fatalf("write encrypted config.json: %v", err)
	}

	status, out, body := f.getFiles(t, "/api/v1/repos/taylor/encrypted-vault/files", nil, "")
	if status != http.StatusOK {
		t.Fatalf("encrypted GET files status = %d, want 200; body=%s", status, string(body))
	}
	if !out.Encrypted {
		t.Fatalf("expected encrypted=true in response: %s", string(body))
	}
	if len(out.Files) != 0 {
		t.Fatalf("expected empty files list, got %d", len(out.Files))
	}
	if !strings.Contains(string(body), `"files":[]`) {
		t.Fatalf("expected files to encode as [], got %s", string(body))
	}
}

func TestFinderRepoPageIncludesTriggerAndModal(t *testing.T) {
	f := newFinderTestFixture(t)

	resp, body := f.get(t, "/taylor/monorepo-atlas", f.cookie, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET repo page = %d, want 200", resp.StatusCode)
	}
	html := string(body)
	for _, want := range []string{
		`Find file (t / ⌘K)`,
		`id="fuzzy-open"`,
		`id="ff-overlay"`,
		`id="ff-modal"`,
		`id="ff-input"`,
		`id="ff-results"`,
		`data-owner="taylor"`,
		`data-repo="monorepo-atlas"`,
		`data-ref="main"`,
		`<script src="/static/hub.js"></script>`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("repo page missing expected fuzzy finder markup %q", want)
		}
	}
	jsResp, jsBody := f.get(t, "/static/hub.js", nil, "")
	if jsResp.StatusCode != http.StatusOK || !strings.Contains(string(jsBody), `/files?ref=`) {
		t.Fatalf("GET /static/hub.js = %d, expected /files?ref= in static finder script", jsResp.StatusCode)
	}
}
