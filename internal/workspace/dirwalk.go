package workspace

import (
	"encoding/binary"
	"errors"
	"os"
	"sort"
	"strings"
)

// DirWalkEntry is an advisory local cache entry for a directory that contains
// only subdirectories (no files/symlinks). Because file metadata changes do not
// touch a directory's mtime, only fileless directory trees are cached: an
// unchanged mtime/size/inode/ctime lets the scanner reuse the cached child
// directory names without opening the directory, while leaf directories
// containing files are always re-read with bulk metadata.
type DirWalkEntry struct {
	MtimeNS int64
	Size    int64
	Inode   int64
	CtimeNS int64
	Names   []string
}

const (
	dirWalkMagic   = "FURLDW01"
	dirWalkVersion = 2
)

// LoadDirWalk loads the advisory directory-walk cache (empty when missing or
// corrupt). Keys are absolute directory paths.
func (d *DB) LoadDirWalk() (map[string]DirWalkEntry, error) {
	out := map[string]DirWalkEntry{}
	err := d.withRead(func() error {
		data, err := os.ReadFile(d.dirWalkFile())
		if err != nil {
			return nil
		}
		if decoded, derr := decodeDirWalk(data); derr == nil {
			out = decoded
		}
		return nil
	})
	if err != nil {
		return map[string]DirWalkEntry{}, err
	}
	return out, nil
}

// SaveDirWalk persists the advisory directory-walk cache in a compact binary
// snapshot.
func (d *DB) SaveDirWalk(entries map[string]DirWalkEntry) error {
	return d.withWrite(func() error {
		return writeFileAtomic(d.dirWalkFile(), encodeDirWalk(entries))
	})
}

func encodeDirWalk(entries map[string]DirWalkEntry) []byte {
	keys := make([]string, 0, len(entries))
	total := 16
	for k, e := range entries {
		keys = append(keys, k)
		total += 4 + len(k) + 32 + 4
		for _, n := range e.Names {
			total += 4 + len(n)
		}
	}
	sort.Strings(keys)
	buf := make([]byte, 0, total)
	buf = append(buf, dirWalkMagic...)
	buf = binary.LittleEndian.AppendUint32(buf, dirWalkVersion)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(keys)))
	for _, k := range keys {
		e := entries[k]
		buf = appendDWString(buf, k)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(e.MtimeNS))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(e.Size))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(e.Inode))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(e.CtimeNS))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(e.Names)))
		for _, n := range e.Names {
			buf = appendDWString(buf, n)
		}
	}
	return buf
}

func appendDWString(buf []byte, s string) []byte {
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(s)))
	return append(buf, s...)
}

func validDirWalkName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\x00")
}

func decodeDirWalk(data []byte) (map[string]DirWalkEntry, error) {
	if len(data) < 16 || string(data[:8]) != dirWalkMagic {
		return nil, errors.New("workspace: invalid dirwalk header")
	}
	if binary.LittleEndian.Uint32(data[8:12]) != dirWalkVersion {
		return nil, errors.New("workspace: unsupported dirwalk version")
	}
	count := int(binary.LittleEndian.Uint32(data[12:16]))
	pos := 16
	readStr := func() (string, bool) {
		if pos+4 > len(data) {
			return "", false
		}
		n := int(binary.LittleEndian.Uint32(data[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n > len(data) {
			return "", false
		}
		s := string(data[pos : pos+n])
		pos += n
		return s, true
	}
	// Each entry needs at least a 4-byte key length + 32-byte stat + 4-byte
	// name count; reject impossible counts before making the map.
	if count > (len(data)-pos)/40 {
		return nil, errors.New("workspace: impossible dirwalk entry count")
	}
	out := make(map[string]DirWalkEntry, count)
	for i := 0; i < count; i++ {
		key, ok := readStr()
		if !ok || key == "" || strings.ContainsRune(key, 0) || pos+32+4 > len(data) {
			return nil, errors.New("workspace: truncated dirwalk entry")
		}
		e := DirWalkEntry{
			MtimeNS: int64(binary.LittleEndian.Uint64(data[pos : pos+8])),
			Size:    int64(binary.LittleEndian.Uint64(data[pos+8 : pos+16])),
			Inode:   int64(binary.LittleEndian.Uint64(data[pos+16 : pos+24])),
			CtimeNS: int64(binary.LittleEndian.Uint64(data[pos+24 : pos+32])),
		}
		pos += 32
		nameCount := int(binary.LittleEndian.Uint32(data[pos : pos+4]))
		pos += 4
		if nameCount < 0 || nameCount > (len(data)-pos)/4 {
			return nil, errors.New("workspace: impossible dirwalk name count")
		}
		if nameCount > 0 {
			e.Names = make([]string, nameCount)
			for j := range e.Names {
				n, ok := readStr()
				if !ok {
					return nil, errors.New("workspace: truncated dirwalk name")
				}
				if !validDirWalkName(n) {
					return nil, errors.New("workspace: invalid dirwalk entry name")
				}
				e.Names[j] = n
			}
		}
		out[key] = e
	}
	if pos != len(data) {
		return nil, errors.New("workspace: trailing dirwalk bytes")
	}
	return out, nil
}
