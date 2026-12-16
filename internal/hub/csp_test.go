package hub_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
	"github.com/lobsterco/furl/internal/store"
)

func getCSPTestBody(t *testing.T, client *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp, string(body)
}

func TestCSPBaselineHeadersOnHTMLPagesAndAPI(t *testing.T) {
	_, _, ts := newTestHub(t)

	resp, body := getCSPTestBody(t, ts.Client(), ts.URL+"/login")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "Sign in to hub.furl.sh") {
		t.Fatal("GET /login did not return the login page")
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("GET /login missing Content-Security-Policy header")
	}
	for _, want := range []string{
		"default-src 'self'",
		"base-uri 'self'",
		"form-action 'self'",
		"frame-ancestors 'none'",
		"object-src 'none'",
		"img-src 'self' data: blob:",
		"media-src 'self' data: blob:",
		"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com",
		"font-src 'self' https://fonts.gstatic.com",
		"script-src 'self' 'unsafe-inline'",
	} {
		if !strings.Contains(csp, want) {
			t.Fatalf("GET /login CSP missing %q: %s", want, csp)
		}
	}
	for _, forbidden := range []string{"cdn.jsdelivr.net", "wasm-unsafe-eval"} {
		if strings.Contains(csp, forbidden) {
			t.Fatalf("GET /login CSP unexpectedly contains %q when EnableDuckDB=false: %s", forbidden, csp)
		}
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("GET /login X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Fatalf("GET /login X-Frame-Options = %q, want SAMEORIGIN", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
		t.Fatalf("GET /login Referrer-Policy = %q, want strict-origin-when-cross-origin", got)
	}

	apiResp, _ := getCSPTestBody(t, ts.Client(), ts.URL+"/api/v1/whoami")
	if got := apiResp.Header.Get("Content-Security-Policy"); got != "default-src 'none'; frame-ancestors 'none'" {
		t.Fatalf("GET /api/v1/whoami CSP = %q, want strict API policy", got)
	}
}

func TestCSPDuckDBAllowsCDNOnlyWhenEnabled(t *testing.T) {
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "csp-duckdb-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("csp-duckdb-test-secret-key-32b!!!"),
		InviteOnly:   true,
		EnableDuckDB: true,
	})
	if err != nil {
		t.Fatalf("hub.New(EnableDuckDB): %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	resp, _ := getCSPTestBody(t, ts.Client(), ts.URL+"/login")
	csp := resp.Header.Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("GET /login missing Content-Security-Policy header")
	}
	for _, want := range []string{
		"script-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net 'wasm-unsafe-eval'",
		"connect-src 'self' https://cdn.jsdelivr.net",
		"worker-src 'self' blob:",
	} {
		if !strings.Contains(csp, want) {
			t.Fatalf("GET /login CSP missing %q when EnableDuckDB=true: %s", want, csp)
		}
	}
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("GET /login CSP lost baseline directives when EnableDuckDB=true: %s", csp)
	}
}

var scriptTagRE = regexp.MustCompile(`<script\b[^>]*>`)

func TestStaticJSAssetsServedAndLayoutHasNoInlineScripts(t *testing.T) {
	_, _, ts := newTestHub(t)
	client := ts.Client()

	for _, tc := range []struct {
		path     string
		contains []string
	}{
		{
			path: "/static/theme.js",
			contains: []string{
				`localStorage.getItem('furl-theme')`,
				`document.documentElement.dataset.theme = theme;`,
				`prefers-color-scheme: dark`,
			},
		},
		{
			path: "/static/htmx.min.js",
			contains: []string{
				`var htmx=`,
				`htmx:beforeSwap`,
			},
		},
		{
			path: "/static/hub.js",
			contains: []string{
				`function furlConfirm(`,
				`function copyText(`,
				`function insertCodeFence(`,
				`enhanceSelect`,
				`fuzzy-open`,
				`theme-toggle`,
				`nav-toggle`,
				`furlPageSignal`,
				`htmx:beforeSwap`,
			},
		},
	} {
		resp, body := getCSPTestBody(t, client, ts.URL+tc.path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
			t.Fatalf("GET %s Content-Type = %q, want text/javascript; charset=utf-8", tc.path, ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "public, no-cache" {
			t.Fatalf("GET %s Cache-Control = %q, want public, no-cache", tc.path, cc)
		}
		etag := resp.Header.Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s missing ETag header", tc.path)
		}
		req304, _ := http.NewRequest(http.MethodGet, ts.URL+tc.path, nil)
		req304.Header.Set("If-None-Match", etag)
		resp304, err := client.Do(req304)
		if err != nil {
			t.Fatalf("conditional GET %s: %v", tc.path, err)
		}
		_ = resp304.Body.Close()
		if resp304.StatusCode != http.StatusNotModified {
			t.Fatalf("conditional GET %s = %d, want 304", tc.path, resp304.StatusCode)
		}
		for _, want := range tc.contains {
			if !strings.Contains(body, want) {
				t.Fatalf("GET %s missing %q", tc.path, want)
			}
		}
	}

	_, html := getCSPTestBody(t, client, ts.URL+"/login")
	for _, want := range []string{
		`<script src="/static/theme.js?v=`,
		`<script src="/static/htmx.min.js?v=`,
		`<script src="/static/hub.js?v=`,
		`<meta name="htmx-config"`,
		`"allowEval":false`,
		`"selfRequestsOnly":true`,
		`<main id="hub-main" hx-boost="true"`,
		`hx-target="#hub-main"`,
		`hx-select="#hub-main"`,
		`hx-swap="outerHTML show:window:top"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("GET /login missing %q", want)
		}
	}
	tags := scriptTagRE.FindAllString(html, -1)
	if len(tags) != 3 {
		t.Fatalf("GET /login script tags = %v, want exactly 3 external scripts", tags)
	}
	for _, tag := range tags {
		if !strings.Contains(tag, `src="/static/`) {
			t.Fatalf("GET /login contains inline script tag %q", tag)
		}
	}
}

