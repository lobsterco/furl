//go:build darwin

package repo

import (
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"syscall"
	"unsafe"
)

const (
	attrBitMapCount        = 5
	attrCmnName            = 0x00000001
	attrCmnObjType         = 0x00000008
	attrCmnModTime         = 0x00000400
	attrCmnChgTime         = 0x00000800
	attrCmnAccessMask      = 0x00020000
	attrCmnFileID          = 0x02000000
	attrCmnReturnedAttrs   = 0x80000000
	attrFileDataLength     = 0x00000200
	sysGetattrlistbulk     = 461
	darwinObjTypeRegular   = 1
	darwinObjTypeDirectory = 2
	darwinObjTypeSymlink   = 5
)

type darwinAttrList struct {
	BitmapCount uint16
	Reserved    uint16
	CommonAttr  uint32
	VolAttr     uint32
	DirAttr     uint32
	FileAttr    uint32
	ForkAttr    uint32
}

type darwinAttrSet struct {
	CommonAttr uint32
	VolAttr    uint32
	DirAttr    uint32
	FileAttr   uint32
	ForkAttr   uint32
}

var scanDirBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024)
		return &b
	},
}

var errBulkFallback = errors.New("getattrlistbulk fallback")

// readScanDir uses getattrlistbulk on Darwin so one syscall returns names and
// stat metadata for many directory entries, replacing both readdir_r and the
// per-file lstat that os.ReadDir+Info otherwise require.
func readScanDir(abs string) ([]scanDirEntry, error) {
	return readScanDirArena(abs, nil)
}

func readScanDirArena(abs string, arena *scanArena) ([]scanDirEntry, error) {
	entries, err := readScanDirBulk(abs, arena)
	if err == nil {
		return entries, nil
	}
	if errors.Is(err, errBulkFallback) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
		return readScanDirGeneric(abs)
	}
	return nil, err
}

