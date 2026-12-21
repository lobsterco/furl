package store

import (
	"context"
	"errors"
	"io"
	"math/rand"
	"net"
	"strings"
	"syscall"
	"time"

	"google.golang.org/api/googleapi"
)

// RetryPolicy configures automatic retries for transient object-store errors.
type RetryPolicy struct {
	// MaxAttempts is the total number of attempts (>= 1). Defaults to 5.
	MaxAttempts int
	// BaseDelay is the initial backoff before attempt 2. Defaults to 150ms.
	BaseDelay time.Duration
	// MaxDelay caps exponential backoff. Defaults to 5s.
	MaxDelay time.Duration
	// IsRetryable optionally overrides transient-error classification.
	IsRetryable func(error) bool
	// Sleep optionally overrides context-aware backoff sleep (useful in tests).
	Sleep func(ctx context.Context, d time.Duration) error
}

// DefaultRetryPolicy returns sensible exponential backoff settings for S3, R2, and GCS.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: 5,
		BaseDelay:   150 * time.Millisecond,
		MaxDelay:    5 * time.Second,
	}
}

func normalizeRetryPolicy(p RetryPolicy) RetryPolicy {
	def := DefaultRetryPolicy()
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = def.MaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = def.BaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = def.MaxDelay
	}
	if p.IsRetryable == nil {
		p.IsRetryable = IsRetryable
	}
	if p.Sleep == nil {
		p.Sleep = defaultSleep
	}
	return p
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// IsRetryable reports whether err looks like a transient network or object-store
// failure safe to retry. Semantic store sentinels (NotFound, AlreadyExists,
// PreconditionFailed, InvalidKey, NoBucket, PermissionDenied) and context
// cancellations are never retried.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrAlreadyExists) ||
		errors.Is(err, ErrPreconditionFailed) ||
		errors.Is(err, ErrInvalidKey) ||
		errors.Is(err, ErrNoBucket) ||
		errors.Is(err, ErrPermissionDenied) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// Check HTTP status codes from GCS (*googleapi.Error) and AWS SDK / HTTP errors.
	var gapiErr *googleapi.Error
	if errors.As(err, &gapiErr) {
		switch gapiErr.Code {
		case 408, 429, 500, 502, 503, 504:
			return true
		case 400, 401, 403, 404, 409, 412, 416:
			return false
		}
	}
	var statusCoder interface{ HTTPStatusCode() int }
	if errors.As(err, &statusCoder) {
		switch statusCoder.HTTPStatusCode() {
		case 408, 429, 500, 502, 503, 504:
			return true
		case 400, 401, 403, 404, 409, 412, 416:
			return false
		}
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"status code: 429",
		"status code: 500",
		"status code: 502",
		"status code: 503",
		"status code: 504",
		"http 429",
		"http 500",
		"http 502",
		"http 503",
		"http 504",
		"slowdown",
		"serviceunavailable",
		"service unavailable",
		"internalerror",
		"internal error",
		"throttl",
		"connection reset",
		"broken pipe",
		"tls handshake timeout",
		"unexpected eof",
		"too many requests",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// RetryStore wraps a Store with bounded exponential-backoff retries on
// transient failures while preserving ConditionalProber when supported.
type RetryStore struct {
	base   Store
	policy RetryPolicy
}

// WithRetry wraps base with transient-error retries using policy.
func WithRetry(base Store, policy RetryPolicy) Store {
	if base == nil {
		return nil
	}
	return &RetryStore{
		base:   base,
		policy: normalizeRetryPolicy(policy),
	}
}

func (s *RetryStore) backoff(attempt int) time.Duration {
	d := s.policy.BaseDelay
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= s.policy.MaxDelay {
			d = s.policy.MaxDelay
			break
		}
	}
	if d > s.policy.MaxDelay {
		d = s.policy.MaxDelay
	}
	// Add +/- 25% jitter so concurrent workers don't synchronize retries.
	jitter := 0.75 + rand.Float64()*0.5
	return time.Duration(float64(d) * jitter)
}

func (s *RetryStore) do(ctx context.Context, fn func(attempt int) error) error {
	var lastErr error
	for attempt := 1; attempt <= s.policy.MaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := fn(attempt)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == s.policy.MaxAttempts || !s.policy.IsRetryable(err) {
			return err
		}
		if sleepErr := s.policy.Sleep(ctx, s.backoff(attempt)); sleepErr != nil {
			return sleepErr
		}
	}
	return lastErr
}

func (s *RetryStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	var (
		rc   io.ReadCloser
		etag string
	)
	err := s.do(ctx, func(int) error {
		var e error
		rc, etag, e = s.base.Get(ctx, key)
		return e
	})
	return rc, etag, err
}

func (s *RetryStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := s.do(ctx, func(int) error {
		var e error
		rc, e = s.base.GetRange(ctx, key, offset, length)
		return e
	})
	return rc, err
}

