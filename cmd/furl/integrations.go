package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const (
	linearAPIKeysURL = "https://linear.app/settings/api"
	linearAPIBaseURL = "https://linear.app"
)

// --- Linear CLI (`furl hub linear <setup|status|rm>`) ---

func cmdHubLinear(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubLinear([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub linear")
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "setup", "set":
		return runHubLinearSetup(rest, os.Stdin, os.Stdout, os.Stderr)
	case "status", "view", "get":
		return runHubLinearStatus(rest, os.Stdout)
	case "rm", "remove", "delete":
		return runHubLinearDelete(rest, os.Stdout)
	default:
		printCommandHelpTo(os.Stderr, "hub linear")
		return fmt.Errorf("unknown hub linear subcommand %q (expected setup, status, or rm)", sub)
	}
}

func runHubLinearSetup(args []string, in io.Reader, out, errOut io.Writer) error {
	fs := newFlagSet("hub linear setup")
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL (auto-detected from repo remote or credentials)")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token (default: FURL_HUB_TOKEN or saved credentials)")
	apiKeyFlag := fs.String("api-key", "", "Linear personal API key (default: LINEAR_API_KEY env var; auto-discovers workspace and teams)")
	clearKey := fs.Bool("clear-key", false, "remove any stored Linear API key (keep autolinks only)")
	workspaceFlag := fs.String("workspace", "", "Linear workspace slug (auto-discovered when --api-key is provided)")
	teamsFlag := fs.String("teams", "", "comma-separated Linear team keys, e.g. ENG,OPS (auto-discovered when --api-key is provided)")
	noAttach := fs.Bool("no-attach", false, "do not attach PR links to Linear issues")
	noOpen := fs.Bool("no-open", false, "do not move issues to In Review when a PR opens")
	noMerge := fs.Bool("no-merge", false, "do not move issues to Done when a PR merges")
	onlyClosing := fs.Bool("only-closing", false, "only transition to Done on closing keywords (closes/fixes/resolves)")
	noBrowser := fs.Bool("no-browser", false, "do not open the Linear API keys page in your browser when prompting")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub linear setup takes no positional arguments (got %q)", pos[0])
	}
	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: true,
	})
	if err != nil {
		return err
	}

	apiKey := strings.TrimSpace(*apiKeyFlag)
	if apiKey == "" && !*clearKey {
		apiKey = strings.TrimSpace(os.Getenv("LINEAR_API_KEY"))
	}
	workspace := strings.TrimSpace(*workspaceFlag)
	var teamKeys []string
	for _, part := range strings.Split(*teamsFlag, ",") {
		if k := strings.TrimSpace(part); k != "" {
			teamKeys = append(teamKeys, k)
		}
	}
	// If neither an API key nor a workspace slug was supplied and stdin is an
	// interactive terminal, offer a 1-keypress browser jump to Linear's API keys
	// page and read the pasted key with local echo disabled.
	reqCtx := context.Background()
	if apiKey == "" && workspace == "" && !*clearKey && in == os.Stdin && isTerminal(os.Stdin) {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		key, perr := promptLinearAPIKey(ctx, in, errOut, *noBrowser, openBrowserForBase, func(rctx context.Context) (string, error) {
			return readTerminalPasswordContext(rctx, os.Stdin)
		})
		if perr != nil {
			return perr
		}
		apiKey = key
		reqCtx = ctx
	}
	if apiKey == "" && workspace == "" && !*clearKey {
		return fmt.Errorf("provide --api-key (or LINEAR_API_KEY) for auto-discovery, or --workspace <slug> --teams <ENG,OPS> for autolinks-only")
	}

	autoAttach := !*noAttach
	transitionOpen := !*noOpen
	transitionMerge := !*noMerge
	onlyClosingVal := *onlyClosing
	payload := map[string]any{
		"workspace_slug":      workspace,
		"team_keys":           teamKeys,
		"api_key":             apiKey,
		"clear_api_key":       *clearKey,
		"auto_attach_pr":      autoAttach,
		"transition_on_open":  transitionOpen,
		"transition_on_merge": transitionMerge,
		"only_closing_words":  onlyClosingVal,
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     reqCtx,
	}
	endpoint := fmt.Sprintf("/api/v1/repos/%s/%s/integrations/linear", url.PathEscape(target.Owner), url.PathEscape(target.Repo))
	raw, err := client.do(http.MethodPut, endpoint, payload)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Fprintln(out, string(raw))
		return nil
	}
	var resp struct {
		WorkspaceSlug     string   `json:"workspace_slug"`
		TeamKeys          []string `json:"team_keys"`
		HasAPIKey         bool     `json:"has_api_key"`
		AutoAttachPR      bool     `json:"auto_attach_pr"`
		TransitionOnOpen  bool     `json:"transition_on_open"`
		TransitionOnMerge bool     `json:"transition_on_merge"`
		OnlyClosingWords  bool     `json:"only_closing_words"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	fmt.Fprintf(out, "configured Linear integration for %s\n", target.repoLabel())
	fmt.Fprintf(out, "  workspace: %s\n", resp.WorkspaceSlug)
	fmt.Fprintf(out, "  teams: %s\n", strings.Join(resp.TeamKeys, ", "))
	if resp.HasAPIKey {
		fmt.Fprintln(out, "  mode: API key verified (autolinks + PR sync)")
	} else {
		fmt.Fprintln(out, "  mode: autolinks only")
	}
	fmt.Fprintf(out, "  sync: attach_pr=%v open_in_review=%v merge_done=%v only_closing=%v\n",
		resp.AutoAttachPR, resp.TransitionOnOpen, resp.TransitionOnMerge, resp.OnlyClosingWords)
	return nil
}

// readSingleLineUnbuffered reads one byte at a time until '\n' or EOF so
// type-ahead bytes after the Enter keypress are never consumed and discarded
// by an intermediate bufio.Reader.
func readSingleLineUnbuffered(in io.Reader) (string, error) {
	var buf [1]byte
	var b strings.Builder
	for {
		n, err := in.Read(buf[:])
		if n > 0 {
			b.WriteByte(buf[0])
			if buf[0] == '\n' {
				return b.String(), nil
			}
		}
		if err != nil {
			return b.String(), err
		}
	}
}

// promptLinearAPIKey guides an interactive TTY user to create/paste a Linear
// Personal API key. Unless noBrowser is set, it shows a `gh`-style prompt
// ("Press Enter to open https://linear.app/settings/api in your browser..."),
// opens the page on Enter, and then reads the pasted key via readSecretFn
// (echo-free). Ctrl-C (ctx cancellation) or Ctrl-D (EOF) aborts cleanly at
// either prompt without launching the browser or leaving echo disabled.
func promptLinearAPIKey(
	ctx context.Context,
	in io.Reader,
	errOut io.Writer,
	noBrowser bool,
	openFn func(rawURL, expectedBaseURL string) error,
	readSecretFn func(context.Context) (string, error),
) (string, error) {
	if !noBrowser {
		fmt.Fprintln(errOut, "No LINEAR_API_KEY found.")
		fmt.Fprintf(errOut, "Press Enter to open %s in your browser (or Ctrl-C to cancel)... ", linearAPIKeysURL)
		type readRes struct {
			line string
			err  error
		}
		ch := make(chan readRes, 1)
		go func() {
			line, err := readSingleLineUnbuffered(in)
			ch <- readRes{line: line, err: err}
		}()
		select {
		case <-ctx.Done():
			fmt.Fprintln(errOut)
			return "", ctx.Err()
		case res := <-ch:
			if res.err != nil && res.line == "" {
				fmt.Fprintln(errOut)
				return "", fmt.Errorf("linear setup cancelled")
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if openFn != nil {
			if err := openFn(linearAPIKeysURL, linearAPIBaseURL); err != nil {
				fmt.Fprintf(errOut, "Could not open browser automatically. Open %s in your browser.\n", linearAPIKeysURL)
			}
		}
	} else {
		fmt.Fprintf(errOut, "Create a Linear API key at %s\n", linearAPIKeysURL)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fmt.Fprint(errOut, "Linear API key (lin_api_...): ")
	// Call readSecretFn synchronously so terminal ECHO restoration inside
	// readTerminalPasswordContext completes before promptLinearAPIKey returns.
	secret, err := readSecretFn(ctx)
	fmt.Fprintln(errOut)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("linear setup cancelled: %w", err)
	}
	key := strings.TrimSpace(secret)
	if key == "" {
		return "", fmt.Errorf("Linear API key or --workspace/--teams is required")
	}
	return key, nil
}

func runHubLinearStatus(args []string, out io.Writer) error {
	fs := newFlagSet("hub linear status")
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub linear status takes no positional arguments (got %q)", pos[0])
	}
	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: true,
	})
	if err != nil {
		return err
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     context.Background(),
	}
	endpoint := fmt.Sprintf("/api/v1/repos/%s/%s/integrations/linear", url.PathEscape(target.Owner), url.PathEscape(target.Repo))
	raw, err := client.do(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Fprintln(out, string(raw))
		return nil
	}
	var resp struct {
		Configured        bool     `json:"configured"`
		WorkspaceSlug     string   `json:"workspace_slug"`
		TeamKeys          []string `json:"team_keys"`
		HasAPIKey         bool     `json:"has_api_key"`
		AutoAttachPR      bool     `json:"auto_attach_pr"`
		TransitionOnOpen  bool     `json:"transition_on_open"`
		TransitionOnMerge bool     `json:"transition_on_merge"`
		OnlyClosingWords  bool     `json:"only_closing_words"`
		LastSyncStatus    string   `json:"last_sync_status"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	if !resp.Configured {
		fmt.Fprintf(out, "Linear is not configured for %s\n", target.repoLabel())
		return nil
	}
	fmt.Fprintf(out, "Linear for %s\n", target.repoLabel())
	fmt.Fprintf(out, "  workspace: %s\n", resp.WorkspaceSlug)
	fmt.Fprintf(out, "  teams: %s\n", strings.Join(resp.TeamKeys, ", "))
	fmt.Fprintf(out, "  api_key: %v\n", resp.HasAPIKey)
	fmt.Fprintf(out, "  sync: attach_pr=%v open_in_review=%v merge_done=%v only_closing=%v\n",
		resp.AutoAttachPR, resp.TransitionOnOpen, resp.TransitionOnMerge, resp.OnlyClosingWords)
	if resp.LastSyncStatus != "" {
		fmt.Fprintf(out, "  last_sync: %s\n", resp.LastSyncStatus)
	}
	return nil
}

