package hub

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
)

const (
	sessionCookieName    = "furl_hub_session"
	oauthStateCookieName = "furl_hub_oauth_state"
	sessionLifetime      = 30 * 24 * time.Hour
	maxAuthFormBytes     = 64 << 10
)

const frozenAccountMessage = "This account has been frozen by an administrator."

// parseAuthForm bounds unauthenticated auth form bodies and parses them.
func parseAuthForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "bad form", http.StatusBadRequest)
		}
		return false
	}
	return true
}

type ctxKeyUser struct{}
type ctxKeyToken struct{}

func userFromContext(ctx context.Context) *db.User {
	u, _ := ctx.Value(ctxKeyUser{}).(*db.User)
	return u
}

func apiTokenFromContext(ctx context.Context) *db.APIToken {
	tok, _ := ctx.Value(ctxKeyToken{}).(*db.APIToken)
	return tok
}

// normalizeTokenScope validates and canonicalizes an API token scope string.
// Supported scopes:
//   - "repo:write" (default): read/write access (and admin on user-wide tokens)
//   - "ci": read/clone + commit status reporting (`POST .../statuses/{snap}`) only
//   - "repo:read": read-only clone/pull access
func normalizeTokenScope(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "repo:write", true
	}
	switch s {
	case "repo:write", "repo:read", "ci":
		return s, true
	default:
		return "", false
	}
}

// repoScopedTokenPathAllowed enforces a strict allowlist of API paths reachable
// by a repository-scoped token (tok.RepoID != ""). Every other route — account
// token/key management, repo creation/listing, web HTML, and admin pages — is
// rejected fail-closed before reaching handlers.
func repoScopedTokenPathAllowed(method, reqPath string) bool {
	if reqPath == "" || path.Clean(reqPath) != reqPath || strings.Contains(reqPath, "..") {
		return false
	}
	if method == http.MethodGet && reqPath == "/api/v1/whoami" {
		return true
	}
	rest, ok := strings.CutPrefix(reqPath, "/api/v1/repos/")
	if !ok {
		return false
	}
	// Require at least "{owner}/{repo}" (non-empty owner and repo segments).
	owner, afterOwner, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || owner == "" {
		return false
	}
	repoName, _, _ := strings.Cut(afterOwner, "/")
	return repoName != ""
}

// tokenAllowsRepoAction checks whether an authenticated API token (nil for
// browser cookie sessions) is permitted to access rp at minRole ("read",
// "status", "write", or "admin").
func tokenAllowsRepoAction(tok *db.APIToken, rp *db.Repo, minRole string) (allowed bool, hideNotFound bool, reason string) {
	if tok == nil {
		return true, false, ""
	}
	if tok.RepoID != "" {
		if rp == nil || rp.ID != tok.RepoID {
			return false, rp != nil && rp.Visibility == "private", "token is scoped to a different repository"
		}
		if minRole == "admin" {
			return false, false, "repo-scoped tokens cannot perform repository admin actions"
		}
	}
	scope := strings.ToLower(strings.TrimSpace(tok.Scopes))
	if scope == "" {
		scope = "repo:write"
	}
	switch scope {
	case "repo:read":
		if minRole == "read" {
			return true, false, ""
		}
		return false, false, "token scope repo:read does not allow write actions"
	case "ci":
		if minRole == "read" || minRole == "status" {
			return true, false, ""
		}
		return false, false, "token scope ci only allows read and commit status actions"
	case "repo:write":
		return true, false, ""
	default:
		return false, false, "token scope does not allow this action"
	}
}

// requireFullAccountAuth verifies the request is authenticated as a user via
// either a browser session or a full user-wide repo:write API token (never a
// repo-scoped, repo:read, or ci token).
func (s *Server) requireFullAccountAuth(w http.ResponseWriter, r *http.Request) (*db.User, bool) {
	u := userFromContext(r.Context())
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return nil, false
	}
	if tok := apiTokenFromContext(r.Context()); tok != nil {
		if tok.RepoID != "" {
			writeJSONError(w, http.StatusForbidden, "repo-scoped token cannot access account-level endpoints")
			return nil, false
		}
		scope := strings.ToLower(strings.TrimSpace(tok.Scopes))
		if scope != "" && scope != "repo:write" {
			writeJSONError(w, http.StatusForbidden, "token scope does not allow account-level management")
			return nil, false
		}
	}
	return u, true
}

