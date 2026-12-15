package hub_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/store"
	"golang.org/x/crypto/ssh"
)

func genTestSSHKeyPair(t *testing.T) (pubLine, privPath string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	pubLine = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	pemBlock, err := ssh.MarshalPrivateKey(priv, "furl-test")
	if err != nil {
		t.Fatalf("ssh.MarshalPrivateKey: %v", err)
	}
	privPath = filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatalf("write private key: %v", err)
	}
	return pubLine, privPath
}

func issueTestHubToken(t *testing.T, pg *db.Store, userID, name string) string {
	t.Helper()
	plain, prefix, hash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(context.Background(), db.APIToken{
		UserID:      userID,
		Name:        name,
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	return plain
}

func issueTestHubSession(t *testing.T, pg *db.Store, userID string) *http.Cookie {
	t.Helper()
	plain, hash := hub.NewSessionToken()
	if err := pg.CreateSession(context.Background(), hash, userID, "test", time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return &http.Cookie{Name: "furl_hub_session", Value: plain}
}

func doTestJSONRequest(t *testing.T, client *http.Client, method, endpoint, token string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, endpoint, rd)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, data
}

func doTestFormPost(t *testing.T, client *http.Client, endpoint string, cookie *http.Cookie, values url.Values) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", endpoint, err)
	}
	return resp
}

func doTestGetWithToken(t *testing.T, client *http.Client, endpoint, token string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp, string(data)
}

