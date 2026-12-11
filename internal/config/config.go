// Package config loads and updates furl's two-tier user/repo configuration
// (~/.config/furl/config.toml and <repo>/.furl/local.toml) with graceful
// read-only fallback to Git's user identity, global excludes, and SSH signing
// configuration (~/.gitconfig and enclosing .git/config).
package config

import (
	"bufio"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Resolved holds the effective configuration for a command invocation.
type Resolved struct {
	UserName           string
	UserEmail          string
	SigningKey         string
	CommitSign         bool
	AllowedSignersFile string
	GitExcludesFile    string
	RespectGitignore   bool
}

// AuthorDisplay returns "Name <email>", "Name", "<email>", or "user@host".
func (r Resolved) AuthorDisplay() string {
	switch {
	case r.UserName != "" && r.UserEmail != "":
		return fmt.Sprintf("%s <%s>", r.UserName, r.UserEmail)
	case r.UserName != "":
		return r.UserName
	case r.UserEmail != "":
		return r.UserEmail
	default:
		return fallbackAuthor()
	}
}

// GlobalDir returns ~/.config/furl (or $XDG_CONFIG_HOME/furl).
func GlobalDir() string {
	if xdg := trimWS(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "furl")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "furl")
}

// GlobalConfigPath returns ~/.config/furl/config.toml.
func GlobalConfigPath() string {
	dir := GlobalDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "config.toml")
}

// GlobalIgnorePath returns ~/.config/furl/ignore.
func GlobalIgnorePath() string {
	dir := GlobalDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "ignore")
}

// LocalConfigPath returns <repoRoot>/.furl/local.toml (untracked per-repo overrides).
func LocalConfigPath(repoRoot string) string {
	if repoRoot == "" {
		return ""
	}
	return filepath.Join(repoRoot, ".furl", "local.toml")
}

// CanonicalKey normalizes a dotted config key (case-insensitive) and validates
// that it is one of furl's supported configuration keys.
func CanonicalKey(k string) (string, error) {
	norm := strings.ToLower(trimWS(k))
	switch norm {
	case "user.name",
		"user.email",
		"user.signing_key",
		"commit.sign",
		"core.respect_gitignore",
		"core.excludes_file",
		"sign.allowed_signers":
		return norm, nil
	case "user.signingkey":
		return "user.signing_key", nil
	case "gpg.ssh.allowedsignersfile":
		return "sign.allowed_signers", nil
	case "core.excludesfile":
		return "core.excludes_file", nil
	default:
		return "", fmt.Errorf("config: unknown key %q (supported: user.name, user.email, user.signing_key, commit.sign, core.respect_gitignore, core.excludes_file, sign.allowed_signers)", k)
	}
}

