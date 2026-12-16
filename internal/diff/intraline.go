package diff

import (
	"fmt"
	"html"
	"strings"
	"unicode"
	"unicode/utf8"
)

// InlineSpan is one contiguous run of characters within a single diff line.
// Changed marks a token that differs between the old and new line.
type InlineSpan struct {
	Text    string
	Changed bool
}

const (
	maxInlineLineLen      = 4096
	maxInlineTokens       = 512
	maxInlineEditDistance = 128
)

type inlineToken struct {
	text  string
	space bool
}

func isInlineWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// tokenizeInline splits a line into word runs (letters/digits/_), whitespace
// runs, and individual punctuation/symbol runes. Substrings are sliced from
// the original string so arbitrary bytes reconstruct verbatim.
func tokenizeInline(s string) []inlineToken {
	var out []inlineToken
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		start := i
		switch {
		case unicode.IsSpace(r):
			i += size
			for i < len(s) {
				r2, sz := utf8.DecodeRuneInString(s[i:])
				if !unicode.IsSpace(r2) {
					break
				}
				i += sz
			}
			out = append(out, inlineToken{text: s[start:i], space: true})
		case isInlineWordRune(r):
			i += size
			for i < len(s) {
				r2, sz := utf8.DecodeRuneInString(s[i:])
				if !isInlineWordRune(r2) {
					break
				}
				i += sz
			}
			out = append(out, inlineToken{text: s[start:i]})
		default:
			i += size
			out = append(out, inlineToken{text: s[start:i]})
		}
	}
	return out
}

type editKind uint8

const (
	editEqual editKind = iota
	editDelete
	editInsert
)

type editOp struct {
	kind  editKind
	token string
}

// myersTokenDiff computes an edit script over tokens using Myers O(ND) with a
// hard edit-distance cap. It returns ok=false when the distance exceeds maxD.
func myersTokenDiff(a, b []string, maxD int) ([]editOp, bool) {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil, true
	}
	limit := maxD
	if n+m < limit {
		limit = n + m
	}
	offset := limit + 1
	size := 2*limit + 3
	v := make([]int, size)
	trace := make([][]int, 0, limit+1)
	found := false
	dFound := 0
	for d := 0; d <= limit; d++ {
		snap := make([]int, size)
		copy(snap, v)
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				found = true
				dFound = d
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		return nil, false
	}
	var rev []editOp
	x, y := n, m
	for d := dFound; d > 0; d-- {
		vPrev := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && vPrev[offset+k-1] < vPrev[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := vPrev[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, editOp{kind: editEqual, token: a[x]})
		}
		if x == prevX {
			y--
			rev = append(rev, editOp{kind: editInsert, token: b[y]})
		} else {
			x--
			rev = append(rev, editOp{kind: editDelete, token: a[x]})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, editOp{kind: editEqual, token: a[x]})
	}
	for x > 0 {
		x--
		rev = append(rev, editOp{kind: editDelete, token: a[x]})
	}
	for y > 0 {
		y--
		rev = append(rev, editOp{kind: editInsert, token: b[y]})
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, true
}

type spanBuilder struct {
	spans []InlineSpan
}

func (b *spanBuilder) add(text string, changed bool) {
	if text == "" {
		return
	}
	if n := len(b.spans); n > 0 && b.spans[n-1].Changed == changed {
		b.spans[n-1].Text += text
		return
	}
	b.spans = append(b.spans, InlineSpan{Text: text, Changed: changed})
}

func (b *spanBuilder) result() []InlineSpan {
	if len(b.spans) == 0 {
		return []InlineSpan{{Text: "", Changed: false}}
	}
	return b.spans
}

func plainInlineSpans(s string) []InlineSpan {
	return []InlineSpan{{Text: s, Changed: false}}
}

