package hub

import (
	"html/template"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/hub/db"
)

func TestInlineAnnotateOneToOne(t *testing.T) {
	lines := []WebDiffLine{
		{Class: "diff-ctx", Text: " context"},
		{Class: "diff-del", Text: "-value := compute(10)", AnchorKey: "line:old:1"},
		{Class: "diff-add", Text: "+value := compute(20)", AnchorKey: "line:new:1"},
		{Class: "diff-ctx", Text: " tail"},
	}
	annotateWebDiffLinesInline(lines)
	if lines[1].Text != "-value := compute(10)" || lines[2].Text != "+value := compute(20)" {
		t.Fatalf("plain Text mutated: %q / %q", lines[1].Text, lines[2].Text)
	}
	if !strings.Contains(string(lines[1].HTML), `<mark class="diff-word-del">10</mark>`) {
		t.Fatalf("del HTML missing mark: %q", lines[1].HTML)
	}
	if !strings.Contains(string(lines[2].HTML), `<mark class="diff-word-add">20</mark>`) {
		t.Fatalf("add HTML missing mark: %q", lines[2].HTML)
	}
	if !strings.HasPrefix(string(lines[1].HTML), "-") || !strings.HasPrefix(string(lines[2].HTML), "+") {
		t.Fatalf("prefixes not preserved: %q / %q", lines[1].HTML, lines[2].HTML)
	}
	if lines[0].HTML != "" || lines[3].HTML != "" {
		t.Fatalf("context lines should not be annotated: %q %q", lines[0].HTML, lines[3].HTML)
	}
}

func TestInlineAnnotateTwoToTwo(t *testing.T) {
	lines := []WebDiffLine{
		{Class: "diff-del", Text: "-alpha = 1"},
		{Class: "diff-del", Text: "-beta = 2"},
		{Class: "diff-add", Text: "+alpha = 10"},
		{Class: "diff-add", Text: "+beta = 20"},
	}
	annotateWebDiffLinesInline(lines)
	wantDel := []string{`<mark class="diff-word-del">1</mark>`, `<mark class="diff-word-del">2</mark>`}
	wantAdd := []string{`<mark class="diff-word-add">10</mark>`, `<mark class="diff-word-add">20</mark>`}
	for i := 0; i < 2; i++ {
		if !strings.Contains(string(lines[i].HTML), wantDel[i]) {
			t.Fatalf("del line %d HTML = %q, want %q", i, lines[i].HTML, wantDel[i])
		}
		if !strings.Contains(string(lines[i+2].HTML), wantAdd[i]) {
			t.Fatalf("add line %d HTML = %q, want %q", i, lines[i+2].HTML, wantAdd[i])
		}
	}
}

func TestInlineAnnotateUnequalAndLargeBlocks(t *testing.T) {
	// 2 dels, 1 add (small block): greedily pair first pair only.
	small := []WebDiffLine{
		{Class: "diff-del", Text: "-first = 1"},
		{Class: "diff-del", Text: "-second = 2"},
		{Class: "diff-add", Text: "+first = 3"},
	}
	annotateWebDiffLinesInline(small)
	if !strings.Contains(string(small[0].HTML), `<mark class="diff-word-del">1</mark>`) {
		t.Fatalf("first pair not marked: %q", small[0].HTML)
	}
	if !strings.Contains(string(small[2].HTML), `<mark class="diff-word-add">3</mark>`) {
		t.Fatalf("first add pair not marked: %q", small[2].HTML)
	}
	if small[1].HTML != "" {
		t.Fatalf("unpaired del should stay unmarked: %q", small[1].HTML)
	}

	// Large unequal block (>8): skip all pairs.
	unequal := make([]WebDiffLine, 0, 17)
	for i := 0; i < 9; i++ {
		unequal = append(unequal, WebDiffLine{Class: "diff-del", Text: "-value = 1"})
	}
	for i := 0; i < 8; i++ {
		unequal = append(unequal, WebDiffLine{Class: "diff-add", Text: "+value = 2"})
	}
	annotateWebDiffLinesInline(unequal)
	for i := range unequal {
		if unequal[i].HTML != "" {
			t.Fatalf("large unequal block line %d should not be marked: %q", i, unequal[i].HTML)
		}
	}
}

