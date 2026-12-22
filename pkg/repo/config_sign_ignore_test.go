package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/pkg/manifest"
)

func TestGitignoreFurlignoreAndEnclosingGitSubdir(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	// Create an enclosing Git repo with a root .gitignore, then initialize furl
	// selectively inside a subdirectory (`subproj`).
	gitRoot := t.TempDir()
	_ = os.MkdirAll(filepath.Join(gitRoot, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(gitRoot, ".gitignore"), []byte("node_modules/\ntarget/\n.env\n.env.*\n!.env.example\n"), 0o644)

	subDir := filepath.Join(gitRoot, "subproj")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := Init(subDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Root .gitignore inside subproj ignores weights/, while .furlignore punches a hole for weights/keep.pt.
	writeFile(t, subDir, ".gitignore", []byte("weights/\n"))
	writeFile(t, subDir, ".furlignore", []byte("!weights/keep.pt\n"))
	writeFile(t, subDir, "src/app.go", []byte("package main\n"))
	writeFile(t, subDir, "node_modules/pkg/index.js", []byte("junk\n"))
	writeFile(t, subDir, "reef/target/debug/bin", []byte("junk\n"))
	writeFile(t, subDir, ".env", []byte("SECRET=1\n"))
	writeFile(t, subDir, ".env.example", []byte("SECRET=\n"))
	writeFile(t, subDir, "weights/keep.pt", []byte("keep\n"))
	writeFile(t, subDir, "weights/scratch.pt", []byte("drop\n"))
	writeFile(t, subDir, "nested/.gitignore", []byte("*.gen.go\n"))
	writeFile(t, subDir, "nested/a.gen.go", []byte("generated\n"))
	writeFile(t, subDir, "nested/a.go", []byte("handwritten\n"))

	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range st.Changes {
		seen[c.Path] = true
	}

	mustHave := []string{".gitignore", ".furlignore", "src/app.go", ".env.example", "weights/keep.pt", "nested/.gitignore", "nested/a.go"}
	for _, p := range mustHave {
		if !seen[p] {
			t.Fatalf("expected %q to be tracked, got %+v", p, st.Changes)
		}
	}
	mustNotHave := []string{"node_modules/pkg/index.js", "reef/target/debug/bin", ".env", "weights/scratch.pt", "nested/a.gen.go"}
	for _, p := range mustNotHave {
		if seen[p] {
			t.Fatalf("expected %q to be ignored, got %+v", p, st.Changes)
		}
	}

	// InitOptions{NoGitignore: true} opts out cleanly.
	noGitDir := t.TempDir()
	r2, err := InitWithOptions(noGitDir, InitOptions{NoGitignore: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	writeFile(t, noGitDir, ".gitignore", []byte("weights/\n"))
	writeFile(t, noGitDir, "weights/a.bin", []byte("data\n"))
	st2, err := r2.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundWeights := false
	for _, c := range st2.Changes {
		if c.Path == "weights/a.bin" {
			foundWeights = true
		}
	}
	if !foundWeights {
		t.Fatalf("NoGitignore repo should track weights/a.bin, got %+v", st2.Changes)
	}
}

// Regression: when a Git repo puts `.furl/` in `.git/info/exclude` (or
// `.gitignore`), a forked checkout at `<repo>/.furl/work/<branch>` must NOT
// inherit `.furl/` with parentPrefix `.furl/work/<branch>` and mark every file
// in the fork as deleted.
func TestForkInsideGitRepoWithFurlExcludedIsClean(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git", "info"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte(".furl/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".furl/\nnode_modules/\n"), 0o644)

	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "README.md", []byte("hello\n"))
	writeFile(t, dir, "src/main.go", []byte("package main\n"))
	if _, err := r.Commit(ctx, "seed", nil, false); err != nil {
		t.Fatal(err)
	}

	forkDir, err := r.Fork(ctx, "test-branch", "", "", false, r.Info.View)
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	forkRepo, err := Open(forkDir)
	if err != nil {
		t.Fatalf("open fork: %v", err)
	}
	defer forkRepo.Close()

	st, err := forkRepo.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 0 {
		t.Fatalf("fork inside git repo with .furl/ excluded must be clean, got %+v", st.Changes)
	}

	// Dirty an uncommitted file on main; a second fork must get committed HEAD
	// bytes rather than leaking main's dirty edit via reflink.
	writeFile(t, dir, "README.md", []byte("uncommitted dirty edit on main\n"))
	cleanForkDir, err := r.Fork(ctx, "clean-branch", "", "", false, r.Info.View)
	if err != nil {
		t.Fatalf("clean fork: %v", err)
	}
	cleanFork, err := Open(cleanForkDir)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanFork.Close()
	gotReadme, err := os.ReadFile(filepath.Join(cleanForkDir, "README.md"))
	if err != nil || string(gotReadme) != "hello\n" {
		t.Fatalf("clean fork README.md = %q (err=%v), want committed \"hello\\n\"", gotReadme, err)
	}
	stClean, err := cleanFork.Status(ctx)
	if err != nil || len(stClean.Changes) != 0 {
		t.Fatalf("clean fork status = %+v (err=%v), want clean", stClean, err)
	}
}

func TestRestoreHeadAndFromRef(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "AGENTS.md", []byte("v1\n"))
	writeFile(t, dir, "src/train.py", []byte("lr = 1e-3\n"))
	if _, err := r.Commit(ctx, "seed", nil, false); err != nil {
		t.Fatal(err)
	}

	// Fork exp and update src/train.py.
	expDir, err := r.Fork(ctx, "exp", "", "", false, r.Info.View)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	writeFile(t, expDir, "src/train.py", []byte("lr = 3e-4\n"))
	if _, err := exp.Commit(ctx, "exp lr", nil, false); err != nil {
		t.Fatal(err)
	}

	// Modify AGENTS.md, delete src/train.py, and create an untracked file on main.
	writeFile(t, dir, "AGENTS.md", []byte("dirty\n"))
	_ = os.Remove(filepath.Join(dir, "src/train.py"))
	writeFile(t, dir, "scratch.txt", []byte("keep me\n"))

	// Empty paths must fail cleanly.
	if _, err := r.Restore(ctx, "", nil); err == nil {
		t.Fatal("restore with no paths must error")
	}

	// Restore "." resets modified AGENTS.md + deleted src/train.py, leaving untracked scratch.txt untouched.
	n, err := r.Restore(ctx, "", []string{""})
	if err != nil || n != 2 {
		t.Fatalf("restore . = (%d, %v), want (2, nil)", n, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "AGENTS.md")); string(got) != "v1\n" {
		t.Fatalf("AGENTS.md = %q, want v1", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "src/train.py")); string(got) != "lr = 1e-3\n" {
		t.Fatalf("src/train.py = %q, want lr = 1e-3", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "scratch.txt")); err != nil {
		t.Fatalf("restore must not delete untracked scratch.txt: %v", err)
	}

	// Cherry-pick src/train.py from exp WITHOUT recording a merge parent link!
	n2, err := r.Restore(ctx, "exp", []string{"src/train.py"})
	if err != nil || n2 != 1 {
		t.Fatalf("restore --from exp = (%d, %v), want (1, nil)", n2, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "src/train.py")); string(got) != "lr = 3e-4\n" {
		t.Fatalf("cherry-picked src/train.py = %q, want lr = 3e-4", got)
	}
	if len(r.Info.Merging) != 0 || r.Info.PendingMerge != nil {
		t.Fatalf("restore --from must not record merge state, got merging=%+v pending=%+v", r.Info.Merging, r.Info.PendingMerge)
	}
}

