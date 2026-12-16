package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

type stackedTestEnv struct {
	pg       *db.Store
	blobRoot store.Store
	env      *seed.Env
	team     *seed.Team
	ts       *httptest.Server
	client   *http.Client
	cookie   *http.Cookie
	token    string
}

func newStackedTestEnv(t *testing.T) *stackedTestEnv {
	t.Helper()
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "stack-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("stacked-pr-test-secret-key-32b!!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	env := &seed.Env{
		DB:                 pg,
		ManagedStore:       blobRoot,
		BaseURL:            ts.URL,
		PrimaryAdminHandle: "taylor",
		Now:                time.Now().UTC().Add(-time.Hour),
	}
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		t.Fatalf("EnsureTeam: %v", err)
	}
	sessTok, sessHash := hub.NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, team.Owner.ID, "stack-test", time.Now().UTC().Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	plainTok, prefix, hash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{
		UserID: team.Owner.ID, Name: "stack-test", TokenPrefix: prefix, TokenHash: hash, Scopes: "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	return &stackedTestEnv{
		pg:       pg,
		blobRoot: blobRoot,
		env:      env,
		team:     team,
		ts:       ts,
		client:   client,
		cookie:   &http.Cookie{Name: "furl_hub_session", Value: sessTok},
		token:    plainTok,
	}
}

func (e *stackedTestEnv) getHTML(t *testing.T, path string) string {
	t.Helper()
	resp, body := rwGet(t, e.client, e.ts.URL, path, e.cookie, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200\n%s", path, resp.StatusCode, body)
	}
	return body
}

func (e *stackedTestEnv) doJSON(t *testing.T, method, path string, payload any) (*http.Response, []byte) {
	t.Helper()
	var raw []byte
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, e.ts.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, body
}

func buildThreePRStack(t *testing.T, ctx context.Context, env *stackedTestEnv, rb *seed.RepoBuilder) (*db.PullRequest, *db.PullRequest, *db.PullRequest, map[string]string) {
	t.Helper()
	owner := env.team.Owner
	alice := env.team.Alice
	bob := env.team.Bob

	base := seed.FileTree{}.
		SetString("README.md", "# Stacked\n").
		SetString("base.txt", "base\n")
	m1, err := rb.Commit(ctx, "main", owner, "M1 baseline", nil, base)
	if err != nil {
		t.Fatal(err)
	}
	// M2 concurrent tweak on README.md on main.
	m2Tree := base.Clone().SetString("README.md", "# Stacked\n\nmain tweak\n")
	m2, err := rb.Commit(ctx, "main", owner, "M2 main tweak", []string{m1}, m2Tree)
	if err != nil {
		t.Fatal(err)
	}

	// PR #1: feat/schema -> main (branched from M1, diverged from M2).
	a1Tree := base.Clone().SetString("schema.txt", "schema v1\n")
	a1, err := rb.Commit(ctx, "feat/schema", alice, "A1 schema", []string{m1}, a1Tree)
	if err != nil {
		t.Fatal(err)
	}
	a2Tree := a1Tree.Clone().SetString("config.json", "{\"v\":2}\n")
	a2, err := rb.Commit(ctx, "feat/schema", alice, "A2 config", []string{a1}, a2Tree)
	if err != nil {
		t.Fatal(err)
	}
	pr1, err := rb.OpenPR(ctx, alice, "Add schema and config", "Schema PR body", "feat/schema", "main", "")
	if err != nil {
		t.Fatal(err)
	}

	// PR #2: feat/ingest -> feat/schema.
	b1Tree := a2Tree.Clone().SetString("ingest.txt", "ingest v1\n")
	b1, err := rb.Commit(ctx, "feat/ingest", bob, "B1 ingest", []string{a2}, b1Tree)
	if err != nil {
		t.Fatal(err)
	}
	pr2, err := rb.OpenPR(ctx, bob, "Add ingest", "Ingest PR body", "feat/ingest", "feat/schema", "")
	if err != nil {
		t.Fatal(err)
	}

	// PR #3: feat/eval -> feat/ingest.
	e1Tree := b1Tree.Clone().SetString("eval.txt", "eval v1\n")
	_, err = rb.Commit(ctx, "feat/eval", alice, "E1 eval", []string{b1}, e1Tree)
	if err != nil {
		t.Fatal(err)
	}
	pr3, err := rb.OpenPR(ctx, alice, "Add eval", "Eval PR body", "feat/eval", "feat/ingest", "")
	if err != nil {
		t.Fatal(err)
	}
	return pr1, pr2, pr3, map[string]string{"m1": m1, "m2": m2, "a1": a1, "a2": a2, "b1": b1}
}

