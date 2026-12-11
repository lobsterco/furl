//go:build linux

package workspace

import (
	"os"

	"golang.org/x/sys/unix"
)

// cloneFile uses the FICLONE ioctl (Btrfs, XFS with reflink support).
func cloneFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()

	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		return err
	}
	return out.Sync()
}
