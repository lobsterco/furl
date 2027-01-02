package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/pkg/repo"
	"golang.org/x/crypto/ssh"
)

func cmdHub(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			next := append([]string{}, args[1:]...)
			next = append(next, "--help")
			return cmdHub(next)
		}
		printCommandHelpTo(os.Stdout, "hub")
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "login":
		return cmdLogin(rest)
	case "logout":
		return cmdLogout(rest)
	case "whoami":
		return cmdWhoami(rest)
	case "pr":
		return cmdPr(rest)
	case "repo":
		return cmdHubRepo(rest)
	case "branch":
		return cmdHubBranch(rest)
	case "key":
		return cmdHubKey(rest)
	case "token":
		return cmdHubToken(rest)
	case "status":
		return cmdHubStatus(rest)
	case "diff":
		return cmdHubDiff(rest)
	case "ci":
		return cmdHubCI(rest)
	case "mirror":
		return cmdHubMirror(rest)
	case "linear":
		return cmdHubLinear(rest)
	case "slack":
		return cmdHubSlack(rest)
	case "webhook":
		return cmdHubWebhook(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub")
		return fmt.Errorf("unknown hub subcommand %q (expected login, logout, whoami, pr, repo, branch, key, token, status, diff, ci, mirror, linear, slack, or webhook)", sub)
	}
}

type hubAPIClient struct {
	baseURL string
	token   string
	http    *http.Client
	ctx     context.Context
}

func newHubAPIClient(rawHost string) (*hubAPIClient, error) {
	host := strings.TrimSpace(rawHost)
	if host == "" {
		host = strings.TrimSpace(os.Getenv("FURL_HUB_URL"))
	}
	_, baseURL, err := furlconfig.NormalizeHubHost(host)
	if err != nil {
		return nil, err
	}
	return &hubAPIClient{
		baseURL: baseURL,
		token:   furlconfig.LookupHubToken(baseURL),
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     commandContext(),
	}, nil
}

const hubLoginHint = "run `furl hub login` to authenticate"

// withHubAuthHint appends a login hint to Hub 401/403 errors so users know how
// to refresh or obtain credentials instead of seeing only a bare status.
func withHubAuthHint(statusCode int, err error) error {
	if err == nil || (statusCode != http.StatusUnauthorized && statusCode != http.StatusForbidden) {
		return err
	}
	return fmt.Errorf("%w (%s)", err, hubLoginHint)
}

func (c *hubAPIClient) do(method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(c.ctx, method, strings.TrimRight(c.baseURL, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(data))
		var er struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &er) == nil && er.Error != "" {
			msg = er.Error
		}
		if msg == "" {
			msg = resp.Status
		}
		return nil, withHubAuthHint(resp.StatusCode, fmt.Errorf("hub returned %s: %s", resp.Status, msg))
	}
	return data, nil
}

