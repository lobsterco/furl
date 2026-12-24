package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/repo"
)

func resolveConfigTargetPath(global bool, repoRoot string) (string, string, error) {
	if global {
		p := furlconfig.GlobalConfigPath()
		if p == "" {
			return "", "", fmt.Errorf("cannot determine global config path")
		}
		return p, "global", nil
	}
	if repoRoot == "" {
		return "", "", fmt.Errorf("not inside a furl repository (pass -g/--global to update ~/.config/furl/config.toml)")
	}
	return furlconfig.LocalConfigPath(repoRoot), "local", nil
}

func currentRepoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if r, err := repo.Open(wd); err == nil {
		root := r.RepoRoot
		_ = r.Close()
		return root
	}
	return ""
}

// --- furl identity ---

func cmdIdentity(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdIdentity([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "identity")
		return nil
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest := args[0], normalizeSubcommandHelp(args[1:])
		switch sub {
		case "ls", "list", "show":
			return cmdIdentityShow(rest)
		case "set":
			return cmdIdentitySet(rest)
		case "unset":
			return cmdIdentityUnset(rest)
		default:
			printCommandHelpTo(os.Stderr, "identity")
			return fmt.Errorf("unknown identity subcommand %q", sub)
		}
	}
	return cmdIdentityShow(args)
}

type identitySnapshot struct {
	Name           string            `json:"name"`
	Email          string            `json:"email"`
	SigningKey     string            `json:"signing_key"`
	AutoSign       bool              `json:"auto_sign"`
	AllowedSigners string            `json:"allowed_signers"`
	Sources        map[string]string `json:"sources"`
}

func buildIdentitySnapshot(res furlconfig.Resolved) identitySnapshot {
	return identitySnapshot{
		Name:           res.UserName,
		Email:          res.UserEmail,
		SigningKey:     res.SigningKey,
		AutoSign:       res.CommitSign,
		AllowedSigners: res.AllowedSignersFile,
		Sources: map[string]string{
			"name":            res.Source("user.name"),
			"email":           res.Source("user.email"),
			"signing_key":     res.Source("user.signing_key"),
			"auto_sign":       res.Source("commit.sign"),
			"allowed_signers": res.Source("sign.allowed_signers"),
		},
	}
}

func cmdIdentityShow(args []string) error {
	fs := newFlagSet("identity")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("identity takes no positional arguments (got %q)", pos[0])
	}
	wd, _ := os.Getwd()
	res := furlconfig.Resolve(wd, currentRepoRoot())
	snap := buildIdentitySnapshot(res)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(snap)
	}
	printSettingLine := func(k, v, src string) {
		if v == "" {
			fmt.Printf("%-16s (unset)\n", k)
			return
		}
		fmt.Printf("%-16s %-36s (%s)\n", k, v, src)
	}
	printSettingLine("name", snap.Name, snap.Sources["name"])
	printSettingLine("email", snap.Email, snap.Sources["email"])
	printSettingLine("signing_key", snap.SigningKey, snap.Sources["signing_key"])
	printSettingLine("auto_sign", fmt.Sprint(snap.AutoSign), snap.Sources["auto_sign"])
	printSettingLine("allowed_signers", snap.AllowedSigners, snap.Sources["allowed_signers"])
	return nil
}