// authenticate resolves the authenticated user from either an Authorization:
// Bearer <token> header (returning the matched APIToken) or the session cookie
// (returning a nil APIToken).
func (s *Server) authenticate(r *http.Request) (*db.User, *db.APIToken) {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); authz != "" {
		if strings.HasPrefix(strings.ToLower(authz), "bearer ") {
			tok := strings.TrimSpace(authz[7:])
			if tok != "" {
				u, apiTok, err := s.db.AuthenticateAPIToken(r.Context(), HashToken(tok))
				if err == nil && u.SuspendedAt == nil {
					return u, apiTok
				}
			}
		}
		return nil, nil
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return nil, nil
	}
	u, err := s.db.GetUserBySessionHash(r.Context(), HashToken(c.Value))
	if err != nil || u.SuspendedAt != nil {
		return nil, nil
	}
	return u, nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, userID string) error {
	plain, hash := NewSessionToken()
	exp := time.Now().UTC().Add(sessionLifetime)
	if err := s.db.CreateSession(r.Context(), hash, userID, r.UserAgent(), exp); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    plain,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		_ = s.db.DeleteSession(r.Context(), HashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// verifySameOrigin protects cookie-authenticated HTML POST forms against CSRF.
func (s *Server) verifySameOrigin(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		return true
	}
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if orig := r.Header.Get("Origin"); orig != "" {
		u, err := url.Parse(orig)
		if err != nil {
			return false
		}
		if !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

// --- Web Auth Handlers ---

func (s *Server) loginTemplateData(ctx context.Context, next, flash, errMsg, username, needsVerify string) map[string]any {
	data := map[string]any{
		"Title":            "Sign in · furl hub",
		"Next":             next,
		"Flash":            flash,
		"Error":            errMsg,
		"Username":         username,
		"NeedsVerifyEmail": needsVerify,
		"GitHubEnabled":    s.githubEnabled(),
		"InviteOnly":       s.cfg.InviteOnly,
		"DevAuth":          s.cfg.DevAuth,
	}
	if s.cfg.DevAuth {
		if users, err := s.db.ListUsers(ctx); err == nil {
			if len(users) > 12 {
				users = users[:12]
			}
			data["DevUsers"] = users
		}
	}
	return data
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if u := userFromContext(r.Context()); u != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	flash := ""
	switch r.URL.Query().Get("msg") {
	case "password_reset":
		flash = "Password updated. Please sign in."
	}
	data := s.loginTemplateData(r.Context(), safeNextPath(r.URL.Query().Get("next")), flash, "", "", "")
	data["OGTitle"] = "furl hub"
	data["OGDescription"] = "Blob-native version control for code, datasets, and ML workspaces."
	data["OGImage"] = s.baseURL(r) + "/og/home.png"
	s.render(w, r, "login.html", data)
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !s.checkRateLimit(w, r, s.loginIPLimiter, "login-ip:"+clientIP(r), false) {
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	login := strings.TrimSpace(r.FormValue("username"))
	pw := r.FormValue("password")
	next := safeNextPath(r.FormValue("next"))
	if login != "" && !s.checkRateLimit(w, r, s.loginIDLimiter, "login-id:"+strings.ToLower(login), false) {
		return
	}

	u, err := s.db.GetUserByLogin(r.Context(), login)
	storedHash := ""
	if err == nil && u != nil {
		storedHash = u.PasswordHash
	}
	if !verifyPasswordOrDummy(pw, storedHash) || err != nil || u == nil {
		w.WriteHeader(http.StatusUnauthorized)
		s.render(w, r, "login.html", s.loginTemplateData(r.Context(), next, "", "Invalid username/email or password.", login, ""))
		return
	}
	if u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "login.html", s.loginTemplateData(r.Context(), next, "", frozenAccountMessage, login, ""))
		return
	}
	if s.cfg.RequireVerifiedEmail && !u.IsEmailVerified() {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "login.html", s.loginTemplateData(r.Context(), next, "", "Please verify your email address before signing in. Check your inbox or request a new verification link below.", login, u.Email))
		return
	}
	if err := s.setSessionCookie(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// handleDevLogin is ONLY registered when Config.DevAuth is true (local `just dev`).
// It lets developers switch into an existing account or mint a fresh verified
// account with any handle/email in one click.
func (s *Server) handleDevLogin(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.DevAuth {
		http.NotFound(w, r)
		return
	}
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	next := safeNextPath(r.FormValue("next"))
	handle := strings.ToLower(strings.TrimSpace(r.FormValue("handle")))
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	makeAdmin := r.FormValue("is_admin") == "on" || r.FormValue("is_admin") == "true"

	if handle == "" {
		if email != "" {
			local, _, _ := strings.Cut(email, "@")
			handle = sanitizeHandle(local)
		}
		if handle == "" {
			var b [3]byte
			_, _ = rand.Read(b[:])
			handle = fmt.Sprintf("dev-%x", b)
		}
	}
	if err := db.ValidateHandle(handle); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "login.html", s.loginTemplateData(r.Context(), next, "", "Handle must be 2–39 lowercase letters, numbers, underscores, or hyphens.", "", ""))
		return
	}
	if email == "" {
		email = handle + "@furl.dev"
	}
	if !isValidEmail(email) {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "login.html", s.loginTemplateData(r.Context(), next, "", "Please enter a valid email address (or leave blank to auto-generate).", "", ""))
		return
	}

	// If account already exists by handle or email, sign straight in.
	var u *db.User
	if existing, err := s.db.GetUserByHandle(r.Context(), handle); err == nil {
		u = existing
	} else if existing, err := s.db.GetUserByEmail(r.Context(), email); err == nil {
		u = existing
	} else {
		pwHash, err := HashPassword("dev-quick-login-" + handle)
		if err != nil {
			http.Error(w, "password hash error", http.StatusInternalServerError)
			return
		}
		created, err := s.db.CreateUser(r.Context(), db.CreateUserParams{
			Handle:        handle,
			Email:         email,
			EmailVerified: true,
			DisplayName:   handle,
			PasswordHash:  pwHash,
			IsAdmin:       makeAdmin,
		})
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			s.render(w, r, "login.html", s.loginTemplateData(r.Context(), next, "", "Could not create dev user: "+err.Error(), "", ""))
			return
		}
		u = created
	}

	if u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "login.html", s.loginTemplateData(r.Context(), next, "", frozenAccountMessage, handle, ""))
		return
	}
	if err := s.setSessionCookie(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) handleInviteRedirect(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.PathValue("code"))
	http.Redirect(w, r, "/register?invite="+url.QueryEscape(code), http.StatusSeeOther)
}

