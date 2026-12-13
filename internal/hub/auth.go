package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
)

const (
	sessionCookieName    = "furl_hub_session"
	oauthStateCookieName = "furl_hub_oauth_state"
	sessionLifetime      = 30 * 24 * time.Hour
)

type ctxKeyUser struct{}

func userFromContext(ctx context.Context) *db.User {
	u, _ := ctx.Value(ctxKeyUser{}).(*db.User)
	return u
}

// authenticate resolves the authenticated user from either an Authorization:
// Bearer <token> header (for CLI/API) or the session cookie (for browser).
func (s *Server) authenticate(r *http.Request) (*db.User, bool) {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); authz != "" {
		if strings.HasPrefix(strings.ToLower(authz), "bearer ") {
			tok := strings.TrimSpace(authz[7:])
			if tok != "" {
				u, _, err := s.db.AuthenticateAPIToken(r.Context(), HashToken(tok))
				if err == nil {
					return u, true
				}
			}
		}
		return nil, false
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return nil, false
	}
	u, err := s.db.GetUserBySessionHash(r.Context(), HashToken(c.Value))
	if err != nil {
		return nil, false
	}
	return u, false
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
		Secure:   s.secureCookies,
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
		Secure:   s.secureCookies,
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

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if u := userFromContext(r.Context()); u != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "login.html", map[string]any{
		"Title":         "Sign in · hub.furl.sh",
		"Next":          safeNextPath(r.URL.Query().Get("next")),
		"GitHubEnabled": s.githubEnabled(),
		"InviteOnly":    s.cfg.InviteOnly,
	})
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	login := strings.TrimSpace(r.FormValue("username"))
	pw := r.FormValue("password")
	next := safeNextPath(r.FormValue("next"))

	u, err := s.db.GetUserByLogin(r.Context(), login)
	if err != nil || !VerifyPassword(pw, u.PasswordHash) {
		w.WriteHeader(http.StatusUnauthorized)
		s.render(w, r, "login.html", map[string]any{
			"Title":         "Sign in · hub.furl.sh",
			"Error":         "Invalid username/email or password.",
			"Username":      login,
			"Next":          next,
			"GitHubEnabled": s.githubEnabled(),
			"InviteOnly":    s.cfg.InviteOnly,
		})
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

func (s *Server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	if u := userFromContext(r.Context()); u != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	invite := strings.TrimSpace(r.URL.Query().Get("invite"))
	s.render(w, r, "register.html", map[string]any{
		"Title":         "Create account · hub.furl.sh",
		"Invite":        invite,
		"InviteOnly":    s.cfg.InviteOnly,
		"BootstrapOpen": s.isBootstrapOpen(r.Context()),
		"GitHubEnabled": s.githubEnabled(),
	})
}

func (s *Server) handleRegisterSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	handle := strings.TrimSpace(r.FormValue("handle"))
	email := strings.TrimSpace(r.FormValue("email"))
	displayName := strings.TrimSpace(r.FormValue("display_name"))
	pw := r.FormValue("password")
	invite := strings.TrimSpace(r.FormValue("invite"))
	bootstrapOpen := s.isBootstrapOpen(r.Context())

	renderErr := func(status int, msg string) {
		w.WriteHeader(status)
		s.render(w, r, "register.html", map[string]any{
			"Title":         "Create account · hub.furl.sh",
			"Error":         msg,
			"Handle":        handle,
			"Email":         email,
			"DisplayName":   displayName,
			"Invite":        invite,
			"InviteOnly":    s.cfg.InviteOnly,
			"BootstrapOpen": s.isBootstrapOpen(r.Context()),
			"GitHubEnabled": s.githubEnabled(),
		})
	}

	if err := db.ValidateHandle(handle); err != nil {
		renderErr(http.StatusBadRequest, "Handle must be 2–39 letters, numbers, '-' or '_' and not a reserved word.")
		return
	}
	// First-user bootstrap: when the users table is empty and the supplied
	// email is in HUB_ADMIN_EMAILS, allow creating the initial admin account
	// without an invite code (atomically enforced inside CreateUser tx so
	// unverified emails can never spoof admin after the first user exists).
	useBootstrap := bootstrapOpen && invite == "" && s.isAdminEmail(email)
	if s.cfg.InviteOnly && invite == "" && !useBootstrap {
		renderErr(http.StatusForbidden, "hub.furl.sh is currently invite-only. Please enter a valid invite code.")
		return
	}
	pwHash, err := HashPassword(pw)
	if err != nil {
		renderErr(http.StatusBadRequest, err.Error())
		return
	}
	u, err := s.db.CreateUser(r.Context(), db.CreateUserParams{
		Handle:              handle,
		Email:               email,
		DisplayName:         displayName,
		PasswordHash:        pwHash,
		BootstrapFirstAdmin: useBootstrap,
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
	if err := s.setSessionCookie(w, r, u.ID); err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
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
		Secure:   s.secureCookies,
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
		Secure:   s.secureCookies,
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
		if ghIsAdmin && !u.IsAdmin {
			_ = s.db.SetUserAdmin(r.Context(), u.ID, true)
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

	// 3. New user registration via GitHub (verified HUB_ADMIN_EMAILS bypass invite gate).
	if s.cfg.InviteOnly && strings.TrimSpace(st.Invite) == "" && !ghIsAdmin {
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "register.html", map[string]any{
			"Title":         "Invite required · hub.furl.sh",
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
	ghID := ghUser.ID
	u, err := s.db.CreateUser(r.Context(), db.CreateUserParams{
		Handle:      handle,
		Email:       ghUser.Email,
		DisplayName: ghUser.Name,
		AvatarURL:   ghUser.AvatarURL,
		GitHubID:    &ghID,
		GitHubLogin: ghUser.Login,
		IsAdmin:     ghIsAdmin,
		InviteCode:  st.Invite,
	})
	if err != nil {
		msg := "Could not create account from GitHub."
		if errors.Is(err, db.ErrInvalidInvite) {
			msg = "That invite code is invalid, expired, or exhausted."
		}
		w.WriteHeader(http.StatusForbidden)
		s.render(w, r, "register.html", map[string]any{
			"Title":         "Create account · hub.furl.sh",
			"Error":         msg,
			"Invite":        st.Invite,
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
	writeJSON(w, http.StatusOK, map[string]any{
		"id":           u.ID,
		"handle":       u.Handle,
		"display_name": u.DisplayName,
		"is_admin":     u.IsAdmin,
	})
}

func (s *Server) handleAPIPasswordLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username  string `json:"username"`
		Password  string `json:"password"`
		TokenName string `json:"token_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	u, err := s.db.GetUserByLogin(r.Context(), body.Username)
	if err != nil || !VerifyPassword(body.Password, u.PasswordHash) {
		writeJSONError(w, http.StatusUnauthorized, "invalid username or password")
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
	secret, hash, userCode := NewDeviceCodes()
	exp := time.Now().UTC().Add(10 * time.Minute)
	if err := s.db.CreateDeviceCode(r.Context(), hash, userCode, exp); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not start device login")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":      secret,
		"user_code":        userCode,
		"verification_uri": s.baseURL(r) + "/device",
		"expires_in":       600,
		"interval":         2,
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
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/device", http.StatusSeeOther)
		return
	}
	s.render(w, r, "device.html", map[string]any{
		"Title": "Authorize CLI · hub.furl.sh",
		"User":  u,
		"Code":  strings.TrimSpace(r.URL.Query().Get("code")),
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
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.FormValue("code")))
	if err := s.db.ApproveDeviceCode(r.Context(), code, u.ID); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		s.render(w, r, "device.html", map[string]any{
			"Title": "Authorize CLI · hub.furl.sh",
			"User":  u,
			"Code":  code,
			"Error": "Invalid or expired device code. Check your terminal and try again.",
		})
		return
	}
	s.render(w, r, "device.html", map[string]any{
		"Title":    "CLI Authorized · hub.furl.sh",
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
