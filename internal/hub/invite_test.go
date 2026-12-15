package hub_test

import (
	"context"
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
	"github.com/lobsterco/furl/internal/store"
)

type inviteTestEnv struct {
	pg        *db.Store
	srv       *hub.Server
	ts        *httptest.Server
	mailer    *captureMailer
	client    *http.Client
	blobStore store.Store
}

func newInviteTestEnv(t *testing.T, requireVerified bool) *inviteTestEnv {
	t.Helper()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "invite-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	mailer := &captureMailer{}
	srv, err := hub.New(hub.Config{
		DB:                   pg,
		ManagedStore:         blobRoot,
		SecretKey:            []byte("invite-e2e-test-secret-key-32-bytes!"),
		InviteOnly:           true,
		RequireVerifiedEmail: requireVerified,
		Mailer:               mailer,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &inviteTestEnv{pg: pg, srv: srv, ts: ts, mailer: mailer, client: client, blobStore: blobRoot}
}

func (e *inviteTestEnv) createAdminAndSession(t *testing.T) (*db.User, *http.Cookie) {
	t.Helper()
	ctx := context.Background()
	pwHash, err := hub.HashPassword("adminpass123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	admin, err := e.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "owner",
		Email:         "admin@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
		IsAdmin:       true,
	})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	resp, err := e.client.PostForm(e.ts.URL+"/login", url.Values{
		"username": {"owner"},
		"password": {"adminpass123"},
	})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "furl_hub_session" {
			return admin, c
		}
	}
	t.Fatalf("login did not issue a session cookie")
	return nil, nil
}

func (e *inviteTestEnv) postForm(t *testing.T, path string, cookie *http.Cookie, form url.Values) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.ts.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

func (e *inviteTestEnv) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	return e.getWithCookie(t, path, nil)
}

