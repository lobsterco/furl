package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
)

func TestLinearAndIntegrationsAPIAndSettingsUIParity(t *testing.T) {
	ctx := context.Background()
	st := newStackedTestEnv(t)

	rp, err := st.env.RecreateRepo(ctx, st.team.Owner, "integ-ui", "Repo for CLI-first integrations & settings UI", "public")
	if err != nil {
		t.Fatalf("RecreateRepo: %v", err)
	}

	// Non-admin collaborator cannot access Linear or Integrations admin APIs.
	aliceTok, alicePre, aliceHash := hub.NewAPIToken()
	if _, err := st.pg.CreateAPIToken(ctx, db.APIToken{UserID: st.team.Alice.ID, Name: "alice", TokenPrefix: alicePre, TokenHash: aliceHash, Scopes: "repo:write"}); err != nil {
		t.Fatalf("CreateAPIToken alice: %v", err)
	}
	if code, _ := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/repos/taylor/integ-ui/integrations/linear", aliceTok, nil); code != http.StatusForbidden {
		t.Fatalf("non-admin GET linear = %d, want 403", code)
	}

	// 1. Initial GET Linear returns configured=false.
	code, body := tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/repos/taylor/integ-ui/integrations/linear", st.token, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"configured":false`) {
		t.Fatalf("initial GET linear = %d: %s", code, string(body))
	}

	// 2. PUT Linear (autolinks-only with toggles) saves cleanly and masks secrets.
	fFalse := false
	fTrue := true
	code, body = tokenAPIRequest(t, st.client, http.MethodPut, st.ts.URL+"/api/v1/repos/taylor/integ-ui/integrations/linear", st.token, map[string]any{
		"workspace_slug":      "lobsterco",
		"team_keys":           []string{"ENG", "INFRA"},
		"auto_attach_pr":      &fTrue,
		"transition_on_open":  &fFalse,
		"transition_on_merge": &fTrue,
		"only_closing_words":  &fTrue,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT linear = %d: %s", code, string(body))
	}
	var linResp struct {
		Configured        bool     `json:"configured"`
		WorkspaceSlug     string   `json:"workspace_slug"`
		TeamKeys          []string `json:"team_keys"`
		HasAPIKey         bool     `json:"has_api_key"`
		AutoAttachPR      bool     `json:"auto_attach_pr"`
		TransitionOnOpen  bool     `json:"transition_on_open"`
		TransitionOnMerge bool     `json:"transition_on_merge"`
		OnlyClosingWords  bool     `json:"only_closing_words"`
	}
	if err := json.Unmarshal(body, &linResp); err != nil {
		t.Fatalf("decode linear response: %v", err)
	}
	if !linResp.Configured || linResp.WorkspaceSlug != "lobsterco" || len(linResp.TeamKeys) != 2 ||
		!linResp.AutoAttachPR || linResp.TransitionOnOpen || !linResp.TransitionOnMerge || !linResp.OnlyClosingWords {
		t.Fatalf("unexpected linear response: %+v", linResp)
	}

	// 3. Create GitHub Actions + Slack integrations and toggle via PATCH.
	gha, err := st.pg.CreateRepoIntegration(ctx, db.RepoIntegration{
		RepoID:    rp.Repo.ID,
		Kind:      "github_actions",
		Name:      "Blacksmith CI",
		TargetURL: "https://api.github.com/repos/lobsterco/furl-ci/dispatches",
		Events:    []string{"push", "pull_request"},
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("CreateRepoIntegration gha: %v", err)
	}
	slack, err := st.pg.CreateRepoIntegration(ctx, db.RepoIntegration{
		RepoID:    rp.Repo.ID,
		Kind:      "slack",
		Name:      "#eng-alerts",
		TargetURL: "https://hooks.slack.com/services/T000/B000/XXXX",
		Events:    []string{"push", "pull_request"},
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("CreateRepoIntegration slack: %v", err)
	}
	code, body = tokenAPIRequest(t, st.client, http.MethodPatch, st.ts.URL+"/api/v1/repos/taylor/integ-ui/integrations/"+slack.ID, st.token, map[string]any{"enabled": false})
	if code != http.StatusOK || !strings.Contains(string(body), `"enabled":false`) {
		t.Fatalf("PATCH integration toggle = %d: %s", code, string(body))
	}
	_ = gha

	// 4. Settings UI accurately reflects Blacksmith CI (`lobsterco/furl-ci`), Linear state, and Slack state + CLI snippets.
	resp, settingsHTML := getBody(t, st.client, st.ts.URL+"/taylor/integ-ui/settings", st.cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET settings = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		"GitHub Actions / Blacksmith CI",
		"1 connected",
		"lobsterco/furl-ci",
		"furl hub ci setup --github owner/furl-ci --runner blacksmith-4vcpu-ubuntu-2404",
		"furl hub mirror setup --github owner/repo",
		"furl hub linear setup --repo taylor/integ-ui",
		"furl hub slack setup --repo taylor/integ-ui",
		"furl hub webhook setup --repo taylor/integ-ui",
		"lobsterco",
		"ENG",
		"INFRA",
		"Closing words only",
		"#eng-alerts",
		"disabled",
	} {
		if !strings.Contains(settingsHTML, want) {
			t.Fatalf("settings UI missing %q", want)
		}
	}

	// 5. PUT Linear with clear_api_key=true preserves existing workspace and teams cleanly.
	code, body = tokenAPIRequest(t, st.client, http.MethodPut, st.ts.URL+"/api/v1/repos/taylor/integ-ui/integrations/linear", st.token, map[string]any{
		"clear_api_key": true,
	})
	if code != http.StatusOK || !strings.Contains(string(body), `"workspace_slug":"lobsterco"`) || !strings.Contains(string(body), `"has_api_key":false`) {
		t.Fatalf("PUT linear clear_api_key = %d: %s", code, string(body))
	}

	// 6. Repo-scoped tokens (even repo:write owned by repo admin) are rejected with 403 on all Linear & PATCH integration routes.
	scopedPlain, scopedPre, scopedHash := hub.NewAPIToken()
	if _, err := st.pg.CreateAPIToken(ctx, db.APIToken{UserID: st.team.Owner.ID, Name: "scoped-write", TokenPrefix: scopedPre, TokenHash: scopedHash, Scopes: "repo:write", RepoID: rp.Repo.ID}); err != nil {
		t.Fatalf("CreateAPIToken scoped: %v", err)
	}
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/repos/taylor/integ-ui/integrations/linear", nil},
		{http.MethodPut, "/api/v1/repos/taylor/integ-ui/integrations/linear", map[string]any{"workspace_slug": "evil", "team_keys": []string{"ENG"}}},
		{http.MethodDelete, "/api/v1/repos/taylor/integ-ui/integrations/linear", nil},
		{http.MethodPatch, "/api/v1/repos/taylor/integ-ui/integrations/" + slack.ID, map[string]any{"enabled": true}},
	} {
		if got, respBody := tokenAPIRequest(t, st.client, tc.method, st.ts.URL+tc.path, scopedPlain, tc.body); got != http.StatusForbidden {
			t.Fatalf("repo-scoped token %s %s = %d (want 403): %s", tc.method, tc.path, got, string(respBody))
		}
	}

	// 7. DELETE Linear removes it cleanly.
	if code, body := tokenAPIRequest(t, st.client, http.MethodDelete, st.ts.URL+"/api/v1/repos/taylor/integ-ui/integrations/linear", st.token, nil); code != http.StatusNoContent {
		t.Fatalf("DELETE linear = %d: %s", code, string(body))
	}
	code, body = tokenAPIRequest(t, st.client, http.MethodGet, st.ts.URL+"/api/v1/repos/taylor/integ-ui/integrations/linear", st.token, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"configured":false`) {
		t.Fatalf("GET linear after delete = %d: %s", code, string(body))
	}
}
