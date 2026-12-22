//go:build !unix

package repo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"
)

// acquireFileLock falls back to an exclusive-create lock file on platforms
// without flock.
func acquireFileLock(ctx context.Context, path string) (func(), error) {
	backoff := time.Millisecond
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path) }, nil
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
