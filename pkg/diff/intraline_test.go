package diff

import (
	"math/rand"
	"strings"
	"testing"
	"time"
)

func joinInlineSpans(spans []InlineSpan) string {
	var b strings.Builder
	for _, s := range spans {
		b.WriteString(s.Text)
	}
	return b.String()
}

func changedInlineText(spans []InlineSpan) string {
	var b strings.Builder
	for _, s := range spans {
		if s.Changed {
			b.WriteString(s.Text)
		}
	}
	return b.String()
}

func TestDiffInlineReconstructsVerbatim(t *testing.T) {
	pairs := [][2]string{
		{"", ""},
		{"", "added"},
		{"removed", ""},
		{"hello world", "hello there"},
		{"foo_bar(x, 10)", "foo_bar(x, 20)"},
		{"const answer = 42;", "const answer = 43;"},
		{`{"name":"alice","age":30}`, `{"name":"bob","age":31}`},
		{"日本語のテキストを更新する", "日本語のテキストを変更する"},
		{"emoji 🚀 launch", "emoji 🛰 launch"},
		{"a<b & c>d", "a<b && c>d"},
		{"  indented line", "  indented lines"},
		{"no-newline change", "no-newline changed"},
	}
	for _, p := range pairs {
		oldSpans, newSpans := DiffInline(p[0], p[1])
		if got := joinInlineSpans(oldSpans); got != p[0] {
			t.Fatalf("old reconstruction mismatch for %q vs %q: got %q", p[0], p[1], got)
		}
		if got := joinInlineSpans(newSpans); got != p[1] {
			t.Fatalf("new reconstruction mismatch for %q vs %q: got %q", p[0], p[1], got)
		}
		for i := 1; i < len(oldSpans); i++ {
			if oldSpans[i-1].Changed == oldSpans[i].Changed {
				t.Fatalf("old spans not merged for %q vs %q: %+v", p[0], p[1], oldSpans)
			}
		}
		for i := 1; i < len(newSpans); i++ {
			if newSpans[i-1].Changed == newSpans[i].Changed {
				t.Fatalf("new spans not merged for %q vs %q: %+v", p[0], p[1], newSpans)
			}
		}
	}
}

func TestDiffInlineSingleTokenChangesOnly(t *testing.T) {
	oldSpans, newSpans := DiffInline("foo_bar(x, 10)", "foo_bar(x, 20)")
	if got := changedInlineText(oldSpans); got != "10" {
		t.Fatalf("old changed text = %q, want %q (spans %+v)", got, "10", oldSpans)
	}
	if got := changedInlineText(newSpans); got != "20" {
		t.Fatalf("new changed text = %q, want %q (spans %+v)", got, "20", newSpans)
	}

	oldSpans, newSpans = DiffInline("x := foo_bar(10)", "x := foo_baz(10)")
	if got := changedInlineText(oldSpans); got != "foo_bar" {
		t.Fatalf("old changed text = %q, want foo_bar (spans %+v)", got, oldSpans)
	}
	if got := changedInlineText(newSpans); got != "foo_baz" {
		t.Fatalf("new changed text = %q, want foo_baz (spans %+v)", got, newSpans)
	}
}

func TestDiffInlineSimilarityGuardSuppressesUnrelatedLines(t *testing.T) {
	oldSpans, newSpans := DiffInline("the quick brown fox", "completely unrelated")
	for _, s := range oldSpans {
		if s.Changed {
			t.Fatalf("unrelated old line should have no changed spans: %+v", oldSpans)
		}
	}
	for _, s := range newSpans {
		if s.Changed {
			t.Fatalf("unrelated new line should have no changed spans: %+v", newSpans)
		}
	}
	if joinInlineSpans(oldSpans) != "the quick brown fox" || joinInlineSpans(newSpans) != "completely unrelated" {
		t.Fatal("guard must still preserve exact reconstruction")
	}

	// Only one common short token in otherwise unrelated prose stays unmarked.
	oldSpans, _ = DiffInline("alpha beta gamma delta", "delta epsilon zeta eta theta")
	for _, s := range oldSpans {
		if s.Changed {
			t.Fatalf("low-similarity line should not be marked: %+v", oldSpans)
		}
	}
}

