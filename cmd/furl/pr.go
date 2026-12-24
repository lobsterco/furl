package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/repo"
	"github.com/lobsterco/furl/pkg/store"
)

type prClient struct {
	baseURL string
	owner   string
	repo    string
	token   string
	http    *http.Client
	ctx     context.Context
}

func resolvePRClient(r *repo.Repo, remoteName string) (*prClient, error) {
	if r == nil || r.Cfg == nil {
		return nil, fmt.Errorf("no repository configuration loaded")
	}
	rc, _, ok := lookupRemoteConfig(r, remoteName)
	if !ok {
		if strings.TrimSpace(remoteName) != "" {
			return nil, fmt.Errorf("unknown remote %q (run `furl remote` to list remotes)", remoteName)
		}
		// Distinguish between no remotes at all, multiple Hub remotes, and raw bucket remotes.
		var hubNames []string
		for n, c := range r.Cfg.Remotes {
			if store.IsHubURI(c.URI) {
				hubNames = append(hubNames, n)
			}
		}
		if len(hubNames) > 1 {
			sort.Strings(hubNames)
			return nil, fmt.Errorf("multiple Hub remotes configured (%s); pass --remote <name>", strings.Join(hubNames, ", "))
		}
		if def, defName, found := r.Cfg.LookupRemote(""); found && def.URI != "" {
			return nil, fmt.Errorf("pull requests require a furl Hub remote (remote %q points to %s); for raw buckets use `furl merge <branch>` or `furl diff --share`", defName, def.URI)
		}
		return nil, fmt.Errorf("no remote configured (run `furl remote add origin <hub-url>`)")
	}
	if !store.IsHubURI(rc.URI) {
		return nil, fmt.Errorf("pull requests require a furl Hub remote (remote %q points to %s); for raw buckets use `furl merge <branch>` or `furl diff --share`", remoteNameOrDefault(remoteName), rc.URI)
	}
	ref, err := store.ParseHubURI(rc.URI)
	if err != nil {
		return nil, err
	}
	return &prClient{
		baseURL: ref.BaseURL,
		owner:   ref.Owner,
		repo:    ref.Repo,
		token:   furlconfig.LookupHubToken(ref.BaseURL),
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     commandContext(),
	}, nil
}

func remoteNameOrDefault(name string) string {
	if strings.TrimSpace(name) == "" {
		return "default"
	}
	return name
}

// lookupRemoteConfig resolves the requested remote, or the default remote when
// name is empty, falling back to the sole configured Hub remote if the default
// remote is not a Hub.
func lookupRemoteConfig(r *repo.Repo, name string) (remoteCfg workspace.RemoteConfig, resolved string, ok bool) {
	if strings.TrimSpace(name) != "" {
		c, canonical, found := r.Cfg.LookupRemote(name)
		return c, canonical, found
	}
	if c, canonical, found := r.Cfg.LookupRemote(""); found && store.IsHubURI(c.URI) {
		return c, canonical, true
	}
	var names []string
	for n := range r.Cfg.Remotes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := r.Cfg.Remotes[n]
		if store.IsHubURI(c.URI) {
			if resolved != "" {
				return workspace.RemoteConfig{}, "", false
			}
			remoteCfg = c
			resolved = n
		}
	}
	if resolved == "" {
		return workspace.RemoteConfig{}, "", false
	}
	return remoteCfg, resolved, true
}

func (c *prClient) url(path string) string {
	return fmt.Sprintf("%s/api/v1/repos/%s/%s%s", c.baseURL, url.PathEscape(c.owner), url.PathEscape(c.repo), path)
}

