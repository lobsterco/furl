package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lobsterco/furl/pkg/repo"
	"golang.org/x/crypto/ssh"
)

var (
	buildOnce sync.Once
	builtBin  string
	buildErr  error
)

func furlBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "furl-blackbox-bin-*")
		if err != nil {
			buildErr = err
			return
		}
		bin := filepath.Join(dir, "furl")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("build furl binary: %v\n%s", err, string(out))
			return
		}
		builtBin = bin
	})
	if buildErr != nil {
		t.Fatalf("%v", buildErr)
	}
	return builtBin
}

func runFurl(t *testing.T, bin, dir string, extraEnv []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func mustFurl(t *testing.T, bin, dir string, extraEnv []string, args ...string) string {
	t.Helper()
	out, errOut, err := runFurl(t, bin, dir, extraEnv, args...)
	if err != nil {
		t.Fatalf("furl %v in %s failed: %v\nstdout: %s\nstderr: %s", args, dir, err, out, errOut)
	}
	return out
}

// TestBlackBoxCLIWorkflowAndPlugin executes the compiled `furl` binary as a
// real subprocess across init, positional commit, branch new, merge (json,
// incoming, conflict synthesis), ls/tree, diff --json, and an external plugin.
func TestBlackBoxCLIWorkflowAndPlugin(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()

	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "src/train.py", "lr = 1e-3\n")
	writeDemoFile(t, dir, "data/metrics.csv", "epoch,loss\n1,0.5\n")
	writeDemoFile(t, dir, "notes.custom", "v1\n")
	mustFurl(t, bin, dir, nil, "commit", "base", "-k", "run=0")

	// Verify `furl ls` is directory-scoped by default and `-R` lists recursively.
	lsOut := mustFurl(t, bin, dir, nil, "ls")
	if !strings.Contains(lsOut, "[local ") || !strings.Contains(lsOut, "src/") || !strings.Contains(lsOut, "notes.custom") || strings.Contains(lsOut, "src/train.py") {
		t.Fatalf("unexpected directory-scoped ls output:\n%s", lsOut)
	}
	lsRec := mustFurl(t, bin, dir, nil, "ls", "-R")
	if !strings.Contains(lsRec, "src/train.py") || !strings.Contains(lsRec, "data/metrics.csv") {
		t.Fatalf("unexpected recursive ls -R output:\n%s", lsRec)
	}
	treeOut := mustFurl(t, bin, dir, nil, "tree")
	if !strings.Contains(treeOut, "src/") || !strings.Contains(treeOut, "[local]") {
		t.Fatalf("unexpected tree output:\n%s", treeOut)
	}

	// Fork exp-1 via real subprocess and capture printed directory on stdout.
	expOut := mustFurl(t, bin, dir, nil, "branch", "new", "exp-1")
	expDir := strings.Trim(expOut, " \t\r\n\v\f")
	writeDemoFile(t, expDir, "src/train.py", "lr = 3e-4\n")
	writeDemoFile(t, expDir, "src/helper.py", "def ok(): return True\n")
	mustFurl(t, bin, expDir, nil, "commit", "exp changes")

	// Diverge main on src/train.py.
	writeDemoFile(t, dir, "src/train.py", "lr = 5e-4\n")
	mustFurl(t, bin, dir, nil, "commit", "main changes")

	// Merge --json into main; conflicts make it exit nonzero while still
	// emitting structured JSON on stdout (stdout stays clean JSON).
	mergeJSON, _, mergeErr := runFurl(t, bin, dir, nil, "merge", "exp-1", "-m", "synthesized merge", "--json")
	if mergeErr == nil {
		t.Fatalf("conflicted merge must exit nonzero")
	}
	var merged struct {
		Base      string `json:"base"`
		Pending   bool   `json:"pending"`
		Committed bool   `json:"committed"`
		Incoming  []struct {
			Path    string `json:"path"`
			Applied bool   `json:"applied"`
		} `json:"incoming"`
		Conflicts []struct {
			Path       string `json:"path"`
			BaseFile   string `json:"base_file"`
			TheirsFile string `json:"theirs_file"`
		} `json:"conflicts"`
	}
	if err := json.Unmarshal([]byte(mergeJSON), &merged); err != nil {
		t.Fatalf("merge --json invalid: %v\n%s", err, mergeJSON)
	}
	if !merged.Pending || merged.Committed || merged.Base == "" || len(merged.Incoming) != 1 || !merged.Incoming[0].Applied || len(merged.Conflicts) != 1 {
		t.Fatalf("unexpected merge report: %+v", merged)
	}
	if _, err := os.Stat(merged.Conflicts[0].TheirsFile); err != nil {
		t.Fatalf("conflict theirs copy missing: %v", err)
	}

	// status --json exposes the pending merge and conflict state.
	statusJSON := mustFurl(t, bin, dir, nil, "status", "--json")
	var st struct {
		Merge *struct {
			Ref       string `json:"ref"`
			Remaining int    `json:"remaining"`
			Conflicts []struct {
				Path     string `json:"path"`
				Resolved bool   `json:"resolved"`
				Edited   bool   `json:"edited"`
			} `json:"conflicts"`
		} `json:"merge"`
	}
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatalf("status --json invalid: %v\n%s", err, statusJSON)
	}
	if st.Merge == nil || st.Merge.Ref != "exp-1" || st.Merge.Remaining != 1 || len(st.Merge.Conflicts) != 1 || st.Merge.Conflicts[0].Resolved {
		t.Fatalf("unexpected status merge section: %+v", st.Merge)
	}
	statusText := mustFurl(t, bin, dir, nil, "status")
	for _, want := range []string{"merging exp-1", "1 conflict remaining", "conflict", "src/train.py", ".furl/merge/exp-1/theirs/src/train.py"} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("human status missing %q:\n%s", want, statusText)
		}
	}

	// Abort rolls back the incoming file and restores the conflict path.
	mustFurl(t, bin, dir, nil, "merge", "--abort", "-y")
	if _, err := os.Stat(filepath.Join(dir, "src", "helper.py")); !os.IsNotExist(err) {
		t.Fatalf("abort should remove incoming src/helper.py: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "src", "train.py")); err != nil || string(got) != "lr = 5e-4\n" {
		t.Fatalf("abort should restore src/train.py to ours, got %q err=%v", got, err)
	}
	// status after abort no longer reports a merge.
	statusJSON = mustFurl(t, bin, dir, nil, "status", "--json")
	if strings.Contains(statusJSON, "\"merge\"") || strings.Contains(statusJSON, "\"merging\"") {
		t.Fatalf("status after abort should be clean:\n%s", statusJSON)
	}

	// Merge again, resolve the conflict, and verify the last resolve auto-commits
	// a two-parent merge commit with the stored message.
	_, _, mergeErr = runFurl(t, bin, dir, nil, "merge", "exp-1", "-m", "synthesized merge", "--json")
	if mergeErr == nil {
		t.Fatalf("second conflicted merge must exit nonzero")
	}
	writeDemoFile(t, dir, "src/train.py", "lr = 4e-4\n")
	resolveJSON := mustFurl(t, bin, dir, nil, "merge", "--resolve", "src/train.py", "--json")
	var resolved struct {
		Committed bool   `json:"committed"`
		Commit    string `json:"commit"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal([]byte(resolveJSON), &resolved); err != nil {
		t.Fatalf("merge --resolve --json invalid: %v\n%s", err, resolveJSON)
	}
	if !resolved.Committed || resolved.Commit == "" || resolved.Message != "synthesized merge" {
		t.Fatalf("unexpected resolve report: %+v", resolved)
	}
	if _, err := os.Stat(filepath.Join(dir, "src", "helper.py")); err != nil {
		t.Fatalf("resolved merge should keep incoming src/helper.py: %v", err)
	}

	logJSON := mustFurl(t, bin, dir, nil, "log", "--json")
	var logEntries []struct {
		Parents []string `json:"parents"`
		Message string   `json:"message"`
	}
	if err := json.Unmarshal([]byte(logJSON), &logEntries); err != nil {
		t.Fatalf("log --json invalid: %v", err)
	}
	if len(logEntries) == 0 || len(logEntries[0].Parents) != 2 || logEntries[0].Message != "synthesized merge" {
		t.Fatalf("expected 2 parents on synthesized merge commit, got %+v", logEntries[0])
	}

	// External diff plugin discovered via PATH.
	pluginDir := t.TempDir()
	pluginPath := filepath.Join(pluginDir, "furl-diff-custom")
	pluginScript := "#!/bin/sh\necho '{\"version\":1,\"adapter\":\"custom-cli\",\"path\":\"notes.custom\",\"status\":\"modified\",\"summary\":\"external plugin ok\"}'\n"
	if err := os.WriteFile(pluginPath, []byte(pluginScript), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDemoFile(t, dir, "notes.custom", "v2\n")
	diffOut := mustFurl(t, bin, dir, []string{"PATH=" + pluginDir + string(os.PathListSeparator) + os.Getenv("PATH"), "FURL_ALLOW_DIFF_PLUGINS=1"}, "diff", "--json")
	var report struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Files []struct {
			Adapter string `json:"adapter"`
			Summary string `json:"summary"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(diffOut), &report); err != nil {
		t.Fatalf("diff --json invalid: %v\n%s", err, diffOut)
	}
	if report.From != "HEAD" || report.To != "working-tree" {
		t.Fatalf("unexpected diff labels: %q -> %q", report.From, report.To)
	}
	if len(report.Files) != 1 || report.Files[0].Summary != "external plugin ok" {
		t.Fatalf("external plugin was not invoked: %+v", report.Files)
	}
}

// TestBlackBoxShellInitZshAndBash verifies that the shell wrapper emitted by
// `furl shell-init` actually changes the parent shell's working directory for
// `furl cd -n`, `furl branch cd`, and `furl cd`.
func TestBlackBoxShellInitZshAndBash(t *testing.T) {
	bin := furlBinary(t)
	binDir := filepath.Dir(bin)
	dir := t.TempDir()

	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "a.txt", "hello\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	wantRoot, _ := filepath.EvalSymlinks(dir)

	for _, shell := range []string{"zsh", "bash"} {
		shellPath, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		t.Run(shell, func(t *testing.T) {
			branch := "exp-" + shell
			script := fmt.Sprintf(`eval "$(furl shell-init %s)" && furl cd -n %s && pwd && furl cd && pwd && furl branch cd %s && pwd`, shell, branch, branch)
			cmd := exec.Command(shellPath, "-c", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s shell-init failed: %v\n%s", shell, err, string(out))
			}
			lines := strings.Split(strings.Trim(string(out), " \t\r\n\v\f"), "\n")
			if len(lines) != 3 {
				t.Fatalf("expected 3 pwd lines, got %q", string(out))
			}
			wantBranch, _ := filepath.EvalSymlinks(filepath.Join(dir, ".furl", "work", branch))
			got1, _ := filepath.EvalSymlinks(lines[0])
			got2, _ := filepath.EvalSymlinks(lines[1])
			got3, _ := filepath.EvalSymlinks(lines[2])
			if got1 != wantBranch || got2 != wantRoot || got3 != wantBranch {
				t.Fatalf("%s cd dirs = (%q, %q, %q), want (%q, %q, %q)", shell, got1, got2, got3, wantBranch, wantRoot, wantBranch)
			}
		})
	}
}

