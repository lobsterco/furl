package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
)

func cmdHubToken(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubToken([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub token")
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "ls", "list":
		return cmdHubTokenList(rest)
	case "create", "new":
		return cmdHubTokenCreate(rest)
	case "revoke", "rm", "delete":
		return cmdHubTokenRevoke(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub token")
		return fmt.Errorf("unknown hub token subcommand %q (expected ls, create, or revoke)", sub)
	}
}

func cmdHubTokenList(args []string) error {
	fs := newFlagSet("hub token ls")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub token ls takes no positional arguments (got %q)", pos[0])
	}
	c, err := newHubAPIClient(*hubFlag)
	if err != nil {
		return err
	}
	raw, err := c.do(http.MethodGet, "/api/v1/tokens", nil)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Println(string(raw))
		return nil
	}
	var resp struct {
		Tokens []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			Prefix     string `json:"prefix"`
			Scope      string `json:"scope"`
			Repo       string `json:"repo"`
			LastUsedAt string `json:"last_used_at"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	if len(resp.Tokens) == 0 {
		fmt.Println("no active tokens")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSCOPE\tREPO\tPREFIX\tLAST USED")
	for _, t := range resp.Tokens {
		repoCol := t.Repo
		if repoCol == "" {
			repoCol = "(all)"
		}
		used := t.LastUsedAt
		if used == "" {
			used = "never"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s…\t%s\n", t.ID, t.Name, t.Scope, repoCol, t.Prefix, used)
	}
	return tw.Flush()
}

func cmdHubTokenCreate(args []string) error {
	fs := newFlagSet("hub token create")
	repoFlag := fs.String("repo", "", "optional repository scope (<owner/repo>) to restrict token to one repo")
	scopeFlag := fs.String("scope", "repo:write", "permission scope: repo:write, ci, or repo:read")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: furl hub token create <name> [--repo owner/repo] [--scope repo:write|ci|repo:read]")
	}
	name := strings.TrimSpace(pos[0])
	if name == "" {
		return fmt.Errorf("token name cannot be empty")
	}
	c, err := newHubAPIClient(*hubFlag)
	if err != nil {
		return err
	}
	raw, err := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name":  name,
		"repo":  strings.TrimSpace(*repoFlag),
		"scope": strings.TrimSpace(*scopeFlag),
	})
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Println(string(raw))
		return nil
	}
	var created struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Token string `json:"token"`
		Scope string `json:"scope"`
		Repo  string `json:"repo"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		return err
	}
	fmt.Printf("created token %s (%s)\n", created.ID, created.Name)
	if created.Repo != "" {
		fmt.Printf("  scope: %s on %s\n", created.Scope, created.Repo)
	} else {
		fmt.Printf("  scope: %s (all repositories)\n", created.Scope)
	}
	fmt.Printf("  token: %s\n", created.Token)
	fmt.Fprintln(os.Stderr, "Save this token now — it will not be shown again.")
	return nil
}

func cmdHubTokenRevoke(args []string) error {
	fs := newFlagSet("hub token revoke")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: furl hub token revoke <token-id>")
	}
	id := strings.TrimSpace(pos[0])
	c, err := newHubAPIClient(*hubFlag)
	if err != nil {
		return err
	}
	if err := confirmAction(yes, fmt.Sprintf("Revoke Hub token %q?", id)); err != nil {
		return err
	}
	raw, err := c.do(http.MethodDelete, "/api/v1/tokens/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Println(string(raw))
		return nil
	}
	fmt.Printf("revoked token %s\n", strings.TrimSpace(pos[0]))
	return nil
}