func readScanDirBulk(abs string, arena *scanArena) ([]scanDirEntry, error) {
	fd, err := syscall.Open(abs, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)

	al := darwinAttrList{
		BitmapCount: attrBitMapCount,
		CommonAttr:  attrCmnReturnedAttrs | attrCmnName | attrCmnObjType | attrCmnModTime | attrCmnChgTime | attrCmnAccessMask | attrCmnFileID,
		FileAttr:    attrFileDataLength,
	}
	bufp := scanDirBufPool.Get().(*[]byte)
	defer scanDirBufPool.Put(bufp)
	buf := *bufp

	var out []scanDirEntry
	for {
		n, _, errno := syscall.Syscall6(
			sysGetattrlistbulk,
			uintptr(fd),
			uintptr(unsafe.Pointer(&al)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			0,
			0,
		)
		if errno == syscall.ERANGE {
			if len(buf) >= 1<<20 {
				return nil, errBulkFallback
			}
			buf = make([]byte, len(buf)*2)
			*bufp = buf
			continue
		}
		if errno != 0 {
			return nil, errno
		}
		count := int(n)
		if count == 0 {
			break
		}
		if cap(out)-len(out) < count {
			out = slices.Grow(out, count)
		}
		off := 0
		for i := 0; i < count; i++ {
			if off+24 > len(buf) {
				return nil, errBulkFallback
			}
			start := off
			groupLen := int(binary.LittleEndian.Uint32(buf[off : off+4]))
			if groupLen < 24 || start+groupLen > len(buf) {
				return nil, errBulkFallback
			}
			off += 4
			var rs darwinAttrSet
			rs.CommonAttr = binary.LittleEndian.Uint32(buf[off : off+4])
			rs.VolAttr = binary.LittleEndian.Uint32(buf[off+4 : off+8])
			rs.DirAttr = binary.LittleEndian.Uint32(buf[off+8 : off+12])
			rs.FileAttr = binary.LittleEndian.Uint32(buf[off+12 : off+16])
			rs.ForkAttr = binary.LittleEndian.Uint32(buf[off+16 : off+20])
			field := off + 20

			var (
				nameRefOff  = -1
				nameRefLen  uint32
				objType     uint32
				mtimeSec    int64
				mtimeNsec   int64
				ctimeSec    int64
				ctimeNsec   int64
				accessMask  uint32
				fileID      uint64
				dataLen     int64
				haveName    bool
				haveType    bool
				haveTime    bool
				haveCtime   bool
				haveMask    bool
				haveID      bool
				haveDataLen bool
			)
			if rs.CommonAttr&attrCmnName != 0 {
				if field+8 > start+groupLen {
					return nil, errBulkFallback
				}
				refOff := int(int32(binary.LittleEndian.Uint32(buf[field : field+4])))
				nameRefLen = binary.LittleEndian.Uint32(buf[field+4 : field+8])
				nameRefOff = field + refOff
				field += 8
				haveName = true
			}
			if rs.CommonAttr&attrCmnObjType != 0 {
				if field+4 > start+groupLen {
					return nil, errBulkFallback
				}
				objType = binary.LittleEndian.Uint32(buf[field : field+4])
				field += 4
				haveType = true
			}
			if rs.CommonAttr&attrCmnModTime != 0 {
				if field+16 > start+groupLen {
					return nil, errBulkFallback
				}
				mtimeSec = int64(binary.LittleEndian.Uint64(buf[field : field+8]))
				mtimeNsec = int64(binary.LittleEndian.Uint64(buf[field+8 : field+16]))
				field += 16
				haveTime = true
			}
			if rs.CommonAttr&attrCmnChgTime != 0 {
				if field+16 > start+groupLen {
					return nil, errBulkFallback
				}
				ctimeSec = int64(binary.LittleEndian.Uint64(buf[field : field+8]))
				ctimeNsec = int64(binary.LittleEndian.Uint64(buf[field+8 : field+16]))
				field += 16
				haveCtime = true
			}
			if rs.CommonAttr&attrCmnAccessMask != 0 {
				if field+4 > start+groupLen {
					return nil, errBulkFallback
				}
				accessMask = binary.LittleEndian.Uint32(buf[field : field+4])
				field += 4
				haveMask = true
			}
			if rs.CommonAttr&attrCmnFileID != 0 {
				if field+8 > start+groupLen {
					return nil, errBulkFallback
				}
				fileID = binary.LittleEndian.Uint64(buf[field : field+8])
				field += 8
				haveID = true
			}
			if rs.FileAttr&attrFileDataLength != 0 {
				if field+8 > start+groupLen {
					return nil, errBulkFallback
				}
				dataLen = int64(binary.LittleEndian.Uint64(buf[field : field+8]))
				field += 8
				haveDataLen = true
			}
			_ = field
			if !haveName {
				return nil, errBulkFallback
			}
			if nameRefOff < start || nameRefOff+int(nameRefLen) > start+groupLen {
				return nil, errBulkFallback
			}
			rawName := buf[nameRefOff : nameRefOff+int(nameRefLen)]
			for len(rawName) > 0 && rawName[len(rawName)-1] == 0 {
				rawName = rawName[:len(rawName)-1]
			}
			if len(rawName) == 0 || (len(rawName) == 1 && rawName[0] == '.') || (len(rawName) == 2 && rawName[0] == '.' && rawName[1] == '.') {
				off = start + groupLen
				continue
			}
			name := arena.copyBytes(rawName)
			if !haveType {
				// Without OBJTYPE we cannot tell directories from files without a
				// per-entry lstat; fall back to the generic directory reader.
				return nil, errBulkFallback
			}
			ent := scanDirEntry{name: name}
			ent.isDir = objType == darwinObjTypeDirectory
			ent.isLink = objType == darwinObjTypeSymlink
			switch {
			case ent.isDir:
				ent.ready = true
			case (objType == darwinObjTypeRegular || objType == darwinObjTypeSymlink) &&
				haveTime && haveCtime && haveMask && haveID && haveDataLen:
				mode := uint32(0o644)
				if accessMask&0o111 != 0 {
					mode = 0o755
				}
				ent.ready = true
				ent.mode = mode
				ent.mtime = mtimeSec*1_000_000_000 + mtimeNsec
				ent.ctime = ctimeSec*1_000_000_000 + ctimeNsec
				ent.size = dataLen
				ent.inode = int64(fileID)
			default:
				// Missing or unexpected metadata: let fileMeta fall back to lstat.
			}
			out = append(out, ent)
			off = start + groupLen
		}
	}
	return out, nil
}
