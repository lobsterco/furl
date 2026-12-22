package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
)

func cmdStack(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdStack([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "stack")
		return nil
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest := args[0], normalizeSubcommandHelp(args[1:])
		switch sub {
		case "ls", "list":
			return cmdStackLS(rest)
		case "parent":
			return cmdStackParent(rest)
		case "sync":
			return cmdStackSync(rest)
		case "submit":
			return cmdStackSubmit(rest)
		default:
			printCommandHelpTo(os.Stderr, "stack")
			return fmt.Errorf("unknown stack subcommand %q (expected ls, parent, sync, or submit)", sub)
		}
	}
	return cmdStackLS(args)
}

func cmdStackLS(args []string) error {
	fs := newFlagSet("stack ls")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("stack ls takes no positional arguments (got %q)", pos[0])
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	nodes, err := r.StackNodes(context.Background())
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(nodes)
	}
	if len(nodes) == 0 {
		fmt.Println("no local branches")
		return nil
	}
	for _, n := range nodes {
		marker := " "
		if n.IsCurrent {
			marker = "*"
		}
		indent := strings.Repeat("  ", n.Depth)
		line := fmt.Sprintf("%s%s %-24s %s", indent, marker, n.Branch, short(n.Head))
		if n.Parent != "" {
			line += fmt.Sprintf("  (parent: %s)", n.Parent)
		}
		if n.NeedsSync {
			line += "  needs sync"
		}
		fmt.Println(line)
	}
	return nil
}

func cmdStackParent(args []string) error {
	fs := newFlagSet("stack parent")
	setParent := fs.String("set", "", "set the tracked parent branch")
	unset := fs.Bool("unset", false, "clear the tracked parent branch")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("stack parent accepts at most one branch name")
	}
	didSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "set" {
			didSet = true
		}
	})
	if didSet && *unset {
		return fmt.Errorf("pass at most one of --set or --unset")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	branch := ""
	if len(pos) == 1 {
		branch = strings.TrimSpace(pos[0])
	}
	if branch == "" {
		branch = strings.TrimSpace(r.Info.Branch)
	}
	if branch == "" {
		return fmt.Errorf("detached HEAD: pass an explicit branch name")
	}
	if didSet {
		if strings.TrimSpace(*setParent) == "" {
			return fmt.Errorf("--set requires a parent branch name")
		}
		if err := r.SetBranchParent(branch, *setParent); err != nil {
			return err
		}
	}
	if *unset {
		if err := r.RemoveBranchParent(branch); err != nil {
			return err
		}
	}
	parent := r.BranchParent(branch)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]string{"branch": branch, "parent": parent})
	}
	if didSet || *unset {
		if parent == "" {
			fmt.Printf("%s: parent cleared\n", branch)
		} else {
			fmt.Printf("%s -> %s\n", branch, parent)
		}
		return nil
	}
	if parent == "" {
		fmt.Printf("%s has no tracked parent\n", branch)
	} else {
		fmt.Printf("%s -> %s\n", branch, parent)
	}
	return nil
}

func cmdStackSync(args []string) error {
	fs := newFlagSet("stack sync")
	branch := fs.String("branch", "", "sync the ancestor-to-descendant chain containing this branch")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("stack sync takes no positional arguments (got %q)", pos[0])
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	res, syncErr := r.StackSync(context.Background(), repo.StackSyncOptions{Branch: *branch})
	if *asJSON {
		if res != nil {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(res); err != nil {
				return err
			}
		}
		return syncErr
	}
	if res != nil {
		for _, s := range res.Synced {
			fmt.Printf("%s ← %s (%s → %s)\n", s.Branch, s.Parent, short(s.From), short(s.To))
		}
		if len(res.Synced) == 0 && syncErr == nil {
			fmt.Println("all stacked branches are up to date")
		}
	}
	if syncErr != nil {
		var conflict *repo.StackSyncConflictError
		var dirty *repo.StackSyncDirtyError
		switch {
		case errors.As(syncErr, &conflict):
			fmt.Fprintf(os.Stderr, "conflict on %s (from %s): %s\n", conflict.Branch, conflict.Parent, strings.Join(conflict.Paths, ", "))
			fmt.Fprintf(os.Stderr, "resolve locally with `furl merge %s` (resolve any conflicts with `furl merge --resolve <paths...>`), then re-run `furl stack sync`\n", conflict.Parent)
		case errors.As(syncErr, &dirty):
			fmt.Fprintf(os.Stderr, "branch %s has uncommitted changes in %s; commit or discard them first\n", dirty.Branch, dirty.Dir)
		}
		return syncErr
	}
	return nil
}

