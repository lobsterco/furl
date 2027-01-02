package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
)

func captureRun(t *testing.T, args ...string) (string, error) {
	t.Helper()
	prev := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := run(args)
	_ = w.Close()
	os.Stdout = prev
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		_ = r.Close()
		t.Fatal(err)
	}
	_ = r.Close()
	return buf.String(), runErr
}

func TestCLICloneHistoryFlags(t *testing.T) {
	base := t.TempDir()
	remoteDir := filepath.Join(base, "remote")
	remote := "file://" + remoteDir
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, src)
	if err := run([]string{"init", remote}); err != nil {
		t.Fatalf("init: %v", err)
	}
	writeDemoFile(t, src, "a.txt", "old\n")
	if err := run([]string{"commit", "old"}); err != nil {
		t.Fatal(err)
	}
	srcRepo, err := repo.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	commitOld := srcRepo.Info.Head
	if _, err := srcRepo.CreateTag(context.Background(), "v1", commitOld, false); err != nil {
		t.Fatalf("CreateTag v1: %v", err)
	}
	_ = srcRepo.Close()
	writeDemoFile(t, src, "a.txt", "new\n")
	if err := run([]string{"commit", "new"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"push"}); err != nil {
		t.Fatal(err)
	}

	chdir(t, base)
	if _, err := captureRun(t, "clone", remote, "bad-depth", "--depth", "-1"); err == nil {
		t.Fatal("clone --depth -1 succeeded")
	}
	if _, err := captureRun(t, "clone", remote, "bad-meta", "--metadata-only"); err == nil {
		t.Fatal("clone --metadata-only without --depth/--all-refs succeeded")
	}

	out, err := captureRun(t, "clone", remote, "hist", "--depth", "0", "--json")
	if err != nil {
		t.Fatalf("clone --depth 0 --json: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("clone JSON invalid: %v\n%s", err, out)
	}
	history, ok := decoded["history"].(map[string]any)
	if !ok {
		t.Fatalf("clone JSON missing history report: %s", out)
	}
	if commits, _ := history["commits"].(float64); commits < 2 {
		t.Fatalf("clone history commits = %v, want >= 2 (%s)", history["commits"], out)
	}
	if chunks, _ := history["chunks"].(float64); chunks == 0 {
		t.Fatalf("clone history chunks = %v, want > 0 (%s)", history["chunks"], out)
	}

	// The old commit must now be stored locally for the clone.
	cloned, err := repo.Open(filepath.Join(base, "hist"))
	if err != nil {
		t.Fatal(err)
	}
	rc, _, getErr := cloned.Local.Get(context.Background(), manifest.CommitKey(commitOld))
	if getErr != nil {
		t.Fatalf("old commit not cached locally: %v", getErr)
	}
	_ = rc.Close()
	var got bytes.Buffer
	if err := cloned.Cat(context.Background(), commitOld, "a.txt", &got); err != nil {
		t.Fatalf("cat old commit: %v", err)
	}
	if got.String() != "old\n" {
		t.Fatalf("old content = %q", got.String())
	}
	_ = cloned.Close()

	out, err = captureRun(t, "clone", remote, "meta", "--depth", "0", "--metadata-only", "--json")
	if err != nil {
		t.Fatalf("clone --metadata-only --json: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("clone metadata-only JSON invalid: %v\n%s", err, out)
	}
	history, ok = decoded["history"].(map[string]any)
	if !ok || history["metadata_only"] != true {
		t.Fatalf("clone metadata-only history report = %v (%s)", history, out)
	}

	out, err = captureRun(t, "clone", remote, "text", "--depth", "1")
	if err != nil {
		t.Fatalf("clone --depth 1 text: %v", err)
	}
	if !strings.Contains(out, "fetched history") {
		t.Fatalf("clone text history output missing: %q", out)
	}

	out, err = captureRun(t, "clone", remote, "allrefs", "--depth", "1", "--all-refs", "--json")
	if err != nil {
		t.Fatalf("clone --all-refs --json: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("clone all-refs JSON invalid: %v\n%s", err, out)
	}
	if history, ok = decoded["history"].(map[string]any); !ok {
		t.Fatalf("clone all-refs missing history: %s", out)
	}
	if refs, _ := history["refs"].(float64); refs < 2 {
		t.Fatalf("clone --all-refs refs = %v, want >= 2 (branch + tag) (%s)", history["refs"], out)
	}
}
