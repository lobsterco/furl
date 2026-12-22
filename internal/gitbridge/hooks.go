package gitbridge

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	furlconfig "github.com/lobsterco/furl/internal/config"
)

const hookMarker = "# furl-git-bridge-hook v1"

// HookOptions configures `InstallHooks`.
type HookOptions struct {
	Push  bool // also install a pre-push hook that runs `furl push`
	Force bool // overwrite an existing non-furl hook
}

// HookStatusEntry reports the installation state of one Git hook.
type HookStatusEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Installed bool   `json:"installed"`
	Managed   bool   `json:"managed"` // true if installed & owned by furl
}

// EnsureGitExclude idempotently adds `.furl/` to `<gitCommonDir>/info/exclude`
// so Git never sees furl's internal state directory when coexisting.
func EnsureGitExclude(repoRoot string) (bool, error) {
	commonDir := furlconfig.FindEnclosingGitCommonDir(repoRoot)
	if commonDir == "" {
		return false, nil
	}
	infoDir := filepath.Join(commonDir, "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return false, err
	}
	excludePath := filepath.Join(infoDir, "exclude")
	existing, err := os.ReadFile(excludePath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	for _, line := range strings.Split(string(existing), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == ".furl/" || trimmed == ".furl" || trimmed == "/.furl/" {
			return false, nil
		}
	}
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString("# furl workspace metadata (added by furl)\n.furl/\n")
	if err := os.WriteFile(excludePath, []byte(b.String()), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// HookStatus reports whether furl's coexistence hooks are installed in the
// enclosing Git repository.
func HookStatus(repoRoot string) ([]HookStatusEntry, error) {
	commonDir := furlconfig.FindEnclosingGitCommonDir(repoRoot)
	if commonDir == "" {
		return nil, fmt.Errorf("gitbridge: not inside a git repository")
	}
	hooksDir := filepath.Join(commonDir, "hooks")
	names := []string{"post-commit", "pre-push"}
	out := make([]HookStatusEntry, 0, len(names))
	for _, name := range names {
		p := filepath.Join(hooksDir, name)
		data, err := os.ReadFile(p)
		if err != nil {
			out = append(out, HookStatusEntry{Name: name, Path: p})
			continue
		}
		out = append(out, HookStatusEntry{
			Name:      name,
			Path:      p,
			Installed: true,
			Managed:   strings.Contains(string(data), hookMarker),
		})
	}
	return out, nil
}

// InstallHooks installs furl coexistence hooks into `<gitCommonDir>/hooks/`
// and ensures `.furl/` is listed in `.git/info/exclude`.
func InstallHooks(repoRoot string, opts HookOptions) ([]string, error) {
	commonDir := furlconfig.FindEnclosingGitCommonDir(repoRoot)
	if commonDir == "" {
		return nil, fmt.Errorf("gitbridge: not inside a git repository")
	}
	if _, err := EnsureGitExclude(repoRoot); err != nil {
		return nil, err
	}
	hooksDir := filepath.Join(commonDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return nil, err
	}

	toWrite := map[string]string{
		"post-commit": postCommitHookScript(),
	}
	if opts.Push {
		toWrite["pre-push"] = prePushHookScript()
	}

	// Pre-check ALL target hooks for non-furl collisions before writing any file.
	for _, name := range []string{"post-commit", "pre-push"} {
		if _, ok := toWrite[name]; !ok {
			continue
		}
		p := filepath.Join(hooksDir, name)
		if existing, err := os.ReadFile(p); err == nil {
			if !strings.Contains(string(existing), hookMarker) && !opts.Force {
				return nil, fmt.Errorf("gitbridge: existing non-furl %s hook at %s (pass -f/--force to overwrite)", name, p)
			}
		}
	}

	var installed []string
	for _, name := range []string{"post-commit", "pre-push"} {
		body, ok := toWrite[name]
		if !ok {
			continue
		}
		p := filepath.Join(hooksDir, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			return installed, err
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return installed, err
		}
		installed = append(installed, name)
	}
	return installed, nil
}

// RemoveHooks removes furl-managed hooks from `<gitCommonDir>/hooks/`, leaving
// any non-furl user hooks untouched.
func RemoveHooks(repoRoot string) ([]string, error) {
	commonDir := furlconfig.FindEnclosingGitCommonDir(repoRoot)
	if commonDir == "" {
		return nil, fmt.Errorf("gitbridge: not inside a git repository")
	}
	hooksDir := filepath.Join(commonDir, "hooks")
	var removed []string
	for _, name := range []string{"post-commit", "pre-push"} {
		p := filepath.Join(hooksDir, name)
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if !strings.Contains(string(data), hookMarker) {
			continue
		}
		if err := os.Remove(p); err != nil {
			return removed, err
		}
		removed = append(removed, name)
	}
	return removed, nil
}

func postCommitHookScript() string {
	return `#!/usr/bin/env sh
` + hookMarker + `
# Mirror each Git commit into the coexisting furl repository (capturing both
# code and any large files ignored by .gitignore but un-ignored by .furlignore).
set -eu
if [ "${FURL_SKIP_GIT_HOOK:-}" = "1" ] || ! command -v furl >/dev/null 2>&1; then
  exit 0
fi
if [ ! -d ".furl" ]; then
  exit 0
fi
git_sha="$(git rev-parse HEAD 2>/dev/null || true)"
git_msg="$(git log -1 --pretty=%B 2>/dev/null | sed -e 's/[[:space:]]*$//' || true)"
if [ -z "$git_msg" ]; then
  git_msg="git commit ${git_sha}"
fi
out="$(furl commit -m "$git_msg" -k "git_sha=${git_sha}" 2>&1)" || {
  case "$out" in
    *"nothing to do"*|*"nothing to commit"*) exit 0 ;;
    *) printf 'furl post-commit hook warning: %s\n' "$out" >&2; exit 0 ;;
  esac
}
`
}

func prePushHookScript() string {
	return `#!/usr/bin/env sh
` + hookMarker + `
# Push coexisting furl commits in lockstep when pushing Git branches.
set -eu
if [ "${FURL_SKIP_GIT_HOOK:-}" = "1" ] || ! command -v furl >/dev/null 2>&1; then
  exit 0
fi
if [ ! -d ".furl" ]; then
  exit 0
fi
furl push
`
}