// TestBlackBoxMultiProcessConcurrency exercises real cross-process concurrency:
//  1. Six separate `furl` OS processes concurrently committing across 6 forks
//     sharing one SQLite state.db (WAL + busy_timeout).
//  2. Four separate `furl` OS processes racing `furl push` to `main` on one
//     shared remote simultaneously — asserting exactly 1 winner and 3 clean
//     rejections.
func TestBlackBoxMultiProcessConcurrency(t *testing.T) {
	bin := furlBinary(t)
	remote := "file://" + filepath.Join(t.TempDir(), "remote")

	primaryDir := t.TempDir()
	mustFurl(t, bin, primaryDir, nil, "init", remote)
	writeDemoFile(t, primaryDir, "base.txt", "seed\n")
	mustFurl(t, bin, primaryDir, nil, "commit", "seed")
	mustFurl(t, bin, primaryDir, nil, "push")

	const numForks = 6
	forkDirs := make([]string, numForks)
	for i := 0; i < numForks; i++ {
		name := fmt.Sprintf("worker-%d", i)
		forkDirs[i] = strings.Trim(mustFurl(t, bin, primaryDir, nil, "branch", "new", name), " \t\r\n\v\f")
		writeDemoFile(t, forkDirs[i], fmt.Sprintf("w%d.txt", i), fmt.Sprintf("payload-%d\n", i))
	}

	var wg sync.WaitGroup
	errs := make(chan error, numForks*2)
	for i := 0; i < numForks; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, errOut, err := runFurl(t, bin, forkDirs[i], nil, "status"); err != nil {
				errs <- fmt.Errorf("worker-%d status: %v (%s)", i, err, errOut)
				return
			}
			if _, errOut, err := runFurl(t, bin, forkDirs[i], nil, "commit", fmt.Sprintf("worker %d commit", i)); err != nil {
				errs <- fmt.Errorf("worker-%d commit: %v (%s)", i, err, errOut)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("multi-process state.db race failed: %v", err)
	}

	const numRacers = 4
	cloneDirs := make([]string, numRacers)
	for i := 0; i < numRacers; i++ {
		cdir := t.TempDir()
		mustFurl(t, bin, cdir, nil, "clone", remote, ".")
		writeDemoFile(t, cdir, fmt.Sprintf("racer_%d.txt", i), fmt.Sprintf("racer %d\n", i))
		mustFurl(t, bin, cdir, nil, "commit", fmt.Sprintf("racer %d", i))
		cloneDirs[i] = cdir
	}

	var (
		pushWG sync.WaitGroup
		mu     sync.Mutex
		wins   int
		losses int
		other  []string
	)
	for i := 0; i < numRacers; i++ {
		i := i
		pushWG.Add(1)
		go func() {
			defer pushWG.Done()
			_, errOut, err := runFurl(t, bin, cloneDirs[i], nil, "push")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case strings.Contains(errOut, "pull") || strings.Contains(errOut, "changing"):
				losses++
			default:
				other = append(other, fmt.Sprintf("racer %d: %v (%s)", i, err, errOut))
			}
		}()
	}
	pushWG.Wait()
	if len(other) > 0 {
		t.Fatalf("unexpected push errors: %v", other)
	}
	if wins != 1 || losses != numRacers-1 {
		t.Fatalf("push race want 1 winner and %d clean rejections, got %d/%d", numRacers-1, wins, losses)
	}
}

func TestBlackBoxSubdirConfigAndSignedCommits(t *testing.T) {
	bin := furlBinary(t)
	home := t.TempDir()
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"SSH_AUTH_SOCK=",
		"FURL_AUTHOR=",
		"FURL_AUTHOR_NAME=",
		"FURL_AUTHOR_EMAIL=",
		"FURL_COMMIT_SIGN=",
		"FURL_SIGNING_KEY=",
	}

	// Generate an SSH Ed25519 keypair for signing.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubLine := strings.Trim(string(ssh.MarshalAuthorizedKey(sshPub)), " \t\r\n")
	keyDir := t.TempDir()
	privPath := filepath.Join(keyDir, "id_ed25519")
	pemBlock, err := ssh.MarshalPrivateKey(priv, "cli-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	mustFurl(t, bin, root, env, "init")
	mustFurl(t, bin, root, env, "identity", "set", "--global", "--name", "Taylor Dev")
	mustFurl(t, bin, root, env, "identity", "set", "--email", "taylor@furl.sh", "--signing-key", privPath)

	idOut := mustFurl(t, bin, root, env, "identity")
	if !strings.Contains(idOut, "taylor@furl.sh") || !strings.Contains(idOut, "(local)") {
		t.Fatalf("identity output unexpected: %q", idOut)
	}

	// Create files in two subdirs + .furl/allowed_signers.
	writeDemoFile(t, root, ".furl/allowed_signers", "taylor@furl.sh "+pubLine+"\n")
	writeDemoFile(t, root, "services/fleet/app.go", "package fleet\n")
	writeDemoFile(t, root, "apps/web/index.ts", "export const x = 1\n")

	// Run from inside services/fleet: `furl status .` must show ONLY services/fleet/app.go!
	fleetDir := filepath.Join(root, "services", "fleet")
	stFleet := mustFurl(t, bin, fleetDir, env, "status", ".")
	if !strings.Contains(stFleet, "services/fleet/app.go") || strings.Contains(stFleet, "apps/web/index.ts") {
		t.Fatalf("subdir `furl status .` output = %q", stFleet)
	}

	// Commit ONLY services/fleet from inside services/fleet, signed with -S!
	mustFurl(t, bin, fleetDir, env, "commit", "-S", "fleet signed commit", ".")

	// apps/web/index.ts must still be uncommitted!
	stRoot := mustFurl(t, bin, root, env, "status")
	if !strings.Contains(stRoot, "apps/web/index.ts") || strings.Contains(stRoot, "services/fleet/app.go") {
		t.Fatalf("after subdir commit, root status = %q", stRoot)
	}

	// `furl ls` from inside services/fleet defaults to cwd and lists immediate children.
	lsFleet := mustFurl(t, bin, fleetDir, env, "ls")
	if !strings.Contains(lsFleet, "app.go") || strings.Contains(lsFleet, "index.ts") {
		t.Fatalf("subdir `furl ls` = %q", lsFleet)
	}

	// Commit .furl/allowed_signers so verify trusts our key cleanly, and test verify + log --show-signature.
	mustFurl(t, bin, root, env, "commit", "-S", "add allowed signers", ".furl/allowed_signers")
	verifyOut := mustFurl(t, bin, fleetDir, env, "verify", "HEAD")
	if !strings.Contains(verifyOut, "GOOD (trusted)") || !strings.Contains(verifyOut, "Taylor Dev <taylor@furl.sh>") {
		t.Fatalf("verify output = %q", verifyOut)
	}
	logOut := mustFurl(t, bin, fleetDir, env, "log", "--show-signature", "-n", "3")
	if !strings.Contains(logOut, "[✓ signed]") || !strings.Contains(logOut, "Taylor Dev <taylor@furl.sh>") {
		t.Fatalf("log --show-signature output = %q", logOut)
	}

	// Regression: `furl diff` path vs ref disambiguation matrix:
	// - deleted file against HEAD
	// - glob pattern against HEAD
	// - prefix typo (`services/fle`) rejected as unknown ref or path (not silent empty diff)
	// - file deleted in HEAD still diffable via `furl diff <older-ref> <path>`
	// - explicit `--` path separator
	if err := os.Remove(filepath.Join(root, "services/fleet/app.go")); err != nil {
		t.Fatal(err)
	}
	delDiff := mustFurl(t, bin, root, env, "diff", "services/fleet/app.go")
	if !strings.Contains(delDiff, "D services/fleet/app.go") || !strings.Contains(delDiff, "-package fleet") {
		t.Fatalf("diff on deleted file = %q", delDiff)
	}
	globDiff := mustFurl(t, bin, root, env, "diff", "services/**/*.go")
	if !strings.Contains(globDiff, "D services/fleet/app.go") {
		t.Fatalf("diff with glob = %q", globDiff)
	}
	typoCmd := exec.Command(bin, "diff", "services/fle")
	typoCmd.Dir = root
	typoCmd.Env = append(os.Environ(), env...)
	if out, err := typoCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "unknown ref or path") {
		t.Fatalf("prefix typo should error, got err=%v out=%q", err, string(out))
	}
	// Commit the deletion; diffing against an older branch that still has the file must work.
	mustFurl(t, bin, root, env, "branch", "new", "before-del")
	mustFurl(t, bin, root, env, "commit", "-S", "delete fleet app", "services/fleet/app.go")
	oldRefDiff := mustFurl(t, bin, root, env, "diff", "before-del", "services/fleet/app.go")
	if !strings.Contains(oldRefDiff, "D services/fleet/app.go") {
		t.Fatalf("diff <old-ref> <deleted-path> = %q", oldRefDiff)
	}
	sepDiff := mustFurl(t, bin, root, env, "diff", "before-del", "--", "services/fleet/app.go")
	if !strings.Contains(sepDiff, "D services/fleet/app.go") {
		t.Fatalf("diff <old-ref> -- <path> = %q", sepDiff)
	}

	// A cryptographically valid signature from a principal not listed in
	// allowed_signers must make `furl verify` exit non-zero.
	mustFurl(t, bin, root, env, "identity", "set", "--email", "other@furl.sh")
	writeDemoFile(t, root, "other.txt", "untrusted principal\n")
	mustFurl(t, bin, root, env, "commit", "-S", "untrusted principal", "other.txt")
	vOut, vErrOut, vErr := runFurl(t, bin, root, env, "verify", "HEAD")
	if vErr == nil || !strings.Contains(vOut+vErrOut, "not trusted") {
		t.Fatalf("verify with untrusted allowed_signers should fail, err=%v out=%q stderr=%q", vErr, vOut, vErrOut)
	}
}

func TestBlackBoxHelpConsistency(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()

	// Every help invocation form (including recursive/repeated forms) must exit
	// 0, print usage, and never crash or leak "flag: help requested".
	cases := [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"help", "help"},
		{"help", "-h"},
		{"help", "--help"},
		{"-h", "-h"},
		{"help", "version"},
		{"help", "diff"},
		{"diff", "-h"},
		{"diff", "--help"},
		{"diff", "help"},
		{"help", "log"},
		{"log", "-h"},
		{"log", "help"},
		{"help", "push", "main"},
		{"help", "pull", "main"},
		{"help", "branch"},
		{"branch", "-h"},
		{"branch", "help"},
		{"branch", "help", "help"},
		{"help", "branch", "help"},
		{"branch", "new", "-h"},
		{"branch", "new", "help"},
		{"help", "branch", "new"},
		{"help", "restore"},
		{"restore", "help"},
		{"help", "reset"},
		{"reset", "-h"},
		{"reset", "help"},
		{"remote", "probe", "-h"},
		{"help", "remote", "probe"},
		{"key", "-h"},
		{"key", "help", "help"},
		{"help", "key", "help"},
		{"key", "add", "help"},
		{"identity", "-h"},
		{"identity", "help"},
		{"help", "identity"},
		{"identity", "set", "-h"},
		{"help", "identity", "set"},
		{"ignore", "-h"},
		{"ignore", "check", "-h"},
		{"settings", "-h"},
		{"settings", "help"},
		{"help", "settings"},
		{"shell-init", "-h"},
	}
	for _, args := range cases {
		out := mustFurl(t, bin, dir, nil, args...)
		if strings.Contains(out, "flag: help requested") {
			t.Fatalf("furl %v printed flag.ErrHelp: %q", args, out)
		}
		if !strings.Contains(out, "usage:") {
			t.Fatalf("furl %v missing usage header: %q", args, out)
		}
	}

	// `furl diff -h` must include synopsis, examples, and flags.
	diffHelp := mustFurl(t, bin, dir, nil, "diff", "-h")
	for _, want := range []string{"furl diff [from] [to] [paths...]", "Examples:", "-web", "-stat"} {
		if !strings.Contains(diffHelp, want) {
			t.Fatalf("furl diff -h missing %q:\n%s", want, diffHelp)
		}
	}

	// `settings -h`, `settings help`, and `help settings` emit identical output.
	setH := mustFurl(t, bin, dir, nil, "settings", "-h")
	setWord := mustFurl(t, bin, dir, nil, "settings", "help")
	setPrefix := mustFurl(t, bin, dir, nil, "help", "settings")
	if setH != setWord || setH != setPrefix || !strings.Contains(setH, "--json") {
		t.Fatalf("settings help outputs diverged or incomplete:\n-h=%q\nhelp=%q\nprefix=%q", setH, setWord, setPrefix)
	}

	// `branch -h` and `key -h` must document `-json`.
	if !strings.Contains(mustFurl(t, bin, dir, nil, "branch", "-h"), "-json") {
		t.Fatal("branch -h missing -json")
	}
	if !strings.Contains(mustFurl(t, bin, dir, nil, "key", "-h"), "-json") {
		t.Fatal("key -h missing -json")
	}

	// Bad flags must keep stdout completely empty and exit non-zero.
	badCmd := exec.Command(bin, "diff", "--bogus-flag")
	badCmd.Dir = dir
	var badStdout, badStderr bytes.Buffer
	badCmd.Stdout = &badStdout
	badCmd.Stderr = &badStderr
	if err := badCmd.Run(); err == nil {
		t.Fatal("expected bad flag to exit non-zero")
	}
	if badStdout.Len() != 0 {
		t.Fatalf("bad flag wrote to stdout: %q", badStdout.String())
	}

	// Shell wrapper (`furl shell-init`) must pass `furl cd -h` and `furl branch cd -h`
	// directly to stdout without feeding help text into `builtin cd`.
	binDir := filepath.Dir(bin)
	for _, shell := range []string{"zsh", "bash"} {
		shellPath, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		script := fmt.Sprintf(`eval "$(furl shell-init %s)" && furl cd -h && furl branch cd -h && furl cd help`, shell)
		cmd := exec.Command(shellPath, "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s shell-init cd help failed: %v\n%s", shell, err, string(out))
		}
		if !strings.Contains(string(out), "usage: furl cd") {
			t.Fatalf("%s shell-init cd help missing usage:\n%s", shell, string(out))
		}
	}
}

