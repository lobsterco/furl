package seed_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/view"
)

func TestAllSeedsIdempotencyDiffRenderingAndWebMerge(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "seed-blobs"))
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

	// 1. Run every registered seed via "all".
	allSeeds := seed.List()
	if len(allSeeds) < 5 {
		t.Fatalf("expected at least 5 registered seeds, got %d", len(allSeeds))
	}
	res, err := seed.Run(ctx, env, []string{"all"})
	if err != nil {
		t.Fatalf("seed.Run(all): %v", err)
	}
	if len(res.Seeds) != len(allSeeds) {
		t.Fatalf("executed %d seeds, want %d", len(res.Seeds), len(allSeeds))
	}
	if len(res.Repos) < 6 {
		t.Fatalf("expected >=6 repos across all seeds, got %d", len(res.Repos))
	}

	// 2. Verify idempotency: re-running multiformat-pr & merge-torture cleans up
	//    prior blobs/repos and recreates them cleanly with PR numbering reset to #1.
	res2, err := seed.Run(ctx, env, []string{"multiformat-pr,merge-torture"})
	if err != nil {
		t.Fatalf("idempotent re-seed failed: %v", err)
	}
	if len(res2.Repos) != 2 {
		t.Fatalf("re-seed returned %d repos, want 2", len(res2.Repos))
	}
	if res2.Repos[0].PRs[0].Number != 1 {
		t.Fatalf("re-seeded PR numbering did not reset to 1: got %d", res2.Repos[0].PRs[0].Number)
	}

	// 3. Boot real Hub HTTP server against seeded DB + store and verify every
	//    flagship PR renders cleanly and 3-way web merge behaves as designed!
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("seed-integration-test-secret-32b"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	// Mint a session cookie for @taylor to test private repos & web merge POSTs.
	taylor, err := pg.GetUserByHandle(ctx, "taylor")
	if err != nil {
		t.Fatalf("GetUserByHandle(taylor): %v", err)
	}
	sessTok, sessHash := hub.NewSessionToken()
	if err := pg.CreateSession(ctx, sessHash, taylor.ID, "seed-test", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := &http.Cookie{Name: "furl_hub_session", Value: sessTok}
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	getHTML := func(path string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.AddCookie(cookie)
		resp, err := noRedir.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200\n%s", path, resp.StatusCode, string(body))
		}
		return string(body)
	}

	// 3a. Verify 13+ format mega-PR renders all semantic diffs cleanly (NOT encrypted)!
	megaHTML := getHTML("/taylor/ml-workbench/pull/2")
	if strings.Contains(megaHTML, "Encrypted repo") {
		t.Fatalf("ml-workbench PR #2 unexpectedly treated as encrypted repo")
	}
	for _, want := range []string{
		"Ready to merge",
		"Clean 3-way merge",
		"All checks passed",
		"3/3 passing",
		`class="mono pr-check-context">ci/eval-gate<`,
		`class="mono pr-check-context">ci/unit<`,
		`class="mono pr-check-context">ci/parquet-schema<`,
		"src/train.py",
		"configs/hyperparams.json",
		"metrics/eval.csv",
		"data/eval.parquet",
		"state/runs.sqlite",
		"figures/loss_curve.png",
		"brand/mascot.svg",
		"audio/chime.wav",
		"notebooks/experiment.ipynb",
		"weights/model.safetensors",
		"tensors/embeddings.npz",
		"dist/bundle.zip",
		"releases/artifact.tar.gz",
		"paper/report.pdf",
		"F8_E4M3",                                  // Safetensors semantic adapter output
		"checkpoints",                              // SQLite semantic adapter output
		"category",                                 // Parquet semantic adapter output
		"Furl Multimodal Training Report v2 - FP8", // PDF /Title metadata intact
		"-39 percent relative",                     // PDF escaped parentheses text intact
		`data-file-path="configs/hyperparams.json" data-row-num="1"`,
		"Raw diff",
		"diff-pane-raw-",
		`data-sec-key="s0"`,
		`data-sec-key="s1"`,
	} {
		if !strings.Contains(megaHTML, want) {
			t.Fatalf("ml-workbench PR #2 HTML missing expected format/check %q", want)
		}
	}

	if strings.Contains(megaHTML, "/notebooks/experiment.ipynb\"") && strings.Contains(megaHTML, `<img src="/taylor/ml-workbench/raw/`) {
		// Verify no <img> tag ever points at the raw .ipynb JSON file!
		if strings.Contains(megaHTML, `notebooks/experiment.ipynb" style="max-width`) {
			t.Fatalf("PR #2 rendered a broken <img> pointing directly at raw notebooks/experiment.ipynb")
		}
	}
	if !strings.Contains(megaHTML, `<audio controls src="`) {
		t.Fatalf("PR #2 missing <audio controls> players for KindAudio sections")
	}
	cmpHTML := getHTML("/taylor/ml-workbench/compare/main...feat%2Ffp8-cosine-multimodal")
	if !strings.Contains(cmpHTML, `<audio controls src="`) || !strings.Contains(cmpHTML, `Pixel Diff`) {
		t.Fatalf("compare page missing audio or image diff rendering")
	}

	// 3b. Verify cross-repo PR references & stacked PR list render cleanly.
	corePulls := getHTML("/taylor/furl-core/pulls")
	if !strings.Contains(corePulls, "[Stack 1/3]") || !strings.Contains(corePulls, "[Stack 3/3]") {
		t.Fatalf("furl-core pulls missing stacked PRs")
	}
	studioPR1 := getHTML("/taylor/furl-studio/pull/1")
	if !strings.Contains(studioPR1, "taylor/furl-core#3") {
		t.Fatalf("furl-studio PR #1 missing cross-repo reference")
	}

	// 3c. Verify branch-protection private repo & genuinely SSHSIG-signed release/v1.0 snapshot!
	vaultPR1 := getHTML("/taylor/release-vault/pull/1")
	if !strings.Contains(vaultPR1, "Add on-call runbook") {
		t.Fatalf("release-vault PR #1 missing expected title")
	}
	vaultRepo, err := pg.GetRepoByOwnerName(ctx, "taylor", "release-vault")
	if err != nil {
		t.Fatalf("GetRepoByOwnerName(release-vault): %v", err)
	}
	vaultStore, err := store.SubStore(blobRoot, vaultRepo.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore: %v", err)
	}
	relRef, _, err := manifest.ReadRef(ctx, vaultStore, "release/v1.0")
	if err != nil {
		t.Fatalf("ReadRef(release/v1.0): %v", err)
	}
	relSnap, err := manifest.ReadSnapshot(ctx, vaultStore, relRef.Snapshot)
	if err != nil {
		t.Fatalf("ReadSnapshot(release/v1.0): %v", err)
	}
	if vr := relSnap.Verify(nil); !vr.Signed || !vr.Valid {
		t.Fatalf("expected release/v1.0 snapshot to carry a valid SSHSIG signature, got %+v", vr)
	}

	// 3d. Verify large-tree PR renders cleanly.
	atlasPR1 := getHTML("/taylor/monorepo-atlas/pull/1")
	if !strings.Contains(atlasPR1, "services/gateway/handler.go") || !strings.Contains(atlasPR1, "services/billing/metrics.go") {
		t.Fatalf("monorepo-atlas PR #1 missing expected service files")
	}

	// 3e. Exercise merge-torture PRs via real HTTP POST /merge!
	postMerge := func(path string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, nil)
		req.AddCookie(cookie)
		resp, err := noRedir.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	// PR #2 (diverged clean 3-way merge across Go + Parquet) MUST merge cleanly!
	mergeResp := postMerge("/taylor/merge-lab/pull/2/merge")
	if mergeResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST merge-lab PR #2 merge = %d, want 303", mergeResp.StatusCode)
	}
	mergeLab, _ := pg.GetRepoByOwnerName(ctx, "taylor", "merge-lab")
	pr2After, _ := pg.GetPullRequestByNumber(ctx, mergeLab.ID, 2)
	if pr2After.State != "merged" || pr2After.MergedSnapshot == "" {
		t.Fatalf("expected merge-lab PR #2 state=merged, got %+v", pr2After)
	}

	// PR #3 (JSON + PNG conflict) and PR #4 (file vs dir collision) MUST remain open!
	_ = postMerge("/taylor/merge-lab/pull/3/merge")
	pr3After, _ := pg.GetPullRequestByNumber(ctx, mergeLab.ID, 3)
	if pr3After.State != "open" {
		t.Fatalf("expected conflicting PR #3 to remain open, got state=%q", pr3After.State)
	}
	_ = postMerge("/taylor/merge-lab/pull/4/merge")
	pr4After, _ := pg.GetPullRequestByNumber(ctx, mergeLab.ID, 4)
	if pr4After.State != "open" {
		t.Fatalf("expected file/dir collision PR #4 to remain open, got state=%q", pr4After.State)
	}

	// 3f. Sparse clone `taylor/ml-workbench --view code` from live Hub server
	//     and verify `furl status` reports ZERO modifieds and ZERO collisions!
	cloneDir := filepath.Join(t.TempDir(), "ml-workbench")
	cloned, err := repo.Clone(ctx, ts.URL+"/taylor/ml-workbench", cloneDir, "main", view.ViewSpec{Views: []string{"code"}}, "", false, false)
	if err != nil {
		t.Fatalf("repo.Clone(ml-workbench --view code): %v", err)
	}
	defer cloned.Close()
	st, err := cloned.Status(ctx)
	if err != nil {
		t.Fatalf("cloned.Status: %v", err)
	}
	if len(st.Changes) != 0 {
		t.Fatalf("expected clean status on fresh sparse clone of seeded repo, got %+v", st.Changes)
	}

	// Unknown seed name must return a clear error.
	if _, err := seed.Run(ctx, env, []string{"does-not-exist"}); err == nil || !strings.Contains(err.Error(), "unknown seed") {
		t.Fatalf("expected unknown seed error, got %v", err)
	}
}