func TestDiffInlineHTMLMarksAndEscapesXSS(t *testing.T) {
	oldHTML, newHTML, ok := DiffInlineHTML("price = 10", "price = 20", "diff-word-del", "diff-word-add")
	if !ok {
		t.Fatal("expected ok=true for related lines")
	}
	if !strings.Contains(oldHTML, `<mark class="diff-word-del">10</mark>`) {
		t.Fatalf("oldHTML missing del mark: %q", oldHTML)
	}
	if !strings.Contains(newHTML, `<mark class="diff-word-add">20</mark>`) {
		t.Fatalf("newHTML missing add mark: %q", newHTML)
	}

	oldLine := `const x = <script>alert(1)</script>;`
	newLine := `const y = <script>alert(1)</script>;`
	oldHTML, newHTML, ok = DiffInlineHTML(oldLine, newLine, "diff-word-del", "diff-word-add")
	if !ok {
		t.Fatal("expected ok=true for XSS payload lines")
	}
	for _, out := range []string{oldHTML, newHTML} {
		if strings.Contains(out, "<script>") || strings.Contains(out, "</script>") {
			t.Fatalf("unescaped script tag in HTML output: %q", out)
		}
		if !strings.Contains(out, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Fatalf("escaped script payload missing from HTML output: %q", out)
		}
	}
	if !strings.Contains(oldHTML, `<mark class="diff-word-del">x</mark>`) {
		t.Fatalf("oldHTML did not isolate x: %q", oldHTML)
	}
	if !strings.Contains(newHTML, `<mark class="diff-word-add">y</mark>`) {
		t.Fatalf("newHTML did not isolate y: %q", newHTML)
	}

	// A changed punctuation token must also be escaped inside the mark.
	oldHTML, newHTML, ok = DiffInlineHTML("a<b", "a<c", "diff-word-del", "diff-word-add")
	if !ok {
		t.Fatal("expected ok=true for punctuation change")
	}
	if strings.Contains(oldHTML, "<b>") || strings.Contains(newHTML, "<c>") {
		t.Fatalf("unescaped punctuation in HTML: old=%q new=%q", oldHTML, newHTML)
	}
	if !strings.Contains(oldHTML, "&lt;") || !strings.Contains(newHTML, "&lt;") {
		t.Fatalf("expected escaped < in HTML: old=%q new=%q", oldHTML, newHTML)
	}
}

func TestDiffInlineCapsLongLinesAndHighEditDistance(t *testing.T) {
	base := strings.Repeat("word ", 900)
	if len(base) <= maxInlineLineLen {
		t.Fatalf("test fixture too short: %d", len(base))
	}
	oldLine := base + "alpha"
	newLine := base + "beta"
	start := time.Now()
	oldSpans, newSpans := DiffInline(oldLine, newLine)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("long-line diff took too long: %v", elapsed)
	}
	for _, s := range oldSpans {
		if s.Changed {
			t.Fatalf("over-cap line must not be highlighted: %+v", oldSpans)
		}
	}
	for _, s := range newSpans {
		if s.Changed {
			t.Fatalf("over-cap line must not be highlighted: %+v", newSpans)
		}
	}
	if joinInlineSpans(oldSpans) != oldLine || joinInlineSpans(newSpans) != newLine {
		t.Fatal("over-cap lines must reconstruct verbatim")
	}
	if _, _, ok := DiffInlineHTML(oldLine, newLine, "", ""); ok {
		t.Fatal("over-cap lines should return ok=false")
	}

	// Token-count cap: > maxInlineTokens punctuation runes.
	oldTok := strings.Repeat("(", maxInlineTokens+1) + "a"
	newTok := strings.Repeat("(", maxInlineTokens+1) + "b"
	oldSpans, _ = DiffInline(oldTok, newTok)
	for _, s := range oldSpans {
		if s.Changed {
			t.Fatalf("over token cap must not be highlighted: %+v", oldSpans)
		}
	}

	// Edit-distance cap: 160 token substitutions exceed maxInlineEditDistance.
	var oldParts, newParts []string
	for i := 0; i < 160; i++ {
		oldParts = append(oldParts, "a", ";")
		newParts = append(newParts, "b", ";")
	}
	oldDistant := strings.Join(oldParts, " ")
	newDistant := strings.Join(newParts, " ")
	oldSpans, _ = DiffInline(oldDistant, newDistant)
	for _, s := range oldSpans {
		if s.Changed {
			t.Fatalf("over edit-distance cap must not be highlighted")
		}
	}
}