// Resolve merges defaults, Git config fallbacks, global furl config,
// repo-local furl config, and environment variables.
func Resolve(checkoutDir, repoRoot string) Resolved {
	res := Resolved{
		RespectGitignore: true,
	}

	// Layer 1: Global Git config (~/.gitconfig and XDG git config).
	gitGlobal := map[string]string{}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		xdgGit := trimWS(os.Getenv("XDG_CONFIG_HOME"))
		if xdgGit == "" {
			xdgGit = filepath.Join(home, ".config")
		}
		mergeFile(gitGlobal, filepath.Join(xdgGit, "git", "config"), true, 0)
		mergeFile(gitGlobal, filepath.Join(home, ".gitconfig"), true, 0)
	}
	// Layer 2: Enclosing Git repo config (.git/config) when working inside a Git tree.
	gitLocal := map[string]string{}
	if gitDir := FindEnclosingGitDir(checkoutDir); gitDir != "" {
		mergeFile(gitLocal, filepath.Join(gitDir, "config"), true, 0)
	}
	gitMerged := mergeMaps(gitGlobal, gitLocal)
	applyGitDefaults(&res, gitMerged)

	// Layer 3: Global furl config (~/.config/furl/config.toml).
	if p := GlobalConfigPath(); p != "" {
		m := map[string]string{}
		mergeFile(m, p, false, 0)
		applyFurlMap(&res, m)
	}

	// Layer 4: Repo-local furl config (<repoRoot>/.furl/local.toml).
	if p := LocalConfigPath(repoRoot); p != "" {
		m := map[string]string{}
		mergeFile(m, p, false, 0)
		applyFurlMap(&res, m)
	}

	// Layer 5: Environment variables.
	if a := trimWS(os.Getenv("FURL_AUTHOR")); a != "" {
		name, email := ParseAuthorString(a)
		if name != "" {
			res.UserName = name
		}
		if email != "" {
			res.UserEmail = email
		}
	}
	if n := trimWS(os.Getenv("FURL_AUTHOR_NAME")); n != "" {
		res.UserName = n
	}
	if e := trimWS(os.Getenv("FURL_AUTHOR_EMAIL")); e != "" {
		res.UserEmail = e
	}
	if sk := trimWS(os.Getenv("FURL_SIGNING_KEY")); sk != "" {
		res.SigningKey = expandTilde(sk)
	}
	if as := trimWS(os.Getenv("FURL_ALLOWED_SIGNERS")); as != "" {
		res.AllowedSignersFile = expandTilde(as)
	}
	if cs := trimWS(os.Getenv("FURL_COMMIT_SIGN")); cs != "" {
		if b, err := strconv.ParseBool(cs); err == nil {
			res.CommitSign = b
		}
	}

	// Default Git global excludes fallback (~/.config/git/ignore) if unset.
	if res.GitExcludesFile == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			xdg := trimWS(os.Getenv("XDG_CONFIG_HOME"))
			if xdg == "" {
				xdg = filepath.Join(home, ".config")
			}
			cand := filepath.Join(xdg, "git", "ignore")
			if _, err := os.Stat(cand); err == nil {
				res.GitExcludesFile = cand
			}
		}
	}

	// Last-resort identity fallback when neither furl nor git configured one.
	if res.UserName == "" && res.UserEmail == "" {
		res.UserName = fallbackAuthor()
	}

	return res
}

// ParseAuthorString splits "Name <email>" into (name, email). Plain strings
// without angle brackets are returned as name (or email if they contain '@').
func ParseAuthorString(s string) (name, email string) {
	s = trimWS(s)
	if s == "" {
		return "", ""
	}
	if lt := strings.LastIndex(s, "<"); lt >= 0 && strings.HasSuffix(s, ">") {
		name = trimWS(s[:lt])
		email = trimWS(s[lt+1 : len(s)-1])
		return name, email
	}
	if strings.Contains(s, "@") && !strings.ContainsAny(s, " \t") {
		return "", s
	}
	return s, ""
}

// ReadFile parses a single TOML/INI config file into canonical lowercase keys.
func ReadFile(path string) (map[string]string, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	m := map[string]string{}
	mergeFile(m, path, false, 0)
	return m, nil
}

// Set updates one key in a furl config TOML file (global or local), creating
// the file and parent directories as needed.
func Set(path, key, value string) error {
	canon, err := CanonicalKey(key)
	if err != nil {
		return err
	}
	if canon == "commit.sign" || canon == "core.respect_gitignore" {
		b, err := strconv.ParseBool(trimWS(value))
		if err != nil {
			return fmt.Errorf("config: %s expects true or false, got %q", canon, value)
		}
		value = strconv.FormatBool(b)
	}
	m, err := ReadFile(path)
	if err != nil {
		return err
	}
	m[canon] = value
	return writeTOML(path, m)
}

// Get returns the effective value of one canonical key from a Resolved config.
func (r Resolved) Get(key string) (string, error) {
	canon, err := CanonicalKey(key)
	if err != nil {
		return "", err
	}
	switch canon {
	case "user.name":
		return r.UserName, nil
	case "user.email":
		return r.UserEmail, nil
	case "user.signing_key":
		return r.SigningKey, nil
	case "commit.sign":
		return strconv.FormatBool(r.CommitSign), nil
	case "core.respect_gitignore":
		return strconv.FormatBool(r.RespectGitignore), nil
	case "core.excludes_file":
		return r.GitExcludesFile, nil
	case "sign.allowed_signers":
		return r.AllowedSignersFile, nil
	default:
		return "", fmt.Errorf("config: unknown key %q", key)
	}
}

