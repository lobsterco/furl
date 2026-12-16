package server_test

import (
	"bytes"
	"encoding/json"
	"image/png"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	furlweb "github.com/lobsterco/furl/web"
	"github.com/lobsterco/furl/web/internal/server"
	"github.com/lobsterco/furl/web/internal/store"
)

func newTestServer(t *testing.T) *server.Server {
	t.Helper()
	st := store.NewMemoryStore()
	t.Cleanup(st.Close)
	staticSub, err := fs.Sub(furlweb.StaticFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(st, furlweb.TemplatesFS, staticSub, "v0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func TestPagesAssetsAndSecurityHeaders(t *testing.T) {
	srv := newTestServer(t)

	// 1. Core HTML pages render with 200 and baseline security headers.
	for _, path := range []string{"/", "/docs", "/docs/providers", "/docs/sparse-views", "/docs/security", "/docs/diffs", "/docs/migrating-from-git"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("GET %s missing security headers: %v", path, rec.Header())
		}
		if !strings.Contains(rec.Body.String(), "furl") {
			t.Fatalf("GET %s missing expected content", path)
		}
		if !strings.Contains(rec.Body.String(), `property="og:image" content="https://furl.sh/static/og-card.png"`) {
			t.Fatalf("GET %s missing og:image meta tag", path)
		}
		if path == "/" && !strings.Contains(rec.Body.String(), `href="/docs/providers"`) {
			t.Fatalf("GET / missing link to /docs/providers")
		}
		if path == "/docs/providers" {
			for _, want := range []string{
				"Verified Provider Compatibility Matrix",
				"Cloudflare R2",
				"AWS S3",
				"Google Cloud Storage",
				"DigitalOcean Spaces",
				"Tigris",
				"MinIO",
				"RustFS",
				"SeaweedFS",
				"Backblaze B2",
				"Garage (v2.0.0)",
				"furl remote probe",
			} {
				if !strings.Contains(rec.Body.String(), want) {
					t.Fatalf("GET /docs/providers missing %q", want)
				}
			}
		}
	}

	// 1b. Static OpenGraph PNG card is served at /static/og-card.png as 1200x630 PNG.
	ogRec := httptest.NewRecorder()
	srv.ServeHTTP(ogRec, httptest.NewRequest("GET", "/static/og-card.png", nil))
	if ogRec.Code != http.StatusOK || !strings.HasPrefix(ogRec.Header().Get("Content-Type"), "image/png") {
		t.Fatalf("GET /static/og-card.png = %d ct=%q", ogRec.Code, ogRec.Header().Get("Content-Type"))
	}
	ogCfg, err := png.DecodeConfig(bytes.NewReader(ogRec.Body.Bytes()))
	if err != nil || ogCfg.Width != 1200 || ogCfg.Height != 630 {
		t.Fatalf("GET /static/og-card.png decode=%v dims=%dx%d, want 1200x630", err, ogCfg.Width, ogCfg.Height)
	}

	// 2. Removed public plugin marketplace routes return 404 (no unauthenticated write surface).
	for _, req := range []*http.Request{
		httptest.NewRequest("GET", "/plugins", nil),
		httptest.NewRequest("POST", "/plugins/submit", strings.NewReader("name=x")),
		httptest.NewRequest("GET", "/api/v1/plugins", nil),
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404", req.Method, req.URL.Path, rec.Code)
		}
	}

	// 3. /install.sh validates OS, verifies SHA-256 checksums, & honors pinned version cleanly.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/install.sh", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "linux|darwin") || !strings.Contains(body, "verify_sha256") || !strings.Contains(body, "checksums.txt") || !strings.Contains(body, `PINNED_VERSION="${FURL_VERSION:-}"`) {
		t.Fatalf("GET /install.sh unexpected output: code=%d", rec.Code)
	}

	// 4. /health and /healthz return JSON with application/json Content-Type.
	for _, hpath := range []string{"/health", "/healthz"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", hpath, nil))
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("GET %s = %d ct=%q", hpath, rec.Code, rec.Header().Get("Content-Type"))
		}
		var hz struct {
			OK      bool   `json:"ok"`
			Backend string `json:"backend"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &hz); err != nil || !hz.OK {
			t.Fatalf("%s json = %+v err=%v", hpath, hz, err)
		}
	}

	// 5. Static assets & favicons load cleanly (GET + HEAD + transparent PNG check).
	for _, path := range []string{
		"/static/app.css",
		"/static/favicon.svg",
		"/static/favicon-32x32.png",
		"/static/favicon-16x16.png",
		"/favicon.ico",
		"/apple-touch-icon.png",
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (len=%d)", path, rec.Code, rec.Body.Len())
		}
		if strings.HasPrefix(path, "/static/favicon-") && strings.HasSuffix(path, ".png") {
			img, err := png.Decode(bytes.NewReader(rec.Body.Bytes()))
			if err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
			if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
				t.Fatalf("%s corner pixel alpha = %d, want 0 (transparent)", path, a)
			}
		}
	}
	for _, tc := range []struct {
		path string
		ct   string
	}{
		{"/favicon.ico", "image/x-icon"},
		{"/apple-touch-icon.png", "image/png"},
	} {
		headRec := httptest.NewRecorder()
		srv.ServeHTTP(headRec, httptest.NewRequest("HEAD", tc.path, nil))
		if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
			t.Fatalf("HEAD %s = %d bodyLen=%d", tc.path, headRec.Code, headRec.Body.Len())
		}
		if headRec.Header().Get("Content-Type") != tc.ct || headRec.Header().Get("Content-Length") == "" || headRec.Header().Get("Cache-Control") == "" || headRec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("HEAD %s headers = %v", tc.path, headRec.Header())
		}
	}
	homeRec := httptest.NewRecorder()
	srv.ServeHTTP(homeRec, httptest.NewRequest("GET", "/", nil))
	for _, want := range []string{`href="/favicon.ico"`, `href="/static/favicon.svg?v=`, `href="/static/app.css?v=`, `href="/apple-touch-icon.png"`} {
		if !strings.Contains(homeRec.Body.String(), want) {
			t.Fatalf("GET / missing expected asset tag %s", want)
		}
	}
	cssRec := httptest.NewRecorder()
	srv.ServeHTTP(cssRec, httptest.NewRequest("GET", "/static/app.css", nil))
	if cssRec.Code != http.StatusOK || cssRec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("unversioned /static/app.css = %d cc=%q, want 200 no-cache", cssRec.Code, cssRec.Header().Get("Cache-Control"))
	}
	cssETag := strings.Trim(cssRec.Header().Get("ETag"), `"`)
	if cssETag == "" {
		t.Fatal("unversioned /static/app.css missing ETag")
	}
	cssVRec := httptest.NewRecorder()
	srv.ServeHTTP(cssVRec, httptest.NewRequest("GET", "/static/app.css?v="+cssETag, nil))
	if cssVRec.Code != http.StatusOK || cssVRec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("versioned /static/app.css?v=%s = %d cc=%q, want 200 immutable", cssETag, cssVRec.Code, cssVRec.Header().Get("Cache-Control"))
	}
}

