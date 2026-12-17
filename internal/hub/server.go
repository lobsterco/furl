// Package hub implements the hub.furl.sh control plane, auth server,
// direct-to-blob Remote Protocol API, and web UI.
package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static/*
var staticEmbedFS embed.FS

// Config configures a furl Hub server.
type Config struct {
	DB                   *db.Store
	ManagedStore         store.Store
	Logger               *slog.Logger // optional; defaults to slog.Default()
	BaseURL              string       // e.g. "https://hub.furl.sh" (inferred from request when empty)
	SecretKey            []byte
	InviteOnly           bool
	PrivateAlpha         bool // when true, require login for all web pages (even public repos)
	RequireVerifiedEmail bool
	AdminEmails          []string
	Mailer               Mailer
	GitHubClientID       string
	GitHubClientSecret   string
	SlackClientID        string
	SlackClientSecret    string
	SlackOAuthEndpoint   string // optional test override; defaults to https://slack.com
	DevAuth              bool   // LOCAL DEV ONLY: one-click login & on-the-fly user creation (blocked in prod)
	EnableDuckDB         bool   // experimental opt-in: show in-browser DuckDB-WASM SQL panel on tabular blobs (default false)
	// WebhookURLValidator and WebhookHTTPClient are optional test hooks for
	// exercising outbound webhooks against local httptest servers. When nil,
	// production uses validateExternalHTTPSURL and newSafeHTTPClient (strict
	// SSRF protection). Never set these in production wiring.
	WebhookURLValidator func(string) error
	WebhookHTTPClient   *http.Client
	// LinearAPIEndpoint and LinearHTTPClient are optional test hooks for the
	// Linear integration. Production defaults to https://api.linear.app/graphql
	// and newSafeHTTPClient(8*time.Second).
	LinearAPIEndpoint string
	LinearHTTPClient  *http.Client
	// GitHubAPIBaseURL is an optional test hook for GitHub Actions
	// repository_dispatch integrations. Production defaults to
	// https://api.github.com.
	GitHubAPIBaseURL string
}

// Server serves both the hub.furl.sh web UI and the /api/v1 remote protocol.
type Server struct {
	cfg           Config
	logger        *slog.Logger
	db            *db.Store
	managedStore  store.Store
	mailer        Mailer
	secretKey     []byte
	secureCookies bool
	adminEmails   map[string]struct{}
	staticFS      fs.FS
	assetVersion  string
	templates     map[string]*template.Template
	mux           *http.ServeMux
	shareLimiter  *shareRateLimiter
	objCache      *byteLRU
	compareCache  *compareLRU
	metaCache     *repoMetaLRU

	backfillSem      chan struct{}
	backfillInFlight sync.Map
	backfillWG       sync.WaitGroup

	loginIPLimiter      *rateLimiter
	loginIDLimiter      *rateLimiter
	registerIPLimiter   *rateLimiter
	emailRequestLimiter *rateLimiter
	deviceStartLimiter  *rateLimiter
}

// New constructs a Hub Server.
func New(cfg Config) (*Server, error) {
	if cfg.DB == nil {
		return nil, errors.New("hub: Config.DB is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.DevAuth {
		baseLower := strings.ToLower(strings.TrimSpace(cfg.BaseURL))
		if os.Getenv("K_SERVICE") != "" || strings.Contains(baseLower, "furl.sh") {
			return nil, errors.New("hub: DevAuth cannot be enabled in production")
		}
	}
	secret := cfg.SecretKey
	if len(secret) < 16 {
		if os.Getenv("K_SERVICE") != "" {
			return nil, errors.New("hub: HUB_SECRET_KEY must be at least 16 bytes when running on Cloud Run (K_SERVICE is set)")
		}
		log.Printf("hub: WARNING: HUB_SECRET_KEY is missing or shorter than 16 bytes; generating an ephemeral key (unsafe for production, sessions/signed tokens will not survive restarts)")
		secret = make([]byte, 32)
		_, _ = rand.Read(secret)
	}
	marketingURL := strings.TrimRight(strings.TrimSpace(os.Getenv("HUB_MARKETING_URL")), "/")
	if marketingURL == "" {
		marketingURL = "https://furl.sh"
	}
	funcs := template.FuncMap{
		"year":         func() int { return time.Now().UTC().Year() },
		"marketingURL": func() string { return marketingURL },
		"formatBytes":  formatBytes,
		"formatParams": formatParamCount,
		"add":          func(a, b int) int { return a + b },
		"shortHash":    shortHash,
		"shortRef": func(ref string) string {
			if len(ref) == 64 {
				isHex := true
				for i := 0; i < len(ref); i++ {
					c := ref[i]
					if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
						isHex = false
						break
					}
				}
				if isHex {
					return shortHash(ref)
				}
			}
			return ref
		},
		"timeAgo":          timeAgo,
		"pathEscape":       url.PathEscape,
		"pathSegments":     escapePathSegments,
		"safeHTTPURL":      safeHTTPURL,
		"githubRepoSlug":   githubRepoSlugFromTargetURL,
		"renderMentions":   renderMentionsHTML,
		"renderMarkdown":   renderMarkdownHTML,
		"autolinkText":     autolinkLinearPlain,
		"autolinkHTML":     autolinkLinearHTML,
		"renderDiffQuote":  renderDiffQuote,
		"join":             strings.Join,
		"hasPrefix":        strings.HasPrefix,
		"isEmail":          isValidEmail,
		"commentPermalink": commentDiffPermalink,
		"inlineCommentsAt": func(f WebDiffFile, key string) []db.PRComment {
			if f.InlineComments == nil {
				return nil
			}
			return f.InlineComments[key]
		},
		"inlineCommentsForLine": inlineCommentsForLine,
		"lineCommentIDs":        lineCommentIDs,
		"rowCommentIDs":         rowCommentIDs,
		"commentPreview":        commentPreview,
		"diffTableData": func(f WebDiffFile, hunks []WebDiffHunk, user *db.User, isAdmin bool, prBackURL string, secKey string, secTitle string, linear ...*db.RepoLinearIntegration) map[string]any {
			var linearCfg *db.RepoLinearIntegration
			if len(linear) > 0 {
				linearCfg = linear[0]
			}
			return map[string]any{
				"File":       f,
				"Hunks":      hunks,
				"CanComment": user != nil,
				"User":       user,
				"IsAdmin":    isAdmin,
				"PRBackURL":  prBackURL,
				"SecKey":     secKey,
				"SecTitle":   secTitle,
				"Linear":     linearCfg,
			}
		},
		"lineClass": func(line string) string {
			if strings.HasPrefix(line, "+") {
				return "diff-add"
			}
			if strings.HasPrefix(line, "-") {
				return "diff-del"
			}
			return "diff-ctx"
		},
		"rowClass": func(row []string) string {
			if len(row) == 0 {
				return ""
			}
			switch row[0] {
			case "+":
				return "diff-row-add"
			case "-":
				return "diff-row-del"
			case "~":
				return "diff-row-mod"
			default:
				return ""
			}
		},
		"kvOpClass": func(op string) string {
			switch strings.ToLower(op) {
			case "add", "+":
				return "diff-row-add"
			case "del", "delete", "remove", "-":
				return "diff-row-del"
			case "mod", "change", "update", "~":
				return "diff-row-mod"
			default:
				return ""
			}
		},
		"colClass": func(col string) string {
			if strings.HasPrefix(col, "+ ") {
				return "diff-col-add"
			}
			if strings.HasPrefix(col, "- ") {
				return "diff-col-del"
			}
			return ""
		},
		"commitMeta": sortedCommitMeta,
		"jsonStrings": func(v []string) string {
			if v == nil {
				v = []string{}
			}
			b, err := json.Marshal(v)
			if err != nil {
				return "[]"
			}
			return string(b)
		},
		"checkPatternMatchCount": func(pattern string, known []string) int {
			return countMatchingCheckContexts(pattern, known)
		},
		"isNegatedPattern": func(p string) bool {
			return strings.HasPrefix(p, "!")
		},
		"commitMetaJSON": func(m map[string]string) string {
			kvs := sortedCommitMeta(m)
			if len(kvs) == 0 {
				return "[]"
			}
			b, err := json.Marshal(kvs)
			if err != nil {
				return "[]"
			}
			return string(b)
		},
		"dict": func(kv ...any) map[string]any {
			m := make(map[string]any, len(kv)/2)
			for i := 0; i+1 < len(kv); i += 2 {
				if k, ok := kv[i].(string); ok {
					m[k] = kv[i+1]
				}
			}
			return m
		},
	}

	pageFiles := []string{
		"home.html",
		"explore.html",
		"login.html",
		"register.html",
		"verify_email.html",
		"magic_login.html",
		"forgot_password.html",
		"reset_password.html",
		"device.html",
		"new_repo.html",
		"repo.html",
		"blob.html",
		"commits.html",
		"pulls.html",
		"pull_new.html",
		"pull_detail.html",
		"pull_file.html",
		"compare.html",
		"repo_settings.html",
		"repo_branches.html",
		"tokens.html",
		"account_keys.html",
		"admin_invites.html",
		"shared_diff.html",
	}
	pages := make(map[string]*template.Template, len(pageFiles))
	for _, pf := range pageFiles {
		files := []string{"templates/layout.html", "templates/repo_header.html", "templates/explore_directory.html", "templates/" + pf}
		if pf == "pull_detail.html" || pf == "pull_file.html" {
			files = append(files, "templates/diff_text_table.html")
		}
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templatesFS, files...)
		if err != nil {
			return nil, fmt.Errorf("hub: parse template %s: %w", pf, err)
		}
		pages[pf] = t
	}

	adminEmails := make(map[string]struct{}, len(cfg.AdminEmails))
	for _, em := range cfg.AdminEmails {
		if norm := strings.ToLower(strings.TrimSpace(em)); norm != "" {
			adminEmails[norm] = struct{}{}
		}
	}

	mailer := cfg.Mailer
	if mailer == nil {
		mailer = LogMailer{}
	}

	staticSub, err := fs.Sub(staticEmbedFS, "static")
	if err != nil {
		return nil, fmt.Errorf("hub: static fs: %w", err)
	}
	assetHasher := sha256.New()
	for _, assetName := range []string{"hub.css", "hub.js", "htmx.min.js", "theme.js"} {
		if b, rerr := fs.ReadFile(staticSub, assetName); rerr == nil {
			_, _ = assetHasher.Write([]byte(assetName))
			_, _ = assetHasher.Write(b)
		}
	}
	assetVersion := hex.EncodeToString(assetHasher.Sum(nil)[:6])

	s := &Server{
		cfg:                 cfg,
		logger:              cfg.Logger,
		db:                  cfg.DB,
		managedStore:        cfg.ManagedStore,
		mailer:              mailer,
		secretKey:           secret,
		secureCookies:       strings.HasPrefix(strings.ToLower(cfg.BaseURL), "https://"),
		adminEmails:         adminEmails,
		staticFS:            staticSub,
		assetVersion:        assetVersion,
		templates:           pages,
		mux:                 http.NewServeMux(),
		shareLimiter:        newShareRateLimiter(20, time.Hour),
		objCache:            newByteLRU(hubObjCacheMaxBytes, hubObjCacheMaxItems),
		compareCache:        newCompareLRU(hubCompareCacheMaxItems, hubCompareCacheMaxBytes),
		metaCache:           newRepoMetaLRU(hubMetaCacheMaxItems),
		backfillSem:         make(chan struct{}, 8),
		loginIPLimiter:      newRateLimiter(15, time.Minute),
		loginIDLimiter:      newRateLimiter(10, time.Minute),
		registerIPLimiter:   newRateLimiter(10, time.Minute),
		emailRequestLimiter: newRateLimiter(10, time.Minute),
		deviceStartLimiter:  newRateLimiter(15, time.Minute),
	}
	s.routes()
	return s, nil
}

// enqueueBackfill schedules a bounded, best-effort self-healing sidecar write
// on managed repositories only. BYOBS repositories are strictly read-only and
// never receive Hub writes. Concurrent requests for the same sidecar dedupe to
// one in-flight job; when all backfill slots are busy the job is dropped.
func (s *Server) enqueueBackfill(rp *db.Repo, key string, fn func(context.Context, store.Store)) {
	if s == nil || rp == nil || rp.StorageMode != "managed" || s.managedStore == nil || fn == nil {
		return
	}
	dedupeKey := rp.ID + "/" + key
	if _, loaded := s.backfillInFlight.LoadOrStore(dedupeKey, struct{}{}); loaded {
		return
	}
	select {
	case s.backfillSem <- struct{}{}:
	default:
		s.backfillInFlight.Delete(dedupeKey)
		return
	}
	s.backfillWG.Add(1)
	go func() {
		defer s.backfillWG.Done()
		defer func() { <-s.backfillSem }()
		defer s.backfillInFlight.Delete(dedupeKey)
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rawStore, err := store.SubStore(s.managedStore, rp.StoragePrefix)
		if err != nil {
			return
		}
		fn(bgCtx, rawStore)
	}()
}

// WaitBackfills blocks until every in-flight self-healing backfill completes.
func (s *Server) WaitBackfills() {
	if s == nil {
		return
	}
	s.backfillWG.Wait()
}

// EnsureBootstrapAdmin creates the initial admin user when the users table is
// empty and handle+password are supplied (e.g., via HUB_ADMIN_HANDLE/PASSWORD).
func (s *Server) EnsureBootstrapAdmin(ctx context.Context, handle, email, password string) (bool, error) {
	handle = strings.TrimSpace(handle)
	if handle == "" || password == "" {
		return false, nil
	}
	n, err := s.db.CountUsers(ctx)
	if err != nil || n > 0 {
		return false, err
	}
	pwHash, err := HashPassword(password)
	if err != nil {
		return false, err
	}
	// EnsureBootstrapAdmin creates the initial admin user when the users table is
	// empty and handle+password are supplied (e.g., via HUB_ADMIN_HANDLE/PASSWORD).
	_, err = s.db.CreateUser(ctx, db.CreateUserParams{
		Handle:        handle,
		Email:         email,
		EmailVerified: true,
		DisplayName:   handle,
		PasswordHash:  pwHash,
		IsAdmin:       true,
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Server) secureRequest(r *http.Request) bool {
	return s.secureCookies || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.BaseURL != "" {
		return strings.TrimRight(s.cfg.BaseURL, "/")
	}
	scheme := "http"
	if s.secureRequest(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// isNoStorePath covers auth, token, and admin routes whose responses must never
// be cached by browsers or intermediary proxies.
func isNoStorePath(p string) bool {
	switch p {
	case "/login", "/register", "/reset-password", "/forgot-password", "/verify-email", "/device":
		return true
	}
	for _, prefix := range []string{"/auth/", "/api/v1/auth/", "/api/v1/whoami", "/api/v1/tokens", "/verify-email/", "/settings/tokens", "/settings/keys", "/api/v1/user/keys", "/admin/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// ServeHTTP wraps request dispatch with panic recovery and structured access
// logging.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	newAccessLogHandler(withHubSecurityHeaders(http.HandlerFunc(s.serveHTTP), s.cfg.EnableDuckDB), logger).ServeHTTP(w, r)
}

// serveHTTP applies baseline security headers, resolves the authenticated user,
// and enforces same-origin CSRF protection for all cookie-authenticated
// state-mutating requests (both HTML forms and /api/v1/* routes).
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	if s.secureRequest(r) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	if isNoStorePath(r.URL.Path) {
		w.Header().Set("Cache-Control", "no-store")
	}

	u, apiTok := s.authenticate(r)
	if u != nil {
		if info := requestLogInfoFromContext(r.Context()); info != nil {
			info.user = u.Handle
		}
		if apiTok != nil {
			scope := strings.ToLower(strings.TrimSpace(apiTok.Scopes))
			isRestricted := apiTok.RepoID != "" || (scope != "" && scope != "repo:write")
			if isRestricted {
				// Restricted API tokens (repo-scoped, repo:read, or ci) may never
				// access web UI/form routes (e.g. /settings/tokens, /device, /new, /admin/*).
				if !strings.HasPrefix(r.URL.Path, "/api/") {
					http.Error(w, "restricted API tokens cannot access web UI routes", http.StatusForbidden)
					return
				}
				if apiTok.RepoID != "" && !repoScopedTokenPathAllowed(r.Method, r.URL.Path) {
					writeJSONError(w, http.StatusForbidden, "repo-scoped token cannot access this endpoint")
					return
				}
			}
		}
		if apiTok == nil && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !s.verifySameOrigin(r) {
				if strings.HasPrefix(r.URL.Path, "/api/") {
					writeJSONError(w, http.StatusForbidden, "cross-origin cookie request rejected")
				} else {
					http.Error(w, "invalid origin", http.StatusForbidden)
				}
				return
			}
		}
		ctx := context.WithValue(r.Context(), ctxKeyUser{}, u)
		if apiTok != nil {
			ctx = context.WithValue(ctx, ctxKeyToken{}, apiTok)
		}
		r = r.WithContext(ctx)
	}
	// /og/ cards and /badge/ SVGs are dispatched here instead of via ServeMux
	// because their multi-segment paths overlap /{owner}/{repo}/... web routes.
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if strings.HasPrefix(r.URL.Path, "/og/") {
			s.serveOGPath(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/badge/") {
			s.serveBadgePath(w, r)
			return
		}
	}
	if r.Method == http.MethodPost {
		if rest, ok := strings.CutPrefix(r.URL.Path, "/admin/users/"); ok {
			if id, ok := strings.CutSuffix(rest, "/delete"); ok && id != "" && !strings.Contains(id, "/") {
				r.SetPathValue("id", id)
				s.handleAdminUserDelete(w, r)
				return
			}
		}
		if rest, ok := strings.CutPrefix(r.URL.Path, "/settings/keys/"); ok {
			if id, ok := strings.CutSuffix(rest, "/delete"); ok && id != "" && !strings.Contains(id, "/") {
				r.SetPathValue("id", id)
				s.handleSSHKeyDelete(w, r)
				return
			}
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	// Static assets & favicons (use exact /static/{file} so ServeMux precedence beats /{owner}/{repo})
	s.mux.HandleFunc("GET /static/{file}", s.handleStaticAsset)
	s.mux.HandleFunc("GET /favicon.ico", s.serveStaticFile("favicon.ico", "image/x-icon"))
	s.mux.HandleFunc("GET /apple-touch-icon.png", s.serveStaticFile("apple-touch-icon.png", "image/png"))

	// Health
	s.mux.HandleFunc("GET /health", s.handleHealthz)
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)

	// Auth (web)
	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("POST /login", s.handleLoginSubmit)
	s.mux.HandleFunc("GET /register", s.handleRegisterPage)
	s.mux.HandleFunc("POST /register", s.handleRegisterSubmit)
	s.mux.HandleFunc("POST /waitlist", s.handleWaitlistSubmit)
	s.mux.HandleFunc("GET /verify-email", s.handleVerifyEmailPage)
	s.mux.HandleFunc("POST /verify-email", s.handleVerifyEmailSubmit)
	s.mux.HandleFunc("POST /verify-email/resend", s.handleResendVerifyEmail)
	s.mux.HandleFunc("GET /auth/magic", s.handleMagicLoginPage)
	s.mux.HandleFunc("POST /auth/magic", s.handleMagicLoginSubmit)
	s.mux.HandleFunc("POST /auth/magic/request", s.handleMagicLoginRequest)
	s.mux.HandleFunc("GET /forgot-password", s.handleForgotPasswordPage)
	s.mux.HandleFunc("POST /forgot-password", s.handleForgotPasswordSubmit)
	s.mux.HandleFunc("GET /reset-password", s.handleResetPasswordPage)
	s.mux.HandleFunc("POST /reset-password", s.handleResetPasswordSubmit)
	s.mux.HandleFunc("GET /invite/{code}", s.handleInviteRedirect)
	s.mux.HandleFunc("POST /logout", s.handleLogout)
	s.mux.HandleFunc("GET /auth/github", s.handleGitHubStart)
	s.mux.HandleFunc("GET /auth/github/callback", s.handleGitHubCallback)
	s.mux.HandleFunc("GET /auth/slack/start", s.handleSlackOAuthStart)
	s.mux.HandleFunc("GET /auth/slack/callback", s.handleSlackOAuthCallback)
	if s.cfg.DevAuth {
		s.mux.HandleFunc("POST /auth/dev-login", s.handleDevLogin)
	}
	s.mux.HandleFunc("GET /device", s.handleDevicePage)
	s.mux.HandleFunc("POST /device", s.handleDeviceApprove)

	// Zero-signup shared diffs, oEmbed discovery, and dynamic OG/badge cards
	s.mux.HandleFunc("POST /api/v1/diffs/share", s.handleAPIShareDiff)
	s.mux.HandleFunc("GET /d/{shortID}", s.handleSharedDiffPage)
	s.mux.HandleFunc("GET /d/{shortID}/asset/{name}", s.handleSharedDiffAsset)
	s.mux.HandleFunc("GET /oembed", s.handleOEmbed)

	// Auth & Repo JSON API
	s.mux.HandleFunc("GET /api/v1/whoami", s.handleAPIWhoami)
	s.mux.HandleFunc("GET /api/v1/tokens", s.handleAPIListTokens)
	s.mux.HandleFunc("POST /api/v1/tokens", s.handleAPICreateToken)
	s.mux.HandleFunc("DELETE /api/v1/tokens/{id}", s.handleAPIRevokeToken)
	s.mux.HandleFunc("POST /api/v1/auth/login", s.handleAPIPasswordLogin)
	s.mux.HandleFunc("POST /api/v1/auth/device/start", s.handleAPIDeviceStart)
	s.mux.HandleFunc("POST /api/v1/auth/device/poll", s.handleAPIDevicePoll)
	s.mux.HandleFunc("GET /api/v1/user/keys", s.handleAPIListUserKeys)
	s.mux.HandleFunc("POST /api/v1/user/keys", s.handleAPIAddUserKey)
	s.mux.HandleFunc("DELETE /api/v1/user/keys/{id}", s.handleAPIDeleteUserKey)
	s.mux.HandleFunc("GET /api/v1/repos", s.handleAPIListRepos)
	s.mux.HandleFunc("POST /api/v1/repos", s.handleAPICreateRepo)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}", s.handleAPIGetRepo)
	s.mux.HandleFunc("PATCH /api/v1/repos/{owner}/{repo}", s.handleAPIPatchRepo)
	s.mux.HandleFunc("DELETE /api/v1/repos/{owner}/{repo}", s.handleAPIDeleteRepo)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/branches", s.handleAPIListBranches)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/branches", s.handleAPICreateBranch)
	s.mux.HandleFunc("DELETE /api/v1/repos/{owner}/{repo}/branches/{name...}", s.handleAPIDeleteBranch)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/files", s.handleAPIRepoFiles)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/preflight", s.handleAPIPreflightPush)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/objects/sign-get", s.handleAPISignGet)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/objects/sign-put", s.handleAPISignPut)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/objects/sign-batch", s.handleAPISignBatch)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/objects/blob", s.handleAPIBlob)
	s.mux.HandleFunc("PUT /api/v1/repos/{owner}/{repo}/objects/blob", s.handleAPIBlob)
	s.mux.HandleFunc("PUT /api/v1/repos/{owner}/{repo}/objects/cas/{key...}", s.handleAPIObjectCAS)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/objects", s.handleAPIListObjects)
	s.mux.HandleFunc("DELETE /api/v1/repos/{owner}/{repo}/objects/{key...}", s.handleAPIDeleteObject)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/refs/{ref...}", s.handleAPIGetRef)
	s.mux.HandleFunc("PUT /api/v1/repos/{owner}/{repo}/refs/{ref...}", s.handleAPIPutRef)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/statuses/{snapshot}", s.handleAPIPostStatus)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/statuses/{snapshot}", s.handleAPIListStatuses)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/integrations", s.handleAPIListIntegrations)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/integrations", s.handleAPICreateIntegration)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/integrations/slack/oauth/start", s.handleAPISlackOAuthStart)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/integrations/slack/oauth/poll/{flowID}", s.handleAPISlackOAuthPoll)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/integrations/linear", s.handleAPIGetLinear)
	s.mux.HandleFunc("PUT /api/v1/repos/{owner}/{repo}/integrations/linear", s.handleAPIUpsertLinear)
	s.mux.HandleFunc("DELETE /api/v1/repos/{owner}/{repo}/integrations/linear", s.handleAPIDeleteLinear)
	s.mux.HandleFunc("PATCH /api/v1/repos/{owner}/{repo}/integrations/{id}", s.handleAPIToggleIntegration)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/integrations/{id}/test", s.handleAPITestIntegration)
	s.mux.HandleFunc("DELETE /api/v1/repos/{owner}/{repo}/integrations/{id}", s.handleAPIDeleteIntegration)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/pulls", s.handleAPICreatePull)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/pulls", s.handleAPIListPulls)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/pulls/{number}", s.handleAPIGetPull)
	s.mux.HandleFunc("PATCH /api/v1/repos/{owner}/{repo}/pulls/{number}", s.handleAPIPatchPull)
	s.mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/pulls/{number}/reviews", s.handleAPIListPullReviews)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/pulls/{number}/reviews", s.handleAPIAddPullReview)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/pulls/{number}/comments", s.handleAPIAddPullComment)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/pulls/{number}/merge", s.handleAPIMergePull)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/pulls/{number}/close", s.handleAPIClosePull)
	s.mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/pulls/{number}/reopen", s.handleAPIReopenPull)

	// Web UI — Dashboard, Tokens, Invites, Repo creation
	s.mux.HandleFunc("POST /markdown/preview", s.handleMarkdownPreview)
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /explore", s.handleExplore)
	s.mux.HandleFunc("GET /new", s.handleNewRepoPage)
	s.mux.HandleFunc("POST /new", s.handleNewRepoSubmit)
	s.mux.HandleFunc("GET /settings/tokens", s.handleTokensPage)
	s.mux.HandleFunc("POST /settings/tokens", s.handleTokenCreate)
	s.mux.HandleFunc("POST /settings/tokens/{id}/revoke", s.handleTokenRevoke)
	s.mux.HandleFunc("GET /settings/keys", s.handleSSHKeysPage)
	s.mux.HandleFunc("POST /settings/keys", s.handleSSHKeyCreate)
	// POST /settings/keys/{id}/delete is dispatched in ServeHTTP because its
	// pattern conflicts with POST /{owner}/{repo}/branches/delete in ServeMux.
	s.mux.HandleFunc("GET /admin/invites", s.handleAdminInvitesPage)
	s.mux.HandleFunc("POST /admin/invites", s.handleAdminInviteCreate)
	s.mux.HandleFunc("POST /admin/invites/{code}/resend", s.handleAdminInviteResend)
	s.mux.HandleFunc("POST /admin/invites/{code}/revoke", s.handleAdminInviteRevoke)
	s.mux.HandleFunc("POST /admin/waitlist/{id}/invite", s.handleAdminWaitlistInvite)
	s.mux.HandleFunc("POST /admin/waitlist/{id}/dismiss", s.handleAdminWaitlistDismiss)
	s.mux.HandleFunc("POST /admin/users/{id}/admin", s.handleAdminUserToggle)
	s.mux.HandleFunc("POST /admin/users/{id}/suspend", s.handleAdminUserSuspend)
	// POST /admin/users/{id}/delete is dispatched in ServeHTTP because its
	// pattern conflicts with POST /{owner}/{repo}/branches/delete in ServeMux.

	// Web UI — Repository pages
	s.mux.HandleFunc("GET /{owner}/{repo}", s.handleRepoTree)
	s.mux.HandleFunc("GET /{owner}/{repo}/tree/{ref}/{path...}", s.handleRepoTree)
	s.mux.HandleFunc("GET /{owner}/{repo}/tree/{ref}", s.handleRepoTree)
	s.mux.HandleFunc("GET /{owner}/{repo}/blob/{ref}/{path...}", s.handleRepoBlob)
	s.mux.HandleFunc("GET /{owner}/{repo}/raw/{ref}/{path...}", s.handleRepoRaw)
	s.mux.HandleFunc("GET /{owner}/{repo}/commits/{ref}", s.handleRepoCommits)
	s.mux.HandleFunc("GET /{owner}/{repo}/commits", s.handleRepoCommits)
	s.mux.HandleFunc("GET /{owner}/{repo}/pulls", s.handleRepoPullsList)
	s.mux.HandleFunc("GET /{owner}/{repo}/pulls/new", s.handleRepoPullNewPage)
	s.mux.HandleFunc("POST /{owner}/{repo}/pulls", s.handleRepoPullCreate)
	s.mux.HandleFunc("GET /{owner}/{repo}/pull/{number}", s.handleRepoPullDetail)
	s.mux.HandleFunc("GET /{owner}/{repo}/pull/{number}/commits/{snapshot}", s.handleRepoPullDetail)
	s.mux.HandleFunc("GET /{owner}/{repo}/pull/{number}/commits/{snapshot}/file/{path...}", s.handleRepoPullFilePage)
	s.mux.HandleFunc("GET /{owner}/{repo}/pull/{number}/file/{path...}", s.handleRepoPullFilePage)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/edit", s.handleRepoPullEdit)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/base", s.handleRepoPullBase)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/comments", s.handleRepoPullComment)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/reviews", s.handleRepoPullReview)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/comments/{commentID}/edit", s.handleRepoPullCommentEdit)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/comments/{commentID}/delete", s.handleRepoPullCommentDelete)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/merge", s.handleRepoPullMerge)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/close", s.handleRepoPullClose)
	s.mux.HandleFunc("POST /{owner}/{repo}/pull/{number}/reopen", s.handleRepoPullReopen)
	s.mux.HandleFunc("GET /{owner}/{repo}/compare/{spec...}", s.handleRepoCompare)
	s.mux.HandleFunc("POST /{owner}/{repo}/star", s.handleRepoStar)
	s.mux.HandleFunc("GET /{owner}/{repo}/branches", s.handleRepoBranchesPage)
	s.mux.HandleFunc("GET /{owner}/{repo}/settings", s.handleRepoSettingsPage)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings", s.handleRepoSettingsSave)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/rename", s.handleRepoSettingsRename)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/delete", s.handleRepoSettingsDelete)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/collaborators", s.handleRepoCollabAdd)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/collaborators/{userID}/remove", s.handleRepoCollabRemove)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/branches", s.handleRepoBranchRuleAdd)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/branches/{ruleID}/delete", s.handleRepoBranchRuleDelete)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/webhooks/{deliveryID}/replay", s.handleRepoWebhookReplay)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/integrations", s.handleRepoIntegrationCreate)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/integrations/slack/connect", s.handleRepoSlackConnect)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/integrations/{id}/test", s.handleRepoIntegrationTest)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/integrations/{id}/toggle", s.handleRepoIntegrationToggle)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/integrations/{id}/delete", s.handleRepoIntegrationDelete)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/integrations/linear", s.handleRepoLinearSave)
	s.mux.HandleFunc("POST /{owner}/{repo}/settings/integrations/linear/delete", s.handleRepoLinearDelete)
	s.mux.HandleFunc("POST /{owner}/{repo}/branches/create", s.handleRepoBranchCreate)
	s.mux.HandleFunc("POST /{owner}/{repo}/branches/delete", s.handleRepoBranchDelete)
}

func (s *Server) handleStaticAsset(w http.ResponseWriter, r *http.Request) {
	name := path.Base(strings.TrimSpace(r.PathValue("file")))
	var ct string
	switch name {
	case "hub.css":
		ct = "text/css; charset=utf-8"
	case "theme.js", "hub.js", "htmx.min.js":
		ct = "text/javascript; charset=utf-8"
	case "favicon.svg":
		ct = "image/svg+xml"
	case "favicon.ico":
		ct = "image/x-icon"
	case "favicon-32x32.png", "favicon-16x16.png", "apple-touch-icon.png":
		ct = "image/png"
	default:
		http.NotFound(w, r)
		return
	}
	s.serveStaticFile(name, ct)(w, r)
}

// safeHTTPURL returns raw trimmed if it is a valid absolute http:// or https://
// URL with a non-empty host and no ASCII control characters, otherwise "".
// Used in templates before rendering external CI target_url links so malformed
// or javascript:/data: URLs can never become clickable links.
func safeHTTPURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\r\n\t\x00") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return ""
	}
	return u.String()
}

// githubRepoSlugFromTargetURL extracts "owner/repo" from a GitHub Actions
// dispatch URL ("https://api.github.com/repos/owner/repo/dispatches"), falling
// back to targetURL if it does not match.
func githubRepoSlugFromTargetURL(targetURL string) string {
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil {
		return targetURL
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 4 && parts[0] == "repos" && parts[3] == "dispatches" && parts[1] != "" && parts[2] != "" {
		return parts[1] + "/" + parts[2]
	}
	return targetURL
}

func (s *Server) serveStaticFile(name, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(s.staticFS, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256(data)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("ETag", etag)
		if strings.HasSuffix(name, ".css") || strings.HasSuffix(name, ".js") {
			w.Header().Set("Cache-Control", "public, no-cache")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		log.Printf("hub: healthz database ping failed: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	if _, ok := data["User"]; !ok {
		data["User"] = userFromContext(r.Context())
	}
	if page == "register.html" {
		if _, ok := data["Flash"]; !ok {
			data["Flash"] = r.URL.Query().Get("msg")
		}
		if _, ok := data["Error"]; !ok {
			data["Error"] = r.URL.Query().Get("err")
		}
	}
	data["BaseURL"] = s.baseURL(r)
	data["AssetVersion"] = s.assetVersion
	if _, ok := data["PrivateAlpha"]; !ok {
		data["PrivateAlpha"] = s.cfg.PrivateAlpha
	}
	t, ok := s.templates[page]
	if !ok {
		http.Error(w, "template missing", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		log.Printf("hub: render %s: %v", page, err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

const (
	explorePageSize = 25
	maxExplorePage  = 1000
)

// parseExploreParams reads ?q=, ?sort= and ?page= from the request, defaulting
// to Most Starred and page 1 (clamping page to [1, maxExplorePage] so offset
// arithmetic never overflows int32).
func parseExploreParams(r *http.Request) (q, sortBy string, page int) {
	q = strings.TrimSpace(r.URL.Query().Get("q"))
	sortBy = "stars"
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("sort")), "active") {
		sortBy = "active"
	}
	page = 1
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 1 {
			if n > maxExplorePage {
				n = maxExplorePage
			}
			page = n
		}
	}
	return q, sortBy, page
}

func exploreURL(action, q, sortBy string, page int) string {
	v := url.Values{}
	if q != "" {
		v.Set("q", q)
	}
	if sortBy == "active" {
		v.Set("sort", "active")
	}
	if page > 1 {
		v.Set("page", strconv.Itoa(page))
	}
	if enc := v.Encode(); enc != "" {
		return action + "?" + enc
	}
	return action
}

func (s *Server) exploreDirectoryData(action, q, sortBy string, page int, repos []db.Repo, hasNext bool) map[string]any {
	return map[string]any{
		"SearchAction":  action,
		"Query":         q,
		"SortBy":        sortBy,
		"Page":          page,
		"HasPrev":       page > 1,
		"HasNext":       hasNext,
		"PrevURL":       exploreURL(action, q, sortBy, page-1),
		"NextURL":       exploreURL(action, q, sortBy, page+1),
		"SortStarsURL":  exploreURL(action, q, "stars", 1),
		"SortActiveURL": exploreURL(action, q, "active", 1),
		"PublicRepos":   repos,
	}
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if s.cfg.PrivateAlpha && u == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	base := s.baseURL(r)
	if u != nil {
		myRepos, _ := s.db.ListReposForUser(r.Context(), u.ID)
		starredRepos, _ := s.db.ListStarredRepos(r.Context(), u.ID)
		openPRs, _ := s.db.ListOpenPullRequestsForUser(r.Context(), u.ID, 50)
		prRepoSet := make(map[string]struct{}, len(openPRs))
		reviewCount, yoursCount := 0, 0
		for _, pr := range openPRs {
			prRepoSet[pr.RepoOwner+"/"+pr.RepoName] = struct{}{}
			if pr.AuthorID == u.ID {
				yoursCount++
			} else {
				reviewCount++
			}
		}
		openPRRepos := make([]string, 0, len(prRepoSet))
		for name := range prRepoSet {
			openPRRepos = append(openPRRepos, name)
		}
		slices.Sort(openPRRepos)
		s.render(w, r, "home.html", map[string]any{
			"Title":         "furl hub",
			"OGTitle":       "furl hub",
			"OGDescription": "Blob-native version control for code, datasets, and ML workspaces.",
			"OGImage":       base + "/og/home.png",
			"MyRepos":       myRepos,
			"StarredRepos":  starredRepos,
			"OpenPRs":       openPRs,
			"OpenPRRepos":   openPRRepos,
			"ReviewPRCount": reviewCount,
			"YoursPRCount":  yoursCount,
			"InviteOnly":    s.cfg.InviteOnly,
		})
		return
	}
	q, sortBy, page := parseExploreParams(r)
	publicRepos, hasNext, _ := s.db.SearchPublicRepos(r.Context(), q, sortBy, explorePageSize, (page-1)*explorePageSize)
	data := map[string]any{
		"Title":         "furl hub",
		"OGTitle":       "furl hub",
		"OGDescription": "Blob-native version control for code, datasets, and ML workspaces.",
		"OGImage":       base + "/og/home.png",
		"InviteOnly":    s.cfg.InviteOnly,
	}
	for k, v := range s.exploreDirectoryData("/", q, sortBy, page, publicRepos, hasNext) {
		data[k] = v
	}
	s.render(w, r, "home.html", data)
}

func (s *Server) handleExplore(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if s.cfg.PrivateAlpha && u == nil {
		http.Redirect(w, r, "/login?next=/explore", http.StatusSeeOther)
		return
	}
	q, sortBy, page := parseExploreParams(r)
	publicRepos, hasNext, _ := s.db.SearchPublicRepos(r.Context(), q, sortBy, explorePageSize, (page-1)*explorePageSize)
	base := s.baseURL(r)
	data := map[string]any{
		"Title":         "Explore · furl hub",
		"OGTitle":       "Explore · furl hub",
		"OGDescription": "Browse public furl repositories — code, datasets, and ML workspaces.",
		"OGImage":       base + "/og/home.png",
		"InviteOnly":    s.cfg.InviteOnly,
	}
	for k, v := range s.exploreDirectoryData("/explore", q, sortBy, page, publicRepos, hasNext) {
		data[k] = v
	}
	s.render(w, r, "explore.html", data)
}

func (s *Server) handleNewRepoPage(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/new", http.StatusSeeOther)
		return
	}
	s.render(w, r, "new_repo.html", map[string]any{
		"Title": "New repository · furl hub",
	})
}

func (s *Server) handleNewRepoSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/new", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	desc := strings.TrimSpace(r.FormValue("description"))
	vis := r.FormValue("visibility")
	if vis != "public" {
		vis = "private"
	}
	mode := r.FormValue("storage_mode")
	if mode != "byobs" {
		mode = "managed"
	}
	storageURI := strings.TrimSpace(r.FormValue("storage_uri"))
	storageEndpoint := strings.TrimSpace(r.FormValue("storage_endpoint"))
	protectMain := r.FormValue("protect_main") == "on"

	renderErrStatus := func(status int, msg string) {
		w.WriteHeader(status)
		s.render(w, r, "new_repo.html", map[string]any{
			"Title":           "New repository · furl hub",
			"Error":           msg,
			"Name":            name,
			"Description":     desc,
			"Visibility":      vis,
			"StorageMode":     mode,
			"StorageURI":      storageURI,
			"StorageEndpoint": storageEndpoint,
		})
	}
	renderErr := func(msg string) {
		renderErrStatus(http.StatusBadRequest, msg)
	}
	if !u.IsAdmin {
		n, cerr := s.db.CountReposByOwner(r.Context(), u.ID)
		if cerr != nil {
			renderErrStatus(http.StatusInternalServerError, "Could not verify repository count.")
			return
		}
		if n >= maxReposPerUser {
			renderErrStatus(http.StatusForbidden, fmt.Sprintf("Repository limit reached (%d repositories per account).", maxReposPerUser))
			return
		}
	}
	if mode == "byobs" {
		if !u.IsAdmin {
			renderErr("Connecting BYOBS buckets currently requires Hub admin privileges.")
			return
		}
		if err := s.validateBYOBSConfig(storageURI, storageEndpoint); err != nil {
			renderErr(err.Error())
			return
		}
	}
	rp, err := s.db.CreateRepo(r.Context(), db.Repo{
		OwnerID:         u.ID,
		Name:            name,
		Description:     desc,
		Visibility:      vis,
		StorageMode:     mode,
		StorageURI:      storageURI,
		StorageEndpoint: storageEndpoint,
		DefaultBranch:   "main",
	})
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			renderErr("You already have a repository with that name.")
			return
		}
		renderErr(err.Error())
		return
	}
	if protectMain {
		_, _ = s.db.UpsertBranchRule(r.Context(), db.BranchRule{
			RepoID:         rp.ID,
			Pattern:        "main",
			RequirePR:      true,
			AllowForcePush: false,
		})
	}
	http.Redirect(w, r, fmt.Sprintf("/%s/%s", rp.OwnerHandle, rp.Name), http.StatusSeeOther)
}

func (s *Server) lookupRepoWeb(w http.ResponseWriter, r *http.Request, minRole string) (*db.Repo, *db.User, string, bool) {
	u := userFromContext(r.Context())
	if s.cfg.PrivateAlpha && u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return nil, nil, "", false
	}
	rp, err := s.db.GetRepoByOwnerName(r.Context(), r.PathValue("owner"), r.PathValue("repo"))
	if err != nil {
		http.NotFound(w, r)
		return nil, nil, "", false
	}
	role, err := s.db.EffectiveRole(r.Context(), rp, u)
	if err != nil || !roleAtLeast(role, minRole) {
		if u == nil {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return nil, nil, "", false
		}
		if rp.Visibility == "private" && role == "" {
			http.NotFound(w, r)
		} else {
			http.Error(w, "forbidden", http.StatusForbidden)
		}
		return nil, nil, "", false
	}
	return rp, u, role, true
}

func (s *Server) handleRepoTree(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	ref := r.PathValue("ref")
	dirPath := r.PathValue("path")

	rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
	st, err := s.repoStoreFor(r.Context(), rp)
	var browse *RepoBrowseState
	var browseErr string
	if err != nil {
		browseErr = err.Error()
		browse = &RepoBrowseState{Empty: true}
	} else {
		browse, err = s.browseRepoTree(r.Context(), st, rp, ref, dirPath, rules)
		if err != nil {
			browseErr = err.Error()
			browse = &RepoBrowseState{Empty: true}
		}
	}
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	var headStatuses []db.CommitStatus
	if browse != nil && browse.SnapshotHash != "" {
		headStatuses, _ = s.db.ListCommitStatuses(r.Context(), rp.ID, browse.SnapshotHash)
	}
	openPRs, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	base := s.baseURL(r)
	repoURL := fmt.Sprintf("%s/%s/%s", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name))
	data := map[string]any{
		"Title":        fmt.Sprintf("%s/%s · furl hub", rp.OwnerHandle, rp.Name),
		"Repo":         rp,
		"Role":         role,
		"IsAdmin":      role == "admin",
		"CanWrite":     roleAtLeast(role, "write"),
		"Starred":      starred,
		"Browse":       browse,
		"BrowseErr":    browseErr,
		"HeadStatuses": headStatuses,
		"OpenCount":    openPRs,
		"RemoteURI":    fmt.Sprintf("%s/%s/%s", base, rp.OwnerHandle, rp.Name),
		"Linear":       s.linearConfigForRepo(r.Context(), rp.ID),
		"ActiveTab":    "code",
	}
	if rp.Visibility == "public" && !s.cfg.PrivateAlpha {
		desc := strings.TrimSpace(rp.Description)
		if desc == "" {
			desc = fmt.Sprintf("Public furl repository by @%s", rp.OwnerHandle)
		}
		data["OGTitle"] = rp.OwnerHandle + "/" + rp.Name
		data["OGDescription"] = truncateUTF8(desc, 200)
		data["OGImage"] = fmt.Sprintf("%s/og/r/%s/%s.png", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name))
		data["OEmbedURL"] = s.oembedDiscoveryURL(base, repoURL)
	}
	s.render(w, r, "repo.html", data)
}

func (s *Server) handleRepoBlob(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	ref := r.PathValue("ref")
	filePath := strings.Trim(r.PathValue("path"), "/")
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	meta, err := s.getRepoMeta(r.Context(), st, rp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if meta.Encrypted {
		starred := false
		if u != nil {
			starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
		}
		openCnt, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
		s.render(w, r, "blob.html", map[string]any{
			"Title":       fmt.Sprintf("%s · %s/%s · furl hub", filePath, rp.OwnerHandle, rp.Name),
			"Repo":        rp,
			"Role":        role,
			"IsAdmin":     role == "admin",
			"Starred":     starred,
			"OpenCount":   openCnt,
			"Ref":         ref,
			"Entry":       &manifest.Entry{Path: filePath},
			"Breadcrumbs": buildBreadcrumbs(filePath),
			"View": &BlobView{
				Kind:       "encrypted",
				FormatName: "Encrypted",
				Summary:    "Zero-knowledge client-side encrypted repository",
			},
			"RemoteURI": fmt.Sprintf("%s/%s/%s", s.baseURL(r), rp.OwnerHandle, rp.Name),
			"ActiveTab": "code",
		})
		return
	}
	entry, snapHash, manifestHash, leafHash, err := s.findEntryAtRef(r.Context(), st, rp, meta, ref, filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	locKeyHash := leafHash
	if locKeyHash == "" {
		locKeyHash = manifestHash
	}
	readSt := &repoReadStore{Store: st, s: s, rp: rp, locKeyHash: locKeyHash}
	view := buildBlobView(r.Context(), readSt, *entry, filePath, s.cfg.EnableDuckDB)
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	openCnt, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	rawURL := fmt.Sprintf("/%s/%s/raw/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(ref), escapePathSegments(filePath))
	pinnedRef := ref
	if snapHash != "" {
		pinnedRef = snapHash
	}
	snapshotRawURL := fmt.Sprintf("/%s/%s/raw/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(pinnedRef), escapePathSegments(filePath))
	permalinkURL := fmt.Sprintf("/%s/%s/blob/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), url.PathEscape(pinnedRef), escapePathSegments(filePath))

	s.render(w, r, "blob.html", map[string]any{
		"Title":          fmt.Sprintf("%s · %s/%s · furl hub", filePath, rp.OwnerHandle, rp.Name),
		"Repo":           rp,
		"Role":           role,
		"IsAdmin":        role == "admin",
		"Starred":        starred,
		"OpenCount":      openCnt,
		"Ref":            ref,
		"Snapshot":       snapHash,
		"Entry":          entry,
		"Breadcrumbs":    buildBreadcrumbs(filePath),
		"View":           view,
		"RawURL":         rawURL,
		"SnapshotRawURL": snapshotRawURL,
		"PermalinkURL":   permalinkURL,
		"RemoteURI":      fmt.Sprintf("%s/%s/%s", s.baseURL(r), rp.OwnerHandle, rp.Name),
		"ActiveTab":      "code",
	})
}

func (s *Server) handleRepoRaw(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	ref := r.PathValue("ref")
	filePath := strings.Trim(r.PathValue("path"), "/")
	st, err := s.repoStoreFor(r.Context(), rp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	meta, err := s.getRepoMeta(r.Context(), st, rp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if meta.Encrypted {
		http.Error(w, "repository is client-side encrypted; Hub cannot decrypt blobs — use `furl clone` or `furl fetch` locally", http.StatusForbidden)
		return
	}
	entry, _, manifestHash, leafHash, err := s.findEntryAtRef(r.Context(), st, rp, meta, ref, filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	const maxDirectDownload = 64 << 20
	if entry.Size < 0 || entry.Size > maxDirectDownload {
		http.Error(w, "file exceeds direct browser download limit; use `furl fetch "+filePath+"`", http.StatusRequestEntityTooLarge)
		return
	}
	locKeyHash := leafHash
	if locKeyHash == "" {
		locKeyHash = manifestHash
	}
	locs, err := s.prepareEntryChunks(r.Context(), st, rp, locKeyHash, *entry)
	if err != nil {
		http.Error(w, "could not locate file chunks", http.StatusInternalServerError)
		return
	}
	var actualSize int64
	for _, h := range entry.Chunks {
		if loc, ok := locs[h]; ok {
			if loc.RawLen < 0 || actualSize > maxDirectDownload-loc.RawLen {
				http.Error(w, "file exceeds direct browser download limit; use `furl fetch "+filePath+"`", http.StatusRequestEntityTooLarge)
				return
			}
			actualSize += loc.RawLen
		}
	}
	forceDownload := r.URL.Query().Get("download") == "1"
	contentType, inline := rawContentTypeForPath(filePath)
	const maxRangeBuffer = 16 << 20

	// Sandbox every non-PDF /raw/ response so untrusted repository files can
	// never run scripts same-origin against the authenticated Hub control plane.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=60")

	if actualSize <= maxRangeBuffer {
		bw := &boundedBuffer{limit: maxRangeBuffer}
		if err := s.streamEntryBytes(r.Context(), st, *entry, locs, bw); err != nil {
			log.Printf("hub: read raw %s: %v", filePath, err)
			if errors.Is(err, errBufferLimitExceeded) {
				http.Error(w, "file exceeds direct browser preview limit; use `furl fetch "+filePath+"`", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "failed to read file bytes", http.StatusInternalServerError)
			return
		}
		payload := bw.buf.Bytes()
		// Real PDFs verified by %PDF- magic bytes use a non-sandbox CSP so built-in
		// Chrome/Safari/Firefox PDF viewers render inline inside same-origin <iframe>s.
		if !forceDownload && inline && contentType == "application/pdf" {
			if bytes.HasPrefix(payload, []byte("%PDF-")) {
				w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'self'; object-src 'self'")
				w.Header().Set("X-Frame-Options", "SAMEORIGIN")
				w.Header().Set("Content-Type", "application/pdf")
				w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, sanitizeAttachmentName(path.Base(filePath))))
			} else {
				inline = false
				contentType = "application/octet-stream"
			}
		}
		if forceDownload || !inline {
			safeName := sanitizeAttachmentName(path.Base(filePath))
			if forceDownload {
				contentType = "application/octet-stream"
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
		} else if contentType != "application/pdf" {
			w.Header().Set("Content-Type", contentType)
		}
		http.ServeContent(w, r, path.Base(filePath), time.Time{}, bytes.NewReader(payload))
		return
	}

	if forceDownload || !inline || contentType == "application/pdf" {
		safeName := sanitizeAttachmentName(path.Base(filePath))
		if forceDownload || contentType == "application/pdf" {
			contentType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, safeName))
	} else {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(actualSize, 10))
	if err := s.streamEntryBytes(r.Context(), st, *entry, locs, w); err != nil {
		log.Printf("hub: stream raw %s: %v", filePath, err)
	}
}

var errBufferLimitExceeded = errors.New("hub: response buffer limit exceeded")

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int64
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if int64(b.buf.Len())+int64(len(p)) > b.limit {
		return 0, errBufferLimitExceeded
	}
	return b.buf.Write(p)
}

func (s *Server) handleRepoCommits(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	ref := r.PathValue("ref")
	if ref == "" {
		ref = rp.DefaultBranch
	}
	st, err := s.repoStoreFor(r.Context(), rp)
	var commits []BrowseCommit
	var branches []BrowseBranch
	var tags []BrowseTag
	if err == nil {
		rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
		meta, merr := s.getRepoMeta(r.Context(), st, rp)
		if merr == nil {
			branches = branchesFromRefs(meta.Branches, rules)
			var tagsBySnap map[string][]string
			tags, tagsBySnap = tagsFromRefs(meta.Tags)
			snapHash := ref
			if br, ok := meta.Branches[ref]; ok {
				snapHash = br.Snapshot
			} else if tg, ok := meta.Tags[ref]; ok {
				snapHash = tg.Snapshot
			} else if rf, _, rerr := manifest.ReadRef(r.Context(), st, ref); rerr == nil {
				snapHash = rf.Snapshot
			} else if tg, _, terr := manifest.ReadTag(r.Context(), st, ref); terr == nil {
				snapHash = tg.Snapshot
			}
			if snapHash != "" && !meta.Encrypted {
				commits, _, _ = readRepoLog(r.Context(), s, st, s.db, rp, snapHash, 50, tagsBySnap)
			}
		}
	}
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	openPRs, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	s.render(w, r, "commits.html", map[string]any{
		"Title":     fmt.Sprintf("Commits · %s/%s · furl hub", rp.OwnerHandle, rp.Name),
		"Repo":      rp,
		"Role":      role,
		"IsAdmin":   role == "admin",
		"Starred":   starred,
		"Branch":    ref,
		"Branches":  branches,
		"Tags":      tags,
		"Commits":   commits,
		"OpenCount": openPRs,
		"Linear":    s.linearConfigForRepo(r.Context(), rp.ID),
		"ActiveTab": "commits",
	})
}

func (s *Server) handleRepoStar(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, u, _, ok := s.lookupRepoWeb(w, r, "read")
	if !ok {
		return
	}
	if u == nil {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(fmt.Sprintf("/%s/%s", rp.OwnerHandle, rp.Name)), http.StatusSeeOther)
		return
	}
	_, _, _ = s.db.ToggleStar(r.Context(), u.ID, rp.ID)
	back := fmt.Sprintf("/%s/%s", url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name))
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		if ru, err := url.Parse(ref); err == nil && strings.EqualFold(ru.Host, r.Host) {
			if candidate := safeNextPath(ru.RequestURI()); candidate != "" {
				back = candidate
			}
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// --- Repo Settings, Collaborators & Branch Controls ---

func (s *Server) handleRepoSettingsPage(w http.ResponseWriter, r *http.Request) {
	rp, u, role, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	collabs, _ := s.db.ListCollaborators(r.Context(), rp.ID)
	rules, _ := s.db.ListBranchRules(r.Context(), rp.ID)
	knownContexts, _ := s.db.ListRepoStatusContexts(r.Context(), rp.ID)
	deliveries, _ := s.db.ListWebhookDeliveries(r.Context(), rp.ID, 20)
	integrations, _ := s.db.ListRepoIntegrations(r.Context(), rp.ID)
	var ciIntegrations, notifyIntegrations []db.RepoIntegration
	for _, in := range integrations {
		if in.Kind == "github_actions" {
			ciIntegrations = append(ciIntegrations, in)
		} else {
			notifyIntegrations = append(notifyIntegrations, in)
		}
	}
	linearCfg := s.linearConfigForRepo(r.Context(), rp.ID)
	starred := false
	if u != nil {
		starred, _ = s.db.IsStarred(r.Context(), u.ID, rp.ID)
	}
	openPRs, _, _, _ := s.db.CountPullRequestsByState(r.Context(), rp.ID)
	s.render(w, r, "repo_settings.html", map[string]any{
		"Title":              fmt.Sprintf("Settings · %s/%s · furl hub", rp.OwnerHandle, rp.Name),
		"Repo":               rp,
		"Role":               role,
		"IsAdmin":            true,
		"Starred":            starred,
		"Collaborators":      collabs,
		"BranchRules":        rules,
		"KnownCheckContexts": knownContexts,
		"WebhookDeliveries":  deliveries,
		"Integrations":       integrations,
		"CIIntegrations":     ciIntegrations,
		"NotifyIntegrations": notifyIntegrations,
		"SlackOAuthEnabled":  s.slackEnabled(),
		"Linear":             linearCfg,
		"LinearHasKey":       linearCfg != nil && strings.TrimSpace(linearCfg.APIKeyEnc) != "",
		"OpenCount":          openPRs,
		"Flash":              r.URL.Query().Get("msg"),
		"Error":              r.URL.Query().Get("err"),
		"ActiveTab":          "settings",
	})
}

func (s *Server) handleRepoSettingsSave(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()
	vis := r.FormValue("visibility")
	if vis != "public" {
		vis = "private"
	}
	defBranch := strings.TrimSpace(r.FormValue("default_branch"))
	if defBranch == "" {
		defBranch = "main"
	}
	webhookURL := strings.TrimSpace(r.FormValue("webhook_url"))
	if err := validateExternalHTTPSURL(webhookURL); err != nil {
		http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?err=%s", rp.OwnerHandle, rp.Name, url.QueryEscape("Invalid webhook URL: "+err.Error())), http.StatusSeeOther)
		return
	}
	_ = s.db.UpdateRepoSettings(r.Context(), rp.ID, strings.TrimSpace(r.FormValue("description")), vis, defBranch, webhookURL)
	if r.FormValue("clear_webhook_secret") == "on" {
		_ = s.db.UpdateRepoWebhookSecret(r.Context(), rp.ID, "")
	} else if secret := strings.TrimSpace(r.FormValue("webhook_secret")); secret != "" {
		_ = s.db.UpdateRepoWebhookSecret(r.Context(), rp.ID, secret)
	}
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?msg=Settings+saved", rp.OwnerHandle, rp.Name), http.StatusSeeOther)
}

func (s *Server) handleRepoWebhookReplay(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	deliveryID := r.PathValue("deliveryID")
	del, err := s.db.GetWebhookDelivery(r.Context(), rp.ID, deliveryID)
	if err != nil {
		http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?err=%s", rp.OwnerHandle, rp.Name, url.QueryEscape("Webhook delivery not found")), http.StatusSeeOther)
		return
	}
	rec, err := s.replayWebhook(r.Context(), rp, del)
	if err != nil {
		http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?err=%s", rp.OwnerHandle, rp.Name, url.QueryEscape("Replay failed: "+err.Error())), http.StatusSeeOther)
		return
	}
	msg := fmt.Sprintf("Replayed webhook delivery (%d)", rec.StatusCode)
	if rec.ErrorText != "" {
		msg = "Replayed webhook delivery: " + rec.ErrorText
	}
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?msg=%s", rp.OwnerHandle, rp.Name, url.QueryEscape(msg)), http.StatusSeeOther)
}

func (s *Server) handleRepoCollabAdd(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()
	handle := strings.TrimSpace(r.FormValue("handle"))
	role := r.FormValue("role")
	if role != "read" && role != "write" && role != "admin" {
		role = "write"
	}
	target, err := s.db.GetUserByHandle(r.Context(), handle)
	if err != nil {
		http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?err=%s", rp.OwnerHandle, rp.Name, url.QueryEscape("User "+handle+" not found")), http.StatusSeeOther)
		return
	}
	_ = s.db.UpsertCollaborator(r.Context(), rp.ID, target.ID, role)
	s.invalidateSignatureDependentCaches()
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?msg=%s", rp.OwnerHandle, rp.Name, url.QueryEscape("Updated collaborator "+target.Handle)), http.StatusSeeOther)
}

func (s *Server) handleRepoCollabRemove(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = s.db.RemoveCollaborator(r.Context(), rp.ID, r.PathValue("userID"))
	s.invalidateSignatureDependentCaches()
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?msg=Collaborator+removed", rp.OwnerHandle, rp.Name), http.StatusSeeOther)
}

func (s *Server) handleRepoBranchRuleAdd(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()
	pattern := strings.TrimSpace(r.FormValue("pattern"))
	if pattern == "" {
		http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?err=Branch+pattern+is+required", rp.OwnerHandle, rp.Name), http.StatusSeeOther)
		return
	}
	requiredApprovals, err := strconv.Atoi(strings.TrimSpace(r.FormValue("required_approvals")))
	if err != nil || requiredApprovals < 0 {
		requiredApprovals = 0
	}
	if requiredApprovals > 10 {
		requiredApprovals = 10
	}
	requireCI := r.FormValue("require_ci") != ""
	requirePR := r.FormValue("require_pr") == "on" || requiredApprovals > 0 || requireCI
	var requiredChecks []string
	if requireCI {
		rawChecks := append([]string{}, r.Form["required_checks_list"]...)
		rawChecks = append(rawChecks, r.Form["required_checks"]...)
		requiredChecks = normalizeRequiredChecks(rawChecks)
	}
	_, _ = s.db.UpsertBranchRule(r.Context(), db.BranchRule{
		RepoID:            rp.ID,
		Pattern:           pattern,
		RequirePR:         requirePR,
		AllowForcePush:    r.FormValue("allow_force_push") == "on",
		RequireSigned:     r.FormValue("require_signed") == "on",
		RequireCI:         requireCI,
		RequiredApprovals: requiredApprovals,
		RequiredChecks:    requiredChecks,
	})
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?msg=%s", rp.OwnerHandle, rp.Name, url.QueryEscape("Saved branch rule "+pattern)), http.StatusSeeOther)
}

func (s *Server) handleRepoBranchRuleDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = s.db.DeleteBranchRule(r.Context(), rp.ID, r.PathValue("ruleID"))
	http.Redirect(w, r, fmt.Sprintf("/%s/%s/settings?msg=Branch+rule+removed", rp.OwnerHandle, rp.Name), http.StatusSeeOther)
}

// --- Personal Access Tokens & Admin Invites ---

func (s *Server) handleTokensPage(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/settings/tokens", http.StatusSeeOther)
		return
	}
	tokens, _ := s.db.ListAPITokens(r.Context(), u.ID)
	repos, _ := s.db.ListReposForUser(r.Context(), u.ID)
	s.render(w, r, "tokens.html", map[string]any{
		"Title":         "Access tokens · furl hub",
		"Tokens":        tokens,
		"Repos":         repos,
		"Error":         r.URL.Query().Get("err"),
		"GitHubEnabled": s.githubEnabled(),
	})
}

func (s *Server) resolveTokenRepoTarget(ctx context.Context, u *db.User, repoSpec, scope string) (repoID, repoSlug string, status int, errMsg string) {
	repoSpec = strings.TrimSpace(repoSpec)
	if repoSpec == "" {
		return "", "", 0, ""
	}
	owner, name, ok := strings.Cut(repoSpec, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", http.StatusBadRequest, "repo must be formatted as owner/repo"
	}
	rp, err := s.db.GetRepoByOwnerName(ctx, owner, name)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return "", "", http.StatusNotFound, "repository not found"
		}
		return "", "", http.StatusInternalServerError, "repository lookup failed"
	}
	role, err := s.db.EffectiveRole(ctx, rp, u)
	if err != nil {
		return "", "", http.StatusInternalServerError, "authorization lookup failed"
	}
	needRole := "write"
	if scope == "repo:read" {
		needRole = "read"
	}
	if !roleAtLeast(role, needRole) {
		if rp.Visibility == "private" && role == "" {
			return "", "", http.StatusNotFound, "repository not found"
		}
		return "", "", http.StatusForbidden, "insufficient permissions to mint a token for this repository"
	}
	return rp.ID, rp.OwnerHandle + "/" + rp.Name, 0, ""
}

func (s *Server) handleTokenCreate(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login?next=/settings/tokens", http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "personal-token"
	}
	scope, ok := normalizeTokenScope(r.FormValue("scope"))
	if !ok {
		http.Redirect(w, r, "/settings/tokens?err="+url.QueryEscape("Invalid token scope"), http.StatusSeeOther)
		return
	}
	repoID, _, status, errMsg := s.resolveTokenRepoTarget(r.Context(), u, r.FormValue("repo"), scope)
	if status != 0 {
		http.Redirect(w, r, "/settings/tokens?err="+url.QueryEscape(errMsg), http.StatusSeeOther)
		return
	}
	plain, prefix, hash := NewAPIToken()
	if _, err := s.db.CreateAPIToken(r.Context(), db.APIToken{
		UserID:      u.ID,
		Name:        name,
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      scope,
		RepoID:      repoID,
	}); err != nil {
		http.Redirect(w, r, "/settings/tokens?err="+url.QueryEscape("Could not create token"), http.StatusSeeOther)
		return
	}
	tokens, _ := s.db.ListAPITokens(r.Context(), u.ID)
	repos, _ := s.db.ListReposForUser(r.Context(), u.ID)
	s.render(w, r, "tokens.html", map[string]any{
		"Title":         "Access tokens · furl hub",
		"Tokens":        tokens,
		"Repos":         repos,
		"NewToken":      plain,
		"GitHubEnabled": s.githubEnabled(),
	})
}

func (s *Server) handleTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	_ = s.db.RevokeAPIToken(r.Context(), u.ID, r.PathValue("id"))
	http.Redirect(w, r, "/settings/tokens", http.StatusSeeOther)
}

func (s *Server) handleAPIListTokens(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireFullAccountAuth(w, r)
	if !ok {
		return
	}
	tokens, err := s.db.ListAPITokens(r.Context(), u.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not list tokens")
		return
	}
	out := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		item := map[string]any{
			"id":           t.ID,
			"name":         t.Name,
			"prefix":       t.TokenPrefix,
			"scope":        t.Scopes,
			"repo":         t.RepoSlug,
			"last_used_at": t.LastUsedAt,
			"expires_at":   t.ExpiresAt,
			"created_at":   t.CreatedAt,
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

func (s *Server) handleAPICreateToken(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireFullAccountAuth(w, r)
	if !ok {
		return
	}
	var body struct {
		Name  string `json:"name"`
		Scope string `json:"scope"`
		Repo  string `json:"repo"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "token name is required")
		return
	}
	if len(name) > 120 {
		writeJSONError(w, http.StatusBadRequest, "token name too long (max 120 characters)")
		return
	}
	scope, validScope := normalizeTokenScope(body.Scope)
	if !validScope {
		writeJSONError(w, http.StatusBadRequest, "scope must be repo:write, ci, or repo:read")
		return
	}
	repoID, repoSlug, status, errMsg := s.resolveTokenRepoTarget(r.Context(), u, body.Repo, scope)
	if status != 0 {
		writeJSONError(w, status, errMsg)
		return
	}
	plain, prefix, hash := NewAPIToken()
	tok, err := s.db.CreateAPIToken(r.Context(), db.APIToken{
		UserID:      u.ID,
		Name:        name,
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      scope,
		RepoID:      repoID,
		RepoSlug:    repoSlug,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not create token")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":         tok.ID,
		"name":       tok.Name,
		"token":      plain,
		"prefix":     tok.TokenPrefix,
		"scope":      tok.Scopes,
		"repo":       repoSlug,
		"created_at": tok.CreatedAt,
	})
}

func (s *Server) handleAPIRevokeToken(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireFullAccountAuth(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "token id is required")
		return
	}
	if err := s.db.RevokeAPIToken(r.Context(), u.ID, id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not revoke token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

func (s *Server) handleAdminInvitesPage(w http.ResponseWriter, r *http.Request) {
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	invites, _ := s.db.ListInvites(r.Context())
	users, _ := s.db.ListUsers(r.Context())
	allWaitlist, _ := s.db.ListWaitlistRequests(r.Context())
	var pendingWaitlist []db.WaitlistRequest
	for _, req := range allWaitlist {
		if req.Status == "pending" {
			pendingWaitlist = append(pendingWaitlist, req)
		}
	}
	s.render(w, r, "admin_invites.html", map[string]any{
		"Title":    "Admin · furl hub",
		"Invites":  invites,
		"Users":    users,
		"Waitlist": pendingWaitlist,
		"NewCode":  r.URL.Query().Get("new"),
		"Flash":    r.URL.Query().Get("msg"),
		"Error":    r.URL.Query().Get("err"),
	})
}

func (s *Server) handleAdminUserToggle(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	_ = r.ParseForm()
	wantAdmin := r.FormValue("is_admin") == "true"
	if targetID == u.ID && !wantAdmin {
		http.Redirect(w, r, "/admin/invites?err=Cannot+remove+your+own+admin+access", http.StatusSeeOther)
		return
	}
	if err := s.db.SetUserAdmin(r.Context(), targetID, wantAdmin); err != nil {
		http.Redirect(w, r, "/admin/invites?err=Could+not+update+user", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/invites?msg=Updated+admin+permissions", http.StatusSeeOther)
}

func (s *Server) handleAdminUserSuspend(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	if targetID == u.ID {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Cannot freeze your own account"), http.StatusSeeOther)
		return
	}
	target, err := s.db.GetUserByID(r.Context(), targetID)
	if err != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("User not found"), http.StatusSeeOther)
		return
	}
	_ = r.ParseForm()
	suspended := target.SuspendedAt == nil
	switch strings.ToLower(strings.TrimSpace(r.FormValue("suspend"))) {
	case "true", "1", "yes":
		suspended = true
	case "false", "0", "no":
		suspended = false
	}
	if err := s.db.SetUserSuspended(r.Context(), targetID, suspended); err != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Could not update user"), http.StatusSeeOther)
		return
	}
	s.invalidateSignatureDependentCaches()
	msg := "Froze @" + target.Handle
	if !suspended {
		msg = "Unfroze @" + target.Handle
	}
	http.Redirect(w, r, "/admin/invites?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleAdminUserDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	targetID := strings.TrimSpace(r.PathValue("id"))
	if targetID == u.ID {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Cannot delete your own account"), http.StatusSeeOther)
		return
	}
	target, err := s.db.GetUserByID(r.Context(), targetID)
	if err != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("User not found"), http.StatusSeeOther)
		return
	}
	// Capture owned managed repos before the DELETE cascades repos away.
	repos, err := s.db.ListReposForUser(r.Context(), targetID)
	if err != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Could not load user repositories"), http.StatusSeeOther)
		return
	}
	var ownedManaged []db.Repo
	for _, rp := range repos {
		if rp.OwnerID == targetID && rp.StorageMode == "managed" {
			ownedManaged = append(ownedManaged, rp)
		}
	}
	if err := s.db.DeleteUser(r.Context(), targetID); err != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Could not delete user"), http.StatusSeeOther)
		return
	}
	s.invalidateSignatureDependentCaches()
	for i := range ownedManaged {
		rp := &ownedManaged[i]
		if s.metaCache != nil {
			s.metaCache.Delete(rp.ID)
		}
		s.deleteManagedRepoBlobs(r.Context(), rp)
	}
	http.Redirect(w, r, "/admin/invites?msg="+url.QueryEscape("Deleted @"+target.Handle), http.StatusSeeOther)
}

func (s *Server) deleteManagedRepoBlobs(ctx context.Context, rp *db.Repo) {
	if s.managedStore == nil || strings.TrimSpace(rp.StoragePrefix) == "" {
		return
	}
	sub, err := store.SubStore(s.managedStore, rp.StoragePrefix)
	if err != nil {
		log.Printf("hub: delete blobs for repo %s: substore: %v", rp.ID, err)
		return
	}
	infos, err := sub.List(ctx, "")
	if err != nil {
		log.Printf("hub: delete blobs for repo %s: list: %v", rp.ID, err)
		return
	}
	for _, info := range infos {
		if err := sub.Delete(ctx, info.Key); err != nil && !errors.Is(err, store.ErrNotFound) {
			log.Printf("hub: delete blobs for repo %s: delete %s: %v", rp.ID, info.Key, err)
		}
	}
}

func parseInviteRecipients(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		email := strings.ToLower(strings.TrimSpace(f))
		if email == "" {
			continue
		}
		if _, ok := seen[email]; ok {
			continue
		}
		seen[email] = struct{}{}
		out = append(out, email)
	}
	return out
}

func (s *Server) handleAdminInviteCreate(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	_ = r.ParseForm()
	maxUses, _ := strconv.Atoi(r.FormValue("max_uses"))
	if maxUses <= 0 {
		maxUses = 1
	}
	note := strings.TrimSpace(r.FormValue("note"))
	targetHint := strings.TrimSpace(r.FormValue("target_hint"))
	sendEmail := strings.TrimSpace(r.FormValue("send_email"))
	if sendEmail != "" {
		recipients := parseInviteRecipients(sendEmail)
		if len(recipients) == 0 {
			http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Invalid recipient email address"), http.StatusSeeOther)
			return
		}
		if len(recipients) > 20 {
			http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("You can send up to 20 email invites at once"), http.StatusSeeOther)
			return
		}
		for _, email := range recipients {
			if !isValidEmail(email) {
				http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Invalid recipient email address: "+email), http.StatusSeeOther)
				return
			}
		}
		for _, email := range recipients {
			if existing, err := s.db.GetUserByEmail(r.Context(), email); err == nil && existing != nil {
				http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape(email+" already has a Hub account"), http.StatusSeeOther)
				return
			}
		}
		var created []*db.Invite
		var failed []string
		for _, email := range recipients {
			inv, err := s.db.CreateInvite(r.Context(), db.Invite{
				CreatedBy:  u.ID,
				Note:       note,
				TargetHint: email,
				MaxUses:    1,
			})
			if err != nil {
				http.Error(w, "could not create invite", http.StatusInternalServerError)
				return
			}
			created = append(created, inv)
			if err := s.sendInviteEmail(r.Context(), s.baseURL(r), email, u.Handle, inv.Code, note); err != nil {
				log.Printf("hub: send invite email to %s: %v", email, err)
				failed = append(failed, email)
			}
		}
		if len(failed) > 0 {
			msg := "Invite created, but email delivery failed"
			if len(created) != 1 {
				msg = fmt.Sprintf("Created %d invites, but email delivery failed for %d", len(created), len(failed))
			}
			q := "/admin/invites?err=" + url.QueryEscape(msg)
			if len(created) == 1 {
				q += "&new=" + url.QueryEscape(created[0].Code)
			}
			http.Redirect(w, r, q, http.StatusSeeOther)
			return
		}
		if len(created) == 1 {
			http.Redirect(w, r, "/admin/invites?new="+url.QueryEscape(created[0].Code)+"&msg="+url.QueryEscape("Invite emailed to "+recipients[0]), http.StatusSeeOther)
			return
		}
		shown := recipients
		if len(shown) > 3 {
			shown = shown[:3]
		}
		list := strings.Join(shown, ", ")
		if len(recipients) > len(shown) {
			list += ", ..."
		}
		http.Redirect(w, r, "/admin/invites?msg="+url.QueryEscape(fmt.Sprintf("Sent %d email invites (%s)", len(recipients), list)), http.StatusSeeOther)
		return
	}
	inv, err := s.db.CreateInvite(r.Context(), db.Invite{
		CreatedBy:  u.ID,
		Note:       note,
		TargetHint: targetHint,
		MaxUses:    maxUses,
	})
	if err != nil {
		http.Error(w, "could not create invite", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/invites?new="+url.QueryEscape(inv.Code), http.StatusSeeOther)
}

func (s *Server) handleAdminInviteResend(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	code := strings.TrimSpace(r.PathValue("code"))
	inv, err := s.db.GetInvite(r.Context(), code)
	if err != nil {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Invite not found"), http.StatusSeeOther)
		return
	}
	if !inv.IsActive(time.Now()) {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Invite is no longer active"), http.StatusSeeOther)
		return
	}
	if !isValidEmail(inv.TargetHint) {
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Only email-targeted invites can be resent"), http.StatusSeeOther)
		return
	}
	if err := s.sendInviteEmail(r.Context(), s.baseURL(r), inv.TargetHint, u.Handle, inv.Code, inv.Note); err != nil {
		log.Printf("hub: resend invite email to %s: %v", inv.TargetHint, err)
		http.Redirect(w, r, "/admin/invites?err="+url.QueryEscape("Could not send invite email"), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/invites?msg="+url.QueryEscape("Resent invite to "+inv.TargetHint), http.StatusSeeOther)
}

func (s *Server) handleAdminInviteRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	u := userFromContext(r.Context())
	if u == nil || !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	_ = s.db.RevokeInvite(r.Context(), r.PathValue("code"))
	http.Redirect(w, r, "/admin/invites", http.StatusSeeOther)
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func escapePathSegments(p string) string {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

func sanitizeAttachmentName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' || r == '/' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "download"
	}
	return out
}

func timeAgo(v any) string {
	var t time.Time
	switch x := v.(type) {
	case time.Time:
		t = x
	case *time.Time:
		if x != nil {
			t = *x
		}
	}
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.UTC().Format("2006-01-02")
	}
}
