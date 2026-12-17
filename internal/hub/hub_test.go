package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/storetest"
	"github.com/lobsterco/furl/internal/view"
)

func newTestHub(t *testing.T) (*hub.Server, *db.Store, *httptest.Server) {
	t.Helper()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "managed-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("test-hub-secret-key-32-bytes-long!!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, pg, ts
}

func TestHubStoreContract(t *testing.T) {
	srv, pg, ts := newTestHub(t)
	ctx := context.Background()

	if _, err := srv.EnsureBootstrapAdmin(ctx, "owner", "owner@example.com", "supersecret123"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	u, err := pg.GetUserByHandle(ctx, "owner")
	if err != nil {
		t.Fatalf("GetUserByHandle: %v", err)
	}
	plainTok, prefix, hash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      u.ID,
		Name:        "contract-test",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	if _, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID:     u.ID,
		Name:        "contract",
		Visibility:  "private",
		StorageMode: "managed",
	}); err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}

	hubStore, err := store.NewHub(ts.URL+"/owner/contract", plainTok, ts.Client())
	if err != nil {
		t.Fatalf("store.NewHub: %v", err)
	}

	// PutIfAbsent + Get + GetRange + duplicate ErrAlreadyExists.
	payload := []byte("0123456789abcdef-hub-pack-bytes")
	etag, err := hubStore.PutIfAbsent(ctx, "packs/abc.pack", bytes.NewReader(payload))
	if err != nil || etag == "" {
		t.Fatalf("PutIfAbsent: etag=%q err=%v", etag, err)
	}
	if _, err := hubStore.PutIfAbsent(ctx, "packs/abc.pack", bytes.NewReader(payload)); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("duplicate PutIfAbsent = %v, want ErrAlreadyExists", err)
	}
	rc, gotTag, err := hubStore.Get(ctx, "packs/abc.pack")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) || gotTag != etag {
		t.Fatalf("Get mismatch: got=%q tag=%q want=%q", string(got), gotTag, etag)
	}
	rrc, err := hubStore.GetRange(ctx, "packs/abc.pack", 10, 6)
	if err != nil {
		t.Fatalf("GetRange: %v", err)
	}
	gotRange, _ := io.ReadAll(rrc)
	_ = rrc.Close()
	if string(gotRange) != "abcdef" {
		t.Fatalf("GetRange = %q, want abcdef", string(gotRange))
	}

	// List & ListAfter.
	if _, err := hubStore.PutIfAbsent(ctx, "packs/def.pack", strings.NewReader("two")); err != nil {
		t.Fatalf("PutIfAbsent 2: %v", err)
	}
	all, err := hubStore.List(ctx, "packs/")
	if err != nil || len(all) != 2 {
		t.Fatalf("List = (%+v, %v)", all, err)
	}
	after, err := hubStore.ListAfter(ctx, "packs/", "packs/abc.pack")
	if err != nil || len(after) != 1 || after[0].Key != "packs/def.pack" {
		t.Fatalf("ListAfter = (%+v, %v)", after, err)
	}

	// 16-goroutine CompareAndSwap race on a ref: exactly one winner.
	refTag, err := hubStore.CompareAndSwap(ctx, "refs/branches/race", "", strings.NewReader(`{"snapshot":"s0"}`))
	if err != nil || refTag == "" {
		t.Fatalf("initial ref CAS: tag=%q err=%v", refTag, err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := hubStore.CompareAndSwap(ctx, "refs/branches/race", refTag, strings.NewReader(`{"snapshot":"s1"}`)); err == nil {
				wins.Add(1)
			} else if !errors.Is(err, store.ErrPreconditionFailed) {
				t.Errorf("unexpected CAS loser error: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 CAS winner out of 16 racers, got %d", wins.Load())
	}

	// Delete + ErrNotFound.
	if err := hubStore.Delete(ctx, "packs/def.pack"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := hubStore.Get(ctx, "packs/def.pack"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get deleted = %v, want ErrNotFound", err)
	}
}

func TestHubEndToEndAuthPushCloneBranchProtectionAndBrowse(t *testing.T) {
	srv, pg, ts := newTestHub(t)
	ctx := context.Background()

	// 1. Bootstrap admin & verify password login API.
	created, err := srv.EnsureBootstrapAdmin(ctx, "taylor", "taylor@example.com", "correcthorsebattery")
	if err != nil || !created {
		t.Fatalf("EnsureBootstrapAdmin = (%v, %v)", created, err)
	}

	loginBody, _ := json.Marshal(map[string]string{
		"username":   "taylor",
		"password":   "correcthorsebattery",
		"token_name": "test-cli",
	})
	resp, err := ts.Client().Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/login failed: err=%v status=%v", err, resp.StatusCode)
	}
	var loginOut struct {
		Token  string `json:"token"`
		Handle string `json:"handle"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&loginOut); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	_ = resp.Body.Close()
	if loginOut.Handle != "taylor" || !strings.HasPrefix(loginOut.Token, "furl_") {
		t.Fatalf("unexpected login response: %+v", loginOut)
	}

	// 2. Verify invite-only gate & device-code flow.
	admin, err := pg.GetUserByHandle(ctx, "taylor")
	if err != nil {
		t.Fatalf("GetUserByHandle: %v", err)
	}
	inv, err := pg.CreateInvite(ctx, db.Invite{CreatedBy: admin.ID, MaxUses: 1, Note: "dev"})
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	devStartResp, err := ts.Client().Post(ts.URL+"/api/v1/auth/device/start", "application/json", strings.NewReader(`{}`))
	if err != nil || devStartResp.StatusCode != http.StatusOK {
		t.Fatalf("device start failed: %v", err)
	}
	var devStart struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURIComplete string `json:"verification_uri_complete"`
	}
	_ = json.NewDecoder(devStartResp.Body).Decode(&devStart)
	_ = devStartResp.Body.Close()
	if !strings.HasSuffix(devStart.VerificationURIComplete, "/device?code="+devStart.UserCode) {
		t.Fatalf("unexpected verification_uri_complete: %q", devStart.VerificationURIComplete)
	}

	// Verify /favicon.ico, /static/favicon.svg, and clean tab title.
	favResp, err := ts.Client().Get(ts.URL + "/favicon.ico")
	if err != nil || favResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /favicon.ico = (%v, %v), want 200", err, favResp.StatusCode)
	}
	_ = favResp.Body.Close()
	assertPageContains(t, ts.Client(), ts.URL+"/login", "<title>Sign in · furl hub</title>", `/static/favicon.svg`)

	// Approve device code as admin, then poll to exchange for a CLI token.
	if err := pg.ApproveDeviceCode(ctx, devStart.UserCode, admin.ID); err != nil {
		t.Fatalf("ApproveDeviceCode: %v", err)
	}
	pollBody, _ := json.Marshal(map[string]string{"device_code": devStart.DeviceCode})
	pollResp, err := ts.Client().Post(ts.URL+"/api/v1/auth/device/poll", "application/json", bytes.NewReader(pollBody))
	if err != nil || pollResp.StatusCode != http.StatusOK {
		t.Fatalf("device poll failed: err=%v status=%v", err, pollResp.StatusCode)
	}
	var pollOut struct {
		Token  string `json:"token"`
		Handle string `json:"handle"`
	}
	_ = json.NewDecoder(pollResp.Body).Decode(&pollOut)
	_ = pollResp.Body.Close()
	if pollOut.Handle != "taylor" || !strings.HasPrefix(pollOut.Token, "furl_") {
		t.Fatalf("unexpected device poll output: %+v", pollOut)
	}

	// Verify invite consumption on registration.
	alicePW, err := hub.HashPassword("alicepassword123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	alice, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:       "alice",
		PasswordHash: alicePW,
		InviteCode:   inv.Code,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	if !hub.VerifyPassword("alicepassword123", alice.PasswordHash) {
		t.Fatalf("VerifyPassword failed for alice")
	}

	// 3. Create repo via JSON API.
	createReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos",
		strings.NewReader(`{"name":"reef","description":"Reef MVP","visibility":"public","storage_mode":"managed"}`))
	createReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	createReq.Header.Set("Content-Type", "application/json")
	cResp, err := ts.Client().Do(createReq)
	if err != nil || cResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/repos failed: err=%v status=%v", err, cResp.StatusCode)
	}
	_ = cResp.Body.Close()

	// 4. Real furl Init + Commit (with -k metric) + Push to Hub remote!
	t.Setenv("FURL_HUB_TOKEN", loginOut.Token)
	remoteURI := ts.URL + "/taylor/reef"

	srcDir := filepath.Join(t.TempDir(), "reef-src")
	r, err := repo.Init(srcDir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()

	if err := os.WriteFile(filepath.Join(srcDir, "README.md"), []byte("# Reef on Furl Hub\nHello direct-to-blob!"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "src"), 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "src", "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	snap1, err := r.Commit(ctx, "add reef skeleton", map[string]string{"val_loss": "0.382"}, false)
	if err != nil {
		t.Fatalf("r.Commit: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("r.Push: %v", err)
	}

	// 5. Post a CI commit status onto snap1.
	stReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/statuses/"+snap1,
		strings.NewReader(`{"context":"ci/unit","state":"success","description":"passed"}`))
	stReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	stReq.Header.Set("Content-Type", "application/json")
	stResp, err := ts.Client().Do(stReq)
	if err != nil || stResp.StatusCode != http.StatusOK {
		t.Fatalf("POST status failed: err=%v status=%v", err, stResp.StatusCode)
	}
	_ = stResp.Body.Close()

	// 6. Browse live Prolly tree, file viewer, and commits page via Web UI!
	assertPageContains(t, ts.Client(), ts.URL+"/taylor/reef", "README.md", "src/", "Hello direct-to-blob!", "ci/unit: success")
	assertPageContains(t, ts.Client(), ts.URL+"/taylor/reef/blob/main/src/main.go", "package main")
	assertPageContains(t, ts.Client(), ts.URL+"/taylor/reef/commits/main", "add reef skeleton", "val_loss", "0.382")

	// 7. Clone from Hub into a brand-new checkout and verify exact bytes!
	cloneDir := filepath.Join(t.TempDir(), "reef-clone")
	cloned, err := repo.Clone(ctx, remoteURI, cloneDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("repo.Clone from Hub: %v", err)
	}
	defer func() { _ = cloned.Close() }()
	gotReadme, err := os.ReadFile(filepath.Join(cloneDir, "README.md"))
	if err != nil || string(gotReadme) != "# Reef on Furl Hub\nHello direct-to-blob!" {
		t.Fatalf("cloned README = %q, err=%v", string(gotReadme), err)
	}

	// 8. Enable branch protection on main and verify direct push is blocked!
	dbRepo, err := pg.GetRepoByOwnerName(ctx, "taylor", "reef")
	if err != nil {
		t.Fatalf("GetRepoByOwnerName: %v", err)
	}
	if _, err := pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:         dbRepo.ID,
		Pattern:        "main",
		RequirePR:      true,
		AllowForcePush: false,
	}); err != nil {
		t.Fatalf("UpsertBranchRule: %v", err)
	}

	if err := os.WriteFile(filepath.Join(srcDir, "README.md"), []byte("# Direct push attempt"), 0o644); err != nil {
		t.Fatalf("write README 2: %v", err)
	}
	snap2, err := r.Commit(ctx, "try direct push to protected main", nil, false)
	if err != nil {
		t.Fatalf("r.Commit 2: %v", err)
	}
	if err := r.Push(ctx); !errors.Is(err, store.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied pushing to protected main, got: %v", err)
	}
	// Verify preflight rejected BEFORE uploading snap2 to remote blob storage!
	hubSt, _ := store.NewHub(remoteURI, loginOut.Token, ts.Client())
	if _, _, gerr := hubSt.Get(ctx, "snapshots/"+snap2+".json"); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("preflight should have prevented uploading snap2 before rejecting protected main, got err=%v", gerr)
	}

	// Pushing to a non-protected feature branch must still succeed!
	if _, err := r.Fork(ctx, "feat-1", "HEAD", "", true, view.FullSpec()); err != nil {
		t.Fatalf("r.Fork feat-1: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("r.Push feat-1 failed: %v", err)
	}
}

func TestHubDirectPresignedS3PushClone(t *testing.T) {
	ctx := context.Background()
	prov := storetest.Acquire(t)
	rootStore := storetest.Open(t, ctx, prov)
	storetest.Cleanup(t, rootStore)

	if _, ok := store.AsPresigner(rootStore); !ok {
		t.Skipf("provider %s does not expose S3/R2 Presigner", prov.Kind)
	}

	pg := db.OpenTestDB(t)
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: rootStore,
		SecretKey:    []byte("test-hub-s3-presign-secret-key-32b!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	if _, err := srv.EnsureBootstrapAdmin(ctx, "taylor", "t@example.com", "presignedpass123"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	u, _ := pg.GetUserByHandle(ctx, "taylor")
	tok, prefix, hash := hub.NewAPIToken()
	_, _ = pg.CreateAPIToken(ctx, db.APIToken{UserID: u.ID, Name: "s3-test", TokenPrefix: prefix, TokenHash: hash, Scopes: "repo:write"})
	if _, err := pg.CreateRepo(ctx, db.Repo{OwnerID: u.ID, Name: "weights", Visibility: "private", StorageMode: "managed"}); err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}

	// Verify sign-put returns a native S3/R2 presigned URL (never Hub's /objects/blob proxy).
	signReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos/taylor/weights/objects/sign-put", strings.NewReader(`{"key":"packs/test.pack"}`))
	signReq.Header.Set("Authorization", "Bearer "+tok)
	signReq.Header.Set("Content-Type", "application/json")
	signResp, err := ts.Client().Do(signReq)
	if err != nil || signResp.StatusCode != http.StatusOK {
		t.Fatalf("sign-put failed: err=%v status=%v", err, signResp.StatusCode)
	}
	var pr store.PresignedRequest
	_ = json.NewDecoder(signResp.Body).Decode(&pr)
	_ = signResp.Body.Close()
	if !strings.Contains(pr.URL, "X-Amz-Signature") || strings.Contains(pr.URL, "/objects/blob") {
		t.Fatalf("expected direct S3/R2 presigned URL, got %+v", pr)
	}

	// Full direct-to-S3 furl Init -> Commit (2 MiB binary + README) -> Push -> Clone!
	t.Setenv("FURL_HUB_TOKEN", tok)
	remoteURI := ts.URL + "/taylor/weights"
	srcDir := filepath.Join(t.TempDir(), "src")
	r, err := repo.Init(srcDir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()

	bigBlob := bytes.Repeat([]byte("furl-direct-to-r2-pack!"), 100_000)
	if err := os.WriteFile(filepath.Join(srcDir, "model.bin"), bigBlob, 0o644); err != nil {
		t.Fatalf("write model.bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "README.md"), []byte("# Direct-to-R2 ML Repo"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if _, err := r.Commit(ctx, "upload 2.3MB checkpoint", map[string]string{"epoch": "1"}, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push via direct S3 presigned URLs: %v", err)
	}

	cloneDir := filepath.Join(t.TempDir(), "clone")
	cloned, err := repo.Clone(ctx, remoteURI, cloneDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("Clone via direct S3 presigned URLs: %v", err)
	}
	defer func() { _ = cloned.Close() }()
	got, err := os.ReadFile(filepath.Join(cloneDir, "model.bin"))
	if err != nil || !bytes.Equal(got, bigBlob) {
		t.Fatalf("cloned model.bin mismatch: len=%d want=%d err=%v", len(got), len(bigBlob), err)
	}
}

func TestHubSecurityHardening(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "sec-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("security-regression-test-secret-32b!"),
		InviteOnly:   true,
		PrivateAlpha: true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	if _, err := srv.EnsureBootstrapAdmin(ctx, "taylor", "t@example.com", "adminpass123"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	admin, _ := pg.GetUserByHandle(ctx, "taylor")
	adminTok, aPrefix, aHash := hub.NewAPIToken()
	_, _ = pg.CreateAPIToken(ctx, db.APIToken{UserID: admin.ID, Name: "admin", TokenPrefix: aPrefix, TokenHash: aHash, Scopes: "repo:write"})

	inv, _ := pg.CreateInvite(ctx, db.Invite{CreatedBy: admin.ID, MaxUses: 1})
	alicePW, _ := hub.HashPassword("alicepass123")
	alice, err := pg.CreateUser(ctx, db.CreateUserParams{Handle: "alice", PasswordHash: alicePW, InviteCode: inv.Code})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	aliceTok, alPrefix, alHash := hub.NewAPIToken()
	_, _ = pg.CreateAPIToken(ctx, db.APIToken{UserID: alice.ID, Name: "alice", TokenPrefix: alPrefix, TokenHash: alHash, Scopes: "repo:write"})

	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: admin.ID, Name: "sec", Visibility: "public", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}

	// #7: PrivateAlpha blocks unauthenticated /api/v1/* reads even on public repos.
	unauthResp, err := ts.Client().Get(ts.URL + "/api/v1/repos/taylor/sec")
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("PrivateAlpha unauth API GET = (%v, %v), want 401", err, unauthResp.StatusCode)
	}
	_ = unauthResp.Body.Close()

	// #2: BYOBS blocks non-admins, file:// LFI, and private/metadata storage_endpoint SSRF.
	for _, tc := range []struct {
		name   string
		token  string
		body   string
		status int
	}{
		{"non-admin-byobs", aliceTok, `{"name":"b1","storage_mode":"byobs","storage_uri":"s3://ext-bucket/p"}`, http.StatusForbidden},
		{"file-lfi", adminTok, `{"name":"b2","storage_mode":"byobs","storage_uri":"file:///etc"}`, http.StatusBadRequest},
		{"metadata-ssrf", adminTok, `{"name":"b3","storage_mode":"byobs","storage_uri":"s3://ext-bucket/p","storage_endpoint":"http://169.254.169.254/latest"}`, http.StatusBadRequest},
	} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil || resp.StatusCode != tc.status {
			t.Fatalf("BYOBS %s: got status %v (err=%v), want %d", tc.name, resp.StatusCode, err, tc.status)
		}
		_ = resp.Body.Close()
	}

	// Push a commit containing an HTML file for #1 (XSS) & #3 (immutable overwrite) & #5 (branch rules).
	t.Setenv("FURL_HUB_TOKEN", adminTok)
	srcDir := filepath.Join(t.TempDir(), "sec-src")
	r, err := repo.Init(srcDir, ts.URL+"/taylor/sec", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(srcDir, "poc.html"), []byte("<!doctype html><script>alert(1)</script>"), 0o644); err != nil {
		t.Fatalf("write poc.html: %v", err)
	}
	snap1, err := r.Commit(ctx, "add html", nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// #1: /raw/ must sandbox HTML and force download (never inline text/html).
	rawReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/sec/raw/main/poc.html", nil)
	rawReq.Header.Set("Authorization", "Bearer "+adminTok)
	rawResp, err := ts.Client().Do(rawReq)
	if err != nil || rawResp.StatusCode != http.StatusOK {
		t.Fatalf("GET raw poc.html failed: err=%v status=%v", err, rawResp.StatusCode)
	}
	_ = rawResp.Body.Close()
	if ct := rawResp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("raw HTML Content-Type = %q, want application/octet-stream", ct)
	}
	if cd := rawResp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Fatalf("raw HTML Content-Disposition = %q, want attachment", cd)
	}
	if csp := rawResp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("raw HTML CSP = %q, want sandbox", csp)
	}

	// #3: Disallowed key in sign-put & immutable snapshot overwrite via objects/cas must be rejected.
	badPutReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos/taylor/sec/objects/sign-put", strings.NewReader(`{"key":"arbitrary/evil.txt"}`))
	badPutReq.Header.Set("Authorization", "Bearer "+adminTok)
	badPutResp, err := ts.Client().Do(badPutReq)
	if err != nil || badPutResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("sign-put disallowed key = %v (err=%v), want 400", badPutResp.StatusCode, err)
	}
	_ = badPutResp.Body.Close()

	casReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/repos/taylor/sec/objects/cas/snapshots/"+snap1+".json", strings.NewReader(`{"tampered":true}`))
	casReq.Header.Set("Authorization", "Bearer "+adminTok)
	casReq.Header.Set("If-Match", `"any-etag"`)
	casResp, err := ts.Client().Do(casReq)
	if err != nil || casResp.StatusCode != http.StatusForbidden {
		t.Fatalf("immutable snapshot overwrite via CAS = %v (err=%v), want 403", casResp.StatusCode, err)
	}
	_ = casResp.Body.Close()

	// #5: Branch protection rejects malformed ref JSON, stale ETag, and forged dummy signature.
	_, _ = pg.UpsertBranchRule(ctx, db.BranchRule{RepoID: rp.ID, Pattern: "release/*", RequirePR: false, AllowForcePush: false, RequireSigned: true})
	malReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/repos/taylor/sec/refs/branches/release/v1", strings.NewReader(`{}`))
	malReq.Header.Set("Authorization", "Bearer "+adminTok)
	malReq.Header.Set("If-None-Match", "*")
	malResp, err := ts.Client().Do(malReq)
	if err != nil || malResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed protected ref = %v (err=%v), want 400", malResp.StatusCode, err)
	}
	_ = malResp.Body.Close()

	// Unsigned snapshot (snap1) must fail require_signed on release/v1.
	unsigReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/repos/taylor/sec/refs/branches/release/v1", strings.NewReader(`{"snapshot":"`+snap1+`"}`))
	unsigReq.Header.Set("Authorization", "Bearer "+adminTok)
	unsigReq.Header.Set("If-None-Match", "*")
	unsigResp, err := ts.Client().Do(unsigReq)
	if err != nil || unsigResp.StatusCode != http.StatusForbidden {
		t.Fatalf("unsigned commit on require_signed branch = %v (err=%v), want 403", unsigResp.StatusCode, err)
	}
	_ = unsigResp.Body.Close()

	// Whitespace branch name via API must be rejected with 400 (cannot brick ListBranches).
	wsReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/repos/taylor/sec/refs/branches/foo%20bar", strings.NewReader(`{"snapshot":"`+snap1+`"}`))
	wsReq.Header.Set("Authorization", "Bearer "+adminTok)
	wsReq.Header.Set("If-None-Match", "*")
	wsResp, err := ts.Client().Do(wsReq)
	if err != nil || wsResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("whitespace branch ref PUT = %v (err=%v), want 400", wsResp.StatusCode, err)
	}
	_ = wsResp.Body.Close()

	// Web UI branch create must also enforce branch protection (require_signed on release/*).
	sessPlain2, sessHash2 := hub.NewSessionToken()
	_ = pg.CreateSession(ctx, sessHash2, admin.ID, "test2", rp.CreatedAt.Add(24*60*60*1e9))
	noRedir2 := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	wbReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/sec/branches/create", strings.NewReader("name=release/v2&from=main"))
	wbReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wbReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sessPlain2})
	wbResp, err := noRedir2.Do(wbReq)
	if err != nil {
		t.Fatalf("POST web branch create: %v", err)
	}
	_ = wbResp.Body.Close()
	if !strings.Contains(wbResp.Header.Get("Location"), "err=") {
		t.Fatalf("expected branch protection error redirect, got Location=%q", wbResp.Header.Get("Location"))
	}
	// Confirm release/v2 was NOT created in blob storage.
	getRelReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/repos/taylor/sec/refs/branches/release/v2", nil)
	getRelReq.Header.Set("Authorization", "Bearer "+adminTok)
	getRelResp, err := ts.Client().Do(getRelReq)
	if err != nil || getRelResp.StatusCode != http.StatusNotFound {
		t.Fatalf("protected release/v2 should not exist, got status %v (err=%v)", getRelResp.StatusCode, err)
	}
	_ = getRelResp.Body.Close()

	// #6: Cookie-authenticated cross-origin POST to /api/v1/repos must be rejected (CSRF).
	sessPlain, sessHash := hub.NewSessionToken()
	_ = pg.CreateSession(ctx, sessHash, admin.ID, "test", rp.CreatedAt.Add(24*60*60*1e9))
	csrfReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos", strings.NewReader(`{"name":"csrf-repo"}`))
	csrfReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sessPlain})
	csrfReq.Header.Set("Origin", "https://evil.furl.sh")
	csrfResp, err := ts.Client().Do(csrfReq)
	if err != nil || csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin cookie POST /api/v1/repos = %v (err=%v), want 403", csrfResp.StatusCode, err)
	}
	_ = csrfResp.Body.Close()

	// #4: Private/metadata webhook URL rejected on settings save.
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	whReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/sec/settings",
		strings.NewReader("description=ok&visibility=public&default_branch=main&webhook_url=http://169.254.169.254/latest/meta-data"))
	whReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	whReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sessPlain})
	whResp, err := noRedir.Do(whReq)
	if err != nil {
		t.Fatalf("POST settings webhook: %v", err)
	}
	_ = whResp.Body.Close()
	reloaded, _ := pg.GetRepoByID(ctx, rp.ID)
	if reloaded.WebhookURL != "" {
		t.Fatalf("private webhook URL was saved: %q", reloaded.WebhookURL)
	}
}

func TestHubAdminEmailsBootstrapAndAdminToggle(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "admin-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("admin-bootstrap-test-secret-32b!!"),
		InviteOnly:   true,
		AdminEmails:  []string{"alt-admin@example.org", "admin@example.com"},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. Non-allowlisted email cannot register without invite even when DB is empty.
	r1, err := noRedir.Post(ts.URL+"/register", "application/x-www-form-urlencoded",
		strings.NewReader("handle=stranger&email=stranger@example.com&password=password1234"))
	if err != nil || r1.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin bootstrap = (%v, %v), want 403", err, r1.StatusCode)
	}
	_ = r1.Body.Close()

	// 2. Allowlisted email registers first user with NO invite and becomes admin!
	r2, err := noRedir.Post(ts.URL+"/register", "application/x-www-form-urlencoded",
		strings.NewReader("handle=taylor&email=Admin@Example.com&password=mychosenpassword"))
	if err != nil || r2.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin email bootstrap = (%v, %v), want 303", err, r2.StatusCode)
	}
	var adminCookie *http.Cookie
	for _, c := range r2.Cookies() {
		if c.Name == "furl_hub_session" {
			adminCookie = c
		}
	}
	_ = r2.Body.Close()
	if adminCookie == nil {
		t.Fatalf("expected session cookie after bootstrap signup")
	}
	taylor, err := pg.GetUserByHandle(ctx, "taylor")
	if err != nil || !taylor.IsAdmin {
		t.Fatalf("bootstrapped taylor = (%+v, %v), want IsAdmin=true", taylor, err)
	}

	// 3. After first user exists, unverified /register CANNOT spoof the second admin email without an invite!
	r3, err := noRedir.Post(ts.URL+"/register", "application/x-www-form-urlencoded",
		strings.NewReader("handle=spoofer&email=alt-admin@example.org&password=password1234"))
	if err != nil || r3.StatusCode != http.StatusForbidden {
		t.Fatalf("post-bootstrap spoof attempt = (%v, %v), want 403", err, r3.StatusCode)
	}
	_ = r3.Body.Close()

	// 4. Invite a teammate, then promote them to admin via /admin/users/{id}/admin!
	inv, err := pg.CreateInvite(ctx, db.Invite{CreatedBy: taylor.ID, MaxUses: 1})
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	bobPW, _ := hub.HashPassword("bobpassword123")
	bob, err := pg.CreateUser(ctx, db.CreateUserParams{Handle: "bob", Email: "bob@example.com", PasswordHash: bobPW, InviteCode: inv.Code})
	if err != nil || bob.IsAdmin {
		t.Fatalf("CreateUser bob = (%+v, %v), want IsAdmin=false", bob, err)
	}

	promoteReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/users/"+bob.ID+"/admin", strings.NewReader("is_admin=true"))
	promoteReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	promoteReq.AddCookie(adminCookie)
	pResp, err := noRedir.Do(promoteReq)
	if err != nil || pResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("promote bob = (%v, %v), want 303", err, pResp.StatusCode)
	}
	_ = pResp.Body.Close()
	bobReloaded, _ := pg.GetUserByID(ctx, bob.ID)
	if !bobReloaded.IsAdmin {
		t.Fatalf("expected bob to be promoted to admin")
	}

	// 5. Admin cannot demote themselves.
	selfReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/users/"+taylor.ID+"/admin", strings.NewReader("is_admin=false"))
	selfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	selfReq.AddCookie(adminCookie)
	sResp, err := noRedir.Do(selfReq)
	if err != nil {
		t.Fatalf("self demote: %v", err)
	}
	_ = sResp.Body.Close()
	taylorReloaded, _ := pg.GetUserByID(ctx, taylor.ID)
	if !taylorReloaded.IsAdmin {
		t.Fatalf("admin should not be able to demote themselves")
	}
}

type captureMailer struct {
	mu   sync.Mutex
	msgs []hub.EmailMessage
}

func (m *captureMailer) Send(_ context.Context, msg hub.EmailMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.msgs = append(m.msgs, msg)
	return nil
}

func (m *captureMailer) last() hub.EmailMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.msgs[len(m.msgs)-1]
}

func (m *captureMailer) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.msgs)
}

func extractTokenFromEmail(t *testing.T, text string) string {
	t.Helper()
	re := regexp.MustCompile(`token=([A-Za-z0-9_-]+)`)
	m := re.FindStringSubmatch(text)
	if len(m) != 2 {
		t.Fatalf("could not extract token from email:\n%s", text)
	}
	return m[1]
}

func TestHubEmailVerificationMagicLinkPasswordResetAndInvites(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "mail-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	mailer := &captureMailer{}
	srv, err := hub.New(hub.Config{
		DB:                   pg,
		ManagedStore:         blobRoot,
		SecretKey:            []byte("email-auth-test-secret-key-32b!!"),
		InviteOnly:           true,
		RequireVerifiedEmail: true,
		AdminEmails:          []string{"admin@example.com", "alt-admin@example.org"},
		Mailer:               mailer,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. Register allowlisted admin email when RequireVerifiedEmail=true:
	//    allowed without invite, starts unverified + non-admin until email link clicked.
	regResp, err := noRedir.Post(ts.URL+"/register", "application/x-www-form-urlencoded",
		strings.NewReader("handle=taylor&email=admin@example.com&password=initialpass123"))
	if err != nil || regResp.StatusCode != http.StatusOK {
		t.Fatalf("register = (%v, %v), want 200 Check your inbox", err, regResp.StatusCode)
	}
	for _, c := range regResp.Cookies() {
		if c.Name == "furl_hub_session" {
			t.Fatalf("unverified registration must not issue a session cookie")
		}
	}
	_ = regResp.Body.Close()
	if mailer.count() != 1 {
		t.Fatalf("expected 1 verification email, got %d", mailer.count())
	}
	uBefore, _ := pg.GetUserByHandle(ctx, "taylor")
	if uBefore.IsEmailVerified() || uBefore.IsAdmin {
		t.Fatalf("user before verification should be unverified & non-admin: %+v", uBefore)
	}

	// Unverified login via web and CLI API must be rejected with 403.
	webLogin, _ := noRedir.Post(ts.URL+"/login", "application/x-www-form-urlencoded",
		strings.NewReader("username=taylor&password=initialpass123"))
	if webLogin.StatusCode != http.StatusForbidden {
		t.Fatalf("unverified web login = %d, want 403", webLogin.StatusCode)
	}
	_ = webLogin.Body.Close()

	apiLogin, _ := noRedir.Post(ts.URL+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"username":"taylor","password":"initialpass123"}`))
	if apiLogin.StatusCode != http.StatusForbidden {
		t.Fatalf("unverified API login = %d, want 403", apiLogin.StatusCode)
	}
	_ = apiLogin.Body.Close()

	// Unverified account must NOT receive a magic link (prevents blessing an unverified password).
	unvMagic, _ := noRedir.Post(ts.URL+"/auth/magic/request", "application/x-www-form-urlencoded",
		strings.NewReader("email=admin@example.com"))
	if unvMagic.StatusCode != http.StatusOK || mailer.count() != 1 {
		t.Fatalf("unverified magic request: status=%d mails=%d (want 200, 1)", unvMagic.StatusCode, mailer.count())
	}
	_ = unvMagic.Body.Close()

	// After first user exists, another allowlisted admin email CANNOT be pre-registered without an invite!
	squatResp, _ := noRedir.Post(ts.URL+"/register", "application/x-www-form-urlencoded",
		strings.NewReader("handle=squatter&email=alt-admin@example.org&password=evilpassword123"))
	if squatResp.StatusCode != http.StatusForbidden {
		t.Fatalf("post-bootstrap admin email squatting = %d, want 403", squatResp.StatusCode)
	}
	_ = squatResp.Body.Close()

	// Reflected arbitrary ?msg= must not be echoed on /login.
	refResp, _ := noRedir.Get(ts.URL + "/login?msg=spoofed_banner_text")
	refBody, _ := io.ReadAll(refResp.Body)
	_ = refResp.Body.Close()
	if strings.Contains(string(refBody), "spoofed_banner_text") {
		t.Fatalf("unvalidated ?msg= was reflected in /login HTML")
	}

	// GET /verify-email must NOT consume token (protects against email link scanners).
	verifyTok := extractTokenFromEmail(t, mailer.last().Text)
	getVer, _ := noRedir.Get(ts.URL + "/verify-email?token=" + url.QueryEscape(verifyTok))
	if getVer.StatusCode != http.StatusOK {
		t.Fatalf("GET /verify-email = %d, want 200", getVer.StatusCode)
	}
	_ = getVer.Body.Close()

	// POST /verify-email consumes token, marks verified, promotes admin, issues session!
	postVer, err := noRedir.Post(ts.URL+"/verify-email", "application/x-www-form-urlencoded",
		strings.NewReader("token="+url.QueryEscape(verifyTok)))
	if err != nil || postVer.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /verify-email = (%v, %v), want 303", err, postVer.StatusCode)
	}
	var oldSession *http.Cookie
	for _, c := range postVer.Cookies() {
		if c.Name == "furl_hub_session" {
			oldSession = c
		}
	}
	_ = postVer.Body.Close()
	if oldSession == nil {
		t.Fatalf("expected session cookie after email verification")
	}
	uAfter, _ := pg.GetUserByHandle(ctx, "taylor")
	if !uAfter.IsEmailVerified() || !uAfter.IsAdmin {
		t.Fatalf("expected verified admin after verification, got %+v", uAfter)
	}
	// Replay of verification token must fail.
	replayVer, _ := noRedir.Post(ts.URL+"/verify-email", "application/x-www-form-urlencoded",
		strings.NewReader("token="+url.QueryEscape(verifyTok)))
	if replayVer.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed verify token = %d, want 400", replayVer.StatusCode)
	}
	_ = replayVer.Body.Close()

	// 2. Admin emails an invite directly from /admin/invites.
	invReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/invites",
		strings.NewReader("send_email=dave@example.com&note=welcome&max_uses=1"))
	invReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	invReq.AddCookie(oldSession)
	invResp, err := noRedir.Do(invReq)
	if err != nil || invResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /admin/invites email = (%v, %v), want 303", err, invResp.StatusCode)
	}
	_ = invResp.Body.Close()
	if mailer.count() != 2 || mailer.last().To != "dave@example.com" || !strings.Contains(mailer.last().Text, "/invite/inv_") {
		t.Fatalf("unexpected invite email: %+v", mailer.last())
	}

	// 3. Magic link login + anti-enumeration.
	enumResp, _ := noRedir.Post(ts.URL+"/auth/magic/request", "application/x-www-form-urlencoded",
		strings.NewReader("email=nobody@example.com"))
	if enumResp.StatusCode != http.StatusOK || mailer.count() != 2 {
		t.Fatalf("unknown email magic request: status=%d mails=%d", enumResp.StatusCode, mailer.count())
	}
	_ = enumResp.Body.Close()

	magicReq, _ := noRedir.Post(ts.URL+"/auth/magic/request", "application/x-www-form-urlencoded",
		strings.NewReader("email=admin@example.com"))
	if magicReq.StatusCode != http.StatusOK || mailer.count() != 3 {
		t.Fatalf("valid email magic request: status=%d mails=%d", magicReq.StatusCode, mailer.count())
	}
	_ = magicReq.Body.Close()
	magicTok := extractTokenFromEmail(t, mailer.last().Text)
	getMagic, _ := noRedir.Get(ts.URL + "/auth/magic?token=" + url.QueryEscape(magicTok))
	if getMagic.StatusCode != http.StatusOK {
		t.Fatalf("GET /auth/magic = %d, want 200", getMagic.StatusCode)
	}
	_ = getMagic.Body.Close()
	postMagic, _ := noRedir.Post(ts.URL+"/auth/magic", "application/x-www-form-urlencoded",
		strings.NewReader("token="+url.QueryEscape(magicTok)))
	if postMagic.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /auth/magic = %d, want 303", postMagic.StatusCode)
	}
	_ = postMagic.Body.Close()
	// Replaying magic token must fail.
	replayMagic, _ := noRedir.Post(ts.URL+"/auth/magic", "application/x-www-form-urlencoded",
		strings.NewReader("token="+url.QueryEscape(magicTok)))
	if replayMagic.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed magic token = %d, want 400", replayMagic.StatusCode)
	}
	_ = replayMagic.Body.Close()

	// 4. Forgot / Reset Password invalidates old sessions and activates new password.
	fpResp, _ := noRedir.Post(ts.URL+"/forgot-password", "application/x-www-form-urlencoded",
		strings.NewReader("email=admin@example.com"))
	if fpResp.StatusCode != http.StatusOK || mailer.count() != 4 {
		t.Fatalf("forgot password: status=%d mails=%d", fpResp.StatusCode, mailer.count())
	}
	_ = fpResp.Body.Close()
	resetTok := extractTokenFromEmail(t, mailer.last().Text)
	rpResp, _ := noRedir.Post(ts.URL+"/reset-password", "application/x-www-form-urlencoded",
		strings.NewReader("token="+url.QueryEscape(resetTok)+"&password=newpassword999"))
	if rpResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /reset-password = %d, want 303", rpResp.StatusCode)
	}
	_ = rpResp.Body.Close()

	// Old session cookie must now be invalidated!
	whoOld, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/whoami", nil)
	whoOld.AddCookie(oldSession)
	whoOldResp, _ := noRedir.Do(whoOld)
	if whoOldResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old session after password reset = %d, want 401", whoOldResp.StatusCode)
	}
	_ = whoOldResp.Body.Close()

	// New password succeeds; old password fails.
	badPw, _ := noRedir.Post(ts.URL+"/login", "application/x-www-form-urlencoded",
		strings.NewReader("username=taylor&password=initialpass123"))
	if badPw.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password after reset = %d, want 401", badPw.StatusCode)
	}
	_ = badPw.Body.Close()

	goodPw, _ := noRedir.Post(ts.URL+"/login", "application/x-www-form-urlencoded",
		strings.NewReader("username=taylor&password=newpassword999"))
	if goodPw.StatusCode != http.StatusSeeOther {
		t.Fatalf("new password after reset = %d, want 303", goodPw.StatusCode)
	}
	_ = goodPw.Body.Close()
}

