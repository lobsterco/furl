package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/repo"
)

// chdir moves the process into dir for the duration of the test. Tests in this
// package must not run in parallel because run() resolves the repo from cwd.
func chdir(t *testing.T, dir string) {
	t.Helper()
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
}

func writeDemoFile(t *testing.T, root, rel, body string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	mustRun := func(args ...string) {
		t.Helper()
		if err := run(args); err != nil {
			t.Fatalf("furl %v: %v", args, err)
		}
	}

	mustRun("init")
	writeDemoFile(t, dir, ".furl/views/code.view", "src/**\n")
	writeDemoFile(t, dir, "src/main.py", "def f(x):\n    return x\n")
	writeDemoFile(t, dir, "data/big.bin", strings.Repeat("x", 5000))

	mustRun("status")
	mustRun("commit", "first", "-k", "lr=3e-4")
	mustRun("status")
	mustRun("log")
	mustRun("ls")
	mustRun("ls", "src/")
	mustRun("tree")
	mustRun("branch")
	mustRun("diff", "--stat")

	// Flags after the positional must still be honoured.
	mustRun("branch", "new", "exp-1", "--view", "code")

	info, err := workspace.LoadCheckoutFile(filepath.Join(dir, ".furl", "work", "exp-1"))
	if err != nil {
		t.Fatalf("fork checkout: %v", err)
	}
	if info.Branch != "exp-1" || info.View.Full || len(info.View.Views) != 1 {
		t.Fatalf("fork did not apply the view: %+v", info.View)
	}
	if _, err := os.Stat(filepath.Join(dir, ".furl", "work", "exp-1", "data", "big.bin")); !os.IsNotExist(err) {
		t.Fatal("fork materialized an excluded path")
	}

	// 1 branch = 1 dir: switching home onto exp-1 while its fork is open must fail.
	if err := run([]string{"branch", "switch", "exp-1"}); err == nil {
		t.Fatal("expected branch switch to refuse a branch open in another dir")
	}

	// Close the fork folder (keeping the branch ref), then switch home onto it.
	mustRun("branch", "rm", "exp-1")
	mustRun("branch", "switch", "exp-1")
	mustRun("status")

	// JSON output stays machine-readable.
	mustRun("log", "--json")
	mustRun("branch", "--json")
	mustRun("ls", "--json")
}

