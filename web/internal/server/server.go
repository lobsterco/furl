// Package server implements the furl.sh HTTP server, HTMX fragment endpoints,
// machine-readable plugin registry API, and install script delivery.
package server

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/lobsterco/furl/web/internal/docs"
	"github.com/lobsterco/furl/web/internal/store"
)

// Server wires HTTP routes to the PluginStore and embedded templates/assets.
type Server struct {
	store     store.PluginStore
	staticFS  fs.FS
	templates map[string]*template.Template
	partials  *template.Template
	mux       *http.ServeMux
	version   string
}

// New constructs a Server from embedded template and static filesystems.
func New(st store.PluginStore, tmplFS embed.FS, staticFS fs.FS, latestRelease string) (*Server, error) {
	if latestRelease == "" {
		latestRelease = "v0.1.0"
	}
	funcs := template.FuncMap{
		"formatCount": formatCount,
		"catLabel":    categoryLabel,
		"join":        strings.Join,
		"hasPrefix":   strings.HasPrefix,
		"lower":       strings.ToLower,
		"upper":       strings.ToUpper,
		"year":        func() int { return time.Now().UTC().Year() },
		"list":        func(vals ...string) []string { return vals },
		"dict": func(kv ...any) map[string]any {
			m := make(map[string]any, len(kv)/2)
			for i := 0; i+1 < len(kv); i += 2 {
				if k, ok := kv[i].(string); ok {
					m[k] = kv[i+1]
				}
			}
			return m
		},
	}

	pageFiles := []string{"home.html", "plugins.html", "plugin_detail.html", "docs.html"}
	pages := make(map[string]*template.Template, len(pageFiles))
	for _, pf := range pageFiles {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(
			tmplFS,
			"templates/layout.html",
			"templates/partials/*.html",
			"templates/"+pf,
		)
		if err != nil {
			return nil, fmt.Errorf("server: parse template %s: %w", pf, err)
		}
		pages[pf] = t
	}
	partials, err := template.New("partials").Funcs(funcs).ParseFS(tmplFS, "templates/partials/*.html")
	if err != nil {
		return nil, fmt.Errorf("server: parse partials: %w", err)
	}

	s := &Server{
		store:     st,
		staticFS:  staticFS,
		templates: pages,
		partials:  partials,
		mux:       http.NewServeMux(),
		version:   latestRelease,
	}
	s.routes()
	return s, nil
}

// ServeHTTP satisfies http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(s.staticFS)))
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /plugins", s.handlePlugins)
	s.mux.HandleFunc("GET /plugins/partial", s.handlePluginsPartial)
	s.mux.HandleFunc("POST /plugins/submit", s.handlePluginSubmit)
	s.mux.HandleFunc("GET /plugins/{slug}", s.handlePluginDetail)
	s.mux.HandleFunc("GET /docs", s.handleDocsIndex)
	s.mux.HandleFunc("GET /docs/{slug}", s.handleDocsPage)
	s.mux.HandleFunc("GET /plugins.json", s.handlePluginsJSON)
	s.mux.HandleFunc("GET /api/v1/plugins", s.handlePluginsJSON)
	s.mux.HandleFunc("GET /api/v1/plugins/{slug}", s.handlePluginJSON)
	s.mux.HandleFunc("GET /install.sh", s.handleInstallScript)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
}

