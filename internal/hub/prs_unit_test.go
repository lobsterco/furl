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
