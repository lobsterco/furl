//go:build !darwin && !linux

package workspace

import "os"

// FileInode is unavailable on this platform.
func FileInode(fi os.FileInfo) int64 { return 0 }

// FileChangeTimeNS is unavailable on this platform.
func FileChangeTimeNS(fi os.FileInfo) int64 { return 0 }
