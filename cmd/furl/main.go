// Command furl is the single-binary entry point for the furl version control
// and workspace snapshot engine.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lobsterco/furl/internal/gitbridge"
	"github.com/lobsterco/furl/internal/workspace"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/diff"
	"github.com/lobsterco/furl/pkg/repo"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

var version = "0.1.0-dev"

type hintedError struct {
	err  error
	hint string
}

func (e *hintedError) Error() string { return e.err.Error() }
func (e *hintedError) Unwrap() error { return e.err }

var (
	cliCtxMu sync.RWMutex
	cliCtx   = context.Background()
)

// commandContext returns the root context for the active CLI invocation. In
// the real binary it is cancelled on SIGINT/SIGTERM; tests using run() get a
// plain background context.
func commandContext() context.Context {
	cliCtxMu.RLock()
	defer cliCtxMu.RUnlock()
	return cliCtx
}

func setCommandContext(ctx context.Context) func() {
	cliCtxMu.Lock()
	prev := cliCtx
	cliCtx = ctx
	cliCtxMu.Unlock()
	return func() {
		cliCtxMu.Lock()
		cliCtx = prev
		cliCtxMu.Unlock()
	}
}

func signalExitCode(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 130
}

func emitJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var (
		sigMu    sync.Mutex
		gotSig   os.Signal
		msgOnce  sync.Once
		sigMsgOK = make(chan struct{})
	)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-sigCh:
			sigMu.Lock()
			gotSig = sig
			sigMu.Unlock()
			cancel()
			ep := stderrPalette()
			fmt.Fprintf(os.Stderr, "\n%s %s\n", ep.boldYellow("furl:"), "interrupted — press Ctrl-C again to force quit")
			msgOnce.Do(func() { close(sigMsgOK) })
			select {
			case sig2 := <-sigCh:
				os.Exit(signalExitCode(sig2))
			case <-done:
			}
		case <-done:
		}
	}()

	err := runWithContext(ctx, os.Args[1:])
	close(done)

	sigMu.Lock()
	sig := gotSig
	sigMu.Unlock()
	if sig != nil && err != nil && ctx.Err() != nil {
		// Ensure the graceful-interrupt guidance is written before exit.
		<-sigMsgOK
		os.Exit(signalExitCode(sig))
	}
	if err != nil {
		if isErrHelp(err) {
			return
		}
		ep := stderrPalette()
		fmt.Fprintf(os.Stderr, "%s %s\n", ep.boldRed("furl:"), err)
		var he *hintedError
		if errors.As(err, &he) && he.hint != "" {
			fmt.Fprintln(os.Stderr, he.hint)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	return runWithContext(context.Background(), args)
}

func runWithContext(ctx context.Context, args []string) error {
	restore := setCommandContext(ctx)
	defer restore()
	return dispatch(args)
}

func dispatch(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version", "--version", "-v":
		fmt.Println("furl", version)
		return nil
	case "help", "--help", "-h":
		if len(rest) == 0 || isHelpArg(rest[0]) || rest[0] == "version" {
			usage()
			return nil
		}
		target := []string{rest[0]}
		if (rest[0] == "branch" || rest[0] == "key" || rest[0] == "remote" || rest[0] == "identity" || rest[0] == "ignore" || rest[0] == "import" || rest[0] == "export" || rest[0] == "git" || rest[0] == "pr" || rest[0] == "tag" || rest[0] == "hub") && len(rest) > 1 && !isHelpArg(rest[1]) {
			target = append(target, rest[1])
			if rest[0] == "hub" && len(rest) > 2 && !isHelpArg(rest[2]) {
				target = append(target, rest[2])
			}
		}
		target = append(target, "--help")
		return handleHelpErr(run(target))
	case "init":
		return handleHelpErr(cmdInit(normalizeSubcommandHelp(rest)))
	case "clone":
		return handleHelpErr(cmdClone(normalizeSubcommandHelp(rest)))
	case "remote":
		return handleHelpErr(cmdRemote(rest))
	case "push":
		return handleHelpErr(cmdPush(normalizeSubcommandHelp(rest)))
	case "pull":
		return handleHelpErr(cmdPull(normalizeSubcommandHelp(rest)))
	case "status":
		return handleHelpErr(cmdStatus(normalizeSubcommandHelp(rest)))
	case "commit":
		return handleHelpErr(cmdCommit(normalizeSubcommandHelp(rest)))
	case "diff":
		return handleHelpErr(cmdDiff(normalizeSubcommandHelp(rest)))
	case "log":
		return handleHelpErr(cmdLog(normalizeSubcommandHelp(rest)))
	case "merge":
		return handleHelpErr(cmdMerge(normalizeSubcommandHelp(rest)))
	case "ls":
		return handleHelpErr(cmdLS(normalizeSubcommandHelp(rest)))
	case "tree":
		return handleHelpErr(cmdTree(normalizeSubcommandHelp(rest)))
	case "cat":
		return handleHelpErr(cmdCat(normalizeSubcommandHelp(rest)))
	case "fetch":
		return handleHelpErr(cmdFetch(normalizeSubcommandHelp(rest)))
	case "evict":
		return handleHelpErr(cmdEvict(normalizeSubcommandHelp(rest)))
	case "rm":
		return handleHelpErr(cmdRM(normalizeSubcommandHelp(rest)))
	case "restore":
		return handleHelpErr(cmdRestore(normalizeSubcommandHelp(rest)))
	case "reset":
		return handleHelpErr(cmdReset(normalizeSubcommandHelp(rest)))
	case "check":
		return handleHelpErr(cmdCheck(normalizeSubcommandHelp(rest)))
	case "clean":
		return handleHelpErr(cmdClean(normalizeSubcommandHelp(rest)))
	case "backfill":
		return handleHelpErr(cmdBackfill(normalizeSubcommandHelp(rest)))
	case "compact":
		return handleHelpErr(cmdCompact(normalizeSubcommandHelp(rest)))
	case "reindex":
		return handleHelpErr(cmdReindex(normalizeSubcommandHelp(rest)))
	case "key":
		return handleHelpErr(cmdKey(rest))
	case "verify":
		return handleHelpErr(cmdVerify(normalizeSubcommandHelp(rest)))
	case "identity":
		return handleHelpErr(cmdIdentity(rest))
	case "ignore":
		return handleHelpErr(cmdIgnore(rest))
	case "settings":
		return handleHelpErr(cmdSettings(normalizeSubcommandHelp(rest)))
	case "watch":
		return handleHelpErr(cmdWatch(normalizeSubcommandHelp(rest)))
	case "branch":
		return handleHelpErr(cmdBranch(rest))
	case "tag":
		return handleHelpErr(cmdTag(normalizeSubcommandHelp(rest)))
	case "cd":
		return handleHelpErr(cmdCD(normalizeSubcommandHelp(rest)))
	case "shell-init":
		return handleHelpErr(cmdShellInit(normalizeSubcommandHelp(rest)))
	case "hub":
		return handleHelpErr(cmdHub(rest))
	case "login":
		return handleHelpErr(cmdLogin(normalizeSubcommandHelp(rest)))
	case "logout":
		return handleHelpErr(cmdLogout(normalizeSubcommandHelp(rest)))
	case "whoami":
		return handleHelpErr(cmdWhoami(normalizeSubcommandHelp(rest)))
	case "pr":
		return handleHelpErr(cmdPr(normalizeSubcommandHelp(rest)))
	case "stack":
		return handleHelpErr(cmdStack(normalizeSubcommandHelp(rest)))
	case "import":
		return handleHelpErr(cmdImport(rest))
	case "export":
		return handleHelpErr(cmdExport(rest))
	case "git":
		return handleHelpErr(cmdGit(rest))
	case "mcp":
		return handleHelpErr(cmdMCP(normalizeSubcommandHelp(rest)))
	case "update":
		return handleHelpErr(cmdUpdate(normalizeSubcommandHelp(rest)))
	default:
		usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func handleHelpErr(err error) error {
	if err != nil && isErrHelp(err) {
		return nil
	}
	return err
}

func usage() {
	fmt.Print(`furl — zero-server, S3/GCS-native version control

usage: furl <command> [flags]

Setup & Remotes:
  init [remote-uri] [dir]            initialize a repository (optionally bound to a remote URI)
  clone <remote> [dir]               clone a remote repository (uses default.view if present)
  remote [ls|add|set|rename|default|rm|probe] manage named remotes & probe bucket compatibility
  push [remote]                      upload commits and fast-forward the remote branch
  pull [remote]                      fast-forward the current branch from a remote
  hub <login|logout|whoami|pr|repo|key|status|diff|ci|mirror>  authenticate & manage repos, keys, PRs, statuses, shares, and CI on furl Hub

Stacked Branches & Pull Requests:
  stack [ls|parent|sync|submit]      inspect, track, merge-forward, and submit stacked branches
  pr <ls|create|edit|view|merge>     manage stacked pull requests on a furl Hub remote

Current branch:
  status                             working-tree changes, active view, pending merge conflicts
  commit <msg> [paths...]            record a commit (all changes, or only listed paths)
  diff [a] [b] [paths...]            semantic diff (--stat, --json, --web, --share)
  log [ref] [path] [-n N]            commit history (optionally filtered to a path)
  merge <ref>                       3-way merge; auto-commits clean, blocks on conflicts
  merge --resolve <paths...>        accept conflict files from disk (auto-commits last)
  merge --abort [-y]                discard pending merge and restore merge-touched paths
  ls [dir] [-R] [--ref R]            list directory entries with [local]/[remote]/[mixed] tags (-R recursive)
  tree [dir] [--depth N] [--ref R]   indented directory tree with [local] / [remote] tags
  cat <path> [--ref R] [--out F]     print a file from a snapshot or atomically write it with --out
  fetch [paths...] [--view V]        materialize files, or fetch history metadata/content with --ref/--depth
  evict <path>                       drop local copy from disk (keeps file in repo)
  rm <path>                          delete a [local] or [remote] file in the next commit
  restore <paths...> [--from <ref>]  discard local edits (back to HEAD) or copy files from <ref>
  reset <ref> [--soft] [-f] [-y]     move the current branch ref to <ref> (e.g. remote/main)
  tag [ls|create|rm]                 list, create, or delete tags (packed ref map, synced on push/pull/clone)

Identity, Security & Maintenance:
  identity [ls|set|unset]            view or update author name, email, and SSH signing key
  ignore [ls|set|unset|check]        view, update, or test .gitignore / .furlignore rules
  settings [--json]                  read-only dump of all effective repo & user settings
  key [gen|add|ls|rm]                manage age / SSH recipient keys for encrypted repos
  verify [ref]                       verify SSH commit signature against allowed_signers
  check [remote] [--deep] [--remote] verify reachability, signatures, and (--deep) chunk BLAKE3 hashes
  clean [remote] [--cache|--remote]  reclaim local cache or unreferenced objects older than 24h
  backfill [remote] [--all-snapshots] upgrade accelerator sidecars (dirs, locs, commit logs)
  compact [remote] [--all] [--remote] delta-pack cold history metadata packs (local by default)
  reindex [remote] [--dry-run]       rebuild the history index from pack footers (format migration)
  watch [remote] [--once] [--json]   poll watermarked push events from a remote
  update [--check] [--version TAG] [--force] [--json]  self-update the furl binary from GitHub Releases

Branches & Workspaces:
  branch                             list branches, active directories, and dirty state
  branch create <name> [--from R]    create a branch ref only (no worktree)
  branch new <name> [--from R]       create a branch + immutable worktree
  branch cd [name] [--new]           jump to a branch worktree (lazily checks out remote branches)
  branch switch <ref> [--drop] [-y]  switch the primary checkout; --drop removes target worktree
  branch drop <name> [--force]       remove a non-current worktree, keep branch ref
  branch delete <name> [--force]     delete branch ref + non-current worktree (never current/open)
  cd [name] [--new]                  shorthand for 'furl branch cd' (via 'furl shell-init')
  shell-init <zsh|bash|fish>         print shell wrapper enabling 'furl cd'

AI & Automation:
  mcp [--dir PATH]                   run a stdio Model Context Protocol (MCP) server for AI agents

Git Migration & Coexistence:
  import git <git-dir>               import full Git history (branches, tags, merges, --resolve-lfs, --incremental)
  export git <out-dir>               export furl history to a Git repo (--max-file-size, --bare)
  git hooks [status|install|rm]      manage Git coexistence hooks (.git/info/exclude, post-commit, pre-push)

Run "furl <command> --help" for command flags.
`)
}

func open() (*repo.Repo, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return repo.Open(wd)
}

// resolveRepoPath resolves a user-supplied path or glob relative to the
// current working directory into a checkout-relative slash path.
func resolveRepoPath(r *repo.Repo, arg string) (string, error) {
	arg = strings.Trim(arg, " \t\r\n\v\f")
	if arg == "" {
		return "", nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	// Resolve symlinks on both checkout dir and wd (macOS /var -> /private/var).
	checkoutAbs := r.Dir
	if resolved, e := filepath.EvalSymlinks(checkoutAbs); e == nil {
		checkoutAbs = resolved
	}
	wdAbs := wd
	if resolved, e := filepath.EvalSymlinks(wdAbs); e == nil {
		wdAbs = resolved
	}
	relWD, err := filepath.Rel(checkoutAbs, wdAbs)
	if err != nil || strings.HasPrefix(relWD, "..") {
		relWD = "."
	}
	relWD = filepath.ToSlash(relWD)

	if strings.ContainsAny(arg, "*?[") {
		clean := strings.TrimPrefix(filepath.ToSlash(arg), "./")
		if relWD != "." && !strings.HasPrefix(clean, "/") {
			return relWD + "/" + clean, nil
		}
		return strings.TrimPrefix(clean, "/"), nil
	}

	var target string
	if filepath.IsAbs(arg) {
		target = arg
	} else {
		target = filepath.Join(wdAbs, arg)
	}
	rel, err := filepath.Rel(checkoutAbs, target)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("path %q is outside repository root %s", arg, r.Dir)
	}
	if rel == "." {
		return "", nil
	}
	return strings.TrimSuffix(rel, "/"), nil
}

func resolveRepoPaths(r *repo.Repo, args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	var out []string
	for _, a := range args {
		rp, err := resolveRepoPath(r, a)
		if err != nil {
			return nil, err
		}
		if rp == "" {
			// "." at repo root means the entire repository (unfiltered).
			return nil, nil
		}
		out = append(out, rp)
	}
	return out, nil
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	// Suppress automatic usage dump during fs.Parse so invalid flags keep
	// stdout clean; parseArgs prints usage to stdout only on flag.ErrHelp.
	fs.Usage = func() {}
	return fs
}

// parseArgs accepts flags and positionals in any order. The stdlib flag
// package stops at the first non-flag argument, which would make
// `furl branch new exp-1 --view dev` silently drop the view.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			if isErrHelp(err) {
				printFlagSetUsage(os.Stdout, fs.Name(), fs)
				return nil, flag.ErrHelp
			}
			return nil, err
		}
		remaining := fs.Args()
		if len(remaining) == 0 {
			return pos, nil
		}
		pos = append(pos, remaining[0])
		rest = remaining[1:]
	}
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		part = strings.Trim(part, " \t\r\n\v\f")
		if part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}

