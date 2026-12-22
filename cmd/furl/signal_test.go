package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
)

func TestSignalExitCodes(t *testing.T) {
	if got := signalExitCode(os.Interrupt); got != 130 {
		t.Fatalf("SIGINT exit = %d, want 130", got)
	}
	if got := signalExitCode(syscall.SIGTERM); got != 143 {
		t.Fatalf("SIGTERM exit = %d, want 143", got)
	}
}

func TestRunWithContextCanceledInitCleansUp(t *testing.T) {
	base := t.TempDir()
	chdir(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runWithContext(ctx, []string{"init"})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled init error = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(filepath.Join(base, ".furl")); !os.IsNotExist(statErr) {
		t.Fatalf("canceled init left .furl behind: %v", statErr)
	}
}

func TestRunWithContextCanceledCommitDoesNotAdvanceHead(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	if err := run([]string{"init"}); err != nil {
		t.Fatalf("init: %v", err)
	}
	writeDemoFile(t, dir, "a.txt", "v1\n")
	if err := run([]string{"commit", "base"}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	before, err := workspace.LoadCheckoutFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeDemoFile(t, dir, "a.txt", "v2\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = runWithContext(ctx, []string{"commit", "canceled"})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled commit error = %v, want context.Canceled", err)
	}
	after, err := workspace.LoadCheckoutFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if after.Head != before.Head {
		t.Fatalf("canceled commit moved HEAD: %s -> %s", before.Head, after.Head)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(got) != "v2\n" {
		t.Fatalf("canceled commit changed working file: %q", got)
	}
}