func TestHubPullRequestsSemanticDiffMentionsAndManifestMerge(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "pr-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	mailer := &captureMailer{}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("pr-e2e-test-secret-key-32-bytes!"),
		InviteOnly:   true,
		Mailer:       mailer,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	pwHash, _ := hub.HashPassword("password1234")
	taylor, _ := pg.CreateUser(ctx, db.CreateUserParams{Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true})
	alice, _ := pg.CreateUser(ctx, db.CreateUserParams{Handle: "alice", Email: "alice@example.com", EmailVerified: true, PasswordHash: pwHash})
	_, _ = pg.CreateUser(ctx, db.CreateUserParams{Handle: "outsider", Email: "outsider@example.com", EmailVerified: true, PasswordHash: pwHash})

	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: taylor.ID, Name: "reef", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	_ = pg.UpsertCollaborator(ctx, rp.ID, alice.ID, "write")
	_, _ = pg.UpsertBranchRule(ctx, db.BranchRule{RepoID: rp.ID, Pattern: "main", RequirePR: true, AllowForcePush: false})

	tTok, tPre, tHash := hub.NewAPIToken()
	_, _ = pg.CreateAPIToken(ctx, db.APIToken{UserID: taylor.ID, Name: "cli", TokenPrefix: tPre, TokenHash: tHash})
	tSess, tSessHash := hub.NewSessionToken()
	_ = pg.CreateSession(ctx, tSessHash, taylor.ID, "test", rp.CreatedAt.Add(24*60*60*1e9))
	aSess, aSessHash := hub.NewSessionToken()
	_ = pg.CreateSession(ctx, aSessHash, alice.ID, "test", rp.CreatedAt.Add(24*60*60*1e9))

	// Push initial commit on main, then feature branch feat-model.
	t.Setenv("FURL_HUB_TOKEN", tTok)
	remoteURI := ts.URL + "/taylor/reef"
	dir := filepath.Join(t.TempDir(), "reef")
	r, err := repo.Init(dir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Reef\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "metrics.csv"), []byte("step,loss\n1,0.50\n"), 0o644)
	if _, err := r.Commit(ctx, "initial", map[string]string{"val_loss": "0.50"}, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}

	// Fork feat-model, modify CSV + add train.py, push.
	if _, err := r.Fork(ctx, "feat-model", "HEAD", "", true, view.FullSpec()); err != nil {
		t.Fatalf("Fork feat-model: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "metrics.csv"), []byte("step,loss\n1,0.50\n2,0.35\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('hello reef')\n"), 0o644)
	if _, err := r.Commit(ctx, "improve loss", map[string]string{"val_loss": "0.35"}, false); err != nil {
		t.Fatalf("Commit feat-model: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push feat-model: %v", err)
	}

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. Open PR #1 mentioning @alice (collaborator) and @outsider (NO access to private repo).
	createReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pulls",
		strings.NewReader("base_branch=main&head_branch=feat-model&title=Add+training+script&body=Please+review+@alice+and+@outsider"))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	createReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	cResp, err := noRedir.Do(createReq)
	if err != nil || cResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /pulls = (%v, %v), want 303", err, cResp.StatusCode)
	}
	_ = cResp.Body.Close()

	// Verify ONLY @alice got an email (private repo must never notify @outsider!).
	if mailer.count() != 1 || mailer.last().To != "alice@example.com" {
		t.Fatalf("expected exactly 1 mention email to alice@example.com, got count=%d last=%+v", mailer.count(), mailer.last())
	}

	// 2. Render PR #1 detail: verify semantic diff, -k metric delta, mention badge, and fast-forward status.
	prReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/pull/1", nil)
	prReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	prResp, err := ts.Client().Do(prReq)
	if err != nil || prResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /pull/1 = (%v, %v)", err, prResp.StatusCode)
	}
	prHTMLBytes, _ := io.ReadAll(prResp.Body)
	_ = prResp.Body.Close()
	prHTML := string(prHTMLBytes)
	for _, want := range []string{"Add training script", "train.py", "metrics.csv", "0.35", `<span class="mention">@alice</span>`, "Ready to merge", "Fast-forward merge"} {
		if !strings.Contains(prHTML, want) {
			t.Fatalf("GET /pull/1 missing %q", want)
		}
	}

	// 2b. Edit PR #1 title & description: updates persisted cleanly and does NOT re-email existing @alice.
	editReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/edit",
		strings.NewReader("title=Add+training+script+v2&body=Updated+description+for+@alice"))
	editReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	eResp, err := noRedir.Do(editReq)
	if err != nil || eResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /pull/1/edit = (%v, %v), want 303", err, eResp.StatusCode)
	}
	_ = eResp.Body.Close()
	if mailer.count() != 1 {
		t.Fatalf("editing PR with existing @alice should not re-email; count=%d", mailer.count())
	}
	prEdited, _ := pg.GetPullRequestByNumber(ctx, rp.ID, 1)
	if prEdited.Title != "Add training script v2" || prEdited.Body != "Updated description for @alice" {
		t.Fatalf("edited PR = %+v", prEdited)
	}

	// 3. Alice comments mentioning @taylor with an XSS attempt -> taylor emailed, script escaped.
	cmtReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments",
		strings.NewReader("body="+url.QueryEscape("LGTM @taylor <script>alert(1)</script>")))
	cmtReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cmtReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	cmtResp, err := noRedir.Do(cmtReq)
	if err != nil || cmtResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST comment = (%v, %v), want 303", err, cmtResp.StatusCode)
	}
	_ = cmtResp.Body.Close()
	if mailer.count() != 2 || mailer.last().To != "taylor@example.com" {
		t.Fatalf("expected comment mention email to taylor@example.com, got count=%d last=%+v", mailer.count(), mailer.last())
	}
	prReq2, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/pull/1", nil)
	prReq2.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	prResp2, _ := ts.Client().Do(prReq2)
	b2, _ := io.ReadAll(prResp2.Body)
	_ = prResp2.Body.Close()
	if strings.Contains(string(b2), "<script>alert(1)</script>") || !strings.Contains(string(b2), `<span class="mention">@taylor</span>`) {
		t.Fatalf("comment XSS escaping or mention highlight failed")
	}

	// 3b. Markdown preview endpoint requires auth and renders safe Markdown + mentions.
	unauthPrev, _ := ts.Client().Post(ts.URL+"/markdown/preview", "application/x-www-form-urlencoded", strings.NewReader("body=**hi**"))
	if unauthPrev.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /markdown/preview = %d, want 401", unauthPrev.StatusCode)
	}
	_ = unauthPrev.Body.Close()
	prevReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/markdown/preview",
		strings.NewReader("body="+url.QueryEscape("**bold** @alice <script>x</script>")))
	prevReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	prevReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	prevResp, err := ts.Client().Do(prevReq)
	if err != nil || prevResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /markdown/preview = (%v, %v)", err, prevResp.StatusCode)
	}
	prevBody, _ := io.ReadAll(prevResp.Body)
	_ = prevResp.Body.Close()
	if !strings.Contains(string(prevBody), "<strong>bold</strong>") || !strings.Contains(string(prevBody), `<span class="mention">@alice</span>`) || strings.Contains(string(prevBody), "<script>") {
		t.Fatalf("unexpected /markdown/preview output: %s", string(prevBody))
	}

	// 3c. Edit & delete Alice's comment.
	cmts, _ := pg.ListPRComments(ctx, prEdited.ID)
	if len(cmts) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(cmts))
	}
	cmtID := cmts[0].ID
	ceReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments/"+cmtID+"/edit",
		strings.NewReader("body="+url.QueryEscape("Edited **LGTM** @taylor")))
	ceReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ceReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	ceResp, err := noRedir.Do(ceReq)
	if err != nil || ceResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit comment = (%v, %v)", err, ceResp.StatusCode)
	}
	_ = ceResp.Body.Close()
	if mailer.count() != 2 {
		t.Fatalf("editing comment without new mentions should not re-email; count=%d", mailer.count())
	}
	cdReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments/"+cmtID+"/delete", nil)
	cdReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	cdResp, err := noRedir.Do(cdReq)
	if err != nil || cdResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete comment = (%v, %v)", err, cdResp.StatusCode)
	}
	_ = cdResp.Body.Close()
	cmtsAfter, _ := pg.ListPRComments(ctx, prEdited.ID)
	if len(cmtsAfter) != 0 {
		t.Fatalf("expected 0 comments after delete, got %d", len(cmtsAfter))
	}

	// 3d. Stable commit-pinned PR URL (/pull/1/commits/{hash}) & inline selection comments (code line + CSV row).
	pinURL := ts.URL + "/taylor/reef/pull/1/commits/" + prEdited.HeadSnapshot
	pinReq, _ := http.NewRequest(http.MethodGet, pinURL, nil)
	pinReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	pinResp, err := ts.Client().Do(pinReq)
	if err != nil || pinResp.StatusCode != http.StatusOK {
		t.Fatalf("GET pinned commit PR = (%v, %v)", err, pinResp.StatusCode)
	}
	pinHTML, _ := io.ReadAll(pinResp.Body)
	_ = pinResp.Body.Close()
	if !strings.Contains(string(pinHTML), "All commits") || !strings.Contains(string(pinHTML), "active-commit") || !strings.Contains(string(pinHTML), "train.py") {
		t.Fatalf("pinned PR page missing expected commit filter/diff")
	}
	bogusPinReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/pull/1/commits/deadbeef00000000", nil)
	bogusPinReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	bogusPinResp, _ := ts.Client().Do(bogusPinReq)
	_ = bogusPinResp.Body.Close()
	if bogusPinResp.StatusCode != http.StatusNotFound {
		t.Fatalf("bogus pinned snapshot = %d, want 404", bogusPinResp.StatusCode)
	}

	inlineForm := url.Values{
		"body":          {"Nice script! <script>bad()</script>"},
		"snapshot_hash": {prEdited.HeadSnapshot},
		"file_path":     {"train.py"},
		"anchor_kind":   {"line"},
		"side":          {"new"},
		"line_start":    {"1"},
		"line_end":      {"1"},
		"quote":         {"+print('hello reef')"},
	}
	inReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments", strings.NewReader(inlineForm.Encode()))
	inReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	inReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	inResp, err := noRedir.Do(inReq)
	if err != nil || inResp.StatusCode != http.StatusSeeOther || !strings.Contains(inResp.Header.Get("Location"), "#diff-") {
		t.Fatalf("inline comment redirect = (%v, %v, loc=%q)", err, inResp.StatusCode, inResp.Header.Get("Location"))
	}
	_ = inResp.Body.Close()

	pinReq2, _ := http.NewRequest(http.MethodGet, pinURL+"?scope=all", nil)
	pinReq2.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	pinResp2, _ := ts.Client().Do(pinReq2)
	pinHTML2Bytes, _ := io.ReadAll(pinResp2.Body)
	_ = pinResp2.Body.Close()
	pinHTML2 := string(pinHTML2Bytes)
	for _, want := range []string{"Nice script!", "train.py · L1", "diff-cmt-pin", "diff-line-commented", "diff-quote-tbl-wrap", "/taylor/reef/pull/1/commits/" + prEdited.HeadSnapshot} {
		if !strings.Contains(pinHTML2, want) {
			t.Fatalf("PR page with inline comment missing %q", want)
		}
	}
	if strings.Contains(pinHTML2, "<script>bad()</script>") {
		t.Fatalf("inline comment XSS not escaped")
	}

	// 3d-bis. Zero-reload JSON inline comment create (file-level + cell-scoped), edit, and delete.
	fileForm := url.Values{
		"body":          {"Looks clean:\n```python\ndef ok(): return 1\n```"},
		"snapshot_hash": {prEdited.HeadSnapshot},
		"file_path":     {"train.py"},
		"anchor_kind":   {"file"},
	}
	fReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments", strings.NewReader(fileForm.Encode()))
	fReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fReq.Header.Set("Accept", "application/json")
	fReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	fResp, err := ts.Client().Do(fReq)
	if err != nil || fResp.StatusCode != http.StatusCreated {
		t.Fatalf("JSON file comment create = (%v, %v), want 201", err, fResp.StatusCode)
	}
	var fPayload struct {
		ID          string `json:"id"`
		AnchorLabel string `json:"anchor_label"`
		BodyHTML    string `json:"body_html"`
		CanEdit     bool   `json:"can_edit"`
	}
	if err := json.NewDecoder(fResp.Body).Decode(&fPayload); err != nil {
		t.Fatalf("decode JSON file comment: %v", err)
	}
	_ = fResp.Body.Close()
	if fPayload.ID == "" || fPayload.AnchorLabel != "File" || !fPayload.CanEdit || !strings.Contains(fPayload.BodyHTML, `class="hl-kw">def</span>`) {
		t.Fatalf("unexpected JSON file comment payload: %+v", fPayload)
	}

	// Cell-scoped inline line comment (side=new:s1) returns -s1-R fragment and colored quote_html.
	cellForm := url.Values{
		"body":          {"Cell note"},
		"snapshot_hash": {prEdited.HeadSnapshot},
		"file_path":     {"train.py"},
		"anchor_kind":   {"line"},
		"side":          {"new:s1"},
		"line_start":    {"1"},
		"line_end":      {"1"},
		"quote":         {"+print('hello reef')"},
	}
	cellReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments", strings.NewReader(cellForm.Encode()))
	cellReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cellReq.Header.Set("Accept", "application/json")
	cellReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	cellResp, err := ts.Client().Do(cellReq)
	if err != nil || cellResp.StatusCode != http.StatusCreated {
		t.Fatalf("JSON cell comment create = (%v, %v), want 201", err, cellResp.StatusCode)
	}
	var cPayload struct {
		ID             string `json:"id"`
		AnchorFragment string `json:"anchor_fragment"`
		QuoteHTML      string `json:"quote_html"`
	}
	if err := json.NewDecoder(cellResp.Body).Decode(&cPayload); err != nil {
		t.Fatalf("decode JSON cell comment: %v", err)
	}
	_ = cellResp.Body.Close()
	if !strings.Contains(cPayload.AnchorFragment, "-s1-R1") || !strings.Contains(cPayload.QuoteHTML, `class="diff-add"`) {
		t.Fatalf("unexpected JSON cell comment payload: %+v", cPayload)
	}

	// JSON edit + JSON delete on the file-level comment.
	editJSONReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments/"+fPayload.ID+"/edit", strings.NewReader(url.Values{"body": {"Updated **inline**"}}.Encode()))
	editJSONReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editJSONReq.Header.Set("Accept", "application/json")
	editJSONReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	editJSONResp, err := ts.Client().Do(editJSONReq)
	if err != nil || editJSONResp.StatusCode != http.StatusOK {
		t.Fatalf("JSON comment edit = (%v, %v), want 200", err, editJSONResp.StatusCode)
	}
	var ePayload struct {
		Body     string `json:"body"`
		BodyHTML string `json:"body_html"`
	}
	_ = json.NewDecoder(editJSONResp.Body).Decode(&ePayload)
	_ = editJSONResp.Body.Close()
	if ePayload.Body != "Updated **inline**" || !strings.Contains(ePayload.BodyHTML, "<strong>inline</strong>") {
		t.Fatalf("unexpected JSON edit payload: %+v", ePayload)
	}

	delJSONReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments/"+fPayload.ID+"/delete", nil)
	delJSONReq.Header.Set("Accept", "application/json")
	delJSONReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: aSess})
	delJSONResp, err := ts.Client().Do(delJSONReq)
	if err != nil || delJSONResp.StatusCode != http.StatusOK {
		t.Fatalf("JSON comment delete = (%v, %v), want 200", err, delJSONResp.StatusCode)
	}
	_ = delJSONResp.Body.Close()

	// Unauthenticated JSON comment POST returns 401 JSON (not HTML 303 redirect).
	unauthJSONReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/comments", strings.NewReader(url.Values{"body": {"anon"}}.Encode()))
	unauthJSONReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	unauthJSONReq.Header.Set("Accept", "application/json")
	unauthJSONResp, err := noRedir.Do(unauthJSONReq)
	if err != nil || unauthJSONResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth JSON comment = (%v, %v), want 401", err, unauthJSONResp.StatusCode)
	}
	_ = unauthJSONResp.Body.Close()

	// 3e. Dedicated full-screen PR file page (/pull/1/file/<path> and commit-pinned /commits/<snap>/file/<path>).
	fullReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/pull/1/file/train.py", nil)
	fullReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	fullResp, err := ts.Client().Do(fullReq)
	if err != nil || fullResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /pull/1/file/train.py = (%v, %v)", err, fullResp.StatusCode)
	}
	fullHTML, _ := io.ReadAll(fullResp.Body)
	_ = fullResp.Body.Close()
	for _, want := range []string{"diff-code-tbl", "hello reef", "Nice script!", "PR #1", "Full file view", prEdited.HeadSnapshot} {
		if !strings.Contains(string(fullHTML), want) {
			t.Fatalf("/pull/1/file/train.py missing %q", want)
		}
	}
	pinFileReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/pull/1/commits/"+prEdited.HeadSnapshot+"/file/train.py?scope=all", nil)
	pinFileReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	pinFileResp, err := ts.Client().Do(pinFileReq)
	if err != nil || pinFileResp.StatusCode != http.StatusOK {
		t.Fatalf("GET commit-pinned /file/train.py = (%v, %v)", err, pinFileResp.StatusCode)
	}
	_ = pinFileResp.Body.Close()

	missFullReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/pull/1/file/nope.py", nil)
	missFullReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	missFullResp, _ := ts.Client().Do(missFullReq)
	_ = missFullResp.Body.Close()
	if missFullResp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing /file/nope.py = %d, want 404", missFullResp.StatusCode)
	}

	// 3f. Tags (`refs/tags/*`) resolve in /tree/<tag>, /commits/<tag>, and display as pills on PRs & Commits.
	tagPut, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/repos/taylor/reef/refs/tags/v0.1.0",
		strings.NewReader(`{"snapshot":"`+prEdited.HeadSnapshot+`","updated_by":"taylor"}`))
	tagPut.Header.Set("Authorization", "Bearer "+tTok)
	tagPut.Header.Set("If-None-Match", "*")
	tagResp, err := ts.Client().Do(tagPut)
	if err != nil || (tagResp.StatusCode != http.StatusOK && tagResp.StatusCode != http.StatusCreated) {
		t.Fatalf("PUT tag v0.1.0 = (%v, %v)", err, tagResp.StatusCode)
	}
	_ = tagResp.Body.Close()
	for _, path := range []string{"/taylor/reef/pull/1", "/taylor/reef/tree/v0.1.0", "/taylor/reef/commits/v0.1.0"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
		resp, err := ts.Client().Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = (%v, %v)", path, err, resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(body), "v0.1.0") {
			t.Fatalf("GET %s missing tag v0.1.0", path)
		}
	}

	// 4. Merge PR #1 into protected main with delete_branch=on!
	mReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/1/merge", strings.NewReader("delete_branch=on"))
	mReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	mResp, err := noRedir.Do(mReq)
	if err != nil || mResp.StatusCode != http.StatusSeeOther || !strings.Contains(mResp.Header.Get("Location"), "msg=Merged") {
		t.Fatalf("merge PR #1 failed: err=%v status=%v loc=%q", err, mResp.StatusCode, mResp.Header.Get("Location"))
	}
	_ = mResp.Body.Close()
	pr1, _ := pg.GetPullRequestByNumber(ctx, rp.ID, 1)
	if pr1.State != "merged" || pr1.MergedSnapshot == "" {
		t.Fatalf("PR #1 state after merge = %+v", pr1)
	}

	// 5. Diverged manifest-only 3-way merge (feat-a adds a.txt, feat-b adds b.txt) + conflict test!
	cloneA := filepath.Join(t.TempDir(), "a")
	rA, err := repo.Clone(ctx, remoteURI, cloneA, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("Clone A: %v", err)
	}
	defer func() { _ = rA.Close() }()
	_, _ = rA.Fork(ctx, "feat-a", "HEAD", "", true, view.FullSpec())
	_ = os.WriteFile(filepath.Join(cloneA, "a.txt"), []byte("from a\n"), 0o644)
	_, _ = rA.Commit(ctx, "add a.txt", nil, false)
	if err := rA.Push(ctx); err != nil {
		t.Fatalf("Push feat-a: %v", err)
	}

	cloneB := filepath.Join(t.TempDir(), "b")
	rB, err := repo.Clone(ctx, remoteURI, cloneB, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("Clone B: %v", err)
	}
	defer func() { _ = rB.Close() }()
	_, _ = rB.Fork(ctx, "feat-b", "HEAD", "", true, view.FullSpec())
	_ = os.WriteFile(filepath.Join(cloneB, "b.txt"), []byte("from b\n"), 0o644)
	_, _ = rB.Commit(ctx, "add b.txt", nil, false)
	if err := rB.Push(ctx); err != nil {
		t.Fatalf("Push feat-b: %v", err)
	}

	// Open & merge PR #2 (feat-a -> main, fast-forward), then PR #3 (feat-b -> main, 3-way manifest-only!).
	for _, spec := range []struct {
		branch string
		num    string
	}{{"feat-a", "2"}, {"feat-b", "3"}} {
		cr, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pulls",
			strings.NewReader("base_branch=main&head_branch="+spec.branch+"&title=Add+"+spec.branch))
		cr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		cr.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
		res, _ := noRedir.Do(cr)
		_ = res.Body.Close()

		mr, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/"+spec.num+"/merge", strings.NewReader(""))
		mr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		mr.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
		mres, err := noRedir.Do(mr)
		if err != nil || !strings.Contains(mres.Header.Get("Location"), "msg=Merged") {
			t.Fatalf("merge PR #%s (%s) failed: err=%v loc=%q", spec.num, spec.branch, err, mres.Header.Get("Location"))
		}
		_ = mres.Body.Close()
	}

	// Verify final main contains BOTH a.txt and b.txt from manifest-only 3-way merge!
	verifyDir := filepath.Join(t.TempDir(), "verify")
	rV, err := repo.Clone(ctx, remoteURI, verifyDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("Clone verify: %v", err)
	}
	defer func() { _ = rV.Close() }()
	aBytes, errA := os.ReadFile(filepath.Join(verifyDir, "a.txt"))
	bBytes, errB := os.ReadFile(filepath.Join(verifyDir, "b.txt"))
	if errA != nil || string(aBytes) != "from a\n" || errB != nil || string(bBytes) != "from b\n" {
		t.Fatalf("3-way merge missing files: a=(%q,%v) b=(%q,%v)", string(aBytes), errA, string(bBytes), errB)
	}

	// 6. Conflicting branch (modifies a.txt from older base) must be rejected by server-side merge!
	_, _ = rB.Fork(ctx, "feat-conflict", "HEAD", "", true, view.FullSpec())
	_ = os.WriteFile(filepath.Join(cloneB, "a.txt"), []byte("conflicting a\n"), 0o644)
	_, _ = rB.Commit(ctx, "conflicting edit to a.txt", nil, false)
	if err := rB.Push(ctx); err != nil {
		t.Fatalf("Push feat-conflict: %v", err)
	}
	cr4, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pulls",
		strings.NewReader("base_branch=main&head_branch=feat-conflict&title=Conflict+PR"))
	cr4.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cr4.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	res4, _ := noRedir.Do(cr4)
	_ = res4.Body.Close()

	mr4, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/4/merge", strings.NewReader(""))
	mr4.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mr4.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: tSess})
	mres4, _ := noRedir.Do(mr4)
	_ = mres4.Body.Close()
	if !strings.Contains(mres4.Header.Get("Location"), "err=") {
		t.Fatalf("expected conflict error on PR #4 merge, got Location=%q", mres4.Header.Get("Location"))
	}
	pr4, _ := pg.GetPullRequestByNumber(ctx, rp.ID, 4)
	if pr4.State != "open" {
		t.Fatalf("conflicting PR #4 should remain open, got %q", pr4.State)
	}
}