func runHubLinearDelete(args []string, out io.Writer) error {
	fs := newFlagSet("hub linear rm")
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub linear rm takes no positional arguments (got %q)", pos[0])
	}
	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: true,
	})
	if err != nil {
		return err
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     context.Background(),
	}
	endpoint := fmt.Sprintf("/api/v1/repos/%s/%s/integrations/linear", url.PathEscape(target.Owner), url.PathEscape(target.Repo))
	if _, err := client.do(http.MethodDelete, endpoint, nil); err != nil {
		return err
	}
	return writeHubCIResult(out, *asJSON, map[string]any{"removed": true, "repo": target.repoLabel()}, func(w io.Writer) {
		fmt.Fprintf(w, "removed Linear integration for %s\n", target.repoLabel())
	})
}

// --- Slack & Webhook CLI (`furl hub slack|webhook <setup|ls|test|rm>`) ---

func cmdHubSlack(args []string) error {
	return cmdHubNotifyIntegration("slack", "hub slack", args)
}

func cmdHubWebhook(args []string) error {
	return cmdHubNotifyIntegration("webhook", "hub webhook", args)
}

func cmdHubNotifyIntegration(kind, helpKey string, args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubNotifyIntegration(kind, helpKey, []string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, helpKey)
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "setup", "add":
		return runHubNotifySetup(kind, helpKey+" setup", rest, os.Stdout)
	case "ls", "list":
		return runHubIntegrationList(kind, helpKey+" ls", rest, os.Stdout)
	case "test":
		return runHubIntegrationTest(helpKey+" test", rest, os.Stdout)
	case "rm", "remove", "delete":
		return runHubIntegrationDelete(helpKey+" rm", rest, os.Stdout)
	default:
		printCommandHelpTo(os.Stderr, helpKey)
		return fmt.Errorf("unknown %s subcommand %q (expected setup, ls, test, or rm)", helpKey, sub)
	}
}

