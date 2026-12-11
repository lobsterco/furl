//go:build darwin

package workspace

import "golang.org/x/sys/unix"

// cloneFile uses APFS copy-on-write cloning.
func cloneFile(src, dst string) error {
	return unix.Clonefile(src, dst, 0)
}