// TestBlackBoxShortLongFlagsAndGroupedHelp verifies both:
//  1. Cobra-style grouped `-short, --long` help formatting across commands.
//  2. Real CLI execution of every short and long flag alias (including
//     `cd --new`, `commit --message/--meta`, `log --limit`, `branch rm -f -D`,
//     `clone -b`, `evict -f`, `rm -f`, `config -g`, `key gen -o`, `key add -l`,
//     `key rm -f`, and `init -e`).
func TestBlackBoxShortLongFlagsAndGroupedHelp(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()

	// 1. Grouped `-short, --long` help output check.
	helpExpectations := []struct {
		args  []string
		wants []string
	}{
		{[]string{"init", "-h"}, []string{"-e, --encrypt", "-S, --sign"}},
		{[]string{"clone", "-h"}, []string{"-b, --branch string", "--all-paths"}},
		{[]string{"commit", "-h"}, []string{"-m, --message string", "-k, --meta value", "-S, --sign"}},
		{[]string{"log", "-h"}, []string{"-n, --limit int"}},
		{[]string{"branch", "rm", "-h"}, []string{"-D, --delete-branch", "-f, --force", "-y, --yes"}},
		{[]string{"cd", "-h"}, []string{"-n, --new"}},
		{[]string{"ls", "-h"}, []string{"-R, --recursive"}},
		{[]string{"evict", "-h"}, []string{"-f, --force"}},
		{[]string{"rm", "-h"}, []string{"-f, --force"}},
		{[]string{"identity", "set", "-h"}, []string{"-g, --global", "-S, --sign"}},
		{[]string{"ignore", "set", "-h"}, []string{"-g, --global"}},
		{[]string{"clean", "-h"}, []string{"-y, --yes"}},
		{[]string{"key", "gen", "-h"}, []string{"-o, --out string"}},
		{[]string{"key", "add", "-h"}, []string{"-l, --label string"}},
		{[]string{"key", "rm", "-h"}, []string{"-f, --force", "-y, --yes"}},
		{[]string{"remote", "rm", "-h"}, []string{"-y, --yes"}},
		{[]string{"branch", "new", "-h"}, []string{"furl branch new <name>"}},
	}
	for _, tc := range helpExpectations {
		out := mustFurl(t, bin, tmp, nil, tc.args...)
		for _, want := range tc.wants {
			if !strings.Contains(out, want) {
				t.Fatalf("furl %v help missing %q:\n%s", tc.args, want, out)
			}
		}
	}

	// 2. Functional exercise of every short/long alias.
	remote := "file://" + filepath.Join(tmp, "remote")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, repoDir, nil, "init", remote)
	writeDemoFile(t, repoDir, "a.txt", "v1\n")
	writeDemoFile(t, repoDir, "b.txt", "v1\n")

	// commit --message + --meta
	mustFurl(t, bin, repoDir, nil, "commit", "--message", "first commit", "--meta", "lr=1e-4")
	writeDemoFile(t, repoDir, "a.txt", "v2\n")
	mustFurl(t, bin, repoDir, nil, "commit", "-m", "second commit", "-k", "lr=3e-4")
	mustFurl(t, bin, repoDir, nil, "push")

	// log --limit 1 returns only the latest commit (and includes meta).
	logOut := mustFurl(t, bin, repoDir, nil, "log", "--limit", "1")
	if !strings.Contains(logOut, "second commit") || !strings.Contains(logOut, "lr=3e-4") || strings.Contains(logOut, "first commit") {
		t.Fatalf("log --limit 1 unexpected output:\n%s", logOut)
	}

	// cd --new creates a new branch folder & prints its path; branch rm -f -D deletes even when dirty.
	expDir := strings.TrimSpace(mustFurl(t, bin, repoDir, nil, "cd", "--new", "exp-long"))
	if _, err := os.Stat(filepath.Join(expDir, "a.txt")); err != nil {
		t.Fatalf("cd --new checkout missing a.txt: %v", err)
	}
	writeDemoFile(t, expDir, "a.txt", "dirty\n")
	// Without -y in non-interactive test, destructive branch rm -f -D must refuse safely.
	if _, _, err := runFurl(t, bin, repoDir, nil, "branch", "rm", "-f", "-D", "exp-long"); err == nil {
		t.Fatal("expected non-interactive branch rm -f -D without -y to fail")
	}
	mustFurl(t, bin, repoDir, nil, "branch", "rm", "-f", "-D", "-y", "exp-long")

	// branch new + push + clone -b
	featDir := strings.TrimSpace(mustFurl(t, bin, repoDir, nil, "branch", "new", "feat-clone"))
	writeDemoFile(t, featDir, "feat.txt", "ok\n")
	mustFurl(t, bin, featDir, nil, "commit", "--message", "feat")
	mustFurl(t, bin, featDir, nil, "push")

	cloneDir := filepath.Join(tmp, "clone")
	mustFurl(t, bin, tmp, nil, "clone", "-b", "feat-clone", remote, cloneDir)
	if _, err := os.Stat(filepath.Join(cloneDir, "feat.txt")); err != nil {
		t.Fatalf("clone -b feat-clone missing feat.txt: %v", err)
	}

	// evict -f and rm -f on modified files
	writeDemoFile(t, cloneDir, "a.txt", "modified-before-evict\n")
	mustFurl(t, bin, cloneDir, nil, "evict", "-f", "a.txt")
	if _, err := os.Stat(filepath.Join(cloneDir, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("evict -f did not remove local a.txt: err=%v", err)
	}
	writeDemoFile(t, cloneDir, "b.txt", "modified-before-rm\n")
	mustFurl(t, bin, cloneDir, nil, "rm", "-f", "b.txt")
	if _, err := os.Stat(filepath.Join(cloneDir, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("rm -f did not remove local b.txt: err=%v", err)
	}

	// settings --json includes global config file path cleanly
	settingsJSON := mustFurl(t, bin, repoDir, nil, "settings", "--json")
	if !strings.Contains(settingsJSON, "config.toml") {
		t.Fatalf("settings --json missing global config path: %q", settingsJSON)
	}

	// key gen -o, init -e, key add -l, key rm -f -y
	key1 := filepath.Join(tmp, "k1.txt")
	key2 := filepath.Join(tmp, "k2.txt")
	gen1 := mustFurl(t, bin, tmp, nil, "key", "gen", "-o", key1)
	gen2 := mustFurl(t, bin, tmp, nil, "key", "gen", "-o", key2)
	extractPub := func(out string) string {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "public key: ") {
				return strings.TrimSpace(strings.TrimPrefix(line, "public key: "))
			}
		}
		t.Fatalf("could not parse public key from %q", out)
		return ""
	}
	pub1 := extractPub(gen1)
	pub2 := extractPub(gen2)
	encDir := filepath.Join(tmp, "enc")
	if err := os.MkdirAll(encDir, 0o755); err != nil {
		t.Fatal(err)
	}
	envKey := []string{"FURL_KEY_FILE=" + key1}
	mustFurl(t, bin, encDir, envKey, "init", "-e", "--recipient", pub1)
	mustFurl(t, bin, encDir, envKey, "key", "add", "-l", "teammate", pub2)
	keysOut := mustFurl(t, bin, encDir, envKey, "key", "ls")
	if !strings.Contains(keysOut, "teammate") {
		t.Fatalf("key add -l did not record label: %s", keysOut)
	}
	// key rm without -y in non-interactive mode must refuse safely.
	if _, _, err := runFurl(t, bin, encDir, envKey, "key", "rm", "teammate"); err == nil {
		t.Fatal("expected non-interactive key rm without -y to fail")
	}
	mustFurl(t, bin, encDir, envKey, "key", "rm", "-y", "teammate")
	// List remaining key ID: removing the last remaining key fails with --force error
	// BEFORE prompting (even without -y!), then force-remove by short ID PREFIX with -f -y!
	remOut := mustFurl(t, bin, encDir, envKey, "key", "ls")
	fields := strings.Fields(remOut)
	if len(fields) == 0 || len(fields[0]) < 4 {
		t.Fatalf("unexpected key ls output: %q", remOut)
	}
	if _, stderrOut, err := runFurl(t, bin, encDir, envKey, "key", "rm", fields[0][:4]); err == nil || !strings.Contains(stderrOut, "last remaining key") {
		t.Fatalf("expected last-key error before confirmation prompt, err=%v stderr=%q", err, stderrOut)
	}
	mustFurl(t, bin, encDir, envKey, "key", "rm", "-f", "-y", fields[0][:4])
	// Unencrypted repo reports "not encrypted" before prompting.
	if _, stderrOut, err := runFurl(t, bin, repoDir, nil, "key", "rm", "anything"); err == nil || !strings.Contains(stderrOut, "not encrypted") {
		t.Fatalf("expected not-encrypted error on unencrypted repo, err=%v stderr=%q", err, stderrOut)
	}
}