func TestDiffInlineRandomizedReconstruction(t *testing.T) {
	rng := rand.New(rand.NewSource(20261216))
	alphabet := []rune("abcXYZ019_ (){},.:;=+-*/<>\"'[]\t日本語🚀Δ")
	randString := func(maxLen int) string {
		n := rng.Intn(maxLen + 1)
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteRune(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	unchangedText := func(spans []InlineSpan) string {
		var b strings.Builder
		for _, s := range spans {
			if !s.Changed {
				b.WriteString(s.Text)
			}
		}
		return b.String()
	}
	for i := 0; i < 1000; i++ {
		a := randString(80)
		b := randString(80)
		oldSpans, newSpans := DiffInline(a, b)
		if joinInlineSpans(oldSpans) != a {
			t.Fatalf("iteration %d: old reconstruction: got %q want %q", i, joinInlineSpans(oldSpans), a)
		}
		if joinInlineSpans(newSpans) != b {
			t.Fatalf("iteration %d: new reconstruction: got %q want %q", i, joinInlineSpans(newSpans), b)
		}
		hasChanged := func(spans []InlineSpan) bool {
			for _, s := range spans {
				if s.Changed {
					return true
				}
			}
			return false
		}
		if (hasChanged(oldSpans) || hasChanged(newSpans)) && unchangedText(oldSpans) != unchangedText(newSpans) {
			t.Fatalf("iteration %d: unchanged portions differ: old=%q new=%q", i, unchangedText(oldSpans), unchangedText(newSpans))
		}
	}
}

func TestRenderWebEmitsInlineWordDiffMarks(t *testing.T) {
	report := Report{
		Version: 1,
		Files: []FileDiff{{
			Version: 1,
			Adapter: "text",
			Path:    "calc.go",
			Status:  StatusModified,
			Sections: []Section{{
				Kind: KindText,
				Hunks: []TextHunk{{
					OldStart: 1, OldLines: 2,
					NewStart: 1, NewLines: 2,
					Lines: []string{
						" context line",
						"-value := compute(10)",
						"+value := compute(20)",
					},
				}},
			}},
		}},
	}
	var sb strings.Builder
	if err := RenderWeb(&sb, report); err != nil {
		t.Fatalf("RenderWeb: %v", err)
	}
	out := sb.String()
	for _, want := range []string{
		`\u003cmark class="diff-word-del">10\u003c/mark>`,
		`\u003cmark class="diff-word-add">20\u003c/mark>`,
		`mark.diff-word-add`,
		`mark.diff-word-del`,
		`:root { --diff-word-add-bg: #1F6F4A; --diff-word-del-bg: #7A2338; }`,
		`INLINE_DIFF`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("RenderWeb output missing %q", want)
		}
	}
	for _, unwanted := range []string{
		`--diff-word-add-bg: #86EFAC`,
		`--diff-word-del-bg: #FDA4AF`,
	} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("RenderWeb output still contains low-contrast highlight %q", unwanted)
		}
	}
	if !strings.Contains(out, `"calc.go"`) {
		t.Fatal("RenderWeb output missing embedded report path")
	}
}

func TestJSTemplateLiteralEscapesScriptBreakout(t *testing.T) {
	got := jsTemplateLiteral("</script><!--")
	if strings.Contains(got, "<") {
		t.Fatalf("jsTemplateLiteral left raw < in output: %q", got)
	}
	if !strings.Contains(got, `\u003c/script>`) || !strings.Contains(got, `\u003c!--`) {
		t.Fatalf("jsTemplateLiteral missing escaped breakout sequences: %q", got)
	}
}

func TestRenderWebTextLinesPairsAndSkipsUnrelated(t *testing.T) {
	lines := []string{
		" ctx",
		"-price = 10",
		"+price = 20",
		"-completely unrelated prose here",
		"+totally different wording over there",
	}
	got := renderWebTextLines(lines)
	if !strings.Contains(got[1], `<mark class="diff-word-del">10</mark>`) {
		t.Fatalf("paired del line not marked: %q", got[1])
	}
	if !strings.Contains(got[2], `<mark class="diff-word-add">20</mark>`) {
		t.Fatalf("paired add line not marked: %q", got[2])
	}
	if got[3] != "" || got[4] != "" {
		t.Fatalf("unrelated lines should not be marked: %q %q", got[3], got[4])
	}
	if got[0] != "" {
		t.Fatalf("context line should not be marked: %q", got[0])
	}
}