func (c *prClient) do(method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(c.ctx, method, c.url(path), rd)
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

type prRecord struct {
	ID             string     `json:"id"`
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	Author         string     `json:"author"`
	HeadBranch     string     `json:"head_branch"`
	BaseBranch     string     `json:"base_branch"`
	HeadSnapshot   string     `json:"head_snapshot"`
	BaseSnapshot   string     `json:"base_snapshot"`
	State          string     `json:"state"`
	MergedSnapshot string     `json:"merged_snapshot,omitempty"`
	MergedBy       string     `json:"merged_by,omitempty"`
	MergedAt       *time.Time `json:"merged_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

type prCommentRecord struct {
	ID         string    `json:"id"`
	PRID       string    `json:"pr_id"`
	Author     string    `json:"author"`
	Body       string    `json:"body"`
	FilePath   string    `json:"file_path,omitempty"`
	AnchorKind string    `json:"anchor_kind,omitempty"`
	Side       string    `json:"side,omitempty"`
	LineStart  int       `json:"line_start,omitempty"`
	LineEnd    int       `json:"line_end,omitempty"`
	Quote      string    `json:"quote,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type prViewRecord struct {
	ID             string            `json:"id"`
	Number         int               `json:"number"`
	Title          string            `json:"title"`
	Body           string            `json:"body"`
	Author         string            `json:"author"`
	HeadBranch     string            `json:"head_branch"`
	BaseBranch     string            `json:"base_branch"`
	HeadSnapshot   string            `json:"head_snapshot"`
	BaseSnapshot   string            `json:"base_snapshot"`
	State          string            `json:"state"`
	MergedSnapshot string            `json:"merged_snapshot,omitempty"`
	MergedBy       string            `json:"merged_by,omitempty"`
	MergedAt       *time.Time        `json:"merged_at,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	Comments       []prCommentRecord `json:"comments"`
	MergeStatus    string            `json:"merge_status,omitempty"`
	URL            string            `json:"url"`
}

func printJSONData(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cmdPr(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdPr([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "pr")
		return nil
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest := args[0], normalizeSubcommandHelp(args[1:])
		switch sub {
		case "ls", "list":
			return cmdPrList(rest)
		case "create":
			return cmdPrCreate(rest)
		case "edit":
			return cmdPrEdit(rest)
		case "view", "show":
			return cmdPrView(rest)
		case "comment":
			return cmdPrComment(rest)
		case "review":
			return cmdPrReview(rest)
		case "reviews":
			return cmdPrReviews(rest)
		case "merge":
			return cmdPrMerge(rest)
		case "close":
			return cmdPrClose(rest)
		case "reopen":
			return cmdPrReopen(rest)
		default:
			printCommandHelpTo(os.Stderr, "pr")
			return fmt.Errorf("unknown pr subcommand %q (expected ls, create, edit, view, comment, review, reviews, merge, close, or reopen)", sub)
		}
	}
	return cmdPrList(args)
}

func cmdPrList(args []string) error {
	fs := newFlagSet("pr ls")
	state := fs.String("state", "open", "filter by state: open, merged, closed, or all")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("pr list takes no positional arguments (got %q)", pos[0])
	}
	switch *state {
	case "open", "merged", "closed", "all":
	default:
		return fmt.Errorf("invalid --state %q (want open, merged, closed, or all)", *state)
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
	data, err := client.do(http.MethodGet, "/pulls?state="+url.QueryEscape(*state), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Pulls []prRecord `json:"pulls"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if len(out.Pulls) == 0 {
		fmt.Printf("no %s pull requests\n", *state)
		return nil
	}
	for _, pr := range out.Pulls {
		fmt.Printf("#%d  %-7s  %s  %s -> %s", pr.Number, pr.State, pr.Title, pr.HeadBranch, pr.BaseBranch)
		if pr.Author != "" {
			fmt.Printf("  (%s)", pr.Author)
		}
		fmt.Println()
	}
	return nil
}

func cmdPrCreate(args []string) error {
	fs := newFlagSet("pr create")
	var title string
	stringFlag(fs, &title, "t", "title", "", "pull request title")
	body := fs.String("body", "", "pull request description")
	head := fs.String("head", "", "head branch (default: current branch)")
	base := fs.String("base", "", "base branch (default: tracked stack parent, else main)")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("pr create takes no positional arguments (got %q)", pos[0])
	}
	baseExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "base" {
			baseExplicit = true
		}
	})
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("pr create requires --title")
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	headBranch := strings.TrimSpace(*head)
	if headBranch == "" {
		headBranch = strings.TrimSpace(r.Info.Branch)
	}
	if headBranch == "" {
		return fmt.Errorf("detached HEAD: pass --head <branch>")
	}
	baseBranch := strings.TrimSpace(*base)
	baseFromStack := false
	if !baseExplicit || baseBranch == "" {
		if parent := strings.TrimSpace(r.BranchParent(headBranch)); parent != "" && parent != headBranch {
			baseBranch = parent
			baseFromStack = true
		} else {
			baseBranch = "main"
		}
	}
	client, err := resolvePRClient(r, *remote)
	if err != nil {
		return err
	}
	data, err := client.do(http.MethodPost, "/pulls", map[string]string{
		"title":       title,
		"body":        *body,
		"head_branch": headBranch,
		"base_branch": baseBranch,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if baseFromStack && !*asJSON {
		fmt.Printf("base: %s (from local stack)\n", baseBranch)
	}
	fmt.Printf("opened pull request #%d: %s\n", out.Number, out.Title)
	if out.URL != "" {
		fmt.Println(out.URL)
	}
	return nil
}

func cmdPrEdit(args []string) error {
	fs := newFlagSet("pr edit")
	title := fs.String("title", "", "new pull request title")
	body := fs.String("body", "", "new pull request description")
	base := fs.String("base", "", "new base branch")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("pr edit requires <number>")
	}
	num, err := parsePRNumber(pos[0])
	if err != nil {
		return err
	}
	payload := map[string]string{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "title":
			payload["title"] = strings.TrimSpace(*title)
		case "body":
			payload["body"] = strings.TrimSpace(*body)
		case "base":
			payload["base_branch"] = strings.TrimSpace(*base)
		}
	})
	if len(payload) == 0 {
		return fmt.Errorf("pr edit requires at least one of --title, --body, or --base")
	}
	if v, ok := payload["title"]; ok && v == "" {
		return fmt.Errorf("--title cannot be empty")
	}
	if v, ok := payload["base_branch"]; ok && v == "" {
		return fmt.Errorf("--base cannot be empty")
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
	data, err := client.do(http.MethodPatch, fmt.Sprintf("/pulls/%d", num), payload)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Number     int    `json:"number"`
		Title      string `json:"title"`
		BaseBranch string `json:"base_branch"`
	}
	_ = json.Unmarshal(data, &out)
	if out.Number == 0 {
		out.Number = num
	}
	if out.BaseBranch != "" {
		fmt.Printf("updated pull request #%d (base: %s)\n", out.Number, out.BaseBranch)
	} else {
		fmt.Printf("updated pull request #%d\n", out.Number)
	}
	return nil
}

