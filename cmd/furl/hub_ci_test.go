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

func argsContain(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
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
		"concurrency:",
		"cancel-in-progress: true",
		"Report CI pending",
		"continue-on-error: true",
		`runs-on: "blacksmith-4vcpu-ubuntu-2404"`,
		`furl clone https://hub.example.test/taylor/reef repo --branch "$BRANCH" --view dev`,
		"go test ./...",
		`STATUS_URL=https://hub.example.test/api/v1/repos/taylor/reef/statuses"/${FURL_SNAPSHOT}"`,
		`curl -fsS -X POST "$STATUS_URL"`,
		"Authorization: Bearer $FURL_HUB_TOKEN",
		"GitHub Actions CI passed",
		"gh auth status",
		"gh api repos/taylor/furl-ci/contents/.github/workflows/furl-ci.yml",
		"gh secret set FURL_HUB_TOKEN --repo taylor/furl-ci",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("dry-run output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--body") {
		t.Fatalf("dry-run output must not pass --body to gh secret set:\n%s", got)
	}
	// Client payload values are only referenced via job env, never interpolated in run scripts.
	for _, want := range []string{
		"FURL_BRANCH: ${{ github.event.client_payload.branch }}",
		"FURL_BASE_BRANCH: ${{ github.event.client_payload.base_branch }}",
		"FURL_SNAPSHOT: ${{ github.event.client_payload.snapshot }}",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("dry-run output missing env binding %q:\n%s", want, got)
		}
	}
	stepsPart := got
	if idx := strings.Index(got, "    steps:"); idx >= 0 {
		stepsPart = got[idx:]
	}
	if strings.Contains(stepsPart, "${{") {
		t.Fatalf("workflow run steps must not interpolate ${{ }} expressions:\n%s", stepsPart)
	}
	if strings.Contains(got, "furl.commit_status") || strings.Contains(got, "furl.pull_request_comment") {
		t.Fatalf("workflow must not trigger on commit_status/pull_request_comment:\n%s", got)
	}
	for _, want := range []string{"- furl.pull_request", "- furl.push", "- furl.test"} {
		if !strings.Contains(got, want) {
			t.Fatalf("workflow missing dispatch trigger %q:\n%s", want, got)
		}
	}

	// Default generated workflow falls back from ./scripts/ci.sh to go test ./...
	defaultWorkflow := buildFurlCIWorkflow("https://hub.example.test/taylor/reef", "ubuntu-latest", defaultCICommand, "")
	for _, want := range []string{`runs-on: "ubuntu-latest"`, "./scripts/ci.sh", "go test ./...", "GitHub Actions CI failed"} {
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
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "tok_ci_scoped",
				"token": "furl_ci_scoped_secret_456",
				"scope": "ci",
				"repo":  "taylor/reef",
			})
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
		case argsContainSequence(args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-ci"):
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
		case argsContainSequence(c.Args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-ci"):
			secretCall = c
		}
		if argsContain(c.Args, "--body") {
			t.Fatalf("gh secret set must not pass --body: %v", c.Args)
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
		`runs-on: "blacksmith-4vcpu-2404"`,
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
	if secretCall.Stdin != "furl_ci_scoped_secret_456" {
		t.Fatalf("gh secret set stdin = %q, want minted ci-scoped token via stdin", secretCall.Stdin)
	}

	mu.Lock()
	reqs := append([]recordedHTTPRequest(nil), hubReqs...)
	mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("Hub API requests = %d, want 3: %+v", len(reqs), reqs)
	}
	mintReq, createReq, testReq := reqs[0], reqs[1], reqs[2]
	if mintReq.Method != http.MethodPost || mintReq.Path != "/api/v1/tokens" || mintReq.Body["repo"] != "taylor/reef" || mintReq.Body["scope"] != "ci" {
		t.Fatalf("unexpected token mint request: %+v", mintReq)
	}
	if createReq.Method != http.MethodPost || createReq.Path != "/api/v1/repos/taylor/reef/integrations" || createReq.Auth != "Bearer "+hubToken {
		t.Fatalf("unexpected create request: %+v", createReq)
	}
	if createReq.Body["kind"] != "github_actions" || createReq.Body["github_repo"] != "taylor/furl-ci" ||
		createReq.Body["secret"] != ghToken || createReq.Body["branch_filter"] != "main" {
		t.Fatalf("unexpected create body: %+v", createReq.Body)
	}
	events, ok := createReq.Body["events"].([]any)
	if !ok || len(events) != 2 || events[0] != "push" || events[1] != "pull_request" {
		t.Fatalf("create body events = %#v, want [push pull_request]", createReq.Body["events"])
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
		`branches: ["main"]`,
		"permissions:",
		"contents: read",
		"concurrency:",
		`group: "furl-mirror-main"`,
		"cancel-in-progress: false",
		`runs-on: "ubuntu-latest"`,
		"GITHUB_TOKEN: ${{ github.token }}",
		`GIT_CONFIG_COUNT: "2"`,
		"GIT_CONFIG_KEY_0: credential.helper",
		`GIT_CONFIG_VALUE_0: ""`,
		"GIT_CONFIG_KEY_1: credential.helper",
		`MIRROR_WORK="${RUNNER_TEMP:-/tmp}/furl-mirror-work"`,
		`rm -rf "$MIRROR_GIT" "$MIRROR_WORK"`,
		`cd "$MIRROR_WORK"`,
		`git clone --bare --single-branch --branch main "${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}.git" "$MIRROR_GIT"`,
		"furl init https://hub.example.test/taylor/reef",
		`furl import git --incremental --no-checkout -b main --resolve-lfs "$MIRROR_GIT"`,
		"furl push",
		"gh secret set FURL_HUB_TOKEN --repo taylor/furl-mirror",
		"gh api repos/taylor/furl-mirror/contents/.github/workflows/furl-mirror.yml",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("mirror dry-run output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "actions/checkout") {
		t.Fatalf("mirror workflow should use single-branch bare clone instead of actions/checkout:\n%s", got)
	}
	if strings.Contains(got, "--body") {
		t.Fatalf("mirror dry-run output must not pass --body to gh secret set:\n%s", got)
	}

	const hubToken = "mirror_hub_secret_token"
	const mintedMirrorToken = "furl_scoped_mirror_tok_123"
	mirrorHubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/tokens" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+hubToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["repo"] != "taylor/reef" || body["scope"] != "repo:write" {
			http.Error(w, "unexpected scope/repo", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"tok_mirror_1","token":"`+mintedMirrorToken+`","scope":"repo:write","repo":"taylor/reef"}`)
	}))
	t.Cleanup(mirrorHubSrv.Close)

	roundTripRunner := &fakeExecRunner{}
	roundTripRunner.handler = func(name string, args []string, stdin string) (string, string, error) {
		if name != "gh" {
			return "", "", fmt.Errorf("unexpected executable %s", name)
		}
		switch {
		case argsContainSequence(args, "auth", "status"):
			return "Logged in", "", nil
		case argsContainSequence(args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-mirror"):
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
		"--hub", mirrorHubSrv.URL,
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
		if strings.Contains(strings.Join(c.Args, " "), hubToken) || strings.Contains(strings.Join(c.Args, " "), mintedMirrorToken) {
			t.Fatalf("mirror secret leaked into gh argv: %v", c.Args)
		}
		switch {
		case argsContainSequence(c.Args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "taylor/furl-mirror"):
			secretCall = c
		case argsContainSequence(c.Args, "api", "--method", "PUT", "repos/taylor/furl-mirror/contents/.github/workflows/furl-mirror.yml"):
			putCall = c
		}
		if argsContain(c.Args, "--body") {
			t.Fatalf("mirror gh secret set must not pass --body: %v", c.Args)
		}
	}
	if secretCall == nil || secretCall.Stdin != mintedMirrorToken {
		t.Fatalf("mirror secret set call = %+v, want minted repo-scoped token %q", secretCall, mintedMirrorToken)
	}
	if putCall == nil {
		t.Fatalf("mirror missing workflow PUT call")
	}
	if _, ok := argValue(putCall.Args, "sha="); ok {
		t.Fatalf("mirror PUT unexpectedly included sha for missing file: %v", putCall.Args)
	}
	workflow := decodeWorkflowFromPutArgs(t, putCall.Args)
	for _, want := range []string{
		`runs-on: "ubuntu-24.04"`,
		`branches: ["main"]`,
		"furl init " + mirrorHubSrv.URL + "/taylor/reef",
		`furl import git --incremental --no-checkout -b main --resolve-lfs "$MIRROR_GIT"`,
		"furl push",
	} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("mirror PUT workflow missing %q:\n%s", want, workflow)
		}
	}
	if strings.Contains(out.String(), hubToken) || strings.Contains(out.String(), mintedMirrorToken) {
		t.Fatalf("mirror output leaked hub token:\n%s", out.String())
	}

	// Invalid branch names are rejected locally.
	if err := runHubMirrorSetup([]string{"--github", "taylor/furl-mirror", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--branch", "bad name", "--dry-run"}, runner, &bytes.Buffer{}); err == nil {
		t.Fatalf("mirror accepted invalid branch name")
	}
}

func TestHubCISetupRejectsInjectionInputs(t *testing.T) {
	runner := &fakeExecRunner{handler: func(name string, args []string, stdin string) (string, string, error) {
		t.Errorf("unexpected runner call during validation/dry-run: %s %v", name, args)
		return "", "", fmt.Errorf("unexpected runner call")
	}}
	base := func(extra ...string) []string {
		args := []string{"--github", "taylor/furl-ci", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--dry-run"}
		return append(args, extra...)
	}
	rejects := []struct {
		name string
		args []string
		want string
	}{
		{"repo newline", base("--repo", "taylor/reef\nevil"), "--repo"},
		{"repo expression", base("--repo", "taylor/${{x}}"), "--repo"},
		{"repo dotdot", base("--repo", "taylor/../evil"), "--repo"},
		{"repo colon", base("--repo", "taylor/reef:bad"), "--repo"},
		{"view shell metachar", base("--view", "dev;rm -rf /"), "--view"},
		{"view newline", base("--view", "dev\nfoo"), "--view"},
		{"view dotdot", base("--view", "dev/../etc"), "--view"},
		{"view expression", base("--view", "dev${{x}}"), "--view"},
		{"branch newline", base("--branch", "main\nevil"), "--branch"},
		{"branch expression", base("--branch", "main${{x}}"), "--branch"},
		{"runner newline", base("--runner", "ubuntu-latest\n  sneaky"), "--runner"},
		{"runner expression", base("--runner", "ubuntu-latest${{x}}"), "--runner"},
		{"command nul", base("--command", "echo safe\x00bad"), "--command"},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			err := runHubCISetup(tc.args, runner, &bytes.Buffer{})
			if err == nil {
				t.Fatalf("runHubCISetup(%v) succeeded, want rejection", tc.args)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runHubCISetup(%v) err = %v, want %q", tc.args, err, tc.want)
			}
		})
	}
	mirrorRejects := []struct {
		name string
		args []string
		want string
	}{
		{"branch expression", []string{"--github", "taylor/furl-mirror", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--branch", "main${{x}}", "--dry-run"}, "--branch"},
		{"runner expression", []string{"--github", "taylor/furl-mirror", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--runner", "ubuntu-latest${{x}}", "--dry-run"}, "--runner"},
	}
	for _, tc := range mirrorRejects {
		t.Run("mirror/"+tc.name, func(t *testing.T) {
			err := runHubMirrorSetup(tc.args, runner, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runHubMirrorSetup(%v) err = %v, want %q", tc.args, err, tc.want)
			}
		})
	}
	if len(runner.snapshot()) != 0 {
		t.Fatalf("validation invoked runner: %+v", runner.snapshot())
	}

	// Standalone CR in --command is normalized to indented newlines, never left raw.
	var out bytes.Buffer
	if err := runHubCISetup(base("--command", "echo safe\rmalicious"), runner, &out); err != nil {
		t.Fatalf("runHubCISetup command with CR: %v", err)
	}
	got := out.String()
	if strings.ContainsRune(got, '\r') {
		t.Fatalf("workflow output contains raw CR: %q", got)
	}
	if !strings.Contains(got, "          echo safe\n          malicious\n") {
		t.Fatalf("CR command not normalized to indented lines:\n%s", got)
	}
}

func TestHubCIAndMirrorHelpAndRouter(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()

	ciHelp := mustFurl(t, bin, dir, nil, "hub", "ci", "setup", "--help")
	for _, want := range []string{"furl hub ci setup", "--github", "--runner", "--command", "--view", "--branch", "--github-token", "--use-gh-token", "--create-repo", "--pr", "--write-local", "--dry-run", "--no-test", "--json"} {
		if !strings.Contains(ciHelp, want) {
			t.Fatalf("hub ci setup --help missing %q:\n%s", want, ciHelp)
		}
	}
	mirrorHelp := mustFurl(t, bin, dir, nil, "hub", "mirror", "setup", "--help")
	for _, want := range []string{"furl hub mirror setup", "--github", "--branch", "--runner", "--hub-token", "--pr", "--write-local", "--dry-run", "--json"} {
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
	if !strings.Contains(ciDry, "repository_dispatch:") || !strings.Contains(ciDry, "Report CI pending") || !strings.Contains(ciDry, "gh secret set FURL_HUB_TOKEN --repo taylor/furl-ci") || strings.Contains(ciDry, "--body") {
		t.Fatalf("router ci dry-run missing workflow/commands:\n%s", ciDry)
	}
	mirrorDry := mustFurl(t, bin, dir, nil, "hub", "mirror", "setup", "--github", "taylor/furl-mirror", "--repo", "taylor/reef", "--hub", "https://hub.example.test", "--dry-run")
	if !strings.Contains(mirrorDry, `furl import git --incremental --no-checkout -b main --resolve-lfs "$MIRROR_GIT"`) || !strings.Contains(mirrorDry, "gh secret set FURL_HUB_TOKEN") {
		t.Fatalf("router mirror dry-run missing workflow/commands:\n%s", mirrorDry)
	}
}

func TestHubSetupWorkflowScopePreflightProtectedBranchPRAndWriteLocal(t *testing.T) {
	// 1. Missing 'workflow' scope in `gh auth status` fails BEFORE mutating any secrets.
	secretSetCalled := false
	missingScopeRunner := &fakeExecRunner{handler: func(name string, args []string, stdin string) (string, string, error) {
		switch {
		case argsContainSequence(args, "auth", "status"):
			return "github.com\n  ✓ Logged in to github.com account taylor\n  - Token scopes: 'gist', 'read:org', 'repo'\n", "", nil
		case argsContainSequence(args, "secret", "set"):
			secretSetCalled = true
			return "", "", nil
		default:
			return "", "", fmt.Errorf("unexpected gh args: %v", args)
		}
	}}
	err := runHubMirrorSetup([]string{
		"--github", "taylor/furl-mirror",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--hub-token", "hub_tok",
	}, missingScopeRunner, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "gh auth refresh -s workflow") {
		t.Fatalf("expected workflow scope error, got %v", err)
	}
	if secretSetCalled {
		t.Fatal("secret set was invoked despite missing workflow scope")
	}

	// 2. --write-local works WITHOUT workflow scope and writes .github/workflows/furl-mirror.yml locally.
	tmpDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	var localOut bytes.Buffer
	if err := runHubMirrorSetup([]string{
		"--github", "taylor/furl-mirror",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--hub-token", "hub_tok",
		"--use-personal-token",
		"--write-local",
	}, missingScopeRunner, &localOut); err != nil {
		t.Fatalf("--write-local failed: %v", err)
	}
	if !secretSetCalled {
		t.Fatal("expected --write-local to still configure FURL_HUB_TOKEN secret")
	}
	rawLocal, err := os.ReadFile(".github/workflows/furl-mirror.yml")
	if err != nil || !strings.Contains(string(rawLocal), `furl import git --incremental --no-checkout -b main --resolve-lfs "$MIRROR_GIT"`) {
		t.Fatalf("local workflow read = (%q, %v)", string(rawLocal), err)
	}

	// 3. Direct PUT hitting branch protection automatically falls back to creating branch + PR.
	var createdBranch, prCreated bool
	protectedRunner := &fakeExecRunner{handler: func(name string, args []string, stdin string) (string, string, error) {
		switch {
		case argsContainSequence(args, "auth", "status"):
			return "  - Token scopes: 'repo', 'workflow'\n", "", nil
		case argsContainSequence(args, "secret", "set", "FURL_HUB_TOKEN", "--repo", "lobsterco/furl"):
			return "", "", nil
		case argsContainSequence(args, "api", "repos/lobsterco/furl/contents/.github/workflows/furl-mirror.yml"):
			return "", "HTTP 404", fmt.Errorf("not found")
		case argsContainSequence(args, "api", "--method", "PUT", "repos/lobsterco/furl/contents/.github/workflows/furl-mirror.yml") && !argsContain(args, "branch=furl/setup-mirror"):
			return "", "gh: Repository rule violations found: Changes must be made through a pull request. (HTTP 422)", fmt.Errorf("exit 1")
		case argsContainSequence(args, "api", "repos/lobsterco/furl"):
			return `{"default_branch":"main"}`, "", nil
		case argsContainSequence(args, "api", "repos/lobsterco/furl/git/ref/heads/main"):
			return `{"object":{"sha":"deadbeef1234"}}`, "", nil
		case argsContainSequence(args, "api", "--method", "POST", "repos/lobsterco/furl/git/refs"):
			createdBranch = argsContain(args, "ref=refs/heads/furl/setup-mirror") && argsContain(args, "sha=deadbeef1234")
			return `{}`, "", nil
		case argsContainSequence(args, "api", "repos/lobsterco/furl/contents/.github/workflows/furl-mirror.yml?ref=furl%2Fsetup-mirror"):
			return "", "HTTP 404", fmt.Errorf("not found")
		case argsContainSequence(args, "api", "--method", "PUT", "repos/lobsterco/furl/contents/.github/workflows/furl-mirror.yml") && argsContain(args, "branch=furl/setup-mirror"):
			return `{}`, "", nil
		case argsContainSequence(args, "pr", "create", "--repo", "lobsterco/furl", "--base", "main", "--head", "furl/setup-mirror"):
			prCreated = true
			return "https://github.com/lobsterco/furl/pull/99\n", "", nil
		default:
			return "", "", fmt.Errorf("unexpected gh args: %v", args)
		}
	}}
	var prOut bytes.Buffer
	if err := runHubMirrorSetup([]string{
		"--github", "lobsterco/furl",
		"--repo", "fivetentaylor/furl",
		"--hub", "https://hub.example.test",
		"--hub-token", "hub_tok",
		"--use-personal-token",
	}, protectedRunner, &prOut); err != nil {
		t.Fatalf("protected branch PR fallback failed: %v", err)
	}
	if !createdBranch || !prCreated || !strings.Contains(prOut.String(), "https://github.com/lobsterco/furl/pull/99") {
		t.Fatalf("PR fallback incomplete: createdBranch=%v prCreated=%v out=\n%s", createdBranch, prCreated, prOut.String())
	}

	// 4. Multi-host & multi-account `gh auth status` inspects ONLY the active github.com account.
	multiInactiveFirst := `ghe.corp.com
  ✓ Logged in to ghe.corp.com account corpuser (keyring)
  - Active account: true
  - Token scopes: 'repo'

github.com
  ✓ Logged in to github.com account alice (keyring)
  - Active account: false
  - Token scopes: 'gist', 'read:org', 'repo'

  ✓ Logged in to github.com account bob (keyring)
  - Active account: true
  - Token scopes: 'gist', 'read:org', 'repo', 'workflow'
`
	if ghAuthMissingWorkflowScope(multiInactiveFirst) {
		t.Fatal("multi-account status with active github.com account having workflow was falsely flagged")
	}
	multiActiveMissing := `github.com
  ✓ Logged in to github.com account alice (keyring)
  - Active account: false
  - Token scopes: 'repo', 'workflow'

  ✓ Logged in to github.com account bob (keyring)
  - Active account: true
  - Token scopes: 'gist', 'read:org', 'repo'
`
	if !ghAuthMissingWorkflowScope(multiActiveMissing) {
		t.Fatal("multi-account status with active github.com account missing workflow was not flagged")
	}

	// 5. `runHubCISetup` rejects --pr + --write-local together and skips /test dispatch on --write-local.
	if err := runHubCISetup([]string{
		"--github", "taylor/furl-ci",
		"--repo", "taylor/reef",
		"--hub", "https://hub.example.test",
		"--pr", "--write-local",
	}, missingScopeRunner, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("expected mutual-exclusion error for --pr --write-local, got %v", err)
	}
	testEndpointCalled := false
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/test") {
			testEndpointCalled = true
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/tokens" {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"tok_ci_local","token":"furl_ci_local_secret","scope":"ci","repo":"taylor/reef"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"int_local_123"}`)
	}))
	t.Cleanup(hubSrv.Close)
	var ciLocalOut bytes.Buffer
	if err := runHubCISetup([]string{
		"--github", "taylor/furl-ci",
		"--repo", "taylor/reef",
		"--hub", hubSrv.URL,
		"--hub-token", "hub_tok",
		"--github-token", "ghp_tok",
		"--write-local",
	}, missingScopeRunner, &ciLocalOut); err != nil {
		t.Fatalf("runHubCISetup --write-local failed: %v", err)
	}
	if testEndpointCalled {
		t.Fatal("runHubCISetup --write-local unexpectedly invoked /test dispatch")
	}
	if !strings.Contains(ciLocalOut.String(), "test dispatch skipped") {
		t.Fatalf("runHubCISetup --write-local output missing skip notice:\n%s", ciLocalOut.String())
	}

	// 6. JSON 404 (e.g. typoed --repo) from POST /api/v1/tokens FAILS CLOSED and never pushes the personal PAT.
	secretLeaked := false
	failClosedRunner := &fakeExecRunner{handler: func(name string, args []string, stdin string) (string, string, error) {
		switch {
		case argsContainSequence(args, "auth", "status"):
			return "  - Token scopes: 'repo', 'workflow'\n", "", nil
		case argsContainSequence(args, "secret", "set"):
			secretLeaked = true
			return "", "", nil
		default:
			return "", "", fmt.Errorf("unexpected gh args: %v", args)
		}
	}}
	notFoundHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"repository not found"}`)
	}))
	t.Cleanup(notFoundHub.Close)
	if err := runHubMirrorSetup([]string{
		"--github", "lobsterco/furl",
		"--repo", "taylor/typo-repo",
		"--hub", notFoundHub.URL,
		"--hub-token", "personal_pat_must_not_leak",
	}, failClosedRunner, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "repository not found") {
		t.Fatalf("expected fail-closed error on JSON 404 from /api/v1/tokens, got %v", err)
	}
	if secretLeaked {
		t.Fatal("personal PAT was leaked to gh secret set after JSON 404 from /api/v1/tokens")
	}
}
