package server_test

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestPagesHTMXAndAPI(t *testing.T) {
	srv := newTestServer(t)

	// 1. Core HTML pages render with 200.
	for _, path := range []string{"/", "/plugins", "/plugins/parquet", "/plugins/safetensors", "/docs", "/docs/providers", "/docs/plugins"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "furl") {
			t.Fatalf("GET %s missing expected content", path)
		}
	}

	// 2. HTMX partial search filters cleanly.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/plugins/partial?q=safetensors", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "furl-diff-safetensors") || strings.Contains(rec.Body.String(), "furl-diff-pdf") {
		t.Fatalf("HTMX partial search failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. HTMX publish plugin POST persists and emits HX-Trigger: pluginCreated.
	form := url.Values{
		"name":       {"furl-diff-arrow"},
		"author":     {"taylor"},
		"extensions": {".arrow, .feather"},
		"category":   {"data"},
		"summary":    {"Schema and batch count diffs for Apache Arrow IPC files."},
		"repo_url":   {"https://github.com/lobsterco/furl-diff-arrow"},
	}
	postReq := httptest.NewRequest("POST", "/plugins/submit", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, postReq)
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Trigger") != "pluginCreated" {
		t.Fatalf("POST /plugins/submit = %d trigger=%q body=%s", rec.Code, rec.Header().Get("HX-Trigger"), rec.Body.String())
	}

	// 4. JSON registry API includes the newly published plugin.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/plugins.json?q=arrow", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plugins.json = %d", rec.Code)
	}
	var payload struct {
		Version int            `json:"version"`
		Count   int            `json:"count"`
		Plugins []store.Plugin `json:"plugins"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode plugins.json: %v", err)
	}
	if payload.Version != 1 || payload.Count != 1 || payload.Plugins[0].Slug != "arrow" {
		t.Fatalf("plugins.json payload = %+v", payload)
	}

	// 5. /install.sh and /healthz and static assets.
	for _, path := range []string{"/install.sh", "/healthz", "/static/app.css", "/static/htmx.min.js"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d (len=%d)", path, rec.Code, rec.Body.Len())
		}
	}
}
