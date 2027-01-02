package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/view"
)

func TestMergeConflictLifecycle(t *testing.T) {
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
	baseCommit := mustCommit(t, r, "base")

	// Fork exp-1 and make one non-overlapping edit + one conflicting edit.
	expDir, err := r.NewWorktree(ctx, "exp-1", "", view.FullSpec())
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
	expCommit := mustCommit(t, exp, "exp changes")

	// Advance main with an independent edit + a conflicting edit on shared.py.
	writeFile(t, dir, "shared.py", []byte("v2-from-main\n"))
	writeFile(t, dir, "ours.py", []byte("ours-v2\n"))
	mainCommit := mustCommit(t, r, "main changes")

	// Dry-run inspects without mutating disk, persisting state, or committing.
	dry, err := r.Merge(ctx, MergeOptions{Ref: "exp-1", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Base != baseCommit || dry.Ours != mainCommit || dry.Theirs != expCommit {
		t.Fatalf("unexpected dry-run hashes: %+v", dry)
	}
	if dry.Pending || dry.Committed || r.Info.PendingMerge != nil || r.Info.Head != mainCommit {
		t.Fatalf("dry-run must not persist/commit: report=%+v pending=%+v", dry, r.Info.PendingMerge)
	}
	if dry.OursOnly != 1 || len(dry.Incoming) != 2 || len(dry.Conflicts) != 1 || dry.Conflicts[0].Path != "shared.py" {
		t.Fatalf("unexpected dry-run buckets: %+v", dry)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "added.py")); !os.IsNotExist(statErr) {
		t.Fatal("dry-run must not write files")
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".furl", "merge")); !os.IsNotExist(statErr) {
		t.Fatal("dry-run must not write .furl/merge")
	}

	// Dirty working tree blocks real merge before any writes, while dry-run
	// remains read-only and allowed.
	writeFile(t, dir, "ours.py", []byte("dirty-local-edit\n"))
	if _, err := r.Merge(ctx, MergeOptions{Ref: "exp-1", DryRun: true}); err != nil {
		t.Fatalf("dry-run should work on a dirty tree: %v", err)
	}
	if _, err := r.Merge(ctx, MergeOptions{Ref: "exp-1"}); err == nil || !strings.Contains(err.Error(), "clean working tree") {
		t.Fatalf("expected clean-tree refusal, got %v", err)
	}
	if r.Info.PendingMerge != nil || r.Info.Head != mainCommit {
		t.Fatal("dirty-tree refusal must not persist state or move HEAD")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "added.py")); !os.IsNotExist(statErr) {
		t.Fatal("dirty-tree refusal must not apply incoming files")
	}
	writeFile(t, dir, "ours.py", []byte("ours-v2\n"))

	// Conflicted merge applies clean incoming files, leaves conflicts at ours,
	// writes clean base/theirs copies, and persists pending state.
	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Pending || rep.Committed || rep.Commit != "" {
		t.Fatalf("expected pending conflicted merge: %+v", rep)
	}
	if r.Info.PendingMerge == nil || r.Info.PendingMerge.Ref != "exp-1" || len(r.Info.PendingMerge.Conflicts) != 1 {
		t.Fatalf("unexpected pending merge state: %+v", r.Info.PendingMerge)
	}
	if len(r.Info.Merging) != 0 || r.Info.Head != mainCommit {
		t.Fatalf("pending merge must not link legacy parents or move HEAD: merging=%+v head=%s", r.Info.Merging, r.Info.Head)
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

	// Status exposes the pending merge and derives edited state from disk.
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Merge == nil || st.Merge.Ref != "exp-1" || st.Merge.Remaining != 1 || len(st.Merge.Conflicts) != 1 {
		t.Fatalf("unexpected status merge info: %+v", st.Merge)
	}
	sc := st.Merge.Conflicts[0]
	if sc.Path != "shared.py" || sc.Resolved || sc.Edited || sc.BaseFile != rep.Conflicts[0].BaseFile || sc.TheirsFile != rep.Conflicts[0].TheirsFile {
		t.Fatalf("unexpected status conflict entry: %+v", sc)
	}
	if len(st.Merging) != 1 || st.Merging[0].Ref != "exp-1" {
		t.Fatalf("status should retain legacy-shaped merging link: %+v", st.Merging)
	}
	writeFile(t, dir, "shared.py", []byte("synthesized-v3\n"))
	st, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Merge == nil || st.Merge.Conflicts[0].Resolved || !st.Merge.Conflicts[0].Edited || st.Merge.Remaining != 1 {
		t.Fatalf("edited conflict should be detected as unresolved+edited: %+v", st.Merge)
	}

	// Other mutations are blocked while the merge is pending; reads and other
	// branch checkouts remain usable.
	if _, err := r.Commit(ctx, "should fail", nil, false); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("commit during merge must fail, got %v", err)
	}
	if _, err := r.Fetch(ctx, "weights/x", false); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("fetch during merge must fail, got %v", err)
	}
	if _, err := r.FetchFull(ctx); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("fetch --all-paths during merge must fail, got %v", err)
	}
	if _, err := r.Evict(ctx, "shared.py", false); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("evict during merge must fail, got %v", err)
	}
	if _, err := r.Remove(ctx, "shared.py", false); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("rm during merge must fail, got %v", err)
	}
	if _, err := r.Reset(ctx, "HEAD", false, true); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("reset during merge must fail, got %v", err)
	}
	if err := r.Switch(ctx, "exp-1", view.FullSpec()); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("switch during merge must fail, got %v", err)
	}
	if _, err := r.NewWorktree(ctx, "blocked-branch", "", view.FullSpec()); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("branch new during merge must fail, got %v", err)
	}
	if _, err := r.Drop(ctx, "exp-1", false, false); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("branch rm during merge must fail, got %v", err)
	}
	if _, err := r.Merge(ctx, MergeOptions{Ref: "exp-1"}); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("second merge during merge must fail, got %v", err)
	}
	if err := r.Push(ctx); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("push during merge must fail, got %v", err)
	}
	if _, err := r.Pull(ctx); err == nil || !strings.Contains(err.Error(), "merging") {
		t.Fatalf("pull during merge must fail, got %v", err)
	}
	// The exp-1 checkout on a different branch is still fully usable.
	writeFile(t, expDir, "exp-during-merge.py", []byte("ok\n"))
	if _, err := exp.Commit(ctx, "exp progress while main is merging", nil, false); err != nil {
		t.Fatalf("other branch commit during main merge should work: %v", err)
	}

	// Resolution rejects unmatched paths, then accepts edited bytes and
	// auto-commits the last conflict.
	if _, err := r.ResolveMerge(ctx, []string{"nope.py"}); err == nil || !strings.Contains(err.Error(), "no unresolved conflict") {
		t.Fatalf("expected unmatched resolve error, got %v", err)
	}
	if r.Info.PendingMerge == nil || r.Info.PendingMerge.Conflicts[0].Resolved {
		t.Fatal("failed resolve must not mark conflicts resolved")
	}
	resRep, err := r.ResolveMerge(ctx, []string{"shared.py"})
	if err != nil {
		t.Fatal(err)
	}
	if !resRep.Committed || resRep.Commit == "" || len(resRep.Remaining) != 0 || len(resRep.Resolved) != 1 {
		t.Fatalf("unexpected resolve report: %+v", resRep)
	}
	combinedCommit := r.Info.Head
	if combinedCommit != resRep.Commit {
		t.Fatalf("HEAD = %s, want commit %s", combinedCommit, resRep.Commit)
	}
	if r.Info.PendingMerge != nil || len(r.Info.Merging) != 0 {
		t.Fatalf("finalized merge must clear pending state: merge=%+v merging=%+v", r.Info.PendingMerge, r.Info.Merging)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".furl", "merge")); !os.IsNotExist(statErr) {
		t.Fatal("finalized merge must remove .furl/merge")
	}
	commitObj, err := manifest.ReadCommit(ctx, r.Content, combinedCommit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != mainCommit || commitObj.Parents[1] != expCommit {
		t.Fatalf("merge parents = %v, want [%s %s]", commitObj.Parents, mainCommit, expCommit)
	}
	if commitObj.Message != "Merge exp-1" {
		t.Fatalf("merge message = %q", commitObj.Message)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "shared.py")); err != nil || string(got) != "synthesized-v3\n" {
		t.Fatalf("resolved shared.py = %q err=%v", got, err)
	}
	st, err = r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Merge != nil || len(st.Merging) != 0 || len(st.Changes) != 0 {
		t.Fatalf("status after merge commit should be clean: %+v", st)
	}

	// Future merge of the merged commit sees it is already incorporated
	// (base == theirs). exp-1 itself advanced with an unrelated commit above,
	// so it still has one incoming commit to merge.
	again, err := r.Merge(ctx, MergeOptions{Ref: expCommit, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if again.Base != expCommit || len(again.Incoming) != 0 || len(again.Conflicts) != 0 || again.Pending || again.Committed {
		t.Fatalf("already-incorporated merge should be empty: %+v", again)
	}
	noop, err := r.Merge(ctx, MergeOptions{Ref: expCommit})
	if err != nil {
		t.Fatal(err)
	}
	if noop.Committed || r.Info.Head != combinedCommit {
		t.Fatalf("already-incorporated merge must not commit: %+v", noop)
	}
}

func TestMergeAbortKeepOursAndRetry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	writeFile(t, dir, "del.txt", []byte("delete-me\n"))
	writeFile(t, dir, "mod.txt", []byte("mod-base\n"))
	writeFile(t, dir, "keep.txt", []byte("keep\n"))
	mustCommit(t, r, "base")

	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "a.txt", []byte("theirs\n"))
	_ = os.Remove(filepath.Join(expDir, "del.txt"))
	writeFile(t, expDir, "mod.txt", []byte("mod-theirs\n"))
	writeFile(t, expDir, "new.txt", []byte("new-from-exp\n"))
	expCommit := mustCommit(t, exp, "exp changes")

	writeFile(t, dir, "a.txt", []byte("ours\n"))
	mainCommit := mustCommit(t, r, "main changes")

	// Abort with no pending merge is an error.
	if _, err := r.AbortMerge(ctx); err == nil || !strings.Contains(err.Error(), "no merge in progress") {
		t.Fatalf("expected no-merge abort error, got %v", err)
	}

	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Pending || len(rep.Conflicts) != 1 {
		t.Fatalf("expected pending conflict: %+v", rep)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "new.txt")); string(got) != "new-from-exp\n" {
		t.Fatalf("incoming new.txt = %q", got)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "del.txt")); !os.IsNotExist(statErr) {
		t.Fatal("incoming deletion of del.txt was not applied")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "mod.txt")); string(got) != "mod-theirs\n" {
		t.Fatalf("incoming modification mod.txt = %q", got)
	}
	// User work-in-progress edit plus an unrelated edit; abort must restore the
	// merge-touched conflict/incoming paths and leave unrelated edits alone.
	writeFile(t, dir, "a.txt", []byte("wip-resolution\n"))
	writeFile(t, dir, "unrelated.txt", []byte("user scratch\n"))
	abortRep, err := r.AbortMerge(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if abortRep.Ref != "exp" {
		t.Fatalf("abort report ref = %q", abortRep.Ref)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "ours\n" {
		t.Fatalf("abort must restore a.txt to ours, got %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "del.txt")); string(got) != "delete-me\n" {
		t.Fatalf("abort must restore incoming-deleted del.txt, got %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "mod.txt")); string(got) != "mod-base\n" {
		t.Fatalf("abort must restore incoming-modified mod.txt, got %q", got)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(statErr) {
		t.Fatal("abort must remove incoming-added new.txt")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "unrelated.txt")); string(got) != "user scratch\n" {
		t.Fatal("abort must leave unrelated files alone")
	}
	if r.Info.PendingMerge != nil || r.Info.Head != mainCommit {
		t.Fatalf("abort must clear pending state and keep HEAD (%s vs %s)", r.Info.Head, mainCommit)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".furl", "merge")); !os.IsNotExist(statErr) {
		t.Fatal("abort must remove .furl/merge")
	}
	_ = os.Remove(filepath.Join(dir, "unrelated.txt"))

	// Merge again and keep ours for the conflict without editing it; the merge
	// still auto-commits incoming new.txt and records both parents.
	rep, err = r.Merge(ctx, MergeOptions{Ref: "exp", Message: "land exp"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Pending {
		t.Fatalf("expected pending conflict: %+v", rep)
	}
	resRep, err := r.ResolveMerge(ctx, nil) // accept all remaining
	if err != nil {
		t.Fatal(err)
	}
	if !resRep.Committed || resRep.Message != "land exp" {
		t.Fatalf("resolve-all should auto-commit with custom message: %+v", resRep)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "ours\n" {
		t.Fatalf("keeping ours should leave a.txt=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "new.txt")); string(got) != "new-from-exp\n" {
		t.Fatalf("incoming new.txt after resolve = %q", got)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "del.txt")); !os.IsNotExist(statErr) {
		t.Fatal("incoming deletion of del.txt should be part of resolved merge")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "mod.txt")); string(got) != "mod-theirs\n" {
		t.Fatalf("incoming mod.txt after resolve = %q", got)
	}
	commitObj, err := manifest.ReadCommit(ctx, r.Content, r.Info.Head)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != mainCommit || commitObj.Parents[1] != expCommit {
		t.Fatalf("merge parents = %v", commitObj.Parents)
	}
	if commitObj.Message != "land exp" {
		t.Fatalf("merge message = %q", commitObj.Message)
	}
}

func TestMergeFileDirectoryTransitions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a/b.txt", []byte("base-dir\n"))
	writeFile(t, dir, "c", []byte("base-file\n"))
	mustCommit(t, r, "base")

	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	// dir -> file
	if err := os.RemoveAll(filepath.Join(expDir, "a")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, expDir, "a", []byte("file-from-exp\n"))
	// file -> dir
	if err := os.Remove(filepath.Join(expDir, "c")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, expDir, "c/d.txt", []byte("nested-from-exp\n"))
	mustCommit(t, exp, "exp type transitions")

	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp"})
	if err != nil {
		t.Fatalf("merge exp: %v", err)
	}
	if !rep.Committed || rep.Pending {
		t.Fatalf("expected clean auto-commit: %+v", rep)
	}
	gotA, err := os.ReadFile(filepath.Join(dir, "a"))
	if err != nil || string(gotA) != "file-from-exp\n" {
		t.Fatalf("dir->file merge left a = %q err=%v", gotA, err)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, "a", "b.txt")); statErr == nil {
		t.Fatal("a/b.txt should not survive dir->file merge")
	}
	gotCD, err := os.ReadFile(filepath.Join(dir, "c", "d.txt"))
	if err != nil || string(gotCD) != "nested-from-exp\n" {
		t.Fatalf("file->dir merge left c/d.txt = %q err=%v", gotCD, err)
	}
	if fi, statErr := os.Lstat(filepath.Join(dir, "c")); statErr != nil || !fi.IsDir() {
		t.Fatalf("c should be a directory after file->dir merge: fi=%v err=%v", fi, statErr)
	}
	st, err := r.Status(ctx)
	if err != nil || len(st.Changes) != 0 {
		t.Fatalf("status after type-transition merge = %+v err=%v", st, err)
	}
	entries, err := r.Tree(ctx, "HEAD", "")
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]manifest.Entry{}
	for _, e := range entries {
		byPath[e.Path] = e
	}
	if _, ok := byPath["a"]; !ok {
		t.Fatalf("committed tree missing file a: %v", byPath)
	}
	if _, ok := byPath["c/d.txt"]; !ok {
		t.Fatalf("committed tree missing c/d.txt: %v", byPath)
	}
	for _, gone := range []string{"a/b.txt", "c"} {
		if _, ok := byPath[gone]; ok {
			t.Fatalf("committed tree should not contain %q: %v", gone, byPath)
		}
	}
}

func TestMergeIdenticalChangesAndAncestorFastForwardCommit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("v1\n"))
	mustCommit(t, r, "base")

	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "a.txt", []byte("v2-identical\n"))
	expCommit := mustCommit(t, exp, "exp identical change")

	writeFile(t, dir, "a.txt", []byte("v2-identical\n"))
	mainCommit := mustCommit(t, r, "main identical change")

	// Both sides made the identical change: no incoming/conflicts, but the
	// merge still records a two-parent commit.
	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Committed || rep.Pending || len(rep.Incoming) != 0 || len(rep.Conflicts) != 0 {
		t.Fatalf("unexpected identical-change merge report: %+v", rep)
	}
	commitObj, err := manifest.ReadCommit(ctx, r.Content, rep.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != mainCommit || commitObj.Parents[1] != expCommit {
		t.Fatalf("identical-change merge parents = %v", commitObj.Parents)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "v2-identical\n" {
		t.Fatalf("a.txt = %q", got)
	}

	// Ours is an ancestor of theirs: merge still auto-commits (not a ref reset)
	// with both parents and the incoming tree.
	ffDir, err := r.NewWorktree(ctx, "ff", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	ff, err := Open(ffDir)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	writeFile(t, ffDir, "ff.txt", []byte("fast-forward\n"))
	ffCommit := mustCommit(t, ff, "ff")
	before := r.Info.Head
	ffRep, err := r.Merge(ctx, MergeOptions{Ref: "ff"})
	if err != nil {
		t.Fatal(err)
	}
	if !ffRep.Committed || ffRep.Pending {
		t.Fatalf("ancestor merge report: %+v", ffRep)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "ff.txt")); string(got) != "fast-forward\n" {
		t.Fatalf("ff.txt = %q", got)
	}
	commitObj, err = manifest.ReadCommit(ctx, r.Content, ffRep.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != before || commitObj.Parents[1] != ffCommit {
		t.Fatalf("ancestor merge parents = %v", commitObj.Parents)
	}
}

func TestMergeSparseOutsideViewConflictResolutionMaterializes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "src/app.py", []byte("v1\n"))
	writeFile(t, dir, "weights/w.bin", []byte("weights-v1\n"))
	mustCommit(t, r, "base")

	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "weights/w.bin", []byte("weights-exp\n"))
	mustCommit(t, exp, "exp weights")

	// Main changes weights too, then evicts it so the conflict path is outside
	// the active sparse view before the merge starts.
	writeFile(t, dir, "weights/w.bin", []byte("weights-main\n"))
	mustCommit(t, r, "main weights")
	if _, err := r.Evict(ctx, "weights/**", false); err != nil {
		t.Fatalf("evict weights: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "weights/w.bin")); !os.IsNotExist(err) {
		t.Fatal("weights/w.bin should be unmaterialized after evict")
	}

	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Pending || len(rep.Conflicts) != 1 || rep.Conflicts[0].Path != "weights/w.bin" {
		t.Fatalf("unexpected sparse conflict report: %+v", rep)
	}
	// An unmaterialized ours is the expected pre-merge state, not an edit.
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Merge == nil || len(st.Merge.Conflicts) != 1 || st.Merge.Conflicts[0].Edited || st.Merge.Conflicts[0].Resolved {
		t.Fatalf("outside-view conflict should be untouched before resolution: %+v", st.Merge)
	}

	// Grab theirs outside the view, then accept it: resolve expands the view
	// and auto-commits without tripping the unmaterialized collision guard.
	if err := r.CatToFile(ctx, "exp", "weights/w.bin", filepath.Join(dir, "weights/w.bin")); err != nil {
		t.Fatalf("cat --out outside view: %v", err)
	}
	resRep, err := r.ResolveMerge(ctx, []string{"weights/w.bin"})
	if err != nil {
		t.Fatalf("resolve outside-view conflict: %v", err)
	}
	if !resRep.Committed {
		t.Fatalf("resolve should auto-commit: %+v", resRep)
	}
	matcher, err := r.Matcher()
	if err != nil {
		t.Fatal(err)
	}
	if !matcher.Match("weights/w.bin") {
		t.Fatal("resolving an outside-view conflict should materialize its path in the view")
	}
	st, err = r.Status(ctx)
	if err != nil || st.Merge != nil || len(st.Changes) != 0 {
		t.Fatalf("status after outside-view resolution should be clean: %+v err=%v", st, err)
	}
	entries, err := r.Tree(ctx, "HEAD", "weights/w.bin")
	if err != nil || len(entries) != 1 || entries[0].Size != int64(len("weights-exp\n")) {
		t.Fatalf("merged manifest weights entry = %+v err=%v", entries, err)
	}
}

