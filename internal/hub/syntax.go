package hub

import (
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"strings"

	"github.com/lobsterco/furl/internal/hub/db"
)

// renderDiffQuote renders a PRComment's anchored code/row Quote as a compact
// colored diff table with red/green +/- styling and line/row numbers.
// When files (the current PR's rendered diff files) are provided, cross-side
// quotes that span both deleted '-' and added '+' lines resolve exact old/new
// line numbers from the matching diff hunk. All text is strictly HTML-escaped.
func renderDiffQuote(c db.PRComment, files []WebDiffFile) template.HTML {
	if c.Quote == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(c.Quote, "\r\n", "\n"), "\n")
	var out strings.Builder
	out.WriteString(`<div class="diff-quote-tbl-wrap"><table class="diff-code-tbl diff-quote-tbl"><tbody>`)

	if c.AnchorKind == "row" {
		rowNum := c.LineStart
		if rowNum <= 0 {
			rowNum = 1
		}
		for _, ln := range lines {
			cls := "diff-ctx"
			trim := strings.TrimSpace(ln)
			switch {
			case strings.HasPrefix(trim, "+ |") || strings.HasPrefix(trim, "add "):
				cls = "diff-add"
			case strings.HasPrefix(trim, "- |") || strings.HasPrefix(trim, "del "):
				cls = "diff-del"
			case strings.HasPrefix(trim, "~ |") || strings.HasPrefix(trim, "mod "):
				cls = "diff-quote-mod"
			}
			out.WriteString(`<tr class="` + cls + `">`)
			fmt.Fprintf(&out, `<td class="diff-ln">%d</td>`, rowNum)
			out.WriteString(`<td class="diff-code-cell">` + html.EscapeString(ln) + `</td></tr>`)
			rowNum++
		}
		out.WriteString(`</tbody></table></div>`)
		return template.HTML(out.String())
	}

	// If we have the diff hunks in memory, try exact contiguous text match first
	// so cross-side (- and +) quotes get accurate old AND new line numbers.
	if matched := matchQuoteLinesInFiles(c, files, lines); matched != nil {
		for _, ml := range matched {
			oldLabel := ""
			if ml.OldNum > 0 {
				oldLabel = fmt.Sprintf("%d", ml.OldNum)
			}
			newLabel := ""
			if ml.NewNum > 0 {
				newLabel = fmt.Sprintf("%d", ml.NewNum)
			}
			out.WriteString(`<tr class="` + ml.Class + `">`)
			out.WriteString(`<td class="diff-ln">` + oldLabel + `</td>`)
			out.WriteString(`<td class="diff-ln">` + newLabel + `</td>`)
			out.WriteString(`<td class="diff-code-cell">` + html.EscapeString(ml.Text) + `</td></tr>`)
		}
		out.WriteString(`</tbody></table></div>`)
		return template.HTML(out.String())
	}

	// Fallback: compute old/new gutter numbers from Side + LineStart + +/- line prefixes.
	baseSide, _, _ := strings.Cut(normalizeLineSide(c.Side), ":")
	hasAdd, hasDel := false, false
	for _, ln := range lines {
		if strings.HasPrefix(ln, "+") {
			hasAdd = true
		} else if strings.HasPrefix(ln, "-") {
			hasDel = true
		}
	}

	oldCur := 0
	newCur := 0
	switch {
	case baseSide == "old" && !hasAdd:
		oldCur = c.LineStart
	case baseSide == "new" && !hasDel:
		newCur = c.LineStart
	case baseSide == "new":
		newCur = c.LineStart
	default:
		oldCur = c.LineStart
	}

	for _, ln := range lines {
		cls := "diff-ctx"
		oldLabel := ""
		newLabel := ""
		switch {
		case strings.HasPrefix(ln, "+"):
			cls = "diff-add"
			if newCur > 0 {
				newLabel = fmt.Sprintf("%d", newCur)
				newCur++
			}
		case strings.HasPrefix(ln, "-"):
			cls = "diff-del"
			if oldCur > 0 {
				oldLabel = fmt.Sprintf("%d", oldCur)
				oldCur++
			}
		default:
			if oldCur > 0 {
				oldLabel = fmt.Sprintf("%d", oldCur)
				oldCur++
			}
			if newCur > 0 {
				newLabel = fmt.Sprintf("%d", newCur)
				newCur++
			}
		}
		out.WriteString(`<tr class="` + cls + `">`)
		out.WriteString(`<td class="diff-ln">` + oldLabel + `</td>`)
		out.WriteString(`<td class="diff-ln">` + newLabel + `</td>`)
		out.WriteString(`<td class="diff-code-cell">` + html.EscapeString(ln) + `</td></tr>`)
	}
	out.WriteString(`</tbody></table></div>`)
	return template.HTML(out.String())
}