func specFromFlags(views, only []string, allPaths bool) view.ViewSpec {
	if allPaths {
		return view.FullSpec()
	}
	if len(views) == 0 && len(only) == 0 {
		return view.ViewSpec{}
	}
	return view.ViewSpec{Views: views, Include: only}
}

func validatePathSelectorFlags(cmd string, allPaths bool, views, only, paths []string) error {
	if allPaths && (len(views) > 0 || len(only) > 0 || len(paths) > 0) {
		return fmt.Errorf("%s: --all-paths cannot be combined with --view or path selectors", cmd)
	}
	return nil
}

// resolveFetchPaths resolves positional path/dir/glob arguments. A path that
// resolves to the repository root (for example "." at the root) selects all
// paths, matching other commands' path semantics.
func resolveFetchPaths(r *repo.Repo, args []string) (paths []string, all bool, err error) {
	for _, arg := range args {
		rp, rerr := resolveRepoPath(r, arg)
		if rerr != nil {
			return nil, false, rerr
		}
		if rp == "" {
			return nil, true, nil
		}
		paths = append(paths, rp)
	}
	return paths, false, nil
}

func looksLikeRemoteURI(arg string) bool {
	return strings.Contains(strings.TrimSpace(arg), "://")
}

func cmdInit(args []string) error {
	fs := newFlagSet("init")
	endpoint := fs.String("endpoint", "", "endpoint override (S3-compatible, or a GCS emulator)")
	pathStyle := fs.Bool("path-style", false, "use path-style S3 addressing")
	var encrypt, sign bool
	boolFlag(fs, &encrypt, "e", "encrypt", false, "enable at-rest envelope encryption (age / SSH keys)")
	noGitignore := fs.Bool("no-gitignore", false, "do not honor .gitignore files alongside .furlignore")
	alongsideGit := fs.Bool("alongside-git", false, "add .furl/ to enclosing .git/info/exclude for Git coexistence")
	boolFlag(fs, &sign, "S", "sign", false, "require SSH-signed commits in this repository")
	asJSON := fs.Bool("json", false, "emit JSON")
	var recipients stringList
	fs.Var(&recipients, "recipient", "age1... or ssh-ed25519/ssh-rsa public key or .pub file (repeatable)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	dir := "."
	remote := ""
	switch len(pos) {
	case 0:
	case 1:
		if looksLikeRemoteURI(pos[0]) {
			remote = pos[0]
		} else {
			dir = pos[0]
		}
	case 2:
		if !looksLikeRemoteURI(pos[0]) {
			return fmt.Errorf("init: first positional argument must be a remote URI when a directory is also given (use file:// for a local folder; got %q)", pos[0])
		}
		remote, dir = pos[0], pos[1]
	default:
		return fmt.Errorf("init accepts at most two positional arguments: [remote-uri] [dir] (got %d)", len(pos))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	prev, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	defer func() { _ = os.Chdir(prev) }()

	r, err := repo.InitWithOptionsContext(commandContext(), ".", repo.InitOptions{
		RemoteURI:   remote,
		Endpoint:    *endpoint,
		PathStyle:   *pathStyle,
		Encrypt:     encrypt || len(recipients) > 0,
		Recipients:  recipients,
		NoGitignore: *noGitignore,
		Sign:        sign,
	})
	if err != nil {
		return err
	}
	defer r.Close()
	abs, _ := filepath.Abs(".")
	gitExcludeAdded := false
	if *alongsideGit {
		added, err := gitbridge.EnsureGitExclude(r.RepoRoot)
		if err != nil {
			return err
		}
		gitExcludeAdded = added
	}
	if *asJSON {
		return emitJSON(map[string]any{
			"path":              abs,
			"remote":            remote,
			"branch":            r.Info.Branch,
			"encrypted":         r.Cipher != nil,
			"signing_required":  r.Cfg.RequireSigned,
			"git_exclude_added": gitExcludeAdded,
		})
	}
	fmt.Printf("initialized furl repository at %s\n", abs)
	if r.Cipher != nil {
		fmt.Println("encryption: enabled (xchacha20poly1305 + age)")
	}
	if r.Cfg.RequireSigned {
		fmt.Println("signing: required (sshsig)")
	}
	if remote != "" {
		fmt.Printf("remote: %s\n", remote)
	}
	if gitExcludeAdded {
		fmt.Println("git coexistence: added .furl/ to .git/info/exclude")
	}
	return nil
}

func cmdClone(args []string) error {
	fs := newFlagSet("clone")
	var branch string
	stringFlag(fs, &branch, "b", "branch", "", "branch to check out (default: main, or the only remote branch)")
	var views, only stringList
	fs.Var(&views, "view", "named view to materialize (repeatable)")
	fs.Var(&only, "only", "path globs to materialize (comma separated, repeatable)")
	allPaths := fs.Bool("all-paths", false, "materialize every path, ignoring default.view")
	hiddenBoolFlag(fs, allPaths, "full", "deprecated alias for --all-paths")
	depth := fs.Int("depth", 1, "history depth in snapshots to fetch after checkout (tip=1; 0 = all reachable)")
	allRefs := fs.Bool("all-refs", false, "fetch history for all branches and tags")
	metadataOnly := fs.Bool("metadata-only", false, "fetch history metadata without file content")
	endpoint := fs.String("endpoint", "", "endpoint override (S3-compatible, or a GCS emulator)")
	pathStyle := fs.Bool("path-style", false, "use path-style S3 addressing")
	noProbe := fs.Bool("no-probe", false, "skip the conditional-write probe")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("clone needs a remote URI")
	}
	if len(pos) > 2 {
		return fmt.Errorf("clone accepts at most <remote> [dir] (got extra argument %q)", pos[2])
	}
	if err := validatePathSelectorFlags("clone", *allPaths, views, only, nil); err != nil {
		return err
	}
	if *depth < 0 {
		return fmt.Errorf("clone: --depth must be >= 0")
	}
	depthSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "depth" {
			depthSet = true
		}
	})
	if *metadataOnly && !depthSet && !*allRefs {
		return fmt.Errorf("clone: --metadata-only requires --depth or --all-refs")
	}
	var historyOpts *repo.FetchHistoryOptions
	if depthSet || *allRefs || *metadataOnly {
		historyOpts = &repo.FetchHistoryOptions{
			Depth:        *depth,
			AllRefs:      *allRefs,
			MetadataOnly: *metadataOnly,
			AllPaths:     *allPaths,
		}
	}
	remote := pos[0]
	var dir string
	if len(pos) > 1 {
		dir = pos[1]
	} else {
		dir, err = defaultCloneDir(remote)
		if err != nil {
			return err
		}
	}
	ctx, doneProgress := withTTYProgress(commandContext())
	defer doneProgress()
	r, history, err := repo.CloneWithOptions(ctx, remote, dir, repo.CloneOptions{
		Branch:            branch,
		View:              specFromFlags(views, only, *allPaths),
		Endpoint:          *endpoint,
		PathStyle:         *pathStyle,
		VerifyConditional: !*noProbe,
		History:           historyOpts,
	})
	doneProgress()
	if err != nil {
		return err
	}
	defer r.Close()
	abs, _ := filepath.Abs(dir)
	if *asJSON {
		out := map[string]any{
			"remote": remote,
			"path":   abs,
			"branch": r.Info.Branch,
			"view":   r.Info.View.Describe(),
			"head":   r.Info.Head,
		}
		if history != nil {
			out["history"] = history
		}
		return emitJSON(out)
	}
	fmt.Printf("cloned %s into %s (branch %s, view %s)\n", remote, abs, r.Info.Branch, r.Info.View.Describe())
	if history != nil {
		if history.MetadataOnly {
			fmt.Printf("fetched history metadata: %d ref(s), %d snapshot(s), %d manifest(s)\n", history.Refs, history.Snapshots, history.Manifests)
		} else {
			fmt.Printf("fetched history: %d ref(s), %d snapshot(s), %d manifest(s), %d content chunk(s)\n", history.Refs, history.Snapshots, history.Manifests, history.Chunks)
		}
	}
	return nil
}

// defaultCloneDir derives the target subdirectory name from a remote URI or
// local path (matching `git clone` behavior): e.g.
//
//	https://hub.furl.sh/taylor/ml-workbench -> "ml-workbench"
//	r2://my-bucket/projects/ml-workbench/   -> "ml-workbench"
//	r2://my-bucket                          -> "my-bucket"
//	file:///tmp/remotes/demo                -> "demo"
func defaultCloneDir(remote string) (string, error) {
	trimmed := strings.TrimSpace(remote)
	if trimmed == "" {
		return "", fmt.Errorf("clone needs a remote URI")
	}
	var base string
	switch {
	case store.IsHubURI(trimmed):
		if ref, err := store.ParseHubURI(trimmed); err == nil && ref.Repo != "" {
			base = ref.Repo
		}
	case strings.Contains(trimmed, "://"):
		if u, err := url.Parse(trimmed); err == nil {
			p := strings.Trim(u.Path, "/")
			if p != "" {
				base = path.Base(p)
			} else if u.Host != "" {
				base = u.Host
			}
		}
	default:
		clean := strings.TrimRight(trimmed, "/\\")
		if clean != "" {
			base = filepath.Base(clean)
		}
	}
	base = strings.TrimSuffix(strings.TrimSpace(base), ".furl")
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
		return "", fmt.Errorf("clone could not infer target directory from %q; pass an explicit directory (e.g. `furl clone %s ./repo`)", remote, remote)
	}
	return base, nil
}