func isValidEmail(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 254 || strings.ContainsAny(raw, "\r\n") {
		return false
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Address != raw {
		return false
	}
	local, domain, ok := strings.Cut(addr.Address, "@")
	return ok && local != "" && strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

func (s *Server) isAdminEmail(email string) bool {
	if len(s.adminEmails) == 0 {
		return false
	}
	_, ok := s.adminEmails[strings.ToLower(strings.TrimSpace(email))]
	return ok
}

func (s *Server) isBootstrapOpen(ctx context.Context) bool {
	if len(s.adminEmails) == 0 {
		return false
	}
	n, err := s.db.CountUsers(ctx)
	return err == nil && n == 0
}

func (s *Server) registerTemplateData(ctx context.Context, invite string) map[string]any {
	data := map[string]any{
		"Title":                "Create account · furl hub",
		"Invite":               invite,
		"InviteOnly":           s.cfg.InviteOnly,
		"RequireVerifiedEmail": s.cfg.RequireVerifiedEmail,
		"BootstrapOpen":        s.isBootstrapOpen(ctx),
		"GitHubEnabled":        s.githubEnabled(),
	}
	if invite != "" {
		inv, err := s.db.GetInvite(ctx, invite)
		if err != nil || !inv.IsActive(time.Now()) {
			data["Error"] = "That invite link has expired, been revoked, or already been used."
			return data
		}
		data["InviteValid"] = true
		if isValidEmail(inv.TargetHint) {
			email := strings.TrimSpace(inv.TargetHint)
			data["InviteEmail"] = email
			data["Email"] = email
			local, _, _ := strings.Cut(email, "@")
			if local != "" {
				h := sanitizeHandle(strings.ToLower(local))
				if _, herr := s.db.GetUserByHandle(ctx, h); herr != nil {
					data["Handle"] = h
				}
			}
		}
	}
	return data
}

func (s *Server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	if u := userFromContext(r.Context()); u != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	invite := strings.TrimSpace(r.URL.Query().Get("invite"))
	s.render(w, r, "register.html", s.registerTemplateData(r.Context(), invite))
}

func (s *Server) handleRegisterSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !s.checkRateLimit(w, r, s.registerIPLimiter, "register-ip:"+clientIP(r), false) {
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	handle := strings.TrimSpace(r.FormValue("handle"))
	email := strings.TrimSpace(r.FormValue("email"))
	displayName := strings.TrimSpace(r.FormValue("display_name"))
	pw := r.FormValue("password")
	invite := strings.TrimSpace(r.FormValue("invite"))
	bootstrapOpen := s.isBootstrapOpen(r.Context())

	var inviteInv *db.Invite
	if invite != "" {
		if inv, ierr := s.db.GetInvite(r.Context(), invite); ierr == nil {
			inviteInv = inv
		}
	}

	renderErr := func(status int, msg string) {
		data := s.registerTemplateData(r.Context(), invite)
		data["Error"] = msg
		if handle != "" {
			data["Handle"] = handle
		}
		if email != "" {
			data["Email"] = email
		}
		if displayName != "" {
			data["DisplayName"] = displayName
		}
		w.WriteHeader(status)
		s.render(w, r, "register.html", data)
	}

	if err := db.ValidateHandle(handle); err != nil {
		renderErr(http.StatusBadRequest, "Handle must be 2–39 letters, numbers, '-' or '_' and not a reserved word.")
		return
	}
	if email != "" && !isValidEmail(email) {
		renderErr(http.StatusBadRequest, "Please enter a valid email address.")
		return
	}
	if s.cfg.RequireVerifiedEmail && !isValidEmail(email) {
		renderErr(http.StatusBadRequest, "A valid email address is required for verification.")
		return
	}

	// First-user bootstrap ONLY (atomically enforced via pg_advisory_xact_lock
	// + CountUsers==0 inside CreateUser). Once any user exists, uninvited
	// password registration is always blocked so unauthenticated callers can
	// never squat an allowlisted admin email. When email verification is on,
	// DeferAdmin keeps is_admin=false until the verification link is clicked.
	useBootstrap := bootstrapOpen && invite == "" && s.isAdminEmail(email)
	if s.cfg.InviteOnly && invite == "" && !useBootstrap {
		renderErr(http.StatusForbidden, "hub.furl.sh is currently invite-only. Please enter a valid invite code.")
		return
	}
	// Validate invite existence/active state BEFORE Argon2id so unauthenticated
	// bogus invites cannot saturate argonSem.
	if invite != "" && (inviteInv == nil || !inviteInv.IsActive(time.Now())) {
		renderErr(http.StatusForbidden, "That invite code is invalid, expired, or has already been used.")
		return
	}
	pwHash, err := HashPassword(pw)
	if err != nil {
		renderErr(http.StatusBadRequest, err.Error())
		return
	}
	autoVerify := inviteInv != nil && inviteInv.IsActive(time.Now()) &&
		inviteInv.MaxUses == 1 &&
		isValidEmail(inviteInv.TargetHint) &&
		strings.EqualFold(strings.TrimSpace(inviteInv.TargetHint), email)
	u, err := s.db.CreateUser(r.Context(), db.CreateUserParams{
		Handle:              handle,
		Email:               email,
		EmailVerified:       autoVerify,
		DisplayName:         displayName,
		PasswordHash:        pwHash,
		BootstrapFirstAdmin: useBootstrap,
		DeferAdmin:          s.cfg.RequireVerifiedEmail,
		InviteCode:          invite,
	})
	if err != nil {
		switch {
		case errors.Is(err, db.ErrInvalidInvite):
			renderErr(http.StatusForbidden, "That invite code is invalid, expired, or has already been used.")
		case errors.Is(err, db.ErrConflict):
			renderErr(http.StatusConflict, "That handle or email is already taken.")
		default:
			renderErr(http.StatusInternalServerError, "Could not create account.")
		}
		return
	}

	if u.Email != "" && !u.IsEmailVerified() {
		if token, terr := s.issueEmailToken(r.Context(), u.ID, u.Email, "verify_email", 24*time.Hour); terr == nil && token != "" {
			if serr := s.sendVerificationEmail(r.Context(), s.baseURL(r), u.Email, u.Handle, token); serr != nil {
				log.Printf("hub: send verification email to %s: %v", u.Email, serr)
			}
		}
	}

	if s.cfg.RequireVerifiedEmail && !u.IsEmailVerified() {
		s.render(w, r, "verify_email.html", map[string]any{
			"Title":   "Check your inbox · furl hub",
			"Pending": true,
			"Email":   u.Email,
		})
		return
	}

	if err := s.setSessionCookie(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

const maxEmailsPerWindow = 5
const emailRateWindow = 15 * time.Minute

func (s *Server) issueEmailToken(ctx context.Context, userID, email, purpose string, ttl time.Duration) (string, error) {
	recent, err := s.db.RecentEmailTokenCount(ctx, userID, purpose, time.Now().UTC().Add(-emailRateWindow))
	if err != nil {
		return "", err
	}
	if recent >= maxEmailsPerWindow {
		return "", nil
	}
	plain, hash := NewSessionToken()
	if err := s.db.CreateEmailToken(ctx, hash, userID, email, purpose, time.Now().UTC().Add(ttl)); err != nil {
		return "", err
	}
	return plain, nil
}

// --- Email Verification, Magic Links & Password Reset ---

func (s *Server) handleVerifyEmailPage(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": "Missing verification token.",
		})
		return
	}
	userID, email, err := s.db.PeekEmailToken(r.Context(), HashToken(token), "verify_email")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": "This verification link is invalid or has expired. Request a fresh link from the sign-in page.",
		})
		return
	}
	if u, uerr := s.db.GetUserByID(r.Context(), userID); uerr != nil || u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	s.render(w, r, "verify_email.html", map[string]any{
		"Title": "Confirm email · furl hub",
		"Token": token,
		"Email": email,
	})
}