// matchQuoteLinesInFiles finds the exact contiguous WebDiffLine slice matching
// a comment's quoted lines within the same file (and cell section if scoped).
func matchQuoteLinesInFiles(c db.PRComment, files []WebDiffFile, quoteLines []string) []WebDiffLine {
	if len(files) == 0 || len(quoteLines) == 0 || c.FilePath == "" {
		return nil
	}
	baseSide, secKey, _ := strings.Cut(normalizeLineSide(c.Side), ":")
	for _, f := range files {
		if f.Path != c.FilePath {
			continue
		}
		var hunkGroups [][]WebDiffHunk
		for _, sec := range f.Sections {
			if sec.Kind != "text" || len(sec.TextHunks) == 0 {
				continue
			}
			if secKey != "" && sec.SecKey != secKey {
				continue
			}
			hunkGroups = append(hunkGroups, sec.TextHunks)
		}
		if len(f.RawTextHunks) > 0 && secKey == "" {
			hunkGroups = append(hunkGroups, f.RawTextHunks)
		}
		for _, hunks := range hunkGroups {
			for _, h := range hunks {
				if len(h.Lines) < len(quoteLines) {
					continue
				}
				for start := 0; start <= len(h.Lines)-len(quoteLines); start++ {
					match := true
					for j, ql := range quoteLines {
						ht := h.Lines[start+j].Text
						if ht != ql && !(j == 0 && strings.TrimLeft(ht, " \t") == ql) {
							match = false
							break
						}
					}
					if !match {
						continue
					}
					slice := h.Lines[start : start+len(quoteLines)]
					// Confirm anchor line matches when LineStart is set (avoids ambiguous duplicate lines).
					if c.LineStart > 0 {
						anchorOK := false
						for _, sl := range slice {
							if (baseSide == "old" && sl.OldNum == c.LineStart) || (baseSide == "new" && sl.NewNum == c.LineStart) {
								anchorOK = true
								break
							}
						}
						if !anchorOK {
							continue
						}
					}
					return slice
				}
			}
		}
	}
	return nil
}

// normalizeCodeLang maps common fence aliases to a canonical language key.
func normalizeCodeLang(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexAny(s, " \t{"); idx >= 0 {
		s = s[:idx]
	}
	switch s {
	case "py", "python", "python3":
		return "python"
	case "go", "golang":
		return "go"
	case "js", "javascript", "mjs", "cjs", "jsx":
		return "javascript"
	case "ts", "typescript", "tsx":
		return "typescript"
	case "rs", "rust":
		return "rust"
	case "json", "jsonc", "jsonl":
		return "json"
	case "sql", "postgres", "postgresql", "sqlite", "duckdb":
		return "sql"
	case "sh", "bash", "zsh", "shell", "console":
		return "bash"
	case "yml", "yaml":
		return "yaml"
	case "toml":
		return "toml"
	case "diff", "patch":
		return "diff"
	case "html", "xml", "svg":
		return "xml"
	case "css", "scss":
		return "css"
	case "c", "h", "cpp", "cc", "cxx", "hpp", "java", "kt":
		return "clike"
	case "txt", "text", "plain", "plaintext":
		return "text"
	default:
		return ""
	}
}

