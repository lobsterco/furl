package hub

import (
	"strings"
	"testing"
)

func TestRenderMarkdownHTMLFeaturesAndXSSSafety(t *testing.T) {
	src := strings.Join([]string{
		"## Summary",
		"",
		"Improved **val_loss** and *warmup* with `lr=3e-4` and ~~old~~ code for @alice.",
		"",
		"- [x] Fix `metrics.csv` column union",
		"- [ ] Review with @taylor",
		"",
		"| metric | before | after |",
		"| --- | --- | --- |",
		"| val_loss | 0.48 | **0.35** |",
		"",
		"```python",
		"def train():",
		"    # @notamention <script>alert(1)</script>",
		"    return 3e-4",
		"```",
		"",
		"See [docs](https://furl.sh/docs), [`CSVAdapter`](https://furl.sh/csv), [bad](https://furl.sh/`a`), [R&D](javascript:alert(1)), and <script>alert(2)</script>.",
	}, "\n")

	got := string(renderMarkdownHTML(src))

	for _, want := range []string{
		"<h2>Summary</h2>",
		"<strong>val_loss</strong>",
		"<em>warmup</em>",
		"<code>lr=3e-4</code>",
		"<del>old</del>",
		`<span class="mention">@alice</span>`,
		`<li class="md-task"><input type="checkbox" checked disabled /><span>Fix <code>metrics.csv</code> column union</span></li>`,
		`<li class="md-task"><input type="checkbox" disabled /><span>Review with <span class="mention">@taylor</span></span></li>`,
		`<table class="tbl"><thead><tr><th>metric</th><th>before</th><th>after</th></tr></thead>`,
		`<span class="md-code-lang">python</span><pre class="md-code"><code><span class="hl-kw">def</span> train():`,
		`<span class="hl-num">3e-4</span>`,
		`<a href="https://furl.sh/docs" rel="noopener noreferrer">docs</a>`,
		`<a href="https://furl.sh/csv" rel="noopener noreferrer"><code>CSVAdapter</code></a>`,
		`R&amp;D`,
		`&lt;script&gt;alert(2)&lt;/script&gt;`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("rendered markdown missing %q\ngot:\n%s", want, got)
		}
	}

	for _, forbid := range []string{
		"<script>",
		"javascript:alert",
		`<span class="mention">@notamention</span>`,
		"\x00PH",
		"R&amp;amp;D",
	} {
		if strings.Contains(got, forbid) {
			t.Fatalf("rendered markdown must not contain %q\ngot:\n%s", forbid, got)
		}
	}
}
