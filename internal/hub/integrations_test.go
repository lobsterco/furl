package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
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

func TestSealSecretOpenSecretRoundTripAndTamperRejection(t *testing.T) {
	key := []byte("integration-secret-key-32-bytes!!")
	if got, err := SealSecret(key, ""); err != nil || got != "" {
		t.Fatalf("SealSecret(empty) = (%q, %v), want empty nil", got, err)
	}
	if got, err := OpenSecret(key, ""); err != nil || got != "" {
		t.Fatalf("OpenSecret(empty) = (%q, %v), want empty nil", got, err)
	}

	const plain = "whsec_test_plaintext_secret"
	sealed, err := SealSecret(key, plain)
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	if !strings.HasPrefix(sealed, "enc:v1:") {
		t.Fatalf("sealed secret missing enc:v1 prefix: %q", sealed)
	}
	if strings.Contains(sealed, plain) {
		t.Fatalf("sealed secret contains plaintext")
	}
	sealed2, err := SealSecret(key, plain)
	if err != nil {
		t.Fatalf("SealSecret second: %v", err)
	}
	if sealed == sealed2 {
		t.Fatalf("SealSecret reused nonce/ciphertext")
	}
	opened, err := OpenSecret(key, sealed)
	if err != nil || opened != plain {
		t.Fatalf("OpenSecret = (%q, %v), want %q", opened, err, plain)
	}
	if _, err := OpenSecret([]byte("different-key"), sealed); err == nil {
		t.Fatalf("OpenSecret with wrong key succeeded")
	}

	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(sealed, "enc:v1:"))
	if err != nil {
		t.Fatalf("decode sealed: %v", err)
	}
	raw[len(raw)-1] ^= 0xff
	tampered := "enc:v1:" + base64.RawURLEncoding.EncodeToString(raw)
	if _, err := OpenSecret(key, tampered); err == nil {
		t.Fatalf("OpenSecret accepted tampered ciphertext")
	}
	for _, malformed := range []string{"enc:v1:!!!not-base64!!!", "plaintext", "enc:v1:" + base64.RawURLEncoding.EncodeToString([]byte("short"))} {
		if _, err := OpenSecret(key, malformed); err == nil {
			t.Fatalf("OpenSecret accepted malformed secret %q", malformed)
		}
	}
}

func TestLinearAutolinkPlainAndHTMLXSSSafe(t *testing.T) {
	cfg := &db.RepoLinearIntegration{WorkspaceSlug: "acme", TeamKeys: []string{"ENG", "COR"}}
	wantENG1 := `<a class="linear-link" href="https://linear.app/acme/issue/ENG-1" target="_blank" rel="noopener noreferrer">ENG-1</a>`

	plain := autolinkLinearPlain(`Fix ENG-1 & <script>alert(1)</script> ignore UTF-8 and OPS-9`, cfg)
	plainStr := string(plain)
	if !strings.Contains(plainStr, wantENG1) {
		t.Fatalf("plain autolink missing ENG-1 link:\n%s", plainStr)
	}
	if strings.Contains(plainStr, "<script>") || !strings.Contains(plainStr, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("plain autolink did not escape script:\n%s", plainStr)
	}
	if strings.Contains(plainStr, "linear.app/acme/issue/UTF-8") || strings.Contains(plainStr, "linear.app/acme/issue/OPS-9") {
		t.Fatalf("plain autolink linked an unconfigured/non-issue token:\n%s", plainStr)
	}

	rendered := renderMarkdownHTML("Fix ENG-1 and <script>alert(2)</script> plus `ENG-2` and [docs](https://example.com/ENG-3)")
	linked := string(autolinkLinearHTML(rendered, cfg))
	if !strings.Contains(linked, wantENG1) {
		t.Fatalf("HTML autolink missing ENG-1 link:\n%s", linked)
	}
	if strings.Contains(linked, "linear.app/acme/issue/ENG-2") {
		t.Fatalf("HTML autolink linked inside <code>:\n%s", linked)
	}
	if strings.Contains(linked, "linear.app/acme/issue/ENG-3") {
		t.Fatalf("HTML autolink double-linked existing <a>:\n%s", linked)
	}
	if strings.Contains(linked, "<script>") || !strings.Contains(linked, "&lt;script&gt;alert(2)&lt;/script&gt;") {
		t.Fatalf("HTML autolink broke XSS escaping:\n%s", linked)
	}

	manual := template.HTML(`<p>Do ENG-4 and <a href="https://x.test">ENG-5</a> <code>ENG-6</code></p><pre>ENG-7</pre><p>COR-8</p>`)
	out := string(autolinkLinearHTML(manual, cfg))
	if !strings.Contains(out, "linear.app/acme/issue/ENG-4") || !strings.Contains(out, "linear.app/acme/issue/COR-8") {
		t.Fatalf("manual HTML autolink missing links:\n%s", out)
	}
	for _, forbidden := range []string{"issue/ENG-5", "issue/ENG-6", "issue/ENG-7"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("manual HTML autolink linked skipped context %q:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, `<a href="https://x.test">ENG-5</a>`) || !strings.Contains(out, `<pre>ENG-7</pre>`) {
		t.Fatalf("manual HTML autolink altered existing markup:\n%s", out)
	}
}

func postFormNoRedirect(t *testing.T, client *http.Client, endpoint string, cookie *http.Cookie, values url.Values) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatalf("new POST %s: %v", endpoint, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", endpoint, err)
	}
	return resp
}