// TestBlackBoxMultiRemoteCLI exercises the full `furl remote` CLI surface plus
// named-remote `push`, `pull`, `diff <remote>/main`, `check`, `clean`, `watch`,
// and grouped help output.
func TestBlackBoxMultiRemoteCLI(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	originURI := "file://" + filepath.Join(tmp, "origin")
	r2URI := "file://" + filepath.Join(tmp, "r2")
	r2NewURI := "file://" + filepath.Join(tmp, "r2-new")

	// Help consistency for `remote` & subcommands (and verify `set-url` is dropped!).
	for _, args := range [][]string{
		{"remote", "-h"},
		{"help", "remote"},
		{"remote", "add", "-h"},
		{"help", "remote", "add"},
		{"remote", "set", "-h"},
		{"help", "remote", "set"},
		{"remote", "rename", "-h"},
		{"remote", "rm", "-h"},
		{"remote", "default", "-h"},
	} {
		out := mustFurl(t, bin, tmp, nil, args...)
		if !strings.Contains(out, "usage:") {
			t.Fatalf("furl %v missing usage:\n%s", args, out)
		}
	}
	if _, _, err := runFurl(t, bin, tmp, nil, "remote", "set-url", "origin", originURI); err == nil {
		t.Fatal("expected dropped subcommand `remote set-url` to fail")
	}
	if !strings.Contains(mustFurl(t, bin, tmp, nil, "remote", "add", "-h"), "-d, --default") {
		t.Fatal("remote add -h missing grouped -d, --default flag")
	}
	if !strings.Contains(mustFurl(t, bin, tmp, nil, "remote", "set", "-h"), "-d, --default") {
		t.Fatal("remote set -h missing grouped -d, --default flag")
	}

	dir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, dir, nil, "init", originURI)
	writeDemoFile(t, dir, "a.txt", "v1\n")
	mustFurl(t, bin, dir, nil, "commit", "v1")
	mustFurl(t, bin, dir, nil, "push")

	// remote add, ls, --json, set (URI + partial flag updates), rename, default
	mustFurl(t, bin, dir, nil, "remote", "add", "r2", r2URI)
	mustFurl(t, bin, dir, nil, "remote", "set", "r2", r2NewURI)
	mustFurl(t, bin, dir, nil, "remote", "rename", "r2", "mirror")
	lsOut := mustFurl(t, bin, dir, nil, "remote")
	if !strings.Contains(lsOut, "* origin") || !strings.Contains(lsOut, "mirror") {
		t.Fatalf("furl remote unexpected output:\n%s", lsOut)
	}
	jsonOut := mustFurl(t, bin, dir, nil, "remote", "--json")
	if !strings.Contains(jsonOut, `"name": "mirror"`) || !strings.Contains(jsonOut, `"default": true`) {
		t.Fatalf("furl remote --json unexpected:\n%s", jsonOut)
	}

	// Push to named remote `mirror`, verify check, clean, watch, and `<remote>/<branch>` diff.
	pushOut := mustFurl(t, bin, dir, nil, "push", "mirror")
	if !strings.Contains(pushOut, "pushed main to mirror") {
		t.Fatalf("furl push mirror = %q", pushOut)
	}
	checkOut := mustFurl(t, bin, dir, nil, "check", "mirror", "--deep")
	if !strings.Contains(checkOut, "check remote:mirror (deep): ok") {
		t.Fatalf("furl check mirror --deep = %q", checkOut)
	}
	cleanOut := mustFurl(t, bin, dir, nil, "clean", "mirror", "--dry-run")
	if !strings.Contains(cleanOut, "clean remote:mirror:") {
		t.Fatalf("furl clean mirror --dry-run = %q", cleanOut)
	}
	watchOut := mustFurl(t, bin, dir, nil, "watch", "mirror", "--once", "--json")
	if !strings.Contains(watchOut, `"branch":"main"`) {
		t.Fatalf("furl watch mirror --once --json = %q", watchOut)
	}

	// Edit & commit locally, diff against `mirror/main`, switch default via `remote set --default`, push, then remove origin with -y.
	writeDemoFile(t, dir, "a.txt", "v2\n")
	mustFurl(t, bin, dir, nil, "commit", "v2")
	diffOut := mustFurl(t, bin, dir, nil, "diff", "mirror/main", "HEAD")
	if !strings.Contains(diffOut, "a.txt") {
		t.Fatalf("furl diff mirror/main HEAD missing a.txt:\n%s", diffOut)
	}
	mustFurl(t, bin, dir, nil, "remote", "set", "mirror", "--default")
	mustFurl(t, bin, dir, nil, "push") // now pushes to mirror by default!
	// `remote rm remote` must reject immediately as unknown remote (not alias to default).
	if _, stderrOut, err := runFurl(t, bin, dir, nil, "remote", "rm", "remote"); err == nil || !strings.Contains(stderrOut, "unknown remote") {
		t.Fatalf("expected unknown remote for `remote rm remote`, err=%v stderr=%q", err, stderrOut)
	}
	// remote rm without -y in non-interactive mode must refuse safely!
	if _, _, err := runFurl(t, bin, dir, nil, "remote", "rm", "origin"); err == nil {
		t.Fatal("expected non-interactive remote rm without -y to fail")
	}
	mustFurl(t, bin, dir, nil, "remote", "rm", "-y", "origin")

	// Clone from mirror and pull from mirror cleanly.
	cloneDir := filepath.Join(tmp, "clone")
	mustFurl(t, bin, tmp, nil, "clone", r2NewURI, cloneDir)
	gotA, _ := os.ReadFile(filepath.Join(cloneDir, "a.txt"))
	if string(gotA) != "v2\n" {
		t.Fatalf("cloned from mirror a.txt = %q, want v2", gotA)
	}
	pullOut := mustFurl(t, bin, cloneDir, nil, "pull", "origin")
	if !strings.Contains(pullOut, "already up to date") {
		t.Fatalf("furl pull origin = %q", pullOut)
	}
}

// TestBlackBoxWatchBranchFilterAndExec verifies `furl watch --branch` filtering,
// `--exec` FURL_EVENT_* environment variables, hook output isolation under
// `--json`, and --once failure reporting.
func TestBlackBoxWatchBranchFilterAndExec(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	remoteDir := filepath.Join(tmp, "remote")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, repoDir, nil, "init", "file://"+remoteDir)

	writeDemoFile(t, repoDir, "a.txt", "v1\n")
	mustFurl(t, bin, repoDir, nil, "commit", "-m", "main one")
	mustFurl(t, bin, repoDir, nil, "push")

	expDir := strings.TrimSpace(mustFurl(t, bin, repoDir, nil, "branch", "new", "exp/one"))
	writeDemoFile(t, expDir, "exp.txt", "exp\n")
	mustFurl(t, bin, expDir, nil, "commit", "-m", "exp one")
	mustFurl(t, bin, expDir, nil, "push")

	hookFile := filepath.Join(tmp, "hook.env")
	hookCmd := "env | grep '^FURL_EVENT_' > '" + hookFile + "'; echo hook-noise"
	out, errOut, err := runFurl(t, bin, repoDir, nil,
		"watch", "--branch", "exp/*", "--once", "--json", "--exec", hookCmd)
	if err != nil {
		t.Fatalf("watch --branch exp/* --exec failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	if strings.Contains(out, "hook-noise") {
		t.Fatalf("hook stdout leaked into --json stdout:\n%s", out)
	}
	if !strings.Contains(errOut, "hook-noise") {
		t.Fatalf("expected hook stdout routed to stderr when --json is set, stderr=%q", errOut)
	}
	var ev repo.Event
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &ev); jerr != nil {
		t.Fatalf("watch --json output is not valid JSON: %v\n%s", jerr, out)
	}
	if ev.Branch != "exp/one" || ev.Message != "exp one" {
		t.Fatalf("unexpected filtered event: %+v", ev)
	}

	envRaw, err := os.ReadFile(hookFile)
	if err != nil {
		t.Fatalf("hook env file missing: %v", err)
	}
	envMap := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(envRaw)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			envMap[k] = v
		}
	}
	for _, key := range []string{
		"FURL_EVENT_ID", "FURL_EVENT_TYPE", "FURL_EVENT_BRANCH", "FURL_EVENT_BEFORE",
		"FURL_EVENT_AFTER", "FURL_EVENT_AUTHOR", "FURL_EVENT_MESSAGE",
		"FURL_EVENT_TIMESTAMP", "FURL_EVENT_JSON",
	} {
		if _, ok := envMap[key]; !ok {
			t.Fatalf("hook env missing %s; got %v", key, envMap)
		}
	}
	if envMap["FURL_EVENT_ID"] != ev.ID || envMap["FURL_EVENT_TYPE"] != "push" ||
		envMap["FURL_EVENT_BRANCH"] != "exp/one" || envMap["FURL_EVENT_MESSAGE"] != "exp one" ||
		envMap["FURL_EVENT_AFTER"] != ev.After {
		t.Fatalf("unexpected hook env values: %v", envMap)
	}
	var envJSON repo.Event
	if jerr := json.Unmarshal([]byte(envMap["FURL_EVENT_JSON"]), &envJSON); jerr != nil {
		t.Fatalf("FURL_EVENT_JSON invalid: %v (%q)", jerr, envMap["FURL_EVENT_JSON"])
	}
	if envJSON.ID != ev.ID || envJSON.Branch != "exp/one" {
		t.Fatalf("FURL_EVENT_JSON mismatch: %+v vs %+v", envJSON, ev)
	}

	// Cursor advanced past skipped main event: re-poll yields no events.
	againOut, againErr, err := runFurl(t, bin, repoDir, nil, "watch", "--once", "--json")
	if err != nil || strings.TrimSpace(againOut) != "" {
		t.Fatalf("expected no events on second watch poll, err=%v stdout=%q stderr=%q", err, againOut, againErr)
	}

	// A failing hook in --once mode returns an error while stdout stays valid JSON.
	writeDemoFile(t, repoDir, "a.txt", "v2\n")
	mustFurl(t, bin, repoDir, nil, "commit", "-m", "main two")
	mustFurl(t, bin, repoDir, nil, "push")
	failOut, failErr, err := runFurl(t, bin, repoDir, nil,
		"watch", "--branch", "main", "--once", "--json", "--exec", "echo hook-fail >&2; exit 7")
	if err == nil {
		t.Fatalf("expected --once hook failure to return an error; stdout=%q stderr=%q", failOut, failErr)
	}
	var failEv repo.Event
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(failOut)), &failEv); jerr != nil {
		t.Fatalf("failed-hook --json stdout is not valid JSON: %v\n%s", jerr, failOut)
	}
	if failEv.Branch != "main" || failEv.Message != "main two" {
		t.Fatalf("unexpected failed-hook event: %+v", failEv)
	}
	if !strings.Contains(failErr, "warning: watch hook failed") || !strings.Contains(failErr, "hook-fail") {
		t.Fatalf("expected clear hook failure warning on stderr, got %q", failErr)
	}

	// At-least-once: the failed hook must not have advanced the cursor. The
	// next poll redelivers the event, and a successful poll then advances it.
	retryOut, retryErr, err := runFurl(t, bin, repoDir, nil, "watch", "--branch", "main", "--once", "--json")
	if err != nil {
		t.Fatalf("retrying watch after failed hook: %v\nstdout=%s\nstderr=%s", err, retryOut, retryErr)
	}
	var retryEv repo.Event
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(retryOut)), &retryEv); jerr != nil {
		t.Fatalf("retry --json output is not valid JSON: %v\n%s", jerr, retryOut)
	}
	if retryEv.ID != failEv.ID || retryEv.Message != "main two" {
		t.Fatalf("retried event = %+v, want %+v", retryEv, failEv)
	}
	afterRetryOut, afterRetryErr, err := runFurl(t, bin, repoDir, nil, "watch", "--branch", "main", "--once", "--json")
	if err != nil || strings.TrimSpace(afterRetryOut) != "" {
		t.Fatalf("expected no events after successful retry, err=%v stdout=%q stderr=%q", err, afterRetryOut, afterRetryErr)
	}
}

