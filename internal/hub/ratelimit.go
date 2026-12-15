package hub

import (
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// rateLimiter is a zero-dependency, concurrency-safe in-memory token bucket
// keyed by an arbitrary string (typically a client IP or login identifier).
// Stale buckets are swept automatically and the map is hard-capped so memory
// stays bounded even under a spray of unique keys.
type rateLimiter struct {
	mu           sync.Mutex
	buckets      map[string]*rateBucket
	capacity     float64
	refillPerSec float64
	lastSweep    time.Time
	maxBuckets   int
	staleAfter   time.Duration
	now          func() time.Time
}

type rateBucket struct {
	tokens float64
	last   time.Time
}

const maxRateLimitBuckets = 16384

func newRateLimiter(capacity int, window time.Duration) *rateLimiter {
	if capacity <= 0 {
		capacity = 10
	}
	if window <= 0 {
		window = time.Minute
	}
	staleAfter := 3 * window
	if staleAfter < 3*time.Minute {
		staleAfter = 3 * time.Minute
	}
	return &rateLimiter{
		buckets:      make(map[string]*rateBucket),
		capacity:     float64(capacity),
		refillPerSec: float64(capacity) / window.Seconds(),
		maxBuckets:   maxRateLimitBuckets,
		staleAfter:   staleAfter,
		now:          time.Now,
	}
}

// Allow consumes one token for key. When denied, retryAfter is the minimum
// wait until another token becomes available.
func (l *rateLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	now := time.Now
	if l.now != nil {
		now = l.now
	}
	return l.allowAt(key, now())
}

func (l *rateLimiter) allowAt(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= time.Minute {
		l.sweepStaleLocked(now)
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxBuckets {
			l.evictAtCapacityLocked(now)
		}
		b = &rateBucket{tokens: l.capacity, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * l.refillPerSec
		if b.tokens > l.capacity {
			b.tokens = l.capacity
		}
		b.last = now
	}
	if b.tokens < 1 {
		waitSec := (1 - b.tokens) / l.refillPerSec
		retry := time.Duration(math.Ceil(waitSec)) * time.Second
		if retry < time.Second {
			retry = time.Second
		}
		return false, retry
	}
	b.tokens--
	return true, 0
}

// sweepStaleLocked removes buckets untouched for staleAfter. It runs on a
// 1-minute cadence from allowAt.
func (l *rateLimiter) sweepStaleLocked(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.last) > l.staleAfter {
			delete(l.buckets, k)
		}
	}
}

// evictAtCapacityLocked frees room when the map is full by sweeping stale
// buckets and, if still full, deleting the oldest 10% of entries (minimum 1).
func (l *rateLimiter) evictAtCapacityLocked(now time.Time) {
	l.sweepStaleLocked(now)
	if len(l.buckets) < l.maxBuckets {
		return
	}
	batch := l.maxBuckets / 10
	if batch < 1 {
		batch = 1
	}
	type entry struct {
		key  string
		last time.Time
	}
	entries := make([]entry, 0, len(l.buckets))
	for k, b := range l.buckets {
		entries = append(entries, entry{key: k, last: b.last})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].last.Before(entries[j].last) })
	for i := 0; i < batch && i < len(entries); i++ {
		delete(l.buckets, entries[i].key)
	}
}

// clientIP resolves the best-effort client IP for rate limiting. Cloud Run's
// front end appends the real client IP to the right end of X-Forwarded-For, so
// take the rightmost valid IP across every header value; fall back to
// RemoteAddr.
func clientIP(r *http.Request) string {
	var candidates []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				candidates = append(candidates, s)
			}
		}
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		if ip := parseClientIP(candidates[i]); ip != "" {
			return ip
		}
	}
	if ip := parseClientIP(strings.TrimSpace(r.RemoteAddr)); ip != "" {
		return ip
	}
	if addr := strings.TrimSpace(r.RemoteAddr); addr != "" {
		return addr
	}
	return "unknown"
}

func parseClientIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	if ip := net.ParseIP(raw); ip != nil {
		return ip.String()
	}
	return ""
}

// checkRateLimit emits a 429 with Retry-After when limiter denies key.
func (s *Server) checkRateLimit(w http.ResponseWriter, r *http.Request, limiter *rateLimiter, key string, api bool) bool {
	allowed, retryAfter := limiter.Allow(key)
	if allowed {
		return true
	}
	secs := int(math.Ceil(retryAfter.Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	w.Header().Set("Cache-Control", "no-store")
	if api {
		writeJSONError(w, http.StatusTooManyRequests, "too many requests, please try again later")
	} else {
		http.Error(w, "too many requests, please try again later", http.StatusTooManyRequests)
	}
	return false
}