func TestSlackAndSignedWebhookIntegrationsLifecycle(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "integration-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	secretKey := []byte("integration-test-secret-key-32-bytes!")
	srv, err := New(Config{
		DB:                  pg,
		ManagedStore:        blobRoot,
		SecretKey:           secretKey,
		BaseURL:             "https://hub.example.test",
		WebhookURLValidator: func(string) error { return nil },
		WebhookHTTPClient:   &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	slackSink := &webhookSink{}
	slackTS := httptest.NewServer(http.HandlerFunc(slackSink.handle))
	t.Cleanup(slackTS.Close)
	customSink := &webhookSink{}
	customTS := httptest.NewServer(http.HandlerFunc(customSink.handle))
	t.Cleanup(customTS.Close)

	pwHash, _ := HashPassword("password1234")
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: owner.ID, Name: "reef", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	sess, sessHash := NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, owner.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sess}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Create Slack integration (scope to pull_request on release/*) and signed
	// custom webhook integration (push + pull_request).
	resp := postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/integrations", cookie, url.Values{
		"kind":          {"slack"},
		"name":          {"alerts"},
		"target_url":    {slackTS.URL + "/slack"},
		"events":        {"pull_request"},
		"branch_filter": {"release/*"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "msg=Integration+added") {
		t.Fatalf("create slack = %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	const customSecret = "whsec_custom_integration_123"
	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/integrations", cookie, url.Values{
		"kind":       {"webhook"},
		"name":       {"custom"},
		"target_url": {customTS.URL + "/custom"},
		"secret":     {customSecret},
		"events":     {"push", "pull_request"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "msg=Integration+added") {
		t.Fatalf("create custom = %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	integs, err := pg.ListRepoIntegrations(ctx, rp.ID)
	if err != nil || len(integs) != 2 {
		t.Fatalf("ListRepoIntegrations = (%d, %v)", len(integs), err)
	}
	var slackInteg, customInteg db.RepoIntegration
	for _, in := range integs {
		switch in.Kind {
		case "slack":
			slackInteg = in
		case "webhook":
			customInteg = in
		}
	}
	if slackInteg.ID == "" || customInteg.ID == "" {
		t.Fatalf("missing integrations: %+v", integs)
	}
	if !strings.HasPrefix(customInteg.SecretEnc, "enc:v1:") || strings.Contains(customInteg.SecretEnc, customSecret) {
		t.Fatalf("custom secret not sealed: %q", customInteg.SecretEnc)
	}
	if plain, err := OpenSecret(secretKey, customInteg.SecretEnc); err != nil || plain != customSecret {
		t.Fatalf("OpenSecret(custom) = (%q, %v)", plain, err)
	}
	if slackInteg.SecretEnc != "" {
		t.Fatalf("slack secret unexpectedly stored: %q", slackInteg.SecretEnc)
	}

	// Invalid kind is rejected with a clear error.
	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/integrations", cookie, url.Values{
		"kind": {"email"}, "target_url": {"https://example.com"},
	})
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=") {
		t.Fatalf("invalid kind location = %q, want err", loc)
	}

	fields := func(num int, branch string) map[string]any {
		return map[string]any{
			"number":      num,
			"title":       "Ship it",
			"body":        "body",
			"state":       "open",
			"author":      "taylor",
			"head_branch": branch,
			"base_branch": "main",
			"sender":      "taylor",
		}
	}

	// Pull request on feat/x matches the custom webhook but NOT Slack's release/* filter.
	srv.emitWebhook(rp, "pull_request", "opened", fields(1, "feat/x"))
	customSink.waitForEventAction(t, "pull_request", "opened", func(m map[string]any) bool {
		return fmt.Sprint(m["number"]) == "1"
	})
	time.Sleep(80 * time.Millisecond)
	if got := len(slackSink.snapshot()); got != 0 {
		t.Fatalf("slack received branch-filtered PR event (%d captures)", got)
	}

	// Pull request on release/v1 matches both. Slack must be Block Kit and unsigned.
	srv.emitWebhook(rp, "pull_request", "opened", fields(2, "release/v1"))
	slackCap := slackSink.waitFor(t, "slack pr", func(c capturedWebhook) bool {
		return c.Header.Get("X-Furl-Event") == "pull_request" && strings.Contains(string(c.Body), "/pull/2")
	})
	if got := slackCap.Header.Get("X-Furl-Signature-256"); got != "" {
		t.Fatalf("slack webhook sent X-Furl-Signature-256 = %q", got)
	}
	if got := slackCap.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("slack Content-Type = %q", got)
	}
	var slackPayload struct {
		Text   string           `json:"text"`
		Blocks []map[string]any `json:"blocks"`
	}
	if err := json.Unmarshal(slackCap.Body, &slackPayload); err != nil {
		t.Fatalf("slack payload not JSON: %v (%s)", err, string(slackCap.Body))
	}
	if slackPayload.Text == "" || len(slackPayload.Blocks) == 0 {
		t.Fatalf("slack payload missing text/blocks: %s", string(slackCap.Body))
	}
	if !strings.Contains(string(slackCap.Body), "https://hub.example.test/taylor/reef/pull/2") {
		t.Fatalf("slack payload missing hub link: %s", string(slackCap.Body))
	}

	customCap := customSink.waitFor(t, "custom release pr", func(c capturedWebhook) bool {
		return c.Header.Get("X-Furl-Event") == "pull_request" && strings.Contains(string(c.Body), `"number":2`)
	})
	verifyWebhookSignature(t, customCap, customSecret)
	if customCap.Header.Get("X-Furl-Delivery") == "" {
		t.Fatalf("custom webhook missing delivery header")
	}
	m := webhookPayloadMap(customCap)
	if fmt.Sprint(m["event"]) != "pull_request" || fmt.Sprint(m["action"]) != "opened" || fmt.Sprint(m["owner"]) != "taylor" || fmt.Sprint(m["repo"]) != "reef" {
		t.Fatalf("unexpected custom payload: %s", string(customCap.Body))
	}

	waitWebhookDelivery(t, pg, rp.ID, "custom delivery row", func(d db.WebhookDelivery) bool {
		return d.EventType == "pull_request" && d.IntegrationID == customInteg.ID && d.Kind == "webhook" && d.StatusCode == http.StatusOK
	})
	slackDelivery := waitWebhookDelivery(t, pg, rp.ID, "slack delivery row", func(d db.WebhookDelivery) bool {
		return d.EventType == "pull_request" && d.IntegrationID == slackInteg.ID && d.Kind == "slack" && d.StatusCode == http.StatusOK
	})
	if slackDelivery.Kind != "slack" || slackDelivery.TargetURL != slackTS.URL+"/slack" {
		t.Fatalf("unexpected slack delivery row: %+v", slackDelivery)
	}

	// Synchronous Test button route records a test delivery without signing Slack.
	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/integrations/"+slackInteg.ID+"/test", cookie, nil)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Test+delivery+sent") {
		t.Fatalf("slack test redirect = %q", loc)
	}
	slackTestCap := slackSink.waitFor(t, "slack test", func(c capturedWebhook) bool {
		return c.Header.Get("X-Furl-Event") == "test" && strings.Contains(string(c.Body), "Test event from taylor/reef")
	})
	if slackTestCap.Header.Get("X-Furl-Signature-256") != "" {
		t.Fatalf("slack test sent signature header")
	}
	slackTestDelivery := waitWebhookDelivery(t, pg, rp.ID, "slack test delivery", func(d db.WebhookDelivery) bool {
		return d.EventType == "test" && d.IntegrationID == slackInteg.ID && d.Kind == "slack" && d.StatusCode == http.StatusOK
	})

	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/integrations/"+customInteg.ID+"/test", cookie, nil)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Test+delivery+sent") {
		t.Fatalf("custom test redirect = %q", loc)
	}
	customTestCap := customSink.waitFor(t, "custom test", func(c capturedWebhook) bool {
		return c.Header.Get("X-Furl-Event") == "test"
	})
	verifyWebhookSignature(t, customTestCap, customSecret)
	waitWebhookDelivery(t, pg, rp.ID, "custom test delivery", func(d db.WebhookDelivery) bool {
		return d.EventType == "test" && d.IntegrationID == customInteg.ID && d.Kind == "webhook" && d.StatusCode == http.StatusOK
	})

	// Replay uses integration kind & decrypted secret (Slack stays unsigned; custom stays signed).
	beforeReplaySlack := len(slackSink.snapshot())
	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/webhooks/"+slackTestDelivery.ID+"/replay", cookie, nil)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Replayed") {
		t.Fatalf("slack replay redirect = %q", loc)
	}
	slackSink.waitFor(t, "slack replay", func(c capturedWebhook) bool {
		return len(slackSink.snapshot()) > beforeReplaySlack && bytes.Equal(c.Body, []byte(slackTestDelivery.PayloadJSON))
	})
	for _, c := range slackSink.snapshot() {
		if c.Header.Get("X-Furl-Signature-256") != "" {
			t.Fatalf("replayed slack delivery included signature")
		}
	}
	slackReplayDel := waitWebhookDelivery(t, pg, rp.ID, "slack replay delivery", func(d db.WebhookDelivery) bool {
		return d.ID != slackTestDelivery.ID && d.PayloadJSON == slackTestDelivery.PayloadJSON &&
			d.IntegrationID == slackInteg.ID && d.Kind == "slack" && d.StatusCode == http.StatusOK
	})
	if slackReplayDel.EventType != "test" {
		t.Fatalf("slack replay event = %q", slackReplayDel.EventType)
	}

	// Replay custom delivery keeps its HMAC signature.
	var customTestDelivery db.WebhookDelivery
	rows, _ := pg.ListWebhookDeliveries(ctx, rp.ID, 50)
	for _, d := range rows {
		if d.EventType == "test" && d.IntegrationID == customInteg.ID {
			customTestDelivery = d
			break
		}
	}
	if customTestDelivery.ID == "" {
		t.Fatalf("missing custom test delivery row")
	}
	beforeReplayCustom := len(customSink.snapshot())
	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/webhooks/"+customTestDelivery.ID+"/replay", cookie, nil)
	_ = resp.Body.Close()
	customSink.waitFor(t, "custom replay", func(c capturedWebhook) bool {
		return len(customSink.snapshot()) > beforeReplayCustom && bytes.Equal(c.Body, []byte(customTestDelivery.PayloadJSON))
	})
	replayedCustom := customSink.snapshot()[len(customSink.snapshot())-1]
	mac := hmac.New(sha256.New, []byte(customSecret))
	_, _ = mac.Write(replayedCustom.Body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := replayedCustom.Header.Get("X-Furl-Signature-256"); got != wantSig {
		t.Fatalf("replayed custom signature = %q, want %q", got, wantSig)
	}

	// Toggle disables Slack delivery; delete removes it.
	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/integrations/"+slackInteg.ID+"/toggle", cookie, url.Values{"enabled": {"off"}})
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Integration+disabled") {
		t.Fatalf("toggle redirect = %q", loc)
	}
	slackCount := len(slackSink.snapshot())
	srv.emitWebhook(rp, "pull_request", "opened", fields(3, "release/v2"))
	customSink.waitFor(t, "custom pr3", func(c capturedWebhook) bool {
		return c.Header.Get("X-Furl-Event") == "pull_request" && strings.Contains(string(c.Body), `"number":3`)
	})
	time.Sleep(80 * time.Millisecond)
	if len(slackSink.snapshot()) != slackCount {
		t.Fatalf("disabled slack integration still delivered")
	}

	resp = postFormNoRedirect(t, noRedir, ts.URL+"/taylor/reef/settings/integrations/"+slackInteg.ID+"/delete", cookie, nil)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Integration+removed") {
		t.Fatalf("delete redirect = %q", loc)
	}
	remaining, err := pg.ListRepoIntegrations(ctx, rp.ID)
	if err != nil || len(remaining) != 1 || remaining[0].ID != customInteg.ID {
		t.Fatalf("after delete integrations = %+v (err=%v)", remaining, err)
	}

	// Settings page renders the Integrations section, delivery kinds, and never
	// leaks sealed secrets.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/settings", nil)
	req.AddCookie(cookie)
	settingsResp, err := ts.Client().Do(req)
	if err != nil || settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings = (%v, %v)", err, settingsResp.StatusCode)
	}
	settingsBody, _ := io.ReadAll(settingsResp.Body)
	_ = settingsResp.Body.Close()
	html := string(settingsBody)
	for _, want := range []string{"Integrations", "Linear", "Slack &amp; Webhooks", "Custom Signed Webhook", "Webhook Deliveries", "slack", customInteg.ID} {
		if !strings.Contains(html, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if strings.Contains(html, customSecret) || strings.Contains(html, customInteg.SecretEnc) {
		t.Fatalf("settings page leaked webhook secret")
	}
}

type linearCallRecorder struct {
	mu            sync.Mutex
	discoverCalls int
	failDiscover  bool
	authHeaders   []string
	attachments   []map[string]any
	updates       []map[string]any
	issueStates   map[string]struct{ name, typ string }
}

func (r *linearCallRecorder) snapshotAttachments() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]map[string]any, len(r.attachments))
	copy(out, r.attachments)
	return out
}

func (r *linearCallRecorder) snapshotUpdates() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]map[string]any, len(r.updates))
	copy(out, r.updates)
	return out
}

func (r *linearCallRecorder) waitAttachments(t *testing.T, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for {
		got := r.snapshotAttachments()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d attachmentCreate calls (got %d)", n, len(got))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *linearCallRecorder) waitUpdates(t *testing.T, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for {
		got := r.snapshotUpdates()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d issueUpdate calls (got %d)", n, len(got))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLinearIntegrationDiscoveryAutolinksAndLiveSync(t *testing.T) {
	ctx := context.Background()
	rec := &linearCallRecorder{issueStates: map[string]struct{ name, typ string }{}, authHeaders: nil}
	const apiKey = "lin_api_test_secret_key"
	graphqlTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(body, &req)
		rec.mu.Lock()
		rec.authHeaders = append(rec.authHeaders, r.Header.Get("Authorization"))
		failDiscover := rec.failDiscover
		rec.mu.Unlock()
		writeData := func(data any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}
		switch {
		case strings.Contains(req.Query, "viewer") && strings.Contains(req.Query, "teams"):
			if failDiscover {
				w.Header().Set("Content-Type", "application/json")
				status := http.StatusUnauthorized
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"errors":[{"message":"invalid api key"}]}`))
				return
			}
			rec.mu.Lock()
			rec.discoverCalls++
			rec.mu.Unlock()
			writeData(map[string]any{
				"viewer": map[string]any{"organization": map[string]any{"urlKey": "acme", "name": "Acme"}},
				"teams": map[string]any{"nodes": []map[string]any{
					{"key": "ENG", "name": "Engineering"},
					{"key": "OPS", "name": "Operations"},
				}},
			})
		case strings.Contains(req.Query, "issue(id:"):
			id, _ := req.Variables["id"].(string)
			rec.mu.Lock()
			st, ok := rec.issueStates[id]
			rec.mu.Unlock()
			if !ok {
				st = struct{ name, typ string }{name: "In Progress", typ: "started"}
			}
			writeData(map[string]any{
				"issue": map[string]any{
					"id":         "uuid-" + id,
					"identifier": id,
					"state":      map[string]any{"id": "state-current", "name": st.name, "type": st.typ},
					"team": map[string]any{"states": map[string]any{"nodes": []map[string]any{
						{"id": "state-backlog", "name": "Backlog", "type": "backlog", "position": 0},
						{"id": "state-review", "name": "In Review", "type": "started", "position": 2},
						{"id": "state-shipped", "name": "Shipped", "type": "completed", "position": 1},
						{"id": "state-done", "name": "Done", "type": "completed", "position": 3},
					}}},
				},
			})
		case strings.Contains(req.Query, "attachmentCreate"):
			input, _ := req.Variables["input"].(map[string]any)
			rec.mu.Lock()
			rec.attachments = append(rec.attachments, input)
			rec.mu.Unlock()
			writeData(map[string]any{"attachmentCreate": map[string]any{"success": true}})
		case strings.Contains(req.Query, "issueUpdate"):
			id, _ := req.Variables["id"].(string)
			input, _ := req.Variables["input"].(map[string]any)
			rec.mu.Lock()
			rec.updates = append(rec.updates, map[string]any{"id": id, "stateId": fmt.Sprint(input["stateId"])})
			rec.mu.Unlock()
			writeData(map[string]any{"issueUpdate": map[string]any{"success": true}})
		default:
			http.Error(w, "unexpected query: "+req.Query, http.StatusBadRequest)
		}
	}))
	t.Cleanup(graphqlTS.Close)

	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "linear-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	secretKey := []byte("linear-test-secret-key-32-bytes!!")
	srv, err := New(Config{
		DB:                  pg,
		ManagedStore:        blobRoot,
		SecretKey:           secretKey,
		InviteOnly:          true,
		WebhookURLValidator: func(string) error { return nil },
		WebhookHTTPClient:   &http.Client{Timeout: 5 * time.Second},
		LinearAPIEndpoint:   graphqlTS.URL,
		LinearHTTPClient:    &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewUnstartedServer(srv)
	ts.Start()
	srv.cfg.BaseURL = ts.URL
	t.Cleanup(ts.Close)

	pwHash, _ := HashPassword("password1234")
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: owner.ID, Name: "reef", Visibility: "private", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	tok, prefix, hash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{UserID: owner.ID, Name: "cli", TokenPrefix: prefix, TokenHash: hash, Scopes: "repo:write"}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	t.Setenv("FURL_HUB_TOKEN", tok)
	sess, sessHash := NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, owner.ID, "test", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sess}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	linearSaveURL := ts.URL + "/taylor/reef/settings/integrations/linear"

	// Failed API key verification must not save a broken key.
	rec.mu.Lock()
	rec.failDiscover = true
	rec.mu.Unlock()
	resp := postFormNoRedirect(t, noRedir, linearSaveURL, cookie, url.Values{
		"api_key":        {"lin_api_bad"},
		"workspace_slug": {""},
		"team_keys":      {""},
	})
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=") || !strings.Contains(loc, "verification+failed") {
		t.Fatalf("failed key redirect = %q", loc)
	}
	if _, err := pg.GetRepoLinearIntegration(ctx, rp.ID); err == nil {
		t.Fatalf("broken Linear key was saved")
	}
	rec.mu.Lock()
	rec.failDiscover = false
	rec.mu.Unlock()

	// Save with API key auto-discovers workspace + teams and seals the key.
	resp = postFormNoRedirect(t, noRedir, linearSaveURL, cookie, url.Values{
		"api_key":             {apiKey},
		"workspace_slug":      {""},
		"team_keys":           {""},
		"auto_attach_pr":      {"on"},
		"transition_on_open":  {"on"},
		"transition_on_merge": {"on"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "msg=Linear+integration+saved") {
		t.Fatalf("save linear = %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cfg, err := pg.GetRepoLinearIntegration(ctx, rp.ID)
	if err != nil {
		t.Fatalf("GetRepoLinearIntegration: %v", err)
	}
	if cfg.WorkspaceSlug != "acme" || strings.Join(cfg.TeamKeys, ",") != "ENG,OPS" {
		t.Fatalf("discovered config = %+v", cfg)
	}
	if !strings.HasPrefix(cfg.APIKeyEnc, "enc:v1:") || strings.Contains(cfg.APIKeyEnc, apiKey) {
		t.Fatalf("api key not sealed: %q", cfg.APIKeyEnc)
	}
	if plain, err := OpenSecret(secretKey, cfg.APIKeyEnc); err != nil || plain != apiKey {
		t.Fatalf("OpenSecret(apiKey) = (%q, %v)", plain, err)
	}
	if !cfg.AutoAttachPR || !cfg.TransitionOnOpen || !cfg.TransitionOnMerge || cfg.OnlyClosingWords {
		t.Fatalf("toggles not saved as expected: %+v", cfg)
	}
	rec.mu.Lock()
	sawAPIKey := false
	for _, h := range rec.authHeaders {
		if h == apiKey {
			sawAPIKey = true
			break
		}
	}
	rec.mu.Unlock()
	if !sawAPIKey {
		t.Fatalf("Linear requests never sent Authorization api key")
	}

	// Settings page is clean and never echoes plaintext key.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/reef/settings", nil)
	req.AddCookie(cookie)
	settingsResp, err := ts.Client().Do(req)
	if err != nil || settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings = (%v, %v)", err, settingsResp.StatusCode)
	}
	settingsBody, _ := io.ReadAll(settingsResp.Body)
	_ = settingsResp.Body.Close()
	settingsHTML := string(settingsBody)
	for _, want := range []string{"Integrations", "Linear", "acme", "ENG", "Save Linear", "Remove Linear"} {
		if !strings.Contains(settingsHTML, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if strings.Contains(settingsHTML, apiKey) || strings.Contains(settingsHTML, cfg.APIKeyEnc) {
		t.Fatalf("settings page leaked Linear API key")
	}

	// Autolinks-only mode: clear key, keep workspace + validated/deduped teams.
	resp = postFormNoRedirect(t, noRedir, linearSaveURL, cookie, url.Values{
		"clear_api_key":  {"on"},
		"workspace_slug": {"acme"},
		"team_keys":      {"eng, ops, ENG"},
		"auto_attach_pr": {"on"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "msg=Linear+integration+saved") {
		t.Fatalf("autolinks save = %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cfg, err = pg.GetRepoLinearIntegration(ctx, rp.ID)
	if err != nil {
		t.Fatalf("GetRepoLinearIntegration(autolinks): %v", err)
	}
	if cfg.APIKeyEnc != "" || cfg.WorkspaceSlug != "acme" || strings.Join(cfg.TeamKeys, ",") != "ENG,OPS" {
		t.Fatalf("autolinks config = %+v", cfg)
	}

	// Invalid workspace/team keys rejected.
	resp = postFormNoRedirect(t, noRedir, linearSaveURL, cookie, url.Values{
		"workspace_slug": {"bad slug!"}, "team_keys": {"ENG"},
	})
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=") {
		t.Fatalf("invalid workspace redirect = %q", loc)
	}
	resp = postFormNoRedirect(t, noRedir, linearSaveURL, cookie, url.Values{
		"workspace_slug": {"acme"}, "team_keys": {"1BAD"},
	})
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=") {
		t.Fatalf("invalid team key redirect = %q", loc)
	}

	// Reinstate API key + toggles for live sync.
	resp = postFormNoRedirect(t, noRedir, linearSaveURL, cookie, url.Values{
		"api_key":             {apiKey},
		"workspace_slug":      {"acme"},
		"team_keys":           {"ENG,OPS"},
		"auto_attach_pr":      {"on"},
		"transition_on_open":  {"on"},
		"transition_on_merge": {"on"},
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("re-save linear = %d loc %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Seed a real repo with a feature branch for PR + status + merge flows.
	dir := filepath.Join(t.TempDir(), "reef")
	r, err := repo.Init(dir, ts.URL+"/taylor/reef", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Reef\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if _, err := r.Commit(ctx, "initial", nil, false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push main: %v", err)
	}
	if _, err := r.Fork(ctx, "feat-linear", "HEAD", "", true, view.FullSpec()); err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "linear.txt"), []byte("linear\n"), 0o644); err != nil {
		t.Fatalf("write linear.txt: %v", err)
	}
	if _, err := r.Commit(ctx, "work on ENG-1 and ENG-2", nil, false); err != nil {
		t.Fatalf("Commit feat: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push feat: %v", err)
	}

	// Open PR referencing two issues (one via closing keyword).
	status, body := apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/pulls", tok, map[string]string{
		"title":       "Fix ENG-1 login flow",
		"body":        "Closes ENG-2",
		"head_branch": "feat-linear",
		"base_branch": "main",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /pulls = %d: %s", status, string(body))
	}
	var createdPR struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(body, &createdPR); err != nil || createdPR.Number != 1 {
		t.Fatalf("decode create PR = %v (%s)", err, string(body))
	}
	status, body = apiJSONRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/repos/taylor/reef/pulls/1", tok, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /pulls/1 = %d: %s", status, string(body))
	}
	var prResp struct {
		HeadSnapshot string `json:"head_snapshot"`
	}
	if err := json.Unmarshal(body, &prResp); err != nil || prResp.HeadSnapshot == "" {
		t.Fatalf("decode PR = %v (%s)", err, string(body))
	}

	// Opened sync: attachmentCreate for both issues + In Review transition.
	attachments := rec.waitAttachments(t, 2)
	updates := rec.waitUpdates(t, 2)
	attachByIssue := map[string]map[string]any{}
	for _, a := range attachments {
		attachByIssue[fmt.Sprint(a["issueId"])] = a
	}
	eng1, ok := attachByIssue["uuid-ENG-1"]
	if !ok {
		t.Fatalf("missing attachment for ENG-1: %+v", attachments)
	}
	if eng1["url"] != ts.URL+"/taylor/reef/pull/1" {
		t.Fatalf("attachment url = %v", eng1["url"])
	}
	if eng1["title"] != "PR #1 · Fix ENG-1 login flow" {
		t.Fatalf("attachment title = %v", eng1["title"])
	}
	subtitle := fmt.Sprint(eng1["subtitle"])
	if !strings.Contains(subtitle, "taylor/reef · open · feat-linear → main") {
		t.Fatalf("attachment subtitle = %q", subtitle)
	}
	if eng1["iconUrl"] != ts.URL+"/static/favicon-32x32.png" {
		t.Fatalf("attachment iconUrl = %v", eng1["iconUrl"])
	}
	reviewIDs := map[string]bool{}
	for _, u := range updates {
		if fmt.Sprint(u["stateId"]) == "state-review" {
			reviewIDs[fmt.Sprint(u["id"])] = true
		}
	}
	if !reviewIDs["uuid-ENG-1"] || !reviewIDs["uuid-ENG-2"] {
		t.Fatalf("opened did not move both issues to In Review: %+v", updates)
	}

	// Commit status update refreshes attachments for the open PR with CI summary.
	status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/statuses/"+prResp.HeadSnapshot, tok, map[string]string{
		"context":     "ci",
		"state":       "success",
		"description": "all green",
	})
	if status != http.StatusOK {
		t.Fatalf("POST status = %d: %s", status, string(body))
	}
	attachments = rec.waitAttachments(t, 4)
	foundCI := false
	for _, a := range attachments {
		if strings.Contains(fmt.Sprint(a["subtitle"]), "CI ci: success") {
			foundCI = true
		}
	}
	if !foundCI {
		t.Fatalf("commit_status did not refresh attachment with CI summary: %+v", attachments)
	}

	// Merge moves both issues to Done (only_closing_words=false).
	status, body = apiJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/reef/pulls/1/merge", tok, map[string]bool{})
	if status != http.StatusOK {
		t.Fatalf("merge PR = %d: %s", status, string(body))
	}
	doneIDs := map[string]bool{}
	deadline := time.Now().Add(6 * time.Second)
	for {
		for _, u := range rec.snapshotUpdates() {
			if fmt.Sprint(u["stateId"]) == "state-done" {
				doneIDs[fmt.Sprint(u["id"])] = true
			}
		}
		if doneIDs["uuid-ENG-1"] && doneIDs["uuid-ENG-2"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("merge did not move both issues to Done: updates=%+v", rec.snapshotUpdates())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Wait for last_sync_status + last_sync_at persistence.
	deadline = time.Now().Add(6 * time.Second)
	var finalCfg *db.RepoLinearIntegration
	for {
		finalCfg, err = pg.GetRepoLinearIntegration(ctx, rp.ID)
		if err == nil && finalCfg.LastSyncStatus != "" && finalCfg.LastSyncAt != nil && strings.Contains(finalCfg.LastSyncStatus, "Synced") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("last_sync_status not persisted: %+v (err=%v)", finalCfg, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// only_closing_words=true: merging a PR with ENG-5 (non-closing) and
	// "Closes ENG-6" only moves ENG-6 to Done.
	cfg, err = pg.GetRepoLinearIntegration(ctx, rp.ID)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.OnlyClosingWords = true
	if _, err := pg.UpsertRepoLinearIntegration(ctx, *cfg); err != nil {
		t.Fatalf("upsert only_closing config: %v", err)
	}
	beforeUpdates := len(rec.snapshotUpdates())
	fakePR := &db.PullRequest{
		RepoID: rp.ID, Number: 9, Title: "ENG-5 unrelated work", Body: "Closes ENG-6",
		State: "open", HeadBranch: "feat-x", BaseBranch: "main",
	}
	if err := srv.syncPRToLinear(ctx, rp, fakePR, "merged"); err != nil {
		t.Fatalf("syncPRToLinear only_closing: %v", err)
	}
	afterUpdates := rec.snapshotUpdates()[beforeUpdates:]
	gotDone := map[string]bool{}
	for _, u := range afterUpdates {
		if fmt.Sprint(u["stateId"]) == "state-done" {
			gotDone[fmt.Sprint(u["id"])] = true
		}
	}
	if !gotDone["uuid-ENG-6"] {
		t.Fatalf("closing issue ENG-6 not moved to Done: %+v", afterUpdates)
	}
	if gotDone["uuid-ENG-5"] {
		t.Fatalf("only_closing_words=false behavior: non-closing ENG-5 moved to Done: %+v", afterUpdates)
	}

	// Remove Linear config route.
	resp = postFormNoRedirect(t, noRedir, linearSaveURL+"/delete", cookie, nil)
	_ = resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Linear+integration+removed") {
		t.Fatalf("remove linear redirect = %q", loc)
	}
	if _, err := pg.GetRepoLinearIntegration(ctx, rp.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("GetRepoLinearIntegration after delete = %v, want ErrNotFound", err)
	}
}

func TestIntegrationsHardeningGuards(t *testing.T) {
	// 1. SealSecret / OpenSecret must reject an empty encryption key.
	if _, err := SealSecret(nil, "lin_api_secret"); err == nil {
		t.Fatalf("SealSecret(nil, ...) unexpectedly succeeded")
	}
	sealed, err := SealSecret([]byte("strong-test-key-16b"), "lin_api_secret")
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	if _, err := OpenSecret(nil, sealed); err == nil {
		t.Fatalf("OpenSecret(nil, ...) unexpectedly succeeded")
	}

	// 2. extractLinearIssueKeys filters strictly by configured team_keys (ignoring
	// technical tokens like UTF-8/SHA-256 and out-of-scope teams) and prioritizes closing keys.
	allowed := map[string]struct{}{"ENG": {}}
	pr := &db.PullRequest{
		Title:      "Upgrade UTF-8 and SHA-256 over HTTP-2 for OPS-99",
		Body:       "Touches ENG-1 ENG-2 ENG-3 ENG-4 ENG-5 ENG-6 ENG-7 ENG-8 ENG-9 ENG-10 ENG-11. Closes ENG-42.",
		HeadBranch: "feat/TLS-1-ENG-42",
	}
	keys, closing := extractLinearIssueKeys(pr, allowed)
	if !closing["ENG-42"] {
		t.Fatalf("expected ENG-42 in closing set: %+v", closing)
	}
	if len(keys) != maxLinearKeysPerPR || keys[0] != "ENG-42" {
		t.Fatalf("expected closing key ENG-42 prioritized first within cap %d, got %+v", maxLinearKeysPerPR, keys)
	}
	for _, k := range keys {
		if !strings.HasPrefix(k, "ENG-") {
			t.Fatalf("out-of-scope token leaked into extracted keys: %q (all=%+v)", k, keys)
		}
	}

	// 3. Slack mrkdwn escaping neutralizes <!channel> and <url|spoof> injections.
	rp := &db.Repo{OwnerHandle: "taylor", Name: "reef"}
	slackRaw, err := buildSlackPayload("https://hub.furl.sh", rp, "pull_request", "opened", map[string]any{
		"number":      7,
		"title":       "Alert <!channel> & <https://evil.test|click|here>",
		"head_branch": "feat/<!here>",
		"base_branch": "main",
		"author":      "alice",
		"state":       "open",
	})
	if err != nil {
		t.Fatalf("buildSlackPayload: %v", err)
	}
	var decodedSlack struct {
		Text   string `json:"text"`
		Blocks []struct {
			Text *struct {
				Text string `json:"text"`
			} `json:"text"`
			Elements []struct {
				Text string `json:"text"`
			} `json:"elements"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(slackRaw, &decodedSlack); err != nil {
		t.Fatalf("json.Unmarshal slack payload: %v", err)
	}
	var allTexts []string
	allTexts = append(allTexts, decodedSlack.Text)
	for _, blk := range decodedSlack.Blocks {
		if blk.Text != nil {
			allTexts = append(allTexts, blk.Text.Text)
		}
		for _, el := range blk.Elements {
			allTexts = append(allTexts, el.Text)
		}
	}
	joined := strings.Join(allTexts, "\n")
	if strings.Contains(joined, "<!channel>") || strings.Contains(joined, "<!here>") || strings.Contains(joined, "<https://evil.test|") {
		t.Fatalf("unescaped Slack mrkdwn injection in decoded payload: %s", joined)
	}
	if !strings.Contains(decodedSlack.Text, "&lt;!channel&gt;") || !strings.Contains(joined, "&lt;!here&gt;") {
		t.Fatalf("expected escaped Slack mrkdwn tokens in decoded payload: text=%q all=%q", decodedSlack.Text, joined)
	}

	// 4. Unchecking all 4 Linear checkboxes (with toggles_present=1) persists all-false,
	// and replaying a delivery from a deleted Slack integration never signs with legacy WebhookSecret.
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "hardening-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	var gotSlackReplaySig string
	var gotSlackReplayCount int
	slackTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSlackReplaySig = r.Header.Get("X-Furl-Signature-256")
		gotSlackReplayCount++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slackTS.Close)

	srv, err := New(Config{
		DB:                  pg,
		ManagedStore:        blobRoot,
		SecretKey:           []byte("hardening-secret-key-32-bytes!!!!"),
		InviteOnly:          true,
		WebhookURLValidator: func(string) error { return nil },
		WebhookHTTPClient:   &http.Client{Timeout: 5 * time.Second},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	pwHash, _ := HashPassword("password1234")
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle: "admin1", Email: "admin1@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	repoRow, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID: owner.ID, Name: "hardened", Visibility: "private", StorageMode: "managed",
		WebhookURL: "https://legacy.example.com/hook", WebhookSecret: "legacy-top-secret",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	sess, sessHash := NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, owner.ID, "test", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sess}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Save Linear autolinks with toggles_present=1 and ALL checkboxes unchecked.
	resp := postFormNoRedirect(t, noRedir, ts.URL+"/admin1/hardened/settings/integrations/linear", cookie, url.Values{
		"workspace_slug":  {"acme"},
		"team_keys":       {"ENG"},
		"toggles_present": {"1"},
	})
	_ = resp.Body.Close()
	linCfg, err := pg.GetRepoLinearIntegration(ctx, repoRow.ID)
	if err != nil {
		t.Fatalf("GetRepoLinearIntegration: %v", err)
	}
	if linCfg.AutoAttachPR || linCfg.TransitionOnOpen || linCfg.TransitionOnMerge || linCfg.OnlyClosingWords {
		t.Fatalf("all-unchecked Linear toggles were not saved as false: %+v", linCfg)
	}

	// Create Slack integration, record a test delivery, delete the integration, then replay the delivery.
	integ, err := pg.CreateRepoIntegration(ctx, db.RepoIntegration{
		RepoID: repoRow.ID, Kind: "slack", Name: "Alerts", TargetURL: slackTS.URL, Events: []string{"push"}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateRepoIntegration: %v", err)
	}
	del := srv.sendIntegrationPayload(ctx, repoRow, integ, "test", slackTS.URL, []byte(`{"text":"hi"}`))
	if del == nil || del.StatusCode != http.StatusOK {
		t.Fatalf("initial slack send failed: %+v", del)
	}
	if err := pg.DeleteRepoIntegration(ctx, repoRow.ID, integ.ID); err != nil {
		t.Fatalf("DeleteRepoIntegration: %v", err)
	}
	storedDel, err := pg.GetWebhookDelivery(ctx, repoRow.ID, del.ID)
	if err != nil {
		t.Fatalf("GetWebhookDelivery: %v", err)
	}
	replayed, err := srv.replayWebhook(ctx, repoRow, storedDel)
	if err != nil || replayed == nil || replayed.StatusCode != http.StatusOK {
		t.Fatalf("replay deleted slack delivery = (%+v, %v), want 200", replayed, err)
	}
	if gotSlackReplaySig != "" {
		t.Fatalf("replaying deleted Slack delivery leaked legacy HMAC signature: %q", gotSlackReplaySig)
	}
	if replayed.Kind != "slack" || gotSlackReplayCount != 2 {
		t.Fatalf("expected kind=slack and 2 hits, got kind=%q hits=%d", replayed.Kind, gotSlackReplayCount)
	}
}
