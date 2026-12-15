package hub

import (
	"html"
	"html/template"
	"regexp"
	"strings"
)

var (
	mdHeadingRE    = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*$`)
	mdHRRE         = regexp.MustCompile(`^(\*{3,}|-{3,}|_{3,})\s*$`)
	mdULRE         = regexp.MustCompile(`^\s*[-*+]\s+(.*)$`)
	mdOLRE         = regexp.MustCompile(`^\s*\d+\.\s+(.*)$`)
	mdTableSepRE   = regexp.MustCompile(`^\s*\|?(\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?\s*$`)
	mdInlineCodeRE = regexp.MustCompile("`([^`\n]+)`")
	mdLinkRE       = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	mdBoldRE       = regexp.MustCompile(`\*\*([^\*\n]+)\*\*|__([^_\n]+)__`)
	mdStrikeRE     = regexp.MustCompile(`~~([^~\n]+)~~`)
	mdItalicRE     = regexp.MustCompile(`\*([^\*\n]+)\*`)
)

// renderMarkdownHTML renders a safe subset of GitHub-flavored Markdown with
// @mention badge highlighting. Raw HTML is always escaped and link schemes are
// strictly allowlisted so untrusted PR descriptions and comments cannot XSS.
func renderMarkdownHTML(src string) template.HTML {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")
	lines := strings.Split(src, "\n")

	var out strings.Builder
	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			i++
			continue
		}

		// Fenced code block: ```lang
		if strings.HasPrefix(trimmed, "```") {
			rawLang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
			i++
			var codeLines []string
			for i < len(lines) {
				if strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
					i++
					break
				}
				codeLines = append(codeLines, lines[i])
				i++
			}
			hlHTML, resolvedLang := highlightCodeHTML(strings.Join(codeLines, "\n"), rawLang)
			out.WriteString(`<div class="md-code-wrap">`)
			if resolvedLang != "" {
				out.WriteString(`<span class="md-code-lang">` + html.EscapeString(resolvedLang) + `</span>`)
			}
			out.WriteString(`<pre class="md-code"><code>` + hlHTML + "</code></pre></div>\n")
			continue
		}

		// Horizontal rule
		if mdHRRE.MatchString(trimmed) {
			out.WriteString("<hr />\n")
			i++
			continue
		}

		// Heading (# .. ######)
		if m := mdHeadingRE.FindStringSubmatch(trimmed); m != nil {
			level := len(m[1])
			tag := headingTag(level)
			out.WriteString("<" + tag + ">")
			out.WriteString(renderInlineMarkdown(m[2]))
			out.WriteString("</" + tag + ">\n")
			i++
			continue
		}

		// Blockquote (> ...)
		if strings.HasPrefix(trimmed, ">") {
			var qLines []string
			for i < len(lines) {
				t := strings.TrimSpace(lines[i])
				if !strings.HasPrefix(t, ">") {
					break
				}
				qLines = append(qLines, strings.TrimSpace(strings.TrimPrefix(t, ">")))
				i++
			}
			out.WriteString("<blockquote>")
			out.WriteString(renderInlineLines(qLines))
			out.WriteString("</blockquote>\n")
			continue
		}

		// Pipe table (header + separator + body rows)
		if strings.Contains(line, "|") && i+1 < len(lines) && mdTableSepRE.MatchString(lines[i+1]) {
			headers := splitTableRow(line)
			i += 2
			out.WriteString(`<div class="md-table-wrap"><table class="tbl"><thead><tr>`)
			for _, h := range headers {
				out.WriteString("<th>")
				out.WriteString(renderInlineMarkdown(h))
				out.WriteString("</th>")
			}
			out.WriteString("</tr></thead><tbody>")
			for i < len(lines) && strings.Contains(lines[i], "|") && strings.TrimSpace(lines[i]) != "" {
				cells := splitTableRow(lines[i])
				out.WriteString("<tr>")
				for c := 0; c < len(headers); c++ {
					val := ""
					if c < len(cells) {
						val = cells[c]
					}
					out.WriteString("<td>")
					out.WriteString(renderInlineMarkdown(val))
					out.WriteString("</td>")
				}
				out.WriteString("</tr>")
				i++
			}
			out.WriteString("</tbody></table></div>\n")
			continue
		}

		// Unordered list (including task checkboxes - [ ] / - [x])
		if mdULRE.MatchString(line) {
			out.WriteString("<ul>")
			for i < len(lines) {
				m := mdULRE.FindStringSubmatch(lines[i])
				if m == nil {
					break
				}
				item := m[1]
				switch {
				case strings.HasPrefix(item, "[ ] "):
					out.WriteString(`<li class="md-task"><input type="checkbox" disabled /><span>`)
					out.WriteString(renderInlineMarkdown(strings.TrimPrefix(item, "[ ] ")))
					out.WriteString("</span></li>")
				case strings.HasPrefix(item, "[x] ") || strings.HasPrefix(item, "[X] "):
					out.WriteString(`<li class="md-task"><input type="checkbox" checked disabled /><span>`)
					out.WriteString(renderInlineMarkdown(item[4:]))
					out.WriteString("</span></li>")
				default:
					out.WriteString("<li>")
					out.WriteString(renderInlineMarkdown(item))
					out.WriteString("</li>")
				}
				i++
			}
			out.WriteString("</ul>\n")
			continue
		}

		// Ordered list
		if mdOLRE.MatchString(line) {
			out.WriteString("<ol>")
			for i < len(lines) {
				m := mdOLRE.FindStringSubmatch(lines[i])
				if m == nil {
					break
				}
				out.WriteString("<li>")
				out.WriteString(renderInlineMarkdown(m[1]))
				out.WriteString("</li>")
				i++
			}
			out.WriteString("</ol>\n")
			continue
		}

		// Paragraph: accumulate until blank line or next block construct.
		var pLines []string
		for i < len(lines) {
			cur := lines[i]
			ct := strings.TrimSpace(cur)
			if ct == "" || strings.HasPrefix(ct, "```") || strings.HasPrefix(ct, ">") ||
				mdHRRE.MatchString(ct) || mdHeadingRE.MatchString(ct) ||
				mdULRE.MatchString(cur) || mdOLRE.MatchString(cur) ||
				(strings.Contains(cur, "|") && i+1 < len(lines) && mdTableSepRE.MatchString(lines[i+1])) {
				break
			}
			pLines = append(pLines, cur)
			i++
		}
		out.WriteString("<p>")
		out.WriteString(renderInlineLines(pLines))
		out.WriteString("</p>\n")
	}

	return template.HTML(out.String())
}