func cmdIdentitySet(args []string) error {
	fs := newFlagSet("identity set")
	var global, signOn, signOff bool
	boolFlag(fs, &global, "g", "global", false, "write to ~/.config/furl/config.toml instead of .furl/local.toml")
	name := fs.String("name", "", "author display name")
	email := fs.String("email", "", "author email address")
	signingKey := fs.String("signing-key", "", "SSH signing key file path or inline OpenSSH public key")
	boolFlag(fs, &signOn, "S", "sign", false, "sign commits automatically by default")
	fs.BoolVar(&signOff, "no-sign", false, "do not sign commits automatically by default")
	allowedSigners := fs.String("allowed-signers", "", "path to OpenSSH allowed_signers file")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("identity set takes flags, not positional arguments (got %q)", pos[0])
	}

	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	setSign := visited["S"] || visited["sign"]
	setNoSign := visited["no-sign"]
	if setSign && setNoSign {
		return fmt.Errorf("identity set: cannot pass both --sign and --no-sign")
	}

	updates := [][2]string{}
	if visited["name"] {
		if err := furlconfig.ValidateName(*name); err != nil {
			return err
		}
		updates = append(updates, [2]string{"user.name", strings.TrimSpace(*name)})
	}
	if visited["email"] {
		if err := furlconfig.ValidateEmail(*email); err != nil {
			return err
		}
		updates = append(updates, [2]string{"user.email", strings.TrimSpace(*email)})
	}
	if visited["signing-key"] {
		if err := furlconfig.ValidateSigningKey(*signingKey); err != nil {
			return err
		}
		updates = append(updates, [2]string{"user.signing_key", strings.TrimSpace(*signingKey)})
	}
	if setSign {
		updates = append(updates, [2]string{"commit.sign", fmt.Sprint(signOn)})
	} else if setNoSign {
		updates = append(updates, [2]string{"commit.sign", fmt.Sprint(!signOff)})
	}
	if visited["allowed-signers"] {
		if err := furlconfig.ValidateFilePath("identity: allowed_signers file", *allowedSigners); err != nil {
			return err
		}
		updates = append(updates, [2]string{"sign.allowed_signers", strings.TrimSpace(*allowedSigners)})
	}
	if len(updates) == 0 {
		return fmt.Errorf("identity set requires at least one flag (--name, --email, --signing-key, --sign/--no-sign, --allowed-signers)")
	}

	target, scope, err := resolveConfigTargetPath(global, currentRepoRoot())
	if err != nil {
		return err
	}
	updatedKeys := make([]string, 0, len(updates))
	for _, kv := range updates {
		if err := furlconfig.Set(target, kv[0], kv[1]); err != nil {
			return err
		}
		updatedKeys = append(updatedKeys, kv[0])
	}
	if *asJSON {
		return emitJSON(map[string]any{"scope": scope, "target": target, "updated": updatedKeys})
	}
	fmt.Printf("updated %s identity in %s\n", scope, target)
	return nil
}

func cmdIdentityUnset(args []string) error {
	fs := newFlagSet("identity unset")
	var global bool
	boolFlag(fs, &global, "g", "global", false, "remove from ~/.config/furl/config.toml instead of .furl/local.toml")
	unsetName := fs.Bool("name", false, "unset author name override")
	unsetEmail := fs.Bool("email", false, "unset author email override")
	unsetKey := fs.Bool("signing-key", false, "unset SSH signing key override")
	unsetSign := fs.Bool("sign", false, "unset automatic commit signing override")
	unsetAllowed := fs.Bool("allowed-signers", false, "unset allowed_signers override")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("identity unset takes flags, not positional arguments (got %q)", pos[0])
	}

	var keys []string
	if *unsetName {
		keys = append(keys, "user.name")
	}
	if *unsetEmail {
		keys = append(keys, "user.email")
	}
	if *unsetKey {
		keys = append(keys, "user.signing_key")
	}
	if *unsetSign {
		keys = append(keys, "commit.sign")
	}
	if *unsetAllowed {
		keys = append(keys, "sign.allowed_signers")
	}
	if len(keys) == 0 {
		return fmt.Errorf("identity unset requires at least one flag (--name, --email, --signing-key, --sign, --allowed-signers)")
	}

	target, scope, err := resolveConfigTargetPath(global, currentRepoRoot())
	if err != nil {
		return err
	}
	removed := 0
	for _, k := range keys {
		ok, err := furlconfig.Unset(target, k)
		if err != nil {
			return err
		}
		if ok {
			removed++
		}
	}
	if *asJSON {
		return emitJSON(map[string]any{"scope": scope, "target": target, "keys": keys, "removed": removed})
	}
	fmt.Printf("unset %d %s identity setting(s) in %s\n", removed, scope, target)
	return nil
}

// --- furl ignore ---

