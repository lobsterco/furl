// Package server implements the furl.sh HTTP server, documentation pages,
// install script delivery, and health endpoint.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/lobsterco/furl/web/internal/docs"
	"github.com/lobsterco/furl/web/internal/store"
)

var semverTagRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$`)

// Server wires HTTP routes to embedded templates, static assets, and DB health.
type Server struct {
	store          store.PluginStore
	staticFS       fs.FS
	staticVersions map[string]string
	templates      map[string]*template.Template
	mux            *http.ServeMux
	version        string
}

// New constructs a Server from embedded template and static filesystems.
func New(st store.PluginStore, tmplFS embed.FS, staticFS fs.FS, latestRelease string) (*Server, error) {
	if latestRelease == "" {
		latestRelease = "v0.5.0"
	}
	if !semverTagRE.MatchString(latestRelease) {
		return nil, fmt.Errorf("server: invalid latestRelease %q (expected semver tag like v0.1.0)", latestRelease)
	}
	staticVersions := map[string]string{}
	if entries, err := fs.ReadDir(staticFS, "."); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			if data, rerr := fs.ReadFile(staticFS, ent.Name()); rerr == nil {
				sum := sha256.Sum256(data)
				staticVersions[ent.Name()] = hex.EncodeToString(sum[:6])
			}
		}
	}
	hubURL := strings.TrimRight(strings.TrimSpace(os.Getenv("FURL_HUB_URL")), "/")
	funcs := template.FuncMap{
		"year":   func() int { return time.Now().UTC().Year() },
		"hubURL": func() string { return hubURL },
		"staticURL": func(name string) string {
			clean := path.Base(strings.TrimSpace(name))
			if v, ok := staticVersions[clean]; ok && v != "" {
				return "/static/" + clean + "?v=" + v
			}
			return "/static/" + clean
		},
	}

	pageFiles := []string{"home.html", "docs.html"}
	pages := make(map[string]*template.Template, len(pageFiles))
	for _, pf := range pageFiles {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(
			tmplFS,
			"templates/layout.html",
			"templates/"+pf,
		)
		if err != nil {
			return nil, fmt.Errorf("server: parse template %s: %w", pf, err)
		}
		pages[pf] = t
	}

	s := &Server{
		store:          st,
		staticFS:       staticFS,
		staticVersions: staticVersions,
		templates:      pages,
		mux:            http.NewServeMux(),
		version:        latestRelease,
	}
	s.routes()
	return s, nil
}

// ServeHTTP satisfies http.Handler and applies baseline security headers.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /static/{file}", s.handleStaticAsset)
	s.mux.HandleFunc("GET /favicon.ico", s.serveStaticFile("favicon.ico", "image/x-icon"))
	s.mux.HandleFunc("GET /apple-touch-icon.png", s.serveStaticFile("apple-touch-icon.png", "image/png"))
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /docs", s.handleDocsIndex)
	s.mux.HandleFunc("GET /docs/{slug}", s.handleDocsPage)
	s.mux.HandleFunc("GET /install.sh", s.handleInstallScript)
	s.mux.HandleFunc("GET /health", s.handleHealthz)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
}

func (s *Server) handleStaticAsset(w http.ResponseWriter, r *http.Request) {
	name := path.Base(strings.TrimSpace(r.PathValue("file")))
	if name == "" || name == "." || name == "/" {
		http.NotFound(w, r)
		return
	}
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	s.serveStaticFile(name, ct)(w, r)
}

func (s *Server) serveStaticFile(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(s.staticFS, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		ver := s.staticVersions[name]
		if ver != "" {
			w.Header().Set("ETag", `"`+ver+`"`)
		}
		if ver != "" && r.URL.Query().Get("v") == ver {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	}
}

func (s *Server) renderPage(w http.ResponseWriter, name string, data any) {
	t, ok := s.templates[name]
	if !ok {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		log.Printf("server: render %s: %v", name, err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) handleHome(w http.ResponseWriter, _ *http.Request) {
	s.renderPage(w, "home.html", map[string]any{
		"Title":       "furl",
		"Description": "Bring your own blob storage (S3, Cloudflare R2, or GCS). Any file size works natively with FastCDC packs, sparse views, age/SSH encryption, and batteries-included semantic diffs.",
		"ActiveNav":   "home",
		"Version":     s.version,
	})
}

func (s *Server) handleDocsIndex(w http.ResponseWriter, _ *http.Request) {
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
		"Title":       current.Title + " · furl",
		"Description": current.Lead,
		"ActiveNav":   "docs",
		"Pages":       all,
		"Page":        current,
	})
}

func (s *Server) handleInstallScript(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	fmt.Fprintf(w, `#!/usr/bin/env sh
set -eu

# furl installer (https://furl.sh)
# Installs a single static, zero-CGo furl binary into ${FURL_INSTALL_DIR:-$HOME/.local/bin}.

REPO="lobsterco/furl"
PINNED_VERSION="${FURL_VERSION:-}"
VERSION="${PINNED_VERSION:-%s}"
INSTALL_DIR="${FURL_INSTALL_DIR:-$HOME/.local/bin}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
  linux|darwin) ;;
  *) echo "furl: unsupported operating system: $OS" >&2; exit 1 ;;
esac

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) echo "furl: unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

mkdir -p "$INSTALL_DIR"
ASSET="furl_${VERSION#v}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
URL="${BASE_URL}/${ASSET}"
SUMS_URL="${BASE_URL}/checksums.txt"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

verify_sha256() {
  expected="$(awk -v f="$ASSET" '$2 == f { print $1 }' "$TMP/checksums.txt")"
  if [ -z "$expected" ]; then
    echo "furl: checksum for ${ASSET} not found in checksums.txt" >&2
    return 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$TMP/$ASSET" | awk '{ print $1 }')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$TMP/$ASSET" | awk '{ print $1 }')"
  else
    echo "furl: neither sha256sum nor shasum found to verify release checksum" >&2
    return 1
  fi
  if [ "$actual" != "$expected" ]; then
    echo "furl: SHA-256 mismatch for ${ASSET} (expected ${expected}, got ${actual})" >&2
    return 1
  fi
}

if curl -fsSL "$URL" -o "$TMP/$ASSET" && curl -fsSL "$SUMS_URL" -o "$TMP/checksums.txt"; then
  verify_sha256
  tar -xzf "$TMP/$ASSET" -C "$TMP"
  install -m 0755 "$TMP/furl" "$INSTALL_DIR/furl"
  echo "Installed furl ${VERSION} to ${INSTALL_DIR}/furl"
elif [ -z "$PINNED_VERSION" ] && command -v go >/dev/null 2>&1; then
  echo "Release tarball unavailable for ${VERSION}; installing from source via go install..." >&2
  GOBIN="$INSTALL_DIR" CGO_ENABLED=0 go install "github.com/${REPO}/cmd/furl@latest"
  echo "Installed furl to ${INSTALL_DIR}/furl"
else
  echo "furl: failed to download release binary from ${URL}" >&2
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
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := s.store.Ping(ctx); err != nil {
		log.Printf("healthz: store ping failed (%s): %v", s.store.Backend(), err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "backend": s.store.Backend()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "backend": s.store.Backend()})
}

// DisplayURL formats a listen address (e.g. ":8080" or "127.0.0.1:8787") for logs.
func DisplayURL(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "http://localhost" + addr
	}
	return "http://" + addr
}
