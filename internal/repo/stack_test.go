package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/view"
	"github.com/lobsterco/furl/internal/workspace"
)

func TestStackSyncAppendOnlyPreservesSnapshotHashesAndRequiresNoForcePush(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "README.md", []byte("base\n"))
	baseSnap := mustSnap(t, r, "base")
	if err := r.Push(ctx); err != nil {
		t.Fatalf("push main: %v", err)
	}

	// Fork feat/schema from main.
	schemaDir, err := r.Fork(ctx, "feat/schema", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatalf("fork feat/schema: %v", err)
	}
	if got := r.BranchParent("feat/schema"); got != "main" {
		t.Fatalf("feat/schema parent = %q, want main", got)
	}
	schemaR, err := Open(schemaDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, schemaDir, "schema.sql", []byte("create table v1;\n"))
	a1 := mustSnap(t, schemaR, "a1")
	if err := schemaR.Push(ctx); err != nil {
		t.Fatalf("push feat/schema a1: %v", err)
	}

	// Fork feat/ingest from feat/schema.
	ingestDir, err := r.Fork(ctx, "feat/ingest", "feat/schema", "", false, view.FullSpec())
	if err != nil {
		t.Fatalf("fork feat/ingest: %v", err)
	}
	if got := r.BranchParent("feat/ingest"); got != "feat/schema" {
		t.Fatalf("feat/ingest parent = %q, want feat/schema", got)
	}
	ingestR, err := Open(ingestDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ingestDir, "ingest.py", []byte("def load(): pass\n"))
	b1 := mustSnap(t, ingestR, "b1")
	if err := ingestR.Push(ctx); err != nil {
		t.Fatalf("push feat/ingest b1: %v", err)
	}

	// Fork feat/eval from feat/ingest.
	evalDir, err := r.Fork(ctx, "feat/eval", "feat/ingest", "", false, view.FullSpec())
	if err != nil {
		t.Fatalf("fork feat/eval: %v", err)
	}
	if got := r.BranchParent("feat/eval"); got != "feat/ingest" {
		t.Fatalf("feat/eval parent = %q, want feat/ingest", got)
	}
	evalR, err := Open(evalDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, evalDir, "eval.py", []byte("print('eval')\n"))
	e1 := mustSnap(t, evalR, "e1")
	if err := evalR.Push(ctx); err != nil {
		t.Fatalf("push feat/eval e1: %v", err)
	}

	// Advance feat/schema with a review fix so downstream branches need sync.
	writeFile(t, schemaDir, "schema.sql", []byte("create table v1;\ncreate index idx on v1(id);\n"))
	a2 := mustSnap(t, schemaR, "a2")
	if err := schemaR.Push(ctx); err != nil {
		t.Fatalf("push feat/schema a2: %v", err)
	}

	_ = schemaR.Close()
	_ = ingestR.Close()
	_ = evalR.Close()

	// Stack ls detects needs-sync on children, and .furl/stack.json is never
	// tracked as a working-tree file.
	nodes, err := r.StackNodes(ctx)
	if err != nil {
		t.Fatalf("StackNodes: %v", err)
	}
	byBranch := map[string]StackNode{}
	for _, n := range nodes {
		byBranch[n.Branch] = n
	}
	if !byBranch["feat/ingest"].NeedsSync {
		t.Fatalf("expected ingest needs_sync=true, got %+v", nodes)
	}
	if byBranch["feat/schema"].NeedsSync || byBranch["feat/eval"].NeedsSync {
		t.Fatalf("schema/eval should be in sync with their direct parents: %+v", nodes)
	}
	if _, err := os.Stat(workspace.StackPath(dir)); err != nil {
		t.Fatalf("stack.json missing: %v", err)
	}
	if entries, terr := r.Tree(ctx, "HEAD", ".furl"); terr == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Path, "stack.json") {
				t.Fatalf(".furl/stack.json must never be tracked: %+v", e)
			}
		}
	}

	// Snapshot contents before sync (immutability check).
	before := map[string]string{a1: "a1", a2: "a2", b1: "b1", e1: "e1", baseSnap: "base"}
	for h, msg := range before {
		snap, err := manifest.ReadSnapshot(ctx, r.Content, h)
		if err != nil || snap.Message != msg {
			t.Fatalf("pre-sync snapshot %s = (%+v, %v), want msg %q", h, snap, err, msg)
		}
	}

	// Sync bottom-up.
	res, err := r.StackSync(ctx, StackSyncOptions{})
	if err != nil {
		t.Fatalf("StackSync: %v", err)
	}
	if len(res.Synced) != 2 || res.Synced[0].Branch != "feat/ingest" || res.Synced[1].Branch != "feat/eval" {
		t.Fatalf("synced = %+v, want feat/ingest then feat/eval", res.Synced)
	}
	ingestNew := res.Synced[0].To
	evalNew := res.Synced[1].To

	ingestSnap, err := manifest.ReadSnapshot(ctx, r.Content, ingestNew)
	if err != nil {
		t.Fatal(err)
	}
	if len(ingestSnap.Parents) != 2 || ingestSnap.Parents[0] != b1 || ingestSnap.Parents[1] != a2 {
		t.Fatalf("ingest merge parents = %v, want [%s %s]", ingestSnap.Parents, b1, a2)
	}
	evalSnap, err := manifest.ReadSnapshot(ctx, r.Content, evalNew)
	if err != nil {
		t.Fatal(err)
	}
	if len(evalSnap.Parents) != 2 || evalSnap.Parents[0] != e1 || evalSnap.Parents[1] != ingestNew {
		t.Fatalf("eval merge parents = %v, want [%s %s]", evalSnap.Parents, e1, ingestNew)
	}

	// Prior snapshots stay byte-identical and readable.
	for h, msg := range before {
		snap, err := manifest.ReadSnapshot(ctx, r.Content, h)
		if err != nil || snap.Message != msg {
			t.Fatalf("snapshot %s mutated/missing after sync: (%+v, %v)", h, snap, err)
		}
	}

	// Checked-out working trees were refreshed to the merge snapshot cleanly.
	reopenedIngest, err := Open(ingestDir)
	if err != nil {
		t.Fatal(err)
	}
	if reopenedIngest.Info.Head != ingestNew {
		t.Fatalf("ingest checkout head = %s, want %s", reopenedIngest.Info.Head, ingestNew)
	}
	if st, serr := reopenedIngest.Status(ctx); serr != nil || len(st.Changes) != 0 {
		t.Fatalf("ingest checkout not clean after sync: changes=%+v err=%v", st, serr)
	}
	_ = reopenedIngest.Close()
	reopenedEval, err := Open(evalDir)
	if err != nil {
		t.Fatal(err)
	}
	if reopenedEval.Info.Head != evalNew {
		t.Fatalf("eval checkout head = %s, want %s", reopenedEval.Info.Head, evalNew)
	}
	if st, serr := reopenedEval.Status(ctx); serr != nil || len(st.Changes) != 0 {
		t.Fatalf("eval checkout not clean after sync: changes=%+v err=%v", st, serr)
	}
	_ = reopenedEval.Close()

	// Push synced branches cleanly with CAS; no force-push is required because
	// old heads remain ancestors of the new merge snapshots.
	if err := r.PushBranchTo(ctx, "feat/ingest", ""); err != nil {
		t.Fatalf("push synced feat/ingest: %v", err)
	}
	if err := r.PushBranchTo(ctx, "feat/eval", ""); err != nil {
		t.Fatalf("push synced feat/eval: %v", err)
	}
	remoteSt, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	remEval, _, err := manifest.ReadRef(ctx, remoteSt, "feat/eval")
	if err != nil || remEval.Snapshot != evalNew {
		t.Fatalf("remote feat/eval = (%+v, %v), want %s", remEval, err, evalNew)
	}

	// --- Dirty checked-out branch refusal ---
	ingestR2, err := Open(ingestDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ingestDir, "shared.txt", []byte("v1\n"))
	_ = mustSnap(t, ingestR2, "i2 shared v1")
	_ = ingestR2.Close()

	dirtyFile := filepath.Join(evalDir, "dirty-uncommitted.txt")
	if err := os.WriteFile(dirtyFile, []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resDirty, err := r.StackSync(ctx, StackSyncOptions{Branch: "feat/eval"})
	var dirtyErr *StackSyncDirtyError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("StackSync with dirty eval = %v (res=%+v), want StackSyncDirtyError", err, resDirty)
	}
	evalRef, _, _ := manifest.ReadRef(ctx, r.Local, "feat/eval")
	if evalRef.Snapshot != evalNew {
		t.Fatalf("dirty branch ref moved: %s -> %s", evalNew, evalRef.Snapshot)
	}
	if err := os.Remove(dirtyFile); err != nil {
		t.Fatal(err)
	}

	// Clean sync of eval to i2, then conflict on shared.txt from both sides.
	if _, err := r.StackSync(ctx, StackSyncOptions{Branch: "feat/eval"}); err != nil {
		t.Fatalf("clean sync after removing dirty file: %v", err)
	}
	evalR3, err := Open(evalDir)
	if err != nil {
		t.Fatal(err)
	}
	ingestR3, err := Open(ingestDir)
	if err != nil {
		t.Fatal(err)
	}
	// Branch a downstream child off eval before introducing the conflict.
	_, err = r.Fork(ctx, "feat/eval-next", "feat/eval", "", false, view.FullSpec())
	if err != nil {
		t.Fatalf("fork feat/eval-next: %v", err)
	}
	nextRef, _, _ := manifest.ReadRef(ctx, r.Local, "feat/eval-next")
	nextHead := nextRef.Snapshot
	if r.BranchParent("feat/eval-next") != "feat/eval" {
		t.Fatalf("feat/eval-next parent = %q", r.BranchParent("feat/eval-next"))
	}

	writeFile(t, ingestDir, "shared.txt", []byte("ingest-change\n"))
	i3 := mustSnap(t, ingestR3, "i3 conflict side")
	writeFile(t, evalDir, "shared.txt", []byte("eval-change\n"))
	e4 := mustSnap(t, evalR3, "e4 conflict side")
	_ = evalR3.Close()
	_ = ingestR3.Close()

	resConflict, err := r.StackSync(ctx, StackSyncOptions{})
	var conflictErr *StackSyncConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("StackSync conflict = %v (res=%+v), want StackSyncConflictError", err, resConflict)
	}
	if conflictErr.Branch != "feat/eval" || conflictErr.Parent != "feat/ingest" {
		t.Fatalf("conflict branch/parent = %s/%s, want feat/eval/feat/ingest", conflictErr.Branch, conflictErr.Parent)
	}
	foundShared := false
	for _, p := range conflictErr.Paths {
		if p == "shared.txt" {
			foundShared = true
		}
	}
	if !foundShared {
		t.Fatalf("conflict paths = %v, want shared.txt", conflictErr.Paths)
	}
	// Downstream branch untouched by the halted sync.
	if ref, _, _ := manifest.ReadRef(ctx, r.Local, "feat/eval-next"); ref.Snapshot != nextHead {
		t.Fatalf("downstream branch moved after conflict: %s -> %s", nextHead, ref.Snapshot)
	}
	if ref, _, _ := manifest.ReadRef(ctx, r.Local, "feat/ingest"); ref.Snapshot != i3 {
		t.Fatalf("conflicting parent branch moved: %s -> %s", i3, ref.Snapshot)
	}
	if ref, _, _ := manifest.ReadRef(ctx, r.Local, "feat/eval"); ref.Snapshot != e4 {
		t.Fatalf("conflicting child branch moved: %s -> %s", e4, ref.Snapshot)
	}

	// --- Branch deletion reparents children + abandoned draft GC ---
	draftDir, err := r.Fork(ctx, "feat/draft", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatalf("fork feat/draft: %v", err)
	}
	draftR, err := Open(draftDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, draftDir, "draft.txt", []byte("abandoned\n"))
	d1 := mustSnap(t, draftR, "draft commit")
	_ = draftR.Close()
	if _, err := r.Fork(ctx, "feat/draft-child", "feat/draft", "", false, view.FullSpec()); err != nil {
		t.Fatalf("fork feat/draft-child: %v", err)
	}
	// Drop draft branch (and its checkout) - child reparented to draft's parent.
	if _, err := r.Drop(ctx, "feat/draft", true, true); err != nil {
		t.Fatalf("Drop feat/draft: %v", err)
	}
	if got := r.BranchParent("feat/draft-child"); got != "main" {
		t.Fatalf("feat/draft-child parent after deletion = %q, want main", got)
	}
	// Drop the last descendant so the abandoned draft commit becomes unreachable.
	if _, err := r.Drop(ctx, "feat/draft-child", true, true); err != nil {
		t.Fatalf("Drop feat/draft-child: %v", err)
	}
	// The abandoned draft snapshot is now unreachable and `furl clean` prunes it.
	if _, _, gerr := r.Local.Get(ctx, "snapshots/"+d1+".json"); gerr != nil {
		t.Fatalf("draft snapshot %s should exist before clean: %v", d1, gerr)
	}
	report, err := r.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if report.DeletedObjects == 0 {
		t.Fatalf("expected clean to delete abandoned draft objects, report=%+v", report)
	}
	if _, _, gerr := r.Local.Get(ctx, "snapshots/"+d1+".json"); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("draft snapshot %s still present after clean: %v", d1, gerr)
	}
}

