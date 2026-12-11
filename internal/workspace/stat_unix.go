//go:build darwin || linux

package workspace

import (
	"os"
	"syscall"
)

// FileInode returns the inode number used by the stat cache to notice that a
// path was replaced even when size and mtime happen to match.
func FileInode(fi os.FileInfo) int64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return int64(st.Ino)
}