func cmdIgnore(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdIgnore([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "ignore")
		return nil
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest := args[0], normalizeSubcommandHelp(args[1:])
		switch sub {
		case "ls", "list", "show":
			return cmdIgnoreShow(rest)
		case "set":
			return cmdIgnoreSet(rest)
		case "unset":
			return cmdIgnoreUnset(rest)
		case "check":
			return cmdIgnoreCheck(rest)
		default:
			printCommandHelpTo(os.Stderr, "ignore")
			return fmt.Errorf("unknown ignore subcommand %q", sub)
		}
	}
	return cmdIgnoreShow(args)
}

type ignoreSnapshot struct {
	RespectGitignore bool              `json:"respect_gitignore"`
	ExcludesFile     string            `json:"excludes_file"`
	GlobalIgnoreFile string            `json:"global_ignore_file"`
	Sources          map[string]string `json:"sources"`
}

func buildIgnoreSnapshot(res furlconfig.Resolved, repoRespectsGit *bool) ignoreSnapshot {
	respect := res.RespectGitignore
	src := res.Source("core.respect_gitignore")
	if repoRespectsGit != nil && !*repoRespectsGit {
		respect = false
		src = "repo.json"
	}
	return ignoreSnapshot{
		RespectGitignore: respect,
		ExcludesFile:     res.GitExcludesFile,
		GlobalIgnoreFile: furlconfig.GlobalIgnorePath(),
		Sources: map[string]string{
			"respect_gitignore": src,
			"excludes_file":     res.Source("core.excludes_file"),
		},
	}
}

func cmdIgnoreShow(args []string) error {
	fs := newFlagSet("ignore")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("ignore takes no positional arguments (got %q)", pos[0])
	}
	wd, _ := os.Getwd()
	var (
		repoRoot        string
		repoRespectsGit *bool
	)
	if r, oerr := repo.Open(wd); oerr == nil {
		repoRoot = r.RepoRoot
		v := r.Cfg.ShouldRespectGitignore()
		repoRespectsGit = &v
		_ = r.Close()
	}
	res := furlconfig.Resolve(wd, repoRoot)
	snap := buildIgnoreSnapshot(res, repoRespectsGit)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(snap)
	}
	fmt.Printf("%-18s %-36v (%s)\n", "respect_gitignore", snap.RespectGitignore, snap.Sources["respect_gitignore"])
	if snap.ExcludesFile != "" {
		fmt.Printf("%-18s %-36s (%s)\n", "excludes_file", snap.ExcludesFile, snap.Sources["excludes_file"])
	} else {
		fmt.Printf("%-18s (unset)\n", "excludes_file")
	}
	fmt.Printf("%-18s %s\n", "global_ignore", snap.GlobalIgnoreFile)
	return nil
}

func cmdIgnoreSet(args []string) error {
	fs := newFlagSet("ignore set")
	var global, gitOn, gitOff bool
	boolFlag(fs, &global, "g", "global", false, "write to ~/.config/furl/config.toml instead of .furl/local.toml")
	fs.BoolVar(&gitOn, "gitignore", false, "honor .gitignore files alongside .furlignore")
	fs.BoolVar(&gitOff, "no-gitignore", false, "do not honor .gitignore files")
	excludesFile := fs.String("excludes-file", "", "path to global excludes file")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("ignore set takes flags, not positional arguments (got %q)", pos[0])
	}

	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	if visited["gitignore"] && visited["no-gitignore"] {
		return fmt.Errorf("ignore set: cannot pass both --gitignore and --no-gitignore")
	}
	updates := [][2]string{}
	if visited["gitignore"] {
		updates = append(updates, [2]string{"core.respect_gitignore", fmt.Sprint(gitOn)})
	} else if visited["no-gitignore"] {
		updates = append(updates, [2]string{"core.respect_gitignore", fmt.Sprint(!gitOff)})
	}
	if visited["excludes-file"] {
		if err := furlconfig.ValidateFilePath("ignore: excludes file", *excludesFile); err != nil {
			return err
		}
		updates = append(updates, [2]string{"core.excludes_file", strings.TrimSpace(*excludesFile)})
	}
	if len(updates) == 0 {
		return fmt.Errorf("ignore set requires at least one flag (--gitignore, --no-gitignore, --excludes-file)")
	}

	target, scope, err := resolveConfigTargetPath(global, currentRepoRoot())
	if err != nil {
		return err
	}
	updatedKeys := make([]string, 0, len(updates))
	for _, kv := range updates {
		if err := furlconfig.Set(target, kv[0], kv[1]); err != nil {
			return err
		}
		updatedKeys = append(updatedKeys, kv[0])
	}
	if *asJSON {
		return emitJSON(map[string]any{"scope": scope, "target": target, "updated": updatedKeys})
	}
	fmt.Printf("updated %s ignore settings in %s\n", scope, target)
	return nil
}