func (s *Server) handleVerifyEmailSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	token := strings.TrimSpace(r.FormValue("token"))
	if token == "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	tokenHash := HashToken(token)
	peekUserID, _, perr := s.db.PeekEmailToken(r.Context(), tokenHash, "verify_email")
	if perr != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": "This verification link is invalid, expired, or has already been used.",
		})
		return
	}
	if target, uerr := s.db.GetUserByID(r.Context(), peekUserID); uerr != nil || target.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	userID, email, err := s.db.ConsumeEmailToken(r.Context(), tokenHash, "verify_email")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": "This verification link is invalid, expired, or has already been used.",
		})
		return
	}
	if target, uerr := s.db.GetUserByID(r.Context(), userID); uerr != nil || target.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	u, err := s.db.MarkEmailVerified(r.Context(), userID, email, s.isAdminEmail(email))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": "Could not verify email address.",
		})
		return
	}
	if u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "verify_email.html", map[string]any{
			"Title": "Verify email · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	if err := s.setSessionCookie(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleResendVerifyEmail(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !s.checkRateLimit(w, r, s.emailRequestLimiter, "email-ip:"+clientIP(r), false) {
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	if isValidEmail(email) {
		if u, err := s.db.GetUserByEmail(r.Context(), email); err == nil && u.SuspendedAt == nil && !u.IsEmailVerified() {
			if tok, terr := s.issueEmailToken(r.Context(), u.ID, u.Email, "verify_email", 24*time.Hour); terr == nil && tok != "" {
				if serr := s.sendVerificationEmail(r.Context(), s.baseURL(r), u.Email, u.Handle, tok); serr != nil {
					log.Printf("hub: resend verification email to %s: %v", u.Email, serr)
				}
			}
		}
	}
	// Anti-enumeration: identical response regardless of whether email exists.
	s.render(w, r, "verify_email.html", map[string]any{
		"Title":   "Check your inbox · furl hub",
		"Pending": true,
		"Email":   email,
	})
}