// detectCodeLang heuristically identifies the language of an untagged code block.
func detectCodeLang(code string) string {
	trim := strings.TrimSpace(code)
	if trim == "" {
		return "text"
	}
	lines := strings.Split(trim, "\n")

	// 1. Unified diff check
	diffHits := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "@@ ") || strings.HasPrefix(l, "+++ ") || strings.HasPrefix(l, "--- ") {
			return "diff"
		}
		if strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-") {
			diffHits++
		}
	}
	if len(lines) >= 2 && diffHits >= 2 && diffHits*2 >= len(lines) {
		return "diff"
	}

	// 2. JSON object/array check
	if (strings.HasPrefix(trim, "{") && strings.HasSuffix(trim, "}")) || (strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]")) {
		if json.Valid([]byte(trim)) {
			return "json"
		}
	}

	// 3. XML / SVG / HTML check
	if strings.HasPrefix(trim, "<") && (strings.Contains(trim, "</") || strings.Contains(trim, "/>")) {
		return "xml"
	}

	// 4. Shell / CLI check
	if strings.HasPrefix(trim, "#!/") {
		if strings.Contains(lines[0], "python") {
			return "python"
		}
		return "bash"
	}
	if strings.HasPrefix(trim, "$ ") || strings.HasPrefix(trim, "furl ") || strings.HasPrefix(trim, "curl ") || strings.HasPrefix(trim, "git ") {
		return "bash"
	}

	// 5. Language keyword scoring
	lower := strings.ToLower(trim)
	if strings.Contains(trim, "package ") && (strings.Contains(trim, "func ") || strings.Contains(trim, "import (")) {
		return "go"
	}
	if strings.Contains(trim, "func ") && (strings.Contains(trim, ":=") || strings.Contains(trim, "fmt.") || strings.Contains(trim, "err != nil")) {
		return "go"
	}
	if strings.Contains(trim, "fn ") && (strings.Contains(trim, "let mut ") || strings.Contains(trim, "-> ") || strings.Contains(trim, "impl ")) {
		return "rust"
	}
	if strings.Contains(trim, "def ") && (strings.Contains(trim, ":\n") || strings.Contains(trim, "return ") || strings.Contains(trim, "import ")) {
		return "python"
	}
	if strings.Contains(trim, "import ") && (strings.Contains(trim, "print(") || strings.Contains(trim, "torch") || strings.Contains(trim, "numpy")) {
		return "python"
	}
	if (strings.Contains(lower, "select ") && strings.Contains(lower, " from ")) || strings.Contains(lower, "create table ") {
		return "sql"
	}
	if strings.Contains(trim, "const ") || strings.Contains(trim, "function ") || strings.Contains(trim, "=>") || strings.Contains(trim, "console.log") {
		if strings.Contains(trim, "interface ") || strings.Contains(trim, ": string") || strings.Contains(trim, ": number") {
			return "typescript"
		}
		return "javascript"
	}
	if strings.HasPrefix(trim, "[") && strings.Contains(trim, "]\n") && strings.Contains(trim, " = ") {
		return "toml"
	}
	yamlHits := 0
	for _, l := range lines {
		lt := strings.TrimSpace(l)
		if idx := strings.IndexByte(lt, ':'); idx > 0 && idx < 40 && !strings.ContainsAny(lt[:idx], " \t\"'(){}") {
			yamlHits++
		}
	}
	if len(lines) >= 2 && yamlHits >= 2 && yamlHits*2 >= len(lines) {
		return "yaml"
	}
	return "text"
}

// highlightCodeHTML returns safe, span-tokenized HTML and the resolved language
// label for a Markdown fenced code block. Every byte of user input is escaped.
func highlightCodeHTML(code, rawLang string) (highlighted string, resolvedLang string) {
	lang := normalizeCodeLang(rawLang)
	if lang == "" {
		if strings.TrimSpace(rawLang) != "" {
			// Unknown explicit tag: keep the sanitized label, no token guessing.
			return html.EscapeString(code), sanitizeLangLabel(rawLang)
		}
		lang = detectCodeLang(code)
	}
	switch lang {
	case "diff":
		return highlightDiffCode(code), "diff"
	case "json":
		return highlightJSONCode(code), "json"
	case "xml":
		return highlightXMLCode(code), "xml"
	case "yaml", "toml":
		return highlightConfigCode(code, lang), lang
	case "text":
		return html.EscapeString(code), ""
	default:
		return highlightGenericCode(code, lang), lang
	}
}

