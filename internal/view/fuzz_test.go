package view

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/internal/glob"
)

// FuzzGlobAndView feeds arbitrary pattern text and paths into glob compilation
// and .view parsing to ensure zero panics or runaway regex backtracking.
func FuzzGlobAndView(f *testing.F) {
	f.Add("src/**\n!src/generated/**\n", "src/a/b.go")
	f.Add("**/*.parquet\n", "data/2026/train.parquet")
	f.Add("# comment\n@include missing\n", "x")
	f.Add("[[[weird(regex)+$^\n", "[[[weird(regex)+$^")

	f.Fuzz(func(t *testing.T, viewBody, path string) {
		if len(viewBody) > 4096 || len(path) > 512 {
			return
		}
		_ = glob.Match(viewBody, path)

		root := t.TempDir()
		dir := ViewsDir(root)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fuzz.view"), []byte(viewBody), 0o644); err != nil {
			t.Fatal(err)
		}
		m, err := NewMatcher(root, ViewSpec{Views: []string{"fuzz"}})
		if err != nil {
			return
		}
		_ = m.Match(path)
	})
}
