//go:build !darwin && !linux

package repo

// syncOutputDir is a no-op where directory fsync is unavailable.
func syncOutputDir(dir string) error { return nil }