func TestStructuredAuthorConfigAndSSHSignedCommits(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("FURL_AUTHOR", "")
	t.Setenv("FURL_AUTHOR_NAME", "")
	t.Setenv("FURL_AUTHOR_EMAIL", "")
	t.Setenv("FURL_COMMIT_SIGN", "")
	t.Setenv("FURL_SIGNING_KEY", "")

	keyDir := t.TempDir()
	pubPath, privPath := generateTestSSHKeyPair(t, keyDir)
	pubBytes, err := os.ReadFile(pubPath)
	if err != nil {
		t.Fatal(err)
	}
	pubLine := strings.Trim(string(pubBytes), " \t\r\n")

	// Set global identity + signing key.
	if err := furlconfig.Set(furlconfig.GlobalConfigPath(), "user.name", "Alice Researcher"); err != nil {
		t.Fatal(err)
	}
	if err := furlconfig.Set(furlconfig.GlobalConfigPath(), "user.email", "alice@furl.sh"); err != nil {
		t.Fatal(err)
	}
	if err := furlconfig.Set(furlconfig.GlobalConfigPath(), "user.signing_key", privPath); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	r, err := InitWithOptions(dir, InitOptions{Sign: true})
	if err != nil {
		t.Fatalf("init --sign: %v", err)
	}
	defer r.Close()

	// Track .furl/allowed_signers inside the repo.
	writeFile(t, dir, ".furl/allowed_signers", []byte("alice@furl.sh "+pubLine+"\n"))
	writeFile(t, dir, "src/model.py", []byte("v = 1\n"))

	// Attempting --no-sign when repo requires signatures must fail.
	noSign := false
	if _, err := r.CommitWithOptions(ctx, CommitOptions{Message: "unsigned attempt", Sign: &noSign}); err == nil {
		t.Fatal("expected unsigned commit to fail when RequireSigned is true")
	}

	// Normal commit auto-signs because RequireSigned is true.
	h1, err := r.Commit(ctx, "signed commit", nil, false)
	if err != nil {
		t.Fatalf("signed commit: %v", err)
	}

	// Inspect raw snapshot fields: separate AuthorName + AuthorEmail + Signature.
	snap, err := manifest.ReadSnapshot(ctx, r.Content, h1)
	if err != nil {
		t.Fatal(err)
	}
	if snap.AuthorName != "Alice Researcher" || snap.AuthorEmail != "alice@furl.sh" {
		t.Fatalf("structured author = (%q, %q)", snap.AuthorName, snap.AuthorEmail)
	}
	if snap.DisplayAuthor() != "Alice Researcher <alice@furl.sh>" {
		t.Fatalf("DisplayAuthor = %q", snap.DisplayAuthor())
	}
	if snap.Signature == nil {
		t.Fatal("expected embedded SSHSIG signature")
	}

	// Verify reports valid + trusted against tracked .furl/allowed_signers.
	vr, err := r.Verify(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !vr.Signed || !vr.Valid || !vr.Trusted {
		t.Fatalf("Verify(HEAD) want signed+valid+trusted, got %+v", vr)
	}

	// LogWithOptions(verify=true) annotates entries.
	entries, err := r.LogWithOptions(ctx, 5, true)
	if err != nil || len(entries) < 2 {
		t.Fatalf("LogWithOptions = %+v err=%v", entries, err)
	}
	if entries[0].Verify == nil || !entries[0].Verify.Trusted || entries[0].AuthorEmail != "alice@furl.sh" {
		t.Fatalf("log entry[0] = %+v", entries[0])
	}

	// `furl check` passes cleanly on valid signed repo.
	chk, err := r.Check(ctx, CheckOptions{Deep: true})
	if err != nil || !chk.OK {
		t.Fatalf("Check on signed repo: rep=%+v err=%v", chk, err)
	}

	// Local repo config overrides global email without modifying global config.
	if err := furlconfig.Set(furlconfig.LocalConfigPath(r.RepoRoot), "user.email", "alice-work@ocean.example"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "src/model.py", []byte("v = 2\n"))
	if _, err := r.Commit(ctx, "work email commit", nil, false); err != nil {
		t.Fatal(err)
	}
	vr2, err := r.Verify(ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Cryptographically valid, but alice-work@ocean.example isn't in allowed_signers yet -> untrusted!
	if !vr2.Valid || vr2.Trusted {
		t.Fatalf("expected valid+untrusted for unconfigured principal, got %+v", vr2)
	}
}
