package hub_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, G: 107, B: 74, A: 255})
	img.Set(1, 0, color.RGBA{R: 46, G: 196, B: 182, A: 255})
	img.Set(0, 1, color.RGBA{R: 20, G: 33, B: 61, A: 255})
	img.Set(1, 1, color.RGBA{R: 255, G: 209, B: 102, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode tiny png: %v", err)
	}
	return buf.Bytes()
}

func newShareTestHub(t *testing.T) (*hub.Server, *db.Store, *httptest.Server, store.Store) {
	t.Helper()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "share-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("share-test-hub-secret-key-32-bytes!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, pg, ts, blobRoot
}

func postShareJSON(t *testing.T, client *http.Client, endpoint, token string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", endpoint, err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, data
}

func assertPNGCard(t *testing.T, client *http.Client, rawURL string) {
	t.Helper()
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s status = %d, want 200 (%s)", rawURL, resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("GET %s Content-Type = %q, want image/png", rawURL, ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "public") || !strings.Contains(cc, "max-age=300") {
		t.Fatalf("GET %s Cache-Control = %q, want public, max-age=300", rawURL, cc)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read PNG: %v", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode PNG config: %v", err)
	}
	if cfg.Width != 1200 || cfg.Height != 630 {
		t.Fatalf("OG PNG dimensions = %dx%d, want 1200x630", cfg.Width, cfg.Height)
	}
}