func TestInlineAnnotateUnrelatedAndXSS(t *testing.T) {
	unrelated := []WebDiffLine{
		{Class: "diff-del", Text: "-the quick brown fox"},
		{Class: "diff-add", Text: "+completely unrelated wording"},
	}
	annotateWebDiffLinesInline(unrelated)
	if unrelated[0].HTML != "" || unrelated[1].HTML != "" {
		t.Fatalf("unrelated lines should stay unmarked: %q / %q", unrelated[0].HTML, unrelated[1].HTML)
	}

	xss := []WebDiffLine{
		{Class: "diff-del", Text: `-const x = <script>alert(1)</script>`},
		{Class: "diff-add", Text: `+const y = <script>alert(1)</script>`},
	}
	annotateWebDiffLinesInline(xss)
	if xss[0].HTML == "" || xss[1].HTML == "" {
		t.Fatal("expected related XSS lines to be annotated")
	}
	for _, ln := range xss {
		out := string(ln.HTML)
		if strings.Contains(out, "<script>") || strings.Contains(out, "</script>") {
			t.Fatalf("unescaped script tag in HTML: %q", out)
		}
		if !strings.Contains(out, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Fatalf("escaped payload missing: %q", out)
		}
	}
	if !strings.Contains(string(xss[0].HTML), `<mark class="diff-word-del">x</mark>`) {
		t.Fatalf("old x not isolated: %q", xss[0].HTML)
	}
	if !strings.Contains(string(xss[1].HTML), `<mark class="diff-word-add">y</mark>`) {
		t.Fatalf("new y not isolated: %q", xss[1].HTML)
	}
	if xss[0].Text != `-const x = <script>alert(1)</script>` {
		t.Fatalf("plain Text must stay unmodified for quoting: %q", xss[0].Text)
	}
}

func TestInlineBuildWebTextHunksAndTemplatePreservesPlainText(t *testing.T) {
	hunks := buildWebTextHunks("abc12345", "", []diff.TextHunk{{
		OldStart: 1, OldLines: 2,
		NewStart: 1, NewLines: 2,
		Lines: []string{
			`-say("x") <script>alert(1)</script>`,
			`+say("y") <script>alert(1)</script>`,
		},
	}})
	if len(hunks) != 1 || len(hunks[0].Lines) != 2 {
		t.Fatalf("unexpected hunks: %+v", hunks)
	}
	delLine := hunks[0].Lines[0]
	addLine := hunks[0].Lines[1]
	if delLine.Class != "diff-del" || addLine.Class != "diff-add" {
		t.Fatalf("unexpected classes: %q / %q", delLine.Class, addLine.Class)
	}
	if delLine.Text != `-say("x") <script>alert(1)</script>` {
		t.Fatalf("del Text mutated: %q", delLine.Text)
	}
	if delLine.HTML == "" || addLine.HTML == "" {
		t.Fatalf("expected annotated HTML: del=%q add=%q", delLine.HTML, addLine.HTML)
	}

	tmpl, err := template.New("diff_text_table").Funcs(template.FuncMap{
		"inlineCommentsForLine": func(WebDiffFile, WebDiffLine) []db.PRComment { return nil },
		"lineCommentIDs":        lineCommentIDs,
		"commentPreview":        commentPreview,
		"timeAgo":               func(time.Time) string { return "now" },
		"renderMarkdown":        func(v any) template.HTML { return template.HTML("") },
		"autolinkHTML":          func(v any, _ any) template.HTML { return template.HTML("") },
	}).ParseFS(templatesFS, "templates/diff_text_table.html")
	if err != nil {
		t.Fatalf("parse diff_text_table: %v", err)
	}
	file := WebDiffFile{Slug: "abc12345", Path: "script.txt"}
	var sb strings.Builder
	data := map[string]any{
		"File":      file,
		"Hunks":     hunks,
		"User":      nil,
		"IsAdmin":   false,
		"PRBackURL": "",
		"SecKey":    "",
		"SecTitle":  "",
		"Linear":    nil,
	}
	if err := tmpl.ExecuteTemplate(&sb, "diff_text_table", data); err != nil {
		t.Fatalf("execute diff_text_table: %v", err)
	}
	out := sb.String()
	if !strings.Contains(out, `<mark class="diff-word-del">`) || !strings.Contains(out, `<mark class="diff-word-add">`) {
		t.Fatalf("template output missing inline marks:\n%s", out)
	}
	if strings.Contains(out, "<script>alert(1)</script>") {
		t.Fatalf("template output leaked raw script tag:\n%s", out)
	}
	if !strings.Contains(out, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("template output missing escaped payload:\n%s", out)
	}
	// Plain data-line-text must preserve the raw line text (attribute-escaped)
	// rather than containing embedded <mark> markup.
	if !strings.Contains(out, `data-line-text="-say(&#34;x&#34;) &lt;script&gt;alert(1)&lt;/script&gt;"`) {
		// html/template escapes quotes as &#34; in attributes.
		t.Fatalf("data-line-text did not retain plain escaped text:\n%s", out)
	}
	if strings.Contains(out, `data-line-text="-say(&#34;x&#34;) &lt;mark`) {
		t.Fatalf("data-line-text must never include inline mark markup:\n%s", out)
	}
}