func sanitizeLangLabel(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '+' || r == '#' {
			b.WriteRune(r)
			if b.Len() >= 20 {
				break
			}
		} else {
			break
		}
	}
	return b.String()
}

func highlightDiffCode(code string) string {
	lines := strings.Split(code, "\n")
	var out strings.Builder
	for i, l := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		esc := html.EscapeString(l)
		switch {
		case strings.HasPrefix(l, "@@ "):
			out.WriteString(`<span class="hl-hunk">` + esc + `</span>`)
		case strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++"):
			out.WriteString(`<span class="hl-add">` + esc + `</span>`)
		case strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---"):
			out.WriteString(`<span class="hl-del">` + esc + `</span>`)
		default:
			out.WriteString(esc)
		}
	}
	return out.String()
}

func highlightJSONCode(code string) string {
	var out strings.Builder
	n := len(code)
	i := 0
	for i < n {
		c := code[i]
		if c == '"' {
			j := i + 1
			for j < n {
				if code[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if code[j] == '"' {
					j++
					break
				}
				j++
			}
			// Look ahead past whitespace to distinguish object keys ("key":) from string values.
			k := j
			for k < n && (code[k] == ' ' || code[k] == '\t') {
				k++
			}
			cls := "hl-str"
			if k < n && code[k] == ':' {
				cls = "hl-key"
			}
			out.WriteString(`<span class="` + cls + `">` + html.EscapeString(code[i:j]) + `</span>`)
			i = j
			continue
		}
		if (c >= '0' && c <= '9') || (c == '-' && i+1 < n && code[i+1] >= '0' && code[i+1] <= '9') {
			j := i + 1
			for j < n && ((code[j] >= '0' && code[j] <= '9') || code[j] == '.' || code[j] == 'e' || code[j] == 'E' || code[j] == '+' || code[j] == '-') {
				j++
			}
			out.WriteString(`<span class="hl-num">` + html.EscapeString(code[i:j]) + `</span>`)
			i = j
			continue
		}
		if strings.HasPrefix(code[i:], "true") || strings.HasPrefix(code[i:], "false") || strings.HasPrefix(code[i:], "null") {
			w := 4
			if strings.HasPrefix(code[i:], "false") {
				w = 5
			}
			out.WriteString(`<span class="hl-kw">` + code[i:i+w] + `</span>`)
			i += w
			continue
		}
		out.WriteString(html.EscapeString(code[i : i+1]))
		i++
	}
	return out.String()
}

func highlightXMLCode(code string) string {
	var out strings.Builder
	n := len(code)
	i := 0
	for i < n {
		if strings.HasPrefix(code[i:], "<!--") {
			end := strings.Index(code[i:], "-->")
			j := n
			if end >= 0 {
				j = i + end + 3
			}
			out.WriteString(`<span class="hl-cmt">` + html.EscapeString(code[i:j]) + `</span>`)
			i = j
			continue
		}
		if code[i] == '<' {
			j := strings.IndexByte(code[i:], '>')
			if j < 0 {
				out.WriteString(html.EscapeString(code[i:]))
				break
			}
			tag := code[i : i+j+1]
			out.WriteString(highlightXMLTag(tag))
			i += j + 1
			continue
		}
		out.WriteString(html.EscapeString(code[i : i+1]))
		i++
	}
	return out.String()
}

func highlightXMLTag(tag string) string {
	var out strings.Builder
	n := len(tag)
	i := 0
	for i < n {
		c := tag[i]
		if i == 0 && c == '<' {
			out.WriteString("&lt;")
			i++
			if i < n && (tag[i] == '/' || tag[i] == '!' || tag[i] == '?') {
				out.WriteString(html.EscapeString(tag[i : i+1]))
				i++
			}
			j := i
			for j < n && tag[j] != ' ' && tag[j] != '\t' && tag[j] != '\n' && tag[j] != '\r' && tag[j] != '>' && tag[j] != '/' {
				j++
			}
			if j > i {
				out.WriteString(`<span class="hl-kw">` + html.EscapeString(tag[i:j]) + `</span>`)
				i = j
			}
			continue
		}
		if c == '"' || c == '\'' {
			q := c
			j := i + 1
			for j < n && tag[j] != q {
				j++
			}
			if j < n {
				j++
			}
			out.WriteString(`<span class="hl-str">` + html.EscapeString(tag[i:j]) + `</span>`)
			i = j
			continue
		}
		if isIdentStart(c) {
			j := i + 1
			for j < n && (isIdentPart(tag[j]) || tag[j] == '-' || tag[j] == ':') {
				j++
			}
			out.WriteString(`<span class="hl-key">` + html.EscapeString(tag[i:j]) + `</span>`)
			i = j
			continue
		}
		out.WriteString(html.EscapeString(tag[i : i+1]))
		i++
	}
	return out.String()
}

func highlightConfigCode(code, lang string) string {
	lines := strings.Split(code, "\n")
	var out strings.Builder
	for idx, l := range lines {
		if idx > 0 {
			out.WriteByte('\n')
		}
		trim := strings.TrimSpace(l)
		if strings.HasPrefix(trim, "#") {
			out.WriteString(`<span class="hl-cmt">` + html.EscapeString(l) + `</span>`)
			continue
		}
		if lang == "toml" && strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]") {
			out.WriteString(`<span class="hl-kw">` + html.EscapeString(l) + `</span>`)
			continue
		}
		sep := byte(':')
		if lang == "toml" {
			sep = '='
		}
		if pos := strings.IndexByte(l, sep); pos > 0 {
			out.WriteString(`<span class="hl-key">` + html.EscapeString(l[:pos]) + `</span>`)
			out.WriteString(html.EscapeString(l[pos : pos+1]))
			out.WriteString(highlightGenericCode(l[pos+1:], lang))
			continue
		}
		out.WriteString(highlightGenericCode(l, lang))
	}
	return out.String()
}