func cmdIgnoreUnset(args []string) error {
	fs := newFlagSet("ignore unset")
	var global bool
	boolFlag(fs, &global, "g", "global", false, "remove from ~/.config/furl/config.toml instead of .furl/local.toml")
	unsetGit := fs.Bool("gitignore", false, "unset respect_gitignore override")
	unsetExcludes := fs.Bool("excludes-file", false, "unset excludes_file override")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("ignore unset takes flags, not positional arguments (got %q)", pos[0])
	}
	var keys []string
	if *unsetGit {
		keys = append(keys, "core.respect_gitignore")
	}
	if *unsetExcludes {
		keys = append(keys, "core.excludes_file")
	}
	if len(keys) == 0 {
		return fmt.Errorf("ignore unset requires at least one flag (--gitignore, --excludes-file)")
	}
	target, scope, err := resolveConfigTargetPath(global, currentRepoRoot())
	if err != nil {
		return err
	}
	removed := 0
	for _, k := range keys {
		ok, err := furlconfig.Unset(target, k)
		if err != nil {
			return err
		}
		if ok {
			removed++
		}
	}
	if *asJSON {
		return emitJSON(map[string]any{"scope": scope, "target": target, "keys": keys, "removed": removed})
	}
	fmt.Printf("unset %d %s ignore setting(s) in %s\n", removed, scope, target)
	return nil
}