func (s *Server) renderPage(w http.ResponseWriter, name string, data any) {
	t, ok := s.templates[name]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		http.Error(w, "render error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) renderPartial(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.partials.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, "render error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	all, err := s.store.List(r.Context(), store.ListFilter{Sort: "featured"})
	if err != nil {
		http.Error(w, "failed to load plugins", http.StatusInternalServerError)
		return
	}
	featured := all
	if len(featured) > 6 {
		featured = featured[:6]
	}
	s.renderPage(w, "home.html", map[string]any{
		"Title":       "furl — BYOBS: Bring Your Own Blob Storage",
		"Description": "Bring your own blob storage (S3, Cloudflare R2, or GCS). Any file size works natively — FastCDC packs, sparse views, age/SSH encryption, and batteries-included semantic diffs.",
		"ActiveNav":   "home",
		"Featured":    featured,
		"TotalCount":  len(all),
		"Backend":     s.store.Backend(),
		"Version":     s.version,
	})
}

func filterFromRequest(r *http.Request) store.ListFilter {
	q := r.URL.Query()
	return store.ListFilter{
		Query:     strings.TrimSpace(q.Get("q")),
		Category:  strings.TrimSpace(q.Get("category")),
		Origin:    strings.TrimSpace(q.Get("origin")),
		Extension: strings.TrimSpace(q.Get("ext")),
		Sort:      strings.TrimSpace(q.Get("sort")),
	}
}

func (s *Server) handlePlugins(w http.ResponseWriter, r *http.Request) {
	f := filterFromRequest(r)
	plugins, err := s.store.List(r.Context(), f)
	if err != nil {
		http.Error(w, "failed to query plugins", http.StatusInternalServerError)
		return
	}
	all, _ := s.store.List(r.Context(), store.ListFilter{})
	builtinCount, commCount := 0, 0
	for _, p := range all {
		if p.Builtin {
			builtinCount++
		} else {
			commCount++
		}
	}
	s.renderPage(w, "plugins.html", map[string]any{
		"Title":        "Plugins — furl.sh",
		"Description":  "Discover built-in and community semantic diff plugins for furl: Parquet, Safetensors, Jupyter notebooks, SQLite, PDFs, images, and more.",
		"ActiveNav":    "plugins",
		"Plugins":      plugins,
		"Filter":       f,
		"TotalCount":   len(all),
		"BuiltinCount": builtinCount,
		"CommCount":    commCount,
		"Backend":      s.store.Backend(),
	})
}

func (s *Server) handlePluginsPartial(w http.ResponseWriter, r *http.Request) {
	f := filterFromRequest(r)
	plugins, err := s.store.List(r.Context(), f)
	if err != nil {
		http.Error(w, "failed to query plugins", http.StatusInternalServerError)
		return
	}
	s.renderPartial(w, "plugin_grid.html", map[string]any{
		"Plugins": plugins,
		"Filter":  f,
	})
}

func (s *Server) handlePluginSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.renderPartial(w, "submit_feedback.html", map[string]any{"Error": "invalid form submission"})
		return
	}
	rawExts := strings.FieldsFunc(r.FormValue("extensions"), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	rawTags := strings.FieldsFunc(r.FormValue("tags"), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	created, err := s.store.Create(r.Context(), store.Plugin{
		Name:        r.FormValue("name"),
		Summary:     r.FormValue("summary"),
		Description: r.FormValue("description"),
		Author:      r.FormValue("author"),
		RepoURL:     r.FormValue("repo_url"),
		InstallCmd:  r.FormValue("install_cmd"),
		Category:    r.FormValue("category"),
		Extensions:  rawExts,
		Tags:        rawTags,
		Version:     r.FormValue("version"),
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrAlreadyExists) {
			status = http.StatusConflict
		}
		w.WriteHeader(status)
		s.renderPartial(w, "submit_feedback.html", map[string]any{"Error": err.Error()})
		return
	}
	// Tell HTMX to refresh the live plugin grid immediately.
	w.Header().Set("HX-Trigger", "pluginCreated")
	s.renderPartial(w, "submit_feedback.html", map[string]any{"Plugin": created})
}

func (s *Server) handlePluginDetail(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	p, err := s.store.Get(r.Context(), slug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to load plugin", http.StatusInternalServerError)
		return
	}
	s.renderPage(w, "plugin_detail.html", map[string]any{
		"Title":       p.Name + " — furl.sh plugins",
		"Description": p.Summary,
		"ActiveNav":   "plugins",
		"Plugin":      p,
		"Backend":     s.store.Backend(),
	})
}

func (s *Server) handleDocsIndex(w http.ResponseWriter, r *http.Request) {
	all := docs.All()
	s.renderDocsPage(w, all, all[0])
}

func (s *Server) handleDocsPage(w http.ResponseWriter, r *http.Request) {
	all := docs.All()
	page, ok := docs.Get(r.PathValue("slug"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.renderDocsPage(w, all, page)
}

func (s *Server) renderDocsPage(w http.ResponseWriter, all []docs.Page, current docs.Page) {
	s.renderPage(w, "docs.html", map[string]any{
		"Title":       current.Title + " — furl docs",
		"Description": current.Lead,
		"ActiveNav":   "docs",
		"Pages":       all,
		"Page":        current,
		"Backend":     s.store.Backend(),
	})
}

func (s *Server) handlePluginsJSON(w http.ResponseWriter, r *http.Request) {
	f := filterFromRequest(r)
	plugins, err := s.store.List(r.Context(), f)
	if err != nil {
		http.Error(w, `{"error":"failed to query plugins"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=30")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{
		"version": 1,
		"count":   len(plugins),
		"plugins": plugins,
	})
}

func (s *Server) handlePluginJSON(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.Get(r.Context(), r.PathValue("slug"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(p)
}

func (s *Server) handleInstallScript(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	fmt.Fprintf(w, `#!/usr/bin/env sh
set -eu

# furl installer — https://furl.sh
# Installs a single static, zero-CGo furl binary into ${FURL_INSTALL_DIR:-$HOME/.local/bin}.

REPO="lobsterco/furl"
VERSION="${FURL_VERSION:-%s}"
INSTALL_DIR="${FURL_INSTALL_DIR:-$HOME/.local/bin}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) echo "furl: unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

mkdir -p "$INSTALL_DIR"
ASSET="furl_${VERSION#v}_${OS}_${ARCH}.tar.gz"
URL="https://github.com/${REPO}/releases/download/${VERSION}/${ASSET}"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

if curl -fsSL "$URL" -o "$TMP/$ASSET" 2>/dev/null; then
  tar -xzf "$TMP/$ASSET" -C "$TMP"
  install -m 0755 "$TMP/furl" "$INSTALL_DIR/furl"
  echo "Installed furl ${VERSION} to ${INSTALL_DIR}/furl"
elif command -v go >/dev/null 2>&1; then
  echo "Release tarball not published yet for ${VERSION}; installing from source via go install..."
  GOBIN="$INSTALL_DIR" CGO_ENABLED=0 go install "github.com/${REPO}/cmd/furl@latest"
  echo "Installed furl to ${INSTALL_DIR}/furl"
else
  echo "furl: release binary unavailable at ${URL} and 'go' is not installed." >&2
  exit 1
fi

case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *) echo "Add ${INSTALL_DIR} to your PATH: export PATH=\"${INSTALL_DIR}:\$PATH\"" ;;
esac
`, s.version)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "backend": s.store.Backend(), "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "backend": s.store.Backend()})
}

func formatCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func categoryLabel(cat string) string {
	switch cat {
	case "ml":
		return "ML & Weights"
	case "data":
		return "Data & Tables"
	case "media":
		return "Media & Vision"
	case "code":
		return "Code"
	case "documents":
		return "Documents"
	default:
		return cat
	}
}
