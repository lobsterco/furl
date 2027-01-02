package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteBlobCanceledCleansUpFreshAndTempTargets(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	payload := []byte("payload for cancellation cleanup\n")
	writeFile(t, dir, "a.txt", payload)
	mustCommit(t, r, "base")
	entries, err := r.Tree(ctx, "HEAD", "a.txt")
	if err != nil || len(entries) != 1 {
		t.Fatalf("Tree: %+v err=%v", entries, err)
	}
	entry := entries[0]

	canceled, cancel := context.WithCancel(ctx)
	cancel()

	freshTarget := filepath.Join(dir, "fresh.txt")
	if err := r.writeBlobWithMemFresh(canceled, freshTarget, entry, nil, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("fresh write error = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(freshTarget); !os.IsNotExist(statErr) {
		t.Fatalf("canceled fresh write left target file: %v", statErr)
	}

	existing := filepath.Join(dir, "existing.txt")
	if err := os.WriteFile(existing, []byte("old-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.writeBlobWithMem(canceled, existing, entry, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("temp write error = %v, want context.Canceled", err)
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != "old-content" {
		t.Fatalf("canceled temp write changed existing target: %q err=%v", got, err)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("canceled write left temp files: %v", leftovers)
	}
}
