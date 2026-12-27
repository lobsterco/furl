package repo

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestRunScanPendingBatchRunsAllItems(t *testing.T) {
	var count atomic.Int64
	err := runScanPendingBatch(context.Background(), 4, 50, func(ctx context.Context, i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		count.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("runScanPendingBatch: %v", err)
	}
	if got := count.Load(); got != 50 {
		t.Fatalf("processed %d items, want 50", got)
	}
}

func TestRunScanPendingBatchPropagatesError(t *testing.T) {
	boom := errors.New("boom")
	err := runScanPendingBatch(context.Background(), 4, 100, func(ctx context.Context, i int) error {
		if i == 42 {
			return boom
		}
		return nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("runScanPendingBatch error = %v, want %v", err, boom)
	}
}

func TestRunScanPendingBatchReportsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int64
	err := runScanPendingBatch(ctx, 4, 100, func(fctx context.Context, i int) error {
		if calls.Add(1) == 1 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-batch cancellation error = %v, want context.Canceled", err)
	}

	// A batch canceled before any worker runs must also report cancellation
	// rather than returning an empty successful result.
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	called := false
	err = runScanPendingBatch(canceled, 4, 10, func(context.Context, int) error {
		called = true
		return nil
	})
	if !errors.Is(err, context.Canceled) || called {
		t.Fatalf("pre-canceled batch = %v called=%v, want context.Canceled without running", err, called)
	}
}
