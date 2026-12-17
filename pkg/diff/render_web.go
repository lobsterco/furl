package diff

import (
	"embed"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

// webInlineCSS styles intra-line word-diff marks in the self-contained viewer.
// The .code-box surface is dark in both themes, so highlights use dark
// backgrounds with sufficient contrast against the light add/del foregrounds.
const webInlineCSS = `
  :root { --diff-word-add-bg: #1F6F4A; --diff-word-del-bg: #7A2338; }
  [data-theme="dark"] { --diff-word-add-bg: #1F6F4A; --diff-word-del-bg: #7A2338; }
  mark.diff-word-add { background: var(--diff-word-add-bg); color: inherit; border-radius: 3px; padding: 0 1px; }
  mark.diff-word-del { background: var(--diff-word-del-bg); color: inherit; border-radius: 3px; padding: 0 1px; }
`

const (
	webMaxInlineUnequalPairBlock = 8
	webMaxInlineEqualPairBlock   = 256
)

type webTemplateData struct {
	Report template.JS
	Inline template.JS
}

func htmlEscape(s string) string { return html.EscapeString(s) }

// renderWebTextLines returns an HTML fragment for paired changed lines and an
// empty string for every line without intra-line highlighting.
func renderWebTextLines(lines []string) []string {
	out := make([]string, len(lines))
	for i := 0; i < len(lines); {
		if len(lines[i]) == 0 || lines[i][0] != '-' {
			i++
			continue
		}
		delStart := i
		for i < len(lines) && len(lines[i]) > 0 && lines[i][0] == '-' {
			i++
		}
		delEnd := i
		addStart := i
		for i < len(lines) && len(lines[i]) > 0 && lines[i][0] == '+' {
			i++
		}
		addEnd := i
		if addStart == addEnd {
			continue
		}
		delCount := delEnd - delStart
		addCount := addEnd - addStart
		pairCount := 0
		switch {
		case delCount == addCount && delCount <= webMaxInlineEqualPairBlock:
			pairCount = delCount
		case delCount != addCount && delCount <= webMaxInlineUnequalPairBlock && addCount <= webMaxInlineUnequalPairBlock:
			pairCount = min(delCount, addCount)
		}
		for k := 0; k < pairCount; k++ {
			oldBody := lines[delStart+k][1:]
			newBody := lines[addStart+k][1:]
			oldHTML, newHTML, ok := DiffInlineHTML(oldBody, newBody, "diff-word-del", "diff-word-add")
			if !ok {
				continue
			}
			out[delStart+k] = htmlEscape("-") + oldHTML
			out[addStart+k] = htmlEscape("+") + newHTML
		}
	}
	return out
}

// buildWebInlineHTML builds a stable "section:hunk:line:path" -> HTML map for
// paired intra-line-highlighted text lines in the report.
func buildWebInlineHTML(report Report) map[string]string {
	out := make(map[string]string)
	for _, f := range report.Files {
		for si, sec := range f.Sections {
			if sec.Kind != KindText {
				continue
			}
			for hi, h := range sec.Hunks {
				lineHTML := renderWebTextLines(h.Lines)
				for li, fragment := range lineHTML {
					if fragment != "" {
						out[fmt.Sprintf("%d:%d:%d:%s", si, hi, li, f.Path)] = fragment
					}
				}
			}
		}
	}
	return out
}

func jsTemplateLiteral(s string) string {
	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('`')
	for i, r := range runes {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '`':
			b.WriteString("\\`")
		case r == '$' && i+1 < len(runes) && runes[i+1] == '{':
			b.WriteString(`\$`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '<':
			b.WriteString(`\u003c`)
		case r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029':
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('`')
	return b.String()
}

// encodeInlineJS serializes the inline-HTML map as a JS object literal with
// template-literal values; jsTemplateLiteral escapes '<' so the payload cannot
// break out of its <script> element.
func encodeInlineJS(m map[string]string) template.JS {
	if len(m) == 0 {
		return template.JS("{}")
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.WriteString(jsTemplateLiteral(m[k]))
	}
	b.WriteByte('}')
	return template.JS(b.String())
}

func replaceWebMarker(raw, old, replacement string) (string, error) {
	if !strings.Contains(raw, old) {
		return "", fmt.Errorf("web template missing marker %q", old)
	}
	return strings.Replace(raw, old, replacement, 1), nil
}

func parseWebTemplate(raw string) (*template.Template, error) {
	var err error
	if raw, err = replaceWebMarker(raw, "</style>", webInlineCSS+"</style>"); err != nil {
		return nil, err
	}
	if raw, err = replaceWebMarker(raw, "const report = {{.}};", "const report = {{.Report}};\nconst INLINE_DIFF = {{.Inline}};"); err != nil {
		return nil, err
	}
	if raw, err = replaceWebMarker(raw,
		"    for (const s of f.sections || []) {\n      const sec = document.createElement('div');",
		"    for (let si = 0; si < (f.sections || []).length; si++) {\n      const s = f.sections[si];\n      const sec = document.createElement('div');",
	); err != nil {
		return nil, err
	}
	if raw, err = replaceWebMarker(raw,
		"        for (const h of s.hunks || []) {\n          const hh = document.createElement('div');",
		"        for (let hi = 0; hi < (s.hunks || []).length; hi++) {\n          const h = s.hunks[hi];\n          const hh = document.createElement('div');",
	); err != nil {
		return nil, err
	}
	if raw, err = replaceWebMarker(raw,
		"          for (const line of h.lines || []) {\n            const row = document.createElement('div');",
		"          for (let li = 0; li < (h.lines || []).length; li++) {\n            const line = h.lines[li];\n            const row = document.createElement('div');",
	); err != nil {
		return nil, err
	}
	if raw, err = replaceWebMarker(raw,
		"            const txt = document.createElement('span');\n            txt.textContent = line;",
		"            const txt = document.createElement('span');\n            const inlineKey = si + ':' + hi + ':' + li + ':' + f.path;\n            if (Object.prototype.hasOwnProperty.call(INLINE_DIFF, inlineKey)) {\n              txt.innerHTML = INLINE_DIFF[inlineKey];\n            } else {\n              txt.textContent = line;\n            }",
	); err != nil {
		return nil, err
	}
	return template.New("report").Parse(raw)
}

// RenderWeb writes a self-contained HTML report.
func RenderWeb(w io.Writer, report Report) error {
	raw, err := webFS.ReadFile("web/index.html")
	if err != nil {
		return err
	}
	tmpl, err := parseWebTemplate(string(raw))
	if err != nil {
		return err
	}
	payload, err := json.Marshal(report)
	if err != nil {
		return err
	}
	inlineJS := encodeInlineJS(buildWebInlineHTML(report))
	return tmpl.Execute(w, webTemplateData{Report: template.JS(payload), Inline: inlineJS})
}

// WebHandler builds the HTTP handler serving /, /api/diff, and /assets/<id>
// for generated diff images. Rewrites image paths in the served JSON to
// /assets/<id> so browsers never hit blocked file:// URLs.
func WebHandler(report Report) (http.Handler, error) {
	raw, err := webFS.ReadFile("web/index.html")
	if err != nil {
		return nil, err
	}
	tmpl, err := parseWebTemplate(string(raw))
	if err != nil {
		return nil, err
	}
	inlineJS := encodeInlineJS(buildWebInlineHTML(report))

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
		_ = tmpl.Execute(w, webTemplateData{Report: template.JS(payload), Inline: inlineJS})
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
