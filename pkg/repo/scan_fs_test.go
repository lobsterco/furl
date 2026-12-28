package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
)

func TestReadScanDirMetaMatchesLstat(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", []byte("hello\n"))
	writeFile(t, dir, "exec.sh", []byte("#!/bin/sh\n"))
	if err := os.Chmod(filepath.Join(dir, "exec.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	// Enough entries to span multiple getattrlistbulk return batches.
	for i := 0; i < 1000; i++ {
		writeFile(t, dir, fmt.Sprintf("f%04d.txt", i), []byte("x"))
	}

	entries, err := readScanDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1004 {
		t.Fatalf("entries = %d, want 1004", len(entries))
	}
	for i := range entries {
		ent := &entries[i]
		if ent.name == "." || ent.name == ".." {
			t.Fatalf("unexpected entry %q", ent.name)
		}
		if runtime.GOOS == "darwin" && !ent.ready {
			t.Fatalf("%s: bulk metadata not populated", ent.name)
		}
		abs := filepath.Join(dir, ent.name)
		info, err := os.Lstat(abs)
		if err != nil {
			t.Fatalf("lstat %s: %v", ent.name, err)
		}
		if ent.isDir != info.IsDir() {
			t.Fatalf("%s: isDir = %v, want %v", ent.name, ent.isDir, info.IsDir())
		}
		if info.IsDir() {
			continue
		}
		meta, err := ent.fileMeta(dir, ent.name)
		if err != nil {
			t.Fatal(err)
		}
		wantMode := uint32(0o644)
		if info.Mode()&0o111 != 0 {
			wantMode = 0o755
		}
		if meta.mode != wantMode {
			t.Fatalf("%s: mode = %o, want %o", ent.name, meta.mode, wantMode)
		}
		if meta.isSymlink != (info.Mode()&os.ModeSymlink != 0) {
			t.Fatalf("%s: isSymlink = %v", ent.name, meta.isSymlink)
		}
		if meta.mtimeNS != info.ModTime().UnixNano() {
			t.Fatalf("%s: mtime = %d, want %d", ent.name, meta.mtimeNS, info.ModTime().UnixNano())
		}
		if meta.ctimeNS != workspace.FileChangeTimeNS(info) {
			t.Fatalf("%s: ctime = %d, want %d", ent.name, meta.ctimeNS, workspace.FileChangeTimeNS(info))
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if meta.size != info.Size() {
			t.Fatalf("%s: size = %d, want %d", ent.name, meta.size, info.Size())
		}
		if meta.inode != workspace.FileInode(info) {
			t.Fatalf("%s: inode = %d, want %d", ent.name, meta.inode, workspace.FileInode(info))
		}
	}
}