func runHubNotifySetup(kind, cmdName string, args []string, out io.Writer) error {
	fs := newFlagSet(cmdName)
	urlHelp := "destination HTTPS webhook URL (required)"
	if kind == "slack" {
		urlHelp = "optional Slack Incoming Webhook URL (omit to use 1-click Slack OAuth channel picker)"
	}
	targetURLFlag := fs.String("url", "", urlHelp)
	nameFlag := fs.String("name", "", "optional friendly name (e.g. #eng-alerts)")
	var secretFlag *string
	var noBrowserFlag *bool
	if kind == "webhook" {
		secretFlag = fs.String("secret", "", "optional HMAC-SHA256 signing secret (or FURL_WEBHOOK_SECRET)")
	}
	if kind == "slack" {
		noBrowserFlag = fs.Bool("no-browser", false, "do not open the Slack channel picker automatically in your browser")
	}
	eventsFlag := fs.String("events", "push,pull_request,pull_request_comment,commit_status", "comma-separated event types")
	branchFlag := fs.String("branch", "", "optional branch filter glob (e.g. main or release/*)")
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token")
	noTest := fs.Bool("no-test", false, "skip sending a live test event after registration")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("%s takes no positional arguments (got %q)", cmdName, pos[0])
	}
	destURL := strings.TrimSpace(*targetURLFlag)
	if destURL == "" && kind != "slack" {
		return fmt.Errorf("--url <https://...> is required")
	}
	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: true,
	})
	if err != nil {
		return err
	}
	var events []string
	for _, ev := range strings.Split(*eventsFlag, ",") {
		if trimmed := strings.TrimSpace(ev); trimmed != "" {
			events = append(events, trimmed)
		}
	}
	if destURL == "" && kind == "slack" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		noBrowser := noBrowserFlag != nil && *noBrowserFlag
		return runHubSlackOAuthSetup(
			ctx, target,
			strings.TrimSpace(*nameFlag), events, strings.TrimSpace(*branchFlag),
			!*noTest, noBrowser, *asJSON,
			os.Stdin, out, os.Stderr, isTerminal(os.Stdin), openBrowserForBase,
		)
	}
	secret := ""
	if secretFlag != nil {
		secret = strings.TrimSpace(*secretFlag)
	}
	if kind == "webhook" && secret == "" {
		secret = strings.TrimSpace(os.Getenv("FURL_WEBHOOK_SECRET"))
	}
	createBody := map[string]any{
		"kind":          kind,
		"name":          strings.TrimSpace(*nameFlag),
		"target_url":    destURL,
		"events":        events,
		"branch_filter": strings.TrimSpace(*branchFlag),
	}
	if kind == "webhook" && secret != "" {
		createBody["secret"] = secret
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     context.Background(),
	}
	integrationsPath := fmt.Sprintf("/api/v1/repos/%s/%s/integrations", url.PathEscape(target.Owner), url.PathEscape(target.Repo))
	raw, err := client.do(http.MethodPost, integrationsPath, createBody)
	if err != nil {
		return err
	}
	var created struct {
		ID           string   `json:"id"`
		Kind         string   `json:"kind"`
		Name         string   `json:"name"`
		TargetURL    string   `json:"target_url"`
		Events       []string `json:"events"`
		BranchFilter string   `json:"branch_filter"`
		HasSecret    bool     `json:"has_secret"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || strings.TrimSpace(created.ID) == "" {
		return fmt.Errorf("Hub integration response missing id: %s", strings.TrimSpace(string(raw)))
	}

	var testDelivery map[string]any
	if !*noTest {
		testRaw, terr := client.do(http.MethodPost, integrationsPath+"/"+url.PathEscape(created.ID)+"/test", nil)
		if terr != nil {
			return fmt.Errorf("integration created (%s) but test delivery failed: %w", created.ID, terr)
		}
		var del struct {
			ID         string `json:"id"`
			StatusCode int    `json:"status_code"`
			ErrorText  string `json:"error_text"`
			DurationMS int64  `json:"duration_ms"`
		}
		if err := json.Unmarshal(testRaw, &del); err != nil {
			return fmt.Errorf("decode test delivery response: %w", err)
		}
		if del.ErrorText != "" {
			return fmt.Errorf("integration created (%s) but test delivery failed: %s", created.ID, del.ErrorText)
		}
		if del.StatusCode <= 0 || del.StatusCode >= 400 {
			return fmt.Errorf("integration created (%s) but test delivery failed with HTTP %d", created.ID, del.StatusCode)
		}
		testDelivery = map[string]any{
			"id":          del.ID,
			"status_code": del.StatusCode,
			"duration_ms": del.DurationMS,
		}
	}

	summary := map[string]any{
		"repo":          target.repoLabel(),
		"id":            created.ID,
		"kind":          created.Kind,
		"name":          created.Name,
		"target_url":    created.TargetURL,
		"events":        created.Events,
		"branch_filter": created.BranchFilter,
		"has_secret":    created.HasSecret,
		"test_delivery": testDelivery,
	}
	return writeHubCIResult(out, *asJSON, summary, func(w io.Writer) {
		fmt.Fprintf(w, "configured %s integration for %s\n", created.Kind, target.repoLabel())
		fmt.Fprintf(w, "  id: %s\n", created.ID)
		if created.Name != "" {
			fmt.Fprintf(w, "  name: %s\n", created.Name)
		}
		fmt.Fprintf(w, "  target: %s\n", created.TargetURL)
		fmt.Fprintf(w, "  events: %s\n", strings.Join(created.Events, ", "))
		if created.BranchFilter != "" {
			fmt.Fprintf(w, "  branch: %s\n", created.BranchFilter)
		}
		if testDelivery != nil {
			fmt.Fprintf(w, "test delivery sent (HTTP %v in %vms)\n", testDelivery["status_code"], testDelivery["duration_ms"])
		} else {
			fmt.Fprintln(w, "test delivery skipped (--no-test)")
		}
	})
}

func runHubSlackOAuthSetup(
	ctx context.Context,
	target hubCITarget,
	name string,
	events []string,
	branchFilter string,
	sendTest, noBrowser, asJSON bool,
	in io.Reader,
	out, errOut io.Writer,
	interactive bool,
	openFn func(rawURL, expectedBaseURL string) error,
) error {
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     ctx,
	}
	startPath := fmt.Sprintf("/api/v1/repos/%s/%s/integrations/slack/oauth/start", url.PathEscape(target.Owner), url.PathEscape(target.Repo))
	raw, err := client.do(http.MethodPost, startPath, map[string]any{
		"name":          name,
		"events":        events,
		"branch_filter": branchFilter,
		"send_test":     sendTest,
	})
	if err != nil {
		return err
	}
	var started struct {
		OAuthEnabled bool   `json:"oauth_enabled"`
		FlowID       string `json:"flow_id"`
		AuthorizeURL string `json:"authorize_url"`
		ExpiresIn    int    `json:"expires_in"`
		Interval     int    `json:"interval"`
	}
	if err := json.Unmarshal(raw, &started); err != nil {
		return fmt.Errorf("decode Slack OAuth start response: %w", err)
	}
	if !started.OAuthEnabled {
		return fmt.Errorf("Slack OAuth is not configured on %s; pass --url <https://hooks.slack.com/services/...> instead", target.BaseURL)
	}
	if strings.TrimSpace(started.FlowID) == "" || strings.TrimSpace(started.AuthorizeURL) == "" {
		return fmt.Errorf("Hub Slack OAuth start response missing flow_id or authorize_url")
	}
	safeAuthURL, err := validateBrowserURL(started.AuthorizeURL, target.BaseURL)
	if err != nil {
		return fmt.Errorf("Hub returned invalid Slack authorize_url: %w", err)
	}

	if !noBrowser && interactive {
		fmt.Fprintf(errOut, "Press Enter to open Slack channel picker (%s) in your browser (or Ctrl-C to cancel)... ", safeAuthURL)
		type readRes struct {
			line string
			err  error
		}
		ch := make(chan readRes, 1)
		go func() {
			line, rerr := readSingleLineUnbuffered(in)
			ch <- readRes{line: line, err: rerr}
		}()
		select {
		case <-ctx.Done():
			fmt.Fprintln(errOut)
			return ctx.Err()
		case res := <-ch:
			if res.err != nil && res.line == "" {
				fmt.Fprintln(errOut)
				return fmt.Errorf("Slack setup cancelled")
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if openFn == nil || openFn(safeAuthURL, target.BaseURL) != nil {
			fmt.Fprintf(errOut, "Could not open browser automatically. Open %s in your browser.\n", safeAuthURL)
		}
		fmt.Fprintln(errOut, "Waiting for Slack channel selection...")
	} else {
		fmt.Fprintf(errOut, "Open %s in your browser to pick a Slack channel.\nWaiting for Slack channel selection...\n", safeAuthURL)
	}

	interval := time.Duration(started.Interval) * time.Second
	if interval <= 0 {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(time.Duration(started.ExpiresIn) * time.Second)
	if started.ExpiresIn <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}
	pollPath := fmt.Sprintf("/api/v1/repos/%s/%s/integrations/slack/oauth/poll/%s",
		url.PathEscape(target.Owner), url.PathEscape(target.Repo), url.PathEscape(started.FlowID))

	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("Slack OAuth timed out; run `furl hub slack setup` again")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		pollRaw, perr := client.do(http.MethodGet, pollPath, nil)
		if perr != nil {
			return perr
		}
		var polled struct {
			Status        string   `json:"status"`
			IntegrationID string   `json:"integration_id"`
			Channel       string   `json:"channel"`
			Team          string   `json:"team"`
			Events        []string `json:"events"`
			BranchFilter  string   `json:"branch_filter"`
			Error         string   `json:"error"`
		}
		if err := json.Unmarshal(pollRaw, &polled); err != nil {
			return fmt.Errorf("decode Slack OAuth poll response: %w", err)
		}
		switch polled.Status {
		case "pending":
			continue
		case "completed":
			summary := map[string]any{
				"repo":          target.repoLabel(),
				"id":            polled.IntegrationID,
				"kind":          "slack",
				"channel":       polled.Channel,
				"team":          polled.Team,
				"events":        polled.Events,
				"branch_filter": polled.BranchFilter,
			}
			return writeHubCIResult(out, asJSON, summary, func(w io.Writer) {
				fmt.Fprintf(w, "configured slack integration for %s\n", target.repoLabel())
				fmt.Fprintf(w, "  id: %s\n", polled.IntegrationID)
				if polled.Channel != "" {
					if polled.Team != "" {
						fmt.Fprintf(w, "  channel: %s (%s)\n", polled.Channel, polled.Team)
					} else {
						fmt.Fprintf(w, "  channel: %s\n", polled.Channel)
					}
				}
				fmt.Fprintf(w, "  events: %s\n", strings.Join(polled.Events, ", "))
				if polled.BranchFilter != "" {
					fmt.Fprintf(w, "  branch: %s\n", polled.BranchFilter)
				}
			})
		case "expired":
			return fmt.Errorf("Slack OAuth link expired; run `furl hub slack setup` again")
		case "failed":
			msg := strings.TrimSpace(polled.Error)
			if msg == "" {
				msg = "authorization failed"
			}
			return fmt.Errorf("Slack OAuth failed: %s", msg)
		default:
			return fmt.Errorf("unexpected Slack OAuth status %q", polled.Status)
		}
	}
}

func runHubIntegrationList(kindFilter, cmdName string, args []string, out io.Writer) error {
	fs := newFlagSet(cmdName)
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("%s takes no positional arguments (got %q)", cmdName, pos[0])
	}
	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: true,
	})
	if err != nil {
		return err
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     context.Background(),
	}
	integrationsPath := fmt.Sprintf("/api/v1/repos/%s/%s/integrations", url.PathEscape(target.Owner), url.PathEscape(target.Repo))
	raw, err := client.do(http.MethodGet, integrationsPath, nil)
	if err != nil {
		return err
	}
	var resp struct {
		Integrations []struct {
			ID           string   `json:"id"`
			Kind         string   `json:"kind"`
			Name         string   `json:"name"`
			TargetURL    string   `json:"target_url"`
			Events       []string `json:"events"`
			BranchFilter string   `json:"branch_filter"`
			Enabled      bool     `json:"enabled"`
		} `json:"integrations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	filtered := resp.Integrations[:0]
	for _, in := range resp.Integrations {
		if kindFilter != "" && in.Kind != kindFilter {
			continue
		}
		filtered = append(filtered, in)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"integrations": filtered})
	}
	if len(filtered) == 0 {
		fmt.Fprintf(out, "no %s integrations configured for %s\n", kindFilter, target.repoLabel())
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tKIND\tNAME\tENABLED\tTARGET\tEVENTS")
	for _, in := range filtered {
		state := "enabled"
		if !in.Enabled {
			state = "disabled"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", in.ID, in.Kind, in.Name, state, in.TargetURL, strings.Join(in.Events, ","))
	}
	return tw.Flush()
}

func runHubIntegrationTest(cmdName string, args []string, out io.Writer) error {
	fs := newFlagSet(cmdName)
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: furl %s <integration-id>", cmdName)
	}
	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: true,
	})
	if err != nil {
		return err
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     context.Background(),
	}
	id := strings.TrimSpace(pos[0])
	endpoint := fmt.Sprintf("/api/v1/repos/%s/%s/integrations/%s/test", url.PathEscape(target.Owner), url.PathEscape(target.Repo), url.PathEscape(id))
	raw, err := client.do(http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Fprintln(out, string(raw))
		return nil
	}
	var del struct {
		StatusCode int    `json:"status_code"`
		ErrorText  string `json:"error_text"`
		DurationMS int64  `json:"duration_ms"`
	}
	if err := json.Unmarshal(raw, &del); err != nil {
		return err
	}
	if del.ErrorText != "" {
		return fmt.Errorf("test delivery failed: %s", del.ErrorText)
	}
	if del.StatusCode <= 0 || del.StatusCode >= 400 {
		return fmt.Errorf("test delivery failed with HTTP %d", del.StatusCode)
	}
	fmt.Fprintf(out, "test delivery sent for %s (HTTP %d in %dms)\n", id, del.StatusCode, del.DurationMS)
	return nil
}

func runHubIntegrationDelete(cmdName string, args []string, out io.Writer) error {
	fs := newFlagSet(cmdName)
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: furl %s <integration-id>", cmdName)
	}
	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: true,
	})
	if err != nil {
		return err
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     context.Background(),
	}
	id := strings.TrimSpace(pos[0])
	endpoint := fmt.Sprintf("/api/v1/repos/%s/%s/integrations/%s", url.PathEscape(target.Owner), url.PathEscape(target.Repo), url.PathEscape(id))
	if _, err := client.do(http.MethodDelete, endpoint, nil); err != nil {
		return err
	}
	return writeHubCIResult(out, *asJSON, map[string]any{"removed": true, "id": id}, func(w io.Writer) {
		fmt.Fprintf(w, "removed integration %s from %s\n", id, target.repoLabel())
	})
}