func cmdHubRepo(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubRepo([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub repo")
		return nil
	}
	if len(args) == 0 {
		printCommandHelpTo(os.Stdout, "hub repo")
		return nil
	}
	if strings.HasPrefix(args[0], "-") {
		return cmdHubRepoLS(args)
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "ls", "list":
		return cmdHubRepoLS(rest)
	case "create", "new":
		return cmdHubRepoCreate(rest)
	case "view", "show", "get":
		return cmdHubRepoView(rest)
	case "rename":
		return cmdHubRepoRename(rest)
	case "rm", "remove", "delete":
		return cmdHubRepoRM(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub repo")
		return fmt.Errorf("unknown hub repo subcommand %q (expected ls, create, view, rename, or rm)", sub)
	}
}

func cmdHubRepoLS(args []string) error {
	fs := newFlagSet("hub repo ls")
	host := fs.String("host", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub repo ls takes no positional arguments (got %q)", pos[0])
	}
	client, err := newHubAPIClient(*host)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodGet, "/api/v1/repos", nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Repos []struct {
			Owner       string `json:"owner"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Visibility  string `json:"visibility"`
			StorageMode string `json:"storage_mode"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if len(out.Repos) == 0 {
		fmt.Println("no repositories")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "OWNER/REPO\tVISIBILITY\tSTORAGE\tDESCRIPTION")
	for _, rp := range out.Repos {
		label := rp.Name
		if rp.Owner != "" {
			label = rp.Owner + "/" + rp.Name
		}
		desc := strings.Join(strings.Fields(rp.Description), " ")
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", label, rp.Visibility, rp.StorageMode, desc)
	}
	return tw.Flush()
}

func parseHubOwnerRepo(raw string) (string, string, error) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", fmt.Errorf("expected <owner/repo>, got %q", raw)
	}
	return parts[0], parts[1], nil
}

func cmdHubRepoCreate(args []string) error {
	fs := newFlagSet("hub repo create")
	host := fs.String("host", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	description := fs.String("description", "", "repository description")
	public := fs.Bool("public", false, "make the repository public")
	private := fs.Bool("private", false, "make the repository private (default)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("hub repo create requires <name>")
	}
	if *public && *private {
		return fmt.Errorf("hub repo create: cannot pass both --public and --private")
	}
	visibility := "private"
	if *public {
		visibility = "public"
	}
	name := strings.TrimSpace(pos[0])
	if name == "" {
		return fmt.Errorf("hub repo create requires a repository name")
	}
	client, err := newHubAPIClient(*host)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodPost, "/api/v1/repos", map[string]string{
		"name":        name,
		"description": *description,
		"visibility":  visibility,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Owner         string `json:"owner"`
		Name          string `json:"name"`
		Visibility    string `json:"visibility"`
		DefaultBranch string `json:"default_branch"`
		RemoteURI     string `json:"remote_uri"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	label := out.Name
	if out.Owner != "" {
		label = out.Owner + "/" + out.Name
	}
	if label == "" {
		label = name
	}
	fmt.Printf("created repository %s (%s)\n", label, out.Visibility)
	if out.RemoteURI != "" {
		fmt.Printf("remote: %s\n", out.RemoteURI)
	}
	return nil
}

func cmdHubRepoView(args []string) error {
	fs := newFlagSet("hub repo view")
	host := fs.String("host", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("hub repo view requires <owner/repo>")
	}
	owner, repoName, err := parseHubOwnerRepo(pos[0])
	if err != nil {
		return fmt.Errorf("hub repo view: %w", err)
	}
	client, err := newHubAPIClient(*host)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodGet, "/api/v1/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repoName), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		ID            string     `json:"id"`
		Owner         string     `json:"owner"`
		Name          string     `json:"name"`
		Description   string     `json:"description"`
		Visibility    string     `json:"visibility"`
		StorageMode   string     `json:"storage_mode"`
		DefaultBranch string     `json:"default_branch"`
		StarCount     int        `json:"star_count"`
		LastPushAt    *time.Time `json:"last_push_at"`
		RemoteURI     string     `json:"remote_uri"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if out.Owner == "" {
		out.Owner = owner
	}
	if out.Name == "" {
		out.Name = repoName
	}
	fmt.Printf("%s/%s\n", out.Owner, out.Name)
	fmt.Printf("visibility: %s\n", out.Visibility)
	if out.DefaultBranch != "" {
		fmt.Printf("default branch: %s\n", out.DefaultBranch)
	}
	if out.StorageMode != "" {
		fmt.Printf("storage: %s\n", out.StorageMode)
	}
	if out.RemoteURI != "" {
		fmt.Printf("remote: %s\n", out.RemoteURI)
	}
	if out.StarCount > 0 {
		fmt.Printf("stars: %d\n", out.StarCount)
	}
	if out.LastPushAt != nil {
		fmt.Printf("last push: %s\n", out.LastPushAt.UTC().Format(time.RFC3339))
	}
	if strings.TrimSpace(out.Description) != "" {
		fmt.Printf("description: %s\n", strings.TrimSpace(out.Description))
	}
	return nil
}

func pickHubFlag(hub, host string) string {
	if v := strings.TrimSpace(hub); v != "" {
		return v
	}
	return strings.TrimSpace(host)
}

func escapeHubPathSegments(raw string) string {
	parts := strings.Split(raw, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

// resolveHubTargetClient resolves the Hub API client, owner, and repository for
// repo/branch lifecycle commands. --repo targets an explicit owner/repo; when
// omitted, the current repository's configured Hub remote (optionally selected
// with --remote) provides the target. --hub overrides the Hub base URL.
func resolveHubTargetClient(repoFlag, remoteFlag, hubHost string) (*hubAPIClient, string, string, func(), error) {
	if raw := strings.TrimSpace(repoFlag); raw != "" {
		owner, repoName, err := parseHubOwnerRepo(raw)
		if err != nil {
			return nil, "", "", nil, err
		}
		client, err := newHubAPIClient(hubHost)
		if err != nil {
			return nil, "", "", nil, err
		}
		return client, owner, repoName, nil, nil
	}
	r, err := open()
	if err != nil {
		return nil, "", "", nil, err
	}
	cleanup := func() { _ = r.Close() }
	pc, err := resolvePRClient(r, remoteFlag)
	if err != nil {
		cleanup()
		return nil, "", "", nil, err
	}
	client := &hubAPIClient{baseURL: pc.baseURL, token: pc.token, http: pc.http, ctx: pc.ctx}
	if strings.TrimSpace(hubHost) != "" {
		hc, herr := newHubAPIClient(hubHost)
		if herr != nil {
			cleanup()
			return nil, "", "", nil, herr
		}
		client = hc
	}
	return client, pc.owner, pc.repo, cleanup, nil
}

func cmdHubRepoRename(args []string) error {
	fs := newFlagSet("hub repo rename")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	hostFlag := fs.String("host", "", "alias for --hub")
	repoFlag := fs.String("repo", "", "target repository as <owner/repo> (default: configured Hub remote)")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("hub repo rename requires <new-name>")
	}
	newName := strings.TrimSpace(pos[0])
	if newName == "" {
		return fmt.Errorf("hub repo rename requires a non-empty <new-name>")
	}
	client, owner, repoName, cleanup, err := resolveHubTargetClient(*repoFlag, *remote, pickHubFlag(*hubFlag, *hostFlag))
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}
	data, err := client.do(http.MethodPatch, "/api/v1/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repoName), map[string]string{
		"name": newName,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Owner string `json:"owner"`
		Name  string `json:"name"`
	}
	_ = json.Unmarshal(data, &out)
	if out.Owner == "" {
		out.Owner = owner
	}
	if out.Name == "" {
		out.Name = newName
	}
	fmt.Printf("renamed repository %s/%s -> %s/%s\n", owner, repoName, out.Owner, out.Name)
	return nil
}

func cmdHubRepoRM(args []string) error {
	fs := newFlagSet("hub repo rm")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "confirm repository deletion")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	hostFlag := fs.String("host", "", "alias for --hub")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("hub repo rm requires <owner/repo>")
	}
	owner, repoName, err := parseHubOwnerRepo(pos[0])
	if err != nil {
		return fmt.Errorf("hub repo rm: %w", err)
	}
	if !yes {
		return fmt.Errorf("hub repo rm requires --yes (or -y) to confirm deleting %s/%s", owner, repoName)
	}
	client, err := newHubAPIClient(pickHubFlag(*hubFlag, *hostFlag))
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodDelete, "/api/v1/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repoName), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	fmt.Printf("deleted repository %s/%s\n", owner, repoName)
	return nil
}

func cmdHubBranch(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubBranch([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub branch")
		return nil
	}
	if len(args) == 0 {
		printCommandHelpTo(os.Stdout, "hub branch")
		return nil
	}
	if strings.HasPrefix(args[0], "-") {
		return cmdHubBranchLS(args)
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "ls", "list":
		return cmdHubBranchLS(rest)
	case "create", "new", "add":
		return cmdHubBranchCreate(rest)
	case "rm", "remove", "delete":
		return cmdHubBranchRM(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub branch")
		return fmt.Errorf("unknown hub branch subcommand %q (expected ls, create, or rm)", sub)
	}
}

type hubBranchRecord struct {
	Name      string    `json:"name"`
	Commit    string    `json:"snapshot"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
	Default   bool      `json:"default"`
	Protected bool      `json:"protected"`
}

func cmdHubBranchLS(args []string) error {
	fs := newFlagSet("hub branch ls")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	hostFlag := fs.String("host", "", "alias for --hub")
	repoFlag := fs.String("repo", "", "target repository as <owner/repo> (default: configured Hub remote)")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub branch ls takes no positional arguments (got %q)", pos[0])
	}
	client, owner, repoName, cleanup, err := resolveHubTargetClient(*repoFlag, *remote, pickHubFlag(*hubFlag, *hostFlag))
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}
	data, err := client.do(http.MethodGet, "/api/v1/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repoName)+"/branches", nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		DefaultBranch string            `json:"default_branch"`
		Branches      []hubBranchRecord `json:"branches"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if len(out.Branches) == 0 {
		fmt.Println("no branches")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "BRANCH\tSNAPSHOT\tUPDATED_AT\tUPDATED_BY\tFLAGS")
	for _, b := range out.Branches {
		updated := ""
		if !b.UpdatedAt.IsZero() {
			updated = b.UpdatedAt.UTC().Format(time.RFC3339)
		}
		var flags []string
		if b.Default {
			flags = append(flags, "default")
		}
		if b.Protected {
			flags = append(flags, "protected")
		}
		flagText := strings.Join(flags, ",")
		if flagText == "" {
			flagText = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", b.Name, b.Commit, updated, b.UpdatedBy, flagText)
	}
	return tw.Flush()
}

func cmdHubBranchCreate(args []string) error {
	fs := newFlagSet("hub branch create")
	from := fs.String("from", "", "source branch (default: repository default branch)")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	hostFlag := fs.String("host", "", "alias for --hub")
	repoFlag := fs.String("repo", "", "target repository as <owner/repo> (default: configured Hub remote)")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("hub branch create requires <name>")
	}
	name := strings.TrimSpace(pos[0])
	if name == "" {
		return fmt.Errorf("hub branch create requires a non-empty <name>")
	}
	client, owner, repoName, cleanup, err := resolveHubTargetClient(*repoFlag, *remote, pickHubFlag(*hubFlag, *hostFlag))
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}
	data, err := client.do(http.MethodPost, "/api/v1/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repoName)+"/branches", map[string]string{
		"name": name,
		"from": strings.TrimSpace(*from),
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out hubBranchRecord
	_ = json.Unmarshal(data, &out)
	if out.Name == "" {
		out.Name = name
	}
	fmt.Printf("created branch %s\n", out.Name)
	return nil
}

func cmdHubBranchRM(args []string) error {
	fs := newFlagSet("hub branch rm")
	hubFlag := fs.String("hub", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	hostFlag := fs.String("host", "", "alias for --hub")
	repoFlag := fs.String("repo", "", "target repository as <owner/repo> (default: configured Hub remote)")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("hub branch rm requires <name>")
	}
	name := strings.TrimSpace(pos[0])
	if name == "" {
		return fmt.Errorf("hub branch rm requires a non-empty <name>")
	}
	client, owner, repoName, cleanup, err := resolveHubTargetClient(*repoFlag, *remote, pickHubFlag(*hubFlag, *hostFlag))
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}
	if err := confirmAction(yes, fmt.Sprintf("Delete remote branch %q from %s/%s?", name, owner, repoName)); err != nil {
		return err
	}
	data, err := client.do(http.MethodDelete, "/api/v1/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repoName)+"/branches/"+escapeHubPathSegments(name), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	fmt.Printf("deleted branch %s\n", name)
	return nil
}

func cmdHubKey(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubKey([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub key")
		return nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return cmdHubKeyList(args)
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "ls", "list":
		return cmdHubKeyList(rest)
	case "add":
		return cmdHubKeyAdd(rest)
	case "rm", "remove", "delete":
		return cmdHubKeyRM(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub key")
		return fmt.Errorf("unknown hub key subcommand %q (expected ls, add, or rm)", sub)
	}
}

func cmdHubKeyList(args []string) error {
	fs := newFlagSet("hub key ls")
	host := fs.String("host", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub key ls takes no positional arguments (got %q)", pos[0])
	}
	client, err := newHubAPIClient(*host)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodGet, "/api/v1/user/keys", nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Keys []struct {
			ID          string    `json:"id"`
			Title       string    `json:"title"`
			Fingerprint string    `json:"fingerprint"`
			CreatedAt   time.Time `json:"created_at"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if len(out.Keys) == 0 {
		fmt.Println("no SSH keys")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTITLE\tFINGERPRINT\tCREATED_AT")
	for _, k := range out.Keys {
		created := ""
		if !k.CreatedAt.IsZero() {
			created = k.CreatedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k.ID, k.Title, k.Fingerprint, created)
	}
	return tw.Flush()
}

const maxHubPublicKeyBytes = 16 << 10

func looksLikeKeyFilePath(raw string) bool {
	return raw == "~" ||
		strings.HasPrefix(raw, "~/") ||
		strings.HasPrefix(raw, "/") ||
		strings.HasPrefix(raw, "./") ||
		strings.HasPrefix(raw, "../") ||
		strings.HasSuffix(strings.ToLower(raw), ".pub")
}

func resolveHubPublicKey(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("SSH public key is required")
	}
	if strings.Contains(raw, "PRIVATE KEY") || strings.HasPrefix(raw, "-----BEGIN ") {
		return "", errors.New("refusing to upload a private key; pass the .pub public key file instead")
	}
	if len(raw) <= maxHubPublicKeyBytes {
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(raw)); err == nil {
			return raw, nil
		}
	}
	candidate := raw
	if candidate == "~" || strings.HasPrefix(candidate, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if candidate == "~" {
				candidate = home
			} else {
				candidate = filepath.Join(home, candidate[2:])
			}
		}
	}
	var key string
	info, err := os.Stat(candidate)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("SSH public key path %q is not a regular file", candidate)
		}
		f, err := os.Open(candidate)
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		b, err := io.ReadAll(io.LimitReader(f, maxHubPublicKeyBytes+1))
		if err != nil {
			return "", err
		}
		if len(b) > maxHubPublicKeyBytes {
			return "", fmt.Errorf("public key file %q exceeds %d bytes", candidate, maxHubPublicKeyBytes)
		}
		key = strings.TrimSpace(string(b))
		if key == "" {
			return "", fmt.Errorf("public key file %q is empty", candidate)
		}
	case errors.Is(err, os.ErrNotExist):
		if looksLikeKeyFilePath(raw) {
			return "", fmt.Errorf("public key file %q not found", candidate)
		}
		key = raw
	default:
		return "", err
	}
	if strings.Contains(key, "PRIVATE KEY") || strings.HasPrefix(strings.TrimSpace(key), "-----BEGIN ") {
		return "", errors.New("refusing to upload a private key; pass the .pub public key file instead")
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key)); err != nil {
		return "", fmt.Errorf("invalid SSH public key: %w", err)
	}
	return key, nil
}

func cmdHubKeyAdd(args []string) error {
	fs := newFlagSet("hub key add")
	host := fs.String("host", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return fmt.Errorf("hub key add requires <title> <pubkey-or-file>")
	}
	title := strings.TrimSpace(pos[0])
	if title == "" {
		return fmt.Errorf("hub key add requires a non-empty title")
	}
	pubKey, err := resolveHubPublicKey(strings.Join(pos[1:], " "))
	if err != nil {
		return err
	}
	client, err := newHubAPIClient(*host)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodPost, "/api/v1/user/keys", map[string]string{
		"title":      title,
		"public_key": pubKey,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	label := out.Title
	if label == "" {
		label = title
	}
	fmt.Printf("added SSH key %s (%s)\n", out.ID, label)
	if out.Fingerprint != "" {
		fmt.Printf("fingerprint: %s\n", out.Fingerprint)
	}
	return nil
}

func cmdHubKeyRM(args []string) error {
	fs := newFlagSet("hub key rm")
	host := fs.String("host", "", "furl Hub base URL (default: $FURL_HUB_URL or https://hub.furl.sh)")
	asJSON := fs.Bool("json", false, "emit JSON")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("hub key rm requires <id>")
	}
	id := strings.TrimSpace(pos[0])
	if id == "" {
		return fmt.Errorf("hub key rm requires a key id")
	}
	client, err := newHubAPIClient(*host)
	if err != nil {
		return err
	}
	if err := confirmAction(yes, fmt.Sprintf("Delete SSH key %s?", id)); err != nil {
		return err
	}
	data, err := client.do(http.MethodDelete, "/api/v1/user/keys/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		if len(bytes.TrimSpace(data)) > 0 {
			return printJSONData(data)
		}
		summary, err := json.Marshal(map[string]any{"id": id, "deleted": true})
		if err != nil {
			return err
		}
		return printJSONData(summary)
	}
	fmt.Printf("deleted SSH key %s\n", id)
	return nil
}

func cmdHubStatus(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubStatus([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub status")
		return nil
	}
	if len(args) == 0 {
		printCommandHelpTo(os.Stdout, "hub status")
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "ls", "list", "get":
		return cmdHubStatusLS(rest)
	case "set", "post", "add":
		return cmdHubStatusSet(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub status")
		return fmt.Errorf("unknown hub status subcommand %q (expected ls or set)", sub)
	}
}

func resolveHubStatusCommit(ctx context.Context, r *repo.Repo, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "HEAD"
	}
	if commit, err := r.ResolveRef(ctx, raw); err == nil && commit != "" {
		return commit, nil
	}
	if len(raw) == 64 {
		allHex := true
		for _, c := range strings.ToLower(raw) {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				allHex = false
				break
			}
		}
		if allHex {
			return strings.ToLower(raw), nil
		}
	}
	return "", fmt.Errorf("unknown commit or ref %q", raw)
}

func cmdHubStatusLS(args []string) error {
	fs := newFlagSet("hub status ls")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("hub status ls accepts at most one commit ref (got extra argument %q)", pos[1])
	}
	rawCommit := "HEAD"
	if len(pos) == 1 {
		rawCommit = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	client, err := resolvePRClient(r, *remote)
	if err != nil {
		return err
	}
	commit, err := resolveHubStatusCommit(commandContext(), r, rawCommit)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodGet, "/statuses/"+url.PathEscape(commit), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Statuses []map[string]any `json:"statuses"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if len(out.Statuses) == 0 {
		fmt.Printf("no statuses for %s\n", short(commit))
		return nil
	}
	for _, st := range out.Statuses {
		ctxName := hubStatusField(st, "context")
		state := hubStatusField(st, "state")
		desc := hubStatusField(st, "description")
		target := hubStatusField(st, "target_url")
		fmt.Printf("%-8s %-20s %s", state, ctxName, desc)
		if target != "" {
			fmt.Printf("  %s", target)
		}
		fmt.Println()
	}
	return nil
}

func cmdHubStatusSet(args []string) error {
	fs := newFlagSet("hub status set")
	description := fs.String("description", "", "status description")
	targetURL := fs.String("url", "", "target URL with details")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 || len(pos) > 3 {
		return fmt.Errorf("hub status set requires <context> <state> [commit]")
	}
	ctxName := strings.TrimSpace(pos[0])
	if ctxName == "" {
		return fmt.Errorf("hub status set requires a non-empty context")
	}
	state := strings.TrimSpace(pos[1])
	switch state {
	case "pending", "success", "failure", "error":
	default:
		return fmt.Errorf("invalid state %q (want pending, success, failure, or error)", state)
	}
	rawCommit := "HEAD"
	if len(pos) == 3 {
		rawCommit = pos[2]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	client, err := resolvePRClient(r, *remote)
	if err != nil {
		return err
	}
	commit, err := resolveHubStatusCommit(commandContext(), r, rawCommit)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodPost, "/statuses/"+url.PathEscape(commit), map[string]string{
		"context":     ctxName,
		"state":       state,
		"description": *description,
		"target_url":  *targetURL,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	fmt.Printf("set status %s=%s on %s\n", ctxName, state, short(commit))
	return nil
}

func hubStatusField(m map[string]any, key string) string {
	normalize := func(s string) string {
		return strings.ToLower(strings.ReplaceAll(s, "_", ""))
	}
	want := normalize(key)
	for k, v := range m {
		if normalize(k) != want {
			continue
		}
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func cmdHubDiff(args []string) error {
	if len(args) == 0 {
		printCommandHelpTo(os.Stdout, "hub diff")
		return nil
	}
	if isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubDiff([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub diff")
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "share":
		if len(rest) == 1 && isHelpArg(rest[0]) {
			printCommandHelpTo(os.Stdout, "hub diff share")
			return nil
		}
		return cmdDiff(append([]string{"--share"}, rest...))
	default:
		printCommandHelpTo(os.Stderr, "hub diff")
		return fmt.Errorf("unknown hub diff subcommand %q (expected share)", sub)
	}
}
