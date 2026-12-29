package store

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
)

type flakyStore struct {
	Store
	failRemaining atomic.Int32
	failErr       error
	calls         atomic.Int32
	probed        atomic.Bool
}

func (f *flakyStore) maybeFail() error {
	f.calls.Add(1)
	if f.failRemaining.Add(-1) >= 0 {
		return f.failErr
	}
	return nil
}

func (f *flakyStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := f.maybeFail(); err != nil {
		return nil, "", err
	}
	return f.Store.Get(ctx, key)
}

func (f *flakyStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := f.maybeFail(); err != nil {
		return nil, err
	}
	return f.Store.GetRange(ctx, key, offset, length)
}

func (f *flakyStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	// Simulate partial read of r before failing mid-upload!
	if err := f.maybeFail(); err != nil {
		var tmp [4]byte
		_, _ = r.Read(tmp[:])
		return "", err
	}
	return f.Store.PutIfAbsent(ctx, key, r)
}

func (f *flakyStore) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	if err := f.maybeFail(); err != nil {
		var tmp [4]byte
		_, _ = r.Read(tmp[:])
		return "", err
	}
	return f.Store.CompareAndSwap(ctx, key, expectedETag, r)
}

func (f *flakyStore) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if err := f.maybeFail(); err != nil {
		return nil, err
	}
	return f.Store.List(ctx, prefix)
}

func (f *flakyStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, error) {
	if err := f.maybeFail(); err != nil {
		return nil, err
	}
	return f.Store.ListAfter(ctx, prefix, startAfter)
}

func (f *flakyStore) Delete(ctx context.Context, key string) error {
	if err := f.maybeFail(); err != nil {
		return err
	}
	return f.Store.Delete(ctx, key)
}

func (f *flakyStore) ProbeConditionalWrites(ctx context.Context) error {
	f.probed.Store(true)
	return nil
}

func TestRetryStoreRewindsAndRecovers(t *testing.T) {
	ctx := context.Background()
	local, err := NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	flaky := &flakyStore{
		Store:   local,
		failErr: fmt.Errorf("s3: status code: 503 ServiceUnavailable"),
	}
	var sleeps int
	rs := WithRetry(flaky, RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		Sleep: func(ctx context.Context, d time.Duration) error {
			sleeps++
			return nil
		},
	})

	// PutIfAbsent fails twice mid-stream (consuming 4 bytes each time); retry must rewind and store full payload!
	flaky.failRemaining.Store(2)
	payload := []byte("hello-resumable-retry-payload!")
	etag, err := rs.PutIfAbsent(ctx, "chunks/packs/p1.pack", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("PutIfAbsent retry failed: %v", err)
	}
	if etag == "" || sleeps != 2 {
		t.Fatalf("etag=%q sleeps=%d, want non-empty and 2 sleeps", etag, sleeps)
	}

	// Verify stored bytes were NOT truncated by earlier failed reads.
	flaky.failRemaining.Store(1)
	rc, _, err := rs.Get(ctx, "chunks/packs/p1.pack")
	if err != nil {
		t.Fatalf("Get retry failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("stored payload = %q, want %q", got, payload)
	}

	// CompareAndSwap also rewinds & recovers.
	flaky.failRemaining.Store(2)
	payload2 := []byte("updated-cas-body-12345")
	if _, err := rs.CompareAndSwap(ctx, "chunks/packs/p1.pack", etag, bytes.NewReader(payload2)); err != nil {
		t.Fatalf("CAS retry failed: %v", err)
	}
	rc2, _, err := local.Get(ctx, "chunks/packs/p1.pack")
	if err != nil {
		t.Fatal(err)
	}
	got2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if !bytes.Equal(got2, payload2) {
		t.Fatalf("CAS payload = %q, want %q", got2, payload2)
	}

	// Non-seekable reader does NOT retry and returns the real underlying error immediately.
	flaky.calls.Store(0)
	flaky.failRemaining.Store(3)
	_, err = rs.PutIfAbsent(ctx, "chunks/packs/nonseek.pack", io.NopCloser(bytes.NewReader(payload)))
	if err == nil || !IsRetryable(err) {
		t.Fatalf("expected original transient error for non-seekable reader, got %v", err)
	}
	if flaky.calls.Load() != 1 {
		t.Fatalf("non-seekable reader called %d times, want 1", flaky.calls.Load())
	}

	// Permanent sentinels and non-retryable GCS errors are NEVER retried.
	for _, perm := range []error{
		ErrNotFound,
		ErrAlreadyExists,
		ErrPreconditionFailed,
		ErrInvalidKey,
		ErrNoBucket,
		ErrPermissionDenied,
		context.Canceled,
		&googleapi.Error{Code: 400, Message: "invalid throttling parameter"},
		&googleapi.Error{Code: 403, Message: "Access Denied"},
		&googleapi.Error{Code: 412, Message: "conditionNotMet"},
	} {
		if IsRetryable(perm) {
			t.Fatalf("IsRetryable(%v) = true, want false", perm)
		}
	}
	for _, trans := range []error{
		io.ErrUnexpectedEOF,
		syscall.ECONNRESET,
		fmt.Errorf("HTTP 429 Too Many Requests"),
		fmt.Errorf("SlowDown"),
		&googleapi.Error{Code: 408, Message: "Request Timeout"},
		&googleapi.Error{Code: 429, Message: "Rate Limit Exceeded"},
		&googleapi.Error{Code: 500, Message: "Backend Error"},
		&googleapi.Error{Code: 502, Message: "Bad Gateway"},
		&googleapi.Error{Code: 503, Message: "Service Unavailable"},
		&googleapi.Error{Code: 504, Message: "Gateway Timeout"},
	} {
		if !IsRetryable(trans) {
			t.Fatalf("IsRetryable(%v) = false, want true", trans)
		}
	}

	// ConditionalProber is preserved through RetryStore.
	prober, ok := rs.(ConditionalProber)
	if !ok {
		t.Fatal("RetryStore must implement ConditionalProber")
	}
	if err := prober.ProbeConditionalWrites(ctx); err != nil || !flaky.probed.Load() {
		t.Fatalf("ProbeConditionalWrites not forwarded: err=%v probed=%v", err, flaky.probed.Load())
	}
}
