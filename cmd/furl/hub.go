package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/repo"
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
	case "status":
		return cmdHubStatus(rest)
	case "diff":
		return cmdHubDiff(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub")
		return fmt.Errorf("unknown hub subcommand %q (expected login, logout, whoami, pr, repo, status, or diff)", sub)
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
		ctx:     context.Background(),
	}, nil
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
		return nil, fmt.Errorf("hub returned %s: %s", resp.Status, msg)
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
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "create", "new":
		return cmdHubRepoCreate(rest)
	case "view", "show", "get":
		return cmdHubRepoView(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub repo")
		return fmt.Errorf("unknown hub repo subcommand %q (expected create or view)", sub)
	}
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

func resolveHubStatusSnapshot(ctx context.Context, r *repo.Repo, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "HEAD"
	}
	if snap, err := r.ResolveRef(ctx, raw); err == nil && snap != "" {
		return snap, nil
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
	return "", fmt.Errorf("unknown snapshot or ref %q", raw)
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
		return fmt.Errorf("hub status ls accepts at most one snapshot ref (got extra argument %q)", pos[1])
	}
	rawSnap := "HEAD"
	if len(pos) == 1 {
		rawSnap = pos[0]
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
	snap, err := resolveHubStatusSnapshot(context.Background(), r, rawSnap)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodGet, "/statuses/"+url.PathEscape(snap), nil)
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
		fmt.Printf("no statuses for %s\n", short(snap))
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
		return fmt.Errorf("hub status set requires <context> <state> [snapshot]")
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
	rawSnap := "HEAD"
	if len(pos) == 3 {
		rawSnap = pos[2]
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
	snap, err := resolveHubStatusSnapshot(context.Background(), r, rawSnap)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodPost, "/statuses/"+url.PathEscape(snap), map[string]string{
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
	fmt.Printf("set status %s=%s on %s\n", ctxName, state, short(snap))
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
