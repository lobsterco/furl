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
