package hub_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestHubStylesheetThemeAndMobileControls(t *testing.T) {
	_, _, ts := newTestHub(t)

	// /static/hub.css is embedded and served with the correct content type.
	resp, err := ts.Client().Get(ts.URL + "/static/hub.css")
	if err != nil {
		t.Fatalf("GET /static/hub.css: %v", err)
	}
	defer resp.Body.Close()
	cssBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read hub.css: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /static/hub.css = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/css; charset=utf-8" {
		t.Fatalf("GET /static/hub.css Content-Type = %q", ct)
	}
	css := string(cssBytes)
	for _, want := range []string{
		`[data-theme="dark"]`,
		`--bg: #0B1220`,
		`--surface: #131E33`,
		`@media (max-width: 760px)`,
		`.nav-toggle`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("hub.css missing %q", want)
		}
	}

	// Layout links the external stylesheet, initializes the theme before paint,
	// and exposes accessible desktop/mobile theme and navigation controls.
	loginResp, err := ts.Client().Get(ts.URL + "/login")
	if err != nil {
		t.Fatalf("GET /login: %v", err)
	}
	defer loginResp.Body.Close()
	htmlBytes, err := io.ReadAll(loginResp.Body)
	if err != nil {
		t.Fatalf("read /login: %v", err)
	}
	html := string(htmlBytes)
	for _, want := range []string{
		`<link rel="stylesheet" href="/static/hub.css" />`,
		`localStorage.getItem('furl-theme')`,
		`id="theme-toggle"`,
		`id="nav-toggle"`,
		`aria-controls="hub-nav"`,
		`id="hub-nav"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("GET /login missing %q", want)
		}
	}
	if strings.Contains(html, "var(--cream)") {
		t.Fatal("layout.html still contains inline hub styles")
	}
}