func (s *Server) handleMagicLoginRequest(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !s.checkRateLimit(w, r, s.emailRequestLimiter, "email-ip:"+clientIP(r), false) {
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	if isValidEmail(email) {
		if u, err := s.db.GetUserByEmail(r.Context(), email); err == nil && u.SuspendedAt == nil && (!s.cfg.RequireVerifiedEmail || u.IsEmailVerified()) {
			if tok, terr := s.issueEmailToken(r.Context(), u.ID, u.Email, "magic_login", 15*time.Minute); terr == nil && tok != "" {
				if serr := s.sendMagicLoginEmail(r.Context(), s.baseURL(r), u.Email, u.Handle, tok); serr != nil {
					log.Printf("hub: send magic link to %s: %v", u.Email, serr)
				}
			}
		}
	}
	// Anti-enumeration: identical response whether or not the account exists.
	s.render(w, r, "login.html", map[string]any{
		"Title":         "Sign in · furl hub",
		"Flash":         "If an account exists for that email, we sent a one-time sign-in link. Check your inbox!",
		"GitHubEnabled": s.githubEnabled(),
		"InviteOnly":    s.cfg.InviteOnly,
	})
}

func (s *Server) handleMagicLoginPage(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "magic_login.html", map[string]any{
			"Title": "Sign in link · furl hub",
			"Error": "Missing magic sign-in token.",
		})
		return
	}
	userID, email, err := s.db.PeekEmailToken(r.Context(), HashToken(token), "magic_login")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "magic_login.html", map[string]any{
			"Title": "Sign in link · furl hub",
			"Error": "This sign-in link is invalid or has expired. Request a new one from the sign-in page.",
		})
		return
	}
	u, err := s.db.GetUserByID(r.Context(), userID)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "magic_login.html", map[string]any{
			"Title": "Sign in link · furl hub",
			"Error": "Account not found.",
		})
		return
	}
	if u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "magic_login.html", map[string]any{
			"Title": "Sign in link · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	s.render(w, r, "magic_login.html", map[string]any{
		"Title":  "Complete sign in · furl hub",
		"Token":  token,
		"Handle": u.Handle,
		"Email":  email,
	})
}

func (s *Server) handleMagicLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	token := strings.TrimSpace(r.FormValue("token"))
	userID, email, err := s.db.ConsumeEmailToken(r.Context(), HashToken(token), "magic_login")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "magic_login.html", map[string]any{
			"Title": "Sign in link · furl hub",
			"Error": "This sign-in link is invalid, expired, or has already been used.",
		})
		return
	}
	u, err := s.db.GetUserByID(r.Context(), userID)
	if err != nil || !strings.EqualFold(u.Email, email) || (s.cfg.RequireVerifiedEmail && !u.IsEmailVerified()) {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "magic_login.html", map[string]any{
			"Title": "Sign in link · furl hub",
			"Error": "Could not complete sign-in for this email.",
		})
		return
	}
	if u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "magic_login.html", map[string]any{
			"Title": "Sign in link · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	if err := s.setSessionCookie(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleForgotPasswordPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "forgot_password.html", map[string]any{
		"Title": "Forgot password · furl hub",
	})
}

func (s *Server) handleForgotPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !s.checkRateLimit(w, r, s.emailRequestLimiter, "email-ip:"+clientIP(r), false) {
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	email := strings.TrimSpace(r.FormValue("email"))
	if isValidEmail(email) {
		if u, err := s.db.GetUserByEmail(r.Context(), email); err == nil && u.SuspendedAt == nil {
			if tok, terr := s.issueEmailToken(r.Context(), u.ID, u.Email, "reset_password", time.Hour); terr == nil && tok != "" {
				if serr := s.sendPasswordResetEmail(r.Context(), s.baseURL(r), u.Email, u.Handle, tok); serr != nil {
					log.Printf("hub: send password reset to %s: %v", u.Email, serr)
				}
			}
		}
	}
	s.render(w, r, "forgot_password.html", map[string]any{
		"Title": "Check your inbox · furl hub",
		"Sent":  true,
	})
}

func (s *Server) handleResetPasswordPage(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": "Missing password reset token.",
		})
		return
	}
	userID, _, err := s.db.PeekEmailToken(r.Context(), HashToken(token), "reset_password")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": "This password reset link is invalid or has expired.",
		})
		return
	}
	if u, uerr := s.db.GetUserByID(r.Context(), userID); uerr != nil || u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	s.render(w, r, "reset_password.html", map[string]any{
		"Title": "Choose a new password · furl hub",
		"Token": token,
	})
}

