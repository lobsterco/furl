package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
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

func TestPublicPROGCardsOEmbedAndSVGBadgesWithPrivacyGuards(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "embeds-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}

	env := &seed.Env{
		DB:                 pg,
		ManagedStore:       blobRoot,
		BaseURL:            "https://hub.furl.dev",
		PrimaryAdminHandle: "taylor",
		Now:                time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC),
	}
	if _, err := seed.Run(ctx, env, []string{"multiformat-pr"}); err != nil {
		t.Fatalf("seed multiformat-pr: %v", err)
	}

	// Create a private repo with a PR so we verify zero metadata disclosure.
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		t.Fatal(err)
	}
	privRB, err := env.RecreateRepo(ctx, team.Owner, "secret-lab", "Top secret", "private")
	if err != nil {
		t.Fatal(err)
	}
	baseSnap, err := privRB.Commit(ctx, "main", team.Owner, "init", nil, seed.FileTree{}.SetString("README.md", "secret"))
	if err != nil {
		t.Fatal(err)
	}
	headSnap, err := privRB.Commit(ctx, "exp", team.Owner, "exp", []string{baseSnap}, seed.FileTree{}.SetString("README.md", "secret v2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.CreatePullRequest(ctx, db.PullRequest{
		RepoID:       privRB.Repo.ID,
		Title:        "Confidential model",
		HeadBranch:   "exp",
		BaseBranch:   "main",
		AuthorID:     team.Owner.ID,
		BaseSnapshot: baseSnap,
		HeadSnapshot: headSnap,
	}); err != nil {
		t.Fatal(err)
	}

	// Also record a passing CI status on public ml-workbench main tip for ?kind=ci badge.
	pubRepo, err := pg.GetRepoByOwnerName(ctx, "taylor", "ml-workbench")
	if err != nil {
		t.Fatal(err)
	}
	pubStore, err := store.SubStore(blobRoot, pubRepo.StoragePrefix)
	if err != nil {
		t.Fatal(err)
	}
	mainRef, _, err := manifest.ReadRef(ctx, pubStore, "main")
	if err != nil {
		t.Fatalf("ReadRef(main): %v", err)
	}
	if _, err := pg.UpsertCommitStatus(ctx, db.CommitStatus{
		RepoID:       pubRepo.ID,
		SnapshotHash: mainRef.Snapshot,
		Context:      "ci/main",
		State:        "success",
		Description:  "main green",
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("embeds-test-secret-key-32-bytes!!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	client := ts.Client()

	// Create a shared diff via API so we also test /oembed for /d/<id>.
	shareBody := `{"title":"Loss ablation","report":{"version":1,"from":"main","to":"exp","files":[{"path":"a.txt","status":"modified","adapter":"text","summary":"+1 -0"}]}}`
	sResp, err := client.Post(ts.URL+"/api/v1/diffs/share", "application/json", strings.NewReader(shareBody))
	if err != nil || sResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/diffs/share = (%v, %v)", err, sResp.StatusCode)
	}
	var shared struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	_ = json.NewDecoder(sResp.Body).Decode(&shared)
	_ = sResp.Body.Close()

	// 1. Public PR OG PNG card returns a valid 1200x630 PNG.
	ogResp, err := client.Get(ts.URL + "/og/r/taylor/ml-workbench/pull/2.png")
	if err != nil || ogResp.StatusCode != http.StatusOK {
		t.Fatalf("GET public PR OG card = (%v, %v), want 200", err, ogResp.StatusCode)
	}
	ogBytes, _ := io.ReadAll(ogResp.Body)
	_ = ogResp.Body.Close()
	if ct := ogResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("PR OG Content-Type = %q, want image/png", ct)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(ogBytes))
	if err != nil || cfg.Width != 1200 || cfg.Height != 630 {
		t.Fatalf("PR OG PNG config = %+v err=%v, want 1200x630", cfg, err)
	}

	// 1b. Root homepage OG PNG card (/og/home.png) returns a valid 1200x630 PNG.
	homeOGResp, err := client.Get(ts.URL + "/og/home.png")
	if err != nil || homeOGResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /og/home.png = (%v, %v), want 200", err, homeOGResp.StatusCode)
	}
	homeOGBytes, _ := io.ReadAll(homeOGResp.Body)
	_ = homeOGResp.Body.Close()
	if ct := homeOGResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Home OG Content-Type = %q, want image/png", ct)
	}
	homeCfg, err := png.DecodeConfig(bytes.NewReader(homeOGBytes))
	if err != nil || homeCfg.Width != 1200 || homeCfg.Height != 630 {
		t.Fatalf("Home OG PNG config = %+v err=%v, want 1200x630", homeCfg, err)
	}

	// 2. HTML <head> OG + oEmbed discovery tags on root, login, public repo, public PR, and /d/<id>.
	for _, tc := range []struct {
		path  string
		wants []string
	}{
		{"/", []string{`property="og:image"`, `/og/home.png`, `property="og:image:width" content="1200"`, `name="twitter:card" content="summary_large_image"`}},
		{"/login", []string{`property="og:image"`, `/og/home.png`, `name="twitter:card" content="summary_large_image"`}},
		{"/taylor/ml-workbench", []string{`property="og:image"`, `/og/r/taylor/ml-workbench.png`, `property="og:image:width" content="1200"`, `type="application/json+oembed"`, `/oembed?format=json`}},
		{"/taylor/ml-workbench/pull/2", []string{`property="og:image"`, `/og/r/taylor/ml-workbench/pull/2.png`, `type="application/json+oembed"`, `/oembed?format=json`}},
		{"/d/" + shared.ID, []string{`property="og:image"`, `/og/d/` + shared.ID + `.png`, `type="application/json+oembed"`}},
	} {
		resp, err := client.Get(ts.URL + tc.path)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = (%v, %v)", tc.path, err, resp.StatusCode)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		htmlStr := string(b)
		for _, want := range tc.wants {
			if !strings.Contains(htmlStr, want) {
				t.Fatalf("GET %s missing %q", tc.path, want)
			}
		}
	}

	// 3. Standard oEmbed 1.0 JSON responses for repo, PR, and shared diff.
	for _, tc := range []struct {
		targetURL string
		wantThumb string
	}{
		{ts.URL + "/taylor/ml-workbench", ts.URL + "/og/r/taylor/ml-workbench.png"},
		{ts.URL + "/taylor/ml-workbench/pull/2", ts.URL + "/og/r/taylor/ml-workbench/pull/2.png"},
		{ts.URL + "/d/" + shared.ID, ts.URL + "/og/d/" + shared.ID + ".png"},
	} {
		resp, err := client.Get(ts.URL + "/oembed?format=json&url=" + url.QueryEscape(tc.targetURL))
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /oembed(%s) = (%v, %v)", tc.targetURL, err, resp.StatusCode)
		}
		var oe struct {
			Type            string `json:"type"`
			Version         string `json:"version"`
			Title           string `json:"title"`
			ProviderName    string `json:"provider_name"`
			ThumbnailURL    string `json:"thumbnail_url"`
			ThumbnailWidth  int    `json:"thumbnail_width"`
			ThumbnailHeight int    `json:"thumbnail_height"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&oe); err != nil {
			t.Fatalf("decode oembed(%s): %v", tc.targetURL, err)
		}
		_ = resp.Body.Close()
		if oe.Type != "link" || oe.Version != "1.0" || oe.ProviderName != "furl hub" || oe.ThumbnailURL != tc.wantThumb || oe.ThumbnailWidth != 1200 || oe.ThumbnailHeight != 630 || oe.Title == "" {
			t.Fatalf("unexpected oembed(%s) payload: %+v", tc.targetURL, oe)
		}
	}

	// oEmbed error cases: missing url -> 400, hostless/non-http(s) schemes -> 400, xml -> 501, foreign host -> 404.
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"", http.StatusBadRequest},
		{"url=" + url.QueryEscape("file:///taylor/ml-workbench"), http.StatusBadRequest},
		{"url=" + url.QueryEscape("javascript:/taylor/ml-workbench"), http.StatusBadRequest},
		{"url=" + url.QueryEscape("http:/taylor/ml-workbench"), http.StatusBadRequest},
		{"format=xml&url=" + url.QueryEscape(ts.URL+"/taylor/ml-workbench"), http.StatusNotImplemented},
		{"url=" + url.QueryEscape("https://evil.example/taylor/ml-workbench"), http.StatusNotFound},
	} {
		resp, err := client.Get(ts.URL + "/oembed?" + tc.query)
		if err != nil {
			t.Fatalf("GET /oembed?%s: %v", tc.query, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("GET /oembed?%s status = %d, want %d", tc.query, resp.StatusCode, tc.want)
		}
	}

	// 4. SVG status badges across default, ci, stars, and prs variants.
	for _, tc := range []struct {
		path  string
		wants []string
	}{
		{"/badge/taylor/ml-workbench.svg", []string{"<svg", "furl", "taylor/ml-workbench"}},
		{"/badge/taylor/ml-workbench.svg?kind=ci", []string{"<svg", "ci", "passing"}},
		{"/badge/taylor/ml-workbench.svg?kind=stars", []string{"<svg", "furl stars"}},
		{"/badge/taylor/ml-workbench.svg?kind=prs", []string{"<svg", "open PRs"}},
	} {
		resp, err := client.Get(ts.URL + tc.path)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = (%v, %v)", tc.path, err, resp.StatusCode)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
			t.Fatalf("GET %s Content-Type = %q, want image/svg+xml", tc.path, ct)
		}
		if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
			t.Fatalf("GET %s missing sandbox CSP: %q", tc.path, csp)
		}
		for _, want := range tc.wants {
			if !strings.Contains(string(body), want) {
				t.Fatalf("GET %s SVG missing %q\n%s", tc.path, want, string(body))
			}
		}
	}

	// 5. Private repo MUST return 404 across PR OG card, oEmbed, and SVG badges.
	for _, p := range []string{
		"/og/r/taylor/secret-lab/pull/1.png",
		"/oembed?url=" + url.QueryEscape(ts.URL+"/taylor/secret-lab"),
		"/oembed?url=" + url.QueryEscape(ts.URL+"/taylor/secret-lab/pull/1"),
		"/badge/taylor/secret-lab.svg",
		"/badge/taylor/secret-lab.svg?kind=ci",
	} {
		resp, err := client.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("private repo GET %s = %d, want 404", p, resp.StatusCode)
		}
	}

	// Authenticated private repo & PR HTML pages must NOT emit OG image or oEmbed discovery tags.
	sessTok, sessHash := hub.NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, team.Owner.ID, "embeds-test", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/taylor/secret-lab", "/taylor/secret-lab/pull/1"} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+p, nil)
		req.AddCookie(&http.Cookie{Name: "furl_hub_session", Value: sessTok})
		resp, err := client.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("authenticated GET %s = (%v, %v)", p, err, resp.StatusCode)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		htmlStr := string(b)
		if strings.Contains(htmlStr, `property="og:image"`) || strings.Contains(htmlStr, `application/json+oembed`) {
			t.Fatalf("private page %s leaked OG/oEmbed tags in <head>", p)
		}
	}

	// 6. PrivateAlpha MUST also return 404 for public repo/PR OG, oEmbed, and badges.
	alphaSrv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("embeds-alpha-secret-key-32-bytes!"),
		PrivateAlpha: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	alphaTS := httptest.NewServer(alphaSrv)
	t.Cleanup(alphaTS.Close)
	for _, p := range []string{
		"/og/r/taylor/ml-workbench.png",
		"/og/r/taylor/ml-workbench/pull/2.png",
		"/oembed?url=" + url.QueryEscape(alphaTS.URL+"/taylor/ml-workbench"),
		"/oembed?url=" + url.QueryEscape(alphaTS.URL+"/taylor/ml-workbench/pull/2"),
		"/badge/taylor/ml-workbench.svg",
	} {
		resp, err := alphaTS.Client().Get(alphaTS.URL + p)
		if err != nil {
			t.Fatalf("PrivateAlpha GET %s: %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("PrivateAlpha GET %s = %d, want 404", p, resp.StatusCode)
		}
	}
}
