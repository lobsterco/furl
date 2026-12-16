package hub

import (
	"net/http"
	"strings"
)

const hubAPIContentSecurityPolicy = "default-src 'none'; frame-ancestors 'none'"

// hubHTMLContentSecurityPolicy returns the baseline Content-Security-Policy
// for Hub HTML pages. Inline scripts/styles are still present in page
// templates and inline event handlers, so 'unsafe-inline' is required until
// those are fully extracted. DuckDB-WASM is only allowed when explicitly
// enabled via Config.EnableDuckDB.
func hubHTMLContentSecurityPolicy(enableDuckDB bool) string {
	scriptSrc := "'self' 'unsafe-inline'"
	extra := ""
	if enableDuckDB {
		scriptSrc += " https://cdn.jsdelivr.net 'wasm-unsafe-eval'"
		extra = "; connect-src 'self' https://cdn.jsdelivr.net; worker-src 'self' blob:"
	}
	return "default-src 'self'" +
		"; base-uri 'self'" +
		"; form-action 'self'" +
		"; frame-ancestors 'none'" +
		"; object-src 'none'" +
		"; img-src 'self' data: blob:" +
		"; media-src 'self' data: blob:" +
		"; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com" +
		"; font-src 'self' https://fonts.gstatic.com" +
		"; script-src " + scriptSrc +
		extra
}

// applyHubSecurityHeaders sets the default Hub Content-Security-Policy before a
// handler runs. Handlers that serve untrusted bytes (/raw/, /badge/, shared
// diff assets) replace it with their stricter sandbox policy.
func applyHubSecurityHeaders(w http.ResponseWriter, r *http.Request, enableDuckDB bool) {
	if w == nil || r == nil {
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Security-Policy", hubAPIContentSecurityPolicy)
		return
	}
	w.Header().Set("Content-Security-Policy", hubHTMLContentSecurityPolicy(enableDuckDB))
}

// withHubSecurityHeaders wraps next with applyHubSecurityHeaders.
func withHubSecurityHeaders(next http.Handler, enableDuckDB bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		applyHubSecurityHeaders(w, r, enableDuckDB)
		next.ServeHTTP(w, r)
	})
}
