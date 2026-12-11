package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/view"
)

func TestBringReportApplyAndSnapLinksParents(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "shared.py", []byte("v1\n"))
	writeFile(t, dir, "ours.py", []byte("ours-v1\n"))
	writeFile(t, dir, "theirs.py", []byte("theirs-v1\n"))
	baseSnap := mustSnap(t, r, "base")

	// Fork exp-1 and make one non-overlapping edit + one conflicting edit.
	expDir, err := r.Fork(ctx, "exp-1", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "shared.py", []byte("v2-from-exp\n"))
	writeFile(t, expDir, "theirs.py", []byte("theirs-v2\n"))
	writeFile(t, expDir, "added.py", []byte("new-from-exp\n"))
	expSnap := mustSnap(t, exp, "exp changes")

	// Advance main with an independent edit + a conflicting edit on shared.py.
	writeFile(t, dir, "shared.py", []byte("v2-from-main\n"))
	writeFile(t, dir, "ours.py", []byte("ours-v2\n"))
	mainSnap := mustSnap(t, r, "main changes")

	// Dry-run bring inspects without mutating disk or linking exp-1.
	dry, err := r.Merge(ctx, MergeOptions{Ref: "exp-1", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Base != baseSnap || dry.Ours != mainSnap || dry.Theirs != expSnap {
		t.Fatalf("unexpected dry-run hashes: %+v", dry)
	}
	if dry.Linked {
		t.Fatal("dry-run must not link pending parent")
	}
	if dry.OursOnly != 1 || len(dry.Incoming) != 2 || len(dry.Conflicts) != 1 || dry.Conflicts[0].Path != "shared.py" {
		t.Fatalf("unexpected dry-run buckets: %+v", dry)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "added.py")); !os.IsNotExist(statErr) {
		t.Fatal("dry-run must not write files")
	}

	// Bring --incoming copies clean incoming files, stages clean base/theirs
	// copies for shared.py, and links exp-1.
	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp-1", Incoming: true})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Linked || len(r.Info.Merging) != 1 {
		t.Fatalf("expected exp-1 to be linked: %+v", rep)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "added.py")); err != nil || string(got) != "new-from-exp\n" {
		t.Fatalf("incoming added.py = %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "theirs.py")); err != nil || string(got) != "theirs-v2\n" {
		t.Fatalf("incoming theirs.py = %q err=%v", got, err)
	}
	// Working tree copy of conflicted shared.py stays clean (no <<< markers).
	if got, err := os.ReadFile(filepath.Join(dir, "shared.py")); err != nil || string(got) != "v2-from-main\n" {
		t.Fatalf("conflicted file was corrupted: %q", got)
	}
	if rep.Conflicts[0].BaseFile == "" || rep.Conflicts[0].TheirsFile == "" {
		t.Fatalf("expected clean base/theirs conflict copies: %+v", rep.Conflicts[0])
	}
	if got, err := os.ReadFile(rep.Conflicts[0].BaseFile); err != nil || string(got) != "v1\n" {
		t.Fatalf("base copy = %q err=%v", got, err)
	}
	if got, err := os.ReadFile(rep.Conflicts[0].TheirsFile); err != nil || string(got) != "v2-from-exp\n" {
		t.Fatalf("theirs copy = %q err=%v", got, err)
	}

	// Synthesize a brand-new resolution for shared.py and snap.
	writeFile(t, dir, "shared.py", []byte("synthesized-v3\n"))
	combinedSnap := mustSnap(t, r, "combine exp-1")

	snapObj, err := manifest.ReadSnapshot(ctx, r.Content, combinedSnap)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapObj.Parents) != 2 || snapObj.Parents[0] != mainSnap || snapObj.Parents[1] != expSnap {
		t.Fatalf("snap parents = %v, want [%s %s]", snapObj.Parents, mainSnap, expSnap)
	}
	if len(r.Info.Merging) != 0 {
		t.Fatalf("snap should clear pending brings: %+v", r.Info.Merging)
	}

	// Future bring of exp-1 sees it is already incorporated (base == expSnap).
	again, err := r.Merge(ctx, MergeOptions{Ref: "exp-1", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if again.Base != expSnap || len(again.Incoming) != 0 || len(again.Conflicts) != 0 {
		t.Fatalf("already-incorporated bring should be empty: %+v", again)
	}
}

func TestBringClearAndAllAndRemoteReconcile(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")

	srcDir := t.TempDir()
	src, err := Init(srcDir, remote, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "a.py", []byte("base\n"))
	mustSnap(t, src, "base")
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}

	dstDir := t.TempDir()
	dst, err := Clone(ctx, remote, dstDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	// Diverge both clients on main.
	writeFile(t, dstDir, "a.py", []byte("from-dst\n"))
	mustSnap(t, dst, "dst commit")
	if err := dst.Push(ctx); err != nil {
		t.Fatal(err)
	}

	writeFile(t, srcDir, "b.py", []byte("from-src\n"))
	mustSnap(t, src, "src commit")
	if err := src.Push(ctx); err == nil {
		t.Fatal("push must reject divergence")
	}

	// Pull fails without clobbering local ref, then `bring remote/main --incoming` + snap lets push succeed.
	if _, err := src.Pull(ctx); err == nil || !strings.Contains(err.Error(), "merge remote/main") {
		t.Fatalf("expected divergence hint, got %v", err)
	}
	if _, err := src.Merge(ctx, MergeOptions{Ref: "remote/main", Incoming: true}); err != nil {
		t.Fatalf("bring remote/main: %v", err)
	}
	// Verify clear works, then re-link and snap.
	if n, err := src.ClearMerge("remote/main"); err != nil || n != 1 {
		t.Fatalf("clear bring: n=%d err=%v", n, err)
	}
	if _, err := src.Merge(ctx, MergeOptions{Ref: "remote/main", Incoming: true}); err != nil {
		t.Fatal(err)
	}
	mustSnap(t, src, "reconcile with remote/main")
	if err := src.Push(ctx); err != nil {
		t.Fatalf("push after bring + snap should fast-forward cleanly: %v", err)
	}

	// Fork try-1, change a.py, then bring try-1 --all back onto main.
	tryDir, err := src.Fork(ctx, "try-1", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	tryRepo, err := Open(tryDir)
	if err != nil {
		t.Fatal(err)
	}
	defer tryRepo.Close()
	writeFile(t, tryDir, "a.py", []byte("winning-experiment\n"))
	mustSnap(t, tryRepo, "try-1 win")

	if _, err := src.Merge(ctx, MergeOptions{Ref: "try-1", All: true}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(srcDir, "a.py"))
	if err != nil || string(got) != "winning-experiment\n" {
		t.Fatalf("bring --all a.py = %q err=%v", got, err)
	}
	mustSnap(t, src, "land try-1")
}

func TestDefaultViewAndEnsureCheckout(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")

	srcDir := t.TempDir()
	src, err := Init(srcDir, remote, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	writeFile(t, srcDir, ".furl/views/default.view", []byte("src/**\n"))
	writeFile(t, srcDir, "src/app.py", []byte("print('hi')\n"))
	writeFile(t, srcDir, "weights/huge.bin", []byte("0123456789"))
	mustSnap(t, src, "with default view")
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Create a remote-only branch feature/r1 and push it.
	featDir, err := src.Fork(ctx, "feature/r1", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	feat, err := Open(featDir)
	if err != nil {
		t.Fatal(err)
	}
	defer feat.Close()
	writeFile(t, featDir, "src/feat.py", []byte("feat\n"))
	mustSnap(t, feat, "feat commit")
	if err := feat.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Clone with unspecified ViewSpec -> automatically applies default.view!
	cloneDir := t.TempDir()
	cloned, err := Clone(ctx, remote, cloneDir, "main", view.ViewSpec{}, "", false, false)
	if err != nil {
		t.Fatalf("clone with default.view: %v", err)
	}
	defer cloned.Close()

	if _, err := os.Stat(filepath.Join(cloneDir, "src/app.py")); err != nil {
		t.Fatalf("default.view should materialize src/app.py: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cloneDir, "weights/huge.bin")); !os.IsNotExist(err) {
		t.Fatal("default.view must exclude weights/huge.bin on clone")
	}

	// UnfurlFull expands to everything.
	if n, err := cloned.FetchFull(ctx); err != nil || n < 1 {
		t.Fatalf("UnfurlFull: n=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(cloneDir, "weights/huge.bin")); err != nil {
		t.Fatalf("UnfurlFull should materialize weights/huge.bin: %v", err)
	}

	// EnsureCheckout lazily fetches remote-only branch `feature/r1` using default.view!
	cdDir, err := cloned.EnsureCheckout(ctx, "feature/r1", view.ViewSpec{})
	if err != nil {
		t.Fatalf("EnsureCheckout remote branch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cdDir, "src/feat.py")); err != nil {
		t.Fatalf("lazy checkout missing src/feat.py: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cdDir, "weights/huge.bin")); !os.IsNotExist(err) {
		t.Fatal("lazy checkout should apply default.view and exclude weights/huge.bin")
	}

	// Calling EnsureCheckout again returns the exact same directory.
	cdDir2, err := cloned.EnsureCheckout(ctx, "feature/r1", view.ViewSpec{})
	if err != nil || cdDir2 != cdDir {
		t.Fatalf("EnsureCheckout repeat = %q, want %q (err=%v)", cdDir2, cdDir, err)
	}

	// Empty branch returns primary repo root.
	rootDir, err := cloned.EnsureCheckout(ctx, "", view.ViewSpec{})
	if err != nil || !samePath(rootDir, cloneDir) {
		t.Fatalf("EnsureCheckout empty = %q, want %q", rootDir, cloneDir)
	}
}

func TestOneBranchOneDirDetachedHeadAndDropWithoutFolder(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, remote, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("v1\n"))
	s1 := mustSnap(t, r, "v1")
	writeFile(t, dir, "a.txt", []byte("v2\n"))
	mustSnap(t, r, "v2")

	// Open exp-1 in a fork folder -> switching home onto exp-1 must be refused!
	if _, err := r.Fork(ctx, "exp-1", "", "", false, view.FullSpec()); err != nil {
		t.Fatal(err)
	}
	if err := r.Switch(ctx, "exp-1", view.FullSpec()); err == nil || !strings.Contains(err.Error(), "already open") {
		t.Fatalf("expected 1-branch-1-dir refusal, got: %v", err)
	}

	// Drop the fork folder (keep branch ref), then drop -D even with no folder left.
	if _, err := r.Drop(ctx, "exp-1", false, false); err != nil {
		t.Fatalf("drop folder: %v", err)
	}
	if _, err := r.Drop(ctx, "exp-1", true, false); err != nil {
		t.Fatalf("drop -D without folder should delete branch ref: %v", err)
	}

	// Switch to raw snapshot hash -> detached status + Push refused!
	if err := r.Switch(ctx, s1, view.FullSpec()); err != nil {
		t.Fatalf("switch to snapshot hash: %v", err)
	}
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Detached || st.Branch != "" {
		t.Fatalf("expected detached status, got %+v", st)
	}
	if err := r.Push(ctx); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("push on detached checkout must fail, got: %v", err)
	}
}

func TestRemoteOnlyRMAndListFiles(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")
	srcDir := t.TempDir()
	src, err := Init(srcDir, remote, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	writeFile(t, srcDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, srcDir, "src/app.py", []byte("print(1)\n"))
	writeFile(t, srcDir, "weights/old.bin", []byte("8GB-pretend-weights"))
	writeFile(t, srcDir, "weights/new.bin", []byte("keep-these-weights"))
	mustSnap(t, src, "seed")
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}

	cloneDir := t.TempDir()
	cloned, err := Clone(ctx, remote, cloneDir, "main", view.ViewSpec{}, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cloned.Close()

	// ListFiles tags src/app.py as [local] and weights/* as [remote].
	files, err := cloned.ListFiles(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	localMap := map[string]bool{}
	for _, f := range files {
		localMap[f.Path] = f.Local
	}
	if !localMap["src/app.py"] || localMap["weights/old.bin"] || localMap["weights/new.bin"] {
		t.Fatalf("unexpected local/remote tags: %+v", localMap)
	}

	// Remove unmaterialized remote file with zero downloads!
	if n, err := cloned.Remove(ctx, "weights/old.bin", false); err != nil || n != 1 {
		t.Fatalf("Remove remote-only file: n=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(cloneDir, "weights/old.bin")); !os.IsNotExist(err) {
		t.Fatal("Remove should not download the remote file")
	}
	st, err := cloned.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 1 || st.Changes[0].Path != "weights/old.bin" || st.Changes[0].Status != StatusDeleted {
		t.Fatalf("expected weights/old.bin deleted in status, got %+v", st.Changes)
	}
	mustSnap(t, cloned, "drop old weights")

	// Verify old.bin is gone from the manifest while new.bin survived untouched.
	afterFiles, err := cloned.ListFiles(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range afterFiles {
		seen[f.Path] = true
	}
	if seen["weights/old.bin"] || !seen["weights/new.bin"] || !seen["src/app.py"] {
		t.Fatalf("unexpected files after remote-only rm: %+v", seen)
	}
}