func (e *inviteTestEnv) getWithCookie(t *testing.T, path string, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
	if err != nil {
		t.Fatalf("new GET %s: %v", path, err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

func TestAdminInviteEmailFirstBatchAndValidation(t *testing.T) {
	env := newInviteTestEnv(t, true)
	ctx := context.Background()
	_, cookie := env.createAdminAndSession(t)
	pwHash, _ := hub.HashPassword("existingpass123")
	if _, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "existing",
		Email:         "existing@co.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	}); err != nil {
		t.Fatalf("CreateUser existing: %v", err)
	}

	// Invalid email in a batch rejects the whole request before creating any invite.
	resp, _ := env.postForm(t, "/admin/invites", cookie, url.Values{
		"send_email": {"alice@co.com, not-an-email"},
		"note":       {"hi"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invalid batch status = %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "err=Invalid+recipient+email+address") {
		t.Fatalf("invalid batch Location = %q, want invalid email error", loc)
	}
	if env.mailer.count() != 0 {
		t.Fatalf("invalid batch sent %d emails, want 0", env.mailer.count())
	}
	if invites, _ := env.pg.ListInvites(ctx); len(invites) != 0 {
		t.Fatalf("invalid batch created %d invites, want 0", len(invites))
	}

	// Already-registered email is rejected cleanly.
	resp, _ = env.postForm(t, "/admin/invites", cookie, url.Values{
		"send_email": {"existing@co.com"},
	})
	loc = resp.Header.Get("Location")
	if !strings.Contains(loc, "err=") || !strings.Contains(loc, "existing%40co.com+already+has+a+Hub+account") {
		t.Fatalf("registered email Location = %q, want already has a Hub account", loc)
	}
	if env.mailer.count() != 0 {
		t.Fatalf("registered email sent %d emails, want 0", env.mailer.count())
	}
	if invites, _ := env.pg.ListInvites(ctx); len(invites) != 0 {
		t.Fatalf("registered email created %d invites, want 0", len(invites))
	}

	// Deduplicated batch of comma/semicolon/newline-separated emails.
	resp, _ = env.postForm(t, "/admin/invites", cookie, url.Values{
		"send_email": {"Alice@co.com, alice@co.com; bob@co.com\nbob@co.com"},
		"note":       {"welcome aboard"},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("batch status = %d, want 303", resp.StatusCode)
	}
	loc = resp.Header.Get("Location")
	if !strings.Contains(loc, "msg=Sent+2+email+invites") {
		t.Fatalf("batch Location = %q, want Sent 2 email invites", loc)
	}
	if strings.Contains(loc, "new=") {
		t.Fatalf("multi-email batch Location = %q, should not include a raw code banner", loc)
	}
	if env.mailer.count() != 2 {
		t.Fatalf("batch sent %d emails, want 2", env.mailer.count())
	}
	if env.mailer.msgs[0].To != "alice@co.com" {
		t.Fatalf("first batch recipient = %q, want alice@co.com", env.mailer.msgs[0].To)
	}
	if env.mailer.msgs[1].To != "bob@co.com" {
		t.Fatalf("second batch recipient = %q, want bob@co.com", env.mailer.msgs[1].To)
	}
	for _, m := range env.mailer.msgs {
		if !strings.Contains(m.Text, "/invite/inv_") {
			t.Fatalf("invite email missing invite link:\n%s", m.Text)
		}
		if !strings.Contains(m.HTML, "Accept invite &amp; join hub.furl.sh") && !strings.Contains(m.HTML, "Accept invite & join hub.furl.sh") {
			t.Fatalf("invite email missing action label:\n%s", m.HTML)
		}
	}
	invites, _ := env.pg.ListInvites(ctx)
	if len(invites) != 2 {
		t.Fatalf("batch created %d invites, want 2", len(invites))
	}
	for _, inv := range invites {
		if inv.MaxUses != 1 {
			t.Fatalf("email invite MaxUses = %d, want 1", inv.MaxUses)
		}
		if inv.TargetHint != "alice@co.com" && inv.TargetHint != "bob@co.com" {
			t.Fatalf("email invite TargetHint = %q, want normalized recipient", inv.TargetHint)
		}
		if inv.Note != "welcome aboard" {
			t.Fatalf("email invite Note = %q, want welcome aboard", inv.Note)
		}
	}

	// Single recipient keeps the ?new=<code> invite banner for compatibility.
	resp, _ = env.postForm(t, "/admin/invites", cookie, url.Values{
		"send_email": {"carol@co.com"},
		"note":       {"single"},
	})
	loc = resp.Header.Get("Location")
	if !strings.Contains(loc, "new=inv_") || !strings.Contains(loc, "msg=Invite+emailed+to+carol%40co.com") {
		t.Fatalf("single email Location = %q, want new code + emailed message", loc)
	}
	if env.mailer.count() != 3 || env.mailer.last().To != "carol@co.com" {
		t.Fatalf("single email send count=%d last=%q", env.mailer.count(), env.mailer.last().To)
	}

	// Backward-compatible link-only invite via the secondary form (empty send_email).
	resp, _ = env.postForm(t, "/admin/invites", cookie, url.Values{
		"note":     {"share link"},
		"max_uses": {"5"},
	})
	loc = resp.Header.Get("Location")
	if !strings.Contains(loc, "new=inv_") {
		t.Fatalf("link-only Location = %q, want ?new=<code>", loc)
	}
	if env.mailer.count() != 3 {
		t.Fatalf("link-only invite sent email (count=%d)", env.mailer.count())
	}
	invites, _ = env.pg.ListInvites(ctx)
	foundLink := false
	for _, inv := range invites {
		if inv.Note == "share link" {
			foundLink = true
			if inv.TargetHint != "" || inv.MaxUses != 5 {
				t.Fatalf("link invite target=%q maxUses=%d, want empty/5", inv.TargetHint, inv.MaxUses)
			}
		}
	}
	if !foundLink {
		t.Fatalf("link-only invite not created")
	}

	// Admin page exposes the email-first hero form and recipient column.
	_, body := env.getWithCookie(t, "/admin/invites", cookie)
	for _, want := range []string{
		`name="send_email"`,
		`placeholder="teammate@company.com (or comma-separated emails)"`,
		`Send Invite`,
		`Generate a shareable invite link`,
		`Recipient`,
		`Shareable link`,
		`/admin/invites/` + firstInviteCode(t, invites) + `/resend`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin page missing %q", want)
		}
	}
}

func firstInviteCode(t *testing.T, invites []db.Invite) string {
	t.Helper()
	for _, inv := range invites {
		if inv.TargetHint != "" {
			return inv.Code
		}
	}
	t.Fatalf("no email-targeted invite found")
	return ""
}

func TestAdminInviteResend(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	admin, cookie := env.createAdminAndSession(t)

	active, err := env.pg.CreateInvite(ctx, db.Invite{
		CreatedBy:  admin.ID,
		Note:       "hey there",
		TargetHint: "dana@co.com",
		MaxUses:    1,
	})
	if err != nil {
		t.Fatalf("CreateInvite active: %v", err)
	}
	resp, _ := env.postForm(t, "/admin/invites/"+active.Code+"/resend", cookie, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("resend status = %d, want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "msg=Resent+invite+to+dana%40co.com") {
		t.Fatalf("resend Location = %q, want Resent invite to dana@co.com", loc)
	}
	if env.mailer.count() != 1 || env.mailer.last().To != "dana@co.com" {
		t.Fatalf("resend mails=%d last=%+v", env.mailer.count(), env.mailer.last())
	}
	if !strings.Contains(env.mailer.last().Text, "/invite/"+active.Code) {
		t.Fatalf("resend email missing invite link:\n%s", env.mailer.last().Text)
	}
	if !strings.Contains(env.mailer.last().Text, "hey there") {
		t.Fatalf("resend email missing note:\n%s", env.mailer.last().Text)
	}

	// Link-only invite cannot be resent.
	linkOnly, err := env.pg.CreateInvite(ctx, db.Invite{CreatedBy: admin.ID, MaxUses: 5})
	if err != nil {
		t.Fatalf("CreateInvite link-only: %v", err)
	}
	resp, _ = env.postForm(t, "/admin/invites/"+linkOnly.Code+"/resend", cookie, nil)
	loc = resp.Header.Get("Location")
	if !strings.Contains(loc, "err=") {
		t.Fatalf("link-only resend Location = %q, want error", loc)
	}
	if env.mailer.count() != 1 {
		t.Fatalf("link-only resend sent email (count=%d)", env.mailer.count())
	}

	// Revoked invite cannot be resent.
	revoked, err := env.pg.CreateInvite(ctx, db.Invite{CreatedBy: admin.ID, TargetHint: "revoked@co.com", MaxUses: 1})
	if err != nil {
		t.Fatalf("CreateInvite revoked: %v", err)
	}
	if err := env.pg.RevokeInvite(ctx, revoked.Code); err != nil {
		t.Fatalf("RevokeInvite: %v", err)
	}
	resp, _ = env.postForm(t, "/admin/invites/"+revoked.Code+"/resend", cookie, nil)
	if !strings.Contains(resp.Header.Get("Location"), "err=") {
		t.Fatalf("revoked resend Location = %q, want error", resp.Header.Get("Location"))
	}

	// Used/exhausted invite cannot be resent.
	used, err := env.pg.CreateInvite(ctx, db.Invite{CreatedBy: admin.ID, TargetHint: "used@co.com", MaxUses: 1})
	if err != nil {
		t.Fatalf("CreateInvite used: %v", err)
	}
	pwHash, _ := hub.HashPassword("usedpass123")
	if _, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:       "useduser",
		Email:        "used@co.com",
		PasswordHash: pwHash,
		InviteCode:   used.Code,
	}); err != nil {
		t.Fatalf("CreateUser consuming invite: %v", err)
	}
	resp, _ = env.postForm(t, "/admin/invites/"+used.Code+"/resend", cookie, nil)
	if !strings.Contains(resp.Header.Get("Location"), "err=") {
		t.Fatalf("used resend Location = %q, want error", resp.Header.Get("Location"))
	}
	if env.mailer.count() != 1 {
		t.Fatalf("rejected resends sent email (count=%d)", env.mailer.count())
	}

	// Resend requires same-origin and admin.
	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/admin/invites/"+active.Code+"/resend", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badOrigin, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("cross-origin resend: %v", err)
	}
	_ = badOrigin.Body.Close()
	if badOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin resend status = %d, want 403", badOrigin.StatusCode)
	}
	if env.mailer.count() != 1 {
		t.Fatalf("cross-origin resend sent email (count=%d)", env.mailer.count())
	}

	// Admin page shows Resend for active email invites but not for link-only.
	_, body := env.getWithCookie(t, "/admin/invites", cookie)
	if !strings.Contains(body, "/admin/invites/"+active.Code+"/resend") {
		t.Fatalf("admin page missing Resend action for active email invite")
	}
	if strings.Contains(body, "/admin/invites/"+linkOnly.Code+"/resend") {
		t.Fatalf("admin page shows Resend for link-only invite")
	}
}

func TestInviteRegisterPrefillAutoVerifyAndDifferentEmail(t *testing.T) {
	env := newInviteTestEnv(t, true)
	ctx := context.Background()
	_, _ = env.createAdminAndSession(t)
	// Admin login did not send email; reset baseline counts explicitly.
	baseMails := env.mailer.count()

	inv, err := env.pg.CreateInvite(ctx, db.Invite{
		Note:       "welcome",
		TargetHint: "sam.smith@co.com",
		MaxUses:    1,
	})
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}

	// /invite/<code> redirects to /register?invite=<code>.
	resp, _ := env.get(t, "/invite/"+inv.Code)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("/invite/<code> status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/register?invite="+url.QueryEscape(inv.Code) {
		t.Fatalf("/invite/<code> Location = %q", loc)
	}
	// GET /register?invite=<code> prefills email/handle and hides the raw code input.
	resp, body := env.get(t, "/register?invite="+url.QueryEscape(inv.Code))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register page status = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		"You're invited to hub.furl.sh",
		"Invited as",
		"sam.smith@co.com",
		`name="email" type="email" value="sam.smith@co.com"`,
		`name="handle" type="text" class="mono" value="samsmith"`,
		`id="invite" type="hidden" name="invite" value="` + inv.Code + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("register page missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, `placeholder="inv_..."`) {
		t.Fatalf("register page should hide the raw invite code input for valid invites")
	}

	// Invalid/revoked/expired invite shows a friendly error and keeps the raw input.
	resp, body = env.get(t, "/register?invite=inv_missing")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("invalid invite page status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "That invite link has expired, been revoked, or already been used.") {
		t.Fatalf("invalid invite page missing friendly error:\n%s", body)
	}
	if !strings.Contains(body, `placeholder="inv_..."`) {
		t.Fatalf("invalid invite page should keep the raw invite code input")
	}
	revoked, _ := env.pg.CreateInvite(ctx, db.Invite{TargetHint: "revoked@co.com", MaxUses: 1})
	_ = env.pg.RevokeInvite(ctx, revoked.Code)
	_, body = env.get(t, "/register?invite="+url.QueryEscape(revoked.Code))
	if !strings.Contains(body, "That invite link has expired, been revoked, or already been used.") {
		t.Fatalf("revoked invite page missing friendly error")
	}
	past := time.Now().Add(-time.Hour)
	expired, _ := env.pg.CreateInvite(ctx, db.Invite{TargetHint: "expired@co.com", MaxUses: 1, ExpiresAt: &past})
	_, body = env.get(t, "/register?invite="+url.QueryEscape(expired.Code))
	if !strings.Contains(body, "That invite link has expired, been revoked, or already been used.") {
		t.Fatalf("expired invite page missing friendly error")
	}

	// Registering with the invited email auto-verifies and signs straight in.
	resp, body = env.postForm(t, "/register", nil, url.Values{
		"handle":   {"samsmith"},
		"email":    {"sam.smith@co.com"},
		"password": {"supersecret123"},
		"invite":   {inv.Code},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("invited registration status = %d, want 303 (body=%s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("invited registration Location = %q, want /", loc)
	}
	if env.mailer.count() != baseMails {
		t.Fatalf("invited registration sent %d extra verification emails, want 0", env.mailer.count()-baseMails)
	}
	sessIssued := false
	for _, c := range resp.Cookies() {
		if c.Name == "furl_hub_session" && c.Value != "" {
			sessIssued = true
		}
	}
	if !sessIssued {
		t.Fatalf("invited registration did not issue a session cookie")
	}
	sam, err := env.pg.GetUserByHandle(ctx, "samsmith")
	if err != nil {
		t.Fatalf("GetUserByHandle samsmith: %v", err)
	}
	if !sam.IsEmailVerified() {
		t.Fatalf("invited user should be auto-verified: %+v", sam)
	}
	consumed, _ := env.pg.GetInvite(ctx, inv.Code)
	if consumed.Uses != 1 {
		t.Fatalf("invite Uses = %d, want 1", consumed.Uses)
	}

	// Registering with a different email than the invite target still requires verification.
	otherInv, err := env.pg.CreateInvite(ctx, db.Invite{
		TargetHint: "right@co.com",
		MaxUses:    1,
	})
	if err != nil {
		t.Fatalf("CreateInvite other: %v", err)
	}
	before := env.mailer.count()
	resp, body = env.postForm(t, "/register", nil, url.Values{
		"handle":   {"wrongguy"},
		"email":    {"wrong@co.com"},
		"password": {"supersecret123"},
		"invite":   {otherInv.Code},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mismatched email registration status = %d, want 200 pending verification", resp.StatusCode)
	}
	if !strings.Contains(body, "Check your inbox") {
		t.Fatalf("mismatched email registration should show verification pending page, got:\n%s", body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "furl_hub_session" && c.Value != "" {
			t.Fatalf("mismatched email registration must not issue a session cookie")
		}
	}
	if env.mailer.count() != before+1 || env.mailer.last().To != "wrong@co.com" {
		t.Fatalf("mismatched email registration mails=%d (want +1 to wrong@co.com)", env.mailer.count()-before)
	}
	wrongUser, err := env.pg.GetUserByHandle(ctx, "wrongguy")
	if err != nil {
		t.Fatalf("GetUserByHandle wrongguy: %v", err)
	}
	if wrongUser.IsEmailVerified() {
		t.Fatalf("mismatched email user must not be auto-verified")
	}

	// Shared multi-use invite with a matching target hint must NOT auto-verify.
	sharedInv, err := env.pg.CreateInvite(ctx, db.Invite{
		TargetHint: "shared@co.com",
		MaxUses:    5,
	})
	if err != nil {
		t.Fatalf("CreateInvite shared: %v", err)
	}
	before = env.mailer.count()
	resp, body = env.postForm(t, "/register", nil, url.Values{
		"handle":   {"shareduser"},
		"email":    {"shared@co.com"},
		"password": {"supersecret123"},
		"invite":   {sharedInv.Code},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("multi-use invite registration status = %d, want 200 pending verification", resp.StatusCode)
	}
	if !strings.Contains(body, "Check your inbox") {
		t.Fatalf("multi-use invite should require email verification")
	}
	if env.mailer.count() != before+1 {
		t.Fatalf("multi-use invite sent %d verification emails, want 1", env.mailer.count()-before)
	}
}

func TestFindActiveInviteByEmail(t *testing.T) {
	env := newInviteTestEnv(t, false)
	ctx := context.Background()
	admin, _ := env.createAdminAndSession(t)

	active, err := env.pg.CreateInvite(ctx, db.Invite{
		CreatedBy:  admin.ID,
		TargetHint: "match@co.com",
		MaxUses:    1,
	})
	if err != nil {
		t.Fatalf("CreateInvite active: %v", err)
	}
	found, err := env.pg.FindActiveInviteByEmail(ctx, "MATCH@co.com")
	if err != nil {
		t.Fatalf("FindActiveInviteByEmail active: %v", err)
	}
	if found.Code != active.Code {
		t.Fatalf("FindActiveInviteByEmail = %q, want %q", found.Code, active.Code)
	}

	if _, err := env.pg.FindActiveInviteByEmail(ctx, "nobody@co.com"); err == nil {
		t.Fatalf("FindActiveInviteByEmail for unknown email returned no error")
	}
	// Revoked invites are ignored.
	if err := env.pg.RevokeInvite(ctx, active.Code); err != nil {
		t.Fatalf("RevokeInvite: %v", err)
	}
	if _, err := env.pg.FindActiveInviteByEmail(ctx, "match@co.com"); err == nil {
		t.Fatalf("FindActiveInviteByEmail matched a revoked invite")
	}

	// Exhausted invites are ignored.
	exhausted, err := env.pg.CreateInvite(ctx, db.Invite{
		CreatedBy:  admin.ID,
		TargetHint: "used@co.com",
		MaxUses:    1,
	})
	if err != nil {
		t.Fatalf("CreateInvite exhausted: %v", err)
	}
	pwHash, _ := hub.HashPassword("usedpass123")
	if _, err := env.pg.CreateUser(ctx, db.CreateUserParams{
		Handle:       "exhausteduser",
		Email:        "used@co.com",
		PasswordHash: pwHash,
		InviteCode:   exhausted.Code,
	}); err != nil {
		t.Fatalf("CreateUser consuming invite: %v", err)
	}
	if _, err := env.pg.FindActiveInviteByEmail(ctx, "used@co.com"); err == nil {
		t.Fatalf("FindActiveInviteByEmail matched an exhausted invite")
	}

	// Expired invites are ignored.
	past := time.Now().Add(-time.Hour)
	if _, err := env.pg.CreateInvite(ctx, db.Invite{
		CreatedBy:  admin.ID,
		TargetHint: "expired@co.com",
		MaxUses:    1,
		ExpiresAt:  &past,
	}); err != nil {
		t.Fatalf("CreateInvite expired: %v", err)
	}
	if _, err := env.pg.FindActiveInviteByEmail(ctx, "expired@co.com"); err == nil {
		t.Fatalf("FindActiveInviteByEmail matched an expired invite")
	}
}
