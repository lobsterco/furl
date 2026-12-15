package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

const hardeningTestSecret = "hardening-test-secret-key-32bytes!"

func newHardeningTestServer(t *testing.T) (*Server, *db.Store) {
	t.Helper()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "hardening-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte(hardeningTestSecret),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	return srv, pg
}

func TestRateLimiterTokenBucketAndCleanup(t *testing.T) {
	now := time.Now()
	l := newRateLimiter(2, time.Minute)
	l.now = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		if ok, retry := l.Allow("key-a"); !ok || retry != 0 {
			t.Fatalf("Allow #%d = (%v, %v), want allowed", i+1, ok, retry)
		}
	}
	ok, retry := l.Allow("key-a")
	if ok || retry <= 0 {
		t.Fatalf("Allow over limit = (%v, %v), want denied with positive retry", ok, retry)
	}
	now = now.Add(time.Minute)
	if ok, _ := l.Allow("key-a"); !ok {
		t.Fatalf("Allow after recovery window = false, want true")
	}

	// Distinct keys are isolated and the bucket map stays bounded.
	bounded := newRateLimiter(1, time.Minute)
	bounded.now = func() time.Time { return now }
	bounded.maxBuckets = 4
	for i := 0; i < 10; i++ {
		bounded.Allow("unique-" + string(rune('a'+i)))
	}
	if got := len(bounded.buckets); got > bounded.maxBuckets {
		t.Fatalf("bucket map size = %d, want <= %d", got, bounded.maxBuckets)
	}

	// Concurrent access is race-safe and does not exceed capacity.
	concurrent := newRateLimiter(25, time.Minute)
	concurrent.now = func() time.Time { return now }
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := concurrent.Allow("shared"); ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != 25 {
		t.Fatalf("concurrent allowed = %d, want 25", got)
	}
}

func TestRateLimiterAtCapacityPreservesActiveBucket(t *testing.T) {
	base := time.Now()
	l := newRateLimiter(1, time.Minute)
	l.maxBuckets = 2
	if ok, _ := l.allowAt("victim", base); !ok {
		t.Fatalf("initial allow for victim = false, want true")
	}
	if ok, _ := l.allowAt("other", base.Add(time.Second)); !ok {
		t.Fatalf("initial allow for other = false, want true")
	}
	// Retrying an already-present exhausted key must not trigger eviction that
	// resets its own bucket while the map is at capacity.
	if ok, _ := l.allowAt("victim", base.Add(2*time.Second)); ok {
		t.Fatalf("active exhausted bucket was reset at capacity; want denied")
	}
	if got := len(l.buckets); got != 2 {
		t.Fatalf("bucket map size = %d, want 2", got)
	}
}