// List returns all effective settings in sorted key order.
func (r Resolved) List() [][2]string {
	return [][2]string{
		{"commit.sign", strconv.FormatBool(r.CommitSign)},
		{"core.excludes_file", r.GitExcludesFile},
		{"core.respect_gitignore", strconv.FormatBool(r.RespectGitignore)},
		{"sign.allowed_signers", r.AllowedSignersFile},
		{"user.email", r.UserEmail},
		{"user.name", r.UserName},
		{"user.signing_key", r.SigningKey},
	}
}

// FindEnclosingGitRoot walks upward from startDir looking for a directory
// containing a .git directory or .git worktree file. Returns "" if none.
func FindEnclosingGitRoot(startDir string) string {
	if startDir == "" {
		return ""
	}
	cur, err := filepath.Abs(startDir)
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// FindEnclosingGitDir returns the actual .git metadata directory for startDir,
// following worktree `.git` pointer files (`gitdir: ...`) cleanly.
func FindEnclosingGitDir(startDir string) string {
	root := FindEnclosingGitRoot(startDir)
	if root == "" {
		return ""
	}
	dotGit := filepath.Join(root, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return ""
	}
	if fi.IsDir() {
		return dotGit
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	line := trimWS(string(data))
	if strings.HasPrefix(line, "gitdir:") {
		target := trimWS(strings.TrimPrefix(line, "gitdir:"))
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		return filepath.Clean(target)
	}
	return ""
}

// FindEnclosingGitCommonDir returns the shared git common dir (so worktrees
// still find .git/info/exclude and .git/config).
func FindEnclosingGitCommonDir(startDir string) string {
	gitDir := FindEnclosingGitDir(startDir)
	if gitDir == "" {
		return ""
	}
	if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		rel := trimWS(string(data))
		if rel != "" {
			if !filepath.IsAbs(rel) {
				return filepath.Clean(filepath.Join(gitDir, rel))
			}
			return filepath.Clean(rel)
		}
	}
	return gitDir
}

func applyGitDefaults(res *Resolved, m map[string]string) {
	if v := trimWS(m["user.name"]); v != "" {
		res.UserName = v
	}
	if v := trimWS(m["user.email"]); v != "" {
		res.UserEmail = v
	}
	if v := trimWS(m["core.excludesfile"]); v != "" {
		res.GitExcludesFile = expandTilde(v)
	}
	if v := trimWS(m["gpg.ssh.allowedsignersfile"]); v != "" {
		res.AllowedSignersFile = expandTilde(v)
	}
	gpgFormat := strings.ToLower(trimWS(m["gpg.format"]))
	if sk := trimWS(m["user.signingkey"]); sk != "" {
		skClean := strings.TrimPrefix(sk, "key::")
		if gpgFormat == "ssh" || looksLikeSSHKey(skClean) {
			res.SigningKey = expandTilde(skClean)
		}
	}
}

func applyFurlMap(res *Resolved, m map[string]string) {
	if v, ok := m["user.name"]; ok && v != "" {
		res.UserName = v
	}
	if v, ok := m["user.email"]; ok && v != "" {
		res.UserEmail = v
	}
	if v, ok := m["user.signing_key"]; ok && v != "" {
		res.SigningKey = expandTilde(v)
	}
	if v, ok := m["sign.allowed_signers"]; ok && v != "" {
		res.AllowedSignersFile = expandTilde(v)
	}
	if v, ok := m["core.excludes_file"]; ok && v != "" {
		res.GitExcludesFile = expandTilde(v)
	}
	if v, ok := m["commit.sign"]; ok {
		if b, err := strconv.ParseBool(strings.ToLower(trimWS(v))); err == nil {
			res.CommitSign = b
		}
	}
	if v, ok := m["core.respect_gitignore"]; ok {
		if b, err := strconv.ParseBool(strings.ToLower(trimWS(v))); err == nil {
			res.RespectGitignore = b
		}
	}
}

func looksLikeSSHKey(s string) bool {
	if strings.HasPrefix(s, "ssh-") || strings.HasPrefix(s, "sk-ssh-") {
		return true
	}
	expanded := expandTilde(s)
	if strings.HasSuffix(expanded, ".pub") || strings.Contains(expanded, string(filepath.Separator)+".ssh"+string(filepath.Separator)) {
		return true
	}
	return false
}

func mergeFile(dst map[string]string, path string, isGit bool, depth int) {
	if depth > 4 || path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := trimWS(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			hdr := trimWS(line[1 : len(line)-1])
			// Handle git [section "subsection"] headers as section.subsection
			if idx := strings.IndexAny(hdr, " \t"); idx >= 0 {
				sec := strings.ToLower(trimWS(hdr[:idx]))
				sub := trimWS(hdr[idx+1:])
				sub = strings.Trim(sub, `"`)
				if isGit && strings.HasPrefix(sec, "includeif") {
					// Skip conditional git includeIf blocks unless we evaluate them;
					// avoid misattributing their path = ... to [include].
					section = "__skip__"
				} else {
					section = sec + "." + strings.ToLower(sub)
				}
			} else {
				section = strings.ToLower(hdr)
			}
			continue
		}
		if section == "__skip__" {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		k := strings.ToLower(trimWS(line[:eq]))
		v := parseValue(trimWS(line[eq+1:]))
		if k == "" {
			continue
		}
		fullKey := k
		if section != "" {
			fullKey = section + "." + k
		}
		if isGit && fullKey == "include.path" && v != "" {
			inc := expandTilde(v)
			if !filepath.IsAbs(inc) {
				inc = filepath.Join(filepath.Dir(path), inc)
			}
			mergeFile(dst, inc, true, depth+1)
			continue
		}
		dst[fullKey] = v
	}
}

func parseValue(v string) string {
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		if v[0] == '"' {
			if unq, err := strconv.Unquote(v); err == nil {
				return unq
			}
		}
		return v[1 : len(v)-1]
	}
	// Strip trailing inline # comment for unquoted values.
	if i := strings.Index(v, " #"); i >= 0 {
		v = trimWS(v[:i])
	}
	return v
}

