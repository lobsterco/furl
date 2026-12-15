package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

type signBatchResponse struct {
	URLs map[string]store.PresignedRequest `json:"urls"`
}

func seedBatchRepo(t *testing.T, srv *hub.Server, pg *db.Store) (ownerTok, readerTok string, rp *db.Repo) {
	t.Helper()
	ctx := context.Background()
	if _, err := srv.EnsureBootstrapAdmin(ctx, "owner", "owner@example.com", "supersecret123"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	owner, err := pg.GetUserByHandle(ctx, "owner")
	if err != nil {
		t.Fatalf("GetUserByHandle: %v", err)
	}
	mkTok := func(u *db.User, name string) string {
		plain, prefix, hash := hub.NewAPIToken()
		if _, err := pg.CreateAPIToken(ctx, db.APIToken{
			UserID: u.ID, Name: name, TokenPrefix: prefix, TokenHash: hash, Scopes: "repo:write",
		}); err != nil {
			t.Fatalf("CreateAPIToken: %v", err)
		}
		return plain
	}
	ownerTok = mkTok(owner, "owner")
	rp, err = pg.CreateRepo(ctx, db.Repo{
		OwnerID: owner.ID, Name: "batch", Visibility: "private", StorageMode: "managed", DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	reader, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle: "reader", Email: "reader@example.com", PasswordHash: "pw", DisplayName: "Reader",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := pg.UpsertCollaborator(ctx, rp.ID, reader.ID, "read"); err != nil {
		t.Fatalf("UpsertCollaborator: %v", err)
	}
	readerTok = mkTok(reader, "reader")
	return ownerTok, readerTok, rp
}

func doSignBatchRequest(t *testing.T, ts *httptest.Server, repo, tok string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	switch v := payload.(type) {
	case string:
		body = strings.NewReader(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos/owner/"+repo+"/objects/sign-batch", body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("sign-batch request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func TestHubSignBatchEndpointAuthValidationAndFallbackURLs(t *testing.T) {
	srv, pg, ts := newTestHub(t)
	ownerTok, readerTok, rp := seedBatchRepo(t, srv, pg)

	// Admin get batch -> fallback signed /objects/blob URLs.
	status, body := doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{
		"op":   "get",
		"keys": []string{"packs/a.pack", "indexes/b.idx"},
	})
	if status != http.StatusOK {
		t.Fatalf("admin get batch = %d (%s), want 200", status, body)
	}
	var got signBatchResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode get batch: %v", err)
	}
	if len(got.URLs) != 2 {
		t.Fatalf("get batch urls = %v, want 2", got.URLs)
	}
	for key, pr := range got.URLs {
		if pr.Method != http.MethodGet || !strings.Contains(pr.URL, "/objects/blob?") {
			t.Fatalf("get url for %s = %+v, want signed /objects/blob GET", key, pr)
		}
	}

	// Admin put batch -> fallback signed PUT URLs actually write and read back.
	status, body = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{
		"op":   "put",
		"keys": []string{"packs/a.pack", "snapshots/s.json"},
	})
	if status != http.StatusOK {
		t.Fatalf("admin put batch = %d (%s), want 200", status, body)
	}
	got = signBatchResponse{}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode put batch: %v", err)
	}
	if len(got.URLs) != 2 {
		t.Fatalf("put batch urls = %v, want 2", got.URLs)
	}
	payload := []byte("batch-presigned-payload")
	putReq := got.URLs["packs/a.pack"]
	if putReq.Method != http.MethodPut || putReq.Headers["If-None-Match"] != "*" {
		t.Fatalf("put url headers = %+v", putReq)
	}
	req, _ := http.NewRequest(putReq.Method, putReq.URL, bytes.NewReader(payload))
	for k, v := range putReq.Headers {
		req.Header.Set(k, v)
	}
	resp, err := ts.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("signed PUT = (%v, %v), want 200", resp, err)
	}
	_ = resp.Body.Close()

	status, body = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{
		"op":   "get",
		"keys": []string{"packs/a.pack"},
	})
	if status != http.StatusOK {
		t.Fatalf("get after put = %d (%s)", status, body)
	}
	got = signBatchResponse{}
	_ = json.Unmarshal(body, &got)
	getURL := got.URLs["packs/a.pack"]
	getResp, err := ts.Client().Get(getURL.URL)
	if err != nil || getResp.StatusCode != http.StatusOK {
		t.Fatalf("signed GET = (%v, %v), want 200", getResp, err)
	}
	readBack, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if !bytes.Equal(readBack, payload) {
		t.Fatalf("signed GET body = %q, want %q", readBack, payload)
	}

	// Auth: read collaborator may batch-get but never batch-put.
	if status, body = doSignBatchRequest(t, ts, "batch", readerTok, map[string]any{"op": "get", "keys": []string{"packs/a.pack"}}); status != http.StatusOK {
		t.Fatalf("reader get batch = %d (%s), want 200", status, body)
	}
	if status, body = doSignBatchRequest(t, ts, "batch", readerTok, map[string]any{"op": "put", "keys": []string{"packs/c.pack"}}); status != http.StatusForbidden {
		t.Fatalf("reader put batch = %d (%s), want 403", status, body)
	}
	if status, _ = doSignBatchRequest(t, ts, "batch", "", map[string]any{"op": "get", "keys": []string{"packs/a.pack"}}); status != http.StatusUnauthorized {
		t.Fatalf("anonymous get batch = %d, want 401", status)
	}
	if status, _ = doSignBatchRequest(t, ts, "batch", "", map[string]any{"op": "put", "keys": []string{"packs/c.pack"}}); status != http.StatusUnauthorized {
		t.Fatalf("anonymous put batch = %d, want 401", status)
	}

	// Validation: refs/* must never be presignable for put; keys validated; max 100.
	if status, body = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "put", "keys": []string{"refs/branches/main"}}); status != http.StatusBadRequest {
		t.Fatalf("put refs batch = %d (%s), want 400", status, body)
	}
	if status, body = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "put", "keys": []string{"packs/ok.pack", "refs/tags/v1"}}); status != http.StatusBadRequest {
		t.Fatalf("mixed refs put batch = %d (%s), want 400", status, body)
	}
	if status, _ = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "get", "keys": []string{"../evil"}}); status != http.StatusBadRequest {
		t.Fatalf("invalid key batch = %d, want 400", status)
	}
	if status, _ = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "delete", "keys": []string{"packs/a.pack"}}); status != http.StatusBadRequest {
		t.Fatalf("invalid op batch = %d, want 400", status)
	}
	if status, _ = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "get", "keys": []string{}}); status != http.StatusBadRequest {
		t.Fatalf("empty keys batch = %d, want 400", status)
	}
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("packs/p%d.pack", i)
	}
	if status, body = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "put", "keys": tooMany}); status != http.StatusBadRequest {
		t.Fatalf("101 keys batch = %d (%s), want 400", status, body)
	}
	exact := tooMany[:100]
	if status, body = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "put", "keys": exact}); status != http.StatusOK {
		t.Fatalf("100 keys batch = %d (%s), want 200", status, body)
	}
	if status, _ = doSignBatchRequest(t, ts, "batch", ownerTok, map[string]any{"op": "get", "keys": []string{"packs/a.pack"}, "pad": strings.Repeat("x", 70<<10)}); status != http.StatusBadRequest {
		t.Fatalf("oversized body batch = %d, want 400", status)
	}
	if status, _ = doSignBatchRequest(t, ts, "batch", ownerTok, `not-json`); status != http.StatusBadRequest {
		t.Fatalf("malformed JSON batch = %d, want 400", status)
	}

	// Read-only BYOBS repositories reject batch-put.
	if _, err := pg.CreateRepo(context.Background(), db.Repo{
		OwnerID: rp.OwnerID, Name: "byobs", Visibility: "private", StorageMode: "byobs", StorageURI: "s3://example-bucket", DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("CreateRepo byobs: %v", err)
	}
	if status, body = doSignBatchRequest(t, ts, "byobs", ownerTok, map[string]any{"op": "put", "keys": []string{"packs/a.pack"}}); status != http.StatusForbidden {
		t.Fatalf("BYOBS put batch = %d (%s), want 403", status, body)
	}
}

