package hub

import (
	"context"
	"log/slog"
	"time"
)

// DefaultReaperInterval is the default cadence for purging expired Hub records.
const DefaultReaperInterval = 30 * time.Minute

// ExpiredRecordPurger is optionally implemented by the Hub DB store to purge
// expired sessions, email_tokens, device_codes, and shared_diffs.
type ExpiredRecordPurger interface {
	PurgeExpiredRecords(ctx context.Context) (int64, error)
}

// StartReaper runs a background loop that periodically purges expired records.
// The loop stops cleanly when ctx is canceled and closes the returned done
// channel so graceful shutdown can wait for it.
func StartReaper(ctx context.Context, purger ExpiredRecordPurger, interval time.Duration, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	if purger == nil {
		close(done)
		return done
	}
	if interval <= 0 {
		interval = DefaultReaperInterval
	}
	if logger == nil {
		logger = slog.Default()
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tickCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				n, err := purger.PurgeExpiredRecords(tickCtx)
				cancel()
				if err != nil {
					logger.Warn("reaper: purge expired records failed", "err", err)
					continue
				}
				if n > 0 {
					logger.Info("reaper: purged expired records", "deleted", n)
				}
			}
		}
	}()
	return done
}
