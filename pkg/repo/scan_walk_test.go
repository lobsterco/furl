package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
)

func collectWalkPaths(t *testing.T, w *scanWalker) ([]string, map[string]bool) {
	t.Helper()
	var paths []string
	ignored := map[string]bool{}
	for {
		fe, ok := w.Next()
		if !ok {
			if err := w.Err(); err != nil {
				t.Fatal(err)
			}
			break
		}
		paths = append(paths, fe.rel)
		ignored[fe.rel] = fe.ignored
	}
	return paths, ignored
}

func TestScanWalkerSortedOrderIgnoresAndSymlinks(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, root, "a-b.txt", []byte("1"))
	writeFile(t, root, "a.txt", []byte("2"))
	writeFile(t, root, "a0.txt", []byte("3"))
	writeFile(t, root, "z", []byte("4"))
	writeFile(t, root, "adir/x", []byte("5"))
	writeFile(t, root, "adir/deep/y", []byte("6"))
	writeFile(t, root, "a0dir/inner", []byte("7"))
	writeFile(t, root, ".furl/diff.toml", []byte("x"))
	writeFile(t, root, ".furl/views/dev.view", []byte("src/**\n"))
	writeFile(t, root, ".furl/cache/junk", []byte("x"))
	writeFile(t, root, ".furl/work/junk", []byte("x"))
	writeFile(t, root, ".git/HEAD", []byte("x"))
	writeFile(t, root, "ignored/bin", []byte("x"))
	writeFile(t, root, "node_modules/pkg.js", []byte("x"))
	writeFile(t, root, "x.log", []byte("x"))
	writeFile(t, root, "keep.log", []byte("x"))
	writeFile(t, root, ".furlignore", []byte("ignored/\nnode_modules/\n*.log\n!keep.log\n"))
	if err := os.Symlink("adir", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	ig, err := manifest.LoadIgnoreWithLocal(root, root)
	if err != nil {
		t.Fatal(err)
	}
	opts := scanWalkOptions{
		rootDir:         root,
		rootScope:       ig.RootScope(),
		matchesFilter:   func(string) bool { return true },
		filterAllowsDir: func(string) bool { return true },
	}
	paths, ignored := collectWalkPaths(t, newScanWalker(ctx, opts))
	want := []string{
		".furl/diff.toml",
		".furl/views/dev.view",
		".furlignore",
		"a-b.txt",
		"a.txt",
		"a0.txt",
		"a0dir/inner",
		"adir/deep/y",
		"adir/x",
		"keep.log",
		"link",
		"x.log",
		"z",
	}
	sort.Strings(want)
	if got := strings.Join(paths, "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("walker paths =\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	if !ignored["x.log"] {
		t.Fatal("x.log must be flagged ignored")
	}
	if ignored["keep.log"] {
		t.Fatal("keep.log must be re-included by !keep.log")
	}
	if ignored["link"] {
		t.Fatal("symlink link must not be ignored")
	}

	// An ignored directory that holds tracked paths is descended when the
	// parent manifest reports a descendant.
	opts.parentContainsDir = func(dir string) (bool, error) {
		return dir == "node_modules", nil
	}
	paths, ignored = collectWalkPaths(t, newScanWalker(ctx, opts))
	found := false
	for _, p := range paths {
		if p == "node_modules/pkg.js" {
			found = true
			if !ignored[p] {
				t.Fatal("tracked file in ignored dir must still be flagged ignored")
			}
		}
		if strings.HasPrefix(p, "ignored/") {
			t.Fatal("unrelated ignored directory should stay pruned")
		}
	}
	if !found {
		t.Fatal("parentContainsDir override did not descend node_modules")
	}

	// A filter prunes unrelated sibling directories.
	filteredOpts := opts
	filteredOpts.parentContainsDir = nil
	filteredOpts.pruneToFilters = true
	filteredOpts.matchesFilter = func(p string) bool { return strings.HasPrefix(p, "adir/") }
	filteredOpts.filterAllowsDir = func(dir string) bool { return dir == "adir" || strings.HasPrefix(dir, "adir/") }
	paths, _ = collectWalkPaths(t, newScanWalker(ctx, filteredOpts))
	if got, want := strings.Join(paths, ","), "adir/deep/y,adir/x"; got != want {
		t.Fatalf("filtered walker paths = %q, want %q", got, want)
	}

	// Cancellation stops the walker with context.Canceled.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	w := newScanWalker(canceled, opts)
	if _, ok := w.Next(); ok || !errors.Is(w.Err(), context.Canceled) {
		t.Fatalf("canceled walker: ok=%v err=%v, want context.Canceled", ok, w.Err())
	}
}

func TestFilterPathMayMatchRangeNeverMissesMatch(t *testing.T) {
	args := []string{"src", "src/", "src/a.txt", "*.txt", "**/*.txt", "src/**/*.go", "a?c", "data/sub/file.bin"}
	paths := []string{
		"", "a", "abc", "a/c", "data", "data/a", "data/sub", "data/sub/file.bin",
		"data/sub/file.bin/child", "data/sub/filex.bin", "src", "src/", "src/a.txt",
		"src/b.go", "src/deep/c.go", "src0", "t.txt", "x/src/a.txt",
	}
	for _, arg := range args {
		for _, p := range paths {
			if !pathMatchesArg(arg, p) {
				continue
			}
			for _, lo := range paths {
				if lo > p {
					continue
				}
				for _, hi := range paths {
					if hi < p {
						continue
					}
					if !filterPathMayMatchRange(arg, lo, hi) {
						t.Fatalf("filterPathMayMatchRange(%q,%q,%q) = false, but pathMatchesArg(%q,%q) = true", arg, lo, hi, arg, p)
					}
				}
			}
		}
	}
	if filterPathMayMatchRange("src", "data/a", "data/z") {
		t.Fatal("src filter should not intersect a data range")
	}
	if !filterPathMayMatchRange("src/a/**", "src", "src0") {
		t.Fatal("wildcard literal prefix should intersect spanning range")
	}
	if !filterPathMayMatchRange("**/*.go", "t", "z") {
		t.Fatal("leading-wildcard filter must conservatively match any range")
	}
}

func TestFilterPathsMayMatchRange(t *testing.T) {
	if !filterPathsMayMatchRange([]string{"data/**", "src/a.go"}, "src/a", "src/z") {
		t.Fatal("second filter must match range")
	}
	if filterPathsMayMatchRange([]string{"data/**", "src/a.go"}, "src/b", "src/z") {
		t.Fatal("no filter matches range")
	}
}
