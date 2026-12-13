package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePrecedenceAndGitFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("FURL_AUTHOR", "")
	t.Setenv("FURL_AUTHOR_NAME", "")
	t.Setenv("FURL_AUTHOR_EMAIL", "")
	t.Setenv("FURL_SIGNING_KEY", "")
	t.Setenv("FURL_COMMIT_SIGN", "")
	t.Setenv("FURL_ALLOWED_SIGNERS", "")

	// 1. Seed ~/.gitconfig with identity + SSH signing + global excludes.
	gitIgnore := filepath.Join(home, ".gitignore_global")
	_ = os.WriteFile(gitIgnore, []byte(".DS_Store\n"), 0o644)
	gitCfg := `[user]
	name = Git User
	email = git@example.com
	signingkey = ~/.ssh/id_ed25519.pub
[gpg]
	format = ssh
[gpg "ssh"]
	allowedSignersFile = ~/.ssh/allowed_signers
[commit]
	gpgsign = true
[core]
	excludesFile = ~/.gitignore_global
`
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	repoDir := filepath.Join(t.TempDir(), "proj")
	subDir := filepath.Join(repoDir, "services", "api")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[user]\n\temail = work@ocean.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := Resolve(subDir, repoDir)
	if res.UserName != "Git User" || res.UserEmail != "work@ocean.example" {
		t.Fatalf("git fallback identity = (%q, %q)", res.UserName, res.UserEmail)
	}
	if res.AuthorDisplay() != "Git User <work@ocean.example>" {
		t.Fatalf("AuthorDisplay = %q", res.AuthorDisplay())
	}
	if res.CommitSign || res.SigningKey != filepath.Join(home, ".ssh", "id_ed25519.pub") {
		t.Fatalf("git ssh signing fallback = (sign=%v key=%q)", res.CommitSign, res.SigningKey)
	}
	if res.AllowedSignersFile != filepath.Join(home, ".ssh", "allowed_signers") {
		t.Fatalf("allowedSignersFile = %q", res.AllowedSignersFile)
	}
	if res.GitExcludesFile != gitIgnore {
		t.Fatalf("GitExcludesFile = %q, want %q", res.GitExcludesFile, gitIgnore)
	}

	// 2. Global furl config overrides git config.
	if err := Set(GlobalConfigPath(), "user.name", "Furl Global"); err != nil {
		t.Fatal(err)
	}
	if err := Set(GlobalConfigPath(), "commit.sign", "true"); err != nil {
		t.Fatal(err)
	}
	res = Resolve(subDir, repoDir)
	if res.UserName != "Furl Global" || !res.CommitSign {
		t.Fatalf("global furl override failed: %+v", res)
	}

	// 3. Local repo config overrides global furl config.
	if err := Set(LocalConfigPath(repoDir), "user.email", "local@furl.sh"); err != nil {
		t.Fatal(err)
	}
	if err := Set(LocalConfigPath(repoDir), "core.respect_gitignore", "false"); err != nil {
		t.Fatal(err)
	}
	res = Resolve(subDir, repoDir)
	if res.UserEmail != "local@furl.sh" || res.RespectGitignore {
		t.Fatalf("local furl override failed: %+v", res)
	}

	// 4. Env overrides everything.
	t.Setenv("FURL_AUTHOR", "Bot Agent <bot@furl.sh>")
	t.Setenv("FURL_COMMIT_SIGN", "true")
	res = Resolve(subDir, repoDir)
	if res.UserName != "Bot Agent" || res.UserEmail != "bot@furl.sh" || !res.CommitSign {
		t.Fatalf("env override failed: %+v", res)
	}
}

func TestWorktreeGitDirResolution(t *testing.T) {
	base := t.TempDir()
	realGit := filepath.Join(base, "main-repo", ".git")
	wtGit := filepath.Join(realGit, "worktrees", "wt1")
	wtDir := filepath.Join(base, "wt1")
	_ = os.MkdirAll(wtGit, 0o755)
	_ = os.MkdirAll(filepath.Join(wtDir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGit+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wtGit, "commondir"), []byte("../..\n"), 0o644)

	if got := FindEnclosingGitDir(filepath.Join(wtDir, "sub")); got != wtGit {
		t.Fatalf("FindEnclosingGitDir = %q, want %q", got, wtGit)
	}
	if got := FindEnclosingGitCommonDir(filepath.Join(wtDir, "sub")); got != realGit {
		t.Fatalf("FindEnclosingGitCommonDir = %q, want %q", got, realGit)
	}
}

