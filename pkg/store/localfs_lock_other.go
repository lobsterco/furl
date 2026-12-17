//go:build !unix

package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"
)

// acquireLock falls back to an exclusive-create lock file on platforms without
// flock. The in-process mutex still serializes goroutines within one LocalFS.
func (s *LocalFS) acquireLock(ctx context.Context) (func(), error) {
	backoff := time.Millisecond
	for {
		f, err := os.OpenFile(s.lockf, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(s.lockf) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 25*time.Millisecond {
			backoff *= 2
		}
	}
}
