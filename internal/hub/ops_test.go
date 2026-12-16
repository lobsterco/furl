package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

type opsSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *opsSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *opsSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newOpsLogger() (*slog.Logger, *opsSyncBuffer) {
	buf := &opsSyncBuffer{}
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

func parseOpsRecords(raw string) ([]map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var out []map[string]any
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, fmt.Errorf("parse log line %q: %w", line, err)
		}
		out = append(out, rec)
	}
	return out, nil
}

func opsRecords(t *testing.T, buf *opsSyncBuffer) []map[string]any {
	t.Helper()
	recs, err := parseOpsRecords(buf.String())
	if err != nil {
		t.Fatalf("parse log output: %v\nraw: %s", err, buf.String())
	}
	return recs
}

func opsWaitForRecord(t *testing.T, buf *opsSyncBuffer, timeout time.Duration, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		recs, err := parseOpsRecords(buf.String())
		if err == nil {
			for _, rec := range recs {
				if pred(rec) {
					return rec
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for log record; raw output: %s", buf.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPanicRecoveryLogsStructuredErrorAndReturns500(t *testing.T) {
	logger, buf := newOpsLogger()
	handler := newAccessLogHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	}), logger)

	req := httptest.NewRequest(http.MethodGet, "/explode?token=secret123", nil)
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	req.Header.Set("X-Cloud-Trace-Context", "trace-panic-1/123;o=1")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Internal Server Error") {
		t.Fatalf("body = %q, want Internal Server Error", rec.Body.String())
	}
	raw := buf.String()
	if strings.Contains(raw, "secret123") {
		t.Fatalf("log output leaked query secret: %s", raw)
	}

	var panicRec map[string]any
	for _, r := range opsRecords(t, buf) {
		if r["msg"] == "panic recovered" {
			panicRec = r
			break
		}
	}
	if panicRec == nil {
		t.Fatalf("missing panic recovered record; raw: %s", raw)
	}
	if panicRec["level"] != "ERROR" {
		t.Fatalf("panic level = %v, want ERROR", panicRec["level"])
	}
	if p, _ := panicRec["panic"].(string); !strings.Contains(p, "boom") {
		t.Fatalf("panic field = %v, want boom", panicRec["panic"])
	}
	if stack, _ := panicRec["stack"].(string); !strings.Contains(stack, "goroutine") || !strings.Contains(stack, "TestPanicRecoveryLogsStructuredErrorAndReturns500") {
		t.Fatalf("stack field missing stack trace: %v", panicRec["stack"])
	}
	if panicRec["path"] != "/explode" {
		t.Fatalf("panic path = %v, want /explode", panicRec["path"])
	}
	if panicRec["trace"] != "trace-panic-1" {
		t.Fatalf("panic trace = %v, want trace-panic-1", panicRec["trace"])
	}
	if panicRec["ip"] != "198.51.100.9" {
		t.Fatalf("panic ip = %v, want 198.51.100.9", panicRec["ip"])
	}
}

func TestPanicAfterResponseStartedDoesNotCorruptResponse(t *testing.T) {
	t.Run("after headers and body written", func(t *testing.T) {
		logger, buf := newOpsLogger()
		handler := newAccessLogHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial-body"))
			panic("boom after write")
		}), logger)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if body := rec.Body.String(); body != "partial-body" {
			t.Fatalf("body = %q, want partial-body (must not append 500 error)", body)
		}
		recs := opsRecords(t, buf)
		var access map[string]any
		for _, r := range recs {
			if r["msg"] == "http request" {
				access = r
			}
		}
		if access == nil {
			t.Fatalf("missing access log record; raw: %s", buf.String())
		}
		if access["status"] != float64(http.StatusOK) {
			t.Fatalf("logged status = %v, want 200", access["status"])
		}
	})

	t.Run("after flush", func(t *testing.T) {
		logger, buf := newOpsLogger()
		handler := newAccessLogHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, ok := w.(http.Flusher)
			if !ok {
				t.Errorf("wrapped ResponseWriter does not implement http.Flusher")
				return
			}
			f.Flush()
			panic("boom after flush")
		}), logger)

		rec := &opsFlushRecorder{ResponseRecorder: *httptest.NewRecorder()}
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))

		if !rec.flushed {
			t.Fatalf("underlying Flush was not called")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if body := rec.Body.String(); strings.Contains(body, "Internal Server Error") {
			t.Fatalf("flushed response was corrupted with 500 error: %q", body)
		}
		recs := opsRecords(t, buf)
		var access map[string]any
		for _, r := range recs {
			if r["msg"] == "http request" {
				access = r
			}
		}
		if access == nil {
			t.Fatalf("missing access log record; raw: %s", buf.String())
		}
		if access["status"] != float64(http.StatusOK) {
			t.Fatalf("logged status = %v, want 200", access["status"])
		}
	})
}