func cmdIgnoreCheck(args []string) error {
	fs := newFlagSet("ignore check")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("ignore check requires at least one path")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	type checkItem struct {
		Path    string `json:"path"`
		Ignored bool   `json:"ignored"`
	}
	results := make([]checkItem, 0, len(pos))
	for _, raw := range pos {
		rp, err := resolveRepoPath(r, raw)
		if err != nil {
			return err
		}
		ignored, err := r.IsIgnored(rp)
		if err != nil {
			return err
		}
		results = append(results, checkItem{Path: rp, Ignored: ignored})
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	for _, item := range results {
		status := "tracked"
		if item.Ignored {
			status = "ignored"
		}
		fmt.Printf("%-8s %s\n", status, item.Path)
	}
	return nil
}

// --- furl settings (unified read-only dump) ---

type settingsDump struct {
	Repository *repoSettingsInfo `json:"repository,omitempty"`
	Remotes    []repo.RemoteInfo `json:"remotes,omitempty"`
	Identity   identitySnapshot  `json:"identity"`
	Ignore     ignoreSnapshot    `json:"ignore"`
	Files      settingsFiles     `json:"files"`
}

type repoSettingsInfo struct {
	Root          string `json:"root"`
	CheckoutDir   string `json:"checkout_dir"`
	RepoID        string `json:"repo_id"`
	Branch        string `json:"branch"`
	Head          string `json:"head"`
	View          string `json:"view"`
	Encrypted     bool   `json:"encrypted"`
	RequireSigned bool   `json:"require_signed"`
	MaxCacheBytes int64  `json:"max_cache_bytes"`
	Concurrency   int    `json:"concurrency"`
}

type settingsFiles struct {
	GlobalConfig string `json:"global_config"`
	LocalConfig  string `json:"local_config,omitempty"`
	RepoConfig   string `json:"repo_config,omitempty"`
}

func cmdSettings(args []string) error {
	fs := newFlagSet("settings")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("settings is read-only and takes no positional arguments (use `furl identity set`, `furl remote set`, or `furl ignore set`)")
	}

	wd, _ := os.Getwd()
	dump := settingsDump{
		Files: settingsFiles{
			GlobalConfig: furlconfig.GlobalConfigPath(),
		},
	}

	var (
		repoRoot        string
		repoRespectsGit *bool
	)
	if r, oerr := repo.Open(wd); oerr == nil {
		repoRoot = r.RepoRoot
		v := r.Cfg.ShouldRespectGitignore()
		repoRespectsGit = &v
		dump.Repository = &repoSettingsInfo{
			Root:          r.RepoRoot,
			CheckoutDir:   r.Dir,
			RepoID:        r.Cfg.RepoID,
			Branch:        r.Info.Branch,
			Head:          r.Info.Head,
			View:          r.Info.View.Describe(),
			Encrypted:     r.Cipher != nil,
			RequireSigned: r.Cfg.RequireSigned,
			MaxCacheBytes: r.Cfg.MaxCacheBytes,
			Concurrency:   r.Cfg.Concurrency,
		}
		dump.Remotes = r.ListRemotes()
		dump.Files.LocalConfig = furlconfig.LocalConfigPath(r.RepoRoot)
		dump.Files.RepoConfig = workspace.RepoConfigPath(r.RepoRoot)
		_ = r.Close()
	}

	res := furlconfig.Resolve(wd, repoRoot)
	dump.Identity = buildIdentitySnapshot(res)
	dump.Ignore = buildIgnoreSnapshot(res, repoRespectsGit)

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(dump)
	}

	if dump.Repository != nil {
		fmt.Println("Repository:")
		fmt.Printf("  %-18s %s\n", "root", dump.Repository.Root)
		fmt.Printf("  %-18s %s (%s)\n", "branch", dump.Repository.Branch, short(dump.Repository.Head))
		fmt.Printf("  %-18s %s\n", "view", dump.Repository.View)
		fmt.Printf("  %-18s %v\n", "encrypted", dump.Repository.Encrypted)
		fmt.Printf("  %-18s %v\n", "require_signed", dump.Repository.RequireSigned)
		fmt.Printf("  %-18s %s\n", "max_cache", humanBytes(dump.Repository.MaxCacheBytes))
		fmt.Printf("  %-18s %d\n", "concurrency", dump.Repository.Concurrency)
		fmt.Println()
		fmt.Println("Remotes:  (manage with `furl remote`)")
		if len(dump.Remotes) == 0 {
			fmt.Println("  (none)")
		} else {
			for _, rm := range dump.Remotes {
				marker := " "
				if rm.Default {
					marker = "*"
				}
				extra := ""
				if rm.Endpoint != "" {
					extra = fmt.Sprintf("  (endpoint %s)", rm.Endpoint)
				}
				fmt.Printf("  %s %-16s %s%s\n", marker, rm.Name, rm.URI, extra)
			}
		}
		fmt.Println()
	}

	fmt.Println("Identity:  (manage with `furl identity`)")
	printRow := func(k, v, src string) {
		if v == "" {
			fmt.Printf("  %-18s (unset)\n", k)
			return
		}
		fmt.Printf("  %-18s %-34s (%s)\n", k, v, src)
	}
	printRow("name", dump.Identity.Name, dump.Identity.Sources["name"])
	printRow("email", dump.Identity.Email, dump.Identity.Sources["email"])
	printRow("signing_key", dump.Identity.SigningKey, dump.Identity.Sources["signing_key"])
	printRow("auto_sign", fmt.Sprint(dump.Identity.AutoSign), dump.Identity.Sources["auto_sign"])
	printRow("allowed_signers", dump.Identity.AllowedSigners, dump.Identity.Sources["allowed_signers"])
	fmt.Println()

	fmt.Println("Ignore:  (manage with `furl ignore`)")
	printRow("respect_gitignore", fmt.Sprint(dump.Ignore.RespectGitignore), dump.Ignore.Sources["respect_gitignore"])
	printRow("excludes_file", dump.Ignore.ExcludesFile, dump.Ignore.Sources["excludes_file"])
	fmt.Printf("  %-18s %s\n", "global_ignore", dump.Ignore.GlobalIgnoreFile)
	fmt.Println()

	fmt.Println("Files:")
	fmt.Printf("  %-18s %s\n", "global", dump.Files.GlobalConfig)
	if dump.Files.LocalConfig != "" {
		fmt.Printf("  %-18s %s\n", "local", dump.Files.LocalConfig)
		fmt.Printf("  %-18s %s\n", "repo", dump.Files.RepoConfig)
	}
	return nil
}
