package perf

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/storetest"
	"github.com/lobsterco/furl/internal/view"
)

// TestPerfAllOperations benchmarks every everyday furl operation on a realistic
// mixed ML workspace (2,000 code files + 64 MiB binary weights + CSV) against
// a real remote (RustFS by default, or FURL_TEST_STORE_URI).
func TestPerfAllOperations(t *testing.T) {
	requirePerf(t)
	ctx := context.Background()
	p := storetest.Acquire(t)
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	dir := t.TempDir()
	var rows [][3]string
	measure := func(name string, fn func() error) {
		t.Helper()
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rows = append(rows, [3]string{name, fmt.Sprintf("%.1f", float64(time.Since(start).Microseconds())/1000.0), "ms"})
	}

	var r *repo.Repo
	measure("init", func() error {
		var err error
		r, err = repo.Init(dir, p.URI, p.Endpoint, p.PathStyle)
		return err
	})
	defer r.Close()

	// Seed a mixed ML workspace: 2,000 source files + default.view + 64 MiB weights + CSV.
	_ = os.MkdirAll(filepath.Join(dir, ".furl", "views"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".furl", "views", "default.view"), []byte("src/**\n.furl/views/**\n"), 0o644)
	for i := 0; i < 2000; i++ {
		sub := filepath.Join(dir, "src", fmt.Sprintf("m%02d", i/100))
		if i%100 == 0 {
			_ = os.MkdirAll(sub, 0o755)
		}
		_ = os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%04d.py", i)), []byte(fmt.Sprintf("val = %d\n", i)), 0o644)
	}
	_ = os.MkdirAll(filepath.Join(dir, "weights"), 0o755)
	writeRandomFile(t, filepath.Join(dir, "weights", "model.bin"), 64<<20)
	_ = os.MkdirAll(filepath.Join(dir, "data"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "data", "eval.csv"), []byte("id,score\n1,0.8\n2,0.9\n"), 0o644)

	measure("snap_initial_mixed_64MB_2k_files", func() error {
		_, err := r.Commit(ctx, "initial", nil, false)
		return err
	})
	measure("status_clean_cached", func() error {
		_, err := r.Status(ctx)
		return err
	})
	measure("push_initial", func() error {
		return r.Push(ctx)
	})

	var forkDir string
	measure("fork_default_view", func() error {
		var err error
		forkDir, err = r.Fork(ctx, "exp-1", "", "", false, view.ViewSpec{})
		return err
	})
	measure("cd_existing_branch", func() error {
		_, err := r.EnsureCheckout(ctx, "exp-1", view.ViewSpec{})
		return err
	})

	// Edit one file in exp-1 and snap.
	exp, err := repo.Open(forkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	_ = os.WriteFile(filepath.Join(forkDir, "src", "m00", "f0000.py"), []byte("val = 999\n"), 0o644)
	measure("snap_one_file_edit", func() error {
		_, err := exp.Commit(ctx, "edit one", nil, false)
		return err
	})

	measure("diff_stat_manifest_only", func() error {
		_, err := r.Diff(ctx, repo.DiffOptions{From: "main", To: "exp-1", Stat: true})
		return err
	})
	measure("diff_semantic", func() error {
		_, err := r.Diff(ctx, repo.DiffOptions{From: "main", To: "exp-1"})
		return err
	})
	measure("bring_incoming", func() error {
		_, err := r.Merge(ctx, repo.MergeOptions{Ref: "exp-1", Incoming: true})
		return err
	})
	measure("snap_after_bring", func() error {
		_, err := r.Commit(ctx, "land exp-1", nil, false)
		return err
	})
	measure("push_incremental", func() error {
		return r.Push(ctx)
	})

	// Clone using default.view (skips 64 MiB weights!).
	cloneDir := t.TempDir()
	var cloned *repo.Repo
	measure("clone_default_view_sparse", func() error {
		var err error
		cloned, err = repo.Clone(ctx, p.URI, cloneDir, "main", view.ViewSpec{}, p.Endpoint, p.PathStyle, true)
		return err
	})
	defer cloned.Close()

	measure("unfurl_64MB_weights", func() error {
		_, err := cloned.Fetch(ctx, "weights/model.bin", false)
		return err
	})
	measure("shed_64MB_weights", func() error {
		_, err := cloned.Evict(ctx, "weights/model.bin", false)
		return err
	})
	measure("tree_full_manifest", func() error {
		_, err := cloned.Tree(ctx, "", "")
		return err
	})

	report(t, rows)
}
