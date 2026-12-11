package server_test

import (
	"encoding/json"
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
	for _, path := range []string{"/", "/docs", "/docs/providers", "/docs/sparse-views", "/docs/security", "/docs/diffs"} {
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

	// 5. Static assets load cleanly.
	for _, path := range []string{"/static/app.css", "/static/htmx.min.js"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (len=%d)", path, rec.Code, rec.Body.Len())
		}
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