func TestConfigProvenanceUnsetAndValidators(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("FURL_AUTHOR", "")
	t.Setenv("FURL_AUTHOR_NAME", "")
	t.Setenv("FURL_AUTHOR_EMAIL", "")
	t.Setenv("FURL_SIGNING_KEY", "")
	t.Setenv("FURL_ALLOWED_SIGNERS", "")
	t.Setenv("FURL_COMMIT_SIGN", "")

	repoDir := filepath.Join(home, "repo")
	_ = os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[user]\n\tname = Git Author\n\temail = git@example.com\n"), 0o644)

	res := Resolve(repoDir, repoDir)
	if res.Source("user.name") != "git" || res.Source("user.email") != "git" || res.Source("commit.sign") != "default" {
		t.Fatalf("git provenance mismatch: %+v", res.Sources)
	}

	if err := Set(GlobalConfigPath(), "user.email", "global@example.com"); err != nil {
		t.Fatal(err)
	}
	res = Resolve(repoDir, repoDir)
	if res.UserEmail != "global@example.com" || res.Source("user.email") != "global" {
		t.Fatalf("global provenance mismatch: email=%q src=%q", res.UserEmail, res.Source("user.email"))
	}

	if err := Set(LocalConfigPath(repoDir), "user.email", "local@example.com"); err != nil {
		t.Fatal(err)
	}
	res = Resolve(repoDir, repoDir)
	if res.UserEmail != "local@example.com" || res.Source("user.email") != "local" {
		t.Fatalf("local provenance mismatch: email=%q src=%q", res.UserEmail, res.Source("user.email"))
	}

	// Unset local override -> falls back cleanly to global!
	removed, err := Unset(LocalConfigPath(repoDir), "user.email")
	if err != nil || !removed {
		t.Fatalf("Unset local email: removed=%v err=%v", removed, err)
	}
	removedAgain, err := Unset(LocalConfigPath(repoDir), "user.email")
	if err != nil || removedAgain {
		t.Fatalf("second Unset should be no-op: removed=%v err=%v", removedAgain, err)
	}
	res = Resolve(repoDir, repoDir)
	if res.UserEmail != "global@example.com" || res.Source("user.email") != "global" {
		t.Fatalf("fallback after Unset failed: email=%q src=%q", res.UserEmail, res.Source("user.email"))
	}

	// Strict validators catch bad input immediately.
	if err := ValidateName(""); err == nil {
		t.Fatal("expected empty name to fail")
	}
	if err := ValidateName("bad\nname"); err == nil {
		t.Fatal("expected multiline name to fail")
	}
	if err := ValidateEmail("not-an-email"); err == nil {
		t.Fatal("expected invalid email to fail")
	}
	if err := ValidateEmail("a b@example.com"); err == nil {
		t.Fatal("expected whitespace email to fail")
	}
	if err := ValidateEmail("ok@example.com"); err != nil {
		t.Fatalf("valid email rejected: %v", err)
	}
	if err := ValidateSigningKey("/nonexistent/key.pub"); err == nil {
		t.Fatal("expected missing signing key file to fail")
	}
	if err := ValidateSigningKey("ssh-ed25519"); err == nil {
		t.Fatal("expected malformed inline key to fail")
	}
	if err := ValidateSigningKey("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest"); err != nil {
		t.Fatalf("valid inline key rejected: %v", err)
	}
	validFile := filepath.Join(home, "key.pub")
	_ = os.WriteFile(validFile, []byte("ssh-ed25519 AAAAC3...\n"), 0o644)
	if err := ValidateSigningKey(validFile); err != nil {
		t.Fatalf("valid key file rejected: %v", err)
	}
	if err := ValidateFilePath("excludes", filepath.Join(home, "missing")); err == nil {
		t.Fatal("expected missing file path to fail")
	}
	if err := ValidateFilePath("excludes", validFile); err != nil {
		t.Fatalf("valid file path rejected: %v", err)
	}
}
