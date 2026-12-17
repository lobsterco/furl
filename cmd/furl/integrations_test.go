package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPromptLinearAPIKeyBrowserJump(t *testing.T) {
	var openedURL, openedBase string
	openFn := func(rawURL, expectedBaseURL string) error {
		openedURL = rawURL
		openedBase = expectedBaseURL
		return nil
	}

	// 1. Interactive Enter -> opens linear.app/settings/api -> reads secret without echoing it.
	var errOut bytes.Buffer
	key, err := promptLinearAPIKey(
		context.Background(),
		strings.NewReader("\n"),
		&errOut,
		false,
		openFn,
		func(context.Context) (string, error) { return "  lin_api_secret_999 \n", nil },
	)
	if err != nil {
		t.Fatalf("promptLinearAPIKey: %v", err)
	}
	if key != "lin_api_secret_999" {
		t.Fatalf("key = %q, want lin_api_secret_999", key)
	}
	if openedURL != linearAPIKeysURL || openedBase != linearAPIBaseURL {
		t.Fatalf("opened (%q, %q), want (%q, %q)", openedURL, openedBase, linearAPIKeysURL, linearAPIBaseURL)
	}
	if strings.Contains(errOut.String(), "lin_api_secret_999") {
		t.Fatalf("prompt echoed secret to stderr:\n%s", errOut.String())
	}
	if !strings.Contains(errOut.String(), "Press Enter to open https://linear.app/settings/api in your browser") {
		t.Fatalf("prompt missing Enter-to-open line:\n%s", errOut.String())
	}

	// 2. --no-browser skips opening browser and still reads secret.
	openedURL = ""
	errOut.Reset()
	key, err = promptLinearAPIKey(
		context.Background(),
		strings.NewReader(""),
		&errOut,
		true,
		openFn,
		func(context.Context) (string, error) { return "lin_api_nobrowser", nil },
	)
	if err != nil || key != "lin_api_nobrowser" || openedURL != "" {
		t.Fatalf("noBrowser = (%q, %v, opened=%q)", key, err, openedURL)
	}

	// 3. Ctrl-D (EOF) cancels cleanly without launching browser or calling readSecretFn.
	openedURL = ""
	secretCalled := false
	errOut.Reset()
	if _, err := promptLinearAPIKey(
		context.Background(),
		strings.NewReader(""),
		&errOut,
		false,
		openFn,
		func(context.Context) (string, error) { secretCalled = true; return "", nil },
	); err == nil {
		t.Fatal("expected error on EOF")
	}
	if openedURL != "" || secretCalled {
		t.Fatalf("EOF unexpectedly opened=%q secretCalled=%v", openedURL, secretCalled)
	}

	// 4. Ctrl-C (ctx cancellation) unblocks immediately at the Enter prompt without launching browser.
	openedURL = ""
	errOut.Reset()
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := promptLinearAPIKey(
		ctx,
		pr,
		&errOut,
		false,
		openFn,
		func(context.Context) (string, error) { secretCalled = true; return "", nil },
	); err == nil {
		t.Fatal("expected error on cancelled ctx")
	}
	if openedURL != "" || secretCalled {
		t.Fatalf("cancelled ctx unexpectedly opened=%q secretCalled=%v", openedURL, secretCalled)
	}

	// 5. Ctrl-C (ctx cancellation) during the API key secret read waits for cleanup/restore before returning.
	errOut.Reset()
	ctx2, cancel2 := context.WithCancel(context.Background())
	restored := false
	if _, err := promptLinearAPIKey(
		ctx2,
		strings.NewReader(""),
		&errOut,
		true,
		openFn,
		func(rctx context.Context) (string, error) {
			cancel2()
			<-rctx.Done()
			restored = true
			return "", rctx.Err()
		},
	); err == nil {
		t.Fatal("expected error when ctx cancelled during secret read")
	}
	if !restored {
		t.Fatal("promptLinearAPIKey returned before readSecretFn finished cleanup/ECHO restore")
	}

	// 6. Unbuffered Enter read does not consume type-ahead bytes intended for readSecretFn.
	errOut.Reset()
	shared := strings.NewReader("\nlin_api_typeahead\n")
	key, err = promptLinearAPIKey(
		context.Background(),
		shared,
		&errOut,
		false,
		openFn,
		func(context.Context) (string, error) {
			rest, rerr := io.ReadAll(shared)
			return string(rest), rerr
		},
	)
	if err != nil || key != "lin_api_typeahead" {
		t.Fatalf("typeahead = (%q, %v), want lin_api_typeahead", key, err)
	}
}

