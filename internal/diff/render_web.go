package diff

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

// RenderWeb writes a self-contained HTML report.
func RenderWeb(w io.Writer, report Report) error {
	raw, err := webFS.ReadFile("web/index.html")
	if err != nil {
		return err
	}
	tmpl, err := template.New("report").Parse(string(raw))
	if err != nil {
		return err
	}
	payload, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return tmpl.Execute(w, template.JS(payload))
}

// WebHandler builds the HTTP handler serving /, /api/diff, and /assets/<id>
// for generated diff images. Rewrites image paths in the served JSON to
// /assets/<id> so browsers never hit blocked file:// URLs.
func WebHandler(report Report) (http.Handler, error) {
	raw, err := webFS.ReadFile("web/index.html")
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New("report").Parse(string(raw))
	if err != nil {
		return nil, err
	}

	assets := map[string]string{}
	nextID := 0
	register := func(path string) string {
		if path == "" {
			return ""
		}
		clean := filepath.Clean(path)
		fi, err := os.Lstat(clean)
		if err != nil || !fi.Mode().IsRegular() {
			return ""
		}
		nextID++
		id := fmt.Sprintf("img-%d", nextID)
		assets[id] = clean
		return "/assets/" + id
	}

	served := report
	served.Files = make([]FileDiff, len(report.Files))
	for i, f := range report.Files {
		fc := f
		if len(f.Sections) > 0 {
			fc.Sections = make([]Section, len(f.Sections))
			for j, s := range f.Sections {
				sc := s
				if sc.Kind == KindImage || sc.Kind == KindAudio {
					sc.OldFile = register(sc.OldFile)
					sc.NewFile = register(sc.NewFile)
					sc.DiffFile = register(sc.DiffFile)
				}
				fc.Sections[j] = sc
			}
		}
		served.Files[i] = fc
	}

	payload, err := json.Marshal(served)
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/diff", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	})
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/assets/")
		if id == "" || strings.ContainsAny(id, `/\`) {
			http.NotFound(w, r)
			return
		}
		path, ok := assets[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if strings.EqualFold(filepath.Ext(path), ".svg") {
			w.Header().Set("Content-Type", "image/svg+xml")
		}
		http.ServeFile(w, r, path)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = tmpl.Execute(w, template.JS(payload))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLocalHostHeader(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

// isLocalHostHeader reports whether an HTTP Host header targets the local
// loopback viewer (localhost, 127.0.0.1, or [::1], optionally with a port).
func isLocalHostHeader(hostport string) bool {
	h := strings.TrimSpace(hostport)
	if h == "" {
		return false
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	switch strings.ToLower(h) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// ServeWeb starts a local viewer, opens it in the default browser, and blocks
// until the server stops.
func ServeWeb(report Report, port int) error {
	return ServeWebWithOptions(report, port, true)
}

// ServeWebWithOptions starts a local viewer and optionally opens the URL in
// the user's default browser.
func ServeWebWithOptions(report Report, port int, openBrowser bool) error {
	handler, err := WebHandler(report)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://%s", ln.Addr().String())
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	fmt.Printf("furl diff viewer: %s (Ctrl-C to stop)\n", url)
	if openBrowser {
		go launchBrowser(url)
	}
	return srv.Serve(ln)
}

func launchBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", url)
	default:
		return
	}
	_ = cmd.Start()
}
