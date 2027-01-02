package repo

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/view"
)

func TestSymlinkAndExecModeRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "target.txt", []byte("payload\n"))
	script := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, r, "links")

	forkDir, err := r.NewWorktree(ctx, "copy", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}

	link, err := os.Readlink(filepath.Join(forkDir, "link.txt"))
	if err != nil {
		t.Fatalf("symlink not materialized as a link: %v", err)
	}
	if link != "target.txt" {
		t.Fatalf("link target = %q", link)
	}

	fi, err := os.Stat(filepath.Join(forkDir, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o111 == 0 {
		t.Fatalf("executable bit lost: mode = %v", fi.Mode())
	}
}

func TestIgnoreFileExcludesPaths(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, ".furlignore", []byte("*.log\n!keep.log\n"))
	writeFile(t, dir, "app.log", []byte("noise"))
	writeFile(t, dir, "keep.log", []byte("wanted"))
	writeFile(t, dir, "main.go", []byte("package main\n"))

	mustCommit(t, r, "with ignore")
	entries, err := r.Tree(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, e := range entries {
		paths[e.Path] = true
	}
	if paths["app.log"] {
		t.Fatal("ignored file was tracked")
	}
	if !paths["keep.log"] || !paths["main.go"] || !paths[".furlignore"] {
		t.Fatalf("expected keep.log, main.go, .furlignore to be tracked: %v", paths)
	}
}

func TestSwitchRefusesDirtyTree(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("one\n"))
	mustCommit(t, r, "one")
	if err := r.CreateBranch(ctx, "other", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.Switch(ctx, "other", view.FullSpec()); err != nil {
		t.Fatalf("switch root to other: %v", err)
	}
	writeFile(t, dir, "a.txt", []byte("dirty\n"))
	if err := r.Switch(ctx, "main", view.FullSpec()); err == nil {
		t.Fatal("switch must refuse a dirty working tree")
	}
}

func TestDropRemovesCheckoutAndBranch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("one\n"))
	mustCommit(t, r, "one")

	forkDir, err := r.NewWorktree(ctx, "temp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(forkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Drop(ctx, "temp", true, false); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if _, err := os.Stat(forkDir); !os.IsNotExist(err) {
		t.Fatal("checkout directory should be gone")
	}
	branches, err := r.Branches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range branches {
		if b.Name == "temp" {
			t.Fatal("branch ref should have been deleted")
		}
	}
}

func TestShedForceDiscardsModifications(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.py", []byte("a\n"))
	writeFile(t, dir, "data/x.bin", []byte("payload"))
	mustCommit(t, r, "base")

	forkDir, err := r.NewWorktree(ctx, "sparse", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		t.Fatal(err)
	}
	sparse, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sparse.Close()

	if _, err := sparse.Fetch(ctx, "data/x.bin", false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, "data/x.bin", []byte("dirty"))
	if n, err := sparse.Evict(ctx, "data/x.bin", true); err != nil || n != 1 {
		t.Fatalf("forced shed: n=%d err=%v", n, err)
	}
}

func TestUnfurlNamedView(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, ".furl/views/code.view", []byte("src/**\n"))
	writeFile(t, dir, "src/a.py", []byte("a\n"))
	writeFile(t, dir, "data/x.bin", []byte("payload"))
	mustCommit(t, r, "base")

	// Start narrow (data only) and then hydrate the named code view.
	forkDir, err := r.NewWorktree(ctx, "narrow", "", view.ViewSpec{Include: []string{"data/**"}})
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer narrow.Close()

	if _, err := os.Stat(filepath.Join(forkDir, "src/a.py")); !os.IsNotExist(err) {
		t.Fatal("src/a.py should not be materialized yet")
	}
	if _, err := narrow.Fetch(ctx, "code", true); err != nil {
		t.Fatalf("unfurl named view: %v", err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, "src/a.py")); err != nil {
		t.Fatalf("named view did not materialize src/a.py: %v", err)
	}
}

