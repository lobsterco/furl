package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
)

func TestCLIInitPositionalParsing(t *testing.T) {
	base := t.TempDir()
	chdir(t, base)

	// Bare path is always a directory, never a remote.
	if err := run([]string{"init", "local-sub"}); err != nil {
		t.Fatalf("furl init local-sub: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "local-sub", ".furl", "repo.json")); err != nil {
		t.Fatalf("local-sub was not initialized as a repo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, ".furl")); !os.IsNotExist(err) {
		t.Fatalf("bare path was treated as a remote and initialized cwd: %v", err)
	}
	cfg, err := workspace.LoadRepoConfig(filepath.Join(base, "local-sub"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remote.URI != "" {
		t.Fatalf("local-only init bound unexpected remote %q", cfg.Remote.URI)
	}

	// Remote URI + dir creates the repo in dir bound to remote.
	remote := "file://" + filepath.Join(base, "remote")
	if err := run([]string{"init", remote, "with-remote"}); err != nil {
		t.Fatalf("furl init remote dir: %v", err)
	}
	cfg, err = workspace.LoadRepoConfig(filepath.Join(base, "with-remote"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remote.URI != remote {
		t.Fatalf("remote URI = %q, want %q", cfg.Remote.URI, remote)
	}

	// Single remote URI binds cwd.
	if err := os.MkdirAll(filepath.Join(base, "only-remote"), 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, filepath.Join(base, "only-remote"))
	if err := run([]string{"init", remote}); err != nil {
		t.Fatalf("furl init remote: %v", err)
	}
	cfg, err = workspace.LoadRepoConfig(filepath.Join(base, "only-remote"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Remote.URI != remote {
		t.Fatalf("single-arg remote URI = %q, want %q", cfg.Remote.URI, remote)
	}

	// Two positionals with a bare path first is rejected; extra positionals error.
	chdir(t, base)
	if err := run([]string{"init", "not-a-uri", remote}); err == nil || !strings.Contains(err.Error(), "first positional argument must be a remote URI") {
		t.Fatalf("expected first-positional remote error, got %v", err)
	}
	if err := run([]string{"init", "a", "b", "c"}); err == nil || !strings.Contains(err.Error(), "at most two positional arguments") {
		t.Fatalf("expected too-many-args error, got %v", err)
	}
}
