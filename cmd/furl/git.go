package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/lobsterco/furl/internal/gitbridge"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/repo"
)

func cmdImport(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdImport([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "import")
		return nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		printCommandHelpTo(os.Stderr, "import")
		return fmt.Errorf("import requires a source type (currently: `furl import git <git-dir>`)")
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "git":
		return cmdImportGit(rest)
	default:
		printCommandHelpTo(os.Stderr, "import")
		return fmt.Errorf("unknown import source %q (supported: git)", sub)
	}
}

func cmdImportGit(args []string) error {
	fs := newFlagSet("import git")
	var branches stringList
	varFlag(fs, &branches, "b", "branch", "branch to import (repeatable; default all local branches)")
	noTags := fs.Bool("no-tags", false, "do not import Git tags")
	incremental := fs.Bool("incremental", false, "skip Git commits already imported (by git_sha)")
	resolveLFS := fs.Bool("resolve-lfs", false, "dereference Git LFS pointers into native FastCDC chunks")
	noCheckout := fs.Bool("no-checkout", false, "import history/refs without materializing working tree")
	asJSON := fs.Bool("json", false, "emit JSON")
	noCompact := fs.Bool("no-compact", false, "skip post-import delta compaction of cold history packs")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("import git requires <git-dir>")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	if err := r.EnsureNoPendingMerge("import"); err != nil {
		return err
	}

	var impProg *importProgress
	var progressFn func(gitbridge.ImportProgress)
	if !*asJSON && os.Getenv("FURL_NO_PROGRESS") == "" {
		impProg = newImportProgress(os.Stderr, isTerminal(os.Stderr))
		progressFn = impProg.update
		defer impProg.clear()
	}

	rep, err := gitbridge.Import(commandContext(), r, gitbridge.ImportOptions{
		GitDir:         pos[0],
		Branches:       branches,
		IncludeTags:    !*noTags,
		Incremental:    *incremental,
		ResolveLFS:     *resolveLFS,
		SkipSubmodules: true,
		Materialize:    !*noCheckout,
		Progress:       progressFn,
	})
	if impProg != nil {
		impProg.clear()
	}
	if err != nil {
		return err
	}
	if !*noCompact {
		// Opportunistic cold-history compaction after bulk import: live commit
		// packs stay full; cold packs are delta-packed geometrically. Best-effort:
		// compaction never fails the import.
		_, _ = r.Compact(commandContext(), repo.CompactOptions{
			Delta:     true,
			HotPacks:  history.DefaultCompactHotPacks,
			DeleteOld: true,
		})
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Printf("imported %d commit(s) (%d skipped), %d branch(es), %d tag(s) in %s\n",
		rep.CommitsImported, rep.CommitsSkipped, len(rep.Branches), len(rep.Tags), rep.Duration.Round(1000000))
	if rep.LFSResolved > 0 {
		fmt.Printf("resolved %d Git LFS object(s) into native FastCDC packs\n", rep.LFSResolved)
	}
	for _, w := range rep.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	return nil
}

func cmdExport(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdExport([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "export")
		return nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		printCommandHelpTo(os.Stderr, "export")
		return fmt.Errorf("export requires a target type (currently: `furl export git <out-dir>`)")
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "git":
		return cmdExportGit(rest)
	default:
		printCommandHelpTo(os.Stderr, "export")
		return fmt.Errorf("unknown export target %q (supported: git)", sub)
	}
}

func cmdExportGit(args []string) error {
	fs := newFlagSet("export git")
	var branches stringList
	varFlag(fs, &branches, "b", "branch", "branch to export (repeatable; default all local branches)")
	noTags := fs.Bool("no-tags", false, "do not export tags")
	bare := fs.Bool("bare", false, "create a bare Git repository (no working-tree checkout)")
	maxSizeStr := fs.String("max-file-size", "", "skip regular files larger than this (e.g. 50MiB, 100MB, 1048576)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("export git requires <out-dir>")
	}
	var maxBytes int64
	if strings.TrimSpace(*maxSizeStr) != "" {
		maxBytes, err = parseHumanByteSize(*maxSizeStr)
		if err != nil {
			return fmt.Errorf("export git: invalid --max-file-size %q: %w", *maxSizeStr, err)
		}
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	rep, err := gitbridge.Export(commandContext(), r, gitbridge.ExportOptions{
		OutDir:      pos[0],
		Branches:    branches,
		IncludeTags: !*noTags,
		Bare:        *bare,
		MaxFileSize: maxBytes,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Printf("exported %d commit(s), %d branch(es), %d tag(s) to %s in %s\n",
		rep.CommitsExported, len(rep.Branches), len(rep.Tags), rep.OutDir, rep.Duration.Round(1000000))
	if rep.SkippedLarge > 0 {
		fmt.Printf("skipped %d file(s) exceeding --max-file-size (%s)\n", rep.SkippedLarge, *maxSizeStr)
	}
	return nil
}

func cmdGit(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdGit([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "git")
		return nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		printCommandHelpTo(os.Stderr, "git")
		return fmt.Errorf("git requires a subcommand (currently: `furl git hooks [status|install|rm]`)")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "hooks":
		return cmdGitHooks(rest)
	default:
		printCommandHelpTo(os.Stderr, "git")
		return fmt.Errorf("unknown git subcommand %q (supported: hooks)", sub)
	}
}

func cmdGitHooks(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		printCommandHelpTo(os.Stdout, "git hooks")
		return nil
	}
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], normalizeSubcommandHelp(args[1:])
	}
	switch sub {
	case "status", "ls", "list":
		fs := newFlagSet("git hooks")
		asJSON := fs.Bool("json", false, "emit JSON")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return fmt.Errorf("git hooks status takes no positional arguments (got %q)", pos[0])
		}
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		entries, err := gitbridge.HookStatus(wd)
		if err != nil {
			return err
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(entries)
		}
		for _, e := range entries {
			state := "not installed"
			if e.Installed && e.Managed {
				state = "installed (furl)"
			} else if e.Installed {
				state = "installed (custom non-furl hook)"
			}
			fmt.Printf("%-14s %s\n", e.Name, state)
		}
		return nil
	case "install":
		fs := newFlagSet("git hooks")
		push := fs.Bool("push", false, "also install a pre-push hook to run `furl push`")
		var force bool
		boolFlag(fs, &force, "f", "force", false, "overwrite existing non-furl Git hooks")
		asJSON := fs.Bool("json", false, "emit JSON")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return fmt.Errorf("git hooks install takes no positional arguments (got %q)", pos[0])
		}
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		installed, err := gitbridge.InstallHooks(wd, gitbridge.HookOptions{Push: *push, Force: force})
		if err != nil {
			return err
		}
		if *asJSON {
			return emitJSON(map[string]any{"installed": installed})
		}
		fmt.Printf("installed git hook(s): %s\n", strings.Join(installed, ", "))
		return nil
	case "rm", "remove":
		fs := newFlagSet("git hooks")
		var yes bool
		boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
		asJSON := fs.Bool("json", false, "emit JSON")
		pos, err := parseArgs(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) > 0 {
			return fmt.Errorf("git hooks rm takes no positional arguments (got %q)", pos[0])
		}
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		entries, err := gitbridge.HookStatus(wd)
		if err != nil {
			return err
		}
		managedCount := 0
		for _, e := range entries {
			if e.Installed && e.Managed {
				managedCount++
			}
		}
		if managedCount == 0 {
			if *asJSON {
				return emitJSON(map[string]any{"removed": []string{}})
			}
			fmt.Println("no furl-managed git hooks installed")
			return nil
		}
		if err := confirmAction(yes, fmt.Sprintf("Remove %d furl-managed git hook(s)?", managedCount)); err != nil {
			return err
		}
		removed, err := gitbridge.RemoveHooks(wd)
		if err != nil {
			return err
		}
		if *asJSON {
			return emitJSON(map[string]any{"removed": removed})
		}
		fmt.Printf("removed git hook(s): %s\n", strings.Join(removed, ", "))
		return nil
	default:
		printCommandHelpTo(os.Stderr, "git hooks")
		return fmt.Errorf("unknown git hooks subcommand %q (supported: status, install, rm)", sub)
	}
}

func parseHumanByteSize(s string) (int64, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0, nil
	}
	upper := strings.ToUpper(trimmed)
	suffixes := []struct {
		sfx  string
		mult int64
	}{
		{"GIB", 1 << 30},
		{"MIB", 1 << 20},
		{"KIB", 1 << 10},
		{"GB", 1000 * 1000 * 1000},
		{"MB", 1000 * 1000},
		{"KB", 1000},
		{"G", 1 << 30},
		{"M", 1 << 20},
		{"K", 1 << 10},
		{"B", 1},
	}
	for _, it := range suffixes {
		if strings.HasSuffix(upper, it.sfx) {
			numStr := strings.TrimSpace(trimmed[:len(trimmed)-len(it.sfx)])
			n, err := strconv.ParseInt(numStr, 10, 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("expected non-negative size")
			}
			if n > math.MaxInt64/it.mult {
				return 0, fmt.Errorf("size overflows int64")
			}
			return n * it.mult, nil
		}
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("expected non-negative byte count or suffix (KiB, MiB, GiB, KB, MB, GB)")
	}
	return n, nil
}