func cmdStatus(args []string) error {
	fs := newFlagSet("status")
	asJSON := fs.Bool("json", false, "emit JSON")
	var porcelain bool
	boolFlag(fs, &porcelain, "s", "short", false, "machine-readable one-line status (<code> <path>)")
	fs.BoolVar(&porcelain, "porcelain", false, "alias for --short")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if *asJSON && porcelain {
		return fmt.Errorf("status: --json cannot be combined with --short/--porcelain")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	paths, err := resolveRepoPaths(r, pos)
	if err != nil {
		return err
	}
	res, err := r.StatusPaths(commandContext(), paths)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	if porcelain {
		conflicts := map[string]struct{}{}
		if res.Merge != nil {
			for _, c := range res.Merge.Conflicts {
				if !c.Resolved {
					conflicts[c.Path] = struct{}{}
				}
			}
		}
		type porcelainLine struct {
			code string
			path string
		}
		lines := make([]porcelainLine, 0, len(res.Changes)+len(conflicts))
		for _, c := range res.Changes {
			code := porcelainStatus(c.Status)
			if _, ok := conflicts[c.Path]; ok {
				code = "U"
				delete(conflicts, c.Path)
			}
			lines = append(lines, porcelainLine{code: code, path: c.Path})
		}
		for p := range conflicts {
			lines = append(lines, porcelainLine{code: "U", path: p})
		}
		sort.Slice(lines, func(i, j int) bool { return lines[i].path < lines[j].path })
		for _, line := range lines {
			fmt.Printf("%s %s\n", line.code, line.path)
		}
		return nil
	}
	pal := stdoutPalette()
	header := fmt.Sprintf("on %s", pal.bold(res.Branch))
	if res.Detached {
		header = fmt.Sprintf("detached at %s", pal.yellow(short(res.Head)))
	}
	if res.View != "" && res.View != "full" {
		header += pal.dim(fmt.Sprintf(" (view: %s)", res.View))
	}
	if len(res.Changes) == 0 && len(res.Merging) == 0 && res.Merge == nil {
		fmt.Printf("%s; %s\n", header, pal.green("clean"))
		return nil
	}
	fmt.Println(header)
	if res.Merge != nil {
		remaining := res.Merge.Remaining
		word := "conflicts"
		if remaining == 1 {
			word = "conflict"
		}
		if remaining == 0 {
			fmt.Printf("%s %s (all conflicts resolved; run `furl merge --resolve .` to commit or `furl merge --abort`)\n", pal.cyan("merging"), res.Merge.Ref)
		} else {
			fmt.Printf("%s %s (%d %s remaining)\n", pal.cyan("merging"), res.Merge.Ref, remaining, word)
		}
		for _, c := range res.Merge.Conflicts {
			state := "untouched (unresolved)"
			if c.Resolved {
				state = "resolved"
			} else if c.Edited {
				state = "edited (unresolved)"
			}
			label := pal.red(fmt.Sprintf("%-9s", "conflict"))
			fmt.Printf("  %s %s  %s\n", label, c.Path, pal.dim(state))
			if c.BaseFile != "" {
				fmt.Printf("            %s %s\n", pal.dim("base:  "), displayMergeArtifactPath(r.Dir, c.BaseFile))
			}
			if c.TheirsFile != "" {
				fmt.Printf("            %s %s\n", pal.dim("theirs:"), displayMergeArtifactPath(r.Dir, c.TheirsFile))
			}
		}
	} else if len(res.Merging) > 0 {
		var parts []string
		for _, m := range res.Merging {
			parts = append(parts, fmt.Sprintf("%s (%s)", m.Ref, short(m.Snapshot)))
		}
		fmt.Printf("%s %s\n", pal.cyan("merging:"), strings.Join(parts, ", "))
	}
	for _, c := range res.Changes {
		label := fmt.Sprintf("%-9s", c.Status)
		switch c.Status {
		case repo.StatusAdded:
			label = pal.green(label)
		case repo.StatusModified:
			label = pal.yellow(label)
		case repo.StatusDeleted, repo.StatusCollision:
			label = pal.red(label)
		}
		fmt.Printf("  %s %s\n", label, c.Path)
	}
	return nil
}

func porcelainStatus(status string) string {
	switch status {
	case repo.StatusAdded:
		return "A"
	case repo.StatusModified:
		return "M"
	case repo.StatusDeleted:
		return "D"
	case repo.StatusCollision:
		return "C"
	default:
		return "?"
	}
}

func displayMergeArtifactPath(checkoutDir, abs string) string {
	if rel, err := filepath.Rel(checkoutDir, abs); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return abs
}

func cmdCommit(args []string) error {
	fs := newFlagSet("commit")
	var message string
	stringFlag(fs, &message, "m", "message", "", "commit message (optional alias for first positional arg)")
	var meta stringList
	varFlag(fs, &meta, "k", "meta", "metadata key=value (repeatable)")
	overwrite := fs.Bool("overwrite-unmaterialized", false, "allow writing paths that exist remotely outside the view")
	var signFlag bool
	boolFlag(fs, &signFlag, "S", "sign", false, "sign this commit with your SSH key")
	noSign := fs.Bool("no-sign", false, "do not sign this commit (overrides commit.sign config)")
	signingKey := fs.String("signing-key", "", "SSH signing key path or public key override")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	msg := message
	var rawPaths []string
	if msg != "" {
		rawPaths = pos
	} else if len(pos) > 0 {
		msg = pos[0]
		rawPaths = pos[1:]
	}
	if strings.Trim(msg, " \t\r\n\v\f") == "" {
		return fmt.Errorf("commit requires a message: furl commit \"<message>\" [paths...]")
	}
	metaMap := map[string]string{}
	for _, kv := range meta {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("invalid metadata %q (want key=value)", kv)
		}
		metaMap[k] = v
	}

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	paths, err := resolveRepoPaths(r, rawPaths)
	if err != nil {
		return err
	}

	var signOpt *bool
	if signFlag {
		t := true
		signOpt = &t
	} else if *noSign {
		f := false
		signOpt = &f
	}

	hash, err := r.CommitWithOptions(commandContext(), repo.CommitOptions{
		Message:                 msg,
		Meta:                    metaMap,
		OverwriteUnmaterialized: *overwrite,
		Paths:                   paths,
		Sign:                    signOpt,
		SigningKey:              *signingKey,
	})
	if err != nil {
		if err == repo.ErrNothingToDo {
			if *asJSON {
				_ = emitJSON(map[string]any{
					"branch":            r.Info.Branch,
					"nothing_to_commit": true,
				})
			}
			return fmt.Errorf("nothing to commit")
		}
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{
			"branch": r.Info.Branch,
			"commit": hash,
		})
	}
	label := r.Info.Branch
	if label == "" {
		label = "detached"
	}
	fmt.Printf("[%s] %s\n", label, short(hash))
	return nil
}

func cmdLog(args []string) error {
	// Split optional `--` path separator before parsing flags/refs so
	// `furl log -- <path>` works even when the path names a deleted file or
	// shares a name with a branch.
	var flagArgs, explicitPaths []string
	for i, a := range args {
		if a == "--" {
			flagArgs = args[:i]
			explicitPaths = args[i+1:]
			break
		}
	}
	if explicitPaths == nil {
		flagArgs = args
	}

	fs := newFlagSet("log")
	var limit int
	intFlag(fs, &limit, "n", "limit", 20, "number of entries")
	showSig := fs.Bool("show-signature", false, "verify and display SSH commit signatures")
	showMeta := fs.Bool("meta", true, "show commit metadata")
	pathFlag := fs.String("path", "", "only show commits touching this path")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, flagArgs)
	if err != nil {
		return err
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	ctx := commandContext()

	var ref, pathFilter string
	pathResolved := false
	if len(explicitPaths) > 0 {
		if *pathFlag != "" {
			return fmt.Errorf("log cannot combine --path with -- <path>")
		}
		if len(explicitPaths) > 1 {
			return fmt.Errorf("log accepts only one path after -- (got %d: %q)", len(explicitPaths), explicitPaths)
		}
		if len(pos) > 1 {
			return fmt.Errorf("log accepts at most one ref before -- when a path follows (got %q)", pos[1])
		}
		if len(pos) == 1 {
			ref = pos[0]
		}
		// An explicit `-- <path>` is always a path: never probe refs or HEAD
		// membership, so deleted paths and names colliding with branches work.
		pathFilter = explicitPaths[0]
	} else {
		switch len(pos) {
		case 0:
			pathFilter = *pathFlag
		case 1:
			if *pathFlag != "" {
				ref = pos[0]
				pathFilter = *pathFlag
			} else if pos[0] == "." || pos[0] == "./" {
				p, perr := resolveRepoPath(r, pos[0])
				if perr != nil {
					return perr
				}
				pathFilter = p
				pathResolved = true
			} else if _, rerr := r.ResolveRef(ctx, pos[0]); rerr == nil {
				ref = pos[0]
			} else if p, perr := resolveRepoPath(r, pos[0]); perr == nil && p != "" && repoPathExistsInHead(r, p) {
				pathFilter = p
				pathResolved = true
			} else {
				return rerr
			}
		case 2:
			if *pathFlag != "" {
				return fmt.Errorf("log accepts at most one positional argument when --path is set (got %q)", pos[1])
			}
			ref = pos[0]
			pathFilter = pos[1]
		default:
			return fmt.Errorf("log accepts at most two positional arguments ([ref] [path]); got %q", pos[2])
		}
	}
	if pathFilter != "" && !pathResolved {
		rel, err := resolveRepoPath(r, pathFilter)
		if err != nil {
			return err
		}
		pathFilter = rel
	}

	entries, err := r.LogWithFilter(ctx, repo.LogOptions{Limit: limit, Verify: *showSig, Ref: ref, Path: pathFilter})
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(entries)
	}
	pal := stdoutPalette()
	for _, e := range entries {
		badge := ""
		if *showSig && e.Verify != nil {
			switch {
			case !e.Verify.Signed:
				badge = " " + pal.dim("[unsigned]")
			case e.Verify.Valid && e.Verify.Trusted:
				badge = " " + pal.green("[✓ signed]")
			case e.Verify.Valid:
				badge = " " + pal.yellow("[~ signed, untrusted]")
			default:
				badge = " " + pal.red("[✗ INVALID SIG]")
			}
		} else if e.Signed {
			badge = " " + pal.green("[signed]")
		}
		fmt.Printf("%s  %s  %s%s\n", pal.yellow(short(e.Hash)), pal.dim(e.CreatedAt.Format("2006-01-02 15:04")), e.Message, badge)
		if e.Author != "" {
			fmt.Printf("           %s\n", pal.dim("author: "+e.Author))
		}
		if *showSig && e.Verify != nil && e.Verify.Signed {
			fmt.Printf("           %s\n", pal.dim(fmt.Sprintf("sig: %s (%s)", e.Verify.Reason, e.Verify.KeyFingerprint)))
		}
		if *showMeta && len(e.Meta) > 0 {
			keys := make([]string, 0, len(e.Meta))
			for k := range e.Meta {
				keys = append(keys, k)
			}
			sortStrings(keys)
			var parts []string
			for _, k := range keys {
				parts = append(parts, k+"="+e.Meta[k])
			}
			fmt.Printf("           %s\n", strings.Join(parts, " "))
		}
	}
	return nil
}

func repoPathExistsInHead(r *repo.Repo, p string) bool {
	entries, err := r.Tree(commandContext(), "HEAD", p)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Path == p || strings.HasPrefix(e.Path, p+"/") {
			return true
		}
	}
	return false
}