func TestSharedDiffSharePageAssetsOGAndLimits(t *testing.T) {
	srv, pg, ts, blobStore := newShareTestHub(t)
	ctx := context.Background()
	client := ts.Client()

	if _, err := srv.EnsureBootstrapAdmin(ctx, "taylor", "taylor@example.com", "correcthorsebattery"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	owner, err := pg.GetUserByHandle(ctx, "taylor")
	if err != nil {
		t.Fatalf("GetUserByHandle: %v", err)
	}
	if _, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID:     owner.ID,
		Name:        "og-public",
		Description: "Public repo used to verify OpenGraph cards",
		Visibility:  "public",
		StorageMode: "managed",
	}); err != nil {
		t.Fatalf("CreateRepo public: %v", err)
	}
	if _, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID:     owner.ID,
		Name:        "og-private",
		Description: "Secret repository",
		Visibility:  "private",
		StorageMode: "managed",
	}); err != nil {
		t.Fatalf("CreateRepo private: %v", err)
	}
	token, prefix, hash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      owner.ID,
		Name:        "share-test",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}

	pngBytes := tinyPNG(t)
	report := diff.Report{
		Version: 1,
		From:    "main",
		To:      "exp-1",
		Files: []diff.FileDiff{
			{
				Version: 1,
				Adapter: "text",
				Path:    "src/<img src=x onerror=alert(1)>.py",
				Status:  diff.StatusModified,
				Summary: "<script>alert('summary')</script> changed",
				Sections: []diff.Section{
					{
						Kind:  diff.KindText,
						Title: "<b>Hunk</b>",
						Hunks: []diff.TextHunk{{
							OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1,
							Lines: []string{"-old <script>alert('line')</script>", "+new"},
						}},
					},
					{
						Kind:  diff.KindKV,
						Title: "Params",
						Items: []diff.KVItem{{Op: "mod", Key: "lr", OldValue: "0.001", Value: "0.0003"}},
					},
					{
						Kind:    diff.KindTable,
						Title:   "Rows",
						Columns: []string{"epoch", "loss"},
						Rows:    [][]string{{"1", "0.5"}},
					},
					{
						Kind:  diff.KindMarkdown,
						Title: "Notes",
						Body:  "# Notes\n\n<script>alert('md')</script> **bold**",
					},
					{
						Kind:     diff.KindImage,
						Title:    "Pixel",
						OldFile:  "pixel.png",
						NewFile:  "/etc/passwd",
						DiffFile: "pixel.png",
						Width:    2,
						Height:   2,
					},
				},
			},
			{
				Version: 1,
				Adapter: "csv",
				Path:    "data/metrics.csv",
				Status:  diff.StatusModified,
				Summary: "one row",
				Sections: []diff.Section{{
					Kind:    diff.KindTable,
					Columns: []string{"+ epoch", "- epoch"},
					Rows:    [][]string{{"+", "1"}, {"-", "2"}},
				}},
			},
		},
	}
	upload := map[string]any{
		"title":  "<script>alert('title')</script> Shared Dataset Diff",
		"ttl":    "7d",
		"report": report,
		"assets": []map[string]any{{
			"name":         "pixel.png",
			"content_type": "image/png",
			"data_base64":  base64.StdEncoding.EncodeToString(pngBytes),
		}},
	}
	uploadBody, _ := json.Marshal(upload)

	resp, respBody := postShareJSON(t, client, ts.URL+"/api/v1/diffs/share", "", uploadBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST share status = %d, want 201 (%s)", resp.StatusCode, string(respBody))
	}
	var out struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		OGImage   string `json:"og_image"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		t.Fatalf("decode share response: %v\n%s", err, string(respBody))
	}
	if out.ID == "" || out.URL != ts.URL+"/d/"+out.ID || out.OGImage != ts.URL+"/og/d/"+out.ID+".png" {
		t.Fatalf("unexpected share response: %+v", out)
	}
	expiresAt, err := time.Parse(time.RFC3339, out.ExpiresAt)
	if err != nil || expiresAt.Before(time.Now().Add(6*24*time.Hour)) || expiresAt.After(time.Now().Add(8*24*time.Hour)) {
		t.Fatalf("unexpected expires_at %q: %v", out.ExpiresAt, err)
	}

	// Metadata row persists with no owner for zero-signup, and report blob key.
	meta, err := pg.GetSharedDiff(ctx, out.ID)
	if err != nil {
		t.Fatalf("GetSharedDiff: %v", err)
	}
	if meta.CreatedBy != "" || meta.ExpiresAt == nil || meta.BlobKey != "shared-diffs/"+out.ID+"/report.json" {
		t.Fatalf("unexpected shared diff metadata: %+v", meta)
	}

	// GET /d/{id}: interactive HTML + OG/Twitter meta + XSS safety.
	pageResp, err := client.Get(out.URL)
	if err != nil {
		t.Fatalf("GET share page: %v", err)
	}
	pageBytes, _ := io.ReadAll(pageResp.Body)
	_ = pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("GET share page status = %d, want 200", pageResp.StatusCode)
	}
	page := string(pageBytes)
	for _, want := range []string{
		`property="og:title"`,
		`property="og:description"`,
		`property="og:image" content="` + out.OGImage + `"`,
		`name="twitter:card" content="summary_large_image"`,
		out.OGImage,
		`id="file-filter"`,
		`Copy link`,
		`data-shared-path=`,
		`text ×1`,
		`csv ×1`,
		`/d/` + out.ID + `/asset/pixel.png`,
		`<h1>Notes</h1>`,
		`data-diff-line="1"`,
		`data-diff-row="1"`,
		`openSharedFileNote`,
		`encodeNoteB64`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("share page missing %q\n%s", want, page)
		}
	}
	for _, bad := range []string{
		`<script>alert('title')</script>`,
		`<script>alert('summary')</script>`,
		`<script>alert('line')</script>`,
		`<script>alert('md')</script>`,
		`<img src=x onerror=alert(1)>`,
		`/etc/passwd`,
	} {
		if strings.Contains(page, bad) {
			t.Fatalf("share page contains unescaped/leaked %q", bad)
		}
	}

	// Asset route: strict sandbox CSP + nosniff + allowlisted content type.
	assetResp, err := client.Get(ts.URL + "/d/" + out.ID + "/asset/pixel.png")
	if err != nil {
		t.Fatalf("GET asset: %v", err)
	}
	assetBytes, _ := io.ReadAll(assetResp.Body)
	_ = assetResp.Body.Close()
	if assetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET asset status = %d, want 200", assetResp.StatusCode)
	}
	if ct := assetResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("asset Content-Type = %q, want image/png", ct)
	}
	if csp := assetResp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("asset CSP = %q, want sandbox", csp)
	}
	if nosniff := assetResp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("asset X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if !bytes.Equal(assetBytes, pngBytes) {
		t.Fatalf("asset bytes mismatch: got %d bytes, want %d", len(assetBytes), len(pngBytes))
	}

	// Dynamic OpenGraph cards.
	assertPNGCard(t, client, out.OGImage)
	assertPNGCard(t, client, ts.URL+"/og/r/taylor/og-public.png")

	for _, missing := range []string{
		ts.URL + "/og/r/taylor/og-private.png",
		ts.URL + "/og/r/taylor/does-not-exist.png",
		ts.URL + "/d/doesnotexist",
	} {
		r, err := client.Get(missing)
		if err != nil {
			t.Fatalf("GET %s: %v", missing, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", missing, r.StatusCode)
		}
	}

	// Optional Bearer auth attaches created_by while still zero-signup capable.
	authBody, _ := json.Marshal(map[string]any{
		"title":  "authenticated share",
		"report": diff.Report{Version: 1, From: "a", To: "b"},
	})
	authResp, authRespBody := postShareJSON(t, client, ts.URL+"/api/v1/diffs/share", token, authBody)
	if authResp.StatusCode != http.StatusCreated {
		t.Fatalf("authenticated share status = %d, want 201 (%s)", authResp.StatusCode, string(authRespBody))
	}
	var authOut struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(authRespBody, &authOut)
	authMeta, err := pg.GetSharedDiff(ctx, authOut.ID)
	if err != nil || authMeta.CreatedBy != owner.ID {
		t.Fatalf("authenticated share created_by = %q (err=%v), want %q", authMeta.CreatedBy, err, owner.ID)
	}

	// Expired metadata returns 404 on page, card, and asset routes.
	past := time.Now().UTC().Add(-time.Hour)
	expiredID := "expired001"
	if _, err := pg.CreateSharedDiff(ctx, db.SharedDiff{
		ShortID:   expiredID,
		BlobKey:   meta.BlobKey,
		Title:     "expired",
		ExpiresAt: &past,
	}); err != nil {
		t.Fatalf("CreateSharedDiff expired: %v", err)
	}
	for _, expiredURL := range []string{
		ts.URL + "/d/" + expiredID,
		ts.URL + "/d/" + expiredID + "/asset/pixel.png",
		ts.URL + "/og/d/" + expiredID + ".png",
	} {
		r, err := client.Get(expiredURL)
		if err != nil {
			t.Fatalf("GET expired %s: %v", expiredURL, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("GET expired %s status = %d, want 404", expiredURL, r.StatusCode)
		}
	}

	// Oversized JSON payload (> 8 MiB) is rejected.
	oversized := bytes.Repeat([]byte("a"), (8<<20)+256)
	overResp, _ := postShareJSON(t, client, ts.URL+"/api/v1/diffs/share", "", oversized)
	if overResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized share status = %d, want 413", overResp.StatusCode)
	}

	// Oversized / non-allowlisted asset validation.
	tooMany := make([]map[string]any, 65)
	for i := range tooMany {
		tooMany[i] = map[string]any{
			"name":         "a.png",
			"content_type": "image/png",
			"data_base64":  base64.StdEncoding.EncodeToString(pngBytes),
		}
	}
	tooManyBody, _ := json.Marshal(map[string]any{
		"report": diff.Report{Version: 1},
		"assets": tooMany,
	})
	tooManyResp, _ := postShareJSON(t, client, ts.URL+"/api/v1/diffs/share", "", tooManyBody)
	if tooManyResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("too many assets status = %d, want 400", tooManyResp.StatusCode)
	}
	svgBody, _ := json.Marshal(map[string]any{
		"report": diff.Report{Version: 1},
		"assets": []map[string]any{{
			"name":         "x.svg",
			"content_type": "image/svg+xml",
			"data_base64":  base64.StdEncoding.EncodeToString([]byte("<svg/>")),
		}},
	})
	svgResp, _ := postShareJSON(t, client, ts.URL+"/api/v1/diffs/share", "", svgBody)
	if svgResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("svg asset status = %d, want 400", svgResp.StatusCode)
	}

	// Per-IP token bucket rate limiter (20/hour) on a fresh server instance.
	limitedSrv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobStore,
		SecretKey:    []byte("share-test-hub-secret-key-32-bytes!"),
	})
	if err != nil {
		t.Fatalf("hub.New limited: %v", err)
	}
	limitedTS := httptest.NewServer(limitedSrv)
	t.Cleanup(limitedTS.Close)
	smallBody, _ := json.Marshal(map[string]any{
		"report": diff.Report{Version: 1, From: "r1", To: "r2"},
	})
	for i := 0; i < 20; i++ {
		r, b := postShareJSON(t, limitedTS.Client(), limitedTS.URL+"/api/v1/diffs/share", "", smallBody)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("rate-limit share %d status = %d, want 201 (%s)", i+1, r.StatusCode, string(b))
		}
	}
	rateResp, _ := postShareJSON(t, limitedTS.Client(), limitedTS.URL+"/api/v1/diffs/share", "", smallBody)
	if rateResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("21st share status = %d, want 429", rateResp.StatusCode)
	}
}