func headingTag(level int) string {
	switch level {
	case 1:
		return "h1"
	case 2:
		return "h2"
	case 3:
		return "h3"
	case 4:
		return "h4"
	case 5:
		return "h5"
	default:
		return "h6"
	}
}

func splitTableRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	parts := strings.Split(s, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func renderInlineLines(lines []string) string {
	parts := make([]string, len(lines))
	for i, l := range lines {
		parts[i] = renderInlineMarkdown(l)
	}
	return strings.Join(parts, "<br />\n")
}

// renderInlineMarkdown escapes raw HTML first, protects inline code spans with
// placeholders, then applies safe links, bold, italic, strikethrough, and @mentions.
func renderInlineMarkdown(raw string) string {
	// Strip NUL bytes so user input can never forge internal placeholder tokens.
	raw = strings.ReplaceAll(raw, "\x00", "")
	var placeholders []string
	stash := func(rendered string) string {
		// Use NUL-delimited sentinel which cannot appear in HTML-escaped user input.
		idx := len(placeholders)
		placeholders = append(placeholders, rendered)
		return "\x00PH" + itoaSimple(idx) + "\x00"
	}

	// 1. Extract inline `code` spans before HTML escaping / formatting so code
	//    content stays literal and never triggers bold/italic/links/@mentions.
	s := mdInlineCodeRE.ReplaceAllStringFunc(raw, func(match string) string {
		inner := match[1 : len(match)-1]
		return stash("<code>" + html.EscapeString(inner) + "</code>")
	})

	// 2. Extract safe [label](url) links before escaping so URLs aren't mangled
	//    by formatting regexes; validate scheme strictly (and forbid stashed
	//    placeholder tokens inside URLs).
	s = mdLinkRE.ReplaceAllStringFunc(s, func(match string) string {
		m := mdLinkRE.FindStringSubmatch(match)
		if len(m) != 3 {
			return match
		}
		label, rawURL := m[1], strings.TrimSpace(m[2])
		if strings.ContainsRune(rawURL, '\x00') || !isSafeMarkdownURL(rawURL) {
			return label
		}
		return stash(`<a href="` + html.EscapeString(rawURL) + `" rel="noopener noreferrer">` + html.EscapeString(label) + `</a>`)
	})

	// 3. Escape all remaining text (neutralizes any raw HTML/XSS!).
	s = html.EscapeString(s)

	// 4. Bold, strikethrough, italic, and @mentions.
	s = mdBoldRE.ReplaceAllStringFunc(s, func(match string) string {
		m := mdBoldRE.FindStringSubmatch(match)
		if m[1] != "" {
			return "<strong>" + m[1] + "</strong>"
		}
		return "<strong>" + m[2] + "</strong>"
	})
	s = mdStrikeRE.ReplaceAllString(s, "<del>$1</del>")
	s = mdItalicRE.ReplaceAllString(s, "<em>$1</em>")
	s = mentionTokenRE.ReplaceAllString(s, `${1}<span class="mention">@${2}</span>`)

	// 5. Restore stashed placeholders in reverse order so inline code nested
	//    inside link labels (e.g. [`code`](https://furl.sh)) expands cleanly.
	for i := len(placeholders) - 1; i >= 0; i-- {
		s = strings.ReplaceAll(s, "\x00PH"+itoaSimple(i)+"\x00", placeholders[i])
	}
	return s
}

func isSafeMarkdownURL(u string) bool {
	lower := strings.ToLower(strings.TrimSpace(u))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "/") ||
		strings.HasPrefix(lower, "#") {
		return !strings.HasPrefix(lower, "//")
	}
	return false
}

func itoaSimple(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