func cmdBranch(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdBranch([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "branch")
		return nil
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest := args[0], normalizeSubcommandHelp(args[1:])
		switch sub {
		case "ls", "list":
			return cmdBranchList(rest)
		case "create":
			return cmdBranchCreate(rest)
		case "new":
			return cmdBranchNew(rest)
		case "cd":
			return cmdCD(rest)
		case "switch":
			return cmdBranchSwitch(rest)
		case "drop":
			return cmdBranchDrop(rest)
		case "delete":
			return cmdBranchDelete(rest)
		case "rm":
			return cmdBranchRM(rest)
		default:
			printCommandHelpTo(os.Stderr, "branch")
			return fmt.Errorf("unknown branch subcommand %q", sub)
		}
	}
	return cmdBranchList(args)
}

func cmdBranchList(args []string) error {
	fs := newFlagSet("branch")
	asJSON := fs.Bool("json", false, "emit JSON")
	noDirty := fs.Bool("no-dirty", false, "skip scanning checkouts for dirty state (faster)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("branch list takes no positional arguments (got %q)", pos[0])
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	branches, err := r.BranchesWithOptions(commandContext(), repo.BranchListOptions{SkipDirty: *noDirty})
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(branches)
	}
	for _, b := range branches {
		marker := " "
		if b.Current {
			marker = "*"
		}
		state := ""
		if b.Dirty {
			state = " (dirty)"
		}
		fmt.Printf("%s %-24s %s%s\n", marker, b.Name, short(b.Snapshot), state)
		for _, d := range b.Dirs {
			fmt.Printf("      %s\n", d)
		}
	}
	return nil
}

func cmdBranchCreate(args []string) error {
	fs := newFlagSet("branch create")
	from := fs.String("from", "", "optional source ref (default HEAD)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("branch create needs exactly one branch name")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if err := r.CreateBranch(commandContext(), pos[0], *from); err != nil {
		return err
	}
	if *asJSON {
		source := *from
		if source == "" {
			source = "HEAD"
		}
		snapshot, err := r.ResolveRef(commandContext(), source)
		if err != nil {
			return err
		}
		return emitJSON(map[string]any{"branch": pos[0], "from": source, "snapshot": snapshot})
	}
	fmt.Printf("created branch %s\n", pos[0])
	return nil
}

func cmdBranchNew(args []string) error {
	fs := newFlagSet("branch new")
	from := fs.String("from", "", "optional source ref (default HEAD)")
	var views, only stringList
	fs.Var(&views, "view", "named view to materialize (repeatable)")
	fs.Var(&only, "only", "path globs to materialize (comma separated, repeatable)")
	allPaths := fs.Bool("all-paths", false, "materialize every path, ignoring default.view")
	hiddenBoolFlag(fs, allPaths, "full", "deprecated alias for --all-paths")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("branch new needs exactly one branch name")
	}
	if err := validatePathSelectorFlags("branch new", *allPaths, views, only, nil); err != nil {
		return err
	}
	name := pos[0]

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	path, err := r.NewWorktree(commandContext(), name, *from, specFromFlags(views, only, *allPaths))
	if err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"branch": name, "path": path})
	}
	fmt.Println(path)
	return nil
}

func cmdBranchSwitch(args []string) error {
	fs := newFlagSet("branch switch")
	var views, only stringList
	fs.Var(&views, "view", "named view to materialize (repeatable)")
	fs.Var(&only, "only", "path globs to materialize (comma separated, repeatable)")
	allPaths := fs.Bool("all-paths", false, "materialize every path")
	hiddenBoolFlag(fs, allPaths, "full", "deprecated alias for --all-paths")
	drop := fs.Bool("drop", false, "remove a clean worktree currently owning the target branch before switching")
	force := fs.Bool("force", false, "with --drop, discard uncommitted changes in that target worktree")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt (with --drop --force)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("branch switch needs exactly one ref")
	}
	if *force && !*drop {
		return fmt.Errorf("branch switch: --force requires --drop")
	}
	if err := validatePathSelectorFlags("branch switch", *allPaths, views, only, nil); err != nil {
		return err
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if *drop && *force {
		if err := confirmAction(yes, fmt.Sprintf("Discard uncommitted changes and remove the worktree for %q before switching?", pos[0])); err != nil {
			return err
		}
	}
	if err := r.SwitchWithOptions(commandContext(), pos[0], specFromFlags(views, only, *allPaths), repo.SwitchOptions{Drop: *drop, Force: *force}); err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{
			"branch":   r.Info.Branch,
			"detached": r.Info.Branch == "",
			"head":     r.Info.Head,
		})
	}
	if r.Info.Branch == "" {
		fmt.Printf("detached at %s\n", short(r.Info.Head))
		return nil
	}
	fmt.Printf("switched to %s\n", pos[0])
	return nil
}

func cmdBranchDrop(args []string) error {
	fs := newFlagSet("branch drop")
	var force, yes bool
	boolFlag(fs, &force, "f", "force", false, "discard uncommitted changes in the worktree")
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt (with --force)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("branch drop needs exactly one branch name")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if force {
		if err := confirmAction(yes, fmt.Sprintf("Discard uncommitted changes and remove worktree %q?", pos[0])); err != nil {
			return err
		}
	}
	removed, err := r.DropWorktree(commandContext(), pos[0], force)
	if err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"branch": pos[0], "removed": removed})
	}
	fmt.Printf("dropped %s\n", removed)
	return nil
}

func cmdBranchDelete(args []string) error {
	fs := newFlagSet("branch delete")
	var force, yes bool
	boolFlag(fs, &force, "f", "force", false, "discard uncommitted changes in any removed worktree")
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("branch delete needs exactly one branch name")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	action := fmt.Sprintf("Permanently delete branch %q (and any non-current worktree)?", pos[0])
	if force {
		action = fmt.Sprintf("Discard uncommitted changes and permanently delete branch %q (and any non-current worktree)?", pos[0])
	}
	if err := confirmAction(yes, action); err != nil {
		return err
	}
	removed, err := r.DeleteBranch(commandContext(), pos[0], force)
	if err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"branch": pos[0], "removed": removed})
	}
	if removed == "branch "+pos[0] {
		fmt.Printf("deleted branch %s\n", pos[0])
	} else {
		fmt.Printf("deleted branch %s (removed worktree %s)\n", pos[0], removed)
	}
	return nil
}

func cmdBranchRM(args []string) error {
	fs := newFlagSet("branch rm")
	var deleteBranch, force, yes bool
	boolFlag(fs, &deleteBranch, "D", "delete-branch", false, "also delete the local branch ref (alias for `branch delete`)")
	boolFlag(fs, &force, "f", "force", false, "discard uncommitted changes in the removed worktree")
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt (required non-interactively with -D or -f)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("branch rm needs exactly one branch name")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if deleteBranch || force {
		action := fmt.Sprintf("Discard uncommitted changes and remove checkout %q?", pos[0])
		if deleteBranch && force {
			action = fmt.Sprintf("Discard uncommitted changes and permanently delete branch %q?", pos[0])
		} else if deleteBranch {
			action = fmt.Sprintf("Permanently delete branch %q and its checkout?", pos[0])
		}
		if err := confirmAction(yes, action); err != nil {
			return err
		}
	}
	removed, err := r.Drop(commandContext(), pos[0], deleteBranch, force)
	if err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"branch": pos[0], "removed": removed, "delete_branch": deleteBranch})
	}
	fmt.Printf("removed %s\n", removed)
	return nil
}

func cmdCD(args []string) error {
	fs := newFlagSet("cd")
	var createNew bool
	boolFlag(fs, &createNew, "n", "new", false, "create a new branch from HEAD and jump into it")
	var views, only stringList
	fs.Var(&views, "view", "named view when checking out a branch for the first time")
	fs.Var(&only, "only", "path globs when checking out a branch for the first time")
	allPaths := fs.Bool("all-paths", false, "materialize every path when checking out a new branch")
	hiddenBoolFlag(fs, allPaths, "full", "deprecated alias for --all-paths")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if err := validatePathSelectorFlags("cd", *allPaths, views, only, nil); err != nil {
		return err
	}
	branch := ""
	if len(pos) > 0 {
		branch = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	spec := specFromFlags(views, only, *allPaths)
	var dir string
	if createNew {
		if branch == "" {
			return fmt.Errorf("cd --new needs a new branch name")
		}
		dir, err = r.NewWorktree(commandContext(), branch, "", spec)
	} else {
		dir, err = r.EnsureCheckout(commandContext(), branch, spec)
	}
	if err != nil {
		return err
	}
	fmt.Println(dir)
	if os.Getenv("FURL_SHELL_WRAPPER") == "" && isTerminal(os.Stdout) {
		fmt.Fprintln(os.Stderr, formatCDNoWrapperHint(dir, os.Getenv("SHELL"), stderrPalette()))
	}
	return nil
}

func formatCDNoWrapperHint(dir, shellPath string, p cliPalette) string {
	shell := filepath.Base(strings.TrimSpace(shellPath))
	initCmd := `eval "$(furl shell-init zsh)"`
	rcFile := "~/.zshrc"
	switch shell {
	case "bash":
		initCmd = `eval "$(furl shell-init bash)"`
		rcFile = "~/.bashrc"
	case "fish":
		initCmd = `furl shell-init fish | source`
		rcFile = "~/.config/fish/config.fish"
	}
	return fmt.Sprintf(
		"%s your shell did not change directory (shell-init is not active)\n  %s %s\n  %s %s",
		p.boldYellow("note:"),
		p.dim("run:"), p.cyan("cd "+dir),
		p.dim("or enable `furl cd` in "+rcFile+":"), p.boldCyan(initCmd),
	)
}

func cmdShellInit(args []string) error {
	fs := newFlagSet("shell-init")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("shell-init requires a shell name: zsh, bash, or fish")
	}
	switch pos[0] {
	case "zsh", "bash":
		fmt.Print(`furl() {
  if [ "$1" = "cd" ]; then
    shift
    if [ "$#" -eq 1 ] && [ "$1" = "help" ]; then
      command furl cd "$@"
      return $?
    fi
    local _arg
    for _arg in "$@"; do
      case "$_arg" in -h|--help) command furl cd "$@"; return $? ;; esac
    done
    local target
    target="$(FURL_SHELL_WRAPPER=1 command furl cd "$@")" || return $?
    [ -n "$target" ] && builtin cd "$target"
  elif [ "$1" = "branch" ] && [ "$2" = "cd" ]; then
    shift 2
    if [ "$#" -eq 1 ] && [ "$1" = "help" ]; then
      command furl branch cd "$@"
      return $?
    fi
    local _arg
    for _arg in "$@"; do
      case "$_arg" in -h|--help) command furl branch cd "$@"; return $? ;; esac
    done
    local target
    target="$(FURL_SHELL_WRAPPER=1 command furl branch cd "$@")" || return $?
    [ -n "$target" ] && builtin cd "$target"
  else
    command furl "$@"
  fi
}
`)
		return nil
	case "fish":
		fmt.Print(`function furl --wraps furl
  if test (count $argv) -ge 1; and test "$argv[1]" = "cd"
    if test (count $argv) -eq 2; and test "$argv[2]" = "help"
      command furl $argv
      return $status
    end
    for _arg in $argv[2..]
      if contains -- "$_arg" -h --help
        command furl $argv
        return $status
      end
    end
    set -l target (begin; set -lx FURL_SHELL_WRAPPER 1; command furl cd $argv[2..]; end); or return $status
    if test -n "$target"
      builtin cd "$target"
    end
  else if test (count $argv) -ge 2; and test "$argv[1]" = "branch"; and test "$argv[2]" = "cd"
    if test (count $argv) -eq 3; and test "$argv[3]" = "help"
      command furl $argv
      return $status
    end
    for _arg in $argv[3..]
      if contains -- "$_arg" -h --help
        command furl $argv
        return $status
      end
    end
    set -l target (begin; set -lx FURL_SHELL_WRAPPER 1; command furl branch cd $argv[3..]; end); or return $status
    if test -n "$target"
      builtin cd "$target"
    end
  else
    command furl $argv
  end
end
`)
		return nil
	default:
		return fmt.Errorf("unsupported shell %q (supported: zsh, bash, fish)", pos[0])
	}
}

