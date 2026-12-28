//go:build darwin

package workspace

import (
	"os"
	"syscall"
)

// FileChangeTimeNS returns the inode change time (ctime) used by local caches
// to notice content or metadata changes even when mtime was restored.
func FileChangeTimeNS(fi os.FileInfo) int64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return int64(st.Ctimespec.Sec)*1_000_000_000 + int64(st.Ctimespec.Nsec)
}
