package hub_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

func (e *inviteTestEnv) postLogin(t *testing.T, username, password string) (*http.Response, string) {
	t.Helper()
	return e.postForm(t, "/login", nil, url.Values{
		"username": {username},
		"password": {password},
	})
}

func (e *inviteTestEnv) issueSessionCookie(t *testing.T, username, password string) *http.Cookie {
	t.Helper()
	resp, body := e.postLogin(t, username, password)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login %s status = %d, want 303 (body=%s)", username, resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "furl_hub_session" && c.Value != "" {
			return c
		}
	}
	t.Fatalf("login %s did not issue a session cookie", username)
	return nil
}

func (e *inviteTestEnv) whoamiWithCookie(t *testing.T, cookie *http.Cookie) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.ts.URL+"/api/v1/whoami", nil)
	if err != nil {
		t.Fatalf("new whoami request: %v", err)
	}
	req.AddCookie(cookie)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/whoami: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (e *inviteTestEnv) whoamiWithToken(t *testing.T, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.ts.URL+"/api/v1/whoami", nil)
	if err != nil {
		t.Fatalf("new whoami request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/whoami (bearer): %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestAdminUserFreezeInvalidatesAccessAndUnfreezeRestores(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	_, adminCookie := env.createAdminAndSession(t)

	pwHash, err := hub.HashPassword("bobpass123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	bob, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "bob",
		Email:         "bob@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	tokenPlain, tokenPrefix, tokenHash := hub.NewAPIToken()
	if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      bob.ID,
		Name:        "cli",
		TokenPrefix: tokenPrefix,
		TokenHash:   tokenHash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}

	bobCookie := env.issueSessionCookie(t, "bob", "bobpass123")
	if got := env.whoamiWithCookie(t, bobCookie); got != http.StatusOK {
		t.Fatalf("whoami before freeze = %d, want 200", got)
	}
	if got := env.whoamiWithToken(t, tokenPlain); got != http.StatusOK {
		t.Fatalf("bearer whoami before freeze = %d, want 200", got)
	}

	// Mint a magic link before freezing so we can assert consumption is blocked.
	resp, _ := env.postForm(t, "/auth/magic/request", nil, url.Values{"email": {"bob@example.com"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("magic request before freeze = %d, want 200", resp.StatusCode)
	}
	mailsBeforeFreeze := env.mailer.count()
	if mailsBeforeFreeze == 0 || env.mailer.last().To != "bob@example.com" {
		t.Fatalf("expected magic link email for bob before freeze (count=%d)", mailsBeforeFreeze)
	}
	magicToken := extractTokenFromEmail(t, env.mailer.last().Text)

	// Admin freezes bob.
	resp, body := env.postForm(t, "/admin/users/"+bob.ID+"/suspend", adminCookie, url.Values{"suspend": {"true"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("freeze status = %d, want 303 (body=%s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Froze+%40bob") {
		t.Fatalf("freeze Location = %q, want Froze @bob", loc)
	}
	bobAfter, err := env.pg.GetUserByID(ctx, bob.ID)
	if err != nil || bobAfter.SuspendedAt == nil {
		t.Fatalf("bob after freeze = %+v, err=%v (SuspendedAt must be set)", bobAfter, err)
	}

	// Active session cookie is immediately invalidated (and sessions were deleted).
	if got := env.whoamiWithCookie(t, bobCookie); got != http.StatusUnauthorized {
		t.Fatalf("whoami with frozen session cookie = %d, want 401", got)
	}
	if _, err := env.pg.GetUserBySessionHash(ctx, hub.HashToken(bobCookie.Value)); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("GetUserBySessionHash after freeze = %v, want ErrNotFound", err)
	}

	// API token is rejected while frozen.
	if got := env.whoamiWithToken(t, tokenPlain); got != http.StatusUnauthorized && got != http.StatusForbidden {
		t.Fatalf("bearer whoami while frozen = %d, want 401 or 403", got)
	}

	// Password login with the correct password is rejected with the frozen message.
	resp, body = env.postLogin(t, "bob", "bobpass123")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("frozen password login status = %d, want 403", resp.StatusCode)
	}
	if !strings.Contains(body, "This account has been frozen by an administrator.") {
		t.Fatalf("frozen login response missing frozen message:\n%s", body)
	}
	// Wrong password still returns the generic auth error (no frozen enumeration).
	resp, body = env.postLogin(t, "bob", "wrong-password")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("frozen wrong-password login status = %d, want 401", resp.StatusCode)
	}
	if strings.Contains(strings.ToLower(body), "frozen") {
		t.Fatalf("wrong-password login leaked frozen state:\n%s", body)
	}

	// API password login also rejects frozen accounts only after verifying password.
	apiLogin := func(password string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/auth/login",
			strings.NewReader(`{"username":"bob","password":"`+password+`"}`))
		if err != nil {
			t.Fatalf("new api login: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		r, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("POST /api/v1/auth/login: %v", err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		return r.StatusCode, string(b)
	}
	if status, b := apiLogin("bobpass123"); status != http.StatusForbidden || !strings.Contains(b, "frozen") {
		t.Fatalf("frozen API login = (%d, %s), want 403 frozen", status, b)
	}
	if status, b := apiLogin("wrong-password"); status != http.StatusUnauthorized || strings.Contains(strings.ToLower(b), "frozen") {
		t.Fatalf("frozen API wrong-password login = (%d, %s), want 401 generic", status, b)
	}

	// Pre-existing magic link cannot be consumed while frozen, and no new link is sent.
	resp, body = env.postForm(t, "/auth/magic", nil, url.Values{"token": {magicToken}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("frozen magic consume status = %d, want 403", resp.StatusCode)
	}
	if !strings.Contains(body, "This account has been frozen by an administrator.") {
		t.Fatalf("frozen magic consume missing frozen message:\n%s", body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "furl_hub_session" && c.Value != "" {
			t.Fatalf("frozen magic consume must not issue a session cookie")
		}
	}
	beforeRequest := env.mailer.count()
	resp, _ = env.postForm(t, "/auth/magic/request", nil, url.Values{"email": {"bob@example.com"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("magic request while frozen = %d, want 200", resp.StatusCode)
	}
	if env.mailer.count() != beforeRequest {
		t.Fatalf("magic request while frozen sent %d emails, want 0", env.mailer.count()-beforeRequest)
	}

	// Admin page shows the frozen pill and Unfreeze control.
	_, page := env.getWithCookie(t, "/admin/invites", adminCookie)
	for _, want := range []string{
		`pill-coral">frozen`,
		`/admin/users/` + bob.ID + `/suspend`,
		`>Unfreeze<`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin page while frozen missing %q", want)
		}
	}

	// Unfreeze restores login and API token access.
	resp, _ = env.postForm(t, "/admin/users/"+bob.ID+"/suspend", adminCookie, url.Values{"suspend": {"false"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unfreeze status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Unfroze+%40bob") {
		t.Fatalf("unfreeze Location = %q, want Unfroze @bob", loc)
	}
	bobAfter, err = env.pg.GetUserByID(ctx, bob.ID)
	if err != nil || bobAfter.SuspendedAt != nil {
		t.Fatalf("bob after unfreeze = %+v, err=%v (SuspendedAt must be nil)", bobAfter, err)
	}
	newCookie := env.issueSessionCookie(t, "bob", "bobpass123")
	if got := env.whoamiWithCookie(t, newCookie); got != http.StatusOK {
		t.Fatalf("whoami after unfreeze = %d, want 200", got)
	}
	if got := env.whoamiWithToken(t, tokenPlain); got != http.StatusOK {
		t.Fatalf("bearer whoami after unfreeze = %d, want 200", got)
	}
	if status, b := apiLogin("bobpass123"); status != http.StatusOK {
		t.Fatalf("API login after unfreeze = (%d, %s), want 200", status, b)
	}
}

func TestAdminCannotFreezeOrDeleteSelfOrBypassAdmin(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	admin, adminCookie := env.createAdminAndSession(t)

	resp, _ := env.postForm(t, "/admin/users/"+admin.ID+"/suspend", adminCookie, url.Values{"suspend": {"true"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("self freeze status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=Cannot+freeze+your+own+account") {
		t.Fatalf("self freeze Location = %q, want Cannot freeze your own account", loc)
	}
	adminAfter, err := env.pg.GetUserByID(ctx, admin.ID)
	if err != nil || adminAfter.SuspendedAt != nil {
		t.Fatalf("admin was frozen by own request: %+v err=%v", adminAfter, err)
	}

	resp, _ = env.postForm(t, "/admin/users/"+admin.ID+"/delete", adminCookie, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("self delete status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "err=Cannot+delete+your+own+account") {
		t.Fatalf("self delete Location = %q, want Cannot delete your own account", loc)
	}
	if _, err := env.pg.GetUserByID(ctx, admin.ID); err != nil {
		t.Fatalf("admin disappeared after self delete attempt: %v", err)
	}

	// A non-admin cannot freeze or delete another user.
	pwHash, _ := hub.HashPassword("carolpass123")
	carol, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "carol",
		Email:         "carol@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser carol: %v", err)
	}
	carolCookie := env.issueSessionCookie(t, "carol", "carolpass123")
	resp, _ = env.postForm(t, "/admin/users/"+admin.ID+"/suspend", carolCookie, url.Values{"suspend": {"true"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin freeze status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.postForm(t, "/admin/users/"+admin.ID+"/delete", carolCookie, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin delete status = %d, want 403", resp.StatusCode)
	}
	_ = carol
	if _, err := env.pg.GetUserByID(ctx, admin.ID); err != nil {
		t.Fatalf("admin missing after non-admin delete attempt: %v", err)
	}
}

func TestAdminDeleteUserCascadesDataAndBlobs(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	admin, adminCookie := env.createAdminAndSession(t)

	pwHash, _ := hub.HashPassword("victimpass123")
	victim, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "victim",
		Email:         "victim@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser victim: %v", err)
	}
	victimCookie := env.issueSessionCookie(t, "victim", "victimpass123")
	tokenPlain, tokenPrefix, tokenHash := hub.NewAPIToken()
	if _, err := env.pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      victim.ID,
		Name:        "cli",
		TokenPrefix: tokenPrefix,
		TokenHash:   tokenHash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken victim: %v", err)
	}

	victimRepo, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:     victim.ID,
		Name:        "victim-repo",
		Visibility:  "private",
		StorageMode: "managed",
	})
	if err != nil {
		t.Fatalf("CreateRepo victim: %v", err)
	}
	otherRepo, err := env.pg.CreateRepo(ctx, db.Repo{
		OwnerID:     admin.ID,
		Name:        "shared-repo",
		Visibility:  "private",
		StorageMode: "managed",
	})
	if err != nil {
		t.Fatalf("CreateRepo other: %v", err)
	}

	// Seed managed blob objects under the victim's repo prefix and the admin's repo.
	victimSub, err := store.SubStore(env.blobStore, victimRepo.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore victim: %v", err)
	}
	if _, err := victimSub.PutIfAbsent(ctx, "packs/a.pack", strings.NewReader("victim-pack")); err != nil {
		t.Fatalf("PutIfAbsent victim pack: %v", err)
	}
	if _, err := victimSub.PutIfAbsent(ctx, "config.json", strings.NewReader(`{}`)); err != nil {
		t.Fatalf("PutIfAbsent victim config: %v", err)
	}
	otherSub, err := store.SubStore(env.blobStore, otherRepo.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore other: %v", err)
	}
	if _, err := otherSub.PutIfAbsent(ctx, "packs/b.pack", strings.NewReader("other-pack")); err != nil {
		t.Fatalf("PutIfAbsent other pack: %v", err)
	}

	// A PR and comment authored by the victim on a repository owned by someone else.
	pr, err := env.pg.CreatePullRequest(ctx, db.PullRequest{
		RepoID:       otherRepo.ID,
		Title:        "Victim authored PR",
		Body:         "body",
		AuthorID:     victim.ID,
		HeadBranch:   "feature",
		BaseBranch:   "main",
		HeadSnapshot: "aaaa",
		BaseSnapshot: "bbbb",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := env.pg.CreatePRComment(ctx, pr.ID, victim.ID, "victim comment"); err != nil {
		t.Fatalf("CreatePRComment: %v", err)
	}

	resp, body := env.postForm(t, "/admin/users/"+victim.ID+"/delete", adminCookie, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete status = %d, want 303 (body=%s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "msg=Deleted+%40victim") {
		t.Fatalf("delete Location = %q, want Deleted @victim", loc)
	}

	// User, sessions, API tokens, and owned repo are gone.
	if _, err := env.pg.GetUserByID(ctx, victim.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("GetUserByID after delete = %v, want ErrNotFound", err)
	}
	if _, err := env.pg.GetRepoByID(ctx, victimRepo.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("GetRepoByID after delete = %v, want ErrNotFound", err)
	}
	if _, err := env.pg.GetUserBySessionHash(ctx, hub.HashToken(victimCookie.Value)); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("GetUserBySessionHash after delete = %v, want ErrNotFound", err)
	}
	if got := env.whoamiWithCookie(t, victimCookie); got != http.StatusUnauthorized {
		t.Fatalf("whoami with deleted session = %d, want 401", got)
	}
	if got := env.whoamiWithToken(t, tokenPlain); got != http.StatusUnauthorized && got != http.StatusForbidden {
		t.Fatalf("whoami with deleted user's token = %d, want 401/403", got)
	}
	if tokens, err := env.pg.ListAPITokens(ctx, victim.ID); err != nil || len(tokens) != 0 {
		t.Fatalf("ListAPITokens after delete = (%d, %v), want 0, nil", len(tokens), err)
	}

	// PRs and comments on other repos survive with author nulled.
	if _, err := env.pg.GetRepoByID(ctx, otherRepo.ID); err != nil {
		t.Fatalf("other repo disappeared: %v", err)
	}
	gotPR, err := env.pg.GetPullRequestByNumber(ctx, otherRepo.ID, pr.Number)
	if err != nil {
		t.Fatalf("PR on other repo disappeared: %v", err)
	}
	if gotPR.AuthorID != "" {
		t.Fatalf("PR AuthorID after user delete = %q, want empty", gotPR.AuthorID)
	}
	if gotPR.AuthorHandle != "deleted" {
		t.Fatalf("PR AuthorHandle after user delete = %q, want deleted", gotPR.AuthorHandle)
	}
	comments, err := env.pg.ListPRComments(ctx, pr.ID)
	if err != nil || len(comments) != 1 {
		t.Fatalf("ListPRComments after user delete = (%d, %v), want 1", len(comments), err)
	}
	if comments[0].AuthorID != "" || comments[0].Body != "victim comment" {
		t.Fatalf("comment after user delete = %+v, want preserved body with nil author", comments[0])
	}

	// Managed blobs under the deleted user's repo prefix are cleaned up;
	// another user's repo blobs are untouched.
	infos, err := victimSub.List(ctx, "")
	if err != nil {
		t.Fatalf("victimSub.List: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("victim repo blobs remaining after delete: %+v", infos)
	}
	otherInfos, err := otherSub.List(ctx, "")
	if err != nil {
		t.Fatalf("otherSub.List: %v", err)
	}
	if len(otherInfos) != 1 {
		t.Fatalf("other repo blobs after delete = %d, want 1", len(otherInfos))
	}
}

func TestAdminInvitesPageLayoutAndBanner(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	_, adminCookie := env.createAdminAndSession(t)

	pwHash, _ := hub.HashPassword("bobpass123")
	bob, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "bob",
		Email:         "bob@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	_ = bob

	// Single emailed invite: Location keeps ?new=&msg=, but UI shows only the
	// clean green toast and hides the dark copy-link .cmd-box banner.
	resp, _ := env.postForm(t, "/admin/invites", adminCookie, url.Values{
		"send_email": {"carol@co.com"},
		"note":       {"hello"},
	})
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "new=inv_") || !strings.Contains(loc, "msg=Invite+emailed+to+carol%40co.com") {
		t.Fatalf("email invite Location = %q, want new + emailed msg", loc)
	}
	_, emailBody := env.getWithCookie(t, loc, adminCookie)
	if !strings.Contains(emailBody, "Invite emailed to carol@co.com") {
		t.Fatalf("emailed invite page missing flash toast")
	}
	if strings.Contains(emailBody, "New invite link ready to share") || strings.Contains(emailBody, `class="cmd-box"`) {
		t.Fatalf("emailed invite page should not render the dark .cmd-box banner")
	}

	// Link-only invite: ?new= without msg shows the dark copyable banner.
	resp, _ = env.postForm(t, "/admin/invites", adminCookie, url.Values{
		"note":     {"share link"},
		"max_uses": {"5"},
	})
	loc = resp.Header.Get("Location")
	if !strings.Contains(loc, "new=inv_") || strings.Contains(loc, "msg=") {
		t.Fatalf("link-only Location = %q, want ?new= without msg", loc)
	}
	_, body := env.getWithCookie(t, loc, adminCookie)
	if !strings.Contains(body, "New invite link ready to share") || !strings.Contains(body, `class="cmd-box"`) {
		t.Fatalf("link-only invite page should render the dark .cmd-box banner")
	}

	// Raw 22-char Code column is gone; link-only invites show "Shareable link".
	if strings.Contains(body, "<th>Code</th>") {
		t.Fatalf("admin page still renders raw Code column header")
	}
	if !strings.Contains(body, `<span class="muted">Shareable link</span>`) {
		t.Fatalf("admin page missing Shareable link label for link-only invite")
	}
	if !strings.Contains(body, "overflow-x:auto") {
		t.Fatalf("admin page tables missing overflow-x:auto wrapper")
	}
	if !strings.Contains(body, "display:inline-flex;gap:6px;justify-content:flex-end;flex-wrap:nowrap;") {
		t.Fatalf("admin page action buttons missing inline-flex nowrap wrapper")
	}

	// Uses, Status, and Role headers are centered and nowrap.
	headerRE := regexp.MustCompile(`<th([^>]*)>([^<]*)</th>`)
	seen := map[string]bool{}
	for _, m := range headerRE.FindAllStringSubmatch(body, -1) {
		name := strings.TrimSpace(m[2])
		if name != "Uses" && name != "Status" && name != "Role" {
			continue
		}
		seen[name] = true
		if !strings.Contains(m[1], "text-align:center") || !strings.Contains(m[1], "white-space:nowrap") {
			t.Fatalf("%s <th> attrs = %q, want centered + nowrap", name, m[1])
		}
	}
	for _, name := range []string{"Uses", "Status", "Role"} {
		if !seen[name] {
			t.Fatalf("admin page missing %s header", name)
		}
	}
	if !strings.Contains(body, `<td class="mono" style="white-space:nowrap;text-align:center;">`) {
		t.Fatalf("Uses <td> missing nowrap + centered style")
	}
	if !strings.Contains(body, `<td style="text-align:center;white-space:nowrap;">`) {
		t.Fatalf("Status/Role <td> missing centered + nowrap style")
	}

	// Freeze and Delete controls are present for other users; Delete uses furlConfirm.
	for _, want := range []string{
		`/admin/users/` + bob.ID + `/suspend`,
		`>Freeze<`,
		`/admin/users/` + bob.ID + `/delete`,
		`furlConfirm({`,
		`Delete user`,
		`danger: true`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin users table missing %q", want)
		}
	}
}

func TestFrozenUserCannotVerifyEmailResetPasswordOrMisdispatchDelete(t *testing.T) {
	env := newInviteTestEnv(t, true)
	ctx := context.Background()
	_, adminCookie := env.createAdminAndSession(t)

	// Create an unverified user and mint both verify_email and reset_password tokens before freezing.
	pwHash, _ := hub.HashPassword("initialpass123")
	u, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "pendinguser",
		Email:         "pending@example.com",
		EmailVerified: false,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser pendinguser: %v", err)
	}
	verifyTok := "verify-tok-frozen-test"
	resetTok := "reset-tok-frozen-test"
	if err := env.pg.CreateEmailToken(ctx, hub.HashToken(verifyTok), u.ID, u.Email, "verify_email", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateEmailToken verify: %v", err)
	}
	if err := env.pg.CreateEmailToken(ctx, hub.HashToken(resetTok), u.ID, u.Email, "reset_password", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateEmailToken reset: %v", err)
	}

	// Freeze the account.
	if err := env.pg.SetUserSuspended(ctx, u.ID, true); err != nil {
		t.Fatalf("SetUserSuspended: %v", err)
	}

	// 1. GET & POST /verify-email must reject with 403, must NOT mark verified, and must NOT mint a session cookie.
	vGetResp, vGetBody := env.getWithCookie(t, "/verify-email?token="+verifyTok, nil)
	if vGetResp.StatusCode != http.StatusForbidden || !strings.Contains(vGetBody, "frozen") {
		t.Fatalf("GET /verify-email frozen = (%d, %q), want 403 frozen", vGetResp.StatusCode, vGetBody)
	}
	vPostResp, vPostBody := env.postForm(t, "/verify-email", nil, url.Values{"token": {verifyTok}})
	if vPostResp.StatusCode != http.StatusForbidden || !strings.Contains(vPostBody, "frozen") {
		t.Fatalf("POST /verify-email frozen = (%d, %q), want 403 frozen", vPostResp.StatusCode, vPostBody)
	}
	for _, c := range vPostResp.Cookies() {
		if c.Name == "furl_hub_session" && c.Value != "" {
			t.Fatalf("POST /verify-email minted a session cookie for a frozen user!")
		}
	}
	gotU, err := env.pg.GetUserByID(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if gotU.IsEmailVerified() {
		t.Fatalf("frozen user's email was marked verified!")
	}

	// 2. Resend verify & forgot password must NOT dispatch emails for frozen accounts.
	beforeMail := env.mailer.count()
	_, _ = env.postForm(t, "/verify-email/resend", nil, url.Values{"email": {u.Email}})
	_, _ = env.postForm(t, "/forgot-password", nil, url.Values{"email": {u.Email}})
	if env.mailer.count() != beforeMail {
		t.Fatalf("mailer dispatched %d emails to frozen user, want 0", env.mailer.count()-beforeMail)
	}

	// 3. GET & POST /reset-password must reject frozen account with 403 and preserve existing password hash.
	rGetResp, rGetBody := env.getWithCookie(t, "/reset-password?token="+resetTok, nil)
	if rGetResp.StatusCode != http.StatusForbidden || !strings.Contains(rGetBody, "frozen") {
		t.Fatalf("GET /reset-password frozen = (%d, %q), want 403 frozen", rGetResp.StatusCode, rGetBody)
	}
	rPostResp, rPostBody := env.postForm(t, "/reset-password", nil, url.Values{"token": {resetTok}, "password": {"newpassword123"}})
	if rPostResp.StatusCode != http.StatusForbidden || !strings.Contains(rPostBody, "frozen") {
		t.Fatalf("POST /reset-password frozen = (%d, %q), want 403 frozen", rPostResp.StatusCode, rPostBody)
	}
	gotU, _ = env.pg.GetUserByID(ctx, u.ID)
	if !hub.VerifyPassword("initialpass123", gotU.PasswordHash) {
		t.Fatalf("frozen user's password was mutated by /reset-password!")
	}

	// 4. Malformed POST /admin/users/delete must NOT misdispatch to handleAdminUserDelete with id="delete".
	malResp, _ := env.postForm(t, "/admin/users/delete", adminCookie, nil)
	if malResp.StatusCode == http.StatusSeeOther && strings.Contains(malResp.Header.Get("Location"), "User+not+found") {
		t.Fatalf("POST /admin/users/delete misdispatched to handleAdminUserDelete (Location=%q)", malResp.Header.Get("Location"))
	}
}