func cmdMerge(args []string) error {
	fs := newFlagSet("merge")
	var message string
	stringFlag(fs, &message, "m", "message", "", "merge commit message (default \"Merge <ref>\")")
	dryRun := fs.Bool("dry-run", false, "report only without writing files, persisting state, or committing")
	var resolve bool
	boolFlag(fs, &resolve, "r", "resolve", false, "accept current working-tree contents for conflict paths/globs")
	abort := fs.Bool("abort", false, "discard a pending merge and restore merge-touched paths to HEAD")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt (with --abort)")
	toBranch := fs.String("to", "", "run merge/resolve/abort inside another branch checkout")
	asJSON := fs.Bool("json", false, "emit structured JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if *abort && resolve {
		return fmt.Errorf("merge: --abort and --resolve cannot be combined")
	}
	if *dryRun && (resolve || *abort) {
		return fmt.Errorf("merge: --dry-run cannot be combined with --resolve or --abort")
	}
	if *abort && len(pos) > 0 {
		return fmt.Errorf("merge: --abort takes no positional arguments")
	}

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	ctx := commandContext()
	targetRepo := r
	if *toBranch != "" {
		dir, err := r.EnsureCheckout(ctx, *toBranch, view.ViewSpec{})
		if err != nil {
			return err
		}
		opened, err := repo.Open(dir)
		if err != nil {
			return err
		}
		defer opened.Close()
		targetRepo = opened
	}
	printJSON := func(v any) error {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}

	if *abort {
		if targetRepo.Info.PendingMerge != nil || len(targetRepo.Info.Merging) > 0 {
			if err := confirmAction(yes, "Abort pending merge and discard conflict-resolution work?"); err != nil {
				return err
			}
		}
		rep, err := targetRepo.AbortMerge(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(rep)
		}
		if rep.Legacy {
			fmt.Printf("discarded legacy pending merge link(s)%s\n", legacyRefSuffix(rep.Ref))
			return nil
		}
		fmt.Printf("aborted merge of %s (restored %d path(s), removed %d path(s))\n", rep.Ref, len(rep.Restored), len(rep.Removed))
		return nil
	}

	if resolve {
		if len(pos) == 0 {
			return fmt.Errorf("merge --resolve requires at least one path/glob (pass . to accept all remaining conflicts)")
		}
		var patterns []string
		if *toBranch != "" {
			patterns, err = resolveMergePatternsAtRoot(pos)
		} else {
			patterns, err = resolveRepoPaths(targetRepo, pos)
		}
		if err != nil {
			return err
		}
		rep, err := targetRepo.ResolveMerge(ctx, patterns)
		if err != nil {
			return err
		}
		if *asJSON {
			if err := printJSON(rep); err != nil {
				return err
			}
			if len(rep.Remaining) > 0 {
				return fmt.Errorf("merge of %s has %d unresolved conflict(s) remaining: %s", rep.Ref, len(rep.Remaining), strings.Join(rep.Remaining, ", "))
			}
			return nil
		}
		for _, p := range rep.Resolved {
			fmt.Printf("resolved %s\n", p)
		}
		if len(rep.Remaining) > 0 {
			fmt.Printf("remaining conflicts (%d):\n", len(rep.Remaining))
			for _, p := range rep.Remaining {
				fmt.Printf("  conflict  %s\n", p)
			}
			return fmt.Errorf("merge of %s has %d unresolved conflict(s) remaining", rep.Ref, len(rep.Remaining))
		}
		fmt.Printf("committed merge of %s: %s (%s)\n", rep.Ref, short(rep.Commit), rep.Message)
		return nil
	}

	if len(pos) == 0 {
		if pm := targetRepo.Info.PendingMerge; pm != nil {
			n := len(pm.UnresolvedPaths())
			return fmt.Errorf("merge of %s is in progress (%d unresolved conflict(s)); resolve with `furl merge --resolve <paths...>` or run `furl merge --abort`", pm.Ref, n)
		}
		return fmt.Errorf("merge needs a ref (e.g. `furl merge main`)")
	}
	if len(pos) > 1 {
		return fmt.Errorf("merge accepts exactly one ref; use `furl merge --resolve <paths...>` to accept conflict paths")
	}
	report, err := targetRepo.Merge(ctx, repo.MergeOptions{
		Ref:     pos[0],
		Message: message,
		DryRun:  *dryRun,
	})
	if err != nil {
		return err
	}

	branchLabel := targetRepo.Info.Branch
	if branchLabel == "" {
		branchLabel = "detached"
	}
	if *asJSON {
		if err := printJSON(report); err != nil {
			return err
		}
		if report.Pending {
			return fmt.Errorf("merge of %s has %d unresolved conflict(s)", report.Ref, len(report.Conflicts))
		}
		return nil
	}

	fmt.Printf("merge %s (%s) into %s (%s)\n", report.Ref, short(report.Theirs), branchLabel, short(report.Ours))
	if report.Base != "" {
		fmt.Printf("base: %s\n", short(report.Base))
	}
	if len(report.Incoming) == 0 && len(report.Conflicts) == 0 && !report.Committed {
		fmt.Println("already incorporated; nothing incoming")
		return nil
	}
	if len(report.Incoming) > 0 {
		fmt.Printf("incoming (%d):\n", len(report.Incoming))
		for _, item := range report.Incoming {
			tag := ""
			if item.Applied {
				tag = " [applied]"
			}
			fmt.Printf("  %-9s %s%s\n", item.Status, item.Path, tag)
		}
	}
	if len(report.Conflicts) > 0 {
		fmt.Printf("conflicts (%d):\n", len(report.Conflicts))
		for _, c := range report.Conflicts {
			fmt.Printf("  %-9s %s (ours: %s, theirs: %s)\n", "conflict", c.Path, c.OursStatus, c.TheirsStatus)
			if c.BaseFile != "" {
				fmt.Printf("      base:   %s\n", c.BaseFile)
			}
			if c.TheirsFile != "" {
				fmt.Printf("      theirs: %s\n", c.TheirsFile)
			}
		}
	}
	if report.Committed {
		fmt.Printf("committed %s (%s)\n", short(report.Commit), report.Message)
	}
	if report.Pending {
		fmt.Printf("merge remains pending: resolve conflict files, then `furl merge --resolve <paths...>` (or `.` for all), or `furl merge --abort`\n")
		return fmt.Errorf("merge of %s has %d unresolved conflict(s)", report.Ref, len(report.Conflicts))
	}
	return nil
}

func legacyRefSuffix(ref string) string {
	if ref == "" {
		return ""
	}
	return " (" + ref + ")"
}

// resolveMergePatternsAtRoot resolves --resolve arguments relative to the
// target checkout root when --to is used (so paths are not resolved against
// the caller's unrelated working directory).
func resolveMergePatternsAtRoot(args []string) ([]string, error) {
	var out []string
	for _, a := range args {
		a = strings.TrimSpace(a)
		if a == "" || a == "." || a == "./" {
			return nil, nil
		}
		clean := strings.TrimPrefix(filepath.ToSlash(a), "./")
		if strings.HasPrefix(clean, "/") {
			return nil, fmt.Errorf("path %q must be relative to the repository root with --to", a)
		}
		clean = path.Clean(clean)
		if clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("path %q escapes repository root", a)
		}
		out = append(out, strings.TrimSuffix(clean, "/"))
	}
	return out, nil
}

func cmdPush(args []string) error {
	fs := newFlagSet("push")
	forceTags := fs.Bool("force-tags", false, "overwrite remote tags whose snapshot differs from local")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("push accepts at most one remote name (got %q)", pos[1])
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	ctx, doneProgress := withTTYProgress(commandContext())
	defer doneProgress()
	if err := r.PushToOptions(ctx, remoteName, repo.PushOptions{ForceTags: *forceTags}); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "direct pushes are disabled") {
			branch := r.Info.Branch
			if branch == "" {
				branch = "main"
			}
			remoteRef := "remote/" + branch
			if remoteName != "" {
				remoteRef = remoteName + "/" + branch
			}
			return &hintedError{
				err:  err,
				hint: formatProtectedBranchHint(branch, remoteRef, stderrPalette()),
			}
		}
		return err
	}
	doneProgress()
	remoteLabel := remoteName
	if remoteLabel == "" {
		remoteLabel = r.Cfg.DefaultRemote
	}
	if *asJSON {
		return emitJSON(map[string]any{
			"branch": r.Info.Branch,
			"head":   r.Info.Head,
			"remote": remoteLabel,
		})
	}
	if remoteName != "" {
		fmt.Printf("pushed %s to %s\n", r.Info.Branch, remoteName)
	} else {
		fmt.Printf("pushed %s\n", r.Info.Branch)
	}
	return nil
}

func formatProtectedBranchHint(branch, remoteRef string, p cliPalette) string {
	return fmt.Sprintf(
		"%s branch %s is protected against direct pushes.\n"+
			"  %s %-34s %s\n"+
			"  %s %-34s %s\n"+
			"  %s %-34s %s",
		p.boldCyan("hint:"), p.boldYellow(branch),
		p.dim("1."), "save your commit on a new branch:", p.green("furl branch new <name>"),
		p.dim("2."), "rewind local "+branch+" to remote:", p.green("furl reset "+remoteRef),
		p.dim("3."), "jump to the branch & push for PR:", p.green("furl cd <name> && furl push"),
	)
}

func cmdPull(args []string) error {
	fs := newFlagSet("pull")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("pull accepts at most one remote name (got %q)", pos[1])
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	ctx, doneProgress := withTTYProgress(commandContext())
	defer doneProgress()
	msg, err := r.PullFrom(ctx, remoteName)
	if err != nil {
		return err
	}
	doneProgress()
	if *asJSON {
		remoteLabel := remoteName
		if remoteLabel == "" {
			remoteLabel = r.Cfg.DefaultRemote
		}
		return emitJSON(map[string]any{
			"branch":  r.Info.Branch,
			"head":    r.Info.Head,
			"remote":  remoteLabel,
			"message": msg,
		})
	}
	fmt.Println(msg)
	return nil
}

func cmdRemote(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdRemote([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "remote")
		return nil
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest := args[0], normalizeSubcommandHelp(args[1:])
		switch sub {
		case "ls", "list":
			return cmdRemoteList(rest)
		case "add":
			return cmdRemoteAdd(rest)
		case "set":
			return cmdRemoteSet(rest)
		case "rename":
			return cmdRemoteRename(rest)
		case "rm", "remove":
			return cmdRemoteRM(rest)
		case "default", "set-default":
			return cmdRemoteDefault(rest)
		case "probe":
			return cmdRemoteProbe(rest)
		default:
			printCommandHelpTo(os.Stderr, "remote")
			return fmt.Errorf("unknown remote subcommand %q", sub)
		}
	}
	return cmdRemoteList(args)
}

func cmdRemoteList(args []string) error {
	fs := newFlagSet("remote")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("remote list takes no positional arguments (got %q)", pos[0])
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	remotes := r.ListRemotes()
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(remotes)
	}
	if len(remotes) == 0 {
		fmt.Println("no remotes configured (use `furl remote add origin <uri>`)")
		return nil
	}
	for _, rm := range remotes {
		marker := " "
		if rm.Default {
			marker = "*"
		}
		extra := ""
		if rm.Endpoint != "" {
			extra = fmt.Sprintf("  (endpoint %s)", rm.Endpoint)
		}
		fmt.Printf("%s %-16s %s%s\n", marker, rm.Name, rm.URI, extra)
	}
	return nil
}

func cmdRemoteAdd(args []string) error {
	fs := newFlagSet("remote add")
	endpoint := fs.String("endpoint", "", "endpoint override (S3-compatible, or a GCS emulator)")
	pathStyle := fs.Bool("path-style", false, "use path-style S3 addressing")
	var setDefault bool
	boolFlag(fs, &setDefault, "d", "default", false, "make this the default remote")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("remote add requires <name> <uri>")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	rc := workspace.RemoteConfig{URI: pos[1], Endpoint: *endpoint, PathStyle: *pathStyle}
	if err := r.AddRemote(commandContext(), pos[0], rc, setDefault); err != nil {
		return err
	}
	if *asJSON {
		stored, _, ok := r.Cfg.LookupRemote(pos[0])
		if !ok {
			return fmt.Errorf("repo: remote %q missing after add", pos[0])
		}
		return emitJSON(map[string]any{
			"name":       pos[0],
			"uri":        stored.URI,
			"endpoint":   stored.Endpoint,
			"path_style": stored.PathStyle,
			"default":    r.Cfg.DefaultRemote == pos[0],
		})
	}
	fmt.Printf("added remote %s (%s)\n", pos[0], pos[1])
	return nil
}