func TestHubLinearSlackWebhookAndCIIntegrationCLIs(t *testing.T) {
	const hubTok = "hub_admin_tok_xyz"
	const linearKey = "lin_api_super_secret_123"
	const webhookSecret = "whsec_super_secret_456"

	var (
		gotLinearPut   map[string]any
		gotSlackCreate map[string]any
		gotHookCreate  map[string]any
		deletedPaths   []string
		testedPaths    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+hubTok {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/repos/taylor/ocean/integrations/linear":
			_ = json.NewDecoder(r.Body).Decode(&gotLinearPut)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"configured":          true,
				"workspace_slug":      "lobsterco",
				"team_keys":           []string{"ENG", "OPS"},
				"has_api_key":         true,
				"auto_attach_pr":      true,
				"transition_on_open":  true,
				"transition_on_merge": true,
				"only_closing_words":  true,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/ocean/integrations/linear":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"configured":          true,
				"workspace_slug":      "lobsterco",
				"team_keys":           []string{"ENG", "OPS"},
				"has_api_key":         true,
				"auto_attach_pr":      true,
				"transition_on_open":  true,
				"transition_on_merge": true,
				"only_closing_words":  true,
				"last_sync_status":    "Synced 2 issue(s)",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/taylor/ocean/integrations/linear":
			deletedPaths = append(deletedPaths, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/taylor/ocean/integrations":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["kind"] == "slack" {
				gotSlackCreate = body
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":         "int_slack_1",
					"kind":       "slack",
					"name":       body["name"],
					"target_url": body["target_url"],
					"events":     body["events"],
				})
			} else {
				gotHookCreate = body
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":         "int_hook_1",
					"kind":       "webhook",
					"name":       body["name"],
					"target_url": body["target_url"],
					"events":     body["events"],
					"has_secret": true,
				})
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/test"):
			testedPaths = append(testedPaths, r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "whd_1",
				"status_code": 200,
				"duration_ms": 14,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/ocean/integrations":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"integrations": []map[string]any{
					{"id": "int_slack_1", "kind": "slack", "name": "#eng", "enabled": true, "target_url": "https://hooks.slack.com/services/T/B/X", "events": []string{"push"}},
					{"id": "int_ci_1", "kind": "github_actions", "name": "Blacksmith", "enabled": true, "target_url": "https://api.github.com/repos/lobsterco/furl-ci/dispatches", "events": []string{"pull_request"}},
				},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/repos/taylor/ocean/integrations/"):
			deletedPaths = append(deletedPaths, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// 1. Linear setup + status + rm (never prints API key).
	var out, errOut bytes.Buffer
	if err := runHubLinearSetup([]string{
		"--repo", "taylor/ocean",
		"--hub", srv.URL,
		"--hub-token", hubTok,
		"--api-key", linearKey,
		"--only-closing",
	}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("runHubLinearSetup: %v", err)
	}
	if gotLinearPut["api_key"] != linearKey || gotLinearPut["only_closing_words"] != true {
		t.Fatalf("unexpected linear PUT payload: %+v", gotLinearPut)
	}
	if strings.Contains(out.String(), linearKey) || !strings.Contains(out.String(), "workspace: lobsterco") {
		t.Fatalf("linear setup output invalid or leaked key:\n%s", out.String())
	}

	out.Reset()
	if err := runHubLinearStatus([]string{"--repo", "taylor/ocean", "--hub", srv.URL, "--hub-token", hubTok}, &out); err != nil {
		t.Fatalf("runHubLinearStatus: %v", err)
	}
	if !strings.Contains(out.String(), "Synced 2 issue(s)") {
		t.Fatalf("linear status missing last_sync:\n%s", out.String())
	}

	out.Reset()
	if err := runHubLinearDelete([]string{"--repo", "taylor/ocean", "--hub", srv.URL, "--hub-token", hubTok}, &out); err != nil {
		t.Fatalf("runHubLinearDelete: %v", err)
	}

	// 2. Slack setup + ls + test + rm.
	out.Reset()
	if err := runHubNotifySetup("slack", "hub slack setup", []string{
		"--repo", "taylor/ocean",
		"--hub", srv.URL,
		"--hub-token", hubTok,
		"--url", "https://hooks.slack.com/services/T/B/X",
		"--name", "#eng",
		"--events", "push,pull_request",
	}, &out); err != nil {
		t.Fatalf("slack setup: %v", err)
	}
	if gotSlackCreate["kind"] != "slack" || !strings.Contains(out.String(), "test delivery sent (HTTP 200") {
		t.Fatalf("slack setup mismatch: req=%+v out=\n%s", gotSlackCreate, out.String())
	}

	// 3. Custom webhook setup (never prints secret).
	out.Reset()
	if err := runHubNotifySetup("webhook", "hub webhook setup", []string{
		"--repo", "taylor/ocean",
		"--hub", srv.URL,
		"--hub-token", hubTok,
		"--url", "https://hooks.example.com/furl",
		"--secret", webhookSecret,
		"--no-test",
	}, &out); err != nil {
		t.Fatalf("webhook setup: %v", err)
	}
	if gotHookCreate["secret"] != webhookSecret || strings.Contains(out.String(), webhookSecret) {
		t.Fatalf("webhook setup secret mishandled: req=%+v out=\n%s", gotHookCreate, out.String())
	}

	// 4. `ci ls`, `ci test`, `ci rm` filter strictly to github_actions.
	out.Reset()
	if err := runHubIntegrationList("github_actions", "hub ci ls", []string{"--repo", "taylor/ocean", "--hub", srv.URL, "--hub-token", hubTok}, &out); err != nil {
		t.Fatalf("ci ls: %v", err)
	}
	if !strings.Contains(out.String(), "int_ci_1") || strings.Contains(out.String(), "int_slack_1") {
		t.Fatalf("ci ls failed to filter github_actions:\n%s", out.String())
	}
	out.Reset()
	if err := runHubIntegrationTest("hub ci test", []string{"--repo", "taylor/ocean", "--hub", srv.URL, "--hub-token", hubTok, "int_ci_1"}, &out); err != nil {
		t.Fatalf("ci test: %v", err)
	}
	out.Reset()
	if err := runHubIntegrationDelete("hub ci rm", []string{"--repo", "taylor/ocean", "--hub", srv.URL, "--hub-token", hubTok, "int_ci_1"}, &out); err != nil {
		t.Fatalf("ci rm: %v", err)
	}
	if len(testedPaths) != 2 || len(deletedPaths) != 2 {
		t.Fatalf("unexpected tested=%v deleted=%v", testedPaths, deletedPaths)
	}
}

