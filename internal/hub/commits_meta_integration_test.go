package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/repo"
)

func TestRepoCommitsPageHandlesManyGitAndUserMetaKeysWithoutColumnExplosion(t *testing.T) {
	srv, _, ts := newTestHub(t)
	ctx := context.Background()

	if _, err := srv.EnsureBootstrapAdmin(ctx, "taylor", "taylor@example.com", "correcthorsebattery"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	loginBody, _ := json.Marshal(map[string]string{
		"username":   "taylor",
		"password":   "correcthorsebattery",
		"token_name": "test-cli",
	})
	resp, err := ts.Client().Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/login = (%v, %v), want 200", err, resp.StatusCode)
	}
	var loginOut struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&loginOut); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	_ = resp.Body.Close()

	createReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/repos",
		strings.NewReader(`{"name":"meta-repo","visibility":"public","storage_mode":"managed"}`))
	createReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	createReq.Header.Set("Content-Type", "application/json")
	cResp, err := ts.Client().Do(createReq)
	if err != nil || cResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/repos = (%v, %v), want 201", err, cResp.StatusCode)
	}
	_ = cResp.Body.Close()

	t.Setenv("FURL_HUB_TOKEN", loginOut.Token)
	srcDir := filepath.Join(t.TempDir(), "meta-src")
	r, err := repo.Init(srcDir, ts.URL+"/taylor/meta-repo", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()

	if err := os.WriteFile(filepath.Join(srcDir, "metrics.csv"), []byte("step,loss\n1,0.382\n"), 0o644); err != nil {
		t.Fatalf("write metrics.csv: %v", err)
	}
	const gitSHA = "0123456789abcdef0123456789abcdef01234567"
	meta := map[string]string{
		"git_author_tz":      "-0800",
		"git_committer":      "Taylor <taylor@example.com>",
		"git_committer_time": "1700000000",
		"git_committer_tz":   "-0800",
		"git_sha":            gitSHA,
		"accuracy":           "0.91",
		"dataset":            "imagenet",
		"learning_rate":      "3e-4",
		"optimizer":          "adamw",
		"val_loss":           "0.382",
	}
	if _, err := r.Commit(ctx, "mirrored git import with metrics", meta, false); err != nil {
		t.Fatalf("r.Commit: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("r.Push: %v", err)
	}

	pageResp, err := ts.Client().Get(ts.URL + "/taylor/meta-repo/commits/main")
	if err != nil {
		t.Fatalf("GET commits page: %v", err)
	}
	pageBody, _ := io.ReadAll(pageResp.Body)
	_ = pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("GET commits page status %d: %s", pageResp.StatusCode, string(pageBody))
	}
	html := string(pageBody)

	if !strings.Contains(html, "overflow-x:auto") {
		t.Fatalf("commits page missing overflow-x:auto table wrapper")
	}
	// No metadata key (git_* or user -k) should ever render as a table column.
	for _, absent := range []string{"<th>git_author_tz</th>", "<th>git_committer</th>", "<th>git_sha</th>", "<th>accuracy</th>", "<th>val_loss</th>"} {
		if strings.Contains(html, absent) {
			t.Fatalf("commits page should not render metadata as a table column: %s", absent)
		}
	}
	for _, want := range []string{
		"mirrored git import with metrics",
		`class="commit-meta-icon-btn"`,
		`title="View commit metadata (10 keys)"`,
		`id="commit-meta-modal"`,
		"openCommitMetaModal(this)",
		"git_author_tz",
		"git_committer_time",
		gitSHA,
		"optimizer",
		"val_loss",
		"0.382",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("commits page missing %q", want)
		}
	}
}
