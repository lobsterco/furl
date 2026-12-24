package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/pkg/store"
)

const (
	defaultCIRunner      = "blacksmith-4vcpu-ubuntu-2404"
	defaultMirrorRunner  = "ubuntu-latest"
	defaultCICommand     = "./scripts/ci.sh"
	githubPATCreateURL   = "https://github.com/settings/personal-access-tokens/new"
	ciWorkflowPath       = ".github/workflows/furl-ci.yml"
	mirrorWorkflowPath   = ".github/workflows/furl-mirror.yml"
	githubActionsContext = "github-actions"
)

var (
	githubRepoSegmentRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	viewNameRE          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

// execRunner abstracts `gh` CLI invocation so unit tests can mock GitHub
// without touching live repositories.
type execRunner interface {
	Run(name string, args []string, stdin string) (stdout, stderr string, err error)
}

type osExecRunner struct{}

func (osExecRunner) Run(name string, args []string, stdin string) (string, string, error) {
	ctx, cancel := context.WithTimeout(commandContext(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

var hubCIExecRunner execRunner = osExecRunner{}

func validSlugSegment(seg string) bool {
	return githubRepoSegmentRE.MatchString(seg) && !strings.Contains(seg, "..")
}

func validateHubGitHubSlug(raw string) (string, error) {
	slug := strings.TrimSpace(raw)
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || !validSlugSegment(parts[0]) || !validSlugSegment(parts[1]) {
		return "", fmt.Errorf("invalid --github %q: expected <owner/repo> using letters, digits, '.', '_' or '-'", raw)
	}
	return slug, nil
}

type hubCITarget struct {
	Owner   string
	Repo    string
	BaseURL string
	Token   string
}

type hubCITargetOptions struct {
	RepoFlag   string
	HubFlag    string
	TokenFlag  string
	RequireTok bool
}

func resolveHubCITarget(opts hubCITargetOptions) (hubCITarget, error) {
	var out hubCITarget
	var remoteBase string
	if r, err := open(); err == nil {
		defer func() { _ = r.Close() }()
		if rc, _, ok := lookupRemoteConfig(r, ""); ok && store.IsHubURI(rc.URI) {
			if ref, perr := store.ParseHubURI(rc.URI); perr == nil {
				remoteBase = ref.BaseURL
				if strings.TrimSpace(opts.RepoFlag) == "" {
					out.Owner = ref.Owner
					out.Repo = ref.Repo
				}
			}
		}
	}
	if raw := strings.TrimSpace(opts.RepoFlag); raw != "" {
		owner, repoName, err := parseHubOwnerRepo(raw)
		if err != nil {
			return out, fmt.Errorf("invalid --repo %q: %w", raw, err)
		}
		out.Owner = owner
		out.Repo = repoName
	}
	if out.Owner == "" || out.Repo == "" {
		return out, fmt.Errorf("--repo <owner/repo> is required (could not detect a furl Hub remote in the current directory)")
	}
	if !validSlugSegment(out.Owner) || !validSlugSegment(out.Repo) {
		return out, fmt.Errorf("invalid --repo %q: expected <owner/repo> using letters, digits, '.', '_' or '-'", out.Owner+"/"+out.Repo)
	}

	rawHub := strings.TrimSpace(opts.HubFlag)
	if rawHub == "" {
		if env := strings.TrimSpace(os.Getenv("FURL_HUB_URL")); env != "" {
			rawHub = env
		} else if remoteBase != "" {
			rawHub = remoteBase
		} else if detected, derr := detectHubHostFromCredentials(); derr == nil && detected != "" {
			rawHub = detected
		}
	}
	_, baseURL, err := furlconfig.NormalizeHubHost(rawHub)
	if err != nil {
		return out, err
	}
	out.BaseURL = baseURL

	if tok := strings.TrimSpace(opts.TokenFlag); tok != "" {
		out.Token = tok
	} else {
		out.Token = furlconfig.LookupHubToken(baseURL)
	}
	if opts.RequireTok && out.Token == "" {
		return out, fmt.Errorf("no furl Hub token found for %s: run `furl hub login` or pass --hub-token / FURL_HUB_TOKEN", baseURL)
	}
	return out, nil
}

func detectHubHostFromCredentials() (string, error) {
	creds, err := furlconfig.ListHubCredentials()
	if err != nil {
		return "", err
	}
	if len(creds) == 0 {
		return "", nil
	}
	if cred, ok := creds["hub.furl.sh"]; ok {
		scheme := strings.TrimSpace(cred.Scheme)
		if scheme == "" {
			scheme = "https"
		}
		return scheme + "://hub.furl.sh", nil
	}
	keys := make([]string, 0, len(creds))
	for k := range creds {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) != 1 {
		return "", fmt.Errorf("multiple saved Hub credentials found; pass --hub <url>")
	}
	key := keys[0]
	scheme := strings.TrimSpace(creds[key].Scheme)
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + key, nil
}

func (t hubCITarget) repoLabel() string { return t.Owner + "/" + t.Repo }
func (t hubCITarget) repoURL() string {
	return strings.TrimRight(t.BaseURL, "/") + "/" + t.Owner + "/" + t.Repo
}

func cmdHubCI(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubCI([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub ci")
		return nil
	}
	if len(args) == 0 {
		printCommandHelpTo(os.Stdout, "hub ci")
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "setup":
		return cmdHubCISetup(rest)
	case "ls", "list":
		return runHubIntegrationList("github_actions", "hub ci ls", rest, os.Stdout)
	case "test":
		return runHubIntegrationTest("hub ci test", rest, os.Stdout)
	case "rm", "remove", "delete":
		return runHubIntegrationDelete("hub ci rm", rest, os.Stdout)
	default:
		printCommandHelpTo(os.Stderr, "hub ci")
		return fmt.Errorf("unknown hub ci subcommand %q (expected setup, ls, test, or rm)", sub)
	}
}

func cmdHubMirror(args []string) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		if len(args) > 1 && !isHelpArg(args[1]) {
			return cmdHubMirror([]string{args[1], "--help"})
		}
		printCommandHelpTo(os.Stdout, "hub mirror")
		return nil
	}
	if len(args) == 0 {
		printCommandHelpTo(os.Stdout, "hub mirror")
		return nil
	}
	sub, rest := args[0], normalizeSubcommandHelp(args[1:])
	switch sub {
	case "setup":
		return cmdHubMirrorSetup(rest)
	default:
		printCommandHelpTo(os.Stderr, "hub mirror")
		return fmt.Errorf("unknown hub mirror subcommand %q (expected setup)", sub)
	}
}

func cmdHubCISetup(args []string) error {
	return runHubCISetup(args, hubCIExecRunner, os.Stdout)
}

func cmdHubMirrorSetup(args []string) error {
	return runHubMirrorSetup(args, hubCIExecRunner, os.Stdout)
}

func runHubCISetup(args []string, runner execRunner, out io.Writer) error {
	fs := newFlagSet("hub ci setup")
	githubFlag := fs.String("github", "", "GitHub runner repo (<owner/repo>) for the workflow + repository_dispatch")
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL (auto-detected from repo remote or credentials)")
	runnerFlag := fs.String("runner", defaultCIRunner, "GitHub Actions runner label (e.g. blacksmith-4vcpu-ubuntu-2404, ubuntu-latest)")
	commandFlag := fs.String("command", defaultCICommand, "test command run in the workflow")
	viewFlag := fs.String("view", "", "optional sparse view for `furl clone --view <name>` in CI")
	branchFlag := fs.String("branch", "", "optional branch filter glob for the Hub integration")
	githubTokenFlag := fs.String("github-token", "", "GitHub PAT for repository_dispatch (or FURL_GITHUB_PAT)")
	useGHToken := fs.Bool("use-gh-token", false, "use `gh auth token` as the GitHub PAT for instant testing")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token (default: FURL_HUB_TOKEN or saved credentials)")
	usePersonalToken := fs.Bool("use-personal-token", false, "store the caller's Hub token directly instead of minting a single-repo ci token")
	createRepo := fs.Bool("create-repo", false, "create the GitHub runner repo if it does not exist")
	openPR := fs.Bool("pr", false, "commit the workflow to a branch and open a pull request (auto-used on protected default branches)")
	writeLocal := fs.Bool("write-local", false, "write the workflow file locally instead of committing via the GitHub API")
	dryRun := fs.Bool("dry-run", false, "print the generated workflow and gh commands without changing anything")
	noTest := fs.Bool("no-test", false, "skip the initial test repository_dispatch")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub ci setup takes no positional arguments (got %q)", pos[0])
	}
	if *openPR && *writeLocal {
		return fmt.Errorf("--pr and --write-local cannot be used together")
	}
	ghRepo, err := validateHubGitHubSlug(*githubFlag)
	if err != nil {
		return err
	}
	runnerLabel := strings.TrimSpace(*runnerFlag)
	if runnerLabel == "" {
		return fmt.Errorf("--runner cannot be empty")
	}
	if err := validateSingleLine("--runner", runnerLabel); err != nil {
		return err
	}
	if err := validateNoGitHubExpression("--runner", runnerLabel); err != nil {
		return err
	}
	command := strings.TrimSpace(*commandFlag)
	if command == "" {
		command = defaultCICommand
	}
	if err := validateCICommand(command); err != nil {
		return err
	}
	viewName := strings.TrimSpace(*viewFlag)
	if err := validateViewName(viewName); err != nil {
		return err
	}
	branchFilter := strings.TrimSpace(*branchFlag)
	if err := validateSingleLine("--branch", branchFilter); err != nil {
		return err
	}
	if err := validateNoGitHubExpression("--branch", branchFilter); err != nil {
		return err
	}

	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: !*dryRun,
	})
	if err != nil {
		return err
	}
	workflow := buildFurlCIWorkflow(target.repoURL(), runnerLabel, command, viewName)

	if *dryRun {
		displayTokenPlaceholder := "<github-pat>"
		ghToken := strings.TrimSpace(*githubTokenFlag)
		if ghToken == "" {
			ghToken = strings.TrimSpace(os.Getenv("FURL_GITHUB_PAT"))
		}
		if ghToken != "" {
			displayTokenPlaceholder = "<github-pat>"
		}
		commands := dryRunCICommands(target, ghRepo, workflow, runnerLabel, *createRepo, displayTokenPlaceholder)
		return writeHubCIResult(out, *asJSON, map[string]any{
			"dry_run":       true,
			"repo":          target.repoLabel(),
			"hub_url":       target.BaseURL,
			"github_repo":   ghRepo,
			"workflow_path": ciWorkflowPath,
			"workflow":      workflow,
			"runner":        runnerLabel,
			"command":       command,
			"view":          viewName,
			"branch_filter": branchFilter,
			"commands":      commands,
		}, func(w io.Writer) {
			fmt.Fprintln(w, "--- "+ciWorkflowPath+" ---")
			fmt.Fprint(w, workflow)
			if !strings.HasSuffix(workflow, "\n") {
				fmt.Fprintln(w)
			}
			fmt.Fprintln(w, "\n--- gh commands ---")
			for _, c := range commands {
				fmt.Fprintln(w, c)
			}
		})
	}

	if err := ensureGitHubCLIAuth(runner, !*writeLocal); err != nil {
		return err
	}
	githubToken, err := resolveGitHubPAT(*githubTokenFlag, *useGHToken, runner, ghRepo)
	if err != nil {
		return err
	}
	if *createRepo {
		if _, errOut, cerr := runner.Run("gh", []string{"repo", "create", ghRepo, "--private"}, ""); cerr != nil {
			return fmt.Errorf("gh repo create %s failed: %w: %s", ghRepo, cerr, strings.TrimSpace(errOut))
		}
	}
	var prURL string
	if *writeLocal {
		if err := writeLocalWorkflow(ciWorkflowPath, workflow); err != nil {
			return err
		}
	} else {
		prURL, err = putGitHubWorkflowOrPR(
			runner, ghRepo, ciWorkflowPath, workflow,
			"chore: configure furl CI workflow",
			"furl/setup-ci",
			"chore: configure furl CI workflow",
			fmt.Sprintf("Configures GitHub Actions CI (`%s`) for `%s` on `%s`.", ciWorkflowPath, target.repoLabel(), target.BaseURL),
			*openPR,
		)
		if err != nil {
			return err
		}
	}
	client := &hubAPIClient{
		baseURL: target.BaseURL,
		token:   target.Token,
		http:    &http.Client{Timeout: 30 * time.Second},
		ctx:     commandContext(),
	}
	secretToken := target.Token
	scopedTokenID := ""
	if !*usePersonalToken {
		mintedTok, tokID, minted, merr := mintRepoScopedHubToken(client, "ci-"+ghRepo, target.repoLabel(), "ci")
		if merr != nil {
			return fmt.Errorf("mint repo-scoped CI token: %w", merr)
		}
		if minted {
			secretToken = mintedTok
			scopedTokenID = tokID
		}
	}
	if err := setGitHubSecret(runner, ghRepo, "FURL_HUB_TOKEN", secretToken); err != nil {
		return err
	}
	createBody := map[string]any{
		"kind":        "github_actions",
		"name":        "GitHub Actions",
		"github_repo": ghRepo,
		"secret":      githubToken,
		"events":      []string{"push", "pull_request"},
	}
	if branchFilter != "" {
		createBody["branch_filter"] = branchFilter
	}
	integrationsPath := fmt.Sprintf("/api/v1/repos/%s/%s/integrations", url.PathEscape(target.Owner), url.PathEscape(target.Repo))
	raw, err := client.do(http.MethodPost, integrationsPath, createBody)
	if err != nil {
		return fmt.Errorf("register Hub integration: %w", err)
	}
	var integ struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &integ); err != nil || strings.TrimSpace(integ.ID) == "" {
		return fmt.Errorf("Hub integration response missing id: %s", strings.TrimSpace(string(raw)))
	}

	var testDelivery map[string]any
	skipTestReason := ""
	if *noTest {
		skipTestReason = "--no-test"
	} else if *writeLocal {
		skipTestReason = "workflow written locally; commit and push it to the default branch to activate repository_dispatch"
	} else if prURL != "" {
		skipTestReason = "workflow opened via PR; merge the PR to activate repository_dispatch"
	}
	if skipTestReason == "" {
		testRaw, terr := client.do(http.MethodPost, integrationsPath+"/"+url.PathEscape(integ.ID)+"/test", nil)
		if terr != nil {
			return fmt.Errorf("integration created (%s) but test dispatch failed: %w", integ.ID, terr)
		}
		var delivery struct {
			ID         string `json:"id"`
			StatusCode int    `json:"status_code"`
			ErrorText  string `json:"error_text"`
			DurationMS int64  `json:"duration_ms"`
		}
		if err := json.Unmarshal(testRaw, &delivery); err != nil {
			return fmt.Errorf("decode test dispatch response: %w", err)
		}
		if delivery.ErrorText != "" {
			return fmt.Errorf("integration created (%s) but test dispatch failed: %s", integ.ID, delivery.ErrorText)
		}
		if delivery.StatusCode <= 0 || delivery.StatusCode >= 400 {
			return fmt.Errorf("integration created (%s) but test dispatch failed with HTTP %d", integ.ID, delivery.StatusCode)
		}
		testDelivery = map[string]any{
			"id":          delivery.ID,
			"status_code": delivery.StatusCode,
			"error_text":  delivery.ErrorText,
			"duration_ms": delivery.DurationMS,
		}
	}

	summary := map[string]any{
		"repo":            target.repoLabel(),
		"hub_url":         target.BaseURL,
		"github_repo":     ghRepo,
		"workflow_path":   ciWorkflowPath,
		"runner":          runnerLabel,
		"command":         command,
		"view":            viewName,
		"branch_filter":   branchFilter,
		"integration_id":  integ.ID,
		"scoped_token_id": scopedTokenID,
		"test_delivery":   testDelivery,
		"written_local":   *writeLocal,
		"pr_url":          prURL,
	}
	return writeHubCIResult(out, *asJSON, summary, func(w io.Writer) {
		fmt.Fprintf(w, "configured GitHub Actions CI for %s\n", target.repoLabel())
		fmt.Fprintf(w, "  repository: %s\n", ghRepo)
		fmt.Fprintf(w, "  workflow: %s\n", ciWorkflowPath)
		fmt.Fprintf(w, "  runner: %s\n", runnerLabel)
		fmt.Fprintf(w, "  integration: %s\n", integ.ID)
		if scopedTokenID != "" {
			fmt.Fprintf(w, "  token: ci-scoped for %s (%s)\n", target.repoLabel(), scopedTokenID)
		}
		if *writeLocal {
			fmt.Fprintf(w, "  written locally: %s\n", ciWorkflowPath)
		}
		if prURL != "" {
			fmt.Fprintf(w, "  pull request: %s\n", prURL)
		}
		if testDelivery != nil {
			fmt.Fprintf(w, "test dispatch sent (HTTP %v)\n", testDelivery["status_code"])
		} else {
			fmt.Fprintf(w, "test dispatch skipped (%s)\n", skipTestReason)
		}
	})
}