func TestHubDevAuthModeAndProdGuard(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "dev-auth-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}

	// 1. Production BaseURL and Cloud Run K_SERVICE both refuse DevAuth.
	if _, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		BaseURL:      "https://hub.furl.sh",
		DevAuth:      true,
	}); err == nil {
		t.Fatalf("expected hub.New to reject DevAuth for hub.furl.sh")
	}
	t.Run("cloud_run_k_service_guard", func(t *testing.T) {
		t.Setenv("K_SERVICE", "furl-hub")
		if _, err := hub.New(hub.Config{
			DB:           pg,
			ManagedStore: blobRoot,
			BaseURL:      "http://localhost:8080",
			DevAuth:      true,
		}); err == nil {
			t.Fatalf("expected hub.New to reject DevAuth when K_SERVICE is set")
		}
	})

	// 2. When DevAuth is false (default), /auth/dev-login is not registered (404).
	prodSrv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("dev-auth-test-secret-key-32byte!"),
	})
	if err != nil {
		t.Fatalf("hub.New prod: %v", err)
	}
	prodTS := httptest.NewServer(prodSrv)
	t.Cleanup(prodTS.Close)
	resp, err := prodTS.Client().Post(prodTS.URL+"/auth/dev-login", "application/x-www-form-urlencoded", strings.NewReader("handle=hacker"))
	if err != nil {
		t.Fatalf("POST /auth/dev-login (disabled): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /auth/dev-login when disabled = %d, want 404 or 405", resp.StatusCode)
	}
	if _, err := pg.GetUserByHandle(ctx, "hacker"); err == nil {
		t.Fatalf("dev-login must not create users when disabled")
	}

	// 3. When DevAuth is true, creating & switching dev users on the fly works cleanly.
	devSrv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		BaseURL:      "https://hub.furl.dev",
		SecretKey:    []byte("dev-auth-test-secret-key-32byte!"),
		InviteOnly:   true,
		DevAuth:      true,
	})
	if err != nil {
		t.Fatalf("hub.New dev: %v", err)
	}
	devTS := httptest.NewServer(devSrv)
	t.Cleanup(devTS.Close)

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	createReq, _ := http.NewRequest(http.MethodPost, devTS.URL+"/auth/dev-login",
		strings.NewReader("handle=alice&email=alice@example.test&is_admin=on&next=/new"))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	createReq.Header.Set("Origin", devTS.URL)
	dResp, err := noRedir.Do(createReq)
	if err != nil || dResp.StatusCode != http.StatusSeeOther || dResp.Header.Get("Location") != "/new" {
		t.Fatalf("dev-login create = (%v, %v, loc=%q)", err, dResp.StatusCode, dResp.Header.Get("Location"))
	}
	_ = dResp.Body.Close()
	alice, err := pg.GetUserByHandle(ctx, "alice")
	if err != nil || alice.Email != "alice@example.test" || !alice.IsAdmin || !alice.IsEmailVerified() {
		t.Fatalf("dev-created alice = %+v, err=%v", alice, err)
	}

	// Blank handle mints a random verified dev-* user.
	randReq, _ := http.NewRequest(http.MethodPost, devTS.URL+"/auth/dev-login", strings.NewReader("next=/"))
	randReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	randReq.Header.Set("Origin", devTS.URL)
	rResp, err := noRedir.Do(randReq)
	if err != nil || rResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("dev-login random = (%v, %v)", err, rResp.StatusCode)
	}
	_ = rResp.Body.Close()
	users, _ := pg.ListUsers(ctx)
	if len(users) != 2 {
		t.Fatalf("expected 2 dev users, got %d", len(users))
	}
}

func assertPageContains(t *testing.T, client *http.Client, u string, needles ...string) {
	t.Helper()
	resp, err := client.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status %d: %s", u, resp.StatusCode, string(body))
	}
	s := string(body)
	for _, needle := range needles {
		if !strings.Contains(s, needle) {
			t.Fatalf("GET %s missing %q in body:\n%s", u, needle, s)
		}
	}
}
