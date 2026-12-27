//go:build !unix

package workspace

// lockStateFile is a no-op on platforms without flock; the in-process DB mutex
// still serializes goroutines within one process.
func lockStateFile(repoRoot string, exclusive bool) (func(), error) {
	return func() {}, nil
}