// TestBlackBoxIdentityIgnoreSettingsAndYesConfirmations exercises the dedicated
// validated `identity`, `ignore`, read-only `settings` interfaces (confirming
// generic `config` is dropped), and `-y, --yes` confirmation guards on `clean`.
func TestBlackBoxIdentityIgnoreSettingsAndYesConfirmations(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(home, 0o755)
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"FURL_AUTHOR=",
		"FURL_AUTHOR_NAME=",
		"FURL_AUTHOR_EMAIL=",
		"FURL_SIGNING_KEY=",
		"FURL_ALLOWED_SIGNERS=",
		"FURL_COMMIT_SIGN=",
	}

	// Generic `furl config` is dropped cleanly.
	if _, _, err := runFurl(t, bin, tmp, env, "config"); err == nil {
		t.Fatal("expected dropped `furl config` command to fail")
	}

	repoDir := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(repoDir, 0o755)
	mustFurl(t, bin, repoDir, env, "init")

	// 1. `furl identity set` validates email & signing-key strictly.
	if _, _, err := runFurl(t, bin, repoDir, env, "identity", "set", "--email", "not-an-email"); err == nil {
		t.Fatal("expected invalid email to be rejected by identity set")
	}
	if _, _, err := runFurl(t, bin, repoDir, env, "identity", "set", "--signing-key", "/nonexistent/key.pub"); err == nil {
		t.Fatal("expected missing signing key file to be rejected by identity set")
	}
	if _, _, err := runFurl(t, bin, repoDir, env, "identity", "set", "--sign", "--no-sign"); err == nil {
		t.Fatal("expected conflicting --sign --no-sign to be rejected")
	}

	mustFurl(t, bin, repoDir, env, "identity", "set", "-g", "--name", "Global Name", "--email", "global@furl.sh")
	mustFurl(t, bin, repoDir, env, "identity", "set", "--email", "repo@furl.sh", "--sign")
	idOut := mustFurl(t, bin, repoDir, env, "identity")
	if !strings.Contains(idOut, "Global Name") || !strings.Contains(idOut, "(global)") || !strings.Contains(idOut, "repo@furl.sh") || !strings.Contains(idOut, "(local)") {
		t.Fatalf("unexpected identity output:\n%s", idOut)
	}
	// `identity unset --email` falls back cleanly to global!
	mustFurl(t, bin, repoDir, env, "identity", "unset", "--email")
	idAfterUnset := mustFurl(t, bin, repoDir, env, "identity")
	if !strings.Contains(idAfterUnset, "global@furl.sh") {
		t.Fatalf("identity did not fall back to global after unset:\n%s", idAfterUnset)
	}

	// 2. `furl ignore set` / `unset` / `check`
	writeDemoFile(t, repoDir, ".gitignore", "build/\n*.tmp\n")
	writeDemoFile(t, repoDir, ".furlignore", "!important.tmp\n")
	checkOut := mustFurl(t, bin, repoDir, env, "ignore", "check", "build/out.o", "scratch.tmp", "important.tmp", "src/main.go")
	if !strings.Contains(checkOut, "ignored  build/out.o") ||
		!strings.Contains(checkOut, "ignored  scratch.tmp") ||
		!strings.Contains(checkOut, "tracked  important.tmp") ||
		!strings.Contains(checkOut, "tracked  src/main.go") {
		t.Fatalf("unexpected ignore check output:\n%s", checkOut)
	}
	mustFurl(t, bin, repoDir, env, "ignore", "set", "--no-gitignore")
	checkNoGit := mustFurl(t, bin, repoDir, env, "ignore", "check", "scratch.tmp")
	if !strings.Contains(checkNoGit, "tracked  scratch.tmp") {
		t.Fatalf("expected scratch.tmp tracked after --no-gitignore:\n%s", checkNoGit)
	}
	mustFurl(t, bin, repoDir, env, "ignore", "unset", "--gitignore")

	// 3. `furl settings` is read-only and dumps unified repo + identity + ignore + files!
	if _, _, err := runFurl(t, bin, repoDir, env, "settings", "set", "foo", "bar"); err == nil {
		t.Fatal("expected read-only `furl settings` to reject positional args")
	}
	settingsOut := mustFurl(t, bin, repoDir, env, "settings")
	for _, want := range []string{"Repository:", "Remotes:", "Identity:", "Ignore:", "Files:", "Global Name", "global@furl.sh"} {
		if !strings.Contains(settingsOut, want) {
			t.Fatalf("furl settings missing %q:\n%s", want, settingsOut)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(mustFurl(t, bin, repoDir, env, "settings", "--json")), &parsed); err != nil {
		t.Fatalf("furl settings --json invalid JSON: %v", err)
	}
	for _, key := range []string{"repository", "identity", "ignore", "files"} {
		if _, ok := parsed[key]; !ok {
			t.Fatalf("furl settings --json missing key %q: %+v", key, parsed)
		}
	}

	// 4. `furl clean` requires `-y/--yes` non-interactively when objects would be deleted.
	mustFurl(t, bin, repoDir, env, "identity", "unset", "--sign")
	writeDemoFile(t, repoDir, "a.txt", "cached-payload\n")
	mustFurl(t, bin, repoDir, env, "commit", "c1")
	writeDemoFile(t, repoDir, "a.txt", "dirty\n")
	mustFurl(t, bin, repoDir, env, "restore", "a.txt") // populates local chunk cache
	if _, _, err := runFurl(t, bin, repoDir, env, "clean", "--cache"); err == nil {
		t.Fatal("expected non-interactive clean --cache with non-empty cache to fail without -y")
	}
	cleanYes := mustFurl(t, bin, repoDir, env, "clean", "--cache", "-y")
	if !strings.Contains(cleanYes, "deleted") {
		t.Fatalf("clean --cache -y unexpected output: %q", cleanYes)
	}
	// When 0 objects remain to delete, clean exits cleanly even without -y!
	cleanZero := mustFurl(t, bin, repoDir, env, "clean", "--cache")
	if !strings.Contains(cleanZero, "deleted 0 object(s)") {
		t.Fatalf("clean --cache when empty unexpected output: %q", cleanZero)
	}
}

