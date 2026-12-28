//go:build darwin || linux

package repo

import (
	"errors"
	"os"
	"syscall"
)

// syncOutputDir flushes the output directory after an atomic rename so the new
// directory entry is durable.
func syncOutputDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	if closeErr := d.Close(); syncErr == nil {
		syncErr = closeErr
	}
	if errors.Is(syncErr, syscall.EINVAL) || errors.Is(syncErr, syscall.ENOTSUP) {
		return nil
	}
	return syncErr
}
