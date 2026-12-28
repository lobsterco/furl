package repo

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lobsterco/furl/internal/workspace"
)

// scanDirEntry is one directory entry read during a working-tree scan. Platform
// readers may populate stat metadata in bulk (Darwin getattrlistbulk) so the
// scan avoids a per-file lstat syscall; otherwise fileMeta falls back to
// DirEntry.Info/os.Lstat.
type scanDirEntry struct {
	name   string
	isDir  bool
	ready  bool
	de     fs.DirEntry
	isLink bool
	mode   uint32
	mtime  int64
	ctime  int64
	size   int64
	inode  int64
}

type scanFileMeta struct {
	mode      uint32
	isSymlink bool
	mtimeNS   int64
	ctimeNS   int64
	size      int64
	inode     int64
}

func (e *scanDirEntry) fileMeta(dirAbs, name string) (scanFileMeta, error) {
	if e.ready {
		return scanFileMeta{
			mode:      e.mode,
			isSymlink: e.isLink,
			mtimeNS:   e.mtime,
			ctimeNS:   e.ctime,
			size:      e.size,
			inode:     e.inode,
		}, nil
	}
	var (
		info os.FileInfo
		err  error
	)
	if e.de != nil {
		info, err = e.de.Info()
	} else {
		info, err = os.Lstat(filepath.Join(dirAbs, name))
	}
	if err != nil {
		return scanFileMeta{}, err
	}
	mode := uint32(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	return scanFileMeta{
		mode:      mode,
		isSymlink: info.Mode()&os.ModeSymlink != 0,
		mtimeNS:   info.ModTime().UnixNano(),
		ctimeNS:   workspace.FileChangeTimeNS(info),
		size:      info.Size(),
		inode:     workspace.FileInode(info),
	}, nil
}

func readScanDirGeneric(abs string) ([]scanDirEntry, error) {
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := make([]scanDirEntry, len(des))
	for i, de := range des {
		out[i] = scanDirEntry{name: de.Name(), isDir: de.IsDir(), de: de}
	}
	return out, nil
}