func TestClientIPUsesRightmostForwardedFor(t *testing.T) {
	reqA := httptest.NewRequest(http.MethodPost, "/login", nil)
	reqA.Header.Add("X-Forwarded-For", "198.51.100.1, 203.0.113.10")
	reqA.RemoteAddr = "10.0.0.1:1234"
	if got := clientIP(reqA); got != "203.0.113.10" {
		t.Fatalf("clientIP = %q, want 203.0.113.10", got)
	}

	reqB := httptest.NewRequest(http.MethodPost, "/login", nil)
	reqB.Header.Add("X-Forwarded-For", "198.51.100.2, 203.0.113.10")
	reqB.RemoteAddr = "10.0.0.2:1234"
	if got := clientIP(reqB); got != "203.0.113.10" {
		t.Fatalf("clientIP = %q, want 203.0.113.10", got)
	}

	// Multiple header values are inspected in order; the rightmost valid IP wins.
	reqMulti := httptest.NewRequest(http.MethodPost, "/login", nil)
	reqMulti.Header.Add("X-Forwarded-For", "198.51.100.1")
	reqMulti.Header.Add("X-Forwarded-For", "203.0.113.10, not-an-ip")
	if got := clientIP(reqMulti); got != "203.0.113.10" {
		t.Fatalf("clientIP multi-header = %q, want 203.0.113.10", got)
	}

	// Callers with different left-hand chains but the same rightmost IP share a
	// single rate-limit bucket.
	srv, _ := newHardeningTestServer(t)
	now := time.Now()
	srv.loginIPLimiter = newRateLimiter(2, time.Minute)
	srv.loginIPLimiter.now = func() time.Time { return now }

	loginReq := func(xff string) *http.Request {
		form := url.Values{"username": {"nobody"}, "password": {"wrong-password-123"}}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-For", xff)
		req.RemoteAddr = "10.0.0.1:4321"
		return req
	}
	for i, xff := range []string{"198.51.100.1, 203.0.113.10", "198.51.100.2, 203.0.113.10"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, loginReq(xff))
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request #%d was rate limited too early", i+1)
		}
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, loginReq("198.51.100.3, 203.0.113.10"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request with same rightmost IP status = %d, want 429 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestRateLimiterReturningStaleKeyDoesNotGrantExtraRequest(t *testing.T) {
	rl := newRateLimiter(1, time.Minute)
	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	if ok, _ := rl.allowAt("k", t0); !ok {
		t.Fatalf("initial request should be allowed")
	}
	// Returning after staleAfter (3m+) triggers sweepStaleLocked; must recreate and track bucket in map.
	t1 := t0.Add(4 * time.Minute)
	if ok, _ := rl.allowAt("k", t1); !ok {
		t.Fatalf("first request after stale sweep should be allowed")
	}
	if ok, _ := rl.allowAt("k", t1); ok {
		t.Fatalf("second instantaneous request after stale sweep must be denied")
	}
	rl.mu.Lock()
	n := len(rl.buckets)
	rl.mu.Unlock()
	if n != 1 {
		t.Fatalf("expected 1 tracked bucket after stale return, got %d", n)
	}
}

func TestAuthRateLimit429RetryAfterAndRecovery(t *testing.T) {
	srv, _ := newHardeningTestServer(t)
	now := time.Now()
	srv.loginIPLimiter = newRateLimiter(2, time.Minute)
	srv.loginIPLimiter.now = func() time.Time { return now }

	reqFor := func() *http.Request {
		form := url.Values{
			"username": {"nobody"},
			"password": {"wrong-password-123"},
		}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		req.RemoteAddr = "203.0.113.10:4321"
		return req
	}

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, reqFor())
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request #%d was rate limited too early", i+1)
		}
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, reqFor())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request status = %d, want 429 (body=%s)", rec.Code, rec.Body.String())
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatalf("429 response missing Retry-After header")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("429 Cache-Control = %q, want no-store", cc)
	}

	now = now.Add(time.Minute)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, reqFor())
	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("request after recovery window still rate limited")
	}
}

func TestRegisterInvalidInviteRejectedBeforeArgon2(t *testing.T) {
	srv, _ := newHardeningTestServer(t)
	form := url.Values{
		"handle":   {"alice"},
		"email":    {"alice@example.com"},
		"password": {"super-secret-password"},
		"invite":   {"inv_does_not_exist"},
	}
	req := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()

	before := argonCalls.Load()
	srv.ServeHTTP(rec, req)
	after := argonCalls.Load()

	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid invite status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if after != before {
		t.Fatalf("invalid invite consumed %d Argon2id derivation(s), want 0", after-before)
	}
}

func TestPasswordLengthCapAndFormBodyCap(t *testing.T) {
	tooLong := strings.Repeat("a", maxPasswordBytes+1)
	if _, err := HashPassword(tooLong); err == nil {
		t.Fatalf("HashPassword accepted a %d-byte password, want error", len(tooLong))
	}
	validHash, err := HashPassword("short-enough-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if VerifyPassword(tooLong, validHash) {
		t.Fatalf("VerifyPassword accepted a %d-byte password, want false", len(tooLong))
	}

	srv, _ := newHardeningTestServer(t)
	huge := url.Values{
		"username": {"bob"},
		"password": {strings.Repeat("x", maxAuthFormBytes+1024)},
	}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(huge.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", "203.0.113.77")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize auth form status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestPasswordResetRevokesAPITokens(t *testing.T) {
	pg := db.OpenTestDB(t)
	ctx := context.Background()

	pwHash, err := HashPassword("initial-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	u, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:        "tokenuser",
		Email:         "tokenuser@example.com",
		EmailVerified: true,
		PasswordHash:  pwHash,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, prefix, hash := NewAPIToken()
	tok, err := pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      u.ID,
		Name:        "cli",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	})
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	if _, _, err := pg.AuthenticateAPIToken(ctx, tok.TokenHash); err != nil {
		t.Fatalf("AuthenticateAPIToken before reset: %v", err)
	}

	newHash, err := HashPassword("brand-new-password")
	if err != nil {
		t.Fatalf("HashPassword new: %v", err)
	}
	if err := pg.UpdateUserPasswordAndInvalidateSessions(ctx, u.ID, u.Email, newHash, false); err != nil {
		t.Fatalf("UpdateUserPasswordAndInvalidateSessions: %v", err)
	}
	if _, _, err := pg.AuthenticateAPIToken(ctx, tok.TokenHash); err == nil {
		t.Fatalf("APIToken still authenticated after password reset; want revoked")
	}
	tokens, err := pg.ListAPITokens(ctx, u.ID)
	if err != nil {
		t.Fatalf("ListAPITokens: %v", err)
	}
	if len(tokens) != 0 {
		t.Fatalf("ListAPITokens after reset = %d active token(s), want 0", len(tokens))
	}
}

