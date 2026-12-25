package glob

import (
	"strings"
	"testing"
)

func TestCompileAndMatch(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"*.log", "app.log", true},
		{"*.log", "nested/app.log", false},
		{"**/*.log", "nested/deep/app.log", true},
		{"**/*.log", "app.log", true},
		{"src/**", "src/a.go", true},
		{"src/**", "src/deep/a/b.go", true},
		{"src/**", "lib/a.go", false},
		{"src/*.go", "src/a.go", true},
		{"src/*.go", "src/deep/a.go", false},
		{"data/", "data/x", true},
		{"data/", "data/deep/x", true},
		{"data/", "database/x", false},
		{"a?c.txt", "abc.txt", true},
		{"a?c.txt", "a/c.txt", false},
		{"literal.txt", "literal.txt", true},
		{"literal.txt", "literalXtxt", false},
		{"weird[1].txt", "weird[1].txt", true},
	}
	for _, tc := range cases {
		re, err := Compile(tc.pattern)
		if err != nil {
			t.Fatalf("Compile(%q): %v", tc.pattern, err)
		}
		if got := re.MatchString(tc.path); got != tc.want {
			t.Fatalf("pattern %q against %q = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
		if got := Match(tc.pattern, tc.path); got != tc.want {
			t.Fatalf("Match(%q,%q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestCompileRejectsEmpty(t *testing.T) {
	if _, err := Compile("   "); err == nil {
		t.Fatal("expected an error for an empty pattern")
	}
}

func TestMatchInvalidPatternIsFalse(t *testing.T) {
	if Match("[", "anything") {
		t.Fatal("an invalid pattern must not match")
	}
}

func TestLiteralPrefix(t *testing.T) {
	cases := []struct {
		pattern string
		want    string
	}{
		{"src/**", "src/"},
		{"src/*.go", "src/"},
		{"**/*.log", ""},
		{"*.log", ""},
		{"a?c.txt", "a"},
		{"data/", "data/"},
		{"literal.txt", "literal.txt"},
		{"  src/**  ", "src/"},
	}
	for _, tc := range cases {
		if got := LiteralPrefix(tc.pattern); got != tc.want {
			t.Fatalf("LiteralPrefix(%q) = %q, want %q", tc.pattern, got, tc.want)
		}
	}
}

func TestRangeIntersectsPrefixNeverMissesMatch(t *testing.T) {
	patterns := []string{"src/**", "src/*.go", "**/*.log", "*.log", "a?c.txt", "data/", "literal.txt", "a/b/**"}
	paths := []string{
		"", "a", "a.txt", "aa", "ab", "abc.txt", "axc.txt", "a/b", "a/b/c",
		"data", "data/x", "database/x", "literal.txt", "literalXtxt",
		"nested/deep/app.log", "app.log", "src", "src/", "src/a.go", "src0",
		"srcz/a.go", "zzz",
	}
	for _, pattern := range patterns {
		re, err := Compile(pattern)
		if err != nil {
			t.Fatalf("Compile(%q): %v", pattern, err)
		}
		prefix := LiteralPrefix(pattern)
		for _, p := range paths {
			if !re.MatchString(p) {
				continue
			}
			if prefix != "" && !strings.HasPrefix(p, prefix) {
				t.Fatalf("pattern %q matched %q without literal prefix %q", pattern, p, prefix)
			}
			// Every range containing p must intersect the prefix range.
			for _, lo := range paths {
				if lo > p {
					continue
				}
				if !RangeIntersectsPrefix(lo, p, prefix) {
					t.Fatalf("RangeIntersectsPrefix(%q,%q,%q) = false, but pattern %q matches %q", lo, p, prefix, pattern, p)
				}
			}
		}
	}
	if RangeIntersectsPrefix("data/a", "data/z", "src/") {
		t.Fatal("disjoint prefix range reported intersection")
	}
	if RangeIntersectsPrefix("t", "z", "src/") {
		t.Fatal("range after prefix upper bound reported intersection")
	}
	if !RangeIntersectsPrefix("a", "z", "src/") {
		t.Fatal("range spanning prefix range reported no intersection")
	}
	if !RangeIntersectsPrefix("a", "z", "") {
		t.Fatal("empty prefix must intersect every range")
	}
	if !RangeIntersectsPrefix("z", "a", "src/") {
		t.Fatal("inverted range must conservatively intersect")
	}
}