var langKeywords = map[string]map[string]bool{
	"python":     setOf("and", "as", "assert", "async", "await", "break", "class", "continue", "def", "del", "elif", "else", "except", "False", "finally", "for", "from", "global", "if", "import", "in", "is", "lambda", "None", "nonlocal", "not", "or", "pass", "raise", "return", "True", "try", "while", "with", "yield"),
	"go":         setOf("break", "case", "chan", "const", "continue", "default", "defer", "else", "fallthrough", "for", "func", "go", "goto", "if", "import", "interface", "map", "package", "range", "return", "select", "struct", "switch", "type", "var", "true", "false", "nil", "iota", "error", "string", "int", "int64", "bool", "byte", "any"),
	"javascript": setOf("async", "await", "break", "case", "catch", "class", "const", "continue", "default", "delete", "do", "else", "export", "extends", "false", "finally", "for", "from", "function", "if", "import", "in", "instanceof", "let", "new", "null", "of", "return", "static", "super", "switch", "this", "throw", "true", "try", "typeof", "undefined", "var", "void", "while", "yield"),
	"typescript": setOf("any", "as", "async", "await", "boolean", "break", "case", "catch", "class", "const", "continue", "default", "delete", "do", "else", "enum", "export", "extends", "false", "finally", "for", "from", "function", "if", "implements", "import", "in", "instanceof", "interface", "let", "never", "new", "null", "number", "of", "private", "protected", "public", "readonly", "return", "static", "string", "super", "switch", "this", "throw", "true", "try", "type", "typeof", "undefined", "unknown", "var", "void", "while"),
	"rust":       setOf("as", "async", "await", "break", "const", "continue", "crate", "dyn", "else", "enum", "extern", "false", "fn", "for", "if", "impl", "in", "let", "loop", "match", "mod", "move", "mut", "pub", "ref", "return", "self", "Self", "static", "struct", "super", "trait", "true", "type", "unsafe", "use", "where", "while", "Option", "Result", "Some", "None", "Ok", "Err"),
	"sql":        setOf("select", "from", "where", "join", "left", "right", "inner", "outer", "on", "group", "by", "order", "limit", "offset", "insert", "into", "values", "update", "set", "delete", "create", "table", "index", "alter", "drop", "as", "and", "or", "not", "null", "is", "in", "distinct", "having", "union", "all", "case", "when", "then", "else", "end", "count", "sum", "avg", "min", "max", "describe", "summarize", "true", "false"),
	"bash":       setOf("if", "then", "else", "elif", "fi", "for", "in", "do", "done", "while", "case", "esac", "function", "export", "local", "return", "exit", "set", "echo", "cd", "furl", "git", "curl", "true", "false"),
	"clike":      setOf("auto", "bool", "break", "case", "catch", "char", "class", "const", "continue", "default", "do", "double", "else", "enum", "extern", "false", "float", "for", "if", "inline", "int", "long", "namespace", "new", "null", "nullptr", "private", "protected", "public", "return", "short", "signed", "sizeof", "static", "struct", "switch", "template", "this", "throw", "true", "try", "typedef", "typename", "unsigned", "using", "virtual", "void", "volatile", "while"),
	"css":        setOf("display", "position", "color", "background", "border", "padding", "margin", "font", "width", "height", "flex", "grid", "important", "none", "auto", "solid", "var"),
	"yaml":       setOf("true", "false", "null", "yes", "no"),
	"toml":       setOf("true", "false"),
}