func TestAccessLogOmitsBearerToken(t *testing.T) {
	logger, buf := newOpsLogger()
	const bearer = "furl_pat_supersecrettokenvalue12345"
	handler := newAccessLogHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}), logger)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami?token=querysecret", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	raw := buf.String()
	if strings.Contains(raw, bearer) || strings.Contains(raw, "Bearer") {
		t.Fatalf("access log leaked bearer token: %s", raw)
	}
	if strings.Contains(raw, "querysecret") {
		t.Fatalf("access log leaked query token: %s", raw)
	}
}

func TestAccessLogOmitsSensitiveQueryAndSkipsHealthyHealthz(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/health") {
			if r.Header.Get("X-Test-Fail") == "1" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("unhealthy"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if info := requestLogInfoFromContext(r.Context()); info != nil {
			info.user = "alice"
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("hello"))
	})

	t.Run("skips healthy healthz", func(t *testing.T) {
		logger, buf := newOpsLogger()
		handler := newAccessLogHandler(next, logger)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if strings.TrimSpace(buf.String()) != "" {
			t.Fatalf("healthy /healthz should not log, got: %s", buf.String())
		}
	})

	t.Run("logs non-200 health", func(t *testing.T) {
		logger, buf := newOpsLogger()
		handler := newAccessLogHandler(next, logger)
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Header.Set("X-Test-Fail", "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		recs := opsRecords(t, buf)
		if len(recs) != 1 {
			t.Fatalf("records = %d, want 1:\n%s", len(recs), buf.String())
		}
		if recs[0]["path"] != "/health" || recs[0]["status"] != float64(503) {
			t.Fatalf("unexpected health failure record: %#v", recs[0])
		}
	})

	t.Run("logs normal request without query string", func(t *testing.T) {
		logger, buf := newOpsLogger()
		handler := newAccessLogHandler(next, logger)
		req := httptest.NewRequest(http.MethodGet, "/owner/repo?token=secret123&code=abc", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		req.Header.Set("X-Cloud-Trace-Context", "105445aa7843bc8bf206b12000100000/1;o=1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201", rec.Code)
		}
		raw := buf.String()
		if strings.Contains(raw, "secret123") || strings.Contains(raw, "token=") || strings.Contains(raw, "code=") {
			t.Fatalf("log output leaked query string: %s", raw)
		}
		recs := opsRecords(t, buf)
		if len(recs) != 1 {
			t.Fatalf("records = %d, want 1:\n%s", len(recs), raw)
		}
		got := recs[0]
		if got["method"] != "GET" {
			t.Fatalf("method = %v, want GET", got["method"])
		}
		if got["path"] != "/owner/repo" {
			t.Fatalf("path = %v, want /owner/repo", got["path"])
		}
		if got["status"] != float64(201) {
			t.Fatalf("status = %v, want 201", got["status"])
		}
		if got["bytes"] != float64(5) {
			t.Fatalf("bytes = %v, want 5", got["bytes"])
		}
		if d, ok := got["duration_ms"].(float64); !ok || d < 0 {
			t.Fatalf("duration_ms = %v, want non-negative number", got["duration_ms"])
		}
		if got["ip"] != "203.0.113.7" {
			t.Fatalf("ip = %v, want 203.0.113.7", got["ip"])
		}
		if got["trace"] != "105445aa7843bc8bf206b12000100000" {
			t.Fatalf("trace = %v", got["trace"])
		}
		if got["user"] != "alice" {
			t.Fatalf("user = %v, want alice", got["user"])
		}
	})
}

type opsFlushRecorder struct {
	httptest.ResponseRecorder
	flushed bool
}

func (f *opsFlushRecorder) Flush() {
	f.flushed = true
	f.ResponseRecorder.Flush()
}

func TestOpsAccessLogPreservesFlusher(t *testing.T) {
	logger, _ := newOpsLogger()
	handler := newAccessLogHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("wrapped ResponseWriter does not implement http.Flusher")
			return
		}
		f.Flush()
		_, _ = w.Write([]byte("ok"))
	}), logger)
	rec := &opsFlushRecorder{ResponseRecorder: *httptest.NewRecorder()}
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if !rec.flushed {
		t.Fatalf("underlying Flush was not called")
	}
}

type opsFakePurger struct {
	mu      sync.Mutex
	calls   int
	deleted int64
	err     error
	callCh  chan struct{}
}

func (p *opsFakePurger) PurgeExpiredRecords(ctx context.Context) (int64, error) {
	p.mu.Lock()
	p.calls++
	deleted := p.deleted
	err := p.err
	p.mu.Unlock()
	if p.callCh != nil {
		select {
		case p.callCh <- struct{}{}:
		default:
		}
	}
	return deleted, err
}