func parsePRNumber(raw string) (int, error) {
	num, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
	if err != nil || num <= 0 {
		return 0, fmt.Errorf("invalid pull request number %q", raw)
	}
	return num, nil
}

func cmdPrView(args []string) error {
	fs := newFlagSet("pr view")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("pr view requires <number>")
	}
	num, err := parsePRNumber(pos[0])
	if err != nil {
		return err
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
	data, err := client.do(http.MethodGet, fmt.Sprintf("/pulls/%d", num), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var pr prViewRecord
	if err := json.Unmarshal(data, &pr); err != nil {
		return err
	}
	fmt.Printf("#%d %s\n", pr.Number, pr.Title)
	fmt.Printf("state: %s", pr.State)
	if pr.MergeStatus != "" {
		fmt.Printf(" (merge status: %s)", pr.MergeStatus)
	}
	fmt.Println()
	fmt.Printf("branches: %s -> %s\n", pr.HeadBranch, pr.BaseBranch)
	if pr.Author != "" {
		fmt.Printf("author: %s\n", pr.Author)
	}
	if pr.URL != "" {
		fmt.Printf("url: %s\n", pr.URL)
	}
	if strings.TrimSpace(pr.Body) != "" {
		fmt.Printf("\n%s\n", strings.TrimSpace(pr.Body))
	}
	if len(pr.Comments) > 0 {
		fmt.Println("\nComments:")
		for _, c := range pr.Comments {
			author := c.Author
			if author == "" {
				author = "unknown"
			}
			fmt.Printf("- %s: %s\n", author, c.Body)
		}
	}
	return nil
}

func cmdPrComment(args []string) error {
	fs := newFlagSet("pr comment")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return fmt.Errorf("pr comment requires <number> <body...>")
	}
	num, err := parsePRNumber(pos[0])
	if err != nil {
		return err
	}
	body := strings.TrimSpace(strings.Join(pos[1:], " "))
	if body == "" {
		return fmt.Errorf("pr comment body cannot be empty")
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
	data, err := client.do(http.MethodPost, fmt.Sprintf("/pulls/%d/comments", num), map[string]string{
		"body": body,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	fmt.Printf("commented on pull request #%d\n", num)
	return nil
}

func cmdPrReview(args []string) error {
	fs := newFlagSet("pr review")
	var approve, requestChanges, comment bool
	boolFlag(fs, &approve, "", "approve", false, "approve the pull request")
	boolFlag(fs, &requestChanges, "", "request-changes", false, "request changes on the pull request")
	boolFlag(fs, &comment, "", "comment", false, "leave a review comment")
	var message string
	stringFlag(fs, &message, "m", "message", "", "review body/message")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("pr review requires <number>")
	}
	num, err := parsePRNumber(pos[0])
	if err != nil {
		return err
	}
	choices := 0
	state := ""
	if approve {
		choices++
		state = "approved"
	}
	if requestChanges {
		choices++
		state = "changes_requested"
	}
	if comment {
		choices++
		state = "commented"
	}
	if choices != 1 {
		return fmt.Errorf("pr review requires exactly one of --approve, --request-changes, or --comment")
	}
	body := strings.TrimSpace(message)
	if state == "commented" && body == "" {
		return fmt.Errorf("pr review --comment requires -m/--message body")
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
	data, err := client.do(http.MethodPost, fmt.Sprintf("/pulls/%d/reviews", num), map[string]string{
		"state": state,
		"body":  body,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	switch state {
	case "approved":
		fmt.Printf("approved pull request #%d\n", num)
	case "changes_requested":
		fmt.Printf("requested changes on pull request #%d\n", num)
	default:
		fmt.Printf("commented on pull request #%d\n", num)
	}
	return nil
}

type prReviewRecord struct {
	ID           string    `json:"id"`
	Reviewer     string    `json:"reviewer"`
	State        string    `json:"state"`
	Body         string    `json:"body"`
	SnapshotHash string    `json:"snapshot_hash,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

func cmdPrReviews(args []string) error {
	fs := newFlagSet("pr reviews")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("pr reviews requires <number>")
	}
	num, err := parsePRNumber(pos[0])
	if err != nil {
		return err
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
	data, err := client.do(http.MethodGet, fmt.Sprintf("/pulls/%d/reviews", num), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Reviews []prReviewRecord `json:"reviews"`
		Summary struct {
			ApprovedCount         int `json:"approved_count"`
			ChangesRequestedCount int `json:"changes_requested_count"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if len(out.Reviews) == 0 {
		fmt.Printf("no reviews for pull request #%d\n", num)
		return nil
	}
	for _, rev := range out.Reviews {
		reviewer := rev.Reviewer
		if reviewer == "" {
			reviewer = "unknown"
		}
		line := fmt.Sprintf("- %s by %s", rev.State, reviewer)
		if strings.TrimSpace(rev.Body) != "" {
			line += ": " + strings.TrimSpace(rev.Body)
		}
		fmt.Println(line)
	}
	fmt.Printf("summary: %d approved, %d changes requested\n", out.Summary.ApprovedCount, out.Summary.ChangesRequestedCount)
	return nil
}

func cmdPrClose(args []string) error {
	return cmdPrSetState(args, "close", "closed")
}

func cmdPrReopen(args []string) error {
	return cmdPrSetState(args, "reopen", "reopened")
}

func cmdPrSetState(args []string, action, verb string) error {
	fs := newFlagSet("pr " + action)
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("pr %s requires <number>", action)
	}
	num, err := parsePRNumber(pos[0])
	if err != nil {
		return err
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
	data, err := client.do(http.MethodPost, fmt.Sprintf("/pulls/%d/%s", num, action), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	n := out.Number
	if n == 0 {
		n = num
	}
	fmt.Printf("%s pull request #%d\n", verb, n)
	if out.URL != "" {
		fmt.Println(out.URL)
	}
	return nil
}

func cmdPrMerge(args []string) error {
	fs := newFlagSet("pr merge")
	var deleteBranch bool
	boolFlag(fs, &deleteBranch, "", "delete-branch", false, "delete the head branch after merging")
	var yes bool
	boolFlag(fs, &yes, "y", "yes", false, "skip confirmation prompt")
	remote := fs.String("remote", "", "remote name (default: configured Hub remote)")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("pr merge requires <number>")
	}
	num, err := parsePRNumber(pos[0])
	if err != nil {
		return err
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
	if err := confirmAction(yes, fmt.Sprintf("Merge pull request #%d?", num)); err != nil {
		return err
	}
	data, err := client.do(http.MethodPost, fmt.Sprintf("/pulls/%d/merge", num), map[string]bool{
		"delete_branch": deleteBranch,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSONData(data)
	}
	var out struct {
		Number     int    `json:"number"`
		BaseBranch string `json:"base_branch"`
		State      string `json:"state"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	fmt.Printf("merged pull request #%d into %s\n", out.Number, out.BaseBranch)
	return nil
}