func TestHubSlackOAuthCLIFlow(t *testing.T) {
	const hubTok = "hub_admin_tok_slack"
	pollCount := 0
	var tsURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+hubTok {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/taylor/ocean/integrations/slack/oauth/start":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"oauth_enabled": true,
				"flow_id":       "sof_123",
				"authorize_url": tsURL + "/auth/slack/start?flow=sof_123",
				"expires_in":    60,
				"interval":      1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/ocean/integrations/slack/oauth/poll/sof_123":
			pollCount++
			if pollCount == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":         "completed",
				"integration_id": "int_slack_oauth_1",
				"channel":        "#eng-alerts",
				"team":           "Lobster Computer",
				"events":         []string{"push", "pull_request"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	tsURL = srv.URL
	t.Cleanup(srv.Close)

	var opened string
	var out, errOut bytes.Buffer
	target := hubCITarget{Owner: "taylor", Repo: "ocean", BaseURL: srv.URL, Token: hubTok}
	if err := runHubSlackOAuthSetup(
		context.Background(),
		target,
		"",
		[]string{"push", "pull_request"},
		"",
		true,
		false,
		false,
		strings.NewReader("\n"),
		&out,
		&errOut,
		true,
		func(rawURL, expectedBaseURL string) error {
			opened = rawURL
			return nil
		},
	); err != nil {
		t.Fatalf("runHubSlackOAuthSetup: %v", err)
	}
	if opened != srv.URL+"/auth/slack/start?flow=sof_123" {
		t.Fatalf("opened = %q", opened)
	}
	for _, want := range []string{"configured slack integration for taylor/ocean", "int_slack_oauth_1", "#eng-alerts (Lobster Computer)"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out.String())
		}
	}

	// Unconfigured Hub returns clear error pointing to --url.
	unconfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"oauth_enabled":false}`)
	}))
	t.Cleanup(unconfSrv.Close)
	if err := runHubSlackOAuthSetup(
		context.Background(),
		hubCITarget{Owner: "taylor", Repo: "ocean", BaseURL: unconfSrv.URL, Token: hubTok},
		"", []string{"push"}, "", true, true, false,
		strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, false, nil,
	); err == nil || !strings.Contains(err.Error(), "--url") {
		t.Fatalf("expected --url hint when oauth disabled, got %v", err)
	}

	// Cross-origin authorize_url from a misconfigured/hostile Hub is rejected BEFORE printing or opening.
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"oauth_enabled":true,"flow_id":"sof_evil","authorize_url":"https://evil.example/phish","expires_in":60,"interval":1}`)
	}))
	t.Cleanup(evilSrv.Close)
	var evilErrOut bytes.Buffer
	if err := runHubSlackOAuthSetup(
		context.Background(),
		hubCITarget{Owner: "taylor", Repo: "ocean", BaseURL: evilSrv.URL, Token: hubTok},
		"", []string{"push"}, "", true, true, false,
		strings.NewReader(""), &bytes.Buffer{}, &evilErrOut, false, nil,
	); err == nil {
		t.Fatal("expected error for cross-origin authorize_url")
	}
	if strings.Contains(evilErrOut.String(), "evil.example") {
		t.Fatalf("printed rejected cross-origin authorize_url:\n%s", evilErrOut.String())
	}
}