func (s *Server) handleResetPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !parseAuthForm(w, r) {
		return
	}
	token := strings.TrimSpace(r.FormValue("token"))
	pw := r.FormValue("password")
	// Validate the reset token BEFORE running Argon2id so invalid tokens can
	// never saturate the Argon2id semaphore.
	if token == "" {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": "Missing password reset token.",
		})
		return
	}
	tokenHash := HashToken(token)
	peekUserID, _, perr := s.db.PeekEmailToken(r.Context(), tokenHash, "reset_password")
	if perr != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": "This password reset link is invalid, expired, or has already been used.",
		})
		return
	}
	if target, uerr := s.db.GetUserByID(r.Context(), peekUserID); uerr != nil || target.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	pwHash, err := HashPassword(pw)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Choose a new password · furl hub",
			"Token": token,
			"Error": err.Error(),
		})
		return
	}
	userID, email, err := s.db.ConsumeEmailToken(r.Context(), tokenHash, "reset_password")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": "This password reset link is invalid, expired, or has already been used.",
		})
		return
	}
	if target, uerr := s.db.GetUserByID(r.Context(), userID); uerr != nil || target.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "reset_password.html", map[string]any{
			"Title": "Reset password · furl hub",
			"Error": frozenAccountMessage,
		})
		return
	}
	if err := s.db.UpdateUserPasswordAndInvalidateSessions(r.Context(), userID, email, pwHash, s.isAdminEmail(email)); err != nil {
		http.Error(w, "could not update password", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/login?msg=password_reset", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- GitHub OAuth ---

func (s *Server) githubEnabled() bool {
	return s.cfg.GitHubClientID != "" && s.cfg.GitHubClientSecret != ""
}

func (s *Server) handleGitHubStart(w http.ResponseWriter, r *http.Request) {
	if !s.githubEnabled() {
		http.Error(w, "GitHub OAuth is not configured on this Hub", http.StatusNotFound)
		return
	}
	invite := strings.TrimSpace(r.URL.Query().Get("invite"))
	next := safeNextPath(r.URL.Query().Get("next"))
	payload, _ := json.Marshal(struct {
		Nonce  string `json:"nonce"`
		Invite string `json:"invite"`
		Next   string `json:"next"`
		Exp    int64  `json:"exp"`
	}{
		Nonce:  randomHex(12),
		Invite: invite,
		Next:   next,
		Exp:    time.Now().UTC().Add(10 * time.Minute).Unix(),
	})
	signed := SignState(s.secretKey, string(payload))
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    signed,
		Path:     "/auth/github",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	cbURL := s.baseURL(r) + "/auth/github/callback"
	q := url.Values{}
	q.Set("client_id", s.cfg.GitHubClientID)
	q.Set("redirect_uri", cbURL)
	q.Set("scope", "read:user user:email")
	q.Set("state", signed)
	http.Redirect(w, r, "https://github.com/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

func (s *Server) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	if !s.githubEnabled() {
		http.Error(w, "GitHub OAuth is not configured", http.StatusNotFound)
		return
	}
	stateParam := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	c, err := r.Cookie(oauthStateCookieName)
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    "",
		Path:     "/auth/github",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	if err != nil || c.Value == "" || c.Value != stateParam || code == "" {
		http.Error(w, "invalid OAuth state", http.StatusBadRequest)
		return
	}
	rawPayload, ok := VerifyState(s.secretKey, stateParam)
	if !ok {
		http.Error(w, "invalid OAuth state signature", http.StatusBadRequest)
		return
	}
	var st struct {
		Invite string `json:"invite"`
		Next   string `json:"next"`
		Exp    int64  `json:"exp"`
	}
	if err := json.Unmarshal([]byte(rawPayload), &st); err != nil || st.Exp <= 0 || time.Now().UTC().Unix() > st.Exp {
		http.Error(w, "expired OAuth state", http.StatusBadRequest)
		return
	}

	// Exchange code for access token.
	form := url.Values{}
	form.Set("client_id", s.cfg.GitHubClientID)
	form.Set("client_secret", s.cfg.GitHubClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", s.baseURL(r)+"/auth/github/callback")

	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "GitHub token exchange failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	var tokResp struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokResp); err != nil || tokResp.AccessToken == "" {
		http.Error(w, "GitHub OAuth returned no access token", http.StatusBadGateway)
		return
	}

	// Fetch GitHub user profile.
	uReq, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, "https://api.github.com/user", nil)
	uReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	uReq.Header.Set("Accept", "application/vnd.github+json")
	uResp, err := client.Do(uReq)
	if err != nil {
		http.Error(w, "GitHub profile lookup failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = uResp.Body.Close() }()
	var ghUser struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		Email     string `json:"email"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.NewDecoder(uResp.Body).Decode(&ghUser); err != nil || ghUser.ID == 0 {
		http.Error(w, "invalid GitHub user profile", http.StatusBadGateway)
		return
	}

	// Fetch verified GitHub emails to match HUB_ADMIN_EMAILS securely.
	verifiedEmails := fetchGitHubVerifiedEmails(r.Context(), client, tokResp.AccessToken)
	ghIsAdmin := false
	for _, em := range verifiedEmails {
		if s.isAdminEmail(em) {
			ghIsAdmin = true
			if ghUser.Email == "" {
				ghUser.Email = em
			}
			break
		}
	}

	// 1. Already linked to an existing Hub user?
	if u, err := s.db.GetUserByGitHubID(r.Context(), ghUser.ID); err == nil {
		if u.SuspendedAt != nil {
			w.WriteHeader(http.StatusForbidden)
			s.render(w, r, "login.html", map[string]any{
				"Title":         "Sign in · furl hub",
				"Error":         frozenAccountMessage,
				"GitHubEnabled": true,
				"InviteOnly":    s.cfg.InviteOnly,
			})
			return
		}
		if ghIsAdmin && !u.IsAdmin {
			_ = s.db.SetUserAdmin(r.Context(), u.ID, true)
		}
		if !u.IsEmailVerified() && u.Email != "" {
			for _, em := range verifiedEmails {
				if strings.EqualFold(em, u.Email) {
					_, _ = s.db.MarkEmailVerified(r.Context(), u.ID, em, ghIsAdmin)
					break
				}
			}
		}
		if err := s.setSessionCookie(w, r, u.ID); err != nil {
			http.Error(w, "session error", http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, safeNextPath(st.Next), http.StatusSeeOther)
		return
	}

	// 2. Currently signed in and linking GitHub?
	if cur := userFromContext(r.Context()); cur != nil {
		if err := s.db.LinkGitHubAccount(r.Context(), cur.ID, ghUser.ID, ghUser.Login, ghUser.AvatarURL); err != nil {
			http.Error(w, "could not link GitHub account", http.StatusConflict)
			return
		}
		if ghIsAdmin && !cur.IsAdmin {
			_ = s.db.SetUserAdmin(r.Context(), cur.ID, true)
		}
		http.Redirect(w, r, "/settings/tokens", http.StatusSeeOther)
		return
	}

	// 2.5. Auto-link an existing Hub account when BOTH Hub and GitHub have
	// verified the exact same email address and the Hub account is not already
	// linked to a different GitHub identity.
	if linked, linkErr := s.tryAutoLinkGitHubByVerifiedEmail(r.Context(), ghUser.ID, ghUser.Login, ghUser.AvatarURL, verifiedEmails, ghIsAdmin); linked != nil {
		if linked.SuspendedAt != nil {
			w.WriteHeader(http.StatusForbidden)
			s.render(w, r, "login.html", map[string]any{
				"Title":         "Sign in · furl hub",
				"Error":         frozenAccountMessage,
				"GitHubEnabled": true,
				"InviteOnly":    s.cfg.InviteOnly,
			})
			return
		}
		if err := s.setSessionCookie(w, r, linked.ID); err != nil {
			http.Error(w, "session error", http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, safeNextPath(st.Next), http.StatusSeeOther)
		return
	} else if linkErr != nil {
		w.WriteHeader(http.StatusConflict)
		s.render(w, r, "login.html", map[string]any{
			"Title":         "Sign in · furl hub",
			"Error":         linkErr.Error(),
			"GitHubEnabled": true,
			"InviteOnly":    s.cfg.InviteOnly,
		})
		return
	}

	// 3. New user registration via GitHub (verified HUB_ADMIN_EMAILS bypass invite gate).
	inviteCode := strings.TrimSpace(st.Invite)
	if s.cfg.InviteOnly && inviteCode == "" && !ghIsAdmin {
		for _, em := range verifiedEmails {
			if inv, invErr := s.db.FindActiveInviteByEmail(r.Context(), em); invErr == nil && inv != nil {
				inviteCode = inv.Code
				break
			}
		}
	}
	if s.cfg.InviteOnly && inviteCode == "" && !ghIsAdmin {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "register.html", map[string]any{
			"Title":         "Invite required · furl hub",
			"Error":         "hub.furl.sh is invite-only. Enter your invite code below, then click Continue with GitHub.",
			"InviteOnly":    true,
			"BootstrapOpen": s.isBootstrapOpen(r.Context()),
			"GitHubEnabled": true,
		})
		return
	}
	handle := sanitizeHandle(ghUser.Login)
	if _, err := s.db.GetUserByHandle(r.Context(), handle); err == nil {
		handle = fmt.Sprintf("%s-%s", handle, randomHex(2))
	}
	if ghUser.Email == "" && len(verifiedEmails) > 0 {
		ghUser.Email = verifiedEmails[0]
	}
	ghEmailVerified := false
	for _, em := range verifiedEmails {
		if strings.EqualFold(em, ghUser.Email) {
			ghEmailVerified = true
			break
		}
	}
	ghID := ghUser.ID
	u, err := s.db.CreateUser(r.Context(), db.CreateUserParams{
		Handle:        handle,
		Email:         ghUser.Email,
		EmailVerified: ghEmailVerified,
		DisplayName:   ghUser.Name,
		AvatarURL:     ghUser.AvatarURL,
		GitHubID:      &ghID,
		GitHubLogin:   ghUser.Login,
		IsAdmin:       ghIsAdmin,
		InviteCode:    inviteCode,
	})
	if err != nil {
		msg := "Could not create account from GitHub."
		switch {
		case errors.Is(err, db.ErrInvalidInvite):
			msg = "That invite code is invalid, expired, or exhausted."
		case errors.Is(err, db.ErrConflict):
			msg = "An account with that email already exists. Sign in with your password or magic link, then link GitHub from Settings → Tokens."
		}
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "register.html", map[string]any{
			"Title":         "Create account · furl hub",
			"Error":         msg,
			"Invite":        inviteCode,
			"InviteOnly":    s.cfg.InviteOnly,
			"GitHubEnabled": true,
		})
		return
	}
	if err := s.setSessionCookie(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, safeNextPath(st.Next), http.StatusSeeOther)
}

// TryAutoLinkGitHubByVerifiedEmail matches a GitHub OAuth sign-in against an
// existing Hub account whose email has already been verified on BOTH sides.
// Exported for direct unit testing of the linking invariants.
func (s *Server) tryAutoLinkGitHubByVerifiedEmail(ctx context.Context, ghID int64, ghLogin, avatarURL string, verifiedEmails []string, ghIsAdmin bool) (*db.User, error) {
	for _, em := range verifiedEmails {
		existing, err := s.db.GetUserByEmail(ctx, em)
		if err != nil {
			continue
		}
		if existing.GitHubID != nil && *existing.GitHubID != ghID {
			return nil, errors.New("that email is already linked to a different GitHub account")
		}
		if existing.SuspendedAt != nil {
			return existing, nil
		}
		if !existing.IsEmailVerified() {
			return nil, errors.New("an unverified Hub account with that email already exists; verify your email or sign in with password first")
		}
		if err := s.db.LinkGitHubAccount(ctx, existing.ID, ghID, ghLogin, avatarURL); err != nil {
			return nil, errors.New("could not link GitHub to existing account")
		}
		if ghIsAdmin && !existing.IsAdmin {
			_ = s.db.SetUserAdmin(ctx, existing.ID, true)
			existing.IsAdmin = true
		}
		return existing, nil
	}
	return nil, nil
}

func fetchGitHubVerifiedEmails(ctx context.Context, client *http.Client, accessToken string) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user/emails", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var emails []struct {
		Email    string `json:"email"`
		Verified bool   `json:"verified"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&emails); err != nil {
		return nil
	}
	var out []string
	for _, e := range emails {
		if e.Verified && strings.TrimSpace(e.Email) != "" {
			out = append(out, strings.TrimSpace(e.Email))
		}
	}
	return out
}

func sanitizeHandle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if db.ValidateHandle(out) != nil {
		return "user-" + randomHex(3)
	}
	return out
}

// --- CLI Auth JSON API & /device Web Approval ---

func (s *Server) handleAPIWhoami(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	resp := map[string]any{
		"id":           u.ID,
		"handle":       u.Handle,
		"display_name": u.DisplayName,
		"is_admin":     u.IsAdmin,
	}
	if tok := apiTokenFromContext(r.Context()); tok != nil {
		resp["token_scope"] = tok.Scopes
		if tok.RepoSlug != "" {
			resp["token_repo"] = tok.RepoSlug
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAPIPasswordLogin(w http.ResponseWriter, r *http.Request) {
	if !s.checkRateLimit(w, r, s.loginIPLimiter, "login-ip:"+clientIP(r), true) {
		return
	}
	var body struct {
		Username  string `json:"username"`
		Password  string `json:"password"`
		TokenName string `json:"token_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if login := strings.TrimSpace(body.Username); login != "" {
		if !s.checkRateLimit(w, r, s.loginIDLimiter, "login-id:"+strings.ToLower(login), true) {
			return
		}
	}
	u, err := s.db.GetUserByLogin(r.Context(), body.Username)
	storedHash := ""
	if err == nil && u != nil {
		storedHash = u.PasswordHash
	}
	if !verifyPasswordOrDummy(body.Password, storedHash) || err != nil || u == nil {
		writeJSONError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	if u.SuspendedAt != nil {
		writeJSONError(w, http.StatusForbidden, frozenAccountMessage)
		return
	}
	if s.cfg.RequireVerifiedEmail && !u.IsEmailVerified() {
		writeJSONError(w, http.StatusForbidden, "email verification required before signing in")
		return
	}
	name := strings.TrimSpace(body.TokenName)
	if name == "" {
		name = "furl-cli"
	}
	plain, prefix, hash := NewAPIToken()
	if _, err := s.db.CreateAPIToken(r.Context(), db.APIToken{
		UserID:      u.ID,
		Name:        name,
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not mint token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token":  plain,
		"handle": u.Handle,
	})
}

func (s *Server) handleAPIDeviceStart(w http.ResponseWriter, r *http.Request) {
	if !s.checkRateLimit(w, r, s.deviceStartLimiter, "device-ip:"+clientIP(r), true) {
		return
	}
	secret, hash, userCode := NewDeviceCodes()
	exp := time.Now().UTC().Add(10 * time.Minute)
	if err := s.db.CreateDeviceCode(r.Context(), hash, userCode, exp); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not start device login")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":               secret,
		"user_code":                 userCode,
		"verification_uri":          s.baseURL(r) + "/device",
		"verification_uri_complete": s.baseURL(r) + "/device?code=" + url.QueryEscape(userCode),
		"expires_in":                600,
		"interval":                  2,
	})
}

func (s *Server) handleAPIDevicePoll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceCode string `json:"device_code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || strings.TrimSpace(body.DeviceCode) == "" {
		writeJSONError(w, http.StatusBadRequest, "device_code is required")
		return
	}
	userID, approved, err := s.db.ConsumeApprovedDeviceCode(r.Context(), HashToken(strings.TrimSpace(body.DeviceCode)))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSONError(w, http.StatusGone, "device code expired or unknown")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "device poll failed")
		return
	}
	if !approved {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "authorization_pending"})
		return
	}
	u, err := s.db.GetUserByID(r.Context(), userID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "user lookup failed")
		return
	}
	if u.SuspendedAt != nil {
		writeJSONError(w, http.StatusForbidden, frozenAccountMessage)
		return
	}
	plain, prefix, hash := NewAPIToken()
	if _, err := s.db.CreateAPIToken(r.Context(), db.APIToken{
		UserID:      u.ID,
		Name:        "furl-cli (device)",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not mint token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "approved",
		"token":  plain,
		"handle": u.Handle,
	})
}

