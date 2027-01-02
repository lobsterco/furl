package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/lobsterco/furl/pkg/repo"
)

func cmdTag(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdTag([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "tag")
		return nil
	}
	if len(args) == 0 {
		return cmdTagList(nil)
	}
	if !strings.HasPrefix(args[0], "-") {
		sub, rest := args[0], normalizeSubcommandHelp(args[1:])
		switch sub {
		case "ls", "list":
			return cmdTagList(rest)
		case "create", "add":
			return cmdTagCreate(rest)
		case "rm", "remove", "delete":
			return cmdTagRM(rest)
		default:
			// Shorthand: `furl tag <name> [ref]` when <name> is not a reserved
			// subcommand.
			return cmdTagCreate(args)
		}
	}
	return cmdTagList(args)
}

// normalizeTagRemoteArgs turns a bare `--remote` (no following value, or
// followed by another flag) into `--remote=` so `--remote [name]` accepts both
// `furl tag ls --remote` and `furl tag ls --remote origin`.
func normalizeTagRemoteArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if a == "--remote" || a == "-remote" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				out = append(out, "--remote="+args[i+1])
				i++
			} else {
				out = append(out, "--remote=")
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

func cmdTagList(args []string) error {
	fs := newFlagSet("tag ls")
	remote := fs.String("remote", "", "list tags on a remote instead of local (--remote [name])")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, normalizeTagRemoteArgs(args))
	if err != nil {
		return err
	}
	remoteSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "remote" {
			remoteSet = true
		}
	})
	if len(pos) > 0 {
		return fmt.Errorf("tag list takes no positional arguments (got %q)", pos[0])
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	ctx := commandContext()
	var tags []repo.TagInfo
	scope := "local"
	if !remoteSet {
		tags, err = r.Tags(ctx)
	} else {
		tags, err = r.RemoteTags(ctx, *remote)
		scope = "remote"
		if *remote != "" {
			scope = "remote " + *remote
		}
	}
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(tags)
	}
	if len(tags) == 0 {
		fmt.Printf("no %s tags\n", scope)
		return nil
	}
	for _, t := range tags {
		updated := t.UpdatedAt.Local().Format("2006-01-02 15:04")
		by := ""
		if t.UpdatedBy != "" {
			by = "  " + t.UpdatedBy
		}
		fmt.Printf("%-24s %s  %s%s\n", t.Name, short(t.Commit), updated, by)
	}
	return nil
}

func cmdTagCreate(args []string) error {
	fs := newFlagSet("tag create")
	var force bool
	boolFlag(fs, &force, "f", "force", false, "move an existing tag to the new target")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return fmt.Errorf("tag create requires a tag name")
	}
	if len(pos) > 2 {
		return fmt.Errorf("tag create accepts <name> [ref] (got extra argument %q)", pos[2])
	}
	name := pos[0]
	target := ""
	if len(pos) == 2 {
		target = pos[1]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	commit, err := r.CreateTag(commandContext(), name, target, force)
	if err != nil {
		return err
	}
	action := "created"
	if force {
		action = "set"
	}
	if *asJSON {
		return emitJSON(map[string]any{"tag": name, "action": action, "snapshot": commit})
	}
	fmt.Printf("%s tag %s -> %s\n", action, name, short(commit))
	return nil
}

func cmdTagRM(args []string) error {
	fs := newFlagSet("tag rm")
	remote := fs.String("remote", "", "delete on a remote instead of local (--remote [name])")
	asJSON := fs.Bool("json", false, "emit JSON")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	pos, err := parseArgs(fs, normalizeTagRemoteArgs(args))
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("tag rm requires a tag name")
	}
	remoteSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "remote" {
			remoteSet = true
		}
	})
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	ctx := commandContext()
	if remoteSet {
		tags, err := r.RemoteTags(ctx, *remote)
		if err != nil {
			return err
		}
		for _, tg := range tags {
			if tg.Name == pos[0] {
				if err := confirmAction(yes, fmt.Sprintf("Delete remote tag %q?", pos[0])); err != nil {
					return err
				}
				break
			}
		}
		if err := r.DeleteRemoteTag(ctx, pos[0], *remote); err != nil {
			return err
		}
		if *asJSON {
			return emitJSON(map[string]any{"tag": pos[0], "deleted": true, "remote": *remote})
		}
		if *remote == "" {
			fmt.Printf("deleted remote tag %s\n", pos[0])
		} else {
			fmt.Printf("deleted remote tag %s on %s\n", pos[0], *remote)
		}
		return nil
	}
	tags, err := r.Tags(ctx)
	if err != nil {
		return err
	}
	for _, tg := range tags {
		if tg.Name == pos[0] {
			if err := confirmAction(yes, fmt.Sprintf("Delete tag %q?", pos[0])); err != nil {
				return err
			}
			break
		}
	}
	if err := r.DeleteTag(ctx, pos[0]); err != nil {
		return err
	}
	if *asJSON {
		return emitJSON(map[string]any{"tag": pos[0], "deleted": true})
	}
	fmt.Printf("deleted tag %s\n", pos[0])
	return nil
}
