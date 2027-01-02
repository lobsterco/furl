package repo

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/view"
)

func writeFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustCommit(t *testing.T, r *Repo, msg string) string {
	t.Helper()
	commit, err := r.Commit(context.Background(), msg, nil, false)
	if err != nil {
		t.Fatalf("commit %q: %v", msg, err)
	}
	return commit
}

func TestLocalRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/main.go", []byte("package main\n\nfunc main() {}\n"))
	writeFile(t, dir, "README.md", []byte("# demo\n"))

	res, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 2 {
		t.Fatalf("want 2 added files, got %+v", res.Changes)
	}

	mustCommit(t, r, "first")

	res, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("expected clean tree, got %+v", res.Changes)
	}

	log, err := r.Log(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 2 || log[0].Message != "first" || log[1].Message != "initial commit" {
		t.Fatalf("unexpected log: %+v", log)
	}

	// Modify, delete, and add in one commit.
	writeFile(t, dir, "src/main.go", []byte("package main\n\nfunc main() { println(1) }\n"))
	if err := os.Remove(filepath.Join(dir, "README.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "docs/guide.md", []byte("guide\n"))
	mustCommit(t, r, "second")

	entries, err := r.Tree(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, e := range entries {
		paths[e.Path] = true
	}
	if paths["README.md"] || !paths["docs/guide.md"] || !paths["src/main.go"] {
		t.Fatalf("unexpected tree: %v", paths)
	}
}

func TestSparseCommitCarryForward(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	big := bytes.Repeat([]byte("BIGDATA!"), 256*1024) // 2 MiB
	writeFile(t, dir, "src/a.py", []byte("print('one')\n"))
	writeFile(t, dir, "data/big.bin", big)
	mustCommit(t, r, "base")

	forkDir, err := r.NewWorktree(ctx, "sparse", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(forkDir, "data/big.bin")); !os.IsNotExist(err) {
		t.Fatalf("data/big.bin should not be materialized in the sparse checkout (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, "src/a.py")); err != nil {
		t.Fatalf("src/a.py should be materialized: %v", err)
	}

	sparse, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sparse.Close()

	writeFile(t, forkDir, "src/a.py", []byte("print('two')\n"))
	mustCommit(t, sparse, "edit only src")
	_ = sparse.Close()

	// Close the fork folder (keeping the branch ref) before switching home onto it.
	if _, err := r.Drop(ctx, "sparse", false, false); err != nil {
		t.Fatalf("close sparse fork: %v", err)
	}

	// Move the full checkout to the new commit and verify the untouched big
	// file survived the sparse commit.
	if err := r.Switch(ctx, "sparse", view.FullSpec()); err != nil {
		t.Fatal(err)
	}
	gotBig, err := os.ReadFile(filepath.Join(dir, "data/big.bin"))
	if err != nil {
		t.Fatalf("big file missing after sparse commit: %v", err)
	}
	if !bytes.Equal(gotBig, big) {
		t.Fatal("big file content changed across a sparse commit")
	}
	gotA, err := os.ReadFile(filepath.Join(dir, "src/a.py"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotA) != "print('two')\n" {
		t.Fatalf("src/a.py = %q", gotA)
	}
}

func TestSparseDeletedMaterializedIsDeleted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.py", []byte("a\n"))
	writeFile(t, dir, "data/big.bin", bytes.Repeat([]byte("x"), 4096))
	mustCommit(t, r, "base")

	forkDir, err := r.NewWorktree(ctx, "sparse", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(forkDir, "src/a.py")); err != nil {
		t.Fatal(err)
	}
	sparse, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sparse.Close()
	mustCommit(t, sparse, "delete src")

	entries, err := sparse.Tree(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, e := range entries {
		paths[e.Path] = true
	}
	if paths["src/a.py"] {
		t.Fatal("deleted materialized file must disappear from the manifest")
	}
	if !paths["data/big.bin"] {
		t.Fatal("unmaterialized file must be carried forward")
	}
}

func TestSparseCollisionGuard(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.py", []byte("a\n"))
	writeFile(t, dir, "data/big.bin", []byte("original"))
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

	writeFile(t, forkDir, "data/big.bin", []byte("clobber"))
	if _, err := sparse.Commit(ctx, "collide", nil, false); err == nil {
		t.Fatal("expected a collision error")
	}
	if _, err := sparse.Commit(ctx, "collide", nil, true); err != nil {
		t.Fatalf("override should succeed: %v", err)
	}
	tree, err := sparse.Tree(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var big *manifest.Entry
	for i := range tree {
		if tree[i].Path == "data/big.bin" {
			big = &tree[i]
			break
		}
	}
	if big == nil {
		t.Fatal("data/big.bin missing from tree after override")
	}
	got, err := sparse.ReadEntry(ctx, *big)
	if err != nil || string(got) != "clobber" {
		t.Fatalf("override did not commit local bytes: %q err=%v", got, err)
	}
}

func TestUnfurlAndShed(t *testing.T) {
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

	if n, err := sparse.Fetch(ctx, "data/x.bin", false); err != nil || n != 1 {
		t.Fatalf("unfurl: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(filepath.Join(forkDir, "data/x.bin"))
	if err != nil || string(got) != "payload" {
		t.Fatalf("unfurled content = %q err=%v", got, err)
	}

	writeFile(t, forkDir, "data/x.bin", []byte("modified"))
	if _, err := sparse.Evict(ctx, "data/x.bin", false); err == nil {
		t.Fatal("shed must refuse to drop a modified file")
	}

	writeFile(t, forkDir, "data/x.bin", []byte("payload"))
	if n, err := sparse.Evict(ctx, "data/x.bin", false); err != nil || n != 1 {
		t.Fatalf("shed: n=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, "data/x.bin")); !os.IsNotExist(err) {
		t.Fatal("shed file should be gone from disk")
	}

	entries, err := sparse.Tree(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Path == "data/x.bin" {
			found = true
		}
	}
	if !found {
		t.Fatal("shed file must remain in the commit")
	}
}

func TestForkReflinkIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	payload := bytes.Repeat([]byte("0123456789"), 100000)
	writeFile(t, dir, "data.bin", payload)
	mustCommit(t, r, "base")

	forkDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, forkDir, "data.bin", []byte("mutated"))

	original, err := os.ReadFile(filepath.Join(dir, "data.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, payload) {
		t.Fatal("mutating a fork corrupted the source checkout")
	}
}

func TestClonePushPull(t *testing.T) {
	ctx := context.Background()
	remote := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remote

	srcDir := t.TempDir()
	src, err := Init(srcDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	writeFile(t, srcDir, "src/app.go", []byte("package app\n"))
	writeFile(t, srcDir, "data/notes.txt", []byte("hello\n"))
	mustCommit(t, src, "first")
	if err := src.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	dstDir := t.TempDir()
	dst, err := Clone(ctx, remoteURI, dstDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	defer dst.Close()

	got, err := os.ReadFile(filepath.Join(dstDir, "src/app.go"))
	if err != nil || string(got) != "package app\n" {
		t.Fatalf("cloned content = %q err=%v", got, err)
	}

	// Second client commits and pushes; first client fast-forwards.
	writeFile(t, dstDir, "src/app.go", []byte("package app\n\nfunc Run() {}\n"))
	mustCommit(t, dst, "run")
	if err := dst.Push(ctx); err != nil {
		t.Fatalf("second push: %v", err)
	}
	if _, err := src.Pull(ctx); err != nil {
		t.Fatalf("pull: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(srcDir, "src/app.go"))
	if err != nil || !strings.Contains(string(got), "func Run()") {
		t.Fatalf("after pull content = %q err=%v", got, err)
	}

	// Divergence is rejected rather than silently clobbering.
	writeFile(t, srcDir, "data/notes.txt", []byte("local change\n"))
	mustCommit(t, src, "local")
	writeFile(t, dstDir, "data/notes.txt", []byte("remote change\n"))
	mustCommit(t, dst, "remote")
	if err := dst.Push(ctx); err != nil {
		t.Fatalf("remote push: %v", err)
	}
	err = src.Push(ctx)
	if err == nil || !strings.Contains(err.Error(), "pull") {
		t.Fatalf("expected non-fast-forward rejection, got %v", err)
	}
}

func TestDiffWorkingTreeAndStat(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/a.py", []byte("line one\nline two\n"))
	mustCommit(t, r, "base")

	writeFile(t, dir, "src/a.py", []byte("line one\nline two changed\n"))

	report, err := r.Diff(ctx, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Files) != 1 || report.Files[0].Path != "src/a.py" {
		t.Fatalf("unexpected report: %+v", report.Files)
	}
	if report.Files[0].Adapter != "text" {
		t.Fatalf("adapter = %q", report.Files[0].Adapter)
	}

	stat, err := r.Diff(ctx, DiffOptions{Stat: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(stat.Files) != 1 || len(stat.Files[0].Sections) != 0 {
		t.Fatalf("stat diff should carry no sections: %+v", stat.Files)
	}
}

func TestDiffWorkingTreeAddedDeletedAndMode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "keep.txt", []byte("keep\n"))
	writeFile(t, dir, "delete.txt", []byte("gone\n"))
	writeFile(t, dir, "mod.txt", []byte("before\n"))
	writeFile(t, dir, "mode.txt", []byte("same\n"))
	mustCommit(t, r, "base")
	clean, err := r.Diff(ctx, DiffOptions{Stat: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.Files) != 0 {
		t.Fatalf("clean working-tree diff = %+v, want empty", clean.Files)
	}

	if err := os.Remove(filepath.Join(dir, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "mod.txt", []byte("after\n"))
	if err := os.Chmod(filepath.Join(dir, "mode.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "new.txt", []byte("new\n"))

	stat, err := r.Diff(ctx, DiffOptions{Stat: true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range stat.Files {
		got[f.Path] = f.Status
	}
	want := map[string]string{
		"delete.txt": "deleted",
		"mode.txt":   "modified",
		"mod.txt":    "modified",
		"new.txt":    "added",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("working-tree stat diff = %v, want %v", got, want)
	}
}

func TestScanCapturedFileChangesMatchDirectDiff(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "keep.txt", []byte("keep\n"))
	writeFile(t, dir, "delete.txt", []byte("gone\n"))
	writeFile(t, dir, "mod.txt", []byte("before\n"))
	writeFile(t, dir, "mode.txt", []byte("same\n"))
	writeFile(t, dir, "link-target.txt", []byte("target\n"))
	if err := os.Symlink("link-target.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, r, "base")
	head, headHash, err := r.manifestAndHash(ctx, r.Info.Head)
	if err != nil {
		t.Fatal(err)
	}
	fromEntries, err := manifest.EntriesSealed(ctx, r.Content, head, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	_ = headHash

	if err := os.Remove(filepath.Join(dir, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "mod.txt", []byte("after\n"))
	if err := os.Chmod(filepath.Join(dir, "mode.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "new.txt", []byte("new\n"))
	if err := os.Remove(filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("new.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	res, err := r.scan(ctx, nil, nil, true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	want, err := manifest.DiffEntries(fromEntries, res.entries)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.fileChanges, want) {
		t.Fatalf("captured fileChanges mismatch:\ngot  %+v\nwant %+v", res.fileChanges, want)
	}
}

func TestDiffUnknownRef(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, err = r.Diff(context.Background(), DiffOptions{From: "does-not-exist"})
	if err == nil || !errors.Is(err, err) {
		if err == nil {
			t.Fatal("expected an error for an unknown ref")
		}
	}
}

// Regression: `status` populates the stat cache without staging chunk bytes.
// A following `commit` must not trust that cache blindly and produce a commit
// whose chunks do not exist.
func TestStatusThenCommitStagesChunks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	payload := bytes.Repeat([]byte("payload-"), 40000)
	writeFile(t, dir, "data/blob.bin", payload)

	if _, err := r.Status(ctx); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, r, "after status")

	forkDir, err := r.NewWorktree(ctx, "full", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(forkDir, "data/blob.bin"))
	if err != nil {
		t.Fatalf("materializing a post-status commit failed: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("materialized bytes differ")
	}
}

func TestFetchRefusesExistingLocalFileUnlessForced(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "src/a.txt", []byte("a\n"))
	writeFile(t, dir, "weights/model.bin", []byte("remote-bytes"))
	mustCommit(t, r, "base")
	forkDir, err := r.NewWorktree(ctx, "sparse-fetch", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		t.Fatal(err)
	}
	sparse, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sparse.Close()
	writeFile(t, forkDir, "weights/model.bin", []byte("local-mine"))
	if _, err := sparse.Fetch(ctx, "weights/model.bin", false); err == nil || !strings.Contains(err.Error(), "weights/model.bin") {
		t.Fatalf("fetch over existing file error = %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(forkDir, "weights/model.bin"))
	if string(got) != "local-mine" {
		t.Fatalf("fetch overwrote local file despite error: %q", got)
	}
	if n, err := sparse.FetchWithOptions(ctx, "weights/model.bin", false, true); err != nil || n != 1 {
		t.Fatalf("forced fetch: n=%d err=%v", n, err)
	}
	got, _ = os.ReadFile(filepath.Join(forkDir, "weights/model.bin"))
	if string(got) != "remote-bytes" {
		t.Fatalf("forced fetch content = %q", got)
	}
}

func TestEvictAndRemoveValidateBeforeMutating(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "d/a.txt", []byte("a\n"))
	writeFile(t, dir, "d/b.txt", []byte("b\n"))
	mustCommit(t, r, "base")

	writeFile(t, dir, "d/b.txt", []byte("modified-b\n"))
	if _, err := r.Remove(ctx, "d", false); err == nil || !strings.Contains(err.Error(), "d/b.txt") {
		t.Fatalf("remove dirty error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "d/a.txt")); err != nil {
		t.Fatalf("remove mutated clean sibling before failing: %v", err)
	}
	if _, err := r.Evict(ctx, "d/**", false); err == nil || !strings.Contains(err.Error(), "d/b.txt") {
		t.Fatalf("evict dirty error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "d/a.txt")); err != nil {
		t.Fatalf("evict mutated clean sibling before failing: %v", err)
	}
}
