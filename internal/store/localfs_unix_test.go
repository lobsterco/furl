//go:build unix

package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalFSStaleLockFileDoesNotDeadlock(t *testing.T) {
	root := t.TempDir()
	locks := filepath.Join(root, ".locks")
	if err := os.MkdirAll(locks, 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulate a lock file left behind by a crashed process.
	if err := os.WriteFile(filepath.Join(locks, "global.lock"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	lf, err := NewLocalFS(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := lf.PutIfAbsent(ctx, "refs/branches/main", strings.NewReader("ok")); err != nil {
		t.Fatalf("PutIfAbsent with stale lock file: %v", err)
	}
}
