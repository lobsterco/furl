package hub

import (
	"html"
	"html/template"

	"github.com/lobsterco/furl/internal/diff"
)

const (
	maxInlineUnequalPairBlock = 8
	maxInlineEqualPairBlock   = 256
)

// annotateWebDiffHunksInline applies intra-line word highlighting to every
// text hunk in place.
func annotateWebDiffHunksInline(hunks []WebDiffHunk) {
	for i := range hunks {
		annotateWebDiffLinesInline(hunks[i].Lines)
	}
}

// annotateWebDiffLinesInline walks contiguous diff-del blocks immediately
// followed by diff-add blocks and pairs lines for intra-line highlighting.
// WebDiffLine.Text is never modified so inline comment quoting and selection
// keep using the plain line text.
func annotateWebDiffLinesInline(lines []WebDiffLine) {
	for i := 0; i < len(lines); {
		if lines[i].Class != "diff-del" {
			i++
			continue
		}
		delStart := i
		for i < len(lines) && lines[i].Class == "diff-del" {
			i++
		}
		delEnd := i
		addStart := i
		for i < len(lines) && lines[i].Class == "diff-add" {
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
		case delCount == addCount && delCount <= maxInlineEqualPairBlock:
			pairCount = delCount
		case delCount != addCount && delCount <= maxInlineUnequalPairBlock && addCount <= maxInlineUnequalPairBlock:
			pairCount = min(delCount, addCount)
		}
		for k := 0; k < pairCount; k++ {
			delIdx := delStart + k
			addIdx := addStart + k
			delBody, okDel := stripDiffLinePrefix(lines[delIdx].Text, "-")
			addBody, okAdd := stripDiffLinePrefix(lines[addIdx].Text, "+")
			if !okDel || !okAdd {
				continue
			}
			oldHTML, newHTML, ok := diff.DiffInlineHTML(delBody, addBody, "diff-word-del", "diff-word-add")
			if !ok {
				continue
			}
			lines[delIdx].HTML = template.HTML(html.EscapeString("-") + oldHTML)
			lines[addIdx].HTML = template.HTML(html.EscapeString("+") + newHTML)
		}
	}
}

func stripDiffLinePrefix(line, prefix string) (string, bool) {
	if len(line) == 0 || line[0] != prefix[0] {
		return "", false
	}
	return line[1:], true
}
