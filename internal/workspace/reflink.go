package workspace

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// errReflinkUnsupported is returned by the platform cloner when the
// filesystem cannot do copy-on-write clones.
var errReflinkUnsupported = errors.New("workspace: reflink unsupported")

// CopyFile copies src to dst, creating parent directories.
func CopyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	fi, err := in.Stat()
	if err != nil {
		return err
	}
	mode := fi.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		return err
	}
	renamed = true
	return nil
}

// CloneOrCopy materializes dst from src using a copy-on-write reflink when the
// filesystem supports it, falling back to a byte copy. It never hardlinks:
// writable workspace files must have independent inodes so mutating one
// checkout can never corrupt another.
func CloneOrCopy(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	_ = os.Remove(dst)
	if err := cloneFile(src, dst); err == nil {
		return nil
	}
	return CopyFile(src, dst)
}