func (p *opsFakePurger) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func TestReaperNilPurgerReturnsClosedDone(t *testing.T) {
	logger, _ := newOpsLogger()
	done := StartReaper(context.Background(), nil, 10*time.Millisecond, logger)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StartReaper with nil purger did not close done immediately")
	}
}

func TestReaperNonPositiveIntervalDefaultsWithoutImmediateTick(t *testing.T) {
	logger, buf := newOpsLogger()
	purger := &opsFakePurger{deleted: 1, callCh: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := StartReaper(ctx, purger, 0, logger)

	select {
	case <-purger.callCh:
		t.Fatal("reaper with interval <= 0 ticked immediately instead of using default interval")
	case <-time.After(50 * time.Millisecond):
	}
	if got := purger.callCount(); got != 0 {
		t.Fatalf("calls = %d, want 0", got)
	}
	if strings.TrimSpace(buf.String()) != "" {
		t.Fatalf("unexpected log output before first default tick: %s", buf.String())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper did not stop after context cancellation")
	}
}

func TestReaperPurgesOnTickLogsCountAndStopsCleanly(t *testing.T) {
	logger, buf := newOpsLogger()
	purger := &opsFakePurger{deleted: 7, callCh: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := StartReaper(ctx, purger, 10*time.Millisecond, logger)

	select {
	case <-purger.callCh:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("reaper did not tick")
	}

	rec := opsWaitForRecord(t, buf, 2*time.Second, func(r map[string]any) bool {
		return r["msg"] == "reaper: purged expired records"
	})
	if rec["level"] != "INFO" {
		t.Fatalf("purge log level = %v, want INFO", rec["level"])
	}
	if rec["deleted"] != float64(7) {
		t.Fatalf("deleted = %v, want 7", rec["deleted"])
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper did not stop after context cancellation")
	}
}

func TestReaperErrorLogsWarnAndContinues(t *testing.T) {
	logger, buf := newOpsLogger()
	purger := &opsFakePurger{
		err:    errors.New("db down"),
		callCh: make(chan struct{}, 16),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := StartReaper(ctx, purger, 10*time.Millisecond, logger)

	for i := 0; i < 2; i++ {
		select {
		case <-purger.callCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("reaper stopped after %d calls following error", i)
		}
	}
	if got := purger.callCount(); got < 2 {
		t.Fatalf("calls = %d, want repeated attempts", got)
	}

	rec := opsWaitForRecord(t, buf, 2*time.Second, func(r map[string]any) bool {
		return r["msg"] == "reaper: purge expired records failed"
	})
	if rec["level"] != "WARN" {
		t.Fatalf("error log level = %v, want WARN", rec["level"])
	}
	if errText := fmt.Sprint(rec["err"]); !strings.Contains(errText, "db down") {
		t.Fatalf("err = %q, want db down", errText)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper did not stop after context cancellation")
	}
}

func TestOpsServerServeHTTPLogsRequestsAndSkipsHealthyHealthz(t *testing.T) {
	logger, buf := newOpsLogger()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "ops-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := New(Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("ops-test-secret-key-32-bytes-long!"),
		InviteOnly:   true,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	ctx := context.Background()
	if _, err := srv.EnsureBootstrapAdmin(ctx, "opsowner", "opsowner@example.com", "supersecret123"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	u, err := pg.GetUserByHandle(ctx, "opsowner")
	if err != nil {
		t.Fatalf("GetUserByHandle: %v", err)
	}
	plainTok, prefix, hash := NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{
		UserID:      u.ID,
		Name:        "ops-test",
		TokenPrefix: prefix,
		TokenHash:   hash,
		Scopes:      "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}

	resp, err := ts.Client().Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}
	if strings.TrimSpace(buf.String()) != "" {
		t.Fatalf("healthy /healthz should not log, got: %s", buf.String())
	}

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/whoami?token=secret123", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+plainTok)
	req.Header.Set("X-Cloud-Trace-Context", "trace-real-1/9;o=1")
	resp, err = ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/whoami: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/v1/whoami status = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(buf.String(), "secret123") {
		t.Fatalf("log output leaked query secret: %s", buf.String())
	}
	if strings.Contains(buf.String(), plainTok) {
		t.Fatalf("log output leaked bearer token: %s", buf.String())
	}
	rec := opsWaitForRecord(t, buf, 2*time.Second, func(r map[string]any) bool {
		return r["msg"] == "http request" && r["path"] == "/api/v1/whoami"
	})
	if rec["status"] != float64(200) {
		t.Fatalf("status = %v, want 200", rec["status"])
	}
	if rec["user"] != "opsowner" {
		t.Fatalf("user = %v, want opsowner", rec["user"])
	}
	if rec["trace"] != "trace-real-1" {
		t.Fatalf("trace = %v, want trace-real-1", rec["trace"])
	}
}