func TestHubMainBoostAndRawOptOut(t *testing.T) {
	ts := newCSPSeededServer(t)
	resp, html := getCSPTestBody(t, ts.Client(), ts.URL+"/taylor/csp-raw/blob/main/note.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET blob page = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		`<main id="hub-main" hx-boost="true"`,
		`id="hub-nav-progress"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("GET blob page missing %q", want)
		}
	}
	rawRE := regexp.MustCompile(`<a\b[^>]*href="/taylor/csp-raw/raw/main/note\.txt"[^>]*hx-boost="false"`)
	if !rawRE.MatchString(html) {
		t.Fatalf("GET blob page raw link missing hx-boost=\"false\": %s", html)
	}
}

func TestDarkModeThemeInitScriptInHead(t *testing.T) {
	_, _, ts := newTestHub(t)
	_, html := getCSPTestBody(t, ts.Client(), ts.URL+"/login")
	themeTag := `<script src="/static/theme.js?v=`
	themeIdx := strings.Index(html, themeTag)
	headEnd := strings.Index(html, "</head>")
	cssIdx := strings.Index(html, `<link rel="stylesheet" href="/static/hub.css?v=`)
	if themeIdx < 0 || headEnd < 0 || cssIdx < 0 {
		t.Fatalf("layout missing theme script (%d), </head> (%d), or hub.css (%d)", themeIdx, headEnd, cssIdx)
	}
	if themeIdx > headEnd {
		t.Fatal("theme.js script must load synchronously in <head> to prevent FOUC")
	}
	if themeIdx > cssIdx {
		t.Fatal("theme.js script must precede hub.css to prevent FOUC")
	}
	if strings.Contains(html, `localStorage.getItem('furl-theme')`) {
		t.Fatal("inline theme init script still present in layout HTML")
	}
	_, themeJS := getCSPTestBody(t, ts.Client(), ts.URL+"/static/theme.js")
	if !strings.Contains(themeJS, `localStorage.getItem('furl-theme')`) {
		t.Fatal("/static/theme.js missing localStorage theme read")
	}
	_, hubJS := getCSPTestBody(t, ts.Client(), ts.URL+"/static/hub.js")
	if !strings.Contains(hubJS, `localStorage.setItem('furl-theme', next)`) {
		t.Fatal("/static/hub.js missing theme toggle persistence")
	}
}

func newCSPSeededServer(t *testing.T) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "csp-seed-blobs"))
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
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		t.Fatalf("EnsureTeam: %v", err)
	}
	rb, err := env.RecreateRepo(ctx, team.Owner, "csp-raw", "CSP raw/badge fixture", "public")
	if err != nil {
		t.Fatalf("RecreateRepo: %v", err)
	}
	if _, err := rb.Commit(ctx, "main", team.Owner, "init", nil, seed.FileTree{}.SetString("note.txt", "hello csp\n")); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("csp-raw-badge-test-secret-32byt!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts
}

func TestRawRetainsSandboxCSP(t *testing.T) {
	ts := newCSPSeededServer(t)
	resp, _ := getCSPTestBody(t, ts.Client(), ts.URL+"/taylor/csp-raw/raw/main/note.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /raw/ note.txt = %d, want 200", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("GET /raw/ CSP = %q, want stricter sandbox policy", csp)
	}
	if strings.Contains(csp, "fonts.googleapis.com") || strings.Contains(csp, "fonts.gstatic.com") {
		t.Fatalf("GET /raw/ CSP was weakened by baseline HTML policy: %q", csp)
	}
	if strings.Contains(csp, "script-src") {
		t.Fatalf("GET /raw/ CSP allows script-src unexpectedly: %q", csp)
	}
}

func TestBadgeRetainsSandboxCSP(t *testing.T) {
	ts := newCSPSeededServer(t)
	resp, body := getCSPTestBody(t, ts.Client(), ts.URL+"/badge/taylor/csp-raw.svg?kind=ci")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /badge/ = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Fatalf("GET /badge/ Content-Type = %q, want image/svg+xml", ct)
	}
	if !strings.Contains(body, "<svg") {
		t.Fatal("GET /badge/ did not return SVG")
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("GET /badge/ CSP = %q, want stricter sandbox policy", csp)
	}
	if strings.Contains(csp, "fonts.googleapis.com") || strings.Contains(csp, "script-src") {
		t.Fatalf("GET /badge/ CSP was weakened by baseline HTML policy: %q", csp)
	}
}
