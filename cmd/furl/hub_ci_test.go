package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

type fakeExecCall struct {
	Name  string
	Args  []string
	Stdin string
}

type fakeExecRunner struct {
	mu      sync.Mutex
	calls   []fakeExecCall
	handler func(name string, args []string, stdin string) (string, string, error)
}

func (f *fakeExecRunner) Run(name string, args []string, stdin string) (string, string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeExecCall{Name: name, Args: append([]string(nil), args...), Stdin: stdin})
	f.mu.Unlock()
	if f.handler != nil {
		return f.handler(name, args, stdin)
	}
	return "", "", nil
}

func (f *fakeExecRunner) snapshot() []fakeExecCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeExecCall, len(f.calls))
	copy(out, f.calls)
	return out
}

type recordedHTTPRequest struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

func argValue(args []string, prefix string) (string, bool) {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return strings.TrimPrefix(a, prefix), true
		}
	}
	return "", false
}

func argsContainSequence(args []string, seq ...string) bool {
	if len(seq) == 0 {
		return true
	}
	for i := 0; i+len(seq) <= len(args); i++ {
		ok := true
		for j := range seq {
			if args[i+j] != seq[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func decodeWorkflowFromPutArgs(t *testing.T, args []string) string {
	t.Helper()
	val, ok := argValue(args, "content=")
	if !ok {
		t.Fatalf("PUT args missing content: %v", args)
	}
	raw, err := base64.StdEncoding.DecodeString(val)
	if err != nil {
		t.Fatalf("decode base64 workflow content: %v", err)
	}
	return string(raw)
}

func TestHubCISetupDryRunAndValidation(t *testing.T) {
	runner := &fakeExecRunner{handler: func(name string, args []string, stdin string) (string, string, error) {
		t.Errorf("dry-run invoked runner: %s %v", name, args)
		return "", "", fmt.Errorf("unexpected runner call")
	}}
	var out bytes.Buffer
	err := runHubCISetup([]string{
		"--github", "taylor/furl-ci",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--runner", "blacksmith-4vcpu-ubuntu-2404",
		"--command", "go test ./...",
		"--view", "dev",
		"--branch", "main",
		"--dry-run",
	}, runner, &out)
	if err != nil {
		t.Fatalf("runHubCISetup dry-run: %v", err)
	}
	if len(runner.snapshot()) != 0 {
		t.Fatalf("dry-run ran %d commands", len(runner.snapshot()))
	}
	got := out.String()
	for _, want := range []string{
		"--- .github/workflows/furl-ci.yml ---",
		"repository_dispatch:",
		"runs-on: blacksmith-4vcpu-ubuntu-2404",
		`furl clone https://hub.example.test/taylor/reef repo --branch "$BRANCH" --view dev`,
		"go test ./...",
		"furl hub status set github-actions success",
		"gh auth status",
		"gh api repos/taylor/furl-ci/contents/.github/workflows/furl-ci.yml",
		"gh secret set FURL_HUB_TOKEN --repo taylor/furl-ci --body -",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("dry-run output missing %q:\n%s", want, got)
		}
	}

	// Default generated workflow falls back from ./scripts/ci.sh to go test ./...
	defaultWorkflow := buildFurlCIWorkflow("https://hub.example.test/taylor/reef", "ubuntu-latest", defaultCICommand, "")
	for _, want := range []string{"runs-on: ubuntu-latest", "./scripts/ci.sh", "go test ./...", "furl hub status set github-actions failure"} {
		if !strings.Contains(defaultWorkflow, want) {
			t.Fatalf("default workflow missing %q:\n%s", want, defaultWorkflow)
		}
	}
	if strings.Contains(defaultWorkflow, "--view") {
		t.Fatalf("default workflow unexpectedly included --view:\n%s", defaultWorkflow)
	}

	// JSON dry-run emits structured workflow + commands without invoking gh.
	var jsonOut bytes.Buffer
	if err := runHubCISetup([]string{
		"--github", "taylor/furl-ci",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--dry-run", "--json",
	}, runner, &jsonOut); err != nil {
		t.Fatalf("runHubCISetup dry-run json: %v", err)
	}
	var parsed struct {
		DryRun       bool     `json:"dry_run"`
		WorkflowPath string   `json:"workflow_path"`
		Workflow     string   `json:"workflow"`
		Commands     []string `json:"commands"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &parsed); err != nil {
		t.Fatalf("decode dry-run JSON: %v\n%s", err, jsonOut.String())
	}
	if !parsed.DryRun || parsed.WorkflowPath != ciWorkflowPath || !strings.Contains(parsed.Workflow, "repository_dispatch") || len(parsed.Commands) == 0 {
		t.Fatalf("unexpected dry-run JSON: %+v", parsed)
	}

	// Invalid --github slugs are rejected locally before any gh call.
	if err := runHubCISetup([]string{"--github", "../evil", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--dry-run"}, runner, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "--github") {
		t.Fatalf("traversal --github err = %v", err)
	}
	if err := runHubCISetup([]string{"--github", "taylor/furl-ci", "--repo", "bad", "--hub", "https://hub.example.test", "--dry-run"}, runner, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "--repo") {
		t.Fatalf("invalid --repo err = %v", err)
	}

	// Missing PAT in non-interactive mode explains the exact PAT URL and flags.
	authRunner := &fakeExecRunner{handler: func(name string, args []string, stdin string) (string, string, error) {
		if argsContainSequence(args, "auth", "status") {
			return "Logged in", "", nil
		}
		return "", "", nil
	}}
	t.Setenv("FURL_GITHUB_PAT", "")
	// Force a non-TTY stdin even when `go test` inherits /dev/null (a char device).
	stdinR, stdinW, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatalf("os.Pipe: %v", pipeErr)
	}
	_ = stdinW.Close()
	oldStdin := os.Stdin
	os.Stdin = stdinR
	t.Cleanup(func() {
		os.Stdin = oldStdin
		_ = stdinR.Close()
	})
	err = runHubCISetup([]string{
		"--github", "taylor/furl-ci",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--hub-token", "hub-tok",
	}, authRunner, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), githubPATCreateURL) || !strings.Contains(err.Error(), "--use-gh-token") {
		t.Fatalf("missing PAT err = %v, want PAT URL guidance", err)
	}
}

func TestHubCISetupRoundTripMockedGHAndHubAPI(t *testing.T) {
	var mu sync.Mutex
	var hubReqs []recordedHTTPRequest
	const hubToken = "hub_secret_token_123"
	const ghToken = "github_pat_from_gh_auth_token"

	hubTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		hubReqs = append(hubReqs, recordedHTTPRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/taylor/reef/integrations":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "int_gha",
				"kind":          "github_actions",
				"name":          "GitHub Actions",
				"target_url":    "https://api.github.com/repos/taylor/furl-ci/dispatches",
				"events":        []string{"push", "pull_request", "pull_request_comment", "commit_status"},
				"branch_filter": "main",
				"enabled":       true,
				"has_secret":    true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/taylor/reef/integrations/int_gha/test":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "whd_test",
				"status_code": http.StatusNoContent,
				"error_text":  "",
				"duration_ms": 12,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		}
	}))
	defer hubTS.Close()

	runner := &fakeExecRunner{}
	runner.handler = func(name string, args []string, stdin string) (string, string, error) {
		if name != "gh" {
			return "", "", fmt.Errorf("unexpected executable %s", name)
		}
		switch {
		case argsContainSequence(args, "auth", "status"):
			return "github.com\n  ✓ Logged in", "", nil
		case argsContainSequence(args, "auth", "token"):
			return ghToken + "\n", "", nil
		case argsContainSequence(args, "repo", "create", "taylor/furl-ci", "--private"):
			return "✓ Created repository taylor/furl-ci", "", nil
		case argsContainSequence(args, "api", "repos/taylor/furl-ci/contents/.github/workflows/furl-ci.yml"):
			return `{"sha":"deadbeef1234"}`, "", nil
		case argsContainSequence(args, "api", "--method", "PUT", "repos/taylor/furl-ci/contents/.github/workflows/furl-ci.yml"):
			return `{}`, "", nil
		case argsContainSequence(args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-ci", "--body", "-"):
			return "", "", nil
		default:
			return "", "", fmt.Errorf("unexpected gh args: %v", args)
		}
	}

	var out bytes.Buffer
	err := runHubCISetup([]string{
		"--github", "taylor/furl-ci",
		"--repo", "taylor/reef",
		"--hub", hubTS.URL,
		"--hub-token", hubToken,
		"--use-gh-token",
		"--create-repo",
		"--runner", "blacksmith-4vcpu-2404",
		"--command", "go test ./...",
		"--branch", "main",
	}, runner, &out)
	if err != nil {
		t.Fatalf("runHubCISetup round-trip: %v\n%s", err, out.String())
	}

	calls := runner.snapshot()
	if len(calls) < 5 {
		t.Fatalf("expected auth status, create repo, contents GET, contents PUT, secret set; got %d calls: %+v", len(calls), calls)
	}
	// Step 1 verifies gh auth before minting/reading a token.
	if !argsContainSequence(calls[0].Args, "auth", "status") {
		t.Fatalf("first gh call = %v, want auth status", calls[0].Args)
	}
	var putCall *fakeExecCall
	var secretCall *fakeExecCall
	sawAuthToken := false
	sawCreateRepo := false
	sawGetWorkflow := false
	for i := range calls {
		c := &calls[i]
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, ghToken) || strings.Contains(joined, hubToken) {
			t.Fatalf("secret leaked into gh argv: %v", c.Args)
		}
		switch {
		case argsContainSequence(c.Args, "auth", "token"):
			sawAuthToken = true
		case argsContainSequence(c.Args, "repo", "create", "taylor/furl-ci", "--private"):
			sawCreateRepo = true
		case argsContainSequence(c.Args, "api", "repos/taylor/furl-ci/contents/.github/workflows/furl-ci.yml"):
			sawGetWorkflow = true
		case argsContainSequence(c.Args, "api", "--method", "PUT", "repos/taylor/furl-ci/contents/.github/workflows/furl-ci.yml"):
			putCall = c
		case argsContainSequence(c.Args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-ci", "--body", "-"):
			secretCall = c
		}
	}
	if !sawAuthToken || !sawCreateRepo || !sawGetWorkflow {
		t.Fatalf("missing expected gh calls: authToken=%v createRepo=%v getWorkflow=%v", sawAuthToken, sawCreateRepo, sawGetWorkflow)
	}
	if putCall == nil {
		t.Fatalf("missing Contents API PUT call")
	}
	if sha, ok := argValue(putCall.Args, "sha="); !ok || sha != "deadbeef1234" {
		t.Fatalf("PUT args missing existing sha: %v", putCall.Args)
	}
	workflow := decodeWorkflowFromPutArgs(t, putCall.Args)
	for _, want := range []string{
		"repository_dispatch:",
		"runs-on: blacksmith-4vcpu-2404",
		"furl clone " + hubTS.URL + "/taylor/reef repo --branch \"$BRANCH\"",
		"go test ./...",
	} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("PUT workflow missing %q:\n%s", want, workflow)
		}
	}
	if secretCall == nil {
		t.Fatalf("missing gh secret set call")
	}
	if secretCall.Stdin != hubToken {
		t.Fatalf("gh secret set stdin = %q, want hub token via stdin", secretCall.Stdin)
	}

	mu.Lock()
	reqs := append([]recordedHTTPRequest(nil), hubReqs...)
	mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("Hub API requests = %d, want 2: %+v", len(reqs), reqs)
	}
	createReq, testReq := reqs[0], reqs[1]
	if createReq.Method != http.MethodPost || createReq.Path != "/api/v1/repos/taylor/reef/integrations" || createReq.Auth != "Bearer "+hubToken {
		t.Fatalf("unexpected create request: %+v", createReq)
	}
	if createReq.Body["kind"] != "github_actions" || createReq.Body["github_repo"] != "taylor/furl-ci" ||
		createReq.Body["secret"] != ghToken || createReq.Body["branch_filter"] != "main" {
		t.Fatalf("unexpected create body: %+v", createReq.Body)
	}
	if testReq.Method != http.MethodPost || testReq.Path != "/api/v1/repos/taylor/reef/integrations/int_gha/test" || testReq.Auth != "Bearer "+hubToken {
		t.Fatalf("unexpected test request: %+v", testReq)
	}

	got := out.String()
	for _, want := range []string{"configured GitHub Actions CI for taylor/reef", "int_gha", "test dispatch sent (HTTP 204)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, hubToken) || strings.Contains(got, ghToken) {
		t.Fatalf("output leaked tokens:\n%s", got)
	}
}

func TestHubMirrorSetupDryRunAndRoundTrip(t *testing.T) {
	runner := &fakeExecRunner{handler: func(name string, args []string, stdin string) (string, string, error) {
		t.Errorf("mirror dry-run invoked runner: %s %v", name, args)
		return "", "", fmt.Errorf("unexpected runner call")
	}}
	var dryOut bytes.Buffer
	err := runHubMirrorSetup([]string{
		"--github", "taylor/furl-mirror",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--branch", "main",
		"--dry-run",
	}, runner, &dryOut)
	if err != nil {
		t.Fatalf("runHubMirrorSetup dry-run: %v", err)
	}
	if len(runner.snapshot()) != 0 {
		t.Fatalf("mirror dry-run ran gh")
	}
	got := dryOut.String()
	for _, want := range []string{
		"--- .github/workflows/furl-mirror.yml ---",
		"push:",
		"branches: [main]",
		"runs-on: ubuntu-latest",
		"uses: actions/checkout@v4",
		"fetch-depth: 0",
		"furl init https://hub.example.test/taylor/reef",
		"furl import git --incremental -b main --resolve-lfs .",
		"furl push",
		"gh secret set FURL_HUB_TOKEN --repo taylor/furl-mirror --body -",
		"gh api repos/taylor/furl-mirror/contents/.github/workflows/furl-mirror.yml",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("mirror dry-run output missing %q:\n%s", want, got)
		}
	}

	const hubToken = "mirror_hub_secret_token"
	roundTripRunner := &fakeExecRunner{}
	roundTripRunner.handler = func(name string, args []string, stdin string) (string, string, error) {
		if name != "gh" {
			return "", "", fmt.Errorf("unexpected executable %s", name)
		}
		switch {
		case argsContainSequence(args, "auth", "status"):
			return "Logged in", "", nil
		case argsContainSequence(args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-mirror", "--body", "-"):
			return "", "", nil
		case argsContainSequence(args, "api", "repos/taylor/furl-mirror/contents/.github/workflows/furl-mirror.yml"):
			return "", "HTTP 404: Not Found", fmt.Errorf("not found")
		case argsContainSequence(args, "api", "--method", "PUT", "repos/taylor/furl-mirror/contents/.github/workflows/furl-mirror.yml"):
			return `{}`, "", nil
		default:
			return "", "", fmt.Errorf("unexpected gh args: %v", args)
		}
	}
	var out bytes.Buffer
	if err := runHubMirrorSetup([]string{
		"--github", "taylor/furl-mirror",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--hub-token", hubToken,
		"--branch", "main",
		"--runner", "ubuntu-24.04",
	}, roundTripRunner, &out); err != nil {
		t.Fatalf("runHubMirrorSetup round-trip: %v\n%s", err, out.String())
	}
	calls := roundTripRunner.snapshot()
	var secretCall, putCall *fakeExecCall
	for i := range calls {
		c := &calls[i]
		if strings.Contains(strings.Join(c.Args, " "), hubToken) {
			t.Fatalf("mirror secret leaked into gh argv: %v", c.Args)
		}
		switch {
		case argsContainSequence(c.Args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-mirror", "--body", "-"):
			secretCall = c
		case argsContainSequence(c.Args, "api", "--method", "PUT", "repos/taylor/furl-mirror/contents/.github/workflows/furl-mirror.yml"):
			putCall = c
		}
	}
	if secretCall == nil || secretCall.Stdin != hubToken {
		t.Fatalf("mirror secret set call = %+v, want stdin token", secretCall)
	}
	if putCall == nil {
		t.Fatalf("mirror missing workflow PUT call")
	}
	if _, ok := argValue(putCall.Args, "sha="); ok {
		t.Fatalf("mirror PUT unexpectedly included sha for missing file: %v", putCall.Args)
	}
	workflow := decodeWorkflowFromPutArgs(t, putCall.Args)
	for _, want := range []string{
		"runs-on: ubuntu-24.04",
		"branches: [main]",
		"furl init https://hub.example.test/taylor/reef",
		"furl import git --incremental -b main --resolve-lfs .",
		"furl push",
	} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("mirror PUT workflow missing %q:\n%s", want, workflow)
		}
	}
	if strings.Contains(out.String(), hubToken) {
		t.Fatalf("mirror output leaked hub token:\n%s", out.String())
	}

	// Invalid branch names are rejected locally.
	if err := runHubMirrorSetup([]string{"--github", "taylor/furl-mirror", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--branch", "bad name", "--dry-run"}, runner, &bytes.Buffer{}); err == nil {
		t.Fatalf("mirror accepted invalid branch name")
	}
}

func TestHubCIAndMirrorHelpAndRouter(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()

	ciHelp := mustFurl(t, bin, dir, nil, "hub", "ci", "setup", "--help")
	for _, want := range []string{"furl hub ci setup", "--github", "--runner", "--command", "--view", "--branch", "--github-token", "--use-gh-token", "--create-repo", "--dry-run", "--no-test", "--json"} {
		if !strings.Contains(ciHelp, want) {
			t.Fatalf("hub ci setup --help missing %q:\n%s", want, ciHelp)
		}
	}
	mirrorHelp := mustFurl(t, bin, dir, nil, "hub", "mirror", "setup", "--help")
	for _, want := range []string{"furl hub mirror setup", "--github", "--branch", "--runner", "--hub-token", "--dry-run", "--json"} {
		if !strings.Contains(mirrorHelp, want) {
			t.Fatalf("hub mirror setup --help missing %q:\n%s", want, mirrorHelp)
		}
	}
	hubHelp := mustFurl(t, bin, dir, nil, "hub", "--help")
	for _, want := range []string{"ci", "mirror", "furl hub ci setup", "furl hub mirror setup"} {
		if !strings.Contains(hubHelp, want) {
			t.Fatalf("hub --help missing %q:\n%s", want, hubHelp)
		}
	}

	// Dry-run through the real CLI router works without gh or tokens.
	ciDry := mustFurl(t, bin, dir, nil, "hub", "ci", "setup", "--github", "taylor/furl-ci", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--dry-run")
	if !strings.Contains(ciDry, "repository_dispatch:") || !strings.Contains(ciDry, "gh secret set FURL_HUB_TOKEN --repo taylor/furl-ci --body -") {
		t.Fatalf("router ci dry-run missing workflow/commands:\n%s", ciDry)
	}
	mirrorDry := mustFurl(t, bin, dir, nil, "hub", "mirror", "setup", "--github", "taylor/furl-mirror", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--dry-run")
	if !strings.Contains(mirrorDry, "furl import git --incremental -b main --resolve-lfs .") || !strings.Contains(mirrorDry, "gh secret set FURL_HUB_TOKEN") {
		t.Fatalf("router mirror dry-run missing workflow/commands:\n%s", mirrorDry)
	}
}