func putTestBranchRef(t *testing.T, client *http.Client, baseURL, owner, repoName, branch, snap, token string) (int, string) {
	t.Helper()
	endpoint := baseURL + "/api/v1/repos/" + owner + "/" + repoName + "/refs/branches/" + branch
	req, err := http.NewRequest(http.MethodPut, endpoint, strings.NewReader(`{"snapshot":"`+snap+`"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-None-Match", "*")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, string(data)
}

func TestUserSSHKeysWebAndAPILifecycle(t *testing.T) {
	_, pg, ts := newTestHub(t)
	ctx := context.Background()
	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "taylor",
		Email:         "taylor@example.com",
		DisplayName:   "Taylor",
		EmailVerified: true,
		IsAdmin:       true,
	})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	other, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "alice",
		Email:         "alice@example.com",
		DisplayName:   "Alice",
		EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("CreateUser other: %v", err)
	}
	tok := issueTestHubToken(t, pg, owner.ID, "cli")
	otherTok := issueTestHubToken(t, pg, other.ID, "cli")
	cookie := issueTestHubSession(t, pg, owner.ID)
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/user/keys", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list keys = %d, want 401", status)
	}
	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/user/keys", tok, map[string]string{
		"title": "bad", "public_key": "not-an-ssh-key",
	}); status != http.StatusBadRequest {
		t.Fatalf("malformed SSH key POST = %d, want 400", status)
	}

	pubA, _ := genTestSSHKeyPair(t)
	// Attach a comment to verify canonicalization strips it.
	status, body := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/user/keys", tok, map[string]string{
		"title": "laptop", "public_key": pubA + " laptop-comment",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST valid SSH key = %d (%s), want 201", status, body)
	}
	var keyA db.UserSSHKey
	if err := json.Unmarshal(body, &keyA); err != nil {
		t.Fatalf("decode key: %v (%s)", err, body)
	}
	if keyA.ID == "" || keyA.Title != "laptop" || keyA.PublicKey != pubA || !strings.HasPrefix(keyA.Fingerprint, "SHA256:") {
		t.Fatalf("unexpected created key: %+v", keyA)
	}

	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/user/keys", tok, map[string]string{
		"title": "dupe", "public_key": pubA,
	}); status != http.StatusConflict {
		t.Fatalf("duplicate key POST = %d, want 409", status)
	}

	listResp, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/user/keys", nil)
	if err != nil {
		t.Fatal(err)
	}
	listResp.Header.Set("Authorization", "Bearer "+tok)
	resp, err := ts.Client().Do(listResp)
	if err != nil {
		t.Fatal(err)
	}
	listBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /api/v1/user/keys status=%d cache=%q body=%s", resp.StatusCode, resp.Header.Get("Cache-Control"), listBody)
	}
	var listOut struct {
		Keys []db.UserSSHKey `json:"keys"`
	}
	if err := json.Unmarshal(listBody, &listOut); err != nil || len(listOut.Keys) != 1 || listOut.Keys[0].ID != keyA.ID {
		t.Fatalf("GET /api/v1/user/keys = %+v err=%v", listOut, err)
	}

	// Tokens page has the sub-nav switch to SSH signing keys.
	tokensResp, tokensBody := doTestGetWithToken(t, noRedir, ts.URL+"/settings/tokens", tok)
	if tokensResp.StatusCode != http.StatusOK || !strings.Contains(tokensBody, `href="/settings/keys"`) {
		t.Fatalf("tokens page missing keys sub-nav: status=%d", tokensResp.StatusCode)
	}

	// Web account keys page renders list + add form + instructions.
	keysReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/settings/keys", nil)
	keysReq.AddCookie(cookie)
	keysPage, err := noRedir.Do(keysReq)
	if err != nil {
		t.Fatal(err)
	}
	keysPageBody, _ := io.ReadAll(keysPage.Body)
	_ = keysPage.Body.Close()
	if keysPage.StatusCode != http.StatusOK || keysPage.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /settings/keys status=%d cache=%q", keysPage.StatusCode, keysPage.Header.Get("Cache-Control"))
	}
	escapedFingerprint := strings.ReplaceAll(keyA.Fingerprint, "+", "&#43;")
	for _, want := range []string{"SSH Signing Keys", "API Tokens", `href="/settings/tokens"`, "laptop", escapedFingerprint, "cat ~/.ssh/id_ed25519.pub", "Delete"} {
		if !strings.Contains(string(keysPageBody), want) {
			t.Fatalf("/settings/keys missing %q", want)
		}
	}

	// Web create rejects malformed keys with 400 and an error banner.
	badForm := doTestFormPost(t, noRedir, ts.URL+"/settings/keys", cookie, url.Values{
		"title": {"bad"}, "public_key": {"definitely-not-a-key"},
	})
	_, _ = io.Copy(io.Discard, badForm.Body)
	_ = badForm.Body.Close()
	if badForm.StatusCode != http.StatusBadRequest {
		t.Fatalf("web malformed key POST = %d, want 400", badForm.StatusCode)
	}

	pubB, _ := genTestSSHKeyPair(t)
	okForm := doTestFormPost(t, noRedir, ts.URL+"/settings/keys", cookie, url.Values{
		"title": {"desktop"}, "public_key": {pubB},
	})
	_, _ = io.Copy(io.Discard, okForm.Body)
	_ = okForm.Body.Close()
	if okForm.StatusCode != http.StatusSeeOther || !strings.HasPrefix(okForm.Header.Get("Location"), "/settings/keys") {
		t.Fatalf("web valid key POST status=%d location=%q", okForm.StatusCode, okForm.Header.Get("Location"))
	}
	allKeys, err := pg.ListUserSSHKeys(ctx, owner.ID)
	if err != nil || len(allKeys) != 2 {
		t.Fatalf("ListUserSSHKeys = %+v err=%v, want 2", allKeys, err)
	}
	var desktopID string
	for _, k := range allKeys {
		if k.Title == "desktop" {
			desktopID = k.ID
		}
	}
	if desktopID == "" {
		t.Fatalf("desktop key not stored: %+v", allKeys)
	}
	delForm := doTestFormPost(t, noRedir, ts.URL+"/settings/keys/"+desktopID+"/delete", cookie, nil)
	_, _ = io.Copy(io.Discard, delForm.Body)
	_ = delForm.Body.Close()
	if delForm.StatusCode != http.StatusSeeOther {
		t.Fatalf("web delete key status=%d, want 303", delForm.StatusCode)
	}
	remaining, _ := pg.ListUserSSHKeys(ctx, owner.ID)
	if len(remaining) != 1 || remaining[0].ID != keyA.ID {
		t.Fatalf("remaining keys after web delete = %+v", remaining)
	}

	// Another user cannot delete owner's key.
	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/user/keys/"+keyA.ID, otherTok, nil); status != http.StatusNotFound {
		t.Fatalf("cross-user key delete = %d, want 404", status)
	}
	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/user/keys/"+keyA.ID, tok, nil); status != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/user/keys status=%d, want 204", status)
	}
	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/user/keys/"+keyA.ID, tok, nil); status != http.StatusNotFound {
		t.Fatalf("second DELETE key = %d, want 404", status)
	}
	afterDelete, _ := pg.ListUserSSHKeys(ctx, owner.ID)
	if len(afterDelete) != 0 {
		t.Fatalf("expected no keys after delete, got %+v", afterDelete)
	}
}

func TestRequireSignedTrustedSSHKeysAndSigBadges(t *testing.T) {
	_, pg, ts := newTestHub(t)
	ctx := context.Background()
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("FURL_SIGNING_KEY", "")
	t.Setenv("FURL_COMMIT_SIGN", "false")

	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "taylor",
		Email:         "taylor@example.com",
		DisplayName:   "Taylor",
		EmailVerified: true,
		IsAdmin:       true,
	})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	alice, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "alice",
		Email:         "alice@example.com",
		DisplayName:   "Alice",
		EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "bob",
		Email:         "bob@example.com",
		DisplayName:   "Bob",
		EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	carol, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "carol",
		Email:         "carol@example.com",
		DisplayName:   "Carol",
		EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("CreateUser carol: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID:     owner.ID,
		Name:        "secure",
		Visibility:  "public",
		StorageMode: "managed",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if err := pg.UpsertCollaborator(ctx, rp.ID, alice.ID, "write"); err != nil {
		t.Fatal(err)
	}
	if err := pg.UpsertCollaborator(ctx, rp.ID, bob.ID, "write"); err != nil {
		t.Fatal(err)
	}
	if err := pg.UpsertCollaborator(ctx, rp.ID, carol.ID, "read"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertBranchRule(ctx, db.BranchRule{
		RepoID:        rp.ID,
		Pattern:       "release/*",
		RequireSigned: true,
	}); err != nil {
		t.Fatalf("UpsertBranchRule: %v", err)
	}

	ownerTok := issueTestHubToken(t, pg, owner.ID, "owner")
	aliceTok := issueTestHubToken(t, pg, alice.ID, "alice")
	bobTok := issueTestHubToken(t, pg, bob.ID, "bob")
	carolTok := issueTestHubToken(t, pg, carol.ID, "carol")

	alicePub, alicePriv := genTestSSHKeyPair(t)
	bobPub, bobPriv := genTestSSHKeyPair(t)
	carolPub, _ := genTestSSHKeyPair(t)
	attackerPub, attackerPriv := genTestSSHKeyPair(t)

	for _, k := range []struct {
		tok, title, pub string
	}{
		{aliceTok, "alice", alicePub},
		{bobTok, "bob", bobPub},
		{carolTok, "carol", carolPub},
	} {
		if status, body := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/user/keys", k.tok, map[string]string{
			"title": k.title, "public_key": k.pub,
		}); status != http.StatusCreated {
			t.Fatalf("register %s key = %d (%s)", k.title, status, body)
		}
	}

	allowedRows, err := pg.ListAllowedSigningKeysForRepo(ctx, rp.ID)
	if err != nil {
		t.Fatalf("ListAllowedSigningKeysForRepo: %v", err)
	}
	allowedPubs := map[string]bool{}
	for _, row := range allowedRows {
		allowedPubs[row.PublicKey] = true
	}
	if !allowedPubs[alicePub] || !allowedPubs[bobPub] {
		t.Fatalf("write collaborators missing from allowed keys: %+v", allowedRows)
	}
	if allowedPubs[carolPub] {
		t.Fatalf("read collaborator key must not be trusted: %+v", allowedRows)
	}

	srcDir := filepath.Join(t.TempDir(), "secure-src")
	t.Setenv("FURL_AUTHOR_NAME", "Taylor")
	t.Setenv("FURL_AUTHOR_EMAIL", "taylor@example.com")
	t.Setenv("FURL_HUB_TOKEN", ownerTok)
	r, err := repo.Init(srcDir, ts.URL+"/taylor/secure", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()

	commitAndPush := func(name, content string, sign bool, authorName, authorEmail, signingKey, pushTok string) string {
		t.Helper()
		t.Setenv("FURL_AUTHOR_NAME", authorName)
		t.Setenv("FURL_AUTHOR_EMAIL", authorEmail)
		t.Setenv("FURL_SIGNING_KEY", signingKey)
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		var signPtr *bool
		if sign {
			v := true
			signPtr = &v
		}
		snap, err := r.CommitWithOptions(ctx, repo.CommitOptions{Message: "commit " + name, Sign: signPtr})
		if err != nil {
			t.Fatalf("CommitWithOptions(%s): %v", name, err)
		}
		t.Setenv("FURL_HUB_TOKEN", pushTok)
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push(%s): %v", name, err)
		}
		return snap
	}

	// 1. Unsigned commit is rejected on release/*.
	snapUnsigned := commitAndPush("unsigned.txt", "unsigned", false, "Taylor", "taylor@example.com", "", ownerTok)
	status, body := putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "secure", "release/v1", snapUnsigned, ownerTok)
	if status != http.StatusForbidden || !strings.Contains(body, "requires signed commits") {
		t.Fatalf("unsigned protected push = %d (%s), want 403 requires signed commits", status, body)
	}

	// 2. Self-signed with an UNREGISTERED attacker key matching the author email is rejected.
	snapAttacker := commitAndPush("attacker.txt", "attacker", true, "Alice", "alice@example.com", attackerPriv, ownerTok)
	status, body = putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "secure", "release/v1", snapAttacker, ownerTok)
	if status != http.StatusForbidden || !strings.Contains(body, "not trusted") || !strings.Contains(body, "/settings/keys") {
		t.Fatalf("unregistered attacker key push = %d (%s), want 403 not trusted", status, body)
	}

	// 3. Signed with collaborator's registered key is accepted.
	snapGood := commitAndPush("good.txt", "good", true, "Alice", "alice@example.com", alicePriv, aliceTok)
	status, body = putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "secure", "release/v1", snapGood, ownerTok)
	if status != http.StatusOK {
		t.Fatalf("trusted collaborator signed push = %d (%s), want 200", status, body)
	}

	_, commitsBody := doTestGetWithToken(t, ts.Client(), ts.URL+"/taylor/secure/commits/release%2Fv1", ownerTok)
	if !strings.Contains(commitsBody, "Verified signed commit") {
		t.Fatalf("commit list missing verified sig badge for trusted signature: %s", commitsBody)
	}

	// Untrusted valid signature must not show a green verified badge.
	if status, body := putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "secure", "untrusted-tip", snapAttacker, ownerTok); status != http.StatusOK {
		t.Fatalf("PUT untrusted-tip ref = %d (%s)", status, body)
	}
	_, untrustedBody := doTestGetWithToken(t, ts.Client(), ts.URL+"/taylor/secure/commits/untrusted-tip", ownerTok)
	if strings.Contains(untrustedBody, "Verified signed commit") || !strings.Contains(untrustedBody, "Signature valid but signer key is not registered") {
		t.Fatalf("untrusted commit badge wrong: %s", untrustedBody)
	}

	// 4. Corrupt/invalid signature must never display a green sig badge.
	hubStore, err := store.NewHub(ts.URL+"/taylor/secure", ownerTok, ts.Client())
	if err != nil {
		t.Fatalf("store.NewHub: %v", err)
	}
	goodSnap, err := manifest.ReadSnapshot(ctx, hubStore, snapGood)
	if err != nil {
		t.Fatalf("ReadSnapshot(snapGood): %v", err)
	}
	tampered := *goodSnap
	tampered.Message = goodSnap.Message + " tampered after signing"
	badSnap, err := manifest.WriteSnapshot(ctx, hubStore, tampered)
	if err != nil {
		t.Fatalf("WriteSnapshot(tampered): %v", err)
	}
	if status, body := putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "secure", "badsig-tip", badSnap, ownerTok); status != http.StatusOK {
		t.Fatalf("PUT badsig-tip ref = %d (%s)", status, body)
	}
	_, badSigBody := doTestGetWithToken(t, ts.Client(), ts.URL+"/taylor/secure/commits/badsig-tip", ownerTok)
	if strings.Contains(badSigBody, "Verified signed commit") || strings.Contains(badSigBody, ">sig</span>") {
		t.Fatalf("corrupt signature rendered a green sig badge")
	}

	// 5. Suspended collaborator's key is excluded from allowed signers and rejected.
	snapBob := commitAndPush("bob.txt", "bob", true, "Bob", "bob@example.com", bobPriv, ownerTok)
	if err := pg.SetUserSuspended(ctx, bob.ID, true); err != nil {
		t.Fatalf("SetUserSuspended: %v", err)
	}
	allowedRows, err = pg.ListAllowedSigningKeysForRepo(ctx, rp.ID)
	if err != nil {
		t.Fatalf("ListAllowedSigningKeysForRepo after suspend: %v", err)
	}
	for _, row := range allowedRows {
		if row.PublicKey == bobPub {
			t.Fatalf("suspended bob's key still returned by ListAllowedSigningKeysForRepo")
		}
	}
	status, body = putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "secure", "release/v2", snapBob, ownerTok)
	if status != http.StatusForbidden || !strings.Contains(body, "not trusted") {
		t.Fatalf("suspended signer push = %d (%s), want 403 not trusted", status, body)
	}

	// 6. RequireSigned PR merge rejects an untrusted signing key and succeeds
	// once the collaborator's key is registered.
	if status, body := putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "secure", "pr-head", snapAttacker, ownerTok); status != http.StatusOK {
		t.Fatalf("PUT pr-head ref = %d (%s)", status, body)
	}
	status, prBody := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/secure/pulls", ownerTok, map[string]string{
		"title":       "Untrusted signature PR",
		"head_branch": "pr-head",
		"base_branch": "release/v1",
	})
	if status != http.StatusCreated {
		t.Fatalf("POST /pulls = %d (%s)", status, prBody)
	}
	var createdPR struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(prBody, &createdPR); err != nil {
		t.Fatalf("decode PR response: %v", err)
	}
	ownerSess := issueTestHubSession(t, pg, owner.ID)
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	mergePath := fmt.Sprintf("/taylor/secure/pull/%d/merge", createdPR.Number)
	doMerge := func() *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+mergePath, strings.NewReader(""))
		if err != nil {
			t.Fatalf("NewRequest merge: %v", err)
		}
		req.AddCookie(ownerSess)
		resp, err := noRedir.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", mergePath, err)
		}
		return resp
	}
	resp := doMerge()
	_ = resp.Body.Close()
	loc, _ := url.QueryUnescape(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "not trusted") {
		t.Fatalf("merge with untrusted signing key = %d location %q, want 303 not trusted", resp.StatusCode, loc)
	}
	if status, body := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/user/keys", aliceTok, map[string]string{
		"title": "signer", "public_key": attackerPub,
	}); status != http.StatusCreated {
		t.Fatalf("register signer key = %d (%s)", status, body)
	}
	resp = doMerge()
	_ = resp.Body.Close()
	loc, _ = url.QueryUnescape(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "msg=Merged") {
		t.Fatalf("merge with registered signing key = %d location %q, want 303 merged", resp.StatusCode, loc)
	}
	mergedPR, err := pg.GetPullRequestByNumber(ctx, rp.ID, createdPR.Number)
	if err != nil {
		t.Fatalf("GetPullRequestByNumber: %v", err)
	}
	if mergedPR.State != "merged" {
		t.Fatalf("PR state after trusted merge = %q, want merged", mergedPR.State)
	}
}

func TestAPIListReposAndPullCloseReopen(t *testing.T) {
	_, pg, ts := newTestHub(t)
	ctx := context.Background()
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("FURL_SIGNING_KEY", "")
	t.Setenv("FURL_COMMIT_SIGN", "false")
	t.Setenv("FURL_AUTHOR_NAME", "Taylor")
	t.Setenv("FURL_AUTHOR_EMAIL", "taylor@example.com")

	owner, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "taylor",
		Email:         "taylor@example.com",
		DisplayName:   "Taylor",
		EmailVerified: true,
		IsAdmin:       true,
	})
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	bob, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "bob",
		Email:         "bob@example.com",
		DisplayName:   "Bob",
		EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	tok := issueTestHubToken(t, pg, owner.ID, "cli")

	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/repos", "", nil); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v1/repos = %d, want 401", status)
	}

	if _, err := pg.CreateRepo(ctx, db.Repo{OwnerID: owner.ID, Name: "alpha", Visibility: "public", StorageMode: "managed"}); err != nil {
		t.Fatalf("CreateRepo alpha: %v", err)
	}
	gamma, err := pg.CreateRepo(ctx, db.Repo{OwnerID: bob.ID, Name: "gamma", Visibility: "public", StorageMode: "managed"})
	if err != nil {
		t.Fatalf("CreateRepo gamma: %v", err)
	}
	if err := pg.UpsertCollaborator(ctx, gamma.ID, owner.ID, "read"); err != nil {
		t.Fatal(err)
	}
	status, body := doTestJSONRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/repos", tok, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/repos = %d (%s), want 200", status, body)
	}
	var reposOut struct {
		Repos []struct {
			ID         string `json:"id"`
			Owner      string `json:"owner"`
			Name       string `json:"name"`
			Visibility string `json:"visibility"`
			RemoteURI  string `json:"remote_uri"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(body, &reposOut); err != nil {
		t.Fatalf("decode repos: %v (%s)", err, body)
	}
	seen := map[string]bool{}
	for _, rp := range reposOut.Repos {
		seen[rp.Owner+"/"+rp.Name] = true
	}
	if !seen["taylor/alpha"] || !seen["bob/gamma"] {
		t.Fatalf("GET /api/v1/repos = %+v, want owned alpha and collaborator gamma", reposOut.Repos)
	}

	// Push a commit to taylor/alpha so we can open a pull request.
	t.Setenv("FURL_HUB_TOKEN", tok)
	srcDir := filepath.Join(t.TempDir(), "alpha-src")
	r, err := repo.Init(srcDir, ts.URL+"/taylor/alpha", "", false)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := r.Commit(ctx, "add a", nil, false)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if status, body := putTestBranchRef(t, ts.Client(), ts.URL, "taylor", "alpha", "feature", snap, tok); status != http.StatusOK {
		t.Fatalf("PUT feature ref = %d (%s)", status, body)
	}

	status, body = doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/alpha/pulls", tok, map[string]string{
		"title": "test pr", "head_branch": "feature", "base_branch": "main",
	})
	if status != http.StatusCreated {
		t.Fatalf("create PR = %d (%s), want 201", status, body)
	}
	var prOut struct {
		Number int    `json:"number"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal(body, &prOut); err != nil || prOut.Number != 1 {
		t.Fatalf("decode create PR = %+v err=%v", prOut, err)
	}

	status, body = doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/alpha/pulls/1/close", tok, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"state":"closed"`) {
		t.Fatalf("POST close PR = %d (%s), want 200 closed", status, body)
	}
	status, body = doTestJSONRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/repos/taylor/alpha/pulls/1", tok, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"state":"closed"`) {
		t.Fatalf("GET closed PR = %d (%s)", status, body)
	}
	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/alpha/pulls/1/close", tok, nil); status != http.StatusConflict {
		t.Fatalf("close closed PR = %d, want 409", status)
	}

	status, body = doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/alpha/pulls/1/reopen", tok, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"state":"open"`) {
		t.Fatalf("POST reopen PR = %d (%s), want 200 open", status, body)
	}
	status, body = doTestJSONRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/repos/taylor/alpha/pulls/1", tok, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"state":"open"`) {
		t.Fatalf("GET reopened PR = %d (%s)", status, body)
	}
	if status, _ := doTestJSONRequest(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/repos/taylor/alpha/pulls/1/reopen", tok, nil); status != http.StatusConflict {
		t.Fatalf("reopen open PR = %d, want 409", status)
	}
}
