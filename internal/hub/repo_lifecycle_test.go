package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

func lcCreateToken(t *testing.T, env *inviteTestEnv, userID, name string) string {
	t.Helper()
	plain, prefix, hash := hub.NewAPIToken()
	if _, err := env.pg.CreateAPIToken(context.Background(), db.APIToken{
		UserID:      userID,
		Name:        name,
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken %s: %v", name, err)
	}
	return plain
}

func lcJSONRequest(t *testing.T, client *http.Client, method, endpoint, token string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, endpoint, rd)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func lcSeedBranch(t *testing.T, st store.Store, name, snapshot, updatedBy string) {
	t.Helper()
	_, err := manifest.WriteRef(context.Background(), st, name, manifest.Ref{
		Snapshot:  snapshot,
		UpdatedAt: time.Now().UTC(),
		UpdatedBy: updatedBy,
	}, "")
	if err != nil {
		t.Fatalf("WriteRef %s: %v", name, err)
	}
}

func lcCreateWriter(t *testing.T, env *inviteTestEnv, repoID, handle string) (*db.User, *http.Cookie) {
	t.Helper()
	pwHash, err := hub.HashPassword(handle + "pass123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	u, err := env.pg.CreateUser(context.Background(), db.CreateUserParams{
		Handle:        handle,
		Email:         handle + "@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser %s: %v", handle, err)
	}
	if err := env.pg.UpsertCollaborator(context.Background(), repoID, u.ID, "write"); err != nil {
		t.Fatalf("UpsertCollaborator %s: %v", handle, err)
	}
	return u, env.issueSessionCookie(t, handle, handle+"pass123")
}

