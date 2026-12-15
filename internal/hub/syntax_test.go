package hub

import (
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/hub/db"
)

func TestRenderDiffQuoteAndXSSSafety(t *testing.T) {
	c := db.PRComment{
		FilePath:   "brand/mascot.svg",
		AnchorKind: "line",
		Side:       "new",
		LineStart:  2,
		LineEnd:    4,
		Quote:      "- <rect fill=\"old\"/>\n+ <rect fill=\"<script>alert(1)</script>\"/>\n  </svg>",
	}
	got := string(renderDiffQuote(c, nil))
	for _, want := range []string{
		`class="diff-quote-tbl-wrap"`,
		`class="diff-del"`,
		`class="diff-add"`,
		`<td class="diff-ln">2</td>`,
		`&lt;script&gt;alert(1)&lt;/script&gt;`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("renderDiffQuote missing %q\n%s", want, got)
		}
	}
	if strings.Contains(got, "<script>alert(1)") {
		t.Fatalf("XSS payload leaked unescaped into renderDiffQuote:\n%s", got)
	}

	rowC := db.PRComment{
		FilePath:   "configs/hyperparams.json",
		AnchorKind: "row",
		LineStart:  3,
		LineEnd:    4,
		Quote:      "mod optimizer.lr: 0.001 → 0.0003\nadd optimizer.warmup_steps: 500",
	}
	rowGot := string(renderDiffQuote(rowC, nil))
	for _, want := range []string{`class="diff-quote-mod"`, `class="diff-add"`, `<td class="diff-ln">3</td>`, `<td class="diff-ln">4</td>`} {
		if !strings.Contains(rowGot, want) {
			t.Fatalf("row renderDiffQuote missing %q\n%s", want, rowGot)
		}
	}

	// Cross-side quote (- lines 5..7 followed by + lines 2..4) resolves exact
	// old AND new line numbers when matching against the file's diff hunks.
	files := []WebDiffFile{{
		Path: "brand/mascot.svg",
		Sections: []WebDiffSection{{
			Kind: "text",
			TextHunks: []WebDiffHunk{{
				Lines: []WebDiffLine{
					{OldNum: 5, Class: "diff-del", Text: `- <path d="old5"/>`},
					{OldNum: 6, Class: "diff-del", Text: `- <circle cx="48"/>`},
					{NewNum: 2, Class: "diff-add", Text: `+ <rect fill="#FFD166"/>`},
					{NewNum: 3, Class: "diff-add", Text: `+ <path d="new3"/>`},
				},
			}},
		}},
	}}
	cross := db.PRComment{
		FilePath:   "brand/mascot.svg",
		AnchorKind: "line",
		Side:       "new",
		LineStart:  2,
		LineEnd:    3,
		Quote:      "- <path d=\"old5\"/>\n- <circle cx=\"48\"/>\n+ <rect fill=\"#FFD166\"/>\n+ <path d=\"new3\"/>",
	}
	crossGot := string(renderDiffQuote(cross, files))
	for _, want := range []string{
		`<td class="diff-ln">5</td><td class="diff-ln"></td>`,
		`<td class="diff-ln">6</td><td class="diff-ln"></td>`,
		`<td class="diff-ln"></td><td class="diff-ln">2</td>`,
		`<td class="diff-ln"></td><td class="diff-ln">3</td>`,
	} {
		if !strings.Contains(crossGot, want) {
			t.Fatalf("cross-side renderDiffQuote missing %q\n%s", want, crossGot)
		}
	}
}

func TestHighlightCodeAutoDetectAndExplicitLang(t *testing.T) {
	cases := []struct {
		name     string
		code     string
		rawLang  string
		wantLang string
		wantSpan string
	}{
		{"auto python", "def train(lr=1e-3):\n    # warmup\n    return lr * 2", "", "python", `class="hl-kw">def</span>`},
		{"auto go", "package main\nfunc main() { err := run(); if err != nil { return } }", "", "go", `class="hl-kw">func</span>`},
		{"auto json", "{\"lr\": 0.0003, \"fp8\": true}", "", "json", `class="hl-key">&#34;lr&#34;</span>`},
		{"auto diff", "@@ -1,2 +1,2 @@\n-old line\n+new line", "", "diff", `class="hl-add">+new line</span>`},
		{"auto xml", "<svg><rect fill=\"#FFD166\"/></svg>", "", "xml", `class="hl-kw">svg</span>`},
		{"explicit sql", "SELECT epoch, val_loss FROM runs WHERE epoch > 5;", "sql", "sql", `class="hl-kw">SELECT</span>`},
		{"xss safe", "const x = '<script>alert(1)</script>';", "js", "javascript", `&lt;script&gt;`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hl, lang := highlightCodeHTML(tc.code, tc.rawLang)
			if lang != tc.wantLang {
				t.Fatalf("lang = %q, want %q", lang, tc.wantLang)
			}
			if !strings.Contains(hl, tc.wantSpan) {
				t.Fatalf("highlighted HTML missing %q\n%s", tc.wantSpan, hl)
			}
			if strings.Contains(hl, "<script>") {
				t.Fatalf("unescaped <script> in highlighted HTML:\n%s", hl)
			}
		})
	}
}
