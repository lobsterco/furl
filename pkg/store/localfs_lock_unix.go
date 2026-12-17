//go:build unix

package store

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// acquireLock takes an advisory OS-level lock on .locks/global.lock. The kernel
// releases flock automatically if the process dies, so a crashed writer can
// never leave a stale lock that deadlocks the repository.
func (s *LocalFS) acquireLock(ctx context.Context) (func(), error) {
	f, err := os.OpenFile(s.lockf, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	backoff := time.Millisecond
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 25*time.Millisecond {
			backoff *= 2
		}
	}
}