// TestBlackBoxGitMigrationAndCoexistenceHooks verifies the end-to-end CLI flow:
//  1. `furl init --alongside-git` adds .furl/ to .git/info/exclude cleanly.
//  2. `furl git hooks install` mirrors a real `git commit` into furl, capturing
//     BOTH code AND a .gitignore'd weight file un-ignored via .furlignore,
//     tagged with `git_sha=<sha>`.
//  3. `furl git hooks rm` enforces `-y/--yes` non-interactively.
//  4. `furl import git` -> `furl check --deep` -> `furl export git` round-trips
//     cleanly via the real compiled binary.
func TestBlackBoxGitMigrationAndCoexistenceHooks(t *testing.T) {
	bin := furlBinary(t)
	binDir := filepath.Dir(bin)
	tmp := t.TempDir()

	// Help consistency for new commands.
	for _, args := range [][]string{
		{"import", "-h"},
		{"import", "git", "-h"},
		{"help", "import", "git"},
		{"export", "-h"},
		{"export", "git", "-h"},
		{"help", "export", "git"},
		{"git", "-h"},
		{"git", "hooks", "-h"},
	} {
		out := mustFurl(t, bin, tmp, nil, args...)
		if !strings.Contains(out, "usage:") {
			t.Fatalf("furl %v missing usage:\n%s", args, out)
		}
	}

	// 1. Coexistence + live post-commit Git hook mirroring code + big ignored weights!
	coexDir := filepath.Join(tmp, "coex")
	_ = os.MkdirAll(coexDir, 0o755)
	runGitCmd := func(dir string, extraEnv []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Hook Tester",
			"GIT_AUTHOR_EMAIL=hook@furl.sh",
			"GIT_COMMITTER_NAME=Hook Tester",
			"GIT_COMMITTER_EMAIL=hook@furl.sh",
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGitCmd(coexDir, nil, "init", "-b", "main")
	mustFurl(t, bin, coexDir, nil, "init", "--alongside-git")

	// Verify `.furl/` is invisible to `git status`.
	if st := runGitCmd(coexDir, nil, "status", "--porcelain"); st != "" {
		t.Fatalf("expected clean git status after init --alongside-git, got %q", st)
	}

	mustFurl(t, bin, coexDir, nil, "git", "hooks", "install")
	hookSt := mustFurl(t, bin, coexDir, nil, "git", "hooks", "status")
	if !strings.Contains(hookSt, "post-commit") || !strings.Contains(hookSt, "installed (furl)") {
		t.Fatalf("unexpected git hooks status:\n%s", hookSt)
	}

	// Git ignores weights/, while .furlignore punches a hole (!weights/**)!
	writeDemoFile(t, coexDir, ".gitignore", "weights/\n")
	writeDemoFile(t, coexDir, ".furlignore", "!weights/**\n")
	writeDemoFile(t, coexDir, "src/train.py", "lr = 3e-4\n")
	writeDemoFile(t, coexDir, "weights/ckpt.bin", "BIG-WEIGHTS-IGNORED-BY-GIT\n")
	runGitCmd(coexDir, nil, "add", ".gitignore", ".furlignore", "src/train.py")
	runGitCmd(coexDir, nil, "commit", "-m", "train v1 with weights")
	gitSHA := runGitCmd(coexDir, nil, "rev-parse", "HEAD")

	// Confirm the post-commit hook automatically recorded a furl commit with git_sha AND weights/ckpt.bin!
	logOut := mustFurl(t, bin, coexDir, nil, "log", "-n", "1")
	if !strings.Contains(logOut, "train v1 with weights") || !strings.Contains(logOut, "git_sha="+gitSHA) {
		t.Fatalf("post-commit hook did not mirror commit into furl:\n%s", logOut)
	}
	lsOut := mustFurl(t, bin, coexDir, nil, "ls", "-R")
	if !strings.Contains(lsOut, "weights/ckpt.bin") || !strings.Contains(lsOut, "src/train.py") {
		t.Fatalf("furl ls -R missing mirrored files:\n%s", lsOut)
	}

	// git hooks rm requires -y non-interactively.
	if _, _, err := runFurl(t, bin, coexDir, nil, "git", "hooks", "rm"); err == nil {
		t.Fatal("expected non-interactive git hooks rm without -y to fail")
	}
	mustFurl(t, bin, coexDir, nil, "git", "hooks", "rm", "-y")

	// 2. Full `furl import git` -> `furl check --deep` -> `furl export git` via CLI binary!
	impDir := filepath.Join(tmp, "imported-furl")
	_ = os.MkdirAll(impDir, 0o755)
	mustFurl(t, bin, impDir, nil, "init")
	impOut := mustFurl(t, bin, impDir, nil, "import", "git", coexDir)
	if !strings.Contains(impOut, "imported 1 commit(s)") {
		t.Fatalf("furl import git unexpected output: %q", impOut)
	}
	if stOut := mustFurl(t, bin, impDir, nil, "status"); !strings.Contains(stOut, "clean") {
		t.Fatalf("expected clean `furl status` immediately after `furl import git`, got:\n%s", stOut)
	}
	mustFurl(t, bin, impDir, nil, "check", "--deep")

	// Overflowing --max-file-size must be rejected cleanly.
	if _, _, err := runFurl(t, bin, impDir, nil, "export", "git", filepath.Join(tmp, "overflow"), "--max-file-size", "9000000000GiB"); err == nil {
		t.Fatal("expected overflowing --max-file-size to be rejected")
	}
	expDir := filepath.Join(tmp, "exported-git")
	expOut := mustFurl(t, bin, impDir, nil, "export", "git", expDir, "--max-file-size", "10MiB")
	if !strings.Contains(expOut, "exported 1 commit(s)") {
		t.Fatalf("furl export git unexpected output: %q", expOut)
	}
	srcTree := runGitCmd(coexDir, nil, "rev-parse", "HEAD^{tree}")
	dstTree := runGitCmd(expDir, nil, "rev-parse", "HEAD^{tree}")
	if srcTree != dstTree {
		t.Fatalf("CLI round-trip tree hash mismatch: %s != %s", srcTree, dstTree)
	}
}

func TestBlackBoxResetRemoteProbeAndShellHints(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()

	// 1. Standalone `furl remote probe` works OUTSIDE any repository (human + JSON).
	probeStoreDir := filepath.Join(tmp, "standalone-store")
	probeURI := "file://" + probeStoreDir
	out := mustFurl(t, bin, tmp, nil, "remote", "probe", probeURI)
	if !strings.Contains(out, "COMPATIBLE") || !strings.Contains(out, "CAS update") {
		t.Fatalf("unexpected standalone probe output:\n%s", out)
	}
	jsonOut := mustFurl(t, bin, tmp, nil, "remote", "probe", probeURI, "--json")
	var rep repo.ProbeReport
	if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
		t.Fatalf("probe --json invalid JSON: %v\n%s", err, jsonOut)
	}
	if !rep.Compatible || len(rep.Checks) != 6 {
		t.Fatalf("expected compatible 6-check JSON probe report, got %+v", rep)
	}

	// Failing probe exits non-zero AND emits valid JSON with compatible=false when --json is set.
	failOut, failErrOut, err := runFurl(t, bin, tmp, nil, "remote", "probe", "ftp://unsupported.invalid/bucket", "--json")
	if err == nil {
		t.Fatalf("expected failing probe to exit non-zero; stdout=%q stderr=%q", failOut, failErrOut)
	}
	var failRep repo.ProbeReport
	if jerr := json.Unmarshal([]byte(failOut), &failRep); jerr != nil {
		t.Fatalf("failed probe --json did not emit valid JSON: %v\nstdout=%s\nstderr=%s", jerr, failOut, failErrOut)
	}
	if failRep.Compatible {
		t.Fatalf("expected compatible=false in failed probe report, got %+v", failRep)
	}

	// 2. Repo-scoped `furl remote probe` + full `furl reset` workflow.
	remoteDir := filepath.Join(tmp, "remote-store")
	repoDir := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(repoDir, 0o755)
	mustFurl(t, bin, repoDir, nil, "init", "file://"+remoteDir)

	repoProbe := mustFurl(t, bin, repoDir, nil, "remote", "probe")
	if !strings.Contains(repoProbe, "origin") || !strings.Contains(repoProbe, "COMPATIBLE") {
		t.Fatalf("unexpected default repo probe output:\n%s", repoProbe)
	}

	writeDemoFile(t, repoDir, "a.txt", "v1\n")
	mustFurl(t, bin, repoDir, nil, "commit", "initial commit")
	mustFurl(t, bin, repoDir, nil, "push")

	// Simulate accidentally committing on main, saving on branch `first`, then rewinding main!
	writeDemoFile(t, repoDir, "test.csv", "1\n2\n3\n")
	mustFurl(t, bin, repoDir, nil, "commit", "oops on main")
	mustFurl(t, bin, repoDir, nil, "branch", "new", "first")

	// Non-interactive `furl reset` without -y must refuse safely.
	if _, _, err := runFurl(t, bin, repoDir, nil, "reset", "remote/main"); err == nil {
		t.Fatal("expected non-interactive `furl reset` without -y to fail")
	}

	// `furl reset remote/main -y` rewinds main cleanly back to remote/main!
	resetOut := mustFurl(t, bin, repoDir, nil, "reset", "remote/main", "-y")
	if !strings.Contains(resetOut, "reset main") || !strings.Contains(resetOut, "initial commit") {
		t.Fatalf("unexpected reset output:\n%s", resetOut)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "test.csv")); !os.IsNotExist(err) {
		t.Fatalf("expected test.csv removed on main after hard reset, err=%v", err)
	}
	// Branch `first` still preserves test.csv untouched!
	firstCSV, err := os.ReadFile(filepath.Join(repoDir, ".furl", "work", "first", "test.csv"))
	if err != nil || string(firstCSV) != "1\n2\n3\n" {
		t.Fatalf("branch first missing test.csv after resetting main: content=%q err=%v", firstCSV, err)
	}

	// Re-commit on main, then verify `--soft -y --json` keeps files on disk while moving ref!
	writeDemoFile(t, repoDir, "keep.txt", "keep me\n")
	mustFurl(t, bin, repoDir, nil, "commit", "temp commit")
	softJSON := mustFurl(t, bin, repoDir, nil, "reset", "remote/main", "--soft", "-y", "--json")
	var softRes repo.ResetResult
	if err := json.Unmarshal([]byte(softJSON), &softRes); err != nil {
		t.Fatalf("reset --json invalid JSON: %v\n%s", err, softJSON)
	}
	if !softRes.Soft || softRes.Branch != "main" {
		t.Fatalf("unexpected soft reset JSON: %+v", softRes)
	}
	if got, err := os.ReadFile(filepath.Join(repoDir, "keep.txt")); err != nil || string(got) != "keep me\n" {
		t.Fatalf("soft reset did not preserve keep.txt: %q err=%v", got, err)
	}

	// Dirty tree refuses hard reset without -f, succeeds with -f -y!
	writeDemoFile(t, repoDir, "a.txt", "dirty\n")
	if _, _, err := runFurl(t, bin, repoDir, nil, "reset", "remote/main", "-y"); err == nil {
		t.Fatal("expected dirty hard reset without -f to fail")
	}
	mustFurl(t, bin, repoDir, nil, "reset", "remote/main", "-f", "-y")
	if got, _ := os.ReadFile(filepath.Join(repoDir, "a.txt")); string(got) != "v1\n" {
		t.Fatalf("hard reset -f did not restore a.txt: %q", got)
	}

	// Reset by 12-char short hash straight from `furl log` and by `HEAD~1`!
	writeDemoFile(t, repoDir, "short.txt", "short test\n")
	mustFurl(t, bin, repoDir, nil, "commit", "short hash target")
	logLines := strings.Split(strings.TrimSpace(mustFurl(t, bin, repoDir, nil, "log", "-n", "2")), "\n")
	var hashes []string
	for _, line := range logLines {
		fields := strings.Fields(line)
		if len(fields) > 0 && len(fields[0]) == 12 {
			hashes = append(hashes, fields[0])
		}
	}
	if len(hashes) < 2 {
		t.Fatalf("expected >=2 12-char hashes in furl log, got %v from:\n%s", hashes, strings.Join(logLines, "\n"))
	}
	mustFurl(t, bin, repoDir, nil, "reset", hashes[1], "-y")
	if _, err := os.Stat(filepath.Join(repoDir, "short.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected short.txt removed after resetting to 12-char short hash %s", hashes[1])
	}
	// Reset forward to the 12-char short hash of "short hash target", then back via HEAD~1!
	mustFurl(t, bin, repoDir, nil, "reset", hashes[0], "-y")
	if _, err := os.Stat(filepath.Join(repoDir, "short.txt")); err != nil {
		t.Fatalf("expected short.txt restored after resetting to %s: %v", hashes[0], err)
	}
	mustFurl(t, bin, repoDir, nil, "reset", "HEAD~1", "-y")
	if _, err := os.Stat(filepath.Join(repoDir, "short.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected short.txt removed after `furl reset HEAD~1`")
	}

	// 3. `shell-init` marks wrapped cd calls via FURL_SHELL_WRAPPER across zsh, bash, and fish
	// without invoking `env ... command` (which breaks on Linux where /usr/bin/command does not exist).
	for _, sh := range []string{"zsh", "bash", "fish"} {
		initOut := mustFurl(t, bin, tmp, nil, "shell-init", sh)
		if !strings.Contains(initOut, "FURL_SHELL_WRAPPER") {
			t.Fatalf("shell-init %s missing FURL_SHELL_WRAPPER:\n%s", sh, initOut)
		}
		if strings.Contains(initOut, "env FURL_SHELL_WRAPPER=1 command") {
			t.Fatalf("shell-init %s must not pass builtin `command` to /usr/bin/env:\n%s", sh, initOut)
		}
	}

	// 4. Direct helper checks for CD no-wrapper hint & protected-branch push hint (plain & colored).
	plain := cliPalette{on: false}
	colored := cliPalette{on: true}
	zshHint := formatCDNoWrapperHint("/tmp/work/first", "/bin/zsh", plain)
	if !strings.Contains(zshHint, "cd /tmp/work/first") || !strings.Contains(zshHint, `eval "$(furl shell-init zsh)"`) {
		t.Fatalf("unexpected zsh cd hint:\n%s", zshHint)
	}
	fishHint := formatCDNoWrapperHint("/tmp/work/first", "/opt/homebrew/bin/fish", colored)
	if !strings.Contains(fishHint, "furl shell-init fish | source") || !strings.Contains(fishHint, "\x1b[") {
		t.Fatalf("unexpected colored fish cd hint:\n%s", fishHint)
	}
	pushHint := formatProtectedBranchHint("main", "remote/main", colored)
	if !strings.Contains(pushHint, "furl branch new <name>") ||
		!strings.Contains(pushHint, "furl reset remote/main") ||
		!strings.Contains(pushHint, "\x1b[") {
		t.Fatalf("unexpected colored protected-branch push hint:\n%s", pushHint)
	}
}

func TestBlackBoxMergePartialResolveExitCodes(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "x.txt", "base-x\n")
	writeDemoFile(t, dir, "y.txt", "base-y\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	expOut := mustFurl(t, bin, dir, nil, "branch", "new", "exp")
	expDir := strings.Trim(expOut, " \t\r\n\v\f")
	writeDemoFile(t, expDir, "x.txt", "exp-x\n")
	writeDemoFile(t, expDir, "y.txt", "exp-y\n")
	writeDemoFile(t, expDir, "z.txt", "from-exp\n")
	mustFurl(t, bin, expDir, nil, "commit", "exp changes")

	writeDemoFile(t, dir, "x.txt", "main-x\n")
	writeDemoFile(t, dir, "y.txt", "main-y\n")
	mustFurl(t, bin, dir, nil, "commit", "main changes")

	mergeOut, _, err := runFurl(t, bin, dir, nil, "merge", "exp", "--json")
	if err == nil {
		t.Fatal("conflicted merge must exit nonzero")
	}
	var mergeRep struct {
		Pending   bool `json:"pending"`
		Conflicts []struct {
			Path string `json:"path"`
		} `json:"conflicts"`
		Incoming []struct {
			Path string `json:"path"`
		} `json:"incoming"`
	}
	if jerr := json.Unmarshal([]byte(mergeOut), &mergeRep); jerr != nil {
		t.Fatalf("merge --json invalid: %v\n%s", jerr, mergeOut)
	}
	if !mergeRep.Pending || len(mergeRep.Conflicts) != 2 || len(mergeRep.Incoming) != 1 {
		t.Fatalf("unexpected merge report: %+v", mergeRep)
	}

	// Resolving only one of two conflicts still exits nonzero and reports the
	// remaining conflict in JSON. (-r is the short form of --resolve.)
	partialOut, _, err := runFurl(t, bin, dir, nil, "merge", "-r", "x.txt", "--json")
	if err == nil {
		t.Fatal("partial resolve must exit nonzero while conflicts remain")
	}
	var partial struct {
		Resolved  []string `json:"resolved"`
		Remaining []string `json:"remaining"`
		Committed bool     `json:"committed"`
	}
	if jerr := json.Unmarshal([]byte(partialOut), &partial); jerr != nil {
		t.Fatalf("partial resolve --json invalid: %v\n%s", jerr, partialOut)
	}
	if partial.Committed || len(partial.Resolved) != 1 || partial.Resolved[0] != "x.txt" || len(partial.Remaining) != 1 || partial.Remaining[0] != "y.txt" {
		t.Fatalf("unexpected partial resolve report: %+v", partial)
	}
	statusOut := mustFurl(t, bin, dir, nil, "status", "--json")
	if !strings.Contains(statusOut, `"remaining": 1`) || !strings.Contains(statusOut, `"resolved": true`) {
		t.Fatalf("status should show one remaining and one resolved conflict:\n%s", statusOut)
	}

	// `--resolve .` accepts the remaining conflict and auto-commits.
	finalOut := mustFurl(t, bin, dir, nil, "merge", "--resolve", ".", "--json")
	var final struct {
		Committed bool   `json:"committed"`
		Commit    string `json:"commit"`
		Remaining []string
	}
	if jerr := json.Unmarshal([]byte(finalOut), &final); jerr != nil {
		t.Fatalf("final resolve --json invalid: %v\n%s", jerr, finalOut)
	}
	if !final.Committed || final.Commit == "" || len(final.Remaining) != 0 {
		t.Fatalf("unexpected final resolve report: %+v", final)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "x.txt")); string(got) != "main-x\n" {
		t.Fatalf("x.txt = %q, want ours", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "y.txt")); string(got) != "main-y\n" {
		t.Fatalf("y.txt = %q, want ours", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "z.txt")); string(got) != "from-exp\n" {
		t.Fatalf("z.txt = %q, want incoming", got)
	}
	// status is clean after the auto-commit.
	statusOut = mustFurl(t, bin, dir, nil, "status", "--json")
	if strings.Contains(statusOut, `"merge"`) || strings.Contains(statusOut, `"merging"`) {
		t.Fatalf("expected clean status after merge commit:\n%s", statusOut)
	}
}

