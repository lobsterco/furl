package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

type capturedWebhook struct {
	Header http.Header
	Body   []byte
}

type webhookSink struct {
	mu    sync.Mutex
	items []capturedWebhook
}

func (s *webhookSink) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	s.mu.Lock()
	s.items = append(s.items, capturedWebhook{Header: r.Header.Clone(), Body: body})
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *webhookSink) snapshot() []capturedWebhook {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capturedWebhook, len(s.items))
	copy(out, s.items)
	return out
}

func (s *webhookSink) waitFor(t *testing.T, desc string, match func(capturedWebhook) bool) capturedWebhook {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, c := range s.snapshot() {
			if match(c) {
				return c
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for webhook %s (captured %d)", desc, len(s.snapshot()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func webhookPayloadMap(c capturedWebhook) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(c.Body, &m)
	return m
}

func (s *webhookSink) waitForEventAction(t *testing.T, eventType, action string, extra func(map[string]any) bool) capturedWebhook {
	t.Helper()
	return s.waitFor(t, eventType+"."+action, func(c capturedWebhook) bool {
		if c.Header.Get("X-Furl-Event") != eventType {
			return false
		}
		m := webhookPayloadMap(c)
		if fmt.Sprint(m["action"]) != action {
			return false
		}
		if extra != nil && !extra(m) {
			return false
		}
		return true
	})
}

func verifyWebhookSignature(t *testing.T, c capturedWebhook, secret string) {
	t.Helper()
	if got := c.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := c.Header.Get("User-Agent"); got != webhookUserAgent {
		t.Fatalf("User-Agent = %q, want %q", got, webhookUserAgent)
	}
	if c.Header.Get("X-Furl-Event") == "" {
		t.Fatalf("missing X-Furl-Event header")
	}
	if c.Header.Get("X-Furl-Delivery") == "" {
		t.Fatalf("missing X-Furl-Delivery header")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(c.Body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := c.Header.Get("X-Furl-Signature-256"); got != want {
		t.Fatalf("X-Furl-Signature-256 = %q, want %q (body=%s)", got, want, string(c.Body))
	}
}

func apiJSONRequest(t *testing.T, client *http.Client, method, endpoint, token string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, endpoint, rd)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func deliveryAction(d db.WebhookDelivery) string {
	var m map[string]any
	if json.Unmarshal([]byte(d.PayloadJSON), &m) != nil {
		return ""
	}
	return fmt.Sprint(m["action"])
}

func waitWebhookDelivery(t *testing.T, pg *db.Store, repoID, desc string, match func(db.WebhookDelivery) bool) db.WebhookDelivery {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var count int
	for {
		rows, err := pg.ListWebhookDeliveries(context.Background(), repoID, 100)
		if err == nil {
			count = len(rows)
			for _, d := range rows {
				if match(d) {
					return d
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for delivery %s (deliveries=%d)", desc, count)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHubSignedWebhooksDeliveryLogReplayAndPRMergeEvents(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "webhook-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("webhook-test-secret-key-32-bytes!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	sink := &webhookSink{}
	sinkTS := httptest.NewServer(http.HandlerFunc(sink.handle))
	t.Cleanup(sinkTS.Close)

	// Allow loopback httptest targets only inside this test; production keeps
	// validateExternalHTTPSURL + newSafeHTTPClient.
	oldValidator := webhookURLValidator
	oldClient := webhookHTTPClient
	webhookURLValidator = func(string) error { return nil }
	webhookHTTPClient = func(timeout time.Duration) *http.Client { return &http.Client{Timeout: timeout} }
	t.Cleanup(func() {
		webhookURLValidator = oldValidator
		webhookHTTPClient = oldClient
	})

	// Production SSRF validation remains strict by default.
	if err := validateExternalHTTPSURL("http://127.0.0.1/hook"); err == nil {
		t.Fatal("validateExternalHTTPSURL accepted plain http loopback")
	}
	if err := validateExternalHTTPSURL("https://169.254.169.254/latest/meta-data"); err == nil {
		t.Fatal("validateExternalHTTPSURL accepted link-local metadata IP")
	}

	pwHash, _ := HashPassword("password1234")
	taylor, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: taylor.ID, Name: "reef", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	const secret = "whsec_test_1234567890"
	if err := pg.UpdateRepoSettings(ctx, rp.ID, "demo", "private", "main", sinkTS.URL+"/hook"); err != nil {
		t.Fatalf("UpdateRepoSettings: %v", err)
	}
	if err := pg.UpdateRepoWebhookSecret(ctx, rp.ID, secret); err != nil {
		t.Fatalf("UpdateRepoWebhookSecret: %v", err)
	}
	tok, prefix, hash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: taylor.ID, Name: "cli", TokenPrefix: prefix, TokenHash: hash, Scopes: "repo:write"}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	sess, sessHash := NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, taylor.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t.Setenv("FURL_HUB_TOKEN", tok)

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// --- 1. Push webhook signed + persisted ---
	remoteURI := ts.URL + "/taylor/reef"
	dir := filepath.Join(t.TempDir(), "reef")
	r, err := repo.Init(dir, remoteURI, "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Reef\n"), 0o644)
	if _, err := r.Commit(ctx, "initial", nil, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}

	pushCap := sink.waitForEventAction(t, "push", "push", func(m map[string]any) bool {
		return fmt.Sprint(m["branch"]) == "main" && fmt.Sprint(m["owner"]) == "taylor" && fmt.Sprint(m["repo"]) == "reef"
	})
	verifyWebhookSignature(t, pushCap, secret)
	pushDelivery := waitWebhookDelivery(t, pg, rp.ID, "push", func(d db.WebhookDelivery) bool {
		return d.EventType == "push" && d.StatusCode == http.StatusOK && strings.Contains(d.PayloadJSON, `"branch":"main"`)
	})
	if pushDelivery.ResponseExcerpt != "ok" || pushDelivery.TargetURL != sinkTS.URL+"/hook" {
		t.Fatalf("unexpected push delivery: %+v", pushDelivery)
	}
	if pushDelivery.DurationMS < 0 {
		t.Fatalf("negative duration_ms: %d", pushDelivery.DurationMS)
	}
	if deliverID := pushCap.Header.Get("X-Furl-Delivery"); deliverID != pushDelivery.ID {
		t.Fatalf("X-Furl-Delivery = %q, delivery row id = %q", deliverID, pushDelivery.ID)
	}

	// Fork feature branch + push.
	if _, err := r.Fork(ctx, "feat-model", "HEAD", "", true, view.FullSpec()); err != nil {
		t.Fatalf("Fork: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "train.py"), []byte("print('hi')\n"), 0o644)
	if _, err := r.Commit(ctx, "add train script", nil, false); err != nil {
		t.Fatalf("Commit feat: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push feat: %v", err)
	}
	featPush := sink.waitForEventAction(t, "push", "push", func(m map[string]any) bool {
		return fmt.Sprint(m["branch"]) == "feat-model"
	})
	verifyWebhookSignature(t, featPush, secret)
	waitWebhookDelivery(t, pg, rp.ID, "feat push", func(d db.WebhookDelivery) bool {
		return d.EventType == "push" && strings.Contains(d.PayloadJSON, `"branch":"feat-model"`)
	})

	// --- 2. pull_request opened webhook (API) ---
	status, body := apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/pulls", tok, map[string]string{
		"title":       "Add training script",
		"body":        "Please review",
		"head_branch": "feat-model",
		"base_branch": "main",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /pulls = %d: %s", status, string(body))
	}
	var createdPR struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(body, &createdPR); err != nil || createdPR.Number != 1 {
		t.Fatalf("create PR response = %s (err=%v)", string(body), err)
	}
	openedCap := sink.waitForEventAction(t, "pull_request", "opened", func(m map[string]any) bool {
		return fmt.Sprint(m["number"]) == "1"
	})
	verifyWebhookSignature(t, openedCap, secret)
	waitWebhookDelivery(t, pg, rp.ID, "pr opened", func(d db.WebhookDelivery) bool {
		return d.EventType == "pull_request" && deliveryAction(d) == "opened"
	})

	// --- 3. pull_request_comment created webhook (API) ---
	status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/pulls/1/comments", tok, map[string]string{
		"body": "LGTM!",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST comment = %d: %s", status, string(body))
	}
	commentCap := sink.waitForEventAction(t, "pull_request_comment", "created", func(m map[string]any) bool {
		cm, _ := m["comment"].(map[string]any)
		return fmt.Sprint(m["number"]) == "1" && fmt.Sprint(cm["body"]) == "LGTM!"
	})
	verifyWebhookSignature(t, commentCap, secret)
	waitWebhookDelivery(t, pg, rp.ID, "pr comment", func(d db.WebhookDelivery) bool {
		return d.EventType == "pull_request_comment" && deliveryAction(d) == "created"
	})

	// --- 4. GET pull details + comment + merge status ---
	status, body = apiJSONRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/repos/taylor/reef/pulls/1", tok, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /pulls/1 = %d: %s", status, string(body))
	}
	var viewResp struct {
		Number       int    `json:"number"`
		Title        string `json:"title"`
		State        string `json:"state"`
		HeadSnapshot string `json:"head_snapshot"`
		MergeStatus  string `json:"merge_status"`
		Comments     []struct {
			Body string `json:"body"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(body, &viewResp); err != nil {
		t.Fatalf("decode GET /pulls/1: %v (%s)", err, string(body))
	}
	if viewResp.Number != 1 || viewResp.Title != "Add training script" || viewResp.State != "open" || viewResp.HeadSnapshot == "" || len(viewResp.Comments) != 1 || viewResp.Comments[0].Body != "LGTM!" {
		t.Fatalf("unexpected GET /pulls/1 response: %+v", viewResp)
	}
	if viewResp.MergeStatus != "fast-forward" {
		t.Fatalf("merge_status = %q, want fast-forward", viewResp.MergeStatus)
	}

	// --- 5. commit_status webhooks for all four states ---
	for _, state := range []string{"pending", "success", "failure", "error"} {
		status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/statuses/"+viewResp.HeadSnapshot, tok, map[string]string{
			"context":     "ci/" + state,
			"state":       state,
			"description": "state=" + state,
		})
		if status != http.StatusOK {
			t.Fatalf("POST status %s = %d: %s", state, status, string(body))
		}
		cap := sink.waitForEventAction(t, "commit_status", state, func(m map[string]any) bool {
			st, _ := m["status"].(map[string]any)
			return fmt.Sprint(m["snapshot"]) == viewResp.HeadSnapshot && fmt.Sprint(st["description"]) == "state="+state
		})
		verifyWebhookSignature(t, cap, secret)
		waitWebhookDelivery(t, pg, rp.ID, "commit_status "+state, func(d db.WebhookDelivery) bool {
			if d.EventType != "commit_status" || deliveryAction(d) != state {
				return false
			}
			var m map[string]any
			_ = json.Unmarshal([]byte(d.PayloadJSON), &m)
			st, _ := m["status"].(map[string]any)
			return fmt.Sprint(st["description"]) == "state="+state
		})
	}

	// --- 6. Merge PR #1 via API + signed merged webhook + bucket event ---
	status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/pulls/1/merge", tok, map[string]bool{"delete_branch": true})
	if status != http.StatusOK {
		t.Fatalf("POST /pulls/1/merge = %d: %s", status, string(body))
	}
	var mergeResp struct {
		Number         int    `json:"number"`
		State          string `json:"state"`
		BaseBranch     string `json:"base_branch"`
		MergedSnapshot string `json:"merged_snapshot"`
	}
	if err := json.Unmarshal(body, &mergeResp); err != nil || mergeResp.State != "merged" || mergeResp.MergedSnapshot == "" {
		t.Fatalf("merge response = %s (err=%v)", string(body), err)
	}
	mergedCap := sink.waitForEventAction(t, "pull_request", "merged", func(m map[string]any) bool {
		return fmt.Sprint(m["number"]) == "1"
	})
	verifyWebhookSignature(t, mergedCap, secret)
	waitWebhookDelivery(t, pg, rp.ID, "pr merged", func(d db.WebhookDelivery) bool {
		return d.EventType == "pull_request" && deliveryAction(d) == "merged" && strings.Contains(d.PayloadJSON, `"number":1`)
	})

	// Repo.PollEvents reads the canonical events/<id>.json written by Hub merge.
	events, _, err := r.PollEvents(ctx, repo.WatchOptions{})
	if err != nil {
		t.Fatalf("PollEvents after API merge: %v", err)
	}
	foundAPIMergeEvent := false
	for _, ev := range events {
		if ev.Branch == "main" && ev.After == mergeResp.MergedSnapshot && ev.Type == "push" && ev.Version == 1 && ev.ID != "" {
			foundAPIMergeEvent = true
		}
	}
	if !foundAPIMergeEvent {
		t.Fatalf("PollEvents did not observe API web-merge event (merged=%s): %+v", mergeResp.MergedSnapshot, events)
	}

	// --- 7. Web UI PR merge (second PR) also writes bucket event + webhook ---
	if _, err := r.Fork(ctx, "feat-web", "HEAD", "", true, view.FullSpec()); err != nil {
		t.Fatalf("Fork feat-web: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "web.txt"), []byte("from web merge\n"), 0o644)
	if _, err := r.Commit(ctx, "add web.txt", nil, false); err != nil {
		t.Fatalf("Commit feat-web: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push feat-web: %v", err)
	}
	status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/pulls", tok, map[string]string{
		"title": "Web merge PR", "head_branch": "feat-web", "base_branch": "main",
	})
	if status != http.StatusCreated {
		t.Fatalf("create PR #2 = %d: %s", status, string(body))
	}
	postWebPR := func(path, form string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sess})
		resp, rerr := noRedir.Do(req)
		if rerr != nil {
			t.Fatalf("POST %s: %v", path, rerr)
		}
		_ = resp.Body.Close()
		return resp
	}
	closedResp := postWebPR("/taylor/reef/pull/2/close", "")
	if closedResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("web close PR #2 = %d", closedResp.StatusCode)
	}
	closedCap := sink.waitForEventAction(t, "pull_request", "closed", func(m map[string]any) bool {
		return fmt.Sprint(m["number"]) == "2"
	})
	verifyWebhookSignature(t, closedCap, secret)
	reopenedResp := postWebPR("/taylor/reef/pull/2/reopen", "")
	if reopenedResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("web reopen PR #2 = %d", reopenedResp.StatusCode)
	}
	reopenedCap := sink.waitForEventAction(t, "pull_request", "reopened", func(m map[string]any) bool {
		return fmt.Sprint(m["number"]) == "2"
	})
	verifyWebhookSignature(t, reopenedCap, secret)
	webMergeReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/pull/2/merge", strings.NewReader(""))
	webMergeReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	webMergeReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sess})
	webMergeResp, err := noRedir.Do(webMergeReq)
	if err != nil {
		t.Fatalf("web merge PR #2: %v", err)
	}
	_ = webMergeResp.Body.Close()
	if webMergeResp.StatusCode != http.StatusSeeOther || !strings.Contains(webMergeResp.Header.Get("Location"), "msg=Merged") {
		t.Fatalf("web merge PR #2 = status %d loc %q", webMergeResp.StatusCode, webMergeResp.Header.Get("Location"))
	}
	pr2, err := pg.GetPullRequestByNumber(ctx, rp.ID, 2)
	if err != nil || pr2.State != "merged" || pr2.MergedSnapshot == "" {
		t.Fatalf("PR #2 after web merge = %+v (err=%v)", pr2, err)
	}
	webMergedCap := sink.waitForEventAction(t, "pull_request", "merged", func(m map[string]any) bool {
		return fmt.Sprint(m["number"]) == "2"
	})
	verifyWebhookSignature(t, webMergedCap, secret)
	events2, _, err := r.PollEvents(ctx, repo.WatchOptions{})
	if err != nil {
		t.Fatalf("PollEvents after web merge: %v", err)
	}
	foundWebMergeEvent := false
	for _, ev := range events2 {
		if ev.Branch == "main" && ev.After == pr2.MergedSnapshot && ev.Type == "push" {
			foundWebMergeEvent = true
		}
	}
	if !foundWebMergeEvent {
		t.Fatalf("PollEvents did not observe web-merge event (merged=%s): %+v", pr2.MergedSnapshot, events2)
	}

	// --- 8. Settings page shows secret placeholder + last 20 deliveries ---
	settingsReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/settings", nil)
	settingsReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sess})
	settingsResp, err := ts.Client().Do(settingsReq)
	if err != nil || settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings = (%v, %v)", err, settingsResp.StatusCode)
	}
	settingsHTMLBytes, _ := io.ReadAll(settingsResp.Body)
	_ = settingsResp.Body.Close()
	settingsHTML := string(settingsHTMLBytes)
	for _, want := range []string{"webhook_secret", "Webhook Deliveries", "Replay", "/settings/webhooks/", "commit_status", "pull_request"} {
		if !strings.Contains(settingsHTML, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if strings.Contains(settingsHTML, secret) {
		t.Fatalf("settings page leaked raw webhook secret")
	}

	// --- 9. Replay endpoint (admin-only) records a new signed delivery ---
	allBefore, err := pg.ListWebhookDeliveries(ctx, rp.ID, 100)
	if err != nil || len(allBefore) == 0 {
		t.Fatalf("ListWebhookDeliveries before replay = (%d, %v)", len(allBefore), err)
	}
	targetDelivery := allBefore[len(allBefore)-1]
	capturedBefore := len(sink.snapshot())
	replayReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/settings/webhooks/"+targetDelivery.ID+"/replay", nil)
	replayReq.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sess})
	replayResp, err := noRedir.Do(replayReq)
	if err != nil {
		t.Fatalf("replay POST: %v", err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusSeeOther || !strings.Contains(replayResp.Header.Get("Location"), "msg=Replayed") {
		t.Fatalf("replay status=%d loc=%q", replayResp.StatusCode, replayResp.Header.Get("Location"))
	}
	var replayed db.WebhookDelivery
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, _ := pg.ListWebhookDeliveries(ctx, rp.ID, 100)
		if len(rows) > len(allBefore) {
			for _, d := range rows {
				if d.ID != targetDelivery.ID && d.PayloadJSON == targetDelivery.PayloadJSON && d.EventType == targetDelivery.EventType {
					replayed = d
					break
				}
			}
			if replayed.ID != "" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("replay did not record a new delivery (before=%d)", len(allBefore))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if replayed.StatusCode != http.StatusOK {
		t.Fatalf("replayed delivery = %+v", replayed)
	}
	replayedCap := sink.waitFor(t, "replay", func(c capturedWebhook) bool {
		return len(sink.snapshot()) > capturedBefore && bytes.Equal(c.Body, []byte(targetDelivery.PayloadJSON)) &&
			c.Header.Get("X-Furl-Delivery") == replayed.ID
	})
	verifyWebhookSignature(t, replayedCap, secret)

	// Non-admin (unauthenticated) replay must not succeed.
	unauthReplay, _ := noRedir.Post(ts.URL+"/taylor/reef/settings/webhooks/"+targetDelivery.ID+"/replay", "", nil)
	if unauthReplay.StatusCode == http.StatusSeeOther && strings.Contains(unauthReplay.Header.Get("Location"), "msg=Replayed") {
		t.Fatalf("unauthenticated replay unexpectedly succeeded: %q", unauthReplay.Header.Get("Location"))
	}
	_ = unauthReplay.Body.Close()

	// --- 10. Webhook secret settings: blank preserves, explicit updates, checkbox clears ---
	postSettings := func(values url.Values) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/taylor/reef/settings", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sess})
		resp, err := noRedir.Do(req)
		if err != nil || resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("POST settings = (%v, %v)", err, resp.StatusCode)
		}
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if !strings.Contains(loc, "msg=Settings+saved") {
			t.Fatalf("POST settings redirect = %q, want Settings+saved", loc)
		}
	}
	baseForm := func() url.Values {
		return url.Values{
			"description":    {"demo"},
			"visibility":     {"private"},
			"default_branch": {"main"},
			"webhook_url":    {"https://example.com/hook"},
		}
	}
	blankSecret := baseForm()
	blankSecret.Set("webhook_secret", "")
	postSettings(blankSecret)
	reloaded, _ := pg.GetRepoByID(ctx, rp.ID)
	if reloaded.WebhookSecret != secret {
		t.Fatalf("blank webhook_secret changed stored secret to %q", reloaded.WebhookSecret)
	}
	rotate := baseForm()
	rotate.Set("webhook_secret", "rotated-secret-xyz")
	postSettings(rotate)
	reloaded, _ = pg.GetRepoByID(ctx, rp.ID)
	if reloaded.WebhookSecret != "rotated-secret-xyz" {
		t.Fatalf("webhook_secret update = %q", reloaded.WebhookSecret)
	}
	clearForm := baseForm()
	clearForm.Set("clear_webhook_secret", "on")
	postSettings(clearForm)
	reloaded, _ = pg.GetRepoByID(ctx, rp.ID)
	if reloaded.WebhookSecret != "" {
		t.Fatalf("clear_webhook_secret did not clear secret: %q", reloaded.WebhookSecret)
	}
}