func cmdRemoteSet(args []string) error {
	fs := newFlagSet("remote set")
	endpoint := fs.String("endpoint", "", "endpoint override (S3-compatible, or a GCS emulator)")
	pathStyle := fs.Bool("path-style", false, "use path-style S3 addressing")
	noPathStyle := fs.Bool("no-path-style", false, "disable path-style S3 addressing")
	var setDefault bool
	boolFlag(fs, &setDefault, "d", "default", false, "make this the default remote")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return fmt.Errorf("remote set requires <name> [uri] [flags]")
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["path-style"] && visited["no-path-style"] {
		return fmt.Errorf("remote set: cannot pass both --path-style and --no-path-style")
	}

	upd := repo.RemoteUpdate{SetDefault: setDefault}
	if len(pos) == 2 {
		u := pos[1]
		upd.URI = &u
	}
	if visited["endpoint"] {
		ep := *endpoint
		upd.Endpoint = &ep
	}
	if visited["path-style"] {
		ps := *pathStyle
		upd.PathStyle = &ps
	} else if visited["no-path-style"] {
		ps := !*noPathStyle
		upd.PathStyle = &ps
	}

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if err := r.UpdateRemote(commandContext(), pos[0], upd); err != nil {
		return err
	}
	rc, _, ok := r.Cfg.LookupRemote(pos[0])
	if !ok {
		return fmt.Errorf("repo: remote %q missing after update", pos[0])
	}
	if *asJSON {
		return emitJSON(map[string]any{
			"name":       pos[0],
			"uri":        rc.URI,
			"endpoint":   rc.Endpoint,
			"path_style": rc.PathStyle,
			"default":    r.Cfg.DefaultRemote == pos[0],
		})
	}
	fmt.Printf("updated remote %s (%s)\n", pos[0], rc.URI)
	return nil
}

func cmdRemoteRename(args []string) error {
	fs := newFlagSet("remote rename")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("remote rename requires <old> <new>")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if err := r.RenameRemote(pos[0], pos[1]); err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"old": pos[0], "new": pos[1]})
	}
	fmt.Printf("renamed remote %s -> %s\n", pos[0], pos[1])
	return nil
}

func cmdRemoteRM(args []string) error {
	fs := newFlagSet("remote rm")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("remote rm requires <name>")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	r.Cfg.Normalize()
	rc, ok := r.Cfg.Remotes[pos[0]]
	if !ok {
		return fmt.Errorf("repo: unknown remote %q (run `furl remote` to list remotes)", pos[0])
	}
	if err := confirmAction(yes, fmt.Sprintf("Remove remote %q (%s)?", pos[0], rc.URI)); err != nil {
		return err
	}
	if err := r.RemoveRemote(pos[0]); err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"name": pos[0], "removed": true})
	}
	fmt.Printf("removed remote %s\n", pos[0])
	return nil
}

func cmdRemoteDefault(args []string) error {
	fs := newFlagSet("remote default")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("remote default requires <name>")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if err := r.SetDefaultRemote(commandContext(), pos[0]); err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"default": pos[0]})
	}
	fmt.Printf("default remote is now %s\n", pos[0])
	return nil
}

func cmdRemoteProbe(args []string) error {
	fs := newFlagSet("remote probe")
	endpoint := fs.String("endpoint", "", "endpoint override (S3-compatible, or a GCS emulator)")
	pathStyle := fs.Bool("path-style", false, "use path-style S3 addressing")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("remote probe accepts at most one remote name or URI (got %q)", pos[1])
	}

	var rc workspace.RemoteConfig
	targetLabel := ""
	if len(pos) == 1 && strings.Contains(pos[0], "://") {
		rc = workspace.RemoteConfig{
			URI:       pos[0],
			Endpoint:  *endpoint,
			PathStyle: *pathStyle,
		}
		targetLabel = pos[0]
	} else {
		r, oerr := open()
		if oerr != nil {
			if len(pos) == 0 {
				return fmt.Errorf("not inside a furl repository (pass a bucket URI directly, e.g. `furl remote probe s3://bucket/prefix`)")
			}
			return oerr
		}
		defer r.Close()
		name := ""
		if len(pos) == 1 {
			name = pos[0]
		}
		var resolvedName string
		var ok bool
		rc, resolvedName, ok = r.Cfg.LookupRemote(name)
		if !ok {
			if name == "" {
				return fmt.Errorf("no remote configured (pass a URI or run `furl remote add origin <uri>`)")
			}
			return fmt.Errorf("unknown remote %q (run `furl remote` to list remotes, or pass a URI like s3://bucket/prefix)", name)
		}
		if *endpoint != "" {
			rc.Endpoint = *endpoint
		}
		if *pathStyle {
			rc.PathStyle = true
		}
		targetLabel = fmt.Sprintf("%s (%s)", resolvedName, rc.URI)
	}

	ctx, cancel := context.WithTimeout(commandContext(), 60*time.Second)
	defer cancel()

	rep, err := repo.ProbeRemote(ctx, rc)
	if err != nil {
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		p := stdoutPalette()
		header := fmt.Sprintf("%s %s", p.bold("Probing"), p.boldCyan(targetLabel))
		if rep.Endpoint != "" {
			header += " " + p.dim("(endpoint "+rep.Endpoint+")")
		}
		fmt.Println(header)

		maxName := 0
		for _, chk := range rep.Checks {
			if len(chk.Name) > maxName {
				maxName = len(chk.Name)
			}
		}
		failed := 0
		for _, chk := range rep.Checks {
			dur := p.dim(fmt.Sprintf("(%dms)", chk.DurationMS))
			if chk.OK {
				fmt.Printf("  %s %-*s  %s %s\n", p.boldGreen("✓"), maxName, chk.Name, p.dim(chk.Detail), dur)
			} else {
				failed++
				fmt.Printf("  %s %-*s  %s %s\n", p.boldRed("✗"), maxName, chk.Name, p.red(chk.Error), dur)
			}
		}
		fmt.Println()
		if rep.Compatible {
			fmt.Printf("%s %s\n",
				p.boldGreen("✓ COMPATIBLE"),
				p.dim(fmt.Sprintf("— ready for furl (%dms)", rep.DurationMS)),
			)
		} else {
			fmt.Printf("%s %s\n",
				p.boldRed("✗ INCOMPATIBLE"),
				p.dim(fmt.Sprintf("— %d check(s) failed (%dms)", failed, rep.DurationMS)),
			)
		}
	}

	if !rep.Compatible {
		return fmt.Errorf("remote %s failed compatibility probe", rep.URI)
	}
	return nil
}