func TestStackedPRFullMergeDominoAutoRetargetAndMiddleBanner(t *testing.T) {
	ctx := context.Background()
	env := newStackedTestEnv(t)
	rb, err := env.env.RecreateRepo(ctx, env.team.Owner, "stacked-domino", "stacked domino", "private")
	if err != nil {
		t.Fatal(err)
	}
	pr1, pr2, pr3, _ := buildThreePRStack(t, ctx, env, rb)

	// Stack bar renders on all 3 PRs.
	for _, pr := range []*db.PullRequest{pr1, pr2, pr3} {
		html := env.getHTML(t, fmt.Sprintf("/taylor/stacked-domino/pull/%d", pr.Number))
		if !strings.Contains(html, "stack-strip") || !strings.Contains(html, "viewing") {
			t.Fatalf("PR #%d missing stack bar/viewing indicator", pr.Number)
		}
		if !strings.Contains(html, "feat/schema") || !strings.Contains(html, "feat/ingest") || !strings.Contains(html, "feat/eval") {
			t.Fatalf("PR #%d stack bar missing branch nodes", pr.Number)
		}
	}

	// pulls.html shows stacked on #N badges for stacked open PRs.
	pullsHTML := env.getHTML(t, "/taylor/stacked-domino/pulls")
	if !strings.Contains(pullsHTML, "stacked on #"+fmt.Sprint(pr1.Number)) || !strings.Contains(pullsHTML, "stacked on #"+fmt.Sprint(pr2.Number)) {
		t.Fatalf("pulls page missing stacked on badges:\n%s", pullsHTML)
	}

	// Middle PR #2 clearly targets feat/schema via its Merge button (no noisy yellow warning banner).
	pr2HTML := env.getHTML(t, fmt.Sprintf("/taylor/stacked-domino/pull/%d", pr2.Number))
	for _, want := range []string{
		"Stacked PRs",
		"feat/schema",
		"Merge into feat/schema",
	} {
		if !strings.Contains(pr2HTML, want) {
			t.Fatalf("middle PR #%d HTML missing %q", pr2.Number, want)
		}
	}
	if strings.Contains(pr2HTML, "stack-merge-banner") {
		t.Fatalf("middle PR #%d should not render legacy yellow stack-merge-banner", pr2.Number)
	}

	// Merge PR #1 -> main via API.
	resp, body := env.doJSON(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/taylor/stacked-domino/pulls/%d/merge", pr1.Number), map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("merge PR #1 = %d: %s", resp.StatusCode, body)
	}

	// #2 automatically retargets to main and gets a timeline comment.
	pr2After, err := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, pr2.Number)
	if err != nil {
		t.Fatal(err)
	}
	if pr2After.BaseBranch != "main" {
		t.Fatalf("PR #2 base after #1 merge = %q, want main", pr2After.BaseBranch)
	}
	pr1Merged, err := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, pr1.Number)
	if err != nil {
		t.Fatalf("GetPullRequestByNumber(PR #1 merged): %v", err)
	}
	if pr1Merged.MergedSnapshot == "" {
		t.Fatalf("PR #1 merged_snapshot is empty")
	}
	if pr2After.BaseSnapshot != pr1Merged.MergedSnapshot {
		t.Fatalf("PR #2 base_snapshot after #1 merge = %q, want merged snapshot %q", pr2After.BaseSnapshot, pr1Merged.MergedSnapshot)
	}
	comments, _ := env.pg.ListPRComments(ctx, pr2.ID)
	foundRetarget := false
	for _, c := range comments {
		if strings.Contains(c.Body, "Automatically retargeted base branch from `feat/schema` to `main` after PR #"+fmt.Sprint(pr1.Number)+" merged.") {
			foundRetarget = true
		}
	}
	if !foundRetarget {
		t.Fatalf("PR #2 missing auto-retarget timeline comment: %+v", comments)
	}

	// #2 diff is strictly #2's files; zero ghost commits from #1/M1/M2.
	pr2AfterHTML := env.getHTML(t, fmt.Sprintf("/taylor/stacked-domino/pull/%d", pr2.Number))
	for _, want := range []string{"ingest.txt", "B1 ingest"} {
		if !strings.Contains(pr2AfterHTML, want) {
			t.Fatalf("PR #2 after retarget missing %q", want)
		}
	}
	for _, unwanted := range []string{"schema.txt", "config.json", "A1 schema", "A2 config", "M1 baseline", "M2 main tweak"} {
		if strings.Contains(pr2AfterHTML, unwanted) {
			t.Fatalf("PR #2 after retarget leaked %q from parent PR/base", unwanted)
		}
	}

	// Merge PR #2 -> main; #3 automatically retargets and diffs only eval.txt.
	resp, body = env.doJSON(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/taylor/stacked-domino/pulls/%d/merge", pr2.Number), map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("merge PR #2 = %d: %s", resp.StatusCode, body)
	}
	pr3After, err := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, pr3.Number)
	if err != nil {
		t.Fatal(err)
	}
	if pr3After.BaseBranch != "main" {
		t.Fatalf("PR #3 base after #2 merge = %q, want main", pr3After.BaseBranch)
	}
	pr2Merged, err := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, pr2.Number)
	if err != nil {
		t.Fatalf("GetPullRequestByNumber(PR #2 merged): %v", err)
	}
	if pr3After.BaseSnapshot != pr2Merged.MergedSnapshot {
		t.Fatalf("PR #3 base_snapshot after #2 merge = %q, want merged snapshot %q", pr3After.BaseSnapshot, pr2Merged.MergedSnapshot)
	}
	pr3AfterHTML := env.getHTML(t, fmt.Sprintf("/taylor/stacked-domino/pull/%d", pr3.Number))
	if !strings.Contains(pr3AfterHTML, "eval.txt") {
		t.Fatalf("PR #3 missing eval.txt diff")
	}
	for _, unwanted := range []string{"ingest.txt", "schema.txt", "B1 ingest"} {
		if strings.Contains(pr3AfterHTML, unwanted) {
			t.Fatalf("PR #3 leaked %q after retarget", unwanted)
		}
	}

	// Merge PR #3 -> main; main contains all files from M1 + M2 + #1 + #2 + #3.
	resp, body = env.doJSON(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/taylor/stacked-domino/pulls/%d/merge", pr3.Number), map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("merge PR #3 = %d: %s", resp.StatusCode, body)
	}
	repoSt, err := store.SubStore(env.blobRoot, rb.Repo.StoragePrefix)
	if err != nil {
		t.Fatal(err)
	}
	mainRef, _, err := manifest.ReadRef(ctx, repoSt, "main")
	if err != nil {
		t.Fatal(err)
	}
	mainSnap, err := manifest.ReadSnapshot(ctx, repoSt, mainRef.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	mainM, err := manifest.Load(ctx, repoSt, mainSnap.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := manifest.Entries(ctx, repoSt, mainM)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, e := range entries {
		paths[e.Path] = true
	}
	for _, p := range []string{"README.md", "base.txt", "schema.txt", "config.json", "ingest.txt", "eval.txt"} {
		if !paths[p] {
			t.Fatalf("main after domino merge missing %q (have %v)", p, paths)
		}
	}
}

func TestStackedPRRepeatedSyncMergesKeepDiffAndCommitsClean(t *testing.T) {
	ctx := context.Background()
	env := newStackedTestEnv(t)
	rb, err := env.env.RecreateRepo(ctx, env.team.Owner, "stacked-sync", "stacked sync", "private")
	if err != nil {
		t.Fatal(err)
	}
	owner := env.team.Owner
	alice := env.team.Alice
	bob := env.team.Bob

	base := seed.FileTree{}.SetString("README.md", "# Sync\n")
	m1, err := rb.Commit(ctx, "main", owner, "M1 baseline", nil, base)
	if err != nil {
		t.Fatal(err)
	}
	// Seed dummy branches/PRs so the real stack lands on #10 and #11.
	dummyTree := base.Clone().SetString("dummy.txt", "dummy\n")
	if _, err := rb.Commit(ctx, "dummy", alice, "dummy commit", []string{m1}, dummyTree); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 9; i++ {
		if _, err := rb.OpenPR(ctx, alice, fmt.Sprintf("Dummy PR %d", i), "", "dummy", "main", ""); err != nil {
			t.Fatal(err)
		}
	}

	// PR #10: feat/schema: A1, A2 base; then 3 review fixes A3, A4, A5.
	a1Tree := base.Clone().SetString("schema.txt", "schema v1\n")
	a1, err := rb.Commit(ctx, "feat/schema", alice, "A1 schema init", []string{m1}, a1Tree)
	if err != nil {
		t.Fatal(err)
	}
	a2Tree := a1Tree.Clone().SetString("config.json", "{\"v\":2}\n")
	a2, err := rb.Commit(ctx, "feat/schema", alice, "A2 add config", []string{a1}, a2Tree)
	if err != nil {
		t.Fatal(err)
	}

	// PR #11: feat/ingest forked from A2: B1, B2.
	b1Tree := a2Tree.Clone().SetString("loader.py", "def load(): pass\n")
	b1, err := rb.Commit(ctx, "feat/ingest", bob, "B1 add loader", []string{a2}, b1Tree)
	if err != nil {
		t.Fatal(err)
	}
	b2Tree := b1Tree.Clone().SetString("data.csv", "a,b\n1,2\n")
	b2, err := rb.Commit(ctx, "feat/ingest", bob, "B2 add data", []string{b1}, b2Tree)
	if err != nil {
		t.Fatal(err)
	}

	// 3 review fixes on feat/schema merged forward into feat/ingest each time.
	prevSchemaTree := a2Tree
	prevSchemaHead := a2
	prevIngestHead := b2
	prevIngestTree := b2Tree
	for i := 3; i <= 5; i++ {
		tree := prevSchemaTree.Clone().SetString("schema.txt", fmt.Sprintf("schema v%d\n", i))
		snap, err := rb.Commit(ctx, "feat/schema", alice, fmt.Sprintf("A%d review fix", i), []string{prevSchemaHead}, tree)
		if err != nil {
			t.Fatal(err)
		}
		prevSchemaTree = tree
		prevSchemaHead = snap
		mergedTree := prevIngestTree.Clone().SetString("schema.txt", fmt.Sprintf("schema v%d\n", i)).SetString("config.json", "{\"v\":2}\n")
		msnap, err := rb.Commit(ctx, "feat/ingest", bob, fmt.Sprintf("B%d sync merge", i), []string{prevIngestHead, snap}, mergedTree)
		if err != nil {
			t.Fatal(err)
		}
		prevIngestTree = mergedTree
		prevIngestHead = msnap
	}
	// Ensure feat/schema branch ref points at A5 and feat/ingest at B5 (both were set by Commit).
	pr10, err := rb.OpenPR(ctx, alice, "Schema PR ten", "schema stack base", "feat/schema", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	pr11, err := rb.OpenPR(ctx, bob, "Ingest PR eleven", "ingest stack child", "feat/ingest", "feat/schema", "")
	if err != nil {
		t.Fatal(err)
	}
	if pr10.Number != 10 || pr11.Number != 11 {
		t.Fatalf("PR numbers = #%d #%d, want #10 #11", pr10.Number, pr11.Number)
	}

	html := env.getHTML(t, fmt.Sprintf("/taylor/stacked-sync/pull/%d", pr11.Number))
	// Diff shows only #11's files (loader.py, data.csv), never parent schema/config.
	for _, want := range []string{"loader.py", "data.csv"} {
		if !strings.Contains(html, want) {
			t.Fatalf("PR #11 HTML missing own file %q", want)
		}
	}
	for _, unwanted := range []string{"schema.txt", "config.json"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("PR #11 HTML leaked parent file %q", unwanted)
		}
	}
	// Commit list includes B3/B4/B5, stops at A2 — zero A1/A2/M1 leaked.
	for _, want := range []string{"B3 sync merge", "B4 sync merge", "B5 sync merge"} {
		if !strings.Contains(html, want) {
			t.Fatalf("PR #11 commit list missing %q", want)
		}
	}
	for _, unwanted := range []string{"A1 schema init", "A2 add config", "A3 review fix", "A4 review fix", "A5 review fix", "M1 baseline"} {
		if strings.Contains(html, unwanted) {
			t.Fatalf("PR #11 commit list leaked %q", unwanted)
		}
	}
	// All 3 sync merges are marked with the sync badge.
	if strings.Count(html, "commit-sync-badge") != 3 {
		t.Fatalf("expected 3 sync badges, got %d", strings.Count(html, "commit-sync-badge"))
	}
	if !strings.Contains(html, ">sync<") {
		t.Fatalf("PR #11 HTML missing sync badge text")
	}
}

func TestStackedPRStackNodeCIStateUsesLiveBranchTip(t *testing.T) {
	ctx := context.Background()
	env := newStackedTestEnv(t)
	rb, err := env.env.RecreateRepo(ctx, env.team.Owner, "stacked-ci", "stacked ci", "private")
	if err != nil {
		t.Fatal(err)
	}
	owner := env.team.Owner
	alice := env.team.Alice
	bob := env.team.Bob

	base := seed.FileTree{}.SetString("README.md", "# CI\n")
	m1, err := rb.Commit(ctx, "main", owner, "M1 base", nil, base)
	if err != nil {
		t.Fatal(err)
	}
	a1Tree := base.Clone().SetString("a.txt", "a1\n")
	a1, err := rb.Commit(ctx, "feat/a", alice, "A1", []string{m1}, a1Tree)
	if err != nil {
		t.Fatal(err)
	}
	b1Tree := a1Tree.Clone().SetString("b.txt", "b1\n")
	if _, err := rb.Commit(ctx, "feat/b", bob, "B1", []string{a1}, b1Tree); err != nil {
		t.Fatal(err)
	}
	pr1, err := rb.OpenPR(ctx, alice, "PR A", "", "feat/a", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	pr2, err := rb.OpenPR(ctx, bob, "PR B", "", "feat/b", "feat/a", "")
	if err != nil {
		t.Fatal(err)
	}

	// The PR's stored head snapshot has a passing status, while a newly pushed
	// branch tip has a failing one. The stack node must report the live tip.
	if err := rb.SetStatus(ctx, a1, "ci/build", "success", "stored head", "", nil); err != nil {
		t.Fatal(err)
	}
	a2Tree := a1Tree.Clone().SetString("a.txt", "a2\n")
	a2, err := rb.Commit(ctx, "feat/a", alice, "A2 review fix", []string{a1}, a2Tree)
	if err != nil {
		t.Fatal(err)
	}
	if err := rb.SetStatus(ctx, a2, "ci/build", "failure", "live tip", "", nil); err != nil {
		t.Fatal(err)
	}

	resp, body := env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/v1/repos/taylor/stacked-ci/pulls/%d", pr2.Number), map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH PR #2 = %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Stack *struct {
			Nodes []struct {
				Number  int    `json:"number"`
				CIState string `json:"ci_state"`
			} `json:"nodes"`
		} `json:"stack"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode PATCH JSON: %v\n%s", err, body)
	}
	if out.Stack == nil {
		t.Fatalf("PATCH response missing stack: %s", body)
	}
	found := false
	for _, n := range out.Stack.Nodes {
		if n.Number != pr1.Number {
			continue
		}
		found = true
		if n.CIState != "failure" {
			t.Fatalf("stack node #%d ci_state = %q, want failure from live branch tip %s (stored head %s had success)", pr1.Number, n.CIState, a2, a1)
		}
	}
	if !found {
		t.Fatalf("stack nodes missing PR #%d: %s", pr1.Number, body)
	}
}

func TestStackedPREditBaseWebAndAPIAndCycleProtection(t *testing.T) {
	ctx := context.Background()
	env := newStackedTestEnv(t)
	rb, err := env.env.RecreateRepo(ctx, env.team.Owner, "stacked-edit", "stacked edit", "private")
	if err != nil {
		t.Fatal(err)
	}
	owner := env.team.Owner
	alice := env.team.Alice
	bob := env.team.Bob

	base := seed.FileTree{}.SetString("README.md", "# Edit\n")
	m1, err := rb.Commit(ctx, "main", owner, "M1 base", nil, base)
	if err != nil {
		t.Fatal(err)
	}
	aTree := base.Clone().SetString("a.txt", "a\n")
	a1, err := rb.Commit(ctx, "feat/a", alice, "A1", []string{m1}, aTree)
	if err != nil {
		t.Fatal(err)
	}
	bTree := aTree.Clone().SetString("b.txt", "b\n")
	b1, err := rb.Commit(ctx, "feat/b", bob, "B1", []string{a1}, bTree)
	if err != nil {
		t.Fatal(err)
	}
	cTree := bTree.Clone().SetString("c.txt", "c\n")
	if _, err := rb.Commit(ctx, "feat/c", alice, "C1", []string{b1}, cTree); err != nil {
		t.Fatal(err)
	}
	pr1, err := rb.OpenPR(ctx, alice, "PR A", "", "feat/a", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	pr2, err := rb.OpenPR(ctx, bob, "PR B", "", "feat/b", "feat/a", "")
	if err != nil {
		t.Fatal(err)
	}
	pr3, err := rb.OpenPR(ctx, alice, "PR C", "", "feat/c", "feat/b", "")
	if err != nil {
		t.Fatal(err)
	}

	// Web POST .../base retargets PR #2 from feat/a to main.
	origin := map[string]string{"Origin": env.ts.URL}
	resp, formBody := rwPostForm(t, env.client, env.ts.URL, fmt.Sprintf("/taylor/stacked-edit/pull/%d/base", pr2.Number), env.cookie, origin, url.Values{"base_branch": {"main"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST base = %d, want 303: %s", resp.StatusCode, formBody)
	}
	if got := rwQueryParam(t, resp, "msg"); got != "Base branch updated" {
		t.Fatalf("redirect msg = %q, want Base branch updated", got)
	}
	pr2After, _ := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, pr2.Number)
	if pr2After.BaseBranch != "main" {
		t.Fatalf("web edit base = %q, want main", pr2After.BaseBranch)
	}
	cmts, _ := env.pg.ListPRComments(ctx, pr2.ID)
	foundChange := false
	for _, c := range cmts {
		if c.Body == "Changed base branch from `feat/a` to `main`." {
			foundChange = true
		}
	}
	if !foundChange {
		t.Fatalf("missing base change timeline comment: %+v", cmts)
	}

	// Web self-base rejection (base == head).
	resp, _ = rwPostForm(t, env.client, env.ts.URL, fmt.Sprintf("/taylor/stacked-edit/pull/%d/base", pr2.Number), env.cookie, origin, url.Values{"base_branch": {"feat/b"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("self-base POST = %d, want 303", resp.StatusCode)
	}
	if got := rwQueryParam(t, resp, "err"); !strings.Contains(got, "cannot equal head branch") {
		t.Fatalf("self-base err = %q", got)
	}
	if pr2Reload, _ := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, pr2.Number); pr2Reload.BaseBranch != "main" {
		t.Fatalf("self-base rejection mutated base to %q", pr2Reload.BaseBranch)
	}

	// Web non-existent branch rejection.
	resp, _ = rwPostForm(t, env.client, env.ts.URL, fmt.Sprintf("/taylor/stacked-edit/pull/%d/base", pr2.Number), env.cookie, origin, url.Values{"base_branch": {"does-not-exist"}})
	if got := rwQueryParam(t, resp, "err"); !strings.Contains(got, "does not exist") {
		t.Fatalf("nonexistent-base err = %q", got)
	}

	// API PATCH retargets PR #2 back to feat/a and updates title/body, returning stack metadata.
	resp, body := env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/v1/repos/taylor/stacked-edit/pulls/%d", pr2.Number), map[string]any{
		"title":       "PR B updated",
		"body":        "new body",
		"base_branch": "feat/a",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH PR #2 = %d: %s", resp.StatusCode, body)
	}
	var patched struct {
		Number     int    `json:"number"`
		Title      string `json:"title"`
		Body       string `json:"body"`
		BaseBranch string `json:"base_branch"`
		Stack      *struct {
			Nodes []struct {
				Number int `json:"number"`
			} `json:"nodes"`
		} `json:"stack"`
	}
	if err := json.Unmarshal(body, &patched); err != nil {
		t.Fatalf("PATCH JSON invalid: %v\n%s", err, body)
	}
	if patched.Title != "PR B updated" || patched.Body != "new body" || patched.BaseBranch != "feat/a" {
		t.Fatalf("unexpected patched PR: %+v", patched)
	}
	if patched.Stack == nil || len(patched.Stack.Nodes) < 2 {
		t.Fatalf("PATCH response missing stack metadata: %s", body)
	}

	// API self-base rejection.
	resp, body = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/v1/repos/taylor/stacked-edit/pulls/%d", pr2.Number), map[string]any{
		"base_branch": "feat/b",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH self-base = %d, want 400: %s", resp.StatusCode, body)
	}

	// API non-existent base rejection.
	resp, body = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/v1/repos/taylor/stacked-edit/pulls/%d", pr2.Number), map[string]any{
		"base_branch": "no-such-branch",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH nonexistent base = %d, want 400: %s", resp.StatusCode, body)
	}
	// A rejected PATCH must not partially mutate title/body/baseBranch.
	resp, body = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/v1/repos/taylor/stacked-edit/pulls/%d", pr2.Number), map[string]any{
		"title":       "Should Not Apply",
		"body":        "should not apply",
		"base_branch": "no-such-branch",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH mixed-validity = %d, want 400: %s", resp.StatusCode, body)
	}
	resp, body = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/v1/repos/taylor/stacked-edit/pulls/%d", pr2.Number), map[string]any{
		"title":       "   ",
		"base_branch": "main",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH empty title + valid base = %d, want 400: %s", resp.StatusCode, body)
	}
	pr2AfterReject, err := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, pr2.Number)
	if err != nil {
		t.Fatalf("GetPullRequestByNumber after rejected PATCH: %v", err)
	}
	if pr2AfterReject.Title != "PR B updated" || pr2AfterReject.Body != "new body" || pr2AfterReject.BaseBranch != "feat/a" {
		t.Fatalf("rejected PATCH partially mutated PR: title=%q body=%q base=%q", pr2AfterReject.Title, pr2AfterReject.Body, pr2AfterReject.BaseBranch)
	}

	// Cyclic base-branch graph must not infinite-loop buildPRStack.
	xTree := base.Clone().SetString("x.txt", "x\n")
	if _, err := rb.Commit(ctx, "feat/x", alice, "X1", []string{m1}, xTree); err != nil {
		t.Fatal(err)
	}
	yTree := base.Clone().SetString("y.txt", "y\n")
	if _, err := rb.Commit(ctx, "feat/y", bob, "Y1", []string{m1}, yTree); err != nil {
		t.Fatal(err)
	}
	prX, err := rb.OpenPR(ctx, alice, "PR X", "", "feat/x", "feat/y", "")
	if err != nil {
		t.Fatal(err)
	}
	prY, err := rb.OpenPR(ctx, bob, "PR Y", "", "feat/y", "feat/x", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = pr3
	type fetchResult struct {
		status int
		body   string
		err    error
	}
	done := make(chan fetchResult, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, env.ts.URL+fmt.Sprintf("/taylor/stacked-edit/pull/%d", prX.Number), nil)
		req.AddCookie(env.cookie)
		resp, err := env.client.Do(req)
		if err != nil {
			done <- fetchResult{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		done <- fetchResult{status: resp.StatusCode, body: string(b)}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("cyclic stack GET error: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("cyclic stack GET = %d, want 200", res.status)
		}
		if !strings.Contains(res.body, "PR X") {
			t.Fatalf("cyclic stack page missing PR X")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("buildPRStack hung on cyclic base-branch graph")
	}
	// Also ensure API PATCH responds without hanging on cyclic graph.
	resp, body = env.doJSON(t, http.MethodPatch, fmt.Sprintf("/api/v1/repos/taylor/stacked-edit/pulls/%d", prY.Number), map[string]any{"title": "PR Y cyclic"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH cyclic = %d: %s", resp.StatusCode, body)
	}
	_ = pr1
}

func TestStackedPRFanOutTreeWebRenderAndAutoRetarget(t *testing.T) {
	ctx := context.Background()
	env := newStackedTestEnv(t)
	rb, err := env.env.RecreateRepo(ctx, env.team.Owner, "stacked-tree", "stacked tree", "private")
	if err != nil {
		t.Fatal(err)
	}
	alice := env.team.Alice
	bob := env.team.Bob

	base := seed.FileTree{}.SetString("README.md", "# tree\n")
	m1, err := rb.Commit(ctx, "main", alice, "M1", nil, base)
	if err != nil {
		t.Fatal(err)
	}
	aTree := base.Clone().SetString("schema.sql", "CREATE TABLE t(id INT);\n")
	a1, err := rb.Commit(ctx, "feat/schema", alice, "A1", []string{m1}, aTree)
	if err != nil {
		t.Fatal(err)
	}
	bTree := aTree.Clone().SetString("ingest.py", "def load(): pass\n")
	if _, err := rb.Commit(ctx, "feat/ingest", bob, "B1", []string{a1}, bTree); err != nil {
		t.Fatal(err)
	}
	cTree := aTree.Clone().SetString("eval.py", "def score(): return 1\n")
	if _, err := rb.Commit(ctx, "feat/eval", alice, "C1", []string{a1}, cTree); err != nil {
		t.Fatal(err)
	}

	pr1, err := rb.OpenPR(ctx, alice, "PR1 schema", "", "feat/schema", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	pr2, err := rb.OpenPR(ctx, bob, "PR2 ingest", "", "feat/ingest", "feat/schema", "")
	if err != nil {
		t.Fatal(err)
	}
	pr3, err := rb.OpenPR(ctx, alice, "PR3 eval", "", "feat/eval", "feat/schema", "")
	if err != nil {
		t.Fatal(err)
	}

	// Viewing #1, #2, and #3 must ALL show the horizontal-first forking graph
	// with all 3 PRs visible and a fork splitting into 2 sibling arms.
	for _, num := range []int{pr1.Number, pr2.Number, pr3.Number} {
		html := env.getHTML(t, fmt.Sprintf("/taylor/stacked-tree/pull/%d", num))
		for _, want := range []string{`stack-graph stack-tree`, `class="stack-fork"`, `class="stack-fork-arm"`, "feat/schema", "feat/ingest", "feat/eval"} {
			if !strings.Contains(html, want) {
				t.Fatalf("PR #%d tree HTML missing %q", num, want)
			}
		}
		if gotArms := strings.Count(html, `class="stack-fork-arm"`); gotArms != 2 {
			t.Fatalf("PR #%d stack-fork-arm count = %d, want 2", num, gotArms)
		}
	}

	// Merging #1 into main auto-retargets BOTH siblings (#2 and #3) to main.
	resp, body := env.doJSON(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/taylor/stacked-tree/pulls/%d/merge", pr1.Number), map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("merge PR #1 = %d: %s", resp.StatusCode, body)
	}
	for _, num := range []int{pr2.Number, pr3.Number} {
		got, err := env.pg.GetPullRequestByNumber(ctx, rb.Repo.ID, num)
		if err != nil {
			t.Fatal(err)
		}
		if got.BaseBranch != "main" {
			t.Fatalf("sibling PR #%d BaseBranch after #1 merge = %q, want main", num, got.BaseBranch)
		}
	}
}
