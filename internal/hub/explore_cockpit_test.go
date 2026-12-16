package hub_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

func mustCreateTestUser(t *testing.T, pg *db.Store, handle string) *db.User {
	t.Helper()
	u, err := pg.CreateUser(context.Background(), db.CreateUserParams{
		Handle:        handle,
		Email:         handle + "@example.com",
		EmailVerified: true,
		PasswordHash:  "dummy-password-hash",
	})
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", handle, err)
	}
	return u
}

func mustCreateTestRepo(t *testing.T, pg *db.Store, owner *db.User, name, description, visibility string) *db.Repo {
	t.Helper()
	rp, err := pg.CreateRepo(context.Background(), db.Repo{
		OwnerID:     owner.ID,
		Name:        name,
		Description: description,
		Visibility:  visibility,
		StorageMode: "managed",
	})
	if err != nil {
		t.Fatalf("CreateRepo(%s): %v", name, err)
	}
	return rp
}

func mustCreateTestPR(t *testing.T, pg *db.Store, repoID, authorID, title string) *db.PullRequest {
	t.Helper()
	pr, err := pg.CreatePullRequest(context.Background(), db.PullRequest{
		RepoID:     repoID,
		Title:      title,
		AuthorID:   authorID,
		HeadBranch: "feature",
		BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest(%s): %v", title, err)
	}
	return pr
}

func mustTestSession(t *testing.T, pg *db.Store, userID string) string {
	t.Helper()
	plain, hash := hub.NewSessionToken()
	if err := pg.CreateSession(context.Background(), hash, userID, "explore-test", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return plain
}

func getBody(t *testing.T, client *http.Client, url string, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest(%s): %v", url, err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp, string(body)
}

func TestSearchPublicRepos(t *testing.T) {
	pg := db.OpenTestDB(t)
	ctx := context.Background()

	alice := mustCreateTestUser(t, pg, "alice")
	bob := mustCreateTestUser(t, pg, "bobby")
	carol := mustCreateTestUser(t, pg, "carol")

	alpha := mustCreateTestRepo(t, pg, alice, "alpha", "vision dataset", "public")
	beta := mustCreateTestRepo(t, pg, bob, "beta", "under_score metrics", "public")
	mustCreateTestRepo(t, pg, bob, "zeta", "100% literal", "public")
	hidden := mustCreateTestRepo(t, pg, alice, "hidden", "vision under_score 100%", "private")

	// Stars: alpha=2, beta=1, zeta=0.
	if _, _, err := pg.ToggleStar(ctx, bob.ID, alpha.ID); err != nil {
		t.Fatalf("ToggleStar bob->alpha: %v", err)
	}
	if _, _, err := pg.ToggleStar(ctx, carol.ID, alpha.ID); err != nil {
		t.Fatalf("ToggleStar carol->alpha: %v", err)
	}
	if _, _, err := pg.ToggleStar(ctx, carol.ID, beta.ID); err != nil {
		t.Fatalf("ToggleStar carol->beta: %v", err)
	}

	// Push order: alpha first, beta second; zeta and hidden never pushed.
	if err := pg.TouchRepoPush(ctx, alpha.ID); err != nil {
		t.Fatalf("TouchRepoPush(alpha): %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := pg.TouchRepoPush(ctx, beta.ID); err != nil {
		t.Fatalf("TouchRepoPush(beta): %v", err)
	}

	repoNames := func(repos []db.Repo) []string {
		out := make([]string, 0, len(repos))
		for _, r := range repos {
			out = append(out, r.Name)
		}
		return out
	}

	cases := []struct {
		name    string
		q       string
		sortBy  string
		limit   int
		offset  int
		want    []string
		hasNext bool
	}{
		{name: "empty defaults to stars", sortBy: "", limit: 10, want: []string{"alpha", "beta", "zeta"}},
		{name: "search owner/name", q: "alice/alpha", sortBy: "stars", limit: 10, want: []string{"alpha"}},
		{name: "search description", q: "vision", sortBy: "stars", limit: 10, want: []string{"alpha"}},
		{name: "search case insensitive", q: "BETA", sortBy: "stars", limit: 10, want: []string{"beta"}},
		{name: "percent wildcard escaped", q: "%", sortBy: "stars", limit: 10, want: []string{"zeta"}},
		{name: "underscore wildcard escaped", q: "_", sortBy: "stars", limit: 10, want: []string{"beta"}},
		{name: "backslash escaped", q: `\`, sortBy: "stars", limit: 10, want: []string{}},
		{name: "active excludes unpushed", q: "", sortBy: "active", limit: 10, want: []string{"beta", "alpha"}},
		{name: "pagination first page", sortBy: "stars", limit: 1, offset: 0, want: []string{"alpha"}, hasNext: true},
		{name: "pagination second page", sortBy: "stars", limit: 1, offset: 1, want: []string{"beta"}, hasNext: true},
		{name: "pagination last page", sortBy: "stars", limit: 1, offset: 2, want: []string{"zeta"}, hasNext: false},
		{name: "pagination past end", sortBy: "stars", limit: 1, offset: 10, want: []string{}, hasNext: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hasNext, err := pg.SearchPublicRepos(ctx, tc.q, tc.sortBy, tc.limit, tc.offset)
			if err != nil {
				t.Fatalf("SearchPublicRepos: %v", err)
			}
			if hasNext != tc.hasNext {
				t.Fatalf("hasNext = %v, want %v", hasNext, tc.hasNext)
			}
			gotNames := repoNames(got)
			if strings.Join(gotNames, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("repos = %v, want %v", gotNames, tc.want)
			}
			for _, r := range got {
				if r.Name == hidden.Name || r.Visibility != "public" {
					t.Fatalf("SearchPublicRepos returned non-public repo %+v", r)
				}
			}
		})
	}
}

func TestListOpenPullRequestsForUser(t *testing.T) {
	pg := db.OpenTestDB(t)
	ctx := context.Background()

	alice := mustCreateTestUser(t, pg, "alice")
	bob := mustCreateTestUser(t, pg, "bobby")
	carol := mustCreateTestUser(t, pg, "carol")

	owned := mustCreateTestRepo(t, pg, alice, "owned", "owned by alice", "private")
	shared := mustCreateTestRepo(t, pg, bob, "shared", "shared with alice", "private")
	unrelated := mustCreateTestRepo(t, pg, carol, "unrelated", "private unrelated", "private")
	publicByCarol := mustCreateTestRepo(t, pg, carol, "publicrepo", "public by carol", "public")
	if err := pg.UpsertCollaborator(ctx, shared.ID, alice.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator: %v", err)
	}

	mustCreateTestPR(t, pg, owned.ID, alice.ID, "Owned open")
	closed := mustCreateTestPR(t, pg, owned.ID, bob.ID, "Owned closed")
	if err := pg.SetPullRequestState(ctx, closed.ID, "open", "closed"); err != nil {
		t.Fatalf("SetPullRequestState closed: %v", err)
	}
	merged := mustCreateTestPR(t, pg, owned.ID, alice.ID, "Owned merged")
	if err := pg.SetPullRequestState(ctx, merged.ID, "open", "merged"); err != nil {
		t.Fatalf("SetPullRequestState merged: %v", err)
	}
	mustCreateTestPR(t, pg, shared.ID, bob.ID, "Shared open")
	mustCreateTestPR(t, pg, publicByCarol.ID, alice.ID, "Authored open")
	mustCreateTestPR(t, pg, unrelated.ID, carol.ID, "Unrelated open")

	prs, err := pg.ListOpenPullRequestsForUser(ctx, alice.ID, 20)
	if err != nil {
		t.Fatalf("ListOpenPullRequestsForUser: %v", err)
	}
	got := map[string]db.DashboardPullRequest{}
	for _, pr := range prs {
		got[pr.Title] = pr
	}
	for _, want := range []string{"Owned open", "Shared open", "Authored open"} {
		if _, ok := got[want]; !ok {
			t.Fatalf("missing open PR %q in %v", want, got)
		}
	}
	for _, notWant := range []string{"Owned closed", "Owned merged", "Unrelated open"} {
		if _, ok := got[notWant]; ok {
			t.Fatalf("unexpected PR %q in result", notWant)
		}
	}
	if pr := got["Shared open"]; pr.RepoOwner != "bobby" || pr.RepoName != "shared" || pr.State != "open" {
		t.Fatalf("Shared open repo fields = %+v, want bobby/shared open", pr)
	}
	if pr := got["Authored open"]; pr.RepoOwner != "carol" || pr.RepoName != "publicrepo" {
		t.Fatalf("Authored open repo fields = %+v, want carol/publicrepo", pr)
	}

	// Regression: removing alice as collaborator on a private repo where she
	// authored an open PR, or flipping a public repo to private, must hide
	// those private PRs immediately.
	mustCreateTestPR(t, pg, shared.ID, alice.ID, "Alice authored on shared private")
	if err := pg.RemoveCollaborator(ctx, shared.ID, alice.ID); err != nil {
		t.Fatalf("RemoveCollaborator: %v", err)
	}
	if err := pg.UpdateRepoSettings(ctx, publicByCarol.ID, publicByCarol.Description, "private", publicByCarol.DefaultBranch, ""); err != nil {
		t.Fatalf("UpdateRepoSettings private: %v", err)
	}
	prsAfter, err := pg.ListOpenPullRequestsForUser(ctx, alice.ID, 20)
	if err != nil {
		t.Fatalf("ListOpenPullRequestsForUser after revoke: %v", err)
	}
	for _, pr := range prsAfter {
		if pr.Title == "Alice authored on shared private" || pr.Title == "Shared open" || pr.Title == "Authored open" {
			t.Fatalf("private PR leaked after access revocation/visibility flip: %+v", pr)
		}
	}

	capped, err := pg.ListOpenPullRequestsForUser(ctx, alice.ID, 1)
	if err != nil {
		t.Fatalf("ListOpenPullRequestsForUser(limit=1): %v", err)
	}
	if len(capped) != 1 {
		t.Fatalf("limit=1 returned %d PRs, want 1", len(capped))
	}
}

func TestSignedInHomeCockpitAndPublicExplore(t *testing.T) {
	_, pg, ts := newTestHub(t)
	ctx := context.Background()

	alice := mustCreateTestUser(t, pg, "alice")
	bob := mustCreateTestUser(t, pg, "bobby")
	aliceSess := mustTestSession(t, pg, alice.ID)
	aliceCookie := &http.Cookie{Name: "furl_hub_session", Value: aliceSess}

	mine := mustCreateTestRepo(t, pg, alice, "mine", "alice private project", "private")
	team := mustCreateTestRepo(t, pg, bob, "team", "bob team project", "private")
	if err := pg.UpsertCollaborator(ctx, team.ID, alice.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator: %v", err)
	}
	mustCreateTestRepo(t, pg, bob, "secret-private", "hidden catalog", "private")

	// Enough public repos to span two pages of 25; create the named fixtures
	// last so they land on page 1 of the default sort.
	for i := 0; i < 25; i++ {
		mustCreateTestRepo(t, pg, bob, fmt.Sprintf("pub-%02d", i), "pagination filler", "public")
	}
	mustCreateTestRepo(t, pg, bob, "public-visible", "searchable catalog", "public")
	activeRepo := mustCreateTestRepo(t, pg, bob, "active-one", "recently pushed", "public")
	if err := pg.TouchRepoPush(ctx, activeRepo.ID); err != nil {
		t.Fatalf("TouchRepoPush: %v", err)
	}

	// Open PRs: one authored by alice (yours), one by bob on alice-owned repo,
	// and one by bob on a collaborated repo.
	mustCreateTestPR(t, pg, mine.ID, alice.ID, "Mine by me")
	mustCreateTestPR(t, pg, mine.ID, bob.ID, "Needs alice review")
	mustCreateTestPR(t, pg, team.ID, bob.ID, "Collab review")

	// Signed-in cockpit.
	resp, body := getBody(t, ts.Client(), ts.URL+"/", aliceCookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / signed-in = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		"Your Repositories",
		`data-filter-list="my-repos-list"`,
		`id="my-repos-list"`,
		"Open Pull Requests",
		"alice/mine",
		"Mine by me",
		"Needs alice review",
		"Collab review",
		"yours",
		"review",
		"furl hub login " + ts.URL,
		"furl init " + ts.URL + "/alice/my-project",
		`data-copy="furl hub login ` + ts.URL + `"`,
		"Browse Explore",
		`href="/explore"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET / signed-in missing %q", want)
		}
	}
	for _, bad := range []string{"public-visible", "searchable catalog", "secret-private"} {
		if strings.Contains(body, bad) {
			t.Fatalf("GET / signed-in unexpectedly contains %q", bad)
		}
	}
	if strings.Contains(body, "onclick=") {
		t.Fatal("GET / signed-in still contains inline onclick handlers")
	}

	// Signed-out home: searchable public directory with search, sort, and pagination.
	resp, body = getBody(t, ts.Client(), ts.URL+"/", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / signed-out = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		"Public Repositories",
		`<form method="GET" action="/"`,
		`name="q"`,
		"Most Starred",
		"Recently Active",
		"public-visible",
		"Next →",
		`href="/explore"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET / signed-out missing %q", want)
		}
	}
	if strings.Contains(body, "secret-private") || strings.Contains(body, "hidden catalog") {
		t.Fatal("GET / signed-out leaked a private repository")
	}

	resp, body = getBody(t, ts.Client(), ts.URL+"/?q=catalog", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /?q=catalog = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "public-visible") || strings.Contains(body, "secret-private") {
		t.Fatal("GET /?q=catalog did not filter to matching public repositories only")
	}

	resp, body = getBody(t, ts.Client(), ts.URL+"/?q=zzz-no-match", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /?q=zzz-no-match = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "No public repositories match your search") {
		t.Fatal("GET /?q=zzz-no-match missing empty-search state")
	}

	resp, body = getBody(t, ts.Client(), ts.URL+"/?sort=active", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /?sort=active = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "active-one") || strings.Contains(body, "public-visible") {
		t.Fatal("GET /?sort=active should list only pushed public repositories")
	}

	// /explore directory.
	resp, body = getBody(t, ts.Client(), ts.URL+"/explore", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /explore = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		"public-visible",
		`<form method="GET" action="/explore"`,
		"Most Starred",
		"Recently Active",
		`property="og:image" content="` + ts.URL + `/og/home.png"`,
		`property="og:title" content="Explore · furl hub"`,
		"Next →",
		"page=2",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /explore missing %q", want)
		}
	}
	if strings.Contains(body, "secret-private") {
		t.Fatal("GET /explore leaked a private repository")
	}

	resp, body = getBody(t, ts.Client(), ts.URL+"/explore?q=searchable", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /explore?q=searchable = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "public-visible") || strings.Contains(body, "secret-private") {
		t.Fatal("GET /explore?q=searchable did not filter public repositories correctly")
	}

	resp, body = getBody(t, ts.Client(), ts.URL+"/explore?q=nothing-matches", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /explore?q=nothing-matches = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "No public repositories match your search") {
		t.Fatal("GET /explore empty search missing empty state")
	}

	resp, body = getBody(t, ts.Client(), ts.URL+"/explore?sort=active", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /explore?sort=active = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "active-one") || strings.Contains(body, "public-visible") {
		t.Fatal("GET /explore?sort=active should list only pushed public repositories")
	}

	resp, body = getBody(t, ts.Client(), ts.URL+"/explore?page=2", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /explore?page=2 = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "← Previous") {
		t.Fatal("GET /explore?page=2 missing Previous button")
	}

	// Huge ?page= values must clamp safely without int32 wraparound or SQL errors.
	for _, rawPage := range []string{"100000000", "171798693", "9223372036854775807"} {
		resp, body = getBody(t, ts.Client(), ts.URL+"/explore?page="+rawPage, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /explore?page=%s = %d, want 200", rawPage, resp.StatusCode)
		}
		if strings.Contains(body, "public-visible") || strings.Contains(body, "Next →") {
			t.Fatalf("GET /explore?page=%s wrapped around to page-1 results", rawPage)
		}
	}
	if hugeRows, hugeNext, err := pg.SearchPublicRepos(ctx, "", "stars", 25, 1<<32); err != nil || len(hugeRows) != 0 || hugeNext {
		t.Fatalf("SearchPublicRepos(offset=1<<32) = (%d, %v, %v), want 0, false, nil", len(hugeRows), hugeNext, err)
	}
	if strings.Contains(body, "Next →") {
		t.Fatal("GET /explore?page=2 should not render Next when no rows remain")
	}

	// page=0 and junk clamp to page 1.
	for _, raw := range []string{"/explore?page=0", "/explore?page=-5", "/explore?page=notanumber"} {
		resp, body = getBody(t, ts.Client(), ts.URL+raw, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", raw, resp.StatusCode)
		}
		if !strings.Contains(body, "Next →") {
			t.Fatalf("GET %s should clamp to page 1 and show Next", raw)
		}
	}

	// PrivateAlpha: signed-out /explore redirects to /login?next=/explore.
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "private-alpha-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	privateSrv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("private-alpha-test-secret-key-32b!"),
		InviteOnly:   true,
		PrivateAlpha: true,
	})
	if err != nil {
		t.Fatalf("hub.New(PrivateAlpha): %v", err)
	}
	privateTS := httptest.NewServer(privateSrv)
	t.Cleanup(privateTS.Close)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, _ = getBody(t, noRedirect, privateTS.URL+"/explore", nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("GET /explore PrivateAlpha signed-out = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/login?next=/explore" {
		t.Fatalf("GET /explore PrivateAlpha Location = %q, want /login?next=/explore", loc)
	}
	resp, _ = getBody(t, noRedirect, privateTS.URL+"/", nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("GET / PrivateAlpha signed-out = %d loc=%q, want 303 /login", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body = getBody(t, privateTS.Client(), privateTS.URL+"/explore", aliceCookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /explore PrivateAlpha signed-in = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "Public Repositories") {
		t.Fatal("GET /explore PrivateAlpha signed-in missing directory")
	}
}

func TestRepoPullsSearchAndAuthorFilter(t *testing.T) {
	_, pg, ts := newTestHub(t)
	ctx := context.Background()

	alice := mustCreateTestUser(t, pg, "alice")
	bob := mustCreateTestUser(t, pg, "bobby")
	rp := mustCreateTestRepo(t, pg, alice, "ocean", "Ocean repo", "public")

	pr1 := mustCreateTestPR(t, pg, rp.ID, alice.ID, "Add retry backoff 100%")
	pr2 := mustCreateTestPR(t, pg, rp.ID, bob.ID, "Emit p95 latency histogram")
	pr3 := mustCreateTestPR(t, pg, rp.ID, bob.ID, "Historical merged cleanup")
	if err := pg.SetPullRequestState(ctx, pr3.ID, "open", "merged"); err != nil {
		t.Fatalf("SetPullRequestState: %v", err)
	}
	_ = pr1
	_ = pr2

	// 1. Search by title + wildcard escaping ('%' matches literal 100% only).
	got, err := pg.SearchPullRequests(ctx, rp.ID, "open", "100%", "")
	if err != nil || len(got) != 1 || got[0].Title != "Add retry backoff 100%" {
		t.Fatalf("SearchPullRequests(100%%) = (%+v, %v)", got, err)
	}
	// 2. Search by #number across all states.
	got, err = pg.SearchPullRequests(ctx, rp.ID, "all", "#3", "")
	if err != nil || len(got) != 1 || got[0].Title != "Historical merged cleanup" {
		t.Fatalf("SearchPullRequests(#3) = (%+v, %v)", got, err)
	}
	// 3. Filter by exact author handle (accepting optional leading '@').
	got, err = pg.SearchPullRequests(ctx, rp.ID, "open", "", "@bobby")
	if err != nil || len(got) != 1 || got[0].Title != "Emit p95 latency histogram" {
		t.Fatalf("SearchPullRequests(author=@bobby) = (%+v, %v)", got, err)
	}
	// 3b. Search query q also matches @author handle (as advertised in the placeholder).
	got, err = pg.SearchPullRequests(ctx, rp.ID, "open", "@bobby", "")
	if err != nil || len(got) != 1 || got[0].Title != "Emit p95 latency histogram" {
		t.Fatalf("SearchPullRequests(q=@bobby) = (%+v, %v)", got, err)
	}
	// 4. Authors list includes both distinct authors sorted alphabetically.
	authors, err := pg.ListPullRequestAuthors(ctx, rp.ID)
	if err != nil || len(authors) != 2 || authors[0] != "alice" || authors[1] != "bobby" {
		t.Fatalf("ListPullRequestAuthors = (%v, %v), want [alice bobby]", authors, err)
	}

	// 5. HTTP GET /{owner}/{repo}/pulls?state=open&q=latency&author=bobby renders matching PR + removable chips.
	resp, body := getBody(t, ts.Client(), ts.URL+"/alice/ocean/pulls?state=open&q=latency&author=bobby", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET pulls search = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		"Emit p95 latency histogram",
		`<span>"latency"</span>`,
		"@bobby",
		"Clear all",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET pulls search missing %q", want)
		}
	}
	if strings.Contains(body, "Add retry backoff 100%") {
		t.Fatal("GET pulls search included non-matching PR")
	}
}