func runHubMirrorSetup(args []string, runner execRunner, out io.Writer) error {
	fs := newFlagSet("hub mirror setup")
	githubFlag := fs.String("github", "", "GitHub repo (<owner/repo>) to mirror from")
	repoFlag := fs.String("repo", "", "furl Hub repo (<owner/repo>; auto-detected from current repo remote)")
	hubFlag := fs.String("hub", "", "furl Hub base URL (auto-detected from repo remote or credentials)")
	branchFlag := fs.String("branch", "main", "Git branch to mirror")
	runnerFlag := fs.String("runner", defaultMirrorRunner, "GitHub Actions runner label")
	hubTokenFlag := fs.String("hub-token", "", "furl Hub API token (default: FURL_HUB_TOKEN or saved credentials)")
	usePersonalToken := fs.Bool("use-personal-token", false, "store the caller's Hub token directly instead of minting a single-repo write token")
	openPR := fs.Bool("pr", false, "commit the workflow to a branch and open a pull request (auto-used on protected default branches)")
	writeLocal := fs.Bool("write-local", false, "write the workflow file locally instead of committing via the GitHub API")
	dryRun := fs.Bool("dry-run", false, "print the generated workflow and gh commands without changing anything")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("hub mirror setup takes no positional arguments (got %q)", pos[0])
	}
	if *openPR && *writeLocal {
		return fmt.Errorf("--pr and --write-local cannot be used together")
	}
	ghRepo, err := validateHubGitHubSlug(*githubFlag)
	if err != nil {
		return err
	}
	branch := strings.TrimSpace(*branchFlag)
	if branch == "" {
		return fmt.Errorf("--branch cannot be empty")
	}
	if err := store.ValidateRefName(branch); err != nil {
		return fmt.Errorf("invalid --branch %q: %w", branch, err)
	}
	if err := validateNoGitHubExpression("--branch", branch); err != nil {
		return err
	}
	runnerLabel := strings.TrimSpace(*runnerFlag)
	if runnerLabel == "" {
		return fmt.Errorf("--runner cannot be empty")
	}
	if err := validateSingleLine("--runner", runnerLabel); err != nil {
		return err
	}
	if err := validateNoGitHubExpression("--runner", runnerLabel); err != nil {
		return err
	}

	target, err := resolveHubCITarget(hubCITargetOptions{
		RepoFlag:   *repoFlag,
		HubFlag:    *hubFlag,
		TokenFlag:  *hubTokenFlag,
		RequireTok: !*dryRun,
	})
	if err != nil {
		return err
	}
	workflow := buildFurlMirrorWorkflow(target.repoURL(), branch, runnerLabel)

	if *dryRun {
		commands := dryRunMirrorCommands(target, ghRepo, workflow, false, branch, runnerLabel)
		return writeHubCIResult(out, *asJSON, map[string]any{
			"dry_run":       true,
			"repo":          target.repoLabel(),
			"hub_url":       target.BaseURL,
			"github_repo":   ghRepo,
			"workflow_path": mirrorWorkflowPath,
			"workflow":      workflow,
			"branch":        branch,
			"runner":        runnerLabel,
			"commands":      commands,
		}, func(w io.Writer) {
			fmt.Fprintln(w, "--- "+mirrorWorkflowPath+" ---")
			fmt.Fprint(w, workflow)
			if !strings.HasSuffix(workflow, "\n") {
				fmt.Fprintln(w)
			}
			fmt.Fprintln(w, "\n--- gh commands ---")
			for _, c := range commands {
				fmt.Fprintln(w, c)
			}
		})
	}

	if err := ensureGitHubCLIAuth(runner, !*writeLocal); err != nil {
		return err
	}
	secretToken := target.Token
	scopedTokenID := ""
	if !*usePersonalToken {
		client := &hubAPIClient{
			baseURL: target.BaseURL,
			token:   target.Token,
			http:    &http.Client{Timeout: 30 * time.Second},
			ctx:     commandContext(),
		}
		mintedTok, tokID, minted, merr := mintRepoScopedHubToken(client, "mirror-"+ghRepo, target.repoLabel(), "repo:write")
		if merr != nil {
			return fmt.Errorf("mint repo-scoped mirror token: %w", merr)
		}
		if minted {
			secretToken = mintedTok
			scopedTokenID = tokID
		}
	}
	if err := setGitHubSecret(runner, ghRepo, "FURL_HUB_TOKEN", secretToken); err != nil {
		return err
	}
	var prURL string
	if *writeLocal {
		if err := writeLocalWorkflow(mirrorWorkflowPath, workflow); err != nil {
			return err
		}
	} else {
		prURL, err = putGitHubWorkflowOrPR(
			runner, ghRepo, mirrorWorkflowPath, workflow,
			"chore: configure furl mirror workflow",
			"furl/setup-mirror",
			"chore: configure furl mirror workflow",
			fmt.Sprintf("Configures one-way GitHub → Hub mirroring (`%s`, branch `%s`) into `%s` on `%s`.", mirrorWorkflowPath, branch, target.repoLabel(), target.BaseURL),
			*openPR,
		)
		if err != nil {
			return err
		}
	}
	summary := map[string]any{
		"repo":            target.repoLabel(),
		"hub_url":         target.BaseURL,
		"github_repo":     ghRepo,
		"workflow_path":   mirrorWorkflowPath,
		"branch":          branch,
		"runner":          runnerLabel,
		"scoped_token_id": scopedTokenID,
		"written_local":   *writeLocal,
		"pr_url":          prURL,
	}
	return writeHubCIResult(out, *asJSON, summary, func(w io.Writer) {
		fmt.Fprintf(w, "configured GitHub → Hub mirror for %s\n", target.repoLabel())
		fmt.Fprintf(w, "  repository: %s\n", ghRepo)
		fmt.Fprintf(w, "  workflow: %s\n", mirrorWorkflowPath)
		fmt.Fprintf(w, "  branch: %s\n", branch)
		fmt.Fprintf(w, "  runner: %s\n", runnerLabel)
		if scopedTokenID != "" {
			fmt.Fprintf(w, "  token: repo:write-scoped for %s (%s)\n", target.repoLabel(), scopedTokenID)
		}
		if *writeLocal {
			fmt.Fprintf(w, "  written locally: %s\n", mirrorWorkflowPath)
		}
		if prURL != "" {
			fmt.Fprintf(w, "  pull request: %s\n", prURL)
		}
	})
}