func (s *RetryStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	rs, seekable := r.(io.ReadSeeker)
	var startOff int64
	if seekable {
		off, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			seekable = false
		} else {
			startOff = off
		}
	}
	if !seekable {
		return s.base.PutIfAbsent(ctx, key, r)
	}
	var etag string
	err := s.do(ctx, func(attempt int) error {
		if attempt > 1 {
			if _, serr := rs.Seek(startOff, io.SeekStart); serr != nil {
				return serr
			}
		}
		var e error
		etag, e = s.base.PutIfAbsent(ctx, key, r)
		return e
	})
	return etag, err
}

func (s *RetryStore) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	rs, seekable := r.(io.ReadSeeker)
	var startOff int64
	if seekable {
		off, err := rs.Seek(0, io.SeekCurrent)
		if err != nil {
			seekable = false
		} else {
			startOff = off
		}
	}
	if !seekable {
		return s.base.CompareAndSwap(ctx, key, expectedETag, r)
	}
	var etag string
	err := s.do(ctx, func(attempt int) error {
		if attempt > 1 {
			if _, serr := rs.Seek(startOff, io.SeekStart); serr != nil {
				return serr
			}
		}
		var e error
		etag, e = s.base.CompareAndSwap(ctx, key, expectedETag, r)
		return e
	})
	return etag, err
}

func (s *RetryStore) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	err := s.do(ctx, func(int) error {
		var e error
		out, e = s.base.List(ctx, prefix)
		return e
	})
	return out, err
}

func (s *RetryStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	err := s.do(ctx, func(int) error {
		var e error
		out, e = s.base.ListAfter(ctx, prefix, startAfter)
		return e
	})
	return out, err
}

// ListPage forwards bounded pagination to the underlying PageLister, falling
// back to ListAfter for wrapped stores without native pagination support.
func (s *RetryStore) ListPage(ctx context.Context, prefix, startAfter string, limit int) ([]ObjectInfo, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	if pl := AsPageLister(s.base); pl != nil {
		var (
			out       []ObjectInfo
			truncated bool
		)
		err := s.do(ctx, func(int) error {
			var e error
			out, truncated, e = pl.ListPage(ctx, prefix, startAfter, limit)
			return e
		})
		return out, truncated, err
	}
	var out []ObjectInfo
	err := s.do(ctx, func(int) error {
		var e error
		out, e = s.base.ListAfter(ctx, prefix, startAfter)
		return e
	})
	if err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

func (s *RetryStore) Delete(ctx context.Context, key string) error {
	return s.do(ctx, func(int) error {
		return s.base.Delete(ctx, key)
	})
}

// Unwrap returns the underlying Store wrapped by RetryStore.
func (s *RetryStore) Unwrap() Store { return s.base }

// Sub derives a retry-wrapped child store under prefix when supported.
func (s *RetryStore) Sub(prefix string) (Store, error) {
	sub, err := SubStore(s.base, prefix)
	if err != nil {
		return nil, err
	}
	return WithRetry(sub, s.policy), nil
}

// PrefetchPutURLs forwards to the underlying store when it implements PutPrefetcher.
func (s *RetryStore) PrefetchPutURLs(ctx context.Context, keys []string) error {
	pf := AsPutPrefetcher(s.base)
	if pf == nil {
		return nil
	}
	return s.do(ctx, func(int) error {
		return pf.PrefetchPutURLs(ctx, keys)
	})
}

// PrefetchGetURLs forwards to the underlying store when it implements GetPrefetcher.
func (s *RetryStore) PrefetchGetURLs(ctx context.Context, keys []string) error {
	pf := AsGetPrefetcher(s.base)
	if pf == nil {
		return nil
	}
	return s.do(ctx, func(int) error {
		return pf.PrefetchGetURLs(ctx, keys)
	})
}

// PreflightPush forwards to the underlying store when it implements PushPreflighter.
func (s *RetryStore) PreflightPush(ctx context.Context, branch string, signed bool) error {
	if pf, ok := s.base.(PushPreflighter); ok {
		return s.do(ctx, func(int) error {
			return pf.PreflightPush(ctx, branch, signed)
		})
	}
	return nil
}

// ProbeConditionalWrites forwards to the underlying store when it implements ConditionalProber.
func (s *RetryStore) ProbeConditionalWrites(ctx context.Context) error {
	if p, ok := s.base.(ConditionalProber); ok {
		return p.ProbeConditionalWrites(ctx)
	}
	return nil
}

// SkipConditionalWriteProbe forwards to the underlying store's provider policy.
func (s *RetryStore) SkipConditionalWriteProbe() bool {
	if p, ok := s.base.(ConditionalProbeSkipper); ok {
		return p.SkipConditionalWriteProbe()
	}
	return false
}