// DiffInline computes an intra-line token diff between two lines. It always
// returns spans whose concatenation reconstructs oldLine/newLine verbatim.
// Lines that exceed safety caps or fail the similarity guard are returned as a
// single unhighlighted span so unrelated -/+ lines stay solid-tinted.
func DiffInline(oldLine, newLine string) (oldSpans, newSpans []InlineSpan) {
	if oldLine == newLine || (len(oldLine) > maxInlineLineLen || len(newLine) > maxInlineLineLen) {
		return plainInlineSpans(oldLine), plainInlineSpans(newLine)
	}
	oldToks := tokenizeInline(oldLine)
	newToks := tokenizeInline(newLine)
	if len(oldToks) > maxInlineTokens || len(newToks) > maxInlineTokens {
		return plainInlineSpans(oldLine), plainInlineSpans(newLine)
	}
	prefix := 0
	for prefix < len(oldToks) && prefix < len(newToks) && oldToks[prefix].text == newToks[prefix].text {
		prefix++
	}
	suffix := 0
	maxSuffix := min(len(oldToks), len(newToks)) - prefix
	for suffix < maxSuffix && oldToks[len(oldToks)-1-suffix].text == newToks[len(newToks)-1-suffix].text {
		suffix++
	}
	oldMidTok := oldToks[prefix : len(oldToks)-suffix]
	newMidTok := newToks[prefix : len(newToks)-suffix]

	oldMid := make([]string, len(oldMidTok))
	for i, t := range oldMidTok {
		oldMid[i] = t.text
	}
	newMid := make([]string, len(newMidTok))
	for i, t := range newMidTok {
		newMid[i] = t.text
	}
	ops, ok := myersTokenDiff(oldMid, newMid, maxInlineEditDistance)
	if !ok {
		return plainInlineSpans(oldLine), plainInlineSpans(newLine)
	}

	matchedNonSpaceTokens := 0
	matchedNonSpaceRunes := 0
	countMatched := func(t inlineToken) {
		if t.space {
			return
		}
		trimmed := strings.TrimSpace(t.text)
		if trimmed == "" {
			return
		}
		matchedNonSpaceTokens++
		matchedNonSpaceRunes += utf8.RuneCountInString(trimmed)
	}
	for _, t := range oldToks[:prefix] {
		countMatched(t)
	}
	for i := 0; i < suffix; i++ {
		countMatched(oldToks[len(oldToks)-1-i])
	}
	for _, op := range ops {
		if op.kind == editEqual {
			t := inlineToken{text: op.token, space: isAllInlineSpace(op.token)}
			countMatched(t)
		}
	}
	if matchedNonSpaceTokens == 0 {
		return plainInlineSpans(oldLine), plainInlineSpans(newLine)
	}
	oldTrim := strings.TrimSpace(oldLine)
	newTrim := strings.TrimSpace(newLine)
	denom := min(utf8.RuneCountInString(oldTrim), utf8.RuneCountInString(newTrim))
	if denom == 0 || matchedNonSpaceRunes*4 < denom {
		return plainInlineSpans(oldLine), plainInlineSpans(newLine)
	}

	var ob, nb spanBuilder
	for _, t := range oldToks[:prefix] {
		ob.add(t.text, false)
		nb.add(t.text, false)
	}
	for _, op := range ops {
		switch op.kind {
		case editEqual:
			ob.add(op.token, false)
			nb.add(op.token, false)
		case editDelete:
			ob.add(op.token, true)
		case editInsert:
			nb.add(op.token, true)
		}
	}
	for _, t := range oldToks[len(oldToks)-suffix:] {
		ob.add(t.text, false)
		nb.add(t.text, false)
	}
	return ob.result(), nb.result()
}

func isAllInlineSpace(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// DiffInlineHTML renders an intra-line diff as XSS-safe HTML. Changed spans are
// wrapped in <mark class="delClass/addClass">. ok is false when no changed span
// was highlighted (unchanged, capped, or failed similarity guard).
func DiffInlineHTML(oldLine, newLine, delClass, addClass string) (oldHTML, newHTML string, ok bool) {
	if delClass == "" {
		delClass = "diff-word-del"
	}
	if addClass == "" {
		addClass = "diff-word-add"
	}
	escDelClass := html.EscapeString(delClass)
	escAddClass := html.EscapeString(addClass)
	oldSpans, newSpans := DiffInline(oldLine, newLine)
	var ob, nb strings.Builder
	for _, s := range oldSpans {
		esc := html.EscapeString(s.Text)
		if s.Changed {
			ok = true
			fmt.Fprintf(&ob, `<mark class="%s">%s</mark>`, escDelClass, esc)
		} else {
			ob.WriteString(esc)
		}
	}
	for _, s := range newSpans {
		esc := html.EscapeString(s.Text)
		if s.Changed {
			ok = true
			fmt.Fprintf(&nb, `<mark class="%s">%s</mark>`, escAddClass, esc)
		} else {
			nb.WriteString(esc)
		}
	}
	return ob.String(), nb.String(), ok
}
