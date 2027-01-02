package repo

import (
	"context"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
)

func TestRepoPerfPackTargetApplied(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	cfg, err := workspace.LoadRepoConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Perf.PackTargetBytes = workspace.MinPackTargetBytes // 256 KiB instead of default 8 MiB
	if err := workspace.SaveRepoConfig(dir, *cfg); err != nil {
		t.Fatal(err)
	}
	r, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := r.PerfConfig().PackTargetBytes; got != workspace.MinPackTargetBytes {
		t.Fatalf("PackTargetBytes = %d, want %d", got, workspace.MinPackTargetBytes)
	}

	writeFile(t, dir, "blob.bin", deterministicNoise(9090, 2<<20))
	mustCommit(t, r, "small pack target")
	packs, err := r.Local.List(ctx, "chunks/packs/")
	if err != nil {
		t.Fatal(err)
	}
	if len(packs) < 2 {
		t.Fatalf("packs = %d with 256 KiB target for 2 MiB file; pack_target_bytes was not applied", len(packs))
	}
}