func validateSingleLine(flagName, value string) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("%s cannot contain newlines or NUL bytes", flagName)
	}
	return nil
}

func validateNoGitHubExpression(flagName, value string) error {
	if strings.Contains(value, "${{") {
		return fmt.Errorf("%s cannot contain GitHub Actions expressions ('${{')", flagName)
	}
	return nil
}

func validateViewName(raw string) error {
	if raw == "" {
		return nil
	}
	if len(raw) > 128 || raw == "." || strings.Contains(raw, "..") ||
		strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") ||
		strings.Contains(raw, "//") || !viewNameRE.MatchString(raw) {
		return fmt.Errorf("invalid --view %q: only letters, digits, '-', '_', '.', and '/' are allowed (no '..' or path metacharacters)", raw)
	}
	return nil
}

func validateCICommand(command string) error {
	if strings.ContainsRune(command, '\x00') {
		return fmt.Errorf("--command cannot contain NUL bytes")
	}
	return nil
}

func writeHubCIResult(w io.Writer, asJSON bool, payload any, human func(io.Writer)) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	}
	human(w)
	return nil
}

var workflowScopeTokenRE = regexp.MustCompile(`(?i)(?:^|[\s,'"])workflow(?:$|[\s,'"])`)

// ghAuthMissingWorkflowScope inspects `gh auth status` output and returns true
// when the active github.com account's OAuth token lists classic scopes
// (`Token scopes: ...`) that omit `workflow`. Multi-host and multi-account
// outputs (gh v2.40+) are parsed per host and account block so inactive
// accounts or enterprise hosts do not shadow the active github.com account.
func ghAuthMissingWorkflowScope(statusOutput string) bool {
	currentHost := ""
	accountActive := true
	for _, rawLine := range strings.Split(statusOutput, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Non-indented lines in `gh auth status` are host headers (e.g. "github.com").
		if line[0] != ' ' && line[0] != '\t' && !strings.ContainsAny(trimmed, " :") {
			currentHost = strings.ToLower(trimmed)
			accountActive = true
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "logged in to ") {
			accountActive = true
			continue
		}
		if idx := strings.Index(lower, "active account:"); idx >= 0 {
			val := strings.TrimSpace(lower[idx+len("active account:"):])
			accountActive = strings.HasPrefix(val, "true")
			continue
		}
		if currentHost != "" && currentHost != "github.com" {
			continue
		}
		if !accountActive {
			continue
		}
		if idx := strings.Index(lower, "token scopes:"); idx >= 0 {
			scopes := strings.TrimSpace(trimmed[idx+len("token scopes:"):])
			if scopes == "" {
				continue
			}
			return !workflowScopeTokenRE.MatchString(scopes)
		}
	}
	return false
}