func TestBlackBoxMergeToResolvePathResolution(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "sub/a.txt", "base\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	expOut := mustFurl(t, bin, dir, nil, "branch", "new", "exp")
	expDir := strings.Trim(expOut, " \t\r\n\v\f")
	writeDemoFile(t, expDir, "sub/a.txt", "theirs\n")
	mustFurl(t, bin, expDir, nil, "commit", "exp changes")

	writeDemoFile(t, dir, "sub/a.txt", "ours\n")
	mustFurl(t, bin, dir, nil, "commit", "main changes")
	mustFurl(t, bin, dir, nil, "branch", "new", "target")

	// Start the merge inside the `target` checkout using --to.
	mergeOut, _, err := runFurl(t, bin, dir, nil, "merge", "exp", "--to", "target", "--json")
	if err == nil {
		t.Fatal("conflicted --to merge must exit nonzero")
	}
	if !strings.Contains(mergeOut, `"pending": true`) {
		t.Fatalf("unexpected --to merge output:\n%s", mergeOut)
	}
	// Resolve from main's subdirectory: with --to, paths resolve relative to
	// the target checkout root, so `sub/a.txt` (not sub/sub/a.txt) matches.
	resolveOut := mustFurl(t, bin, filepath.Join(dir, "sub"), nil, "merge", "--resolve", "sub/a.txt", "--to", "target", "--json")
	if !strings.Contains(resolveOut, `"committed": true`) {
		t.Fatalf("unexpected --to resolve output:\n%s", resolveOut)
	}
	targetDir := filepath.Join(dir, ".furl", "work", "target")
	if got, err := os.ReadFile(filepath.Join(targetDir, "sub", "a.txt")); err != nil || string(got) != "ours\n" {
		t.Fatalf("target resolved sub/a.txt = %q err=%v", got, err)
	}
	// Main checkout is untouched.
	if got, err := os.ReadFile(filepath.Join(dir, "sub", "a.txt")); err != nil || string(got) != "ours\n" {
		t.Fatalf("main sub/a.txt = %q err=%v", got, err)
	}
}