func writeTOML(path string, m map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	bySection := map[string][][2]string{}
	for k, v := range m {
		sec, field := "", k
		if dot := strings.LastIndex(k, "."); dot >= 0 {
			sec = k[:dot]
			field = k[dot+1:]
		}
		bySection[sec] = append(bySection[sec], [2]string{field, v})
	}
	sections := make([]string, 0, len(bySection))
	for s := range bySection {
		sections = append(sections, s)
	}
	sort.Strings(sections)

	var b strings.Builder
	for i, s := range sections {
		if i > 0 {
			b.WriteByte('\n')
		}
		if s != "" {
			b.WriteString("[" + s + "]\n")
		}
		entries := bySection[s]
		sort.Slice(entries, func(a, c int) bool { return entries[a][0] < entries[c][0] })
		for _, kv := range entries {
			if kv[1] == "true" || kv[1] == "false" {
				b.WriteString(fmt.Sprintf("%s = %s\n", kv[0], kv[1]))
			} else {
				b.WriteString(fmt.Sprintf("%s = %q\n", kv[0], kv[1]))
			}
		}
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func mergeMaps(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func expandTilde(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func fallbackAuthor() string {
	name := os.Getenv("USER")
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	host, _ := os.Hostname()
	if name == "" {
		name = "unknown"
	}
	if host == "" {
		return name
	}
	return name + "@" + host
}

func trimWS(s string) string { return strings.Trim(s, " \t\r\n\v\f") }