func TestHubNewRejectsShortSecretOnCloudRun(t *testing.T) {
	t.Setenv("K_SERVICE", "furl-hub")
	for _, secret := range [][]byte{nil, []byte(""), []byte("short-secret"), []byte(strings.Repeat("x", 15))} {
		if _, err := New(Config{DB: &db.Store{}, SecretKey: secret}); err == nil {
			t.Fatalf("hub.New accepted %d-byte SecretKey with K_SERVICE set, want error", len(secret))
		}
	}
	if _, err := New(Config{DB: &db.Store{}, SecretKey: []byte(strings.Repeat("x", 16))}); err != nil {
		t.Fatalf("hub.New rejected valid 16-byte SecretKey with K_SERVICE set: %v", err)
	}
}

func TestHealthzDoesNotLeakDBErrorsAndSensitiveRoutesNoStore(t *testing.T) {
	pg := db.OpenTestDB(t)
	pg.Close()
	srv, err := New(Config{
		DB:        pg,
		SecretKey: []byte(hardeningTestSecret),
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/healthz status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
	}
	body := strings.TrimSpace(rec.Body.String())
	if body != `{"status":"unhealthy"}` {
		t.Fatalf("/healthz body = %q, want sanitized unhealthy payload", body)
	}
	if strings.Contains(strings.ToLower(body), "pool") || strings.Contains(strings.ToLower(body), "connect") {
		t.Fatalf("/healthz leaked database error internals: %s", body)
	}

	req := httptest.NewRequest(http.MethodGet, "/settings/tokens", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.20")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("/settings/tokens Cache-Control = %q, want no-store", cc)
	}
}

func TestSecurityHeadersAndSecureCookies(t *testing.T) {
	srv, err := New(Config{
		DB:        &db.Store{},
		SecretKey: []byte(hardeningTestSecret),
		BaseURL:   "https://hub.example.test",
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	srv.ServeHTTP(rec, req)
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("/login Cache-Control = %q, want no-store", cc)
	}
	if hsts := rec.Header().Get("Strict-Transport-Security"); !strings.Contains(hsts, "max-age=31536000") {
		t.Fatalf("/login HSTS = %q, want max-age=31536000 includeSubDomains", hsts)
	}

	// Cookie Secure flag is derived from TLS, X-Forwarded-Proto, or BaseURL.
	plainReq := httptest.NewRequest(http.MethodGet, "/", nil)
	if !srv.secureRequest(plainReq) {
		t.Fatalf("BaseURL https should mark requests secure")
	}
	localSrv, err := New(Config{DB: &db.Store{}, SecretKey: []byte(hardeningTestSecret)})
	if err != nil {
		t.Fatalf("hub.New local: %v", err)
	}
	xhpReq := httptest.NewRequest(http.MethodGet, "/", nil)
	xhpReq.Header.Set("X-Forwarded-Proto", "https")
	if !localSrv.secureRequest(xhpReq) {
		t.Fatalf("X-Forwarded-Proto: https should mark request secure")
	}
	plainReq2 := httptest.NewRequest(http.MethodGet, "/", nil)
	if localSrv.secureRequest(plainReq2) {
		t.Fatalf("plain HTTP local request should not be marked secure")
	}
}
