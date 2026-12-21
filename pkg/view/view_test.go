package view

import (
	"errors"
	"os"
	"testing"
)

func writeView(t *testing.T, root, name, body string) {
	t.Helper()
	dir := ViewsDir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ViewPath(root, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMatcherComposition(t *testing.T) {
	root := t.TempDir()
	writeView(t, root, "dev", `src/**
notebooks/**
data/sample/**
!notebooks/**/.ipynb_checkpoints/**
`)
	writeView(t, root, "train", `@include dev
data/train/**
`)

	m, err := NewMatcher(root, ViewSpec{Views: []string{"train"}})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"src/main.go":                    true,
		"data/sample/a.parquet":          true,
		"data/train/shard-1.parquet":     true,
		"data/eval/x.parquet":            false,
		"weights/model.bin":              false,
		"notebooks/x.ipynb":              true,
		"notebooks/.ipynb_checkpoints/x": false,
	}
	for p, want := range cases {
		if got := m.Match(p); got != want {
			t.Fatalf("Match(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestIncludeCycle(t *testing.T) {
	root := t.TempDir()
	writeView(t, root, "a", "@include b\n")
	writeView(t, root, "b", "@include a\n")
	if _, err := NewMatcher(root, ViewSpec{Views: []string{"a"}}); !errors.Is(err, ErrViewCycle) {
		t.Fatalf("want ErrViewCycle, got %v", err)
	}
}

func TestMissingView(t *testing.T) {
	root := t.TempDir()
	if _, err := NewMatcher(root, ViewSpec{Views: []string{"nope"}}); !errors.Is(err, ErrViewNotFound) {
		t.Fatalf("want ErrViewNotFound, got %v", err)
	}
}

func TestFullSpecMatchesEverything(t *testing.T) {
	m, err := NewMatcher(t.TempDir(), FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsFull() || !m.Match("anything/at/all") {
		t.Fatal("full spec must match all paths")
	}
}

func TestAdHocIncludeAndExclude(t *testing.T) {
	root := t.TempDir()
	m, err := NewMatcher(root, ViewSpec{Include: []string{"src/**"}, Exclude: []string{"src/generated/**"}})
	if err != nil {
		t.Fatal(err)
	}
	if !m.Match("src/a.go") {
		t.Fatal("src/a.go should be included")
	}
	if m.Match("src/generated/x.go") {
		t.Fatal("excluded path should not match")
	}
	if m.Match("docs/readme.md") {
		t.Fatal("unlisted path should not match a non-full spec")
	}
}

func TestInvalidViewNamesAndIncludesRejected(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"", ".", "..", "../evil", "a/b", `a\b`, "nul\x00", "bad..name"} {
		if err := ValidateViewName(name); err == nil {
			t.Fatalf("ValidateViewName(%q) = nil, want error", name)
		}
		if p := ViewPath(root, name); p != "" {
			t.Fatalf("ViewPath(%q) = %q, want empty", name, p)
		}
	}
	if err := ValidateViewName("default"); err != nil {
		t.Fatalf("ValidateViewName(default) = %v", err)
	}

	// @include with a traversal name must be rejected.
	writeView(t, root, "evil", "@include ../../../etc/passwd\n")
	if _, err := NewMatcher(root, ViewSpec{Views: []string{"evil"}}); !errors.Is(err, ErrInvalidViewName) {
		t.Fatalf("traversal @include: want ErrInvalidViewName, got %v", err)
	}
	// View names in a spec must also be validated.
	if _, err := NewMatcher(root, ViewSpec{Views: []string{"../evil"}}); !errors.Is(err, ErrInvalidViewName) {
		t.Fatalf("traversal view spec: want ErrInvalidViewName, got %v", err)
	}
}

func TestSpecExpandAndShrink(t *testing.T) {
	s := FullSpec()
	s.Shrink("data/**")
	m, err := NewMatcher(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Match("src/a.go") {
		t.Fatal("shedding data/** on a full checkout must keep src/a.go materialized")
	}
	if m.Match("data/big.bin") {
		t.Fatal("shed data/** should exclude data/big.bin")
	}
	s.ExpandInclude("data/big.bin")
	m, err = NewMatcher(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Match("data/big.bin") {
		t.Fatal("unfurling data/big.bin after shedding data/** must re-include it")
	}
	if m.Match("data/other.bin") {
		t.Fatal("unfurling data/big.bin must not re-include data/other.bin")
	}
}
func TestMatcherAlwaysIncludesViewDefinitionFiles(t *testing.T) {
	root := t.TempDir()
	writeView(t, root, "code", "src/**\n!.furl/views/**\n")
	m, err := NewMatcher(root, ViewSpec{Views: []string{"code"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".furl/views/code.view", ".furl/views/other.view"} {
		if !m.Match(p) {
			t.Fatalf("view definition %q should always be materialized", p)
		}
	}
	if !m.Match("src/a.go") {
		t.Fatal("src/a.go should match code view")
	}
	if m.Match("data/secret/x") {
		t.Fatal("data/secret/x should be excluded by code view")
	}
}
