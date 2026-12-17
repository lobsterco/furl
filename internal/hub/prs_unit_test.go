package hub

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
)

func TestFindPathCollisions(t *testing.T) {
	clean := map[string]manifest.Entry{
		"a/b.txt": {Path: "a/b.txt"},
		"a/c.txt": {Path: "a/c.txt"},
		"d.txt":   {Path: "d.txt"},
	}
	if got := findPathCollisions(clean); len(got) != 0 {
		t.Fatalf("clean tree reported collisions: %v", got)
	}

	colliding := map[string]manifest.Entry{
		"foo":         {Path: "foo"},
		"foo/bar.txt": {Path: "foo/bar.txt"},
		"ok.txt":      {Path: "ok.txt"},
	}
	got := findPathCollisions(colliding)
	if len(got) != 2 || got[0] != "foo" || got[1] != "foo/bar.txt" {
		t.Fatalf("findPathCollisions = %v, want [foo foo/bar.txt]", got)
	}
}

func TestEntriesEqualEmptyAndExplicitFileKind(t *testing.T) {
	a := &manifest.Entry{Path: "a.txt", Kind: "", Mode: 0o644, Size: 5, FileHash: "deadbeef"}
	b := &manifest.Entry{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 5, FileHash: "deadbeef"}
	if !entriesEqual(a, b) {
		t.Fatal("entriesEqual must treat Kind:\"\" and Kind:\"file\" as equal")
	}
}

func TestExtractMentionsCapAndEmailExclusion(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("email user@example.com should be ignored ")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&sb, "@user%02d ", i)
	}
	got := extractMentions(sb.String())
	if len(got) != maxMentionsParsed {
		t.Fatalf("len(extractMentions) = %d, want cap %d", len(got), maxMentionsParsed)
	}
	for _, h := range got {
		if h == "example" {
			t.Fatalf("email domain @example.com should not be extracted as a mention")
		}
	}
}

func TestTruncateUTF8AndInlineCommentsForLine(t *testing.T) {
	// 3-byte UTF-8 arrow "→" (0xe2 0x86 0x92): cutting mid-rune must back up cleanly.
	s := "0.48 → 0.44"
	got := truncateUTF8(s, 7) // byte 5..7 is the 3-byte arrow
	if !utf8.ValidString(got) || got != "0.48 " {
		t.Fatalf("truncateUTF8(%q, 7) = %q (valid=%v), want %q", s, got, utf8.ValidString(got), "0.48 ")
	}
	invalid := "ok\xff\xfeend"
	if cleaned := truncateUTF8(invalid, 100); !utf8.ValidString(cleaned) || cleaned != "okend" {
		t.Fatalf("truncateUTF8(invalid) = %q", cleaned)
	}

	// Context line (OldNum=3, NewNum=5, Side="new") must surface both new-side and old-side comments.
	wf := WebDiffFile{
		Path: "train.py",
		InlineComments: map[string][]db.PRComment{
			"line:new:5": {{ID: "c1", Body: "new side"}},
			"line:old:3": {{ID: "c2", Body: "old side"}},
		},
	}
	ctxLine := WebDiffLine{OldNum: 3, NewNum: 5, Side: "new", LineNum: 5, AnchorKey: "line:new:5"}
	cmts := inlineCommentsForLine(wf, ctxLine)
	if len(cmts) != 2 || cmts[0].ID != "c1" || cmts[1].ID != "c2" {
		t.Fatalf("inlineCommentsForLine(ctx) = %+v, want [c1 c2]", cmts)
	}
}