func runInteractiveGHWorkflowRefresh() error {
	cmd := exec.Command("gh", "auth", "refresh", "-s", "workflow")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func ensureGitHubCLIAuth(runner execRunner, requireWorkflowScope bool) error {
	stdOut, errOut, err := runner.Run("gh", []string{"auth", "status"}, "")
	if err != nil {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("GitHub CLI (`gh`) is not authenticated: run `gh auth login` first (%s)", msg)
	}
	if !requireWorkflowScope || !ghAuthMissingWorkflowScope(stdOut+"\n"+errOut) {
		return nil
	}
	if _, isOS := runner.(osExecRunner); isOS && isTerminal(os.Stdin) {
		fmt.Fprintln(os.Stderr, "GitHub CLI token is missing the 'workflow' scope required to write .github/workflows/*.yml.")
		fmt.Fprint(os.Stderr, "Run `gh auth refresh -s workflow` now? [Y/n]: ")
		line, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
		if readErr == nil || line != "" {
			ans := strings.ToLower(strings.TrimSpace(line))
			if ans == "" || ans == "y" || ans == "yes" {
				if rerr := runInteractiveGHWorkflowRefresh(); rerr != nil {
					return fmt.Errorf("gh auth refresh -s workflow failed: %w", rerr)
				}
				stdOut2, errOut2, err2 := runner.Run("gh", []string{"auth", "status"}, "")
				if err2 == nil && !ghAuthMissingWorkflowScope(stdOut2+"\n"+errOut2) {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("GitHub CLI token is missing the 'workflow' scope required to write .github/workflows/*.yml (GitHub returns HTTP 404 without it). Run `gh auth refresh -s workflow` (or pass --write-local to write the workflow locally)")
}

func resolveGitHubPAT(flagValue string, useGH bool, runner execRunner, ghRepo string) (string, error) {
	if tok := strings.TrimSpace(flagValue); tok != "" {
		return tok, nil
	}
	if tok := strings.TrimSpace(os.Getenv("FURL_GITHUB_PAT")); tok != "" {
		return tok, nil
	}
	if useGH {
		out, errOut, err := runner.Run("gh", []string{"auth", "token"}, "")
		if err != nil {
			return "", fmt.Errorf("gh auth token failed: %w: %s", err, strings.TrimSpace(errOut))
		}
		tok := strings.TrimSpace(out)
		if tok == "" {
			return "", fmt.Errorf("gh auth token returned an empty token")
		}
		return tok, nil
	}
	guidance := func() error {
		return fmt.Errorf("GitHub PAT required for repository_dispatch: create one at %s (Contents: Read and write for %s), then pass --github-token, set FURL_GITHUB_PAT, or use --use-gh-token", githubPATCreateURL, ghRepo)
	}
	if !isTerminal(os.Stdin) {
		return "", guidance()
	}
	fmt.Fprintf(os.Stderr, "Create a GitHub fine-grained PAT with Contents: Read and write for %s:\n  %s\n", ghRepo, githubPATCreateURL)
	fmt.Fprint(os.Stderr, "Paste GitHub token: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(strings.TrimSpace(line)) == 0 {
		return "", guidance()
	}
	tok := strings.TrimSpace(line)
	if tok == "" {
		return "", guidance()
	}
	return tok, nil
}

// mintRepoScopedHubToken calls POST /api/v1/tokens to create a single-repo
// scoped token (e.g. scope="ci" for CI runners or scope="repo:write" for
// GitHub->Hub mirrors). It falls back cleanly (minted=false, err=nil) ONLY
// when:
//   - the target Hub predates /api/v1/tokens (non-JSON 404/405), or
//   - the caller explicitly supplied a token that is ALREADY scoped to the
//     same target repository (verified via GET /api/v1/whoami).
//
// Any JSON 403/404 from /api/v1/tokens (e.g. typoed --repo or insufficient
// permissions) or transport/5xx error fails closed so a personal PAT is never
// silently pushed into GitHub Secrets.
func mintRepoScopedHubToken(client *hubAPIClient, name, repoSlug, scope string) (plainToken, tokenID string, minted bool, err error) {
	payload, err := json.Marshal(map[string]string{
		"name":  name,
		"repo":  repoSlug,
		"scope": scope,
	})
	if err != nil {
		return "", "", false, err
	}
	req, err := http.NewRequestWithContext(client.ctx, http.MethodPost, strings.TrimRight(client.baseURL, "/")+"/api/v1/tokens", bytes.NewReader(payload))
	if err != nil {
		return "", "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if client.token != "" {
		req.Header.Set("Authorization", "Bearer "+client.token)
	}
	resp, err := client.http.Do(req)
	if err != nil {
		return "", "", false, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	isJSON := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json")
	if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) && !isJSON {
		return "", "", false, nil
	}
	if resp.StatusCode == http.StatusForbidden {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && strings.Contains(strings.ToLower(errBody.Error), "repo-scoped token") {
			if rawWho, werr := client.do(http.MethodGet, "/api/v1/whoami", nil); werr == nil {
				var who struct {
					TokenRepo string `json:"token_repo"`
				}
				if json.Unmarshal(rawWho, &who) == nil && strings.EqualFold(strings.TrimSpace(who.TokenRepo), strings.TrimSpace(repoSlug)) {
					return "", "", false, nil
				}
			}
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", false, withHubAuthHint(resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &created); err != nil || strings.TrimSpace(created.Token) == "" {
		return "", "", false, fmt.Errorf("decode minted token response: missing token")
	}
	return strings.TrimSpace(created.Token), strings.TrimSpace(created.ID), true, nil
}

func setGitHubSecret(runner execRunner, ghRepo, name, secretValue string) error {
	if strings.TrimSpace(secretValue) == "" {
		return fmt.Errorf("refusing to set empty GitHub secret %s", name)
	}
	_, errOut, err := runner.Run("gh", []string{"secret", "set", name, "--repo", ghRepo}, secretValue)
	if err != nil {
		return fmt.Errorf("gh secret set %s failed: %w: %s", name, err, strings.TrimSpace(errOut))
	}
	return nil
}

func writeLocalWorkflow(workflowPath, content string) error {
	dir := filepath.Dir(workflowPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create workflow directory %s: %w", dir, err)
	}
	if err := os.WriteFile(workflowPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write workflow %s: %w", workflowPath, err)
	}
	return nil
}

func isBranchProtectionError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, needle := range []string{
		"protected branch",
		"changes must be made through a pull request",
		"repository rule violations",
		"rule violation",
		"cannot push directly",
		"http 409",
		"http 422",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func putGitHubWorkflowOnBranch(runner execRunner, ghRepo, workflowPath, content, message, branch string) error {
	contentPath := "repos/" + ghRepo + "/contents/" + strings.TrimPrefix(workflowPath, "/")
	getPath := contentPath
	if branch != "" {
		getPath += "?ref=" + url.QueryEscape(branch)
	}
	sha := ""
	if out, _, err := runner.Run("gh", []string{"api", getPath}, ""); err == nil {
		var meta struct {
			SHA string `json:"sha"`
		}
		if json.Unmarshal([]byte(out), &meta) == nil {
			sha = strings.TrimSpace(meta.SHA)
		}
	}
	args := []string{
		"api", "--method", "PUT", contentPath,
		"-f", "message=" + message,
		"-f", "content=" + base64.StdEncoding.EncodeToString([]byte(content)),
	}
	if branch != "" {
		args = append(args, "-f", "branch="+branch)
	}
	if sha != "" {
		args = append(args, "-f", "sha="+sha)
	}
	if _, errOut, err := runner.Run("gh", args, ""); err != nil {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = err.Error()
		}
		if strings.Contains(msg, "HTTP 404") {
			return fmt.Errorf("gh api PUT %s failed: %s (hint: if your token lacks the 'workflow' scope, run `gh auth refresh -s workflow` or pass --write-local)", contentPath, msg)
		}
		return fmt.Errorf("gh api PUT %s failed: %s", contentPath, msg)
	}
	return nil
}

func escapeRefPath(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func putGitHubWorkflowOrPR(runner execRunner, ghRepo, workflowPath, content, commitMsg, prBranch, prTitle, prBody string, forcePR bool) (string, error) {
	if !forcePR {
		err := putGitHubWorkflowOnBranch(runner, ghRepo, workflowPath, content, commitMsg, "")
		if err == nil {
			return "", nil
		}
		if !isBranchProtectionError(err) {
			return "", err
		}
	}
	// Resolve default branch + head SHA, create/reuse prBranch, commit workflow, and open a PR.
	defaultBranch := "main"
	if out, _, err := runner.Run("gh", []string{"api", "repos/" + ghRepo}, ""); err == nil {
		var repoMeta struct {
			DefaultBranch string `json:"default_branch"`
		}
		if json.Unmarshal([]byte(out), &repoMeta) == nil && strings.TrimSpace(repoMeta.DefaultBranch) != "" {
			defaultBranch = strings.TrimSpace(repoMeta.DefaultBranch)
		}
	}
	refOut, refErrOut, err := runner.Run("gh", []string{"api", "repos/" + ghRepo + "/git/ref/heads/" + escapeRefPath(defaultBranch)}, "")
	if err != nil {
		return "", fmt.Errorf("resolve default branch %q on %s: %s", defaultBranch, ghRepo, strings.TrimSpace(refErrOut))
	}
	var refMeta struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal([]byte(refOut), &refMeta); err != nil || strings.TrimSpace(refMeta.Object.SHA) == "" {
		return "", fmt.Errorf("decode default branch %q ref on %s: missing object.sha", defaultBranch, ghRepo)
	}
	if _, brErrOut, brErr := runner.Run("gh", []string{
		"api", "--method", "POST", "repos/" + ghRepo + "/git/refs",
		"-f", "ref=refs/heads/" + prBranch,
		"-f", "sha=" + strings.TrimSpace(refMeta.Object.SHA),
	}, ""); brErr != nil && !strings.Contains(strings.ToLower(brErrOut), "already exists") {
		return "", fmt.Errorf("create branch %s on %s: %s", prBranch, ghRepo, strings.TrimSpace(brErrOut))
	}
	if err := putGitHubWorkflowOnBranch(runner, ghRepo, workflowPath, content, commitMsg, prBranch); err != nil {
		return "", err
	}
	prOut, prErrOut, prErr := runner.Run("gh", []string{
		"pr", "create",
		"--repo", ghRepo,
		"--base", defaultBranch,
		"--head", prBranch,
		"--title", prTitle,
		"--body", prBody,
	}, "")
	if prErr != nil {
		// If an open PR already exists for prBranch, return its URL cleanly.
		if listOut, _, listErr := runner.Run("gh", []string{
			"pr", "list", "--repo", ghRepo, "--head", prBranch, "--json", "url", "--jq", ".[0].url",
		}, ""); listErr == nil && strings.TrimSpace(listOut) != "" {
			return strings.TrimSpace(listOut), nil
		}
		return "", fmt.Errorf("gh pr create on %s failed: %s", ghRepo, strings.TrimSpace(prErrOut))
	}
	return strings.TrimSpace(prOut), nil
}

func dryRunCICommands(target hubCITarget, ghRepo, workflow string, runnerLabel string, createRepo bool, githubTokenPlaceholder string) []string {
	commands := []string{"gh auth status"}
	if createRepo {
		commands = append(commands, fmt.Sprintf("gh repo create %s --private", ghRepo))
	}
	contentPath := "repos/" + ghRepo + "/contents/" + ciWorkflowPath
	commands = append(commands, "gh api "+contentPath)
	putArgs := []string{
		"gh", "api", "--method", "PUT", contentPath,
		"-f", "message=chore: configure furl CI workflow",
		"-f", "content=" + base64.StdEncoding.EncodeToString([]byte(workflow)),
	}
	commands = append(commands, joinCommandArgs(putArgs))
	commands = append(commands, fmt.Sprintf("gh secret set FURL_HUB_TOKEN --repo %s  # value %s via stdin", ghRepo, "<hub-token>"))
	commands = append(commands, fmt.Sprintf("# POST %s/api/v1/repos/%s/%s/integrations  (kind=github_actions, github_repo=%s, secret=%s)", strings.TrimRight(target.BaseURL, "/"), target.Owner, target.Repo, ghRepo, githubTokenPlaceholder))
	commands = append(commands, fmt.Sprintf("# POST %s/api/v1/repos/%s/%s/integrations/{id}/test", strings.TrimRight(target.BaseURL, "/"), target.Owner, target.Repo))
	return commands
}

func dryRunMirrorCommands(target hubCITarget, ghRepo, workflow string, createRepo bool, branch, runnerLabel string) []string {
	commands := []string{"gh auth status"}
	contentPath := "repos/" + ghRepo + "/contents/" + mirrorWorkflowPath
	commands = append(commands, fmt.Sprintf("gh secret set FURL_HUB_TOKEN --repo %s  # value <hub-token> via stdin", ghRepo))
	commands = append(commands, "gh api "+contentPath)
	putArgs := []string{
		"gh", "api", "--method", "PUT", contentPath,
		"-f", "message=chore: configure furl mirror workflow",
		"-f", "content=" + base64.StdEncoding.EncodeToString([]byte(workflow)),
	}
	commands = append(commands, joinCommandArgs(putArgs))
	return commands
}

func joinCommandArgs(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, a := range args {
		quoted = append(quoted, shellQuoteArg(a))
	}
	return strings.Join(quoted, " ")
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.' || r == '/' || r == ':' || r == '=' || r == '@' || r == '+' {
			continue
		}
		safe = false
		break
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func indentWorkflowBlock(text, prefix string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\x00", "")
	lines := strings.Split(text, "\n")
	var b strings.Builder
	for _, line := range lines {
		if line == "" {
			b.WriteString(prefix + "\n")
			continue
		}
		b.WriteString(prefix + line + "\n")
	}
	return b.String()
}

func statusAPIBaseFromRepoURL(hubRepoURL string) string {
	u, err := url.Parse(strings.TrimSpace(hubRepoURL))
	if err != nil {
		return ""
	}
	trimmed := strings.Trim(u.Path, "/")
	owner, repo, ok := strings.Cut(trimmed, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return ""
	}
	origin := u.Scheme + "://" + u.Host
	return fmt.Sprintf("%s/api/v1/repos/%s/%s/statuses", origin, url.PathEscape(owner), url.PathEscape(repo))
}

func ciStatusReportStep(statusAPIBase, name, condition, state, description string, continueOnError bool) string {
	var b strings.Builder
	b.WriteString("      - name: " + name + "\n")
	if condition != "" {
		b.WriteString("        if: " + condition + "\n")
	}
	if continueOnError {
		b.WriteString("        continue-on-error: true\n")
	}
	b.WriteString("        run: |\n")
	b.WriteString("          case \"$FURL_SNAPSHOT\" in\n")
	b.WriteString("            \"\"|*[!A-Za-z0-9._-]*|*..*)\n")
	b.WriteString("              echo \"No valid snapshot in payload; skipping CI status report\"\n")
	b.WriteString("              exit 0\n")
	b.WriteString("              ;;\n")
	b.WriteString("          esac\n")
	b.WriteString("          STATUS_URL=" + shellQuoteArg(statusAPIBase) + "\"/${FURL_SNAPSHOT}\"\n")
	b.WriteString("          TARGET_URL=\"${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}\"\n")
	b.WriteString("          PAYLOAD=$(printf '{\"context\":\"" + githubActionsContext + "\",\"state\":\"%s\",\"description\":\"%s\",\"target_url\":\"%s\"}' \"" + state + "\" \"" + description + "\" \"$TARGET_URL\")\n")
	b.WriteString("          curl -fsS -X POST \"$STATUS_URL\" \\\n")
	b.WriteString("            -H \"Authorization: Bearer $FURL_HUB_TOKEN\" \\\n")
	b.WriteString("            -H \"Content-Type: application/json\" \\\n")
	b.WriteString("            -d \"$PAYLOAD\"\n")
	return b.String()
}

func buildFurlCIWorkflow(hubRepoURL, runnerLabel, command, viewName string) string {
	statusAPIBase := statusAPIBaseFromRepoURL(hubRepoURL)
	var b strings.Builder
	b.WriteString("name: furl CI\n\n")
	b.WriteString("on:\n")
	b.WriteString("  repository_dispatch:\n")
	b.WriteString("    types:\n")
	for _, t := range []string{"furl.pull_request", "furl.push", "furl.test"} {
		b.WriteString("      - " + t + "\n")
	}
	b.WriteString("\nconcurrency:\n")
	b.WriteString("  group: furl-ci-${{ github.event.client_payload.branch || github.event.client_payload.base_branch || 'main' }}\n")
	b.WriteString("  cancel-in-progress: true\n")
	b.WriteString("\njobs:\n")
	b.WriteString("  ci:\n")
	b.WriteString("    runs-on: " + strconv.Quote(runnerLabel) + "\n")
	b.WriteString("    env:\n")
	b.WriteString("      FURL_HUB_TOKEN: ${{ secrets.FURL_HUB_TOKEN }}\n")
	b.WriteString("      FURL_BRANCH: ${{ github.event.client_payload.branch }}\n")
	b.WriteString("      FURL_BASE_BRANCH: ${{ github.event.client_payload.base_branch }}\n")
	b.WriteString("      FURL_SNAPSHOT: ${{ github.event.client_payload.snapshot }}\n")
	b.WriteString("    steps:\n")
	b.WriteString(ciStatusReportStep(statusAPIBase, "Report CI pending", "", "pending", "GitHub Actions CI running", true))
	b.WriteString("      - name: Install furl\n")
	b.WriteString("        run: |\n")
	b.WriteString("          curl -fsSL https://furl.sh/install.sh | sh\n")
	b.WriteString("          echo \"$HOME/.local/bin\" >> \"$GITHUB_PATH\"\n")
	b.WriteString("      - name: Checkout furl snapshot\n")
	b.WriteString("        run: |\n")
	b.WriteString("          BRANCH=\"$FURL_BRANCH\"\n")
	b.WriteString("          if [ -z \"$BRANCH\" ]; then\n")
	b.WriteString("            BRANCH=\"${FURL_BASE_BRANCH:-main}\"\n")
	b.WriteString("          fi\n")
	b.WriteString("          furl clone " + shellQuoteArg(hubRepoURL) + " repo --branch \"$BRANCH\"")
	if viewName != "" {
		b.WriteString(" --view " + shellQuoteArg(viewName))
	}
	b.WriteString("\n")
	b.WriteString("      - name: Run tests\n")
	b.WriteString("        working-directory: repo\n")
	b.WriteString("        run: |\n")
	if command == defaultCICommand {
		b.WriteString("          if [ -f ./scripts/ci.sh ]; then\n")
		b.WriteString("            sh ./scripts/ci.sh\n")
		b.WriteString("          else\n")
		b.WriteString("            go test ./...\n")
		b.WriteString("          fi\n")
	} else {
		b.WriteString(indentWorkflowBlock(command, "          "))
	}
	b.WriteString(ciStatusReportStep(statusAPIBase, "Report CI success", "success()", "success", "GitHub Actions CI passed", false))
	b.WriteString(ciStatusReportStep(statusAPIBase, "Report CI failure", "failure()", "failure", "GitHub Actions CI failed", false))
	return b.String()
}

func buildFurlMirrorWorkflow(hubRepoURL, branch, runnerLabel string) string {
	var b strings.Builder
	b.WriteString("name: furl mirror\n\n")
	b.WriteString("on:\n")
	b.WriteString("  push:\n")
	b.WriteString("    branches: [" + strconv.Quote(branch) + "]\n")
	b.WriteString("\npermissions:\n")
	b.WriteString("  contents: read\n")
	b.WriteString("\nconcurrency:\n")
	b.WriteString("  group: " + strconv.Quote("furl-mirror-"+branch) + "\n")
	b.WriteString("  cancel-in-progress: false\n")
	b.WriteString("\njobs:\n")
	b.WriteString("  mirror:\n")
	b.WriteString("    runs-on: " + strconv.Quote(runnerLabel) + "\n")
	b.WriteString("    steps:\n")
	b.WriteString("      - name: Install furl\n")
	b.WriteString("        run: |\n")
	b.WriteString("          curl -fsSL https://furl.sh/install.sh | sh\n")
	b.WriteString("          echo \"$HOME/.local/bin\" >> \"$GITHUB_PATH\"\n")
	b.WriteString("      - name: Mirror to furl Hub\n")
	b.WriteString("        env:\n")
	b.WriteString("          GITHUB_TOKEN: ${{ github.token }}\n")
	b.WriteString("          FURL_HUB_TOKEN: ${{ secrets.FURL_HUB_TOKEN }}\n")
	b.WriteString("          GIT_CONFIG_COUNT: \"2\"\n")
	b.WriteString("          GIT_CONFIG_KEY_0: credential.helper\n")
	b.WriteString("          GIT_CONFIG_VALUE_0: \"\"\n")
	b.WriteString("          GIT_CONFIG_KEY_1: credential.helper\n")
	b.WriteString("          GIT_CONFIG_VALUE_1: '!f() { echo username=x-access-token; echo password=$GITHUB_TOKEN; }; f'\n")
	b.WriteString("        run: |\n")
	b.WriteString("          MIRROR_GIT=\"${RUNNER_TEMP:-/tmp}/furl-mirror.git\"\n")
	b.WriteString("          MIRROR_WORK=\"${RUNNER_TEMP:-/tmp}/furl-mirror-work\"\n")
	b.WriteString("          rm -rf \"$MIRROR_GIT\" \"$MIRROR_WORK\"\n")
	b.WriteString("          mkdir -p \"$MIRROR_WORK\"\n")
	b.WriteString("          git clone --bare --single-branch --branch " + shellQuoteArg(branch) + " \"${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}.git\" \"$MIRROR_GIT\"\n")
	b.WriteString("          cd \"$MIRROR_WORK\"\n")
	b.WriteString("          furl init " + shellQuoteArg(hubRepoURL) + "\n")
	b.WriteString("          furl import git --incremental --no-checkout -b " + shellQuoteArg(branch) + " --resolve-lfs \"$MIRROR_GIT\"\n")
	b.WriteString("          furl push\n")
	return b.String()
}