func TestInvalidLatestReleaseRejected(t *testing.T) {
	st := store.NewMemoryStore()
	defer st.Close()
	staticSub, err := fs.Sub(furlweb.StaticFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.New(st, furlweb.TemplatesFS, staticSub, `v0.1.0"; rm -rf /`); err == nil {
		t.Fatal("expected shell-injection latestRelease to be rejected")
	}
	if got := server.DisplayURL(":8080"); got != "http://localhost:8080" {
		t.Fatalf("DisplayURL(:8080) = %q", got)
	}
	if got := server.DisplayURL("127.0.0.1:8787"); got != "http://127.0.0.1:8787" {
		t.Fatalf("DisplayURL(127.0.0.1:8787) = %q", got)
	}
}

func TestHomeAndQuickstartGTMContent(t *testing.T) {
	srv := newTestServer(t)

	// Home reflects the real bucket layout, all 14 shipped adapters, and Hub CTA.
	home := httptest.NewRecorder()
	srv.ServeHTTP(home, httptest.NewRequest("GET", "/", nil))
	homeBody := home.Body.String()
	for _, want := range []string{
		"refs/branches/* (CAS)",
		"refs/tags/*",
		"All 14, built in",
		"safetensors",
		"npy/npz",
		"https://hub.furl.sh",
		"Managed R2 or BYOBS",
		"furl diff main exp-lr --share",
		"furl hub login",
		"furl hub pr create",
	} {
		if !strings.Contains(homeBody, want) {
			t.Fatalf("GET / missing %q", want)
		}
	}
	for _, bad := range []string{"refs/heads/*", "being baked"} {
		if strings.Contains(homeBody, bad) {
			t.Fatalf("GET / still contains stale copy %q", bad)
		}
	}

	// Quickstart leads with local zero-cloud try before cloud bucket setup, includes Hub/share docs, and avoids mandatory -S on step 1.
	qs := httptest.NewRecorder()
	srv.ServeHTTP(qs, httptest.NewRequest("GET", "/docs/quickstart", nil))
	qsBody := qs.Body.String()
	localIdx := strings.Index(qsBody, "10-second local quickstart")
	r2InitIdx := strings.Index(qsBody, "furl init r2://")
	if localIdx < 0 || r2InitIdx < 0 || localIdx > r2InitIdx {
		t.Fatalf("quickstart local section (idx=%d) must precede cloud init (idx=%d)", localIdx, r2InitIdx)
	}
	for _, want := range []string{
		"furl init",
		"furl branch new exp-1",
		"furl remote add origin r2://my-bucket/my-project",
		"furl init r2://my-bucket/my-project --encrypt",
		"furl diff --web",
		`furl shell-init zsh`,
		"furl update",
		"furl hub login",
		"furl hub whoami",
		"furl hub pr ls",
		"furl hub pr create",
		"furl hub pr view",
		"furl hub pr merge",
		"furl hub ci setup",
		"furl hub mirror setup",
		"furl diff main exp-lr --share",
	} {
		if !strings.Contains(qsBody, want) {
			t.Fatalf("GET /docs/quickstart missing %q", want)
		}
	}
	if strings.Contains(qsBody, `furl commit -S "initial snapshot"`) {
		t.Fatal("GET /docs/quickstart still makes -S signing mandatory on the initial cloud step")
	}

	// Diffs docs show the real flat [adapters] diff.toml syntax, not the legacy stub table.
	diffs := httptest.NewRecorder()
	srv.ServeHTTP(diffs, httptest.NewRequest("GET", "/docs/diffs", nil))
	diffsBody := diffs.Body.String()
	for _, want := range []string{
		"[adapters]",
		`&#34;*.myfmt&#34; = &#34;my-internal-differ&#34;`,
		"14 built-in adapters",
		"furl diff --share",
	} {
		if !strings.Contains(diffsBody, want) {
			t.Fatalf("GET /docs/diffs missing %q", want)
		}
	}
	if strings.Contains(diffsBody, "[adapters.myformat]") {
		t.Fatal("GET /docs/diffs still contains legacy [adapters.myformat] syntax")
	}
}