func cmdLS(args []string) error {
	fs := newFlagSet("ls")
	ref := fs.String("ref", "", "ref to inspect (default HEAD)")
	var recursive bool
	boolFlag(fs, &recursive, "R", "recursive", false, "list all files recursively")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	target := "."
	if len(pos) > 0 {
		target = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	prefix, err := resolveRepoPath(r, target)
	if err != nil {
		return err
	}
	pal := stdoutPalette()
	formatTag := func(status string) string {
		raw := fmt.Sprintf("[%-6s]", status)
		switch status {
		case "local":
			return pal.green(raw)
		case "mixed":
			return pal.yellow(raw)
		default:
			return pal.cyan(raw)
		}
	}
	if recursive {
		files, err := r.ListFiles(commandContext(), *ref, prefix)
		if err != nil {
			return err
		}
		if prefix != "" && len(files) == 0 {
			return fmt.Errorf("repo: path %q did not match any tracked file", prefix)
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(files)
		}
		for _, f := range files {
			tag := "remote"
			if f.Local {
				tag = "local"
			}
			fmt.Printf("%s %s  %s\n", formatTag(tag), pal.dim(fmt.Sprintf("%9s", humanBytes(f.Size))), f.Path)
		}
		return nil
	}
	entries, err := r.ListDir(commandContext(), *ref, prefix)
	if err != nil {
		return err
	}
	if prefix != "" && len(entries) == 0 {
		return fmt.Errorf("repo: path %q did not match any tracked entry", prefix)
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(entries)
	}
	for _, e := range entries {
		sizeStr := pal.dim(fmt.Sprintf("%9s", humanBytes(e.Size)))
		if e.Kind == "dir" {
			unit := "files"
			if e.Files == 1 {
				unit = "file"
			}
			fmt.Printf("%s %s  %s %s\n", formatTag(e.Status), sizeStr, pal.boldBlue(e.Name), pal.dim(fmt.Sprintf("(%d %s)", e.Files, unit)))
		} else {
			fmt.Printf("%s %s  %s\n", formatTag(e.Status), sizeStr, e.Name)
		}
	}
	return nil
}

func cmdTree(args []string) error {
	fs := newFlagSet("tree")
	ref := fs.String("ref", "", "ref to inspect (default HEAD)")
	depth := fs.Int("depth", 0, "maximum directory depth (0 = unlimited)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	target := "."
	if len(pos) > 0 {
		target = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	prefix, err := resolveRepoPath(r, target)
	if err != nil {
		return err
	}
	files, err := r.ListFiles(commandContext(), *ref, prefix)
	if err != nil {
		return err
	}
	if prefix != "" && len(files) == 0 {
		return fmt.Errorf("repo: path %q did not match any tracked file", prefix)
	}
	if *asJSON {
		out := files
		if *depth > 0 {
			baseSegments := 0
			if prefix != "" {
				baseSegments = strings.Count(prefix, "/") + 1
			}
			out = make([]repo.FileListing, 0, len(files))
			for _, f := range files {
				if strings.Count(f.Path, "/")+1-baseSegments <= *depth {
					out = append(out, f)
				}
			}
		}
		if out == nil {
			out = []repo.FileListing{}
		}
		return emitJSON(out)
	}
	label := "."
	if prefix != "" {
		label = strings.TrimSuffix(prefix, "/")
	}
	renderTree(os.Stdout, label, files, *depth)
	return nil
}

func cmdFetch(args []string) error {
	fs := newFlagSet("fetch")
	var views stringList
	fs.Var(&views, "view", "named view to materialize or scope history (repeatable)")
	allPaths := fs.Bool("all-paths", false, "select every path, ignoring --view/path selectors")
	hiddenBoolFlag(fs, allPaths, "full", "deprecated alias for --all-paths")
	var force bool
	boolFlag(fs, &force, "f", "force", false, "overwrite existing local files while fetching")
	var refs stringList
	fs.Var(&refs, "ref", "history ref to fetch (branch, tag, remote ref, snapshot hash, or HEAD; repeatable)")
	allRefs := fs.Bool("all-refs", false, "fetch history for all branches and tags")
	depth := fs.Int("depth", 1, "history depth in snapshots (0 = all reachable)")
	metadataOnly := fs.Bool("metadata-only", false, "fetch history metadata without file content")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if *depth < 0 {
		return fmt.Errorf("fetch: --depth must be >= 0")
	}
	if *allRefs && len(refs) > 0 {
		return fmt.Errorf("fetch: --all-refs cannot be combined with --ref")
	}
	if err := validatePathSelectorFlags("fetch", *allPaths, views, nil, pos); err != nil {
		return err
	}
	depthSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "depth" {
			depthSet = true
		}
	})
	historyMode := len(refs) > 0 || *allRefs || *metadataOnly || depthSet
	if historyMode && force {
		return fmt.Errorf("fetch: --force only applies to working-tree path fetches (history fetches never modify the working tree)")
	}
	hasPathSelector := len(pos) > 0 || len(views) > 0 || *allPaths
	if !historyMode && !hasPathSelector {
		return fmt.Errorf("fetch needs paths/globs, --view <name>, --all-paths, or history selectors (--ref, --all-refs, --depth, --metadata-only)")
	}

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	paths, rootAll, err := resolveFetchPaths(r, pos)
	if err != nil {
		return err
	}
	selectedAllPaths := *allPaths || rootAll
	if rootAll {
		paths = nil
		views = nil
	}

	ctx, doneProgress := withTTYProgress(commandContext())
	defer doneProgress()
	if historyMode {
		rep, ferr := r.FetchHistory(ctx, repo.FetchHistoryOptions{
			Refs:         refs,
			AllRefs:      *allRefs,
			Depth:        *depth,
			AllPaths:     selectedAllPaths,
			Views:        views,
			Paths:        paths,
			MetadataOnly: *metadataOnly,
		})
		doneProgress()
		if ferr != nil {
			return ferr
		}
		if *asJSON {
			return emitJSON(rep)
		}
		if rep.MetadataOnly {
			fmt.Printf("fetched history metadata: %d ref(s), %d snapshot(s), %d manifest(s)\n", rep.Refs, rep.Snapshots, rep.Manifests)
		} else {
			fmt.Printf("fetched history: %d ref(s), %d snapshot(s), %d manifest(s), %d content chunk(s)\n", rep.Refs, rep.Snapshots, rep.Manifests, rep.Chunks)
		}
		return nil
	}

	total, ferr := r.FetchPaths(ctx, paths, views, selectedAllPaths, force)
	doneProgress()
	if ferr != nil {
		return ferr
	}
	if *asJSON {
		return emitJSON(map[string]any{"paths": total})
	}
	fmt.Printf("fetched %d path(s)\n", total)
	return nil
}

func cmdEvict(args []string) error {
	fs := newFlagSet("evict")
	var force bool
	boolFlag(fs, &force, "f", "force", false, "discard modified files")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("evict needs a path or glob")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	total := 0
	for _, p := range pos {
		rp, rerr := resolveRepoPath(r, p)
		if rerr != nil {
			return rerr
		}
		if rp == "" {
			rp = "**"
		}
		n, eerr := r.Evict(commandContext(), rp, force)
		if eerr != nil {
			return eerr
		}
		total += n
	}
	if *asJSON {
		return emitJSON(map[string]any{"paths": total})
	}
	fmt.Printf("evicted %d path(s)\n", total)
	return nil
}

func cmdRM(args []string) error {
	fs := newFlagSet("rm")
	var force bool
	boolFlag(fs, &force, "f", "force", false, "discard modified local files")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("rm needs a path or glob")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	total := 0
	for _, p := range pos {
		rp, rerr := resolveRepoPath(r, p)
		if rerr != nil {
			return rerr
		}
		if rp == "" {
			return fmt.Errorf("rm refuses to delete the entire repository root; pass an explicit path")
		}
		n, rerr := r.Remove(commandContext(), rp, force)
		if rerr != nil {
			return rerr
		}
		total += n
	}
	if *asJSON {
		return emitJSON(map[string]any{"paths": total})
	}
	fmt.Printf("removed %d path(s) (run 'furl commit' to record)\n", total)
	return nil
}

func cmdRestore(args []string) error {
	fs := newFlagSet("restore")
	from := fs.String("from", "", "source branch or snapshot hash (default HEAD)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("restore needs at least one path (e.g. `furl restore AGENTS.md` or `furl restore .`)")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	resolved := make([]string, 0, len(pos))
	for _, p := range pos {
		rp, rerr := resolveRepoPath(r, p)
		if rerr != nil {
			return rerr
		}
		resolved = append(resolved, rp)
	}
	n, err := r.Restore(commandContext(), *from, resolved)
	if err != nil {
		return err
	}
	if *asJSON {
		source := *from
		if source == "" {
			source = "HEAD"
		}
		return emitJSON(map[string]any{"paths": n, "from": source})
	}
	if *from != "" {
		fmt.Printf("restored %d path(s) from %s\n", n, *from)
	} else {
		fmt.Printf("restored %d path(s)\n", n)
	}
	return nil
}

func cmdReset(args []string) error {
	fs := newFlagSet("reset")
	soft := fs.Bool("soft", false, "move branch ref only; keep working-tree files on disk intact")
	var force bool
	boolFlag(fs, &force, "f", "force", false, "discard uncommitted working-tree changes")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("reset requires a target ref (e.g. `furl reset remote/main` or `furl reset <hash>`)")
	}

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	ctx := commandContext()
	preview, err := r.ResolveResetTarget(ctx, pos[0], *soft, force)
	if err != nil {
		return err
	}
	if preview.From == preview.To && (!force || !preview.WasDirty || *soft) {
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(preview)
		}
		p := stdoutPalette()
		fmt.Printf("%s %s is already at %s\n", p.boldGreen("✓"), p.boldCyan(preview.Branch), p.yellow(short(preview.To)))
		return nil
	}

	var prompt string
	switch {
	case *soft:
		prompt = fmt.Sprintf("Soft-reset branch %q ref from %s to %s (keeps files on disk)?",
			preview.Branch, short(preview.From), short(preview.To))
	case preview.WasDirty && force:
		prompt = fmt.Sprintf("Reset branch %q from %s to %s and DISCARD uncommitted working-tree changes (including untracked files)?",
			preview.Branch, short(preview.From), short(preview.To))
	default:
		prompt = fmt.Sprintf("Reset branch %q from %s to %s (updates working tree)?",
			preview.Branch, short(preview.From), short(preview.To))
	}
	if err := confirmAction(yes, prompt); err != nil {
		return err
	}

	res, err := r.Reset(ctx, pos[0], *soft, force)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	p := stdoutPalette()
	line := fmt.Sprintf("%s reset %s  %s %s %s",
		p.boldGreen("✓"),
		p.boldCyan(res.Branch),
		p.dim(short(res.From)),
		p.dim("→"),
		p.boldGreen(short(res.To)),
	)
	if res.ToMessage != "" {
		line += "  " + p.dim(fmt.Sprintf("%q", res.ToMessage))
	}
	fmt.Println(line)
	if res.Soft {
		fmt.Printf("  %s\n", p.dim("soft reset — working-tree files left intact on disk"))
	} else {
		fmt.Printf("  %s\n", p.dim("working tree updated to match "+short(res.To)))
		if res.Discarded > 0 {
			fmt.Printf("  %s\n", p.yellow(fmt.Sprintf("discarded %d uncommitted change(s)", res.Discarded)))
		}
	}
	return nil
}

func cmdCheck(args []string) error {
	fs := newFlagSet("check")
	remote := fs.Bool("remote", false, "verify remote bucket instead of local repository")
	deep := fs.Bool("deep", false, "decompress and verify BLAKE3 digests of every reachable chunk")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("check accepts at most one remote name (got %q)", pos[1])
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	rep, err := r.Check(commandContext(), repo.CheckOptions{
		Remote:     *remote || remoteName != "",
		RemoteName: remoteName,
		Deep:       *deep,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		mode := "shallow"
		if rep.Deep {
			mode = "deep"
		}
		status := "ok"
		if !rep.OK {
			status = fmt.Sprintf("FAILED (%d error(s))", len(rep.Errors))
		}
		fmt.Printf("check %s (%s): %s — %d branch(es), %d commit(s), %d manifest(s), %d chunk(s)\n",
			rep.Target, mode, status, rep.Branches, rep.Snapshots, rep.Manifests, rep.Chunks)
		for _, e := range rep.Errors {
			fmt.Fprintf(os.Stderr, "  error: %s\n", e)
		}
	}
	if !rep.OK {
		return fmt.Errorf("check found %d integrity error(s)", len(rep.Errors))
	}
	return nil
}

func cmdClean(args []string) error {
	fs := newFlagSet("clean")
	remote := fs.Bool("remote", false, "clean unreachable objects in the remote bucket")
	cache := fs.Bool("cache", false, "clear the local read-through chunk cache (.furl/cache/)")
	olderThan := fs.Duration("older-than", repo.DefaultCleanGrace, "safety grace window; objects newer than this are kept")
	dryRun := fs.Bool("dry-run", false, "preview what would be removed without deleting anything")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("clean accepts at most one remote name (got %q)", pos[1])
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}
	if *olderThan < 0 {
		return fmt.Errorf("clean: --older-than must be >= 0")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	opts := repo.CleanOptions{
		Remote:     *remote || remoteName != "",
		RemoteName: remoteName,
		Cache:      *cache,
		OlderThan:  *olderThan,
		DryRun:     *dryRun,
	}
	if !opts.DryRun && !yes {
		previewOpts := opts
		previewOpts.DryRun = true
		preview, err := r.Clean(commandContext(), previewOpts)
		if err != nil {
			return err
		}
		if preview.DeletedObjects == 0 {
			preview.DryRun = false
			if *asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(preview)
			}
			fmt.Printf("clean %s: deleted 0 object(s) (0 B)", preview.Target)
			if preview.SkippedGrace > 0 {
				fmt.Printf(", skipped %d within grace window (%s)", preview.SkippedGrace, preview.OlderThan)
			}
			fmt.Println()
			return nil
		}
		if err := confirmAction(yes, fmt.Sprintf("clean %s: permanently delete %d object(s) (%s)?",
			preview.Target, preview.DeletedObjects, humanBytes(preview.FreedBytes))); err != nil {
			return err
		}
	}

	rep, err := r.Clean(commandContext(), opts)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	verb := "deleted"
	if rep.DryRun {
		verb = "would delete"
	}
	fmt.Printf("clean %s: %s %d object(s) (%s)", rep.Target, verb, rep.DeletedObjects, humanBytes(rep.FreedBytes))
	if rep.SkippedGrace > 0 {
		fmt.Printf(", skipped %d within grace window (%s)", rep.SkippedGrace, rep.OlderThan)
	}
	fmt.Println()
	return nil
}

func cmdDiff(args []string) error {
	// Split optional `--` path separator before parsing flags/refs so
	// `furl diff -- <paths...>` or `furl diff main -- <paths...>` works even
	// when a file shares a name with a branch.
	var flagArgs, explicitPaths []string
	for i, a := range args {
		if a == "--" {
			flagArgs = args[:i]
			explicitPaths = args[i+1:]
			break
		}
	}
	if explicitPaths == nil {
		flagArgs = args
	}

	fs := newFlagSet("diff")
	stat := fs.Bool("stat", false, "summary only (no blob downloads)")
	download := fs.Bool("download", false, "download large unmaterialized remote blobs (> 50 MiB) for full diff")
	asJSON := fs.Bool("json", false, "emit structured JSON")
	web := fs.Bool("web", false, "serve a local visual viewer")
	noOpen := fs.Bool("no-open", false, "do not automatically open the browser with --web")
	port := fs.Int("port", 0, "viewer port (0 picks a free port)")
	share := fs.Bool("share", false, "upload the diff report to furl Hub and print a shareable URL")
	hubFlag := fs.String("hub", "", "furl Hub base URL for --share (default: $FURL_HUB_URL or https://hub.furl.sh)")
	ttlFlag := fs.String("ttl", "720h", "share link lifetime for --share (e.g. 24h, 7d, 30d; 1h-30d)")
	rest, err := parseArgs(fs, flagArgs)
	if err != nil {
		return err
	}

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	ctx := commandContext()
	isKnownPath := func(arg string, extraRef string) bool {
		if arg == "." || arg == "./" || strings.ContainsAny(arg, "*?[") {
			return true
		}
		if _, statErr := os.Lstat(arg); statErr == nil {
			return true
		}
		rp, rerr := resolveRepoPath(r, arg)
		if rerr != nil || rp == "" {
			return false
		}
		checkRef := func(ref string) bool {
			entries, terr := r.Tree(ctx, ref, rp)
			if terr != nil {
				return false
			}
			for _, e := range entries {
				if e.Path == rp || strings.HasPrefix(e.Path, rp+"/") {
					return true
				}
			}
			return false
		}
		if checkRef("HEAD") {
			return true
		}
		if extraRef != "" && checkRef(extraRef) {
			return true
		}
		return false
	}

	var from, to string
	var rawPaths []string
	if len(rest) > 0 {
		if fromSnap, rerr := r.ResolveRef(ctx, rest[0]); rerr == nil {
			from = rest[0]
			rest = rest[1:]
			if len(rest) > 0 {
				if _, rerr2 := r.ResolveRef(ctx, rest[0]); rerr2 == nil {
					to = rest[0]
					rest = rest[1:]
				} else if isKnownPath(rest[0], fromSnap) {
					rawPaths = append(rawPaths, rest...)
					rest = nil
				} else {
					return fmt.Errorf("diff: unknown ref or path %q", rest[0])
				}
			}
			rawPaths = append(rawPaths, rest...)
		} else if isKnownPath(rest[0], "") {
			rawPaths = append(rawPaths, rest...)
		} else {
			return fmt.Errorf("diff: unknown ref or path %q", rest[0])
		}
	}
	rawPaths = append(rawPaths, explicitPaths...)

	diffPaths, err := resolveRepoPaths(r, rawPaths)
	if err != nil {
		return err
	}

	var scratch string
	if *web || *share {
		scratch, err = os.MkdirTemp("", "furl-diff-web-*")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(scratch) }()
	}

	report, err := r.Diff(commandContext(), repo.DiffOptions{
		From:           from,
		To:             to,
		Paths:          diffPaths,
		Stat:           *stat,
		DownloadRemote: *download,
		ScratchDir:     scratch,
	})
	if err != nil {
		return err
	}
	switch {
	case *share:
		return shareDiffReport(report, shareDiffOptions{
			Hub:        *hubFlag,
			TTL:        *ttlFlag,
			ScratchDir: scratch,
			RepoDir:    r.Dir,
			AsJSON:     *asJSON,
		})
	case *asJSON:
		return diff.RenderJSON(os.Stdout, *report)
	case *web:
		return diff.ServeWebWithOptions(*report, *port, !*noOpen)
	default:
		diff.RenderTerminal(os.Stdout, *report)
		return nil
	}
}

