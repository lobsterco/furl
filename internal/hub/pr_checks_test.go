package hub_test

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
)

func TestRequiredCheckPatternsNegationAndUnseenTypoIndicator(t *testing.T) {
	ctx := context.Background()
	st := newStackedTestEnv(t)

	rb, err := st.env.RecreateRepo(ctx, st.team.Owner, "check-rules", "Repo for required check pattern rules", "public")
	if err != nil {
		t.Fatalf("RecreateRepo: %v", err)
	}
	baseTree := seed.FileTree{}.SetString("README.md", "# Check Rules\n")
	baseSnap, err := rb.Commit(ctx, "main", st.team.Owner, "initial", nil, baseTree)
	if err != nil {
		t.Fatalf("Commit base: %v", err)
	}
	headTree := baseTree.Clone().SetString("README.md", "# Check Rules\n\nchange\n")
	headSnap, err := rb.Commit(ctx, "feat/rules", st.team.Owner, "change", []string{baseSnap}, headTree)
	if err != nil {
		t.Fatalf("Commit head: %v", err)
	}
	if _, err := rb.OpenPR(ctx, st.team.Owner, "Exercise required check patterns", "Rules test", "feat/rules", "main", ""); err != nil {
		t.Fatalf("OpenPR: %v", err)
	}
	for _, cs := range []db.CommitStatus{
		{RepoID: rb.Repo.ID, SnapshotHash: headSnap, Context: "ci/preview-deploy", State: "failure", Description: "preview deploy failed"},
		{RepoID: rb.Repo.ID, SnapshotHash: headSnap, Context: "ci/unit", State: "success", Description: "unit tests passed"},
	} {
		if _, err := st.pg.UpsertCommitStatus(ctx, cs); err != nil {
			t.Fatalf("UpsertCommitStatus(%s): %v", cs.Context, err)
		}
	}

	// Save a rule with an explicit required typo pattern plus a negated check.
	resp, _ := rwPostForm(t, st.client, st.ts.URL, "/taylor/check-rules/settings/branches", st.cookie, nil, url.Values{
		"pattern":              {"main"},
		"require_pr":           {"on"},
		"require_ci":           {"on"},
		"required_checks_list": {"!ci/preview-deploy\nci/type-check-typo"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST settings/branches = %d, want 303", resp.StatusCode)
	}
	rules, err := st.pg.ListBranchRules(ctx, rb.Repo.ID)
	if err != nil || len(rules) != 1 {
		t.Fatalf("ListBranchRules = (%+v, %v), want 1 rule", rules, err)
	}
	if got := rules[0].RequiredChecks; len(got) != 2 || got[0] != "!ci/preview-deploy" || got[1] != "ci/type-check-typo" {
		t.Fatalf("saved RequiredChecks = %#v, want [!ci/preview-deploy ci/type-check-typo]", got)
	}

	// Settings page embeds reported repo contexts in data-known-checks and flags
	// the unmatched typo chip with an unseen badge while the negated real check matches.
	settingsHTML := st.getHTML(t, "/taylor/check-rules/settings")
	marker := `data-known-checks="`
	idx := strings.Index(settingsHTML, marker)
	if idx == -1 {
		t.Fatal("settings page missing data-known-checks attribute")
	}
	rest := settingsHTML[idx+len(marker):]
	end := strings.Index(rest, `"`)
	if end == -1 {
		t.Fatal("unterminated data-known-checks attribute")
	}
	knownJSON := html.UnescapeString(rest[:end])
	for _, want := range []string{"ci/preview-deploy", "ci/unit"} {
		if !strings.Contains(knownJSON, want) {
			t.Fatalf("data-known-checks = %q, missing %q", knownJSON, want)
		}
	}
	for _, want := range []string{
		"!ci/preview-deploy",
		"ci/type-check-typo",
		"check-chip-neg",
		"check-chip-unseen",
		"⚠ unseen",
		"data-rule-edit",
		"onclick=\"editBranchRule(this)\"",
		"req-checks-picker",
		"req-checks-list",
		`data-check-mode="all"`,
	} {
		if !strings.Contains(settingsHTML, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if strings.Contains(settingsHTML, "check-chip-neg check-chip-unseen") {
		t.Fatal("negated check !ci/preview-deploy should match a known context, not be flagged unseen")
	}

	// Merge is blocked while the explicit typo check is missing, and the PR page
	// shows waiting + never-seen indicators.
	resp, _ = rwPostForm(t, st.client, st.ts.URL, "/taylor/check-rules/pull/1/merge", st.cookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST merge = %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "err=") || !strings.Contains(loc, "type-check-typo") {
		t.Fatalf("merge redirect = %q, want err mentioning waiting for ci/type-check-typo", loc)
	}
	if pr, err := st.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, 1); err != nil || pr.State != "open" {
		t.Fatalf("PR after blocked merge = (%+v, %v), want open", pr, err)
	}
	// API merge must enforce the exact same required-check gate (409 Conflict).
	apiReq, _ := http.NewRequest(http.MethodPost, st.ts.URL+"/api/v1/repos/taylor/check-rules/pulls/1/merge", nil)
	apiReq.Header.Set("Authorization", "Bearer "+st.token)
	apiResp, err := st.client.Do(apiReq)
	if err != nil {
		t.Fatalf("POST API merge: %v", err)
	}
	apiBodyBytes, _ := io.ReadAll(apiResp.Body)
	_ = apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusConflict || !strings.Contains(string(apiBodyBytes), "ci/type-check-typo") {
		t.Fatalf("POST API merge = (%d, %q), want 409 mentioning ci/type-check-typo", apiResp.StatusCode, string(apiBodyBytes))
	}
	prHTML := st.getHTML(t, "/taylor/check-rules/pull/1")
	for _, want := range []string{
		"Waiting for required checks",
		"1 waiting",
		"ci/type-check-typo",
		"waiting",
		"never seen on repo",
		"pr-check-req-required",
		"pr-check-req-optional",
		"ci/preview-deploy",
	} {
		if !strings.Contains(prHTML, want) {
			t.Fatalf("PR page missing %q", want)
		}
	}

	// Update the rule to negation-only: the failing negated check becomes optional
	// and no longer blocks the merge.
	resp, _ = rwPostForm(t, st.client, st.ts.URL, "/taylor/check-rules/settings/branches", st.cookie, nil, url.Values{
		"pattern":              {"main"},
		"require_pr":           {"on"},
		"require_ci":           {"on"},
		"required_checks_list": {"!ci/preview-deploy"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST settings/branches update = %d, want 303", resp.StatusCode)
	}
	prHTML = st.getHTML(t, "/taylor/check-rules/pull/1")
	for _, want := range []string{
		"All required checks passed",
		"1 required passing",
		"1 optional failing",
		"pr-check-req-optional",
		"ci/preview-deploy",
	} {
		if !strings.Contains(prHTML, want) {
			t.Fatalf("PR page after negation-only rule missing %q", want)
		}
	}
	resp, _ = rwPostForm(t, st.client, st.ts.URL, "/taylor/check-rules/pull/1/merge", st.cookie, nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST merge with negation-only rule = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); strings.Contains(loc, "err=") {
		t.Fatalf("merge with negation-only rule failed: %q", loc)
	}
	if pr, err := st.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, 1); err != nil || pr.State != "merged" {
		t.Fatalf("PR after merge = (%+v, %v), want merged", pr, err)
	}
}

func TestPRChecksPanelAndCollapsibleMetadataDisclosure(t *testing.T) {
	ctx := context.Background()
	st := newStackedTestEnv(t)

	rb, err := st.env.RecreateRepo(ctx, st.team.Owner, "checks-demo", "Demo repo for PR checks & metadata", "public")
	if err != nil {
		t.Fatalf("EnsureRepo: %v", err)
	}
	baseTree := seed.FileTree{}.SetString("README.md", "# Demo\n")
	baseSnap, err := rb.Commit(ctx, "main", st.team.Owner, "initial import", nil, baseTree, seed.CommitOptions{
		Meta: map[string]string{
			"git_sha": "e003875e619e107446eb08fdee7519dde8227183",
		},
	})
	if err != nil {
		t.Fatalf("Commit base: %v", err)
	}
	headTree := baseTree.Clone().SetString("README.md", "# Demo\n\nWith CI checks.\n")
	headSnap, err := rb.Commit(ctx, "feat/ci-panel", st.team.Owner, "add checks panel", []string{baseSnap}, headTree, seed.CommitOptions{
		Meta: map[string]string{
			"lr": "3e-4",
		},
	})
	if err != nil {
		t.Fatalf("Commit head: %v", err)
	}
	if _, err := rb.OpenPR(ctx, st.team.Owner, "Exercise multi-provider CI checks", "Testing GitHub Actions + Buildkite", "feat/ci-panel", "main", ""); err != nil {
		t.Fatalf("OpenPR: %v", err)
	}

	// Record heterogeneous CI providers on PR head + base: GitHub Actions, Buildkite,
	// and a hostile javascript: target_url that MUST NOT become a clickable link.
	for _, cs := range []db.CommitStatus{
		{
			RepoID:       rb.Repo.ID,
			SnapshotHash: headSnap,
			Context:      "github-actions",
			State:        "success",
			Description:  "Blacksmith 4vcpu run passed",
			TargetURL:    "https://github.com/lobsterco/furl/actions/runs/49931757975",
		},
		{
			RepoID:       rb.Repo.ID,
			SnapshotHash: headSnap,
			Context:      "buildkite/deploy",
			State:        "pending",
			Description:  "Running staging smoke suite",
			TargetURL:    "https://buildkite.com/lobsterco/furl/builds/108",
		},
		{
			RepoID:       rb.Repo.ID,
			SnapshotHash: headSnap,
			Context:      "ci/unsafe-url",
			State:        "failure",
			Description:  "Lint check failed",
			TargetURL:    "javascript:alert(1)",
		},
		{
			RepoID:       rb.Repo.ID,
			SnapshotHash: baseSnap,
			Context:      "github-actions",
			State:        "success",
			Description:  "Main branch green",
			TargetURL:    "https://github.com/lobsterco/furl/actions/runs/10001",
		},
	} {
		if _, err := st.pg.UpsertCommitStatus(ctx, cs); err != nil {
			t.Fatalf("UpsertCommitStatus(%s): %v", cs.Context, err)
		}
	}

	// 1. PR detail page renders provider-agnostic Checks panel with clickable Details links,
	// blocks javascript: URLs, and puts Metadata behind a collapsed toggle button preserving all keys.
	resp, body := getBody(t, st.client, st.ts.URL+"/taylor/checks-demo/pull/1", st.cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET PR #1 = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		`<details class="pr-checks-panel pr-checks-failure">`,
		`Some checks failed`,
		`1 failing · 1 in progress · 1 passing`,
		`github-actions`,
		`Blacksmith 4vcpu run passed`,
		`href="https://github.com/lobsterco/furl/actions/runs/49931757975"`,
		`buildkite/deploy`,
		`Running staging smoke suite`,
		`href="https://buildkite.com/lobsterco/furl/builds/108"`,
		`Details ↗`,
		`ci/unsafe-url`,
		`Lint check failed`,
		`onclick="openPRMetaModal()"`,
		`id="pr-meta-modal"`,
		`git_sha`,
		`e003875e619e107446eb08fdee7519dde8227183`,
		`<dt>lr</dt>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET PR #1 missing %q", want)
		}
	}
	if strings.Contains(body, `class="pr-checks-panel pr-checks-failure" open`) {
		t.Fatal("GET PR #1 should default the checks panel to closed")
	}
	// Failing checks should appear before pending checks, which appear before passing checks.
	failIdx := strings.Index(body, `ci/unsafe-url`)
	pendIdx := strings.Index(body, `buildkite/deploy`)
	passIdx := strings.Index(body, `github-actions`)
	if !(failIdx > 0 && pendIdx > failIdx && passIdx > pendIdx) {
		t.Fatalf("expected failure (%d) < pending (%d) < success (%d) ordering in checks list", failIdx, pendIdx, passIdx)
	}
	if strings.Contains(body, "pr-meta-drawer") {
		t.Fatal("GET PR #1 still renders obsolete pr-meta-drawer")
	}
	if strings.Contains(body, "javascript:alert") {
		t.Fatal("GET PR #1 leaked unsafe javascript: target_url into HTML")
	}

	// 2. Repo page and Commits page turn valid TargetURL status pills into clickable links.
	resp, repoBody := getBody(t, st.client, st.ts.URL+"/taylor/checks-demo", st.cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET repo = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(repoBody, `href="https://github.com/lobsterco/furl/actions/runs/10001"`) || !strings.Contains(repoBody, `github-actions: success ↗`) {
		t.Fatal("GET repo missing clickable commit status pill link")
	}

	resp, commitsBody := getBody(t, st.client, st.ts.URL+"/taylor/checks-demo/commits/main", st.cookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET commits = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(commitsBody, `href="https://github.com/lobsterco/furl/actions/runs/10001"`) {
		t.Fatal("GET commits missing clickable commit status pill link")
	}
}
