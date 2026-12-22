package repo

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var inProcessBranchLocks sync.Map // lock path -> chan struct{} semaphore

func acquireInProcessBranchLock(ctx context.Context, path string) (func(), error) {
	v, _ := inProcessBranchLocks.LoadOrStore(path, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// lockBranch serializes branch-mutating operations (create/new/fork,
// EnsureCheckout, switch, drop, delete) for one branch name across goroutines
// and processes. The lock file lives under .furl/locks and is ignored by
// status scans.
func (r *Repo) lockBranch(ctx context.Context, branch string) (func(), error) {
	sum := sha256.Sum256([]byte(branch))
	dir := filepath.Join(r.RepoRoot, ".furl", "locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, fmt.Sprintf("branch-%x.lock", sum[:12]))
	unlockLocal, err := acquireInProcessBranchLock(ctx, path)
	if err != nil {
		return nil, err
	}
	unlockFile, err := acquireFileLock(ctx, path)
	if err != nil {
		unlockLocal()
		return nil, err
	}
	return func() {
		unlockFile()
		unlockLocal()
	}, nil
}