func TestRepoLifecycleBranchesWebAccess(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	admin, adminCookie := env.createAdminAndSession(t)

	repo, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:       admin.ID,
		Name:          "reef",
		Visibility:    "private",
		StorageMode:   "managed",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo reef: %v", err)
	}
	if _, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:       admin.ID,
		Name:          "taken",
		Visibility:    "private",
		StorageMode:   "managed",
		DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("CreateRepo taken: %v", err)
	}
	if _, err := env.pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:  repo.ID,
		Pattern: "release/*",
	}); err != nil {
		t.Fatalf("UpsertBranchRule: %v", err)
	}
	_, writerCookie := lcCreateWriter(t, env, repo.ID, "writer")

	sub, err := store.SubStore(env.blobStore, repo.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore: %v", err)
	}
	lcSeedBranch(t, sub, "main", "1111111111111111111111111111111111111111", "owner")
	lcSeedBranch(t, sub, "feature", "2222222222222222222222222222222222222222", "writer")
	lcSeedBranch(t, sub, "release/v1", "3333333333333333333333333333333333333333", "owner")

	// Writer (write collaborator, not admin) can view the dedicated branches page.
	resp, body := env.getWithCookie(t, "/owner/reef/branches", writerCookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /owner/reef/branches as writer = %d, want 200 (body=%s)", resp.StatusCode, body)
	}
	for _, want := range []string{
		"Branches",
		"main",
		"feature",
		"release/v1",
		"default",
		"protected",
		`action="/owner/reef/branches/create"`,
		`action="/owner/reef/branches/delete"`,
		`/owner/reef/compare/main...feature`,
		`/owner/reef/pulls/new?base=main&amp;head=feature`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("branches page missing %q:\n%s", want, body)
		}
	}

	// Writer creates a branch and is redirected back to /branches (never admin-only /settings).
	resp, _ = env.postForm(t, "/owner/reef/branches/create", writerCookie, url.Values{
		"name": {"dev"},
		"from": {"main"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST branches/create status = %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/owner/reef/branches?msg=") || strings.Contains(loc, "/settings") {
		t.Fatalf("branches/create redirect = %q, want /owner/reef/branches?msg=...", loc)
	}
	ref, _, err := manifest.ReadRef(ctx, sub, "dev")
	if err != nil || ref.Snapshot != "1111111111111111111111111111111111111111" {
		t.Fatalf("created branch dev = (%+v, %v), want snapshot from main", ref, err)
	}

	// Duplicate branch create redirects with err back to /branches.
	resp, _ = env.postForm(t, "/owner/reef/branches/create", writerCookie, url.Values{
		"name": {"dev"},
		"from": {"main"},
	})
	loc = resp.Header.Get("Location")
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/owner/reef/branches?err=") {
		t.Fatalf("duplicate branches/create = (%d, %q), want 303 /owner/reef/branches?err=", resp.StatusCode, loc)
	}

	// Writer deletes an unprotected branch; redirected to /branches.
	resp, _ = env.postForm(t, "/owner/reef/branches/delete", writerCookie, url.Values{"name": {"dev"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("DELETE dev status = %d, want 303", resp.StatusCode)
	}
	loc = resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/owner/reef/branches?msg=") || strings.Contains(loc, "/settings") {
		t.Fatalf("branches/delete redirect = %q, want /owner/reef/branches?msg=...", loc)
	}
	if _, _, err := manifest.ReadRef(ctx, sub, "dev"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("branch dev after delete = %v, want ErrNotFound", err)
	}

	// Writer cannot delete the default branch.
	resp, _ = env.postForm(t, "/owner/reef/branches/delete", writerCookie, url.Values{"name": {"main"}})
	loc = resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/owner/reef/branches?err=") || !strings.Contains(loc, "Cannot+delete+default+branch") {
		t.Fatalf("delete default branch redirect = %q, want err Cannot delete default branch", loc)
	}
	if _, _, err := manifest.ReadRef(ctx, sub, "main"); err != nil {
		t.Fatalf("default branch main disappeared: %v", err)
	}

	// Writer cannot delete a protected branch.
	resp, _ = env.postForm(t, "/owner/reef/branches/delete", writerCookie, url.Values{"name": {"release/v1"}})
	loc = resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/owner/reef/branches?err=") || !strings.Contains(loc, "Cannot+delete+protected+branch") {
		t.Fatalf("delete protected branch redirect = %q, want err Cannot delete protected branch", loc)
	}
	if _, _, err := manifest.ReadRef(ctx, sub, "release/v1"); err != nil {
		t.Fatalf("protected branch release/v1 disappeared: %v", err)
	}

	// Writer cannot rename or delete the repository (admin-only).
	resp, _ = env.postForm(t, "/owner/reef/settings/rename", writerCookie, url.Values{"name": {"hijacked"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("writer rename status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.postForm(t, "/owner/reef/settings/delete", writerCookie, url.Values{"confirm": {"owner/reef"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("writer delete status = %d, want 403", resp.StatusCode)
	}
	if still, err := env.pg.GetRepoByOwnerName(ctx, "owner", "reef"); err != nil || still.ID != repo.ID {
		t.Fatalf("repo after writer mutation attempts = (%+v, %v), want reef intact", still, err)
	}

	// Admin renames via web; success redirects to the new repo settings path.
	resp, _ = env.postForm(t, "/owner/reef/settings/rename", adminCookie, url.Values{"name": {"reef-v2"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("admin rename status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/owner/reef-v2/settings?msg=Repository+renamed" {
		t.Fatalf("admin rename redirect = %q, want /owner/reef-v2/settings?msg=Repository+renamed", loc)
	}
	if _, err := env.pg.GetRepoByOwnerName(ctx, "owner", "reef"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("old repo name lookup after rename = %v, want ErrNotFound", err)
	}
	renamed, err := env.pg.GetRepoByOwnerName(ctx, "owner", "reef-v2")
	if err != nil || renamed.ID != repo.ID {
		t.Fatalf("new repo name lookup after rename = (%+v, %v)", renamed, err)
	}

	// Conflict and invalid names redirect back with err and leave the name unchanged.
	resp, _ = env.postForm(t, "/owner/reef-v2/settings/rename", adminCookie, url.Values{"name": {"TAKEN"}})
	loc = resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/owner/reef-v2/settings?err=") {
		t.Fatalf("rename conflict redirect = %q, want /owner/reef-v2/settings?err=...", loc)
	}
	resp, _ = env.postForm(t, "/owner/reef-v2/settings/rename", adminCookie, url.Values{"name": {"bad name!"}})
	loc = resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/owner/reef-v2/settings?err=") {
		t.Fatalf("rename invalid redirect = %q, want /owner/reef-v2/settings?err=...", loc)
	}
	if still, err := env.pg.GetRepoByID(ctx, repo.ID); err != nil || still.Name != "reef-v2" {
		t.Fatalf("repo after failed renames = (%+v, %v), want name reef-v2", still, err)
	}

	// Settings page shows the new lifecycle cards and links to /branches instead
	// of trapping branch create/delete forms behind admin-only settings.
	resp, body = env.getWithCookie(t, "/owner/reef-v2/settings", adminCookie)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET renamed settings = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{"Rename Repository", "Danger Zone", "Manage branches", "/owner/reef-v2/branches", "/owner/reef-v2/settings/rename", "/owner/reef-v2/settings/delete"} {
		if !strings.Contains(body, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if strings.Contains(body, "/branches/create") || strings.Contains(body, "/branches/delete") {
		t.Fatalf("settings page still contains trapped branch create/delete forms")
	}
}

func TestRepoLifecycleRESTAPIAndBranchProtection(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	admin, _ := env.createAdminAndSession(t)

	repo, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:       admin.ID,
		Name:          "reef",
		Description:   "initial",
		Visibility:    "private",
		StorageMode:   "managed",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if _, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:     admin.ID,
		Name:        "taken",
		Description: "other",
		Visibility:  "private",
		StorageMode: "managed",
	}); err != nil {
		t.Fatalf("CreateRepo taken: %v", err)
	}
	writer, _ := lcCreateWriter(t, env, repo.ID, "apiteam")
	adminTok := lcCreateToken(t, env, admin.ID, "admin")
	writerTok := lcCreateToken(t, env, writer.ID, "writer")

	if _, err := env.pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:  repo.ID,
		Pattern: "release/*",
	}); err != nil {
		t.Fatalf("UpsertBranchRule: %v", err)
	}
	sub, err := store.SubStore(env.blobStore, repo.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore: %v", err)
	}
	lcSeedBranch(t, sub, "main", "1111111111111111111111111111111111111111", "owner")
	lcSeedBranch(t, sub, "feature", "2222222222222222222222222222222222222222", "owner")
	lcSeedBranch(t, sub, "release/v1", "3333333333333333333333333333333333333333", "owner")
	if _, err := sub.PutIfAbsent(ctx, "packs/keep.pack", strings.NewReader("pack-bytes")); err != nil {
		t.Fatalf("PutIfAbsent pack: %v", err)
	}

	base := env.ts.URL + "/api/v1/repos/owner/reef"
	client := env.client

	// GET branches returns default_branch and ordered branch records.
	status, body := lcJSONRequest(t, client, http.MethodGet, base+"/branches", writerTok, nil)
	if status != http.StatusOK {
		t.Fatalf("GET branches = %d: %s", status, body)
	}
	var listOut struct {
		DefaultBranch string `json:"default_branch"`
		Branches      []struct {
			Name      string `json:"name"`
			Snapshot  string `json:"snapshot"`
			UpdatedBy string `json:"updated_by"`
			Default   bool   `json:"default"`
			Protected bool   `json:"protected"`
		} `json:"branches"`
	}
	if err := json.Unmarshal(body, &listOut); err != nil {
		t.Fatalf("decode branches list: %v (%s)", err, body)
	}
	if listOut.DefaultBranch != "main" || len(listOut.Branches) != 3 {
		t.Fatalf("branches response = %+v", listOut)
	}
	if listOut.Branches[0].Name != "main" || !listOut.Branches[0].Default || listOut.Branches[0].Protected {
		t.Fatalf("first branch = %+v, want main default", listOut.Branches[0])
	}
	if listOut.Branches[1].Name != "feature" || listOut.Branches[1].Default || listOut.Branches[1].Protected || listOut.Branches[1].UpdatedBy != "owner" {
		t.Fatalf("second branch = %+v, want feature unprotected", listOut.Branches[1])
	}
	if listOut.Branches[2].Name != "release/v1" || !listOut.Branches[2].Protected {
		t.Fatalf("third branch = %+v, want protected release/v1", listOut.Branches[2])
	}

	// POST branches: writer creates a branch from main.
	status, body = lcJSONRequest(t, client, http.MethodPost, base+"/branches", writerTok, map[string]string{
		"name": "dev",
		"from": "main",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST branches create = %d: %s", status, body)
	}
	var created struct {
		Name      string `json:"name"`
		Snapshot  string `json:"snapshot"`
		UpdatedBy string `json:"updated_by"`
	}
	if err := json.Unmarshal(body, &created); err != nil ||
		created.Name != "dev" || created.Snapshot != "1111111111111111111111111111111111111111" || created.UpdatedBy != "apiteam" {
		t.Fatalf("created branch response = %+v (err=%v) body=%s", created, err, body)
	}
	if ref, _, err := manifest.ReadRef(ctx, sub, "dev"); err != nil || ref.Snapshot != created.Snapshot {
		t.Fatalf("stored branch dev = (%+v, %v)", ref, err)
	}

	// Duplicate creation conflicts; invalid names and missing sources are bad requests.
	status, _ = lcJSONRequest(t, client, http.MethodPost, base+"/branches", writerTok, map[string]string{"name": "dev", "from": "main"})
	if status != http.StatusConflict {
		t.Fatalf("duplicate POST branches = %d, want 409", status)
	}
	status, _ = lcJSONRequest(t, client, http.MethodPost, base+"/branches", writerTok, map[string]string{"name": "bad name", "from": "main"})
	if status != http.StatusBadRequest {
		t.Fatalf("invalid name POST branches = %d, want 400", status)
	}
	status, _ = lcJSONRequest(t, client, http.MethodPost, base+"/branches", writerTok, map[string]string{"name": "ghost", "from": "missing"})
	if status != http.StatusBadRequest {
		t.Fatalf("missing source POST branches = %d, want 400", status)
	}

	// DELETE branches: unprotected succeeds, default is 400, protected is 403.
	status, body = lcJSONRequest(t, client, http.MethodDelete, base+"/branches/dev", writerTok, nil)
	if status != http.StatusOK {
		t.Fatalf("DELETE dev = %d: %s", status, body)
	}
	if _, _, err := manifest.ReadRef(ctx, sub, "dev"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("branch dev after API delete = %v, want ErrNotFound", err)
	}
	status, _ = lcJSONRequest(t, client, http.MethodDelete, base+"/branches/main", writerTok, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("DELETE default branch = %d, want 400", status)
	}
	status, _ = lcJSONRequest(t, client, http.MethodDelete, base+"/branches/release/v1", writerTok, nil)
	if status != http.StatusForbidden {
		t.Fatalf("DELETE protected branch = %d, want 403", status)
	}
	if _, _, err := manifest.ReadRef(ctx, sub, "release/v1"); err != nil {
		t.Fatalf("protected branch disappeared: %v", err)
	}

	// Writer cannot PATCH or DELETE the repository.
	status, _ = lcJSONRequest(t, client, http.MethodPatch, base, writerTok, map[string]string{"description": "nope"})
	if status != http.StatusForbidden {
		t.Fatalf("writer PATCH repo = %d, want 403", status)
	}
	status, _ = lcJSONRequest(t, client, http.MethodDelete, base, writerTok, nil)
	if status != http.StatusForbidden {
		t.Fatalf("writer DELETE repo = %d, want 403", status)
	}

	// Admin PATCH updates settings and renames cleanly.
	status, body = lcJSONRequest(t, client, http.MethodPatch, base, adminTok, map[string]string{
		"description":    "updated",
		"visibility":     "public",
		"default_branch": "feature",
	})
	if status != http.StatusOK {
		t.Fatalf("PATCH repo settings = %d: %s", status, body)
	}
	var patched struct {
		Owner         string `json:"owner"`
		Name          string `json:"name"`
		Description   string `json:"description"`
		Visibility    string `json:"visibility"`
		DefaultBranch string `json:"default_branch"`
		RemoteURI     string `json:"remote_uri"`
	}
	if err := json.Unmarshal(body, &patched); err != nil {
		t.Fatalf("decode PATCH response: %v", err)
	}
	if patched.Description != "updated" || patched.Visibility != "public" || patched.DefaultBranch != "feature" {
		t.Fatalf("PATCH settings response = %+v", patched)
	}
	status, body = lcJSONRequest(t, client, http.MethodPatch, base, adminTok, map[string]string{"name": "reef-api"})
	if status != http.StatusOK {
		t.Fatalf("PATCH repo rename = %d: %s", status, body)
	}
	if err := json.Unmarshal(body, &patched); err != nil {
		t.Fatalf("decode rename response: %v", err)
	}
	if patched.Name != "reef-api" || patched.Owner != "owner" || patched.RemoteURI != env.ts.URL+"/owner/reef-api" {
		t.Fatalf("rename response = %+v", patched)
	}
	if _, err := env.pg.GetRepoByOwnerName(ctx, "owner", "reef"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("old name after API rename = %v, want ErrNotFound", err)
	}

	// Duplicate rename returns 409 without applying other fields.
	status, body = lcJSONRequest(t, client, http.MethodPatch, env.ts.URL+"/api/v1/repos/owner/reef-api", adminTok, map[string]string{
		"name":        "TAKEN",
		"description": "should-not-stick",
	})
	if status != http.StatusConflict {
		t.Fatalf("PATCH duplicate name = %d: %s, want 409", status, body)
	}
	still, err := env.pg.GetRepoByOwnerName(ctx, "owner", "reef-api")
	if err != nil || still.Description != "updated" {
		t.Fatalf("repo after duplicate rename = (%+v, %v), want description updated", still, err)
	}

	// Invalid PATCH input returns 400.
	for _, bad := range []map[string]string{
		{"visibility": "secret"},
		{"name": "bad name!"},
		{"default_branch": ""},
	} {
		status, body = lcJSONRequest(t, client, http.MethodPatch, env.ts.URL+"/api/v1/repos/owner/reef-api", adminTok, bad)
		if status != http.StatusBadRequest {
			t.Fatalf("PATCH invalid %v = %d: %s, want 400", bad, status, body)
		}
	}

	// Admin DELETE removes the DB row, cleans managed objects, and returns JSON.
	status, body = lcJSONRequest(t, client, http.MethodDelete, env.ts.URL+"/api/v1/repos/owner/reef-api", adminTok, nil)
	if status != http.StatusOK {
		t.Fatalf("DELETE repo = %d: %s", status, body)
	}
	var deleted struct {
		Deleted bool   `json:"deleted"`
		Repo    string `json:"repo"`
	}
	if err := json.Unmarshal(body, &deleted); err != nil || !deleted.Deleted || deleted.Repo != "owner/reef-api" {
		t.Fatalf("DELETE repo response = %+v (err=%v) body=%s", deleted, err, body)
	}
	if _, err := env.pg.GetRepoByID(ctx, repo.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("repo after DELETE = %v, want ErrNotFound", err)
	}
	if infos, err := sub.List(ctx, ""); err != nil || len(infos) != 0 {
		t.Fatalf("managed objects after DELETE = (%+v, %v), want empty", infos, err)
	}
}

func TestRepoLifecycleDeleteSafetyAndManagedCleanup(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	admin, adminCookie := env.createAdminAndSession(t)
	adminTok := lcCreateToken(t, env, admin.ID, "admin")

	// Managed repo deleted via the web UI requires exact owner/repo confirmation,
	// leaves data intact on mismatch, and removes managed objects on match.
	webRepo, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:       admin.ID,
		Name:          "webdel",
		Visibility:    "private",
		StorageMode:   "managed",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo webdel: %v", err)
	}
	webSub, err := store.SubStore(env.blobStore, webRepo.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore webdel: %v", err)
	}
	if _, err := webSub.PutIfAbsent(ctx, "packs/web.pack", strings.NewReader("web")); err != nil {
		t.Fatalf("seed webdel pack: %v", err)
	}
	lcSeedBranch(t, webSub, "main", "4444444444444444444444444444444444444444", "owner")

	resp, _ := env.postForm(t, "/owner/webdel/settings/delete", adminCookie, url.Values{"confirm": {"wrong"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete wrong confirm status = %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/owner/webdel/settings?err=") || !strings.Contains(loc, "Type+owner%2Fwebdel+to+confirm+deletion") {
		t.Fatalf("delete wrong confirm redirect = %q", loc)
	}
	if _, err := env.pg.GetRepoByID(ctx, webRepo.ID); err != nil {
		t.Fatalf("repo disappeared after bad confirm: %v", err)
	}
	if infos, err := webSub.List(ctx, ""); err != nil || len(infos) != 2 {
		t.Fatalf("webdel objects after bad confirm = (%+v, %v), want 2", infos, err)
	}

	resp, _ = env.postForm(t, "/owner/webdel/settings/delete", adminCookie, url.Values{"confirm": {"owner/webdel"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete confirmed status = %d, want 303", resp.StatusCode)
	}
	loc = resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/?msg=Deleted+repository+owner%2Fwebdel") {
		t.Fatalf("delete confirmed redirect = %q, want /?msg=Deleted+repository...", loc)
	}
	if _, err := env.pg.GetRepoByID(ctx, webRepo.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("webdel repo after delete = %v, want ErrNotFound", err)
	}
	if infos, err := webSub.List(ctx, ""); err != nil || len(infos) != 0 {
		t.Fatalf("webdel objects after delete = (%+v, %v), want empty", infos, err)
	}

	// BYOBS repo deleted via API: DB row is gone, managed store objects under its
	// prefix (standing in for a customer bucket) are NEVER touched.
	byobsRepo, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:       admin.ID,
		Name:          "byobskeep",
		Visibility:    "private",
		StorageMode:   "byobs",
		StoragePrefix: "repos/byobs-keep",
		StorageURI:    "file:///should-never-be-touched",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo byobskeep: %v", err)
	}
	byobsSub, err := store.SubStore(env.blobStore, byobsRepo.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore byobskeep: %v", err)
	}
	if _, err := byobsSub.PutIfAbsent(ctx, "packs/customer.pack", strings.NewReader("customer-data")); err != nil {
		t.Fatalf("seed byobs object: %v", err)
	}
	status, body := lcJSONRequest(t, env.client, http.MethodDelete, env.ts.URL+"/api/v1/repos/owner/byobskeep", adminTok, nil)
	if status != http.StatusOK {
		t.Fatalf("DELETE byobs = %d: %s", status, body)
	}
	if _, err := env.pg.GetRepoByID(ctx, byobsRepo.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("byobs repo after delete = %v, want ErrNotFound", err)
	}
	infos, err := byobsSub.List(ctx, "")
	if err != nil || len(infos) != 1 || infos[0].Key != "packs/customer.pack" {
		t.Fatalf("BYOBS objects after delete = (%+v, %v), want customer object untouched", infos, err)
	}

	// BYOBS repo deleted via the web UI: also never touches its objects.
	byobsWeb, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:       admin.ID,
		Name:          "byobsweb",
		Visibility:    "private",
		StorageMode:   "byobs",
		StoragePrefix: "repos/byobs-web",
		StorageURI:    "file:///should-never-be-touched",
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateRepo byobsweb: %v", err)
	}
	byobsWebSub, err := store.SubStore(env.blobStore, byobsWeb.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore byobsweb: %v", err)
	}
	if _, err := byobsWebSub.PutIfAbsent(ctx, "packs/customer-web.pack", strings.NewReader("customer-web-data")); err != nil {
		t.Fatalf("seed byobs-web object: %v", err)
	}
	resp, _ = env.postForm(t, "/owner/byobsweb/settings/delete", adminCookie, url.Values{"confirm": {"owner/byobsweb"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("web delete byobs status = %d, want 303", resp.StatusCode)
	}
	if _, err := env.pg.GetRepoByID(ctx, byobsWeb.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("byobsweb repo after delete = %v, want ErrNotFound", err)
	}
	if infos, err := byobsWebSub.List(ctx, ""); err != nil || len(infos) != 1 || infos[0].Key != "packs/customer-web.pack" {
		t.Fatalf("BYOBS web objects after delete = (%+v, %v), want customer object untouched", infos, err)
	}
}