func TestDiffBetweenRefsAndPathFilter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.py", []byte("one\n"))
	writeFile(t, dir, "docs/b.md", []byte("one\n"))
	first := mustCommit(t, r, "first")

	writeFile(t, dir, "src/a.py", []byte("two\n"))
	writeFile(t, dir, "docs/b.md", []byte("two\n"))
	second := mustCommit(t, r, "second")

	all, err := r.Diff(ctx, DiffOptions{From: first, To: second})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Files) != 2 {
		t.Fatalf("want 2 changed files, got %+v", all.Files)
	}

	filtered, err := r.Diff(ctx, DiffOptions{From: first, To: second, Paths: []string{"src/"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Files) != 1 || filtered.Files[0].Path != "src/a.py" {
		t.Fatalf("path filter failed: %+v", filtered.Files)
	}
}

func TestDiffPluginFailureFallsBackToBinary(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	binDir := filepath.Join(dir, "..", "plugins")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(binDir, "furl-diff-txt")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FURL_ALLOW_DIFF_PLUGINS", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	writeFile(t, dir, "notes.txt", []byte("one\n"))
	mustCommit(t, r, "base")
	writeFile(t, dir, "notes.txt", []byte("two\n"))

	report, err := r.Diff(ctx, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Files) != 1 {
		t.Fatalf("want 1 file, got %+v", report.Files)
	}
	if report.Files[0].Adapter != "binary" {
		t.Fatalf("adapter = %q, want binary fallback", report.Files[0].Adapter)
	}
	if report.Files[0].Warning == "" {
		t.Fatal("fallback should record a warning")
	}
}

func TestBinaryContentUsesBinaryAdapter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	blob := append([]byte{0, 1, 2, 3}, bytes.Repeat([]byte("x"), 100)...)
	writeFile(t, dir, "data.blob", blob)
	mustCommit(t, r, "blob")
	writeFile(t, dir, "data.blob", append(blob, 'y'))

	report, err := r.Diff(ctx, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Files) != 1 || report.Files[0].Adapter != "binary" {
		t.Fatalf("expected binary adapter, got %+v", report.Files)
	}
}

func TestTreeUnderPrefixAndRef(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.py", []byte("a\n"))
	writeFile(t, dir, "src/deep/b.py", []byte("b\n"))
	writeFile(t, dir, "docs/c.md", []byte("c\n"))
	first := mustCommit(t, r, "first")

	entries, err := r.Tree(ctx, "", "src/")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("prefix tree = %d entries", len(entries))
	}

	writeFile(t, dir, "src/new.py", []byte("n\n"))
	mustCommit(t, r, "second")

	old, err := r.Tree(ctx, first, "src/")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range old {
		if strings.HasSuffix(e.Path, "new.py") {
			t.Fatal("tree at an old ref leaked a newer file")
		}
	}
}

// Regression: the report described the resolved commit hash as the "from"
// side and put "HEAD" in "to", which reads backwards to anyone consuming
// `furl diff --json`.
func TestDiffReportLabels(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("one\n"))
	first := mustCommit(t, r, "first")
	writeFile(t, dir, "a.txt", []byte("two\n"))
	second := mustCommit(t, r, "second")
	writeFile(t, dir, "a.txt", []byte("three\n"))

	// HEAD vs working tree.
	report, err := r.Diff(ctx, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.From != "HEAD" || report.To != "working-tree" {
		t.Fatalf("default labels = %q -> %q", report.From, report.To)
	}

	// One explicit ref means "that ref vs the working tree".
	report, err = r.Diff(ctx, DiffOptions{From: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if report.From != "main" || report.To != "working-tree" {
		t.Fatalf("single-ref labels = %q -> %q", report.From, report.To)
	}

	// Two explicit refs are echoed verbatim, never resolved to hashes.
	report, err = r.Diff(ctx, DiffOptions{From: first, To: second})
	if err != nil {
		t.Fatal(err)
	}
	if report.From != first || report.To != second {
		t.Fatalf("two-ref labels = %q -> %q", report.From, report.To)
	}
}
func TestTrackedFilesOverrideIgnoreRulesInStatus(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "debug.log", []byte("tracked before ignore\n"))
	mustCommit(t, r, "track log")
	// A later ignore rule must not make an already-tracked file look deleted.
	writeFile(t, dir, ".furlignore", []byte("*.log\n"))
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range st.Changes {
		if c.Path == "debug.log" {
			t.Fatalf("tracked ignored file produced status change: %+v", st.Changes)
		}
	}
	writeFile(t, dir, "debug.log", []byte("edited tracked log\n"))
	st, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundModified := false
	for _, c := range st.Changes {
		if c.Path == "debug.log" && c.Status == StatusModified {
			foundModified = true
		}
	}
	if !foundModified {
		t.Fatalf("edited tracked ignored file status = %+v, want modified debug.log", st.Changes)
	}
}