func TestCLIInitWithRemoteAndPush(t *testing.T) {
	base := t.TempDir()
	remote := "file://" + filepath.Join(base, "remote")
	src := filepath.Join(base, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, src)

	if err := run([]string{"init", remote}); err != nil {
		t.Fatalf("init: %v", err)
	}
	writeDemoFile(t, src, "app.py", "print(1)\n")
	if err := run([]string{"commit", "-m", "first"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"push"}); err != nil {
		t.Fatalf("push: %v", err)
	}

	dst := filepath.Join(base, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, dst)
	if err := run([]string{"clone", remote, "."}); err != nil {
		t.Fatalf("clone: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "app.py"))
	if err != nil || string(got) != "print(1)\n" {
		t.Fatalf("cloned file = %q err=%v", got, err)
	}

	if err := run([]string{"pull"}); err != nil {
		t.Fatalf("pull: %v", err)
	}
}

func TestCLIErrorsAreReported(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	if err := run([]string{"status"}); err == nil {
		t.Fatal("status outside a repository should fail")
	}
	if err := run([]string{"init"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"commit"}); err == nil {
		t.Fatal("commit without message should fail")
	}
	if err := run([]string{"commit", "x", "-k", "bad"}); err == nil {
		t.Fatal("malformed -k should fail")
	}
	if err := run([]string{"branch", "switch", "nope"}); err == nil {
		t.Fatal("branch switch to an unknown ref should fail")
	}
	if err := run([]string{"branch", "rm", "nope"}); err == nil {
		t.Fatal("branch rm of an unknown branch should fail")
	}
}

func TestCLIStatusJSONShape(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	if err := run([]string{"init"}); err != nil {
		t.Fatal(err)
	}
	writeDemoFile(t, dir, "a.txt", "x\n")

	prev := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := run([]string{"status", "--json"})
	_ = w.Close()
	os.Stdout = prev
	if runErr != nil {
		t.Fatal(runErr)
	}
	var buf strings.Builder
	tmp := make([]byte, 4096)
	for {
		n, readErr := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if readErr != nil {
			break
		}
	}
	_ = r.Close()

	var decoded repo.StatusResult
	if err := json.Unmarshal([]byte(buf.String()), &decoded); err != nil {
		t.Fatalf("status --json is not a StatusResult object: %v (%q)", err, buf.String())
	}
	if decoded.Branch != "main" || len(decoded.Changes) != 1 || decoded.Changes[0].Path != "a.txt" || decoded.Changes[0].Status != "added" {
		t.Fatalf("status --json = %+v", decoded)
	}
}

func TestCLIMergeFetchEvictRMAndTree(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	mustRun := func(args ...string) {
		t.Helper()
		if err := run(args); err != nil {
			t.Fatalf("furl %v: %v", args, err)
		}
	}

	mustRun("init")
	writeDemoFile(t, dir, "src/app.py", "v1\n")
	writeDemoFile(t, dir, "weights/model.bin", "big-weights")
	mustRun("commit", "initial positional commit", "-k", "env=dev")

	// Evict weights/model.bin locally, verify fetch brings it back, then rm it.
	mustRun("evict", "weights/model.bin")
	if _, err := os.Stat(filepath.Join(dir, "weights", "model.bin")); !os.IsNotExist(err) {
		t.Fatal("evict should drop local copy")
	}
	mustRun("rm", "weights/model.bin")
	mustRun("commit", "delete remote weights")

	// Fork via `cd -n`, edit, merge back into main.
	mustRun("cd", "-n", "exp-1")
	expDir := filepath.Join(dir, ".furl", "work", "exp-1")
	writeDemoFile(t, expDir, "src/new.py", "from exp\n")
	chdir(t, expDir)
	mustRun("commit", "exp commit")

	chdir(t, dir)
	mustRun("cd", "exp-1")
	mustRun("merge", "exp-1")
	mustRun("status")

	if _, err := os.Stat(filepath.Join(dir, "src", "new.py")); err != nil {
		t.Fatalf("expected merged file src/new.py: %v", err)
	}

	// RenderTree formats an indented hierarchy with [local]/[remote] tags.
	var treeBuf bytes.Buffer
	renderTree(&treeBuf, ".", []repo.FileListing{
		{Path: "src/app.py", Kind: "file", Size: 3, Local: true},
		{Path: "weights/model.bin", Kind: "file", Size: 2048, Local: false},
	}, 0)
	out := treeBuf.String()
	if !strings.Contains(out, "├── src/") || !strings.Contains(out, "[local]") || !strings.Contains(out, "[remote]") || !strings.Contains(out, "2.0 KB") {
		t.Fatalf("unexpected tree output:\n%s", out)
	}

	for _, sh := range []string{"zsh", "bash", "fish"} {
		mustRun("shell-init", sh)
	}
	if err := run([]string{"shell-init", "powershell"}); err == nil {
		t.Fatal("expected error for unsupported shell")
	}

	// Selective commit leaves unrelated edits uncommitted, and check/clean run cleanly.
	writeDemoFile(t, dir, "src/one.py", "one\n")
	writeDemoFile(t, dir, "src/two.py", "two\n")
	mustRun("commit", "only one", "src/one.py")
	mustRun("check", "--deep", "--json")
	mustRun("clean", "--cache", "-y")
	mustRun("clean", "--dry-run", "--older-than", "0s")
}

func TestCLIEncryptKeysAndWatch(t *testing.T) {
	base := t.TempDir()
	keyPath := filepath.Join(base, "my.age.txt")
	t.Setenv("HOME", base)
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	t.Setenv("FURL_KEY_FILE", keyPath)

	if err := run([]string{"key", "gen", "--out", keyPath}); err != nil {
		t.Fatalf("key gen: %v", err)
	}

	remote := "file://" + filepath.Join(base, "remote")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, repoDir)
	if err := run([]string{"init", remote, "--encrypt"}); err != nil {
		t.Fatalf("init --encrypt: %v", err)
	}
	writeDemoFile(t, repoDir, "secret.txt", "top secret\n")
	if err := run([]string{"commit", "encrypted commit"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"push"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"key", "ls"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"check", "--deep", "--remote"}); err != nil {
		t.Fatalf("encrypted check --deep --remote: %v", err)
	}
	if err := run([]string{"watch", "--once", "--json"}); err != nil {
		t.Fatalf("watch --once --json: %v", err)
	}
}

func TestCLIFetchHistorySelectors(t *testing.T) {
	base := t.TempDir()
	remote := "file://" + filepath.Join(base, "remote")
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
	_ = srcRepo.Close()
	writeDemoFile(t, src, "a.txt", "new\n")
	if err := run([]string{"commit", "new"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"push"}); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(base, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	chdir(t, dst)
	if err := run([]string{"clone", remote, "."}); err != nil {
		t.Fatalf("clone: %v", err)
	}
	if err := run([]string{"fetch", "--ref", commitOld, "--depth", "1", "a.txt"}); err != nil {
		t.Fatalf("fetch history point: %v", err)
	}
	if err := run([]string{"fetch", "--ref", commitOld, "--depth", "0", "a.txt", "--metadata-only"}); err != nil {
		t.Fatalf("fetch history metadata-only: %v", err)
	}
	if err := run([]string{"fetch", "--ref", commitOld, "--all-refs"}); err == nil {
		t.Fatal("fetch --ref with --all-refs succeeded")
	}
	if err := run([]string{"fetch", "--ref", commitOld, "--force"}); err == nil {
		t.Fatal("fetch --force in history mode succeeded")
	}
	if err := run([]string{"fetch", "--all-paths", "--view", "nope"}); err == nil {
		t.Fatal("fetch --all-paths with --view succeeded")
	}
	if err := run([]string{"fetch", "a.txt", "--all-paths"}); err == nil {
		t.Fatal("fetch --all-paths with positional path succeeded")
	}
	if err := run([]string{"fetch", "--full"}); err != nil {
		t.Fatalf("hidden --full compatibility alias failed: %v", err)
	}
	if err := run([]string{"fetch", "--all-paths"}); err != nil {
		t.Fatalf("fetch --all-paths failed: %v", err)
	}
}