type stackSubmitEntry struct {
	Number int    `json:"number"`
	Branch string `json:"branch"`
	Parent string `json:"parent"`
	URL    string `json:"url"`
	Action string `json:"action"`
}

type stackSubmitResult struct {
	Stack []stackSubmitEntry `json:"stack"`
}

func stackBranchPRTitle(ctx context.Context, r *repo.Repo, branch string) string {
	ref, _, err := manifest.ReadRef(ctx, r.Local, branch)
	if err == nil {
		if snap, serr := manifest.ReadSnapshotSealed(ctx, r.Content, ref.Snapshot, r.Cipher); serr == nil {
			msg := strings.TrimSpace(snap.Message)
			if line, _, ok := strings.Cut(msg, "\n"); ok {
				msg = line
			}
			if strings.TrimSpace(msg) != "" {
				return strings.TrimSpace(msg)
			}
		}
	}
	return branch
}

func cmdStackSubmit(args []string) error {
	fs := newFlagSet("stack submit")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("stack submit takes no positional arguments (got %q)", pos[0])
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	ctx := context.Background()
	nodes, err := r.StackNodes(ctx)
	if err != nil {
		return err
	}
	var stackNodes []repo.StackNode
	for _, n := range nodes {
		if n.Parent != "" {
			stackNodes = append(stackNodes, n)
		}
	}
	if len(stackNodes) == 0 {
		return fmt.Errorf("no stacked branches to submit (set a parent with `furl stack parent --set <branch>`)")
	}
	client, err := resolvePRClient(r, *remote)
	if err != nil {
		return err
	}
	_, resolvedRemote, ok := lookupRemoteConfig(r, *remote)
	if !ok {
		return fmt.Errorf("no Hub remote configured (run `furl remote add origin <hub-url>`)")
	}
	if err := confirmAction(yes, fmt.Sprintf("Push %d stacked branch(es) and create/update pull requests?", len(stackNodes))); err != nil {
		return err
	}
	data, err := client.do(http.MethodGet, "/pulls?state=open", nil)
	if err != nil {
		return err
	}
	var listOut struct {
		Pulls []prRecord `json:"pulls"`
	}
	if err := json.Unmarshal(data, &listOut); err != nil {
		return err
	}
	openByHead := map[string]*prRecord{}
	for i := range listOut.Pulls {
		p := listOut.Pulls[i]
		if p.State == "open" {
			if cur, ok := openByHead[p.HeadBranch]; !ok || p.Number < cur.Number {
				cp := p
				openByHead[p.HeadBranch] = &cp
			}
		}
	}

	var result stackSubmitResult
	for _, n := range stackNodes {
		if err := r.PushBranchTo(ctx, n.Branch, resolvedRemote); err != nil {
			return fmt.Errorf("push %s: %w", n.Branch, err)
		}
		var prNum int
		action := ""
		if existing, ok := openByHead[n.Branch]; ok {
			prNum = existing.Number
			action = "unchanged"
			if existing.BaseBranch != n.Parent {
				patchData, perr := client.do(http.MethodPatch, fmt.Sprintf("/pulls/%d", prNum), map[string]string{
					"base_branch": n.Parent,
				})
				if perr != nil {
					return perr
				}
				var updated prRecord
				_ = json.Unmarshal(patchData, &updated)
				existing.BaseBranch = n.Parent
				action = "updated"
			}
		} else {
			title := stackBranchPRTitle(ctx, r, n.Branch)
			createData, cerr := client.do(http.MethodPost, "/pulls", map[string]string{
				"title":       title,
				"body":        fmt.Sprintf("Stacked PR: `%s` → `%s`.", n.Branch, n.Parent),
				"head_branch": n.Branch,
				"base_branch": n.Parent,
			})
			if cerr != nil {
				return cerr
			}
			var created prRecord
			if jerr := json.Unmarshal(createData, &created); jerr != nil {
				return jerr
			}
			prNum = created.Number
			action = "created"
			cp := created
			cp.State = "open"
			if cp.BaseBranch == "" {
				cp.BaseBranch = n.Parent
			}
			openByHead[n.Branch] = &cp
		}
		prURL := fmt.Sprintf("%s/%s/%s/pull/%d", client.baseURL, url.PathEscape(client.owner), url.PathEscape(client.repo), prNum)
		result.Stack = append(result.Stack, stackSubmitEntry{
			Number: prNum,
			Branch: n.Branch,
			Parent: n.Parent,
			URL:    prURL,
			Action: action,
		})
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	for _, e := range result.Stack {
		fmt.Printf("#%d  %s → %s  %s  (%s)\n", e.Number, e.Branch, e.Parent, e.URL, e.Action)
	}
	return nil
}
