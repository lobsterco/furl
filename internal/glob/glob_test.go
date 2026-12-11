package glob

import "testing"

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