func TestHubPrefetchPutURLsAvoidsSignPutCalls(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "blobs"))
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
	var signPutCalls, signBatchCalls atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/objects/sign-put"):
			signPutCalls.Add(1)
		case strings.HasSuffix(r.URL.Path, "/objects/sign-batch"):
			signBatchCalls.Add(1)
		}
		srv.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	ownerTok, _, _ := seedBatchRepo(t, srv, pg)
	hubStore, err := store.NewHub(ts.URL+"/owner/batch", ownerTok, ts.Client())
	if err != nil {
		t.Fatalf("store.NewHub: %v", err)
	}

	keys := make([]string, 5)
	for i := range keys {
		keys[i] = fmt.Sprintf("packs/batch-%d.pack", i)
	}
	if err := hubStore.PrefetchPutURLs(ctx, keys); err != nil {
		t.Fatalf("PrefetchPutURLs: %v", err)
	}
	if signBatchCalls.Load() != 1 {
		t.Fatalf("sign-batch calls = %d, want 1", signBatchCalls.Load())
	}
	for i, key := range keys {
		payload := []byte(fmt.Sprintf("payload-%d", i))
		etag, err := hubStore.PutIfAbsent(ctx, key, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("PutIfAbsent(%s): %v", key, err)
		}
		if etag == "" {
			t.Fatalf("PutIfAbsent(%s) returned empty etag", key)
		}
		rc, _, err := hubStore.Get(ctx, key)
		if err != nil {
			t.Fatalf("Get(%s): %v", key, err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) {
			t.Fatalf("Get(%s) = %q, want %q", key, got, payload)
		}
	}
	if signPutCalls.Load() != 0 {
		t.Fatalf("sign-put calls after batch prefetch = %d, want 0", signPutCalls.Load())
	}

	// RetryStore must transparently expose and forward PutPrefetcher.
	wrapped := store.WithRetry(hubStore, store.DefaultRetryPolicy())
	pf := store.AsPutPrefetcher(wrapped)
	if pf == nil {
		t.Fatal("store.AsPutPrefetcher did not unwrap RetryStore")
	}
	wrappedKeys := []string{"packs/wrapped-0.pack", "packs/wrapped-1.pack"}
	if err := pf.PrefetchPutURLs(ctx, wrappedKeys); err != nil {
		t.Fatalf("wrapped PrefetchPutURLs: %v", err)
	}
	for _, key := range wrappedKeys {
		if _, err := wrapped.PutIfAbsent(ctx, key, strings.NewReader("wrapped")); err != nil {
			t.Fatalf("wrapped PutIfAbsent(%s): %v", key, err)
		}
	}
	if signPutCalls.Load() != 0 {
		t.Fatalf("sign-put calls after wrapped batch prefetch = %d, want 0", signPutCalls.Load())
	}
	if signBatchCalls.Load() != 2 {
		t.Fatalf("sign-batch calls = %d, want 2", signBatchCalls.Load())
	}
}