func TestBlackBoxBranchSafetyErrors(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "a.txt", "base\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	expOut := mustFurl(t, bin, dir, nil, "branch", "new", "exp")
	expDir := strings.TrimSpace(expOut)

	// Re-creating an existing branch fails and leaves its worktree intact.
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "new", "exp"); err == nil || !strings.Contains(stderr, "already exists") {
		t.Fatalf("duplicate branch new should fail with already-exists, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "create", "exp"); err == nil || !strings.Contains(stderr, "already exists") {
		t.Fatalf("duplicate branch create should fail with already-exists, err=%v stderr=%s", err, stderr)
	}
	if _, err := os.Stat(filepath.Join(expDir, "a.txt")); err != nil {
		t.Fatalf("duplicate branch new damaged existing worktree: %v", err)
	}

	// Non-empty default worktree dir is refused and preserved, without leaving a ref.
	stuck := filepath.Join(dir, ".furl", "work", "stuck")
	writeDemoFile(t, stuck, "keep.txt", "keep\n")
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "new", "stuck"); err == nil || !strings.Contains(stderr, "non-empty") {
		t.Fatalf("non-empty work dir should fail, err=%v stderr=%s", err, stderr)
	}
	if got, err := os.ReadFile(filepath.Join(stuck, "keep.txt")); err != nil || string(got) != "keep\n" {
		t.Fatalf("non-empty work dir content changed: %q err=%v", got, err)
	}

	// Switch is root-only; --force requires --drop; --drop removes clean target
	// worktree; --drop --force discards a dirty one.
	if _, stderr, err := runFurl(t, bin, expDir, nil, "branch", "switch", "main"); err == nil || !strings.Contains(stderr, "primary checkout") {
		t.Fatalf("switch from worktree should fail, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "switch", "exp", "--force"); err == nil || !strings.Contains(stderr, "requires --drop") {
		t.Fatalf("switch --force without --drop should fail, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "switch", "exp"); err == nil || !strings.Contains(stderr, "already open") {
		t.Fatalf("switch onto open worktree should fail, err=%v stderr=%s", err, stderr)
	}
	mustFurl(t, bin, dir, nil, "branch", "switch", "exp", "--drop")
	if _, err := os.Stat(expDir); !os.IsNotExist(err) {
		t.Fatalf("switch --drop should remove clean worktree: %v", err)
	}
	mustFurl(t, bin, dir, nil, "branch", "switch", "main")

	dirtyOut := mustFurl(t, bin, dir, nil, "branch", "new", "dirty")
	dirtyDir := strings.TrimSpace(dirtyOut)
	writeDemoFile(t, dirtyDir, "dirty.txt", "wip\n")
	dirtyJSON := mustFurl(t, bin, dir, nil, "branch", "--json")
	if !strings.Contains(dirtyJSON, `"dirty":true`) {
		t.Fatalf("branch --json should report dirty worktree: %s", dirtyJSON)
	}
	fastJSON := mustFurl(t, bin, dir, nil, "branch", "--no-dirty", "--json")
	if strings.Contains(fastJSON, `"dirty":`) {
		t.Fatalf("branch --no-dirty --json should omit dirty state: %s", fastJSON)
	}
	lsFastJSON := mustFurl(t, bin, dir, nil, "branch", "ls", "--no-dirty", "--json")
	if strings.Contains(lsFastJSON, `"dirty":`) {
		t.Fatalf("branch ls --no-dirty --json should omit dirty state: %s", lsFastJSON)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "switch", "dirty", "--drop"); err == nil || !strings.Contains(stderr, "uncommitted") {
		t.Fatalf("switch --drop on dirty worktree should fail, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "switch", "dirty", "--drop", "--force"); err == nil {
		t.Fatalf("switch --drop --force without -y succeeded; stderr=%s", stderr)
	}
	mustFurl(t, bin, dir, nil, "branch", "switch", "dirty", "--drop", "--force", "-y")
	if _, err := os.Stat(dirtyDir); !os.IsNotExist(err) {
		t.Fatalf("switch --drop --force should remove dirty worktree: %v", err)
	}
	mustFurl(t, bin, dir, nil, "branch", "switch", "main")

	// Drop keeps the branch ref; delete removes it. Both refuse the current checkout.
	dropOut := mustFurl(t, bin, dir, nil, "branch", "new", "dropme")
	dropDir := strings.TrimSpace(dropOut)
	if _, stderr, err := runFurl(t, bin, dropDir, nil, "branch", "drop", "dropme"); err == nil || !strings.Contains(stderr, "current") {
		t.Fatalf("branch drop of current checkout should fail, err=%v stderr=%s", err, stderr)
	}
	mustFurl(t, bin, dir, nil, "branch", "drop", "dropme")
	if _, err := os.Stat(dropDir); !os.IsNotExist(err) {
		t.Fatalf("branch drop should remove worktree: %v", err)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "delete", "main", "-f", "-y"); err == nil || !strings.Contains(stderr, "current") {
		t.Fatalf("branch delete of current branch should fail, err=%v stderr=%s", err, stderr)
	}
	mustFurl(t, bin, dir, nil, "branch", "delete", "dropme", "-y")
	if _, stderr, err := runFurl(t, bin, dir, nil, "branch", "switch", "dropme"); err == nil {
		t.Fatalf("switch to deleted branch should fail, stderr=%s", stderr)
	}
}

func TestDefaultCloneDirAndBlackBoxCloneCreatesSubdir(t *testing.T) {
	cases := []struct {
		remote string
		want   string
	}{
		{"https://hub.furl.sh/taylor/ml-workbench", "ml-workbench"},
		{"https://hub.furl.dev:24100/taylor/ml-workbench/", "ml-workbench"},
		{"https://hub.furl.sh/taylor/ml-workbench.furl", "ml-workbench"},
		{"hub://hub.furl.sh/taylor/demo-repo", "demo-repo"},
		{"r2://my-bucket/projects/atlas/", "atlas"},
		{"r2://my-bucket", "my-bucket"},
		{"s3://bucket-name/a/b/dataset.furl", "dataset"},
		{"gs://gcs-bucket/vision", "vision"},
		{"file:///tmp/remotes/my-repo", "my-repo"},
		{"/tmp/remotes/local-repo/", "local-repo"},
	}
	for _, tc := range cases {
		got, err := defaultCloneDir(tc.remote)
		if err != nil || got != tc.want {
			t.Fatalf("defaultCloneDir(%q) = (%q, %v), want (%q, nil)", tc.remote, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "/", ".", "..", "file:///", "https://hub.furl.sh/only-owner"} {
		if got, err := defaultCloneDir(bad); err == nil {
			t.Fatalf("expected defaultCloneDir(%q) to fail, got %q", bad, got)
		}
	}

	// End-to-end compiled binary: `furl clone <remote> --all-paths` without [dir]
	// MUST create ./ml-workbench/ and leave the parent cwd untouched!
	bin := furlBinary(t)
	tmp := t.TempDir()
	remoteDir := filepath.Join(tmp, "remotes", "ml-workbench")
	srcDir := filepath.Join(tmp, "src")
	_ = os.MkdirAll(srcDir, 0o755)
	mustFurl(t, bin, srcDir, nil, "init", "file://"+remoteDir)
	writeDemoFile(t, srcDir, "README.md", "# ML Workbench\n")
	mustFurl(t, bin, srcDir, nil, "commit", "init")
	mustFurl(t, bin, srcDir, nil, "push")

	parentDir := filepath.Join(tmp, "workspace")
	_ = os.MkdirAll(parentDir, 0o755)
	out := mustFurl(t, bin, parentDir, nil, "clone", "file://"+remoteDir, "--all-paths")
	if !strings.Contains(out, filepath.Join(parentDir, "ml-workbench")) {
		t.Fatalf("unexpected clone output: %q", out)
	}
	// Files must live inside parentDir/ml-workbench, NOT dumped into parentDir!
	if _, err := os.Stat(filepath.Join(parentDir, "ml-workbench", "README.md")); err != nil {
		t.Fatalf("expected README.md inside ml-workbench/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parentDir, "README.md")); !os.IsNotExist(err) {
		t.Fatalf("clone leaked README.md into current directory! err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(parentDir, ".furl")); !os.IsNotExist(err) {
		t.Fatalf("clone leaked .furl/ into current directory! err=%v", err)
	}
}

func TestBlackBoxScriptabilityPorcelainAndJSON(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	initOut := mustFurl(t, bin, dir, nil, "init", "--json")
	var initRes map[string]any
	if err := json.Unmarshal([]byte(initOut), &initRes); err != nil || initRes["path"] == "" {
		t.Fatalf("init --json invalid: %v\n%s", err, initOut)
	}
	writeDemoFile(t, dir, "a.txt", "a1\n")
	writeDemoFile(t, dir, "b.txt", "b1\n")
	writeDemoFile(t, dir, "sub/x.txt", "x1\n")
	commitOut := mustFurl(t, bin, dir, nil, "commit", "base", "--json")
	var commitRes struct {
		Branch string `json:"branch"`
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal([]byte(commitOut), &commitRes); err != nil || commitRes.Branch != "main" || commitRes.Commit == "" {
		t.Fatalf("commit --json = %s err=%v", commitOut, err)
	}

	// Clean commit must exit nonzero while keeping JSON parseable.
	noopOut, noopErr, err := runFurl(t, bin, dir, nil, "commit", "noop", "--json")
	if err == nil {
		t.Fatalf("clean commit succeeded; stdout=%q stderr=%q", noopOut, noopErr)
	}
	var noopRes struct {
		NothingToCommit bool `json:"nothing_to_commit"`
	}
	if jerr := json.Unmarshal([]byte(noopOut), &noopRes); jerr != nil || !noopRes.NothingToCommit {
		t.Fatalf("noop commit JSON = %q err=%v", noopOut, jerr)
	}
	_, noopHumanErr, err := runFurl(t, bin, dir, nil, "commit", "noop")
	if err == nil || !strings.Contains(noopHumanErr, "nothing to commit") {
		t.Fatalf("clean human commit err=%v stderr=%q", err, noopHumanErr)
	}

	// status --short / --porcelain machine lines.
	writeDemoFile(t, dir, "a.txt", "a2\n")
	if err := os.Remove(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	writeDemoFile(t, dir, "c.txt", "c1\n")
	shortOut := mustFurl(t, bin, dir, nil, "status", "--short")
	longOut := mustFurl(t, bin, dir, nil, "status", "--porcelain")
	minusSOut := mustFurl(t, bin, dir, nil, "status", "-s")
	wantStatus := "M a.txt\nD b.txt\nA c.txt\n"
	for name, got := range map[string]string{"--short": shortOut, "--porcelain": longOut, "-s": minusSOut} {
		if got != wantStatus {
			t.Fatalf("status %s = %q, want %q", name, got, wantStatus)
		}
	}
	if _, _, err := runFurl(t, bin, dir, nil, "status", "--short", "--json"); err == nil {
		t.Fatal("status --short --json succeeded, want conflict error")
	}

	tagOut := mustFurl(t, bin, dir, nil, "tag", "create", "v1", "--json")
	var tagRes struct {
		Tag    string `json:"tag"`
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal([]byte(tagOut), &tagRes); err != nil || tagRes.Tag != "v1" || tagRes.Commit == "" {
		t.Fatalf("tag create --json = %s err=%v", tagOut, err)
	}
	if !strings.Contains(tagOut, `"commit"`) || strings.Contains(tagOut, `"snapshot"`) {
		t.Fatalf("tag create --json still uses snapshot key: %s", tagOut)
	}
	if out := mustFurl(t, bin, dir, nil, "tag", "rm", "v1", "-y", "--json"); !strings.Contains(out, `"deleted": true`) {
		t.Fatalf("tag rm --json = %s", out)
	}

	treeOut := mustFurl(t, bin, dir, nil, "tree", "--json")
	var treeFiles []repo.FileListing
	if err := json.Unmarshal([]byte(treeOut), &treeFiles); err != nil || len(treeFiles) == 0 {
		t.Fatalf("tree --json = %s err=%v", treeOut, err)
	}
	treePaths := func(files []repo.FileListing) map[string]bool {
		out := map[string]bool{}
		for _, f := range files {
			out[f.Path] = true
		}
		return out
	}
	allPaths := treePaths(treeFiles)
	if !allPaths["a.txt"] || !allPaths["sub/x.txt"] {
		t.Fatalf("tree --json missing expected paths: %+v", treeFiles)
	}
	depthOut := mustFurl(t, bin, dir, nil, "tree", "--json", "--depth", "1")
	var depthFiles []repo.FileListing
	if err := json.Unmarshal([]byte(depthOut), &depthFiles); err != nil {
		t.Fatalf("tree --json --depth 1 invalid: %v\n%s", err, depthOut)
	}
	depthPaths := treePaths(depthFiles)
	if !depthPaths["a.txt"] || depthPaths["sub/x.txt"] {
		t.Fatalf("tree --json --depth 1 paths = %+v", depthFiles)
	}
	subOut := mustFurl(t, bin, dir, nil, "tree", "sub", "--json")
	var subFiles []repo.FileListing
	if err := json.Unmarshal([]byte(subOut), &subFiles); err != nil {
		t.Fatalf("tree sub --json invalid: %v\n%s", err, subOut)
	}
	if len(subFiles) != 1 || subFiles[0].Path != "sub/x.txt" {
		t.Fatalf("tree sub --json = %+v", subFiles)
	}
	subDepthOut := mustFurl(t, bin, dir, nil, "tree", "sub", "--json", "--depth", "1")
	var subDepthFiles []repo.FileListing
	if err := json.Unmarshal([]byte(subDepthOut), &subDepthFiles); err != nil {
		t.Fatalf("tree sub --json --depth 1 invalid: %v\n%s", err, subDepthOut)
	}
	if len(subDepthFiles) != 1 || subDepthFiles[0].Path != "sub/x.txt" {
		t.Fatalf("tree sub --json --depth 1 = %+v", subDepthFiles)
	}
	branchOut := mustFurl(t, bin, dir, nil, "branch", "create", "exp", "--json")
	if !strings.Contains(branchOut, `"branch": "exp"`) || !strings.Contains(branchOut, `"commit"`) {
		t.Fatalf("branch create --json = %s", branchOut)
	}
	if strings.Contains(branchOut, `"snapshot"`) {
		t.Fatalf("branch create --json still uses snapshot key: %s", branchOut)
	}
	remoteDir := filepath.Join(tmp, "remote")
	remoteOut := mustFurl(t, bin, dir, nil, "remote", "add", "backup", "file://"+remoteDir, "--json")
	if !strings.Contains(remoteOut, `"name": "backup"`) {
		t.Fatalf("remote add --json = %s", remoteOut)
	}
}

func TestBlackBoxPorcelainConflictOrderingAndCollision(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()

	// Collision code C: a local file outside a sparse view differs from HEAD.
	collDir := filepath.Join(tmp, "collision")
	if err := os.MkdirAll(collDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, collDir, nil, "init")
	writeDemoFile(t, collDir, "a.txt", "base\n")
	writeDemoFile(t, collDir, "sub/x.txt", "x\n")
	mustFurl(t, bin, collDir, nil, "commit", "base")
	sparseDir := strings.TrimSpace(mustFurl(t, bin, collDir, nil, "branch", "new", "sparse", "--only", "sub/**"))
	writeDemoFile(t, sparseDir, "a.txt", "local-collision\n")
	collOut := mustFurl(t, bin, sparseDir, nil, "status", "--short")
	if collOut != "C a.txt\n" {
		t.Fatalf("collision porcelain = %q, want %q", collOut, "C a.txt\n")
	}

	// U unresolved conflict + M change must be sorted globally by path.
	mergeDir := filepath.Join(tmp, "merge")
	if err := os.MkdirAll(mergeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, mergeDir, nil, "init")
	writeDemoFile(t, mergeDir, "a.txt", "base\n")
	writeDemoFile(t, mergeDir, "z.txt", "zbase\n")
	mustFurl(t, bin, mergeDir, nil, "commit", "base")
	expDir := strings.TrimSpace(mustFurl(t, bin, mergeDir, nil, "branch", "new", "exp"))
	writeDemoFile(t, expDir, "a.txt", "theirs\n")
	mustFurl(t, bin, expDir, nil, "commit", "exp")
	writeDemoFile(t, mergeDir, "a.txt", "ours\n")
	mustFurl(t, bin, mergeDir, nil, "commit", "main")
	if _, _, err := runFurl(t, bin, mergeDir, nil, "merge", "exp"); err == nil {
		t.Fatal("conflicted merge succeeded")
	}
	writeDemoFile(t, mergeDir, "z.txt", "zlocal\n")
	mergeOut := mustFurl(t, bin, mergeDir, nil, "status", "--short")
	if mergeOut != "U a.txt\nM z.txt\n" {
		t.Fatalf("merge porcelain = %q, want %q", mergeOut, "U a.txt\nM z.txt\n")
	}
}

func TestBlackBoxNoMatchErrors(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "a.txt", "a\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	for _, args := range [][]string{
		{"ls", "missing"},
		{"ls", "-R", "missing"},
		{"tree", "missing"},
		{"evict", "missing"},
		{"fetch", "missing"},
	} {
		if out, errOut, err := runFurl(t, bin, dir, nil, args...); err == nil {
			t.Fatalf("furl %v succeeded, want no-match error\nstdout=%q stderr=%q", args, out, errOut)
		}
	}
	if out, errOut, err := runFurl(t, bin, dir, nil, "commit", "typo", "missing"); err == nil || !strings.Contains(errOut, "did not match any tracked") {
		t.Fatalf("commit typo path: err=%v stdout=%q stderr=%q", err, out, errOut)
	}
	// Existing tracked paths remain valid.
	mustFurl(t, bin, dir, nil, "ls", "a.txt")
	mustFurl(t, bin, dir, nil, "tree", "a.txt")
}

func TestBlackBoxPushForceTagsAndRemoteTagDelete(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	remoteURI := "file://" + filepath.Join(tmp, "remote")
	aliceDir := filepath.Join(tmp, "alice")
	if err := os.MkdirAll(aliceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, aliceDir, nil, "init", remoteURI)
	writeDemoFile(t, aliceDir, "a.txt", "a\n")
	mustFurl(t, bin, aliceDir, nil, "commit", "a")
	mustFurl(t, bin, aliceDir, nil, "tag", "create", "v1")
	mustFurl(t, bin, aliceDir, nil, "push")

	bobDir := filepath.Join(tmp, "bob")
	if err := os.MkdirAll(bobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, tmp, nil, "clone", remoteURI, bobDir)
	writeDemoFile(t, bobDir, "b.txt", "b\n")
	mustFurl(t, bin, bobDir, nil, "commit", "b")
	mustFurl(t, bin, bobDir, nil, "tag", "create", "v1", "--force")
	if out, errOut, err := runFurl(t, bin, bobDir, nil, "push"); err == nil || !strings.Contains(errOut, "force-tags") {
		t.Fatalf("conflicting push: err=%v stdout=%q stderr=%q", err, out, errOut)
	}
	mustFurl(t, bin, bobDir, nil, "push", "--force-tags")
	remoteTags := mustFurl(t, bin, bobDir, nil, "tag", "ls", "--remote", "--json")
	var tags []repo.TagInfo
	if err := json.Unmarshal([]byte(remoteTags), &tags); err != nil || len(tags) != 1 || tags[0].Name != "v1" {
		t.Fatalf("remote tags after --force-tags = %s err=%v", remoteTags, err)
	}
	mustFurl(t, bin, bobDir, nil, "tag", "rm", "v1", "--remote", "-y")
	remoteTags = mustFurl(t, bin, bobDir, nil, "tag", "ls", "--remote", "--json")
	if err := json.Unmarshal([]byte(remoteTags), &tags); err != nil || len(tags) != 0 {
		t.Fatalf("remote tags after rm = %s err=%v", remoteTags, err)
	}
	localTags := mustFurl(t, bin, bobDir, nil, "tag", "ls", "--json")
	if err := json.Unmarshal([]byte(localTags), &tags); err != nil || len(tags) != 1 {
		t.Fatalf("local tags after remote delete = %s err=%v", localTags, err)
	}
}

func TestBlackBoxDestructiveConfirmationRefusals(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "a.txt", "a\n")
	mustFurl(t, bin, dir, nil, "commit", "base")
	mustFurl(t, bin, dir, nil, "tag", "create", "v1")

	// tag rm refuses without -y and leaves the tag intact.
	if out, errOut, err := runFurl(t, bin, dir, nil, "tag", "rm", "v1"); err == nil {
		t.Fatalf("tag rm without -y succeeded; stdout=%q stderr=%q", out, errOut)
	}
	if tags := mustFurl(t, bin, dir, nil, "tag", "ls", "--json"); !strings.Contains(tags, `"v1"`) {
		t.Fatalf("tag removed despite refusal: %s", tags)
	}
	// Missing tag reports no-such-tag without prompting (even without -y).
	if _, errOut, err := runFurl(t, bin, dir, nil, "tag", "rm", "missing"); err == nil || !strings.Contains(errOut, "no such tag") {
		t.Fatalf("tag rm missing err=%v stderr=%q", err, errOut)
	}
	mustFurl(t, bin, dir, nil, "tag", "rm", "v1", "-y")

	// Idle merge --abort reports no merge without prompting.
	if _, errOut, err := runFurl(t, bin, dir, nil, "merge", "--abort"); err == nil || !strings.Contains(errOut, "no merge in progress") {
		t.Fatalf("idle merge --abort err=%v stderr=%q", err, errOut)
	}
}