func setOf(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

func highlightGenericCode(code, lang string) string {
	kws := langKeywords[lang]
	hashComment := lang == "python" || lang == "bash" || lang == "yaml" || lang == "toml"
	dashComment := lang == "sql"
	slashComment := !hashComment && !dashComment

	var out strings.Builder
	n := len(code)
	i := 0
	for i < n {
		c := code[i]
		// Line comments
		if (hashComment && c == '#') ||
			(dashComment && c == '-' && i+1 < n && code[i+1] == '-') ||
			(slashComment && c == '/' && i+1 < n && code[i+1] == '/') {
			j := strings.IndexByte(code[i:], '\n')
			if j < 0 {
				j = n
			} else {
				j = i + j
			}
			out.WriteString(`<span class="hl-cmt">` + html.EscapeString(code[i:j]) + `</span>`)
			i = j
			continue
		}
		// Block comments /* ... */
		if slashComment && c == '/' && i+1 < n && code[i+1] == '*' {
			end := strings.Index(code[i+2:], "*/")
			j := n
			if end >= 0 {
				j = i + 2 + end + 2
			}
			out.WriteString(`<span class="hl-cmt">` + html.EscapeString(code[i:j]) + `</span>`)
			i = j
			continue
		}
		// Strings ('...', "...", `...`)
		if c == '"' || c == '\'' || (c == '`' && (lang == "go" || lang == "javascript" || lang == "typescript" || lang == "bash")) {
			q := c
			j := i + 1
			for j < n {
				if code[j] == '\\' && q != '`' && j+1 < n {
					j += 2
					continue
				}
				if code[j] == q {
					j++
					break
				}
				if code[j] == '\n' && q != '`' {
					break
				}
				j++
			}
			out.WriteString(`<span class="hl-str">` + html.EscapeString(code[i:j]) + `</span>`)
			i = j
			continue
		}
		// Numbers (including hex and scientific notation like 3e-4 / 1.5e+10)
		if c >= '0' && c <= '9' {
			j := i + 1
			for j < n {
				ch := code[j]
				if (ch >= '0' && ch <= '9') || ch == '.' || ch == '_' || ch == 'x' || ch == 'X' || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F') {
					j++
					continue
				}
				if (ch == '+' || ch == '-') && j > i && (code[j-1] == 'e' || code[j-1] == 'E') && j+1 < n && code[j+1] >= '0' && code[j+1] <= '9' {
					j++
					continue
				}
				break
			}
			out.WriteString(`<span class="hl-num">` + html.EscapeString(code[i:j]) + `</span>`)
			i = j
			continue
		}
		// Identifiers / keywords
		if isIdentStart(c) {
			j := i + 1
			for j < n && isIdentPart(code[j]) {
				j++
			}
			word := code[i:j]
			lookup := word
			if lang == "sql" {
				lookup = strings.ToLower(word)
			}
			if kws != nil && kws[lookup] {
				out.WriteString(`<span class="hl-kw">` + html.EscapeString(word) + `</span>`)
			} else {
				out.WriteString(html.EscapeString(word))
			}
			i = j
			continue
		}
		out.WriteString(html.EscapeString(code[i : i+1]))
		i++
	}
	return out.String()
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}