func TestMergeCleanAutoCommitAndRemoteReconcile(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")

	srcDir := t.TempDir()
	src, err := Init(srcDir, remote, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "a.py", []byte("base\n"))
	mustCommit(t, src, "base")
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
	mustCommit(t, dst, "dst commit")
	if err := dst.Push(ctx); err != nil {
		t.Fatal(err)
	}

	writeFile(t, srcDir, "b.py", []byte("from-src\n"))
	srcCommit := mustCommit(t, src, "src commit")
	if err := src.Push(ctx); err == nil {
		t.Fatal("push must reject divergence")
	}

	// Pull fails without clobbering local ref, then `merge remote/main` applies
	// clean incoming changes and auto-commits a two-parent merge.
	if _, err := src.Pull(ctx); err == nil || !strings.Contains(err.Error(), "merge remote/main") {
		t.Fatalf("expected divergence hint, got %v", err)
	}
	rep, err := src.Merge(ctx, MergeOptions{Ref: "remote/main"})
	if err != nil {
		t.Fatalf("merge remote/main: %v", err)
	}
	if !rep.Committed || rep.Pending || rep.Commit == "" {
		t.Fatalf("expected clean auto-commit: %+v", rep)
	}
	if src.Info.Head != rep.Commit || src.Info.PendingMerge != nil {
		t.Fatalf("merge state not finalized: head=%s commit=%s pending=%+v", src.Info.Head, rep.Commit, src.Info.PendingMerge)
	}
	if got, _ := os.ReadFile(filepath.Join(srcDir, "a.py")); string(got) != "from-dst\n" {
		t.Fatalf("incoming a.py = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(srcDir, "b.py")); string(got) != "from-src\n" {
		t.Fatalf("ours b.py = %q", got)
	}
	commitObj, err := manifest.ReadCommit(ctx, src.Content, rep.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != srcCommit || commitObj.Parents[1] != rep.Theirs {
		t.Fatalf("merge parents = %v, want [%s %s]", commitObj.Parents, srcCommit, rep.Theirs)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatalf("push after merge should fast-forward cleanly: %v", err)
	}

	// Fork try-1, change a.py, then clean-merge try-1 back onto main.
	tryDir, err := src.NewWorktree(ctx, "try-1", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	tryRepo, err := Open(tryDir)
	if err != nil {
		t.Fatal(err)
	}
	defer tryRepo.Close()
	writeFile(t, tryDir, "a.py", []byte("winning-experiment\n"))
	tryCommit := mustCommit(t, tryRepo, "try-1 win")

	beforeHead := src.Info.Head
	rep, err = src.Merge(ctx, MergeOptions{Ref: "try-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Committed || rep.Pending || src.Info.Head != rep.Commit {
		t.Fatalf("expected clean auto-commit from try-1: %+v", rep)
	}
	got, err := os.ReadFile(filepath.Join(srcDir, "a.py"))
	if err != nil || string(got) != "winning-experiment\n" {
		t.Fatalf("merged a.py = %q err=%v", got, err)
	}
	commitObj, err = manifest.ReadCommit(ctx, src.Content, rep.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != beforeHead || commitObj.Parents[1] != tryCommit {
		t.Fatalf("try-1 merge parents = %v", commitObj.Parents)
	}
}

func TestMergeLegacyPendingLinksFinalizeAndAbort(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")
	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "b.txt", []byte("from-exp\n"))
	expCommit := mustCommit(t, exp, "exp")
	exp2Dir, err := r.NewWorktree(ctx, "exp2", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp2, err := Open(exp2Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp2.Close()
	writeFile(t, exp2Dir, "c.txt", []byte("from-exp2\n"))
	exp2Commit := mustCommit(t, exp2, "exp2")

	r.Info.Merging = []workspace.MergeRef{
		{Ref: "exp", Commit: expCommit},
		{Ref: "exp2", Commit: exp2Commit},
	}
	if _, err := r.Merge(ctx, MergeOptions{Ref: "exp"}); err == nil || !strings.Contains(err.Error(), "legacy pending merge") {
		t.Fatalf("new merge must refuse while legacy links exist, got %v", err)
	}
	if _, err := r.Fetch(ctx, "b.txt", false); err == nil || !strings.Contains(err.Error(), "legacy pending merge") {
		t.Fatalf("fetch must refuse while legacy links exist, got %v", err)
	}
	// Legacy links still finalize through a normal commit with all parents attached.
	writeFile(t, dir, "legacy.txt", []byte("legacy commit\n"))
	before := r.Info.Head
	legacyCommit, err := r.Commit(ctx, "legacy merge commit", nil, false)
	if err != nil {
		t.Fatalf("legacy commit: %v", err)
	}
	if len(r.Info.Merging) != 0 || r.Info.PendingMerge != nil {
		t.Fatalf("commit should clear legacy links: %+v", r.Info.Merging)
	}
	commitObj, err := manifest.ReadCommit(ctx, r.Content, legacyCommit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 3 || commitObj.Parents[0] != before || commitObj.Parents[1] != expCommit || commitObj.Parents[2] != exp2Commit {
		t.Fatalf("legacy commit parents = %v, want [%s %s %s]", commitObj.Parents, before, expCommit, exp2Commit)
	}

	// AbortMerge discards legacy links and scratch copies.
	r.Info.Merging = []workspace.MergeRef{{Ref: "exp", Commit: expCommit}}
	if err := os.MkdirAll(filepath.Join(workspace.MergeDir(dir), "exp"), 0o755); err != nil {
		t.Fatal(err)
	}
	abortRep, err := r.AbortMerge(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !abortRep.Legacy || abortRep.Ref != "exp" || len(r.Info.Merging) != 0 {
		t.Fatalf("legacy abort report = %+v merging=%+v", abortRep, r.Info.Merging)
	}
	if _, statErr := os.Stat(workspace.MergeDir(dir)); !os.IsNotExist(statErr) {
		t.Fatal("legacy abort should remove .furl/merge")
	}
}

func TestMergeLocksSameBranchInOtherCheckout(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")

	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "a.txt", []byte("theirs\n"))
	mustCommit(t, exp, "exp changes")

	writeFile(t, dir, "a.txt", []byte("ours\n"))
	mustCommit(t, r, "main changes")

	// Create a second checkout whose checkout.json claims branch "main" to
	// exercise the cross-checkout branch lock.
	dupDir, err := r.NewWorktree(ctx, "dup", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	info, err := workspace.LoadCheckoutFile(dupDir)
	if err != nil {
		t.Fatal(err)
	}
	info.Branch = "main"
	if err := workspace.SaveCheckout(dupDir, *info); err != nil {
		t.Fatal(err)
	}
	dup, err := Open(dupDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dup.Close()
	if dup.Info.Branch != "main" {
		t.Fatalf("dup checkout branch = %q", dup.Info.Branch)
	}

	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp"})
	if err != nil || !rep.Pending {
		t.Fatalf("pending merge setup: rep=%+v err=%v", rep, err)
	}
	writeFile(t, dupDir, "dup-work.txt", []byte("x\n"))
	if _, err := dup.Commit(ctx, "should be blocked by branch lock", nil, false); err == nil || !strings.Contains(err.Error(), "merge in progress") {
		t.Fatalf("commit in second checkout of merging branch must fail, got %v", err)
	}
	if err := dup.Push(ctx); err == nil || !strings.Contains(err.Error(), "merge in progress") {
		t.Fatalf("push in second checkout of merging branch must fail, got %v", err)
	}

	// Aborting the primary merge lifts the branch lock.
	if _, err := r.AbortMerge(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := dup.Commit(ctx, "branch lock lifted", nil, false); err != nil {
		t.Fatalf("commit after abort should succeed: %v", err)
	}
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
	mustCommit(t, src, "with default view")
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Create a remote-only branch feature/r1 and push it.
	featDir, err := src.NewWorktree(ctx, "feature/r1", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	feat, err := Open(featDir)
	if err != nil {
		t.Fatal(err)
	}
	defer feat.Close()
	writeFile(t, featDir, "src/feat.py", []byte("feat\n"))
	mustCommit(t, feat, "feat commit")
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
	s1 := mustCommit(t, r, "v1")
	writeFile(t, dir, "a.txt", []byte("v2\n"))
	mustCommit(t, r, "v2")

	// Open exp-1 in a fork folder -> switching home onto exp-1 must be refused!
	if _, err := r.NewWorktree(ctx, "exp-1", "", view.FullSpec()); err != nil {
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

	// Switch to raw commit hash -> detached status + Push refused!
	if err := r.Switch(ctx, s1, view.FullSpec()); err != nil {
		t.Fatalf("switch to commit hash: %v", err)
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
	mustCommit(t, src, "seed")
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
	mustCommit(t, cloned, "drop old weights")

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