func (s *Server) handleDevicePage(w http.ResponseWriter, r *http.Request) {
	code := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("code")))
	u := userFromContext(r.Context())
	if u == nil {
		next := "/device"
		if code != "" {
			next = "/device?code=" + url.QueryEscape(code)
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(next), http.StatusSeeOther)
		return
	}
	s.render(w, r, "device.html", map[string]any{
		"Title":     "Authorize CLI · furl hub",
		"User":      u,
		"Code":      code,
		"Prefilled": code != "",
	})
}

func (s *Server) handleDeviceApprove(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/device", http.StatusSeeOther)
		return
	}
	if u.SuspendedAt != nil {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "device.html", map[string]any{
			"Title": "Authorize CLI · furl hub",
			"User":  u,
			"Error": frozenAccountMessage,
		})
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.FormValue("code")))
	if err := s.db.ApproveDeviceCode(r.Context(), code, u.ID); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "device.html", map[string]any{
			"Title": "Authorize CLI · furl hub",
			"User":  u,
			"Code":  code,
			"Error": "Invalid or expired device code. Check your terminal and try again.",
		})
		return
	}
	s.render(w, r, "device.html", map[string]any{
		"Title":    "CLI Authorized · furl hub",
		"User":     u,
		"Approved": true,
	})
}

func safeNextPath(next string) string {
	next = strings.TrimSpace(next)
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsRune(next, '\\') {
		return "/"
	}
	for _, r := range next {
		if r < 0x20 || r == 0x7f {
			return "/"
		}
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return next
}