func cmdKey(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdKey([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "key")
		return nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return cmdKeyList(args)
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "ls", "list":
		return cmdKeyList(rest)
	case "gen", "generate":
		return cmdKeyGen(rest)
	case "add":
		return cmdKeyAdd(rest)
	case "rm", "remove":
		return cmdKeyRM(rest)
	default:
		printCommandHelpTo(os.Stderr, "key")
		return fmt.Errorf("unknown key subcommand %q (expected ls, gen, add, rm)", sub)
	}
}

func cmdVerify(args []string) error {
	fs := newFlagSet("verify")
	asJSON := fs.Bool("json", false, "emit JSON")
	requireTrusted := fs.Bool("require-trusted", false, "fail unless the signature is trusted by allowed_signers")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	ref := "HEAD"
	if len(pos) > 0 {
		ref = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	rep, err := r.Verify(commandContext(), ref)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		pal := stdoutPalette()
		fmt.Printf("snapshot %s (%s)\n", pal.yellow(short(rep.Snapshot)), rep.Message)
		if rep.Author != "" {
			fmt.Printf("  author:  %s\n", rep.Author)
		}
		switch {
		case !rep.Signed:
			fmt.Printf("  status:  %s\n", pal.dim("unsigned"))
		case rep.Valid && rep.Trusted:
			fmt.Printf("  status:  %s\n  key:     %s\n", pal.green("GOOD (trusted)"), rep.KeyFingerprint)
		case rep.Valid:
			fmt.Printf("  status:  %s\n  key:     %s\n", pal.yellow(fmt.Sprintf("VALID (untrusted: %s)", rep.Reason)), rep.KeyFingerprint)
		default:
			fmt.Printf("  status:  %s\n", pal.red(fmt.Sprintf("INVALID (%s)", rep.Reason)))
		}
	}
	if !rep.Signed {
		return fmt.Errorf("snapshot %s is not signed", short(rep.Snapshot))
	}
	if !rep.Valid {
		return fmt.Errorf("snapshot %s has an invalid signature: %s", short(rep.Snapshot), rep.Reason)
	}
	if !rep.Trusted && (rep.AllowedSignersConfigured || rep.AllowedSigners > 0 || *requireTrusted) {
		return fmt.Errorf("snapshot %s signature is valid but not trusted: %s", short(rep.Snapshot), rep.Reason)
	}
	return nil
}

func cmdKeyGen(args []string) error {
	fs := newFlagSet("key gen")
	var out string
	stringFlag(fs, &out, "o", "out", "", "output path (default ~/.config/furl/keys.txt)")
	asJSON := fs.Bool("json", false, "emit JSON")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	path := out
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path = filepath.Join(home, ".config", "furl", "keys.txt")
	}
	pub, err := furlcrypto.GenerateAgeKeyFile(path)
	if err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"path": path, "public_key": pub})
	}
	fmt.Printf("generated age key at %s\npublic key: %s\n", path, pub)
	return nil
}

func cmdKeyList(args []string) error {
	fs := newFlagSet("key ls")
	asJSON := fs.Bool("json", false, "emit JSON")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	keys, err := r.KeyList(commandContext())
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(keys)
	}
	if len(keys) == 0 {
		fmt.Println("repository is not encrypted (no keys)")
		return nil
	}
	for _, k := range keys {
		label := k.Label
		if label == "" {
			label = "-"
		}
		fmt.Printf("%s  %-16s  %s\n", k.ID, label, k.Recipient)
	}
	return nil
}

func cmdKeyAdd(args []string) error {
	fs := newFlagSet("key add")
	var label string
	stringFlag(fs, &label, "l", "label", "", "human-readable label for this key")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("key add needs a public key (age1..., ssh-ed25519..., or .pub file path)")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	kf, err := r.KeyAdd(commandContext(), pos[0], label)
	if err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{
			"id":         kf.ID,
			"label":      kf.Label,
			"recipient":  kf.Recipient,
			"created_at": kf.CreatedAt,
		})
	}
	fmt.Printf("added key %s (%s)\n", kf.ID, kf.Recipient)
	return nil
}

func cmdKeyRM(args []string) error {
	fs := newFlagSet("key rm")
	var force, yes bool
	boolFlag(fs, &force, "f", "force", false, "allow removing the last remaining key")
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("key rm needs a key ID or label")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	target, err := r.ResolveKeyRemoval(commandContext(), pos[0], force)
	if err != nil {
		return err
	}
	if err := confirmAction(yes, fmt.Sprintf("Revoke recipient key %s (%s)?", target.ID, target.Recipient)); err != nil {
		return err
	}
	removed, err := r.KeyRemove(commandContext(), target.ID, force)
	if err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"id": removed.ID, "recipient": removed.Recipient, "removed": true})
	}
	fmt.Printf("removed key %s (%s)\n", removed.ID, removed.Recipient)
	fmt.Fprintln(os.Stderr, "note: removing a key blocks future access via the bucket; anyone who previously unlocked the master key can still decrypt already-copied ciphertext.")
	return nil
}

func cmdWatch(args []string) error {
	fs := newFlagSet("watch")
	since := fs.String("since", "", "starting event ID watermark")
	cursorFile := fs.String("cursor", "", "file to persist watermark (defaults to local state cache)")
	interval := fs.Duration("interval", 5*time.Second, "poll interval")
	skew := fs.Duration("skew", 30*time.Second, "clock-skew lookback window")
	once := fs.Bool("once", false, "poll once, run hooks, commit the watermark on success, and exit")
	asJSON := fs.Bool("json", false, "emit NDJSON (one JSON event per line)")
	var branches stringList
	fs.Var(&branches, "branch", "only deliver events for matching branch glob (repeatable, e.g. main or 'exp/*')")
	execCmd := fs.String("exec", "", "shell command to run for each matched event (FURL_EVENT_* env vars)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("watch accepts at most one remote name (got %q)", pos[1])
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}

	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	ctx := commandContext()

	deferCursor := *execCmd != ""
	opts := repo.WatchOptions{
		RemoteName:  remoteName,
		Since:       *since,
		CursorFile:  *cursorFile,
		SkewWindow:  *skew,
		Branches:    branches,
		DeferCursor: deferCursor,
	}

	runHook := func(ctx context.Context, ev repo.Event) error {
		if *execCmd == "" {
			return nil
		}
		payload, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, "sh", "-c", *execCmd)
		cmd.Env = append(os.Environ(),
			"FURL_EVENT_ID="+ev.ID,
			"FURL_EVENT_TYPE="+ev.Type,
			"FURL_EVENT_BRANCH="+ev.Branch,
			"FURL_EVENT_BEFORE="+ev.Before,
			"FURL_EVENT_AFTER="+ev.After,
			"FURL_EVENT_AUTHOR="+ev.Author,
			"FURL_EVENT_MESSAGE="+ev.Message,
			"FURL_EVENT_TIMESTAMP="+ev.Timestamp.UTC().Format(time.RFC3339),
			"FURL_EVENT_JSON="+string(payload),
		)
		if *asJSON {
			cmd.Stdout = os.Stderr
		} else {
			cmd.Stdout = os.Stdout
		}
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}

	emit := func(ctx context.Context, events []repo.Event) error {
		for _, ev := range events {
			if *asJSON {
				b, err := json.Marshal(ev)
				if err != nil {
					return err
				}
				fmt.Println(string(b))
			} else {
				fmt.Printf("%s  [%s] %s -> %s  %s (%s)\n",
					ev.Timestamp.Format("2006-01-02 15:04:05Z"),
					ev.Branch, short(ev.Before), short(ev.After), ev.Message, ev.Author)
			}
			if err := runHook(ctx, ev); err != nil {
				fmt.Fprintf(os.Stderr, "warning: watch hook failed for event %s: %v\n", ev.ID, err)
				return fmt.Errorf("watch hook failed for event %s: %w", ev.ID, err)
			}
		}
		return nil
	}

	saveCursor := func(cur repo.WatchCursor) error {
		if !deferCursor {
			return nil
		}
		return r.SaveWatchCursorFor(*cursorFile, remoteName, cur)
	}

	events, cur, err := r.PollEvents(ctx, opts)
	if err != nil {
		return err
	}
	if hookErr := emit(ctx, events); hookErr != nil {
		if *once {
			return hookErr
		}
		// Keep the cursor (and any explicit --since) unchanged so the next poll
		// retries the failed hook/event.
	} else {
		if err := saveCursor(cur); err != nil {
			return err
		}
		opts.Since = ""
	}
	if *once {
		return nil
	}
	if *interval <= 0 {
		*interval = 5 * time.Second
	}
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			events, cur, err := r.PollEvents(ctx, opts)
			if err != nil {
				return err
			}
			if hookErr := emit(ctx, events); hookErr != nil {
				// Do not advance the cursor; retry the same events next tick.
				continue
			}
			if err := saveCursor(cur); err != nil {
				return err
			}
			opts.Since = ""
		}
	}
}

func short(hash string) string {
	if len(hash) <= 12 {
		return hash
	}
	return hash[:12]
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func cmdCompact(args []string) error {
	fs := newFlagSet("compact")
	remote := fs.Bool("remote", false, "compact history packs in the remote bucket")
	all := fs.Bool("all", false, "include hot/tip packs and large packs (full compaction)")
	hot := fs.Int("hot-packs", 1, "keep the newest N packs uncompacted (default 1)")
	noDelete := fs.Bool("no-delete", false, "keep replaced packs/indexes (additive only)")
	noDelta := fs.Bool("no-delta", false, "disable delta/dictionary encoding (recompress full members only)")
	targetMB := fs.Int("target-mb", 160, "target output pack size in MiB")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("compact accepts at most one remote name (got %q)", pos[1])
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}
	if *hot < 0 {
		return fmt.Errorf("compact: --hot-packs must be >= 0")
	}
	if *targetMB <= 0 {
		return fmt.Errorf("compact: --target-mb must be > 0")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	rep, err := r.Compact(commandContext(), repo.CompactOptions{
		Remote:      *remote || remoteName != "",
		RemoteName:  remoteName,
		All:         *all,
		HotPacks:    *hot,
		Delta:       !*noDelta,
		DeleteOld:   !*noDelete,
		TargetBytes: int64(*targetMB) << 20,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Printf("compact: %d batch(es), %d -> %d pack(s), %d member(s), %s -> %s, deleted %d pack(s) and %d index(es)\n",
		rep.Batches, rep.InputPacks, rep.OutputPacks, rep.Members,
		humanBytes(rep.InputBytes), humanBytes(rep.OutputBytes),
		rep.DeletedPacks, rep.DeletedIndexes)
	return nil
}
