package hub

import (
	"fmt"
	"strings"
	"testing"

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
