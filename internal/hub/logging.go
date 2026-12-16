package hub

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

type ctxKeyLogInfo struct{}

// requestLogInfo carries request-scoped metadata filled in during dispatch
// (currently the authenticated user handle) back to the access logger.
type requestLogInfo struct {
	user string
}

func requestLogInfoFromContext(ctx context.Context) *requestLogInfo {
	info, _ := ctx.Value(ctxKeyLogInfo{}).(*requestLogInfo)
	return info
}

// statusResponseWriter records the status code and response size for access
// logging while preserving streaming support (http.Flusher via Flush and
// http.ResponseController via Unwrap).
type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *statusResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusResponseWriter) Flush() {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// cloudTraceID extracts the trace ID from Cloud Run's X-Cloud-Trace-Context
// header (format: TRACE_ID/SPAN_ID;o=TRACE_TRUE).
func cloudTraceID(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("X-Cloud-Trace-Context"))
	if raw == "" {
		return ""
	}
	if i := strings.IndexByte(raw, ';'); i >= 0 {
		raw = raw[:i]
	}
	if i := strings.IndexByte(raw, '/'); i >= 0 {
		raw = raw[:i]
	}
	return strings.TrimSpace(raw)
}

func logAccess(logger *slog.Logger, w *statusResponseWriter, r *http.Request, start time.Time, info *requestLogInfo) {
	if (r.URL.Path == "/health" || r.URL.Path == "/healthz") && w.status == http.StatusOK {
		return
	}
	attrs := []any{
		"method", r.Method,
		"path", r.URL.Path, // never log r.URL.RawQuery: may contain tokens/codes
		"status", w.status,
		"duration_ms", time.Since(start).Milliseconds(),
		"bytes", w.bytes,
		"ip", clientIP(r),
	}
	if trace := cloudTraceID(r); trace != "" {
		attrs = append(attrs, "trace", trace)
	}
	if info != nil && info.user != "" {
		attrs = append(attrs, "user", info.user)
	}
	logger.Info("http request", attrs...)
}

// newAccessLogHandler wraps next with panic recovery and structured HTTP access
// logging.
func newAccessLogHandler(next http.Handler, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lw := &statusResponseWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		info := &requestLogInfo{}
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyLogInfo{}, info))
		defer func() {
			if rec := recover(); rec != nil {
				attrs := []any{
					"panic", fmt.Sprint(rec),
					"stack", string(debug.Stack()),
					"method", r.Method,
					"path", r.URL.Path, // omit query string (may contain secrets)
					"ip", clientIP(r),
				}
				if trace := cloudTraceID(r); trace != "" {
					attrs = append(attrs, "trace", trace)
				}
				logger.Error("panic recovered", attrs...)
				if !lw.wroteHeader {
					http.Error(lw, "Internal Server Error", http.StatusInternalServerError)
				}
			}
			logAccess(logger, lw, r, start, info)
		}()
		next.ServeHTTP(lw, r)
	})
}
