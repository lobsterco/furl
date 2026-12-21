package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/pkg/view"
)

func TestViewsTrackSnapshotAcrossSwitchAndForkCheckouts(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	r, err := Init(root, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, root, ".furl/views/dev.view", []byte("src/**\n"))
	writeFile(t, root, ".furl/views/legacy.view", []byte("legacy/**\n"))
	writeFile(t, root, "src/a.txt", []byte("a1\n"))
	writeFile(t, root, "data/big.txt", []byte("data\n"))
	c1, err := r.Commit(ctx, "views v1", nil, false)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, root, ".furl/views/dev.view", []byte("data/**\n"))
	writeFile(t, root, ".furl/views/extra.view", []byte("src/**\n"))
	if err := os.Remove(filepath.Join(root, ".furl", "views", "legacy.view")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "src/a.txt", []byte("a2\n"))
	if _, err := r.Commit(ctx, "views v2", nil, false); err != nil {
		t.Fatal(err)
	}

	forkDir, err := r.Fork(ctx, "exp-views", "", "", false, view.ViewSpec{Views: []string{"dev"}})
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fork.Close()

	if got, err := os.ReadFile(filepath.Join(forkDir, ".furl", "views", "dev.view")); err != nil || string(got) != "data/**\n" {
		t.Fatalf("fork dev.view at v2 = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, ".furl", "views", "legacy.view")); !os.IsNotExist(err) {
		t.Fatalf("fork should not have deleted legacy.view at v2: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, ".furl", "views", "extra.view")); err != nil {
		t.Fatalf("fork missing extra.view at v2: %v", err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, "data", "big.txt")); err != nil {
		t.Fatalf("fork dev view (data/**) should materialize data/big.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, "src", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("fork dev view (data/**) should not materialize src/a.txt: %v", err)
	}

	// Switching to the older snapshot must restore that snapshot's view files
	// and recompute the materialized scope from them (dev.view -> src/**).
	if err := fork.Switch(ctx, c1, view.ViewSpec{}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(forkDir, ".furl", "views", "dev.view")); err != nil || string(got) != "src/**\n" {
		t.Fatalf("fork dev.view after switch to v1 = %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(forkDir, ".furl", "views", "legacy.view")); err != nil || string(got) != "legacy/**\n" {
		t.Fatalf("fork legacy.view after switch to v1 = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, ".furl", "views", "extra.view")); !os.IsNotExist(err) {
		t.Fatalf("extra.view should be removed after switch to v1: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(forkDir, "src", "a.txt")); err != nil || string(got) != "a1\n" {
		t.Fatalf("src/a.txt after switching dev view to src/** = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, "data", "big.txt")); !os.IsNotExist(err) {
		t.Fatalf("data/big.txt should be pruned when dev view changes to src/**: %v", err)
	}
	if st, err := fork.Status(ctx); err != nil || len(st.Changes) != 0 {
		t.Fatalf("fork status after historical view switch = %+v err=%v", st, err)
	}

	// The primary checkout's newer view definitions must remain untouched.
	if got, err := os.ReadFile(filepath.Join(root, ".furl", "views", "dev.view")); err != nil || string(got) != "data/**\n" {
		t.Fatalf("primary dev.view changed unexpectedly: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".furl", "views", "extra.view")); err != nil {
		t.Fatalf("primary extra.view missing after fork switch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".furl", "views", "legacy.view")); !os.IsNotExist(err) {
		t.Fatalf("primary legacy.view should remain absent: %v", err)
	}
}

func TestPullPreservesUncommittedViewEditWhenViewUnchanged(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	producerDir := t.TempDir()
	producer, err := Init(producerDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Close()

	writeFile(t, producerDir, ".furl/views/dev.view", []byte("src/**\n"))
	writeFile(t, producerDir, "src/a.txt", []byte("a1\n"))
	writeFile(t, producerDir, "README.md", []byte("base\n"))
	if _, err := producer.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := producer.Push(ctx); err != nil {
		t.Fatal(err)
	}

	consumerDir := t.TempDir()
	consumer, err := Clone(ctx, remoteURI, consumerDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()

	// Uncommitted local view edit that remote does not touch.
	writeFile(t, consumerDir, ".furl/views/dev.view", []byte("data/**\n"))

	writeFile(t, producerDir, "README.md", []byte("updated remotely\n"))
	if _, err := producer.Commit(ctx, "unrelated remote change", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := producer.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := consumer.Pull(ctx); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(consumerDir, ".furl/views/dev.view")); err != nil || string(got) != "data/**\n" {
		t.Fatalf("uncommitted dev.view edit was clobbered by Pull: %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(consumerDir, "README.md")); err != nil || string(got) != "updated remotely\n" {
		t.Fatalf("pulled README = %q err=%v", got, err)
	}
	st, err := consumer.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundDirtyView := false
	for _, c := range st.Changes {
		if c.Path == ".furl/views/dev.view" && c.Status == StatusModified {
			foundDirtyView = true
		}
	}
	if !foundDirtyView {
		t.Fatalf("expected local view edit to remain reported modified; changes=%+v", st.Changes)
	}
}

func TestSwitchToSnapshotMissingViewLeavesDiskUntouched(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	r, err := Init(root, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, root, "README.md", []byte("base without views\n"))
	baseSnap, err := r.Commit(ctx, "base without views", nil, false)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, root, ".furl/views/dev.view", []byte("src/**\n"))
	writeFile(t, root, "src/a.txt", []byte("a\n"))
	if _, err := r.Commit(ctx, "add dev view", nil, false); err != nil {
		t.Fatal(err)
	}

	forkDir, err := r.Fork(ctx, "dev-checkout", "", "", false, view.ViewSpec{Views: []string{"dev"}})
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fork.Close()
	headBefore := fork.Info.Head
	viewPath := filepath.Join(forkDir, ".furl", "views", "dev.view")
	before, err := os.ReadFile(viewPath)
	if err != nil || string(before) != "src/**\n" {
		t.Fatalf("fork dev.view before switch = %q err=%v", before, err)
	}

	if err := fork.Switch(ctx, baseSnap, view.ViewSpec{}); err == nil {
		t.Fatal("Switch to snapshot lacking referenced dev view should fail")
	}
	if got, err := os.ReadFile(viewPath); err != nil || string(got) != "src/**\n" {
		t.Fatalf("failed Switch mutated dev.view on disk: %q err=%v", got, err)
	}
	if fork.Info.Head != headBefore {
		t.Fatalf("failed Switch changed HEAD to %q, want %q", fork.Info.Head, headBefore)
	}
	if st, err := fork.Status(ctx); err != nil || len(st.Changes) != 0 {
		t.Fatalf("checkout status after failed Switch = %+v err=%v", st, err)
	}
}

func TestSparseCheckoutCanEditAndCommitViewDefinition(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	r, err := Init(root, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, root, ".furl/views/dev.view", []byte("src/**\n"))
	writeFile(t, root, "src/a.txt", []byte("a\n"))
	writeFile(t, root, "data/b.txt", []byte("b\n"))
	if _, err := r.Commit(ctx, "base sparse view", nil, false); err != nil {
		t.Fatal(err)
	}
	forkDir, err := r.Fork(ctx, "sparse-edit", "", "", false, view.ViewSpec{Views: []string{"dev"}})
	if err != nil {
		t.Fatal(err)
	}
	fork, err := Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fork.Close()
	if _, err := os.Stat(filepath.Join(forkDir, ".furl", "views", "dev.view")); err != nil {
		t.Fatalf("view definition should be materialized in sparse checkout: %v", err)
	}

	// Edit the view file the sparse checkout uses; it must behave like a normal
	// tracked file (modified, not an unmaterialized collision) and be committable.
	writeFile(t, forkDir, ".furl/views/dev.view", []byte("src/**\n!src/a.txt\n"))
	st, err := fork.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Collisions) != 0 {
		t.Fatalf("editing view definition reported collisions: %v", st.Collisions)
	}
	found := false
	for _, c := range st.Changes {
		if c.Path == ".furl/views/dev.view" && c.Status == StatusModified {
			found = true
		}
	}
	if !found {
		t.Fatalf("view definition edit not reported modified: %+v", st.Changes)
	}
	if _, err := fork.Commit(ctx, "narrow dev view", nil, false); err != nil {
		t.Fatalf("Commit view definition edit: %v", err)
	}
	st, err = fork.Status(ctx)
	if err != nil || len(st.Changes) != 0 || len(st.Collisions) != 0 {
		t.Fatalf("status after committing view edit = %+v err=%v", st, err)
	}
}
