package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	_ = json.NewDecoder(devStartResp.Body).Decode(&devStart)
	_ = devStartResp.Body.Close()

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
	if _, err := r.Commit(ctx, "try direct push to protected main", nil, false); err != nil {
		t.Fatalf("r.Commit 2: %v", err)
	}
	if err := r.Push(ctx); !errors.Is(err, store.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied pushing to protected main, got: %v", err)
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