func TestAttachInlineCommentsRangesAndCommentPreview(t *testing.T) {
	files := []WebDiffFile{{Path: "train.py"}}
	comments := []db.PRComment{
		{ID: "c1", FilePath: "train.py", AnchorKind: "line", Side: "new", LineStart: 3, LineEnd: 6, Body: "multi\nline\tcomment"},
		{ID: "c2", FilePath: "train.py", AnchorKind: "row", LineStart: 2, LineEnd: 4, Body: "row range"},
		{ID: "c3", FilePath: "train.py", AnchorKind: "file", Body: "file comment"},
		{ID: "c4", FilePath: "other.py", AnchorKind: "line", Side: "new", LineStart: 1, LineEnd: 2, Body: "ignored"},
	}
	attachInlineComments(files, comments)
	f := files[0]

	// Comments anchor at LineStart (not LineEnd) so the pin sits at the range start.
	if got := f.InlineComments["line:new:3"]; len(got) != 1 || got[0].ID != "c1" {
		t.Fatalf("InlineComments[line:new:3] = %+v, want [c1]", got)
	}
	if _, ok := f.InlineComments["line:new:6"]; ok {
		t.Fatal("line comment should not anchor at LineEnd")
	}
	if got := f.InlineComments["file"]; len(got) != 1 || got[0].ID != "c3" {
		t.Fatalf("InlineComments[file] = %+v, want [c3]", got)
	}

	// Every line/row in a multi-line commented range is highlighted.
	for _, ln := range []int{3, 4, 5, 6} {
		key := fmt.Sprintf("line:new:%d", ln)
		if got := rowCommentIDs(f, key); got != "c1" {
			t.Fatalf("rowCommentIDs(%s) = %q, want c1", key, got)
		}
		line := WebDiffLine{Side: "new", LineNum: ln, AnchorKey: key}
		if got := lineCommentIDs(f, line); got != "c1" {
			t.Fatalf("lineCommentIDs(%s) = %q, want c1", key, got)
		}
	}
	if got := rowCommentIDs(f, "line:new:2"); got != "" {
		t.Fatalf("rowCommentIDs(line:new:2) = %q, want empty", got)
	}
	for _, rn := range []int{2, 3, 4} {
		key := fmt.Sprintf("row:%d", rn)
		if got := rowCommentIDs(f, key); got != "c2" {
			t.Fatalf("rowCommentIDs(%s) = %q, want c2", key, got)
		}
	}
	if got := rowCommentIDs(f, "row:5"); got != "" {
		t.Fatalf("rowCommentIDs(row:5) = %q, want empty", got)
	}

	// Old-side anchoring surfaces on context lines via OldNum.
	oldCmtFiles := []WebDiffFile{{Path: "a.go"}}
	attachInlineComments(oldCmtFiles, []db.PRComment{
		{ID: "old1", FilePath: "a.go", AnchorKind: "line", Side: "old", LineStart: 4, LineEnd: 4},
	})
	ctxLine := WebDiffLine{OldNum: 4, NewNum: 9, Side: "new", AnchorKey: "line:new:9"}
	if got := lineCommentIDs(oldCmtFiles[0], ctxLine); got != "old1" {
		t.Fatalf("lineCommentIDs(context old-side) = %q, want old1", got)
	}

	// Multiple comments covering the same line join uniquely.
	multiFiles := []WebDiffFile{{Path: "b.go"}}
	attachInlineComments(multiFiles, []db.PRComment{
		{ID: "x1", FilePath: "b.go", AnchorKind: "line", Side: "new", LineStart: 1, LineEnd: 2},
		{ID: "x2", FilePath: "b.go", AnchorKind: "line", Side: "new", LineStart: 2, LineEnd: 3},
	})
	gotIDs := lineCommentIDs(multiFiles[0], WebDiffLine{Side: "new", AnchorKey: "line:new:2"})
	if gotIDs != "x2,x1" {
		t.Fatalf("lineCommentIDs(overlapping) = %q, want x2,x1", gotIDs)
	}

	if got := commentPreview("  hello\n\tworld  "); got != "hello world" {
		t.Fatalf("commentPreview whitespace = %q, want %q", got, "hello world")
	}
	long := strings.Repeat("a", 120)
	preview := commentPreview(long)
	if !utf8.ValidString(preview) || len(preview) > 80 || !strings.HasSuffix(preview, "…") {
		t.Fatalf("commentPreview(long) len=%d valid=%v = %q, want <=80 bytes ending in ellipsis", len(preview), utf8.ValidString(preview), preview)
	}
	multibyte := commentPreview(strings.Repeat("→", 200))
	if !utf8.ValidString(multibyte) || len(multibyte) > 80 || !strings.HasSuffix(multibyte, "…") {
		t.Fatalf("commentPreview(multibyte) len=%d valid=%v = %q", len(multibyte), utf8.ValidString(multibyte), multibyte)
	}
}