func TestStackSyncSparseChildPreservesUnmaterializedFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "code/base.txt", []byte("base code\n"))
	writeFile(t, dir, "data/big.bin", []byte("big binary payload v1\n"))
	baseSnap := mustSnap(t, r, "base")
	if err := r.Push(ctx); err != nil {
		t.Fatalf("push main: %v", err)
	}

	entriesOf := func(snapHash string) map[string]manifest.Entry {
		t.Helper()
		snap, err := manifest.ReadSnapshot(ctx, r.Content, snapHash)
		if err != nil {
			t.Fatalf("ReadSnapshot(%s): %v", snapHash, err)
		}
		m, err := manifest.Load(ctx, r.Content, snap.Manifest)
		if err != nil {
			t.Fatalf("Load(%s): %v", snapHash, err)
		}
		entries, err := manifest.Entries(ctx, r.Content, m)
		if err != nil {
			t.Fatalf("Entries(%s): %v", snapHash, err)
		}
		out := make(map[string]manifest.Entry, len(entries))
		for _, e := range entries {
			out[e.Path] = e
		}
		return out
	}
	baseBig, ok := entriesOf(baseSnap)["data/big.bin"]
	if !ok {
		t.Fatalf("base snapshot missing data/big.bin")
	}

	// Sparse child checkout materializes only code/**; data/big.bin stays remote.
	sparseDir, err := r.Fork(ctx, "feat/sparse", "", "", false, view.ViewSpec{Include: []string{"code/**"}})
	if err != nil {
		t.Fatalf("fork feat/sparse: %v", err)
	}
	if got := r.BranchParent("feat/sparse"); got != "main" {
		t.Fatalf("feat/sparse parent = %q, want main", got)
	}
	if _, statErr := os.Stat(filepath.Join(sparseDir, "data", "big.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("data/big.bin should be unmaterialized in sparse checkout (stat err = %v)", statErr)
	}
	sparseR, err := Open(sparseDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, sparseDir, "code/child.txt", []byte("child feature\n"))
	childSnap := mustSnap(t, sparseR, "child feature")
	_ = sparseR.Close()
	if _, ok := entriesOf(childSnap)["data/big.bin"]; !ok {
		t.Fatalf("child commit dropped unmaterialized data/big.bin")
	}

	// Advance main in a path outside the child's change set.
	writeFile(t, dir, "code/main.txt", []byte("main advance\n"))
	mainSnap := mustSnap(t, r, "main advance")
	if mainSnap == "" {
		t.Fatal("empty main snapshot")
	}

	res, err := r.StackSync(ctx, StackSyncOptions{})
	if err != nil {
		t.Fatalf("StackSync: %v", err)
	}
	if len(res.Synced) != 1 || res.Synced[0].Branch != "feat/sparse" || res.Synced[0].Parent != "main" {
		t.Fatalf("synced = %+v, want single feat/sparse <- main sync", res.Synced)
	}
	mergedEntries := entriesOf(res.Synced[0].To)
	mergedBig, ok := mergedEntries["data/big.bin"]
	if !ok {
		t.Fatalf("merged sparse child manifest dropped unmaterialized data/big.bin (entries: %v)", len(mergedEntries))
	}
	if mergedBig.FileHash != baseBig.FileHash {
		t.Fatalf("merged sparse child data/big.bin FileHash = %s, want untouched %s", mergedBig.FileHash, baseBig.FileHash)
	}
	for _, want := range []string{"code/child.txt", "code/main.txt", "code/base.txt"} {
		if _, ok := mergedEntries[want]; !ok {
			t.Fatalf("merged sparse child manifest missing %q", want)
		}
	}

	// The sparse working tree stays sparse and clean after the sync refresh.
	if _, statErr := os.Stat(filepath.Join(sparseDir, "data", "big.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("data/big.bin materialized into sparse checkout after sync (stat err = %v)", statErr)
	}
	reopened, err := Open(sparseDir)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Info.Head != res.Synced[0].To {
		t.Fatalf("sparse checkout head = %s, want %s", reopened.Info.Head, res.Synced[0].To)
	}
	if st, serr := reopened.Status(ctx); serr != nil || len(st.Changes) != 0 {
		t.Fatalf("sparse checkout not clean after stack sync: changes=%+v err=%v", st.Changes, serr)
	}
	_ = reopened.Close()
}
