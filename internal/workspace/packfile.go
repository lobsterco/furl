package workspace

import (
	"bytes"
	"encoding/binary"
	"os"
	"sort"
	"strings"

	"github.com/lobsterco/furl/pkg/chunk"
)

// Pack index snapshot format (v1):
//
//	header (32 bytes): magic [8]byte, recordCount u64, indexOffset u64, reserved u64
//	records sorted by chunk hash bytes, each:
//	  keyLen u32 | offset i64 | storedLen i64 | rawLen i64 | compression u32 |
//	  packLen u32 | sourceLen u32 | key bytes | packHash bytes | source bytes
//	offset table: recordCount * u64 absolute record offsets
//
// Append log frames:
//	  op u8 (1=put record, 2=delete) | record bytes (put) or keyLen u32 + key (delete)

var packSnapMagic = [8]byte{'F', 'P', 'A', 'C', 'K', '0', '0', '1'}

const packRecHeaderSize = 40

const (
	packLogPut byte = 1
	packLogDel byte = 2
)

func encodePackRecord(dst []byte, key string, loc chunk.Location, source string) []byte {
	dst = dst[:0]
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(key)))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(loc.Offset))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(loc.StoredLen))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(loc.RawLen))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(loc.Compression))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(loc.PackHash)))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(source)))
	dst = append(dst, key...)
	dst = append(dst, loc.PackHash...)
	dst = append(dst, source...)
	return dst
}

type packRecordView struct {
	rec         []byte
	key         []byte
	packHash    []byte
	source      []byte
	offset      int64
	storedLen   int64
	rawLen      int64
	compression int
}

func parsePackRecord(rec []byte) (packRecordView, bool) {
	if len(rec) < packRecHeaderSize {
		return packRecordView{}, false
	}
	keyLen := int(binary.LittleEndian.Uint32(rec[0:4]))
	offset := int64(binary.LittleEndian.Uint64(rec[4:12]))
	storedLen := int64(binary.LittleEndian.Uint64(rec[12:20]))
	rawLen := int64(binary.LittleEndian.Uint64(rec[20:28]))
	compression := int(binary.LittleEndian.Uint32(rec[28:32]))
	packLen := int(binary.LittleEndian.Uint32(rec[32:36]))
	sourceLen := int(binary.LittleEndian.Uint32(rec[36:40]))
	off := packRecHeaderSize
	if keyLen < 0 || packLen < 0 || sourceLen < 0 || off+keyLen+packLen+sourceLen != len(rec) {
		return packRecordView{}, false
	}
	key := rec[off : off+keyLen]
	off += keyLen
	pack := rec[off : off+packLen]
	off += packLen
	source := rec[off : off+sourceLen]
	return packRecordView{
		rec:         rec,
		key:         key,
		packHash:    pack,
		source:      source,
		offset:      offset,
		storedLen:   storedLen,
		rawLen:      rawLen,
		compression: compression,
	}, true
}

func (v packRecordView) located() LocatedChunk {
	return LocatedChunk{
		Location: chunk.Location{
			PackHash:    bytesViewString(v.packHash),
			Offset:      v.offset,
			StoredLen:   v.storedLen,
			RawLen:      v.rawLen,
			Compression: v.compression,
		},
		Source: bytesViewString(v.source),
	}
}

func encodePackLogPut(rec []byte) []byte {
	out := make([]byte, 0, 1+len(rec))
	out = append(out, packLogPut)
	out = append(out, rec...)
	return out
}

func encodePackLogDelete(key string) []byte {
	out := make([]byte, 0, 1+4+len(key))
	out = append(out, packLogDel)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(key)))
	out = append(out, key...)
	return out
}

// packOp is one effective pack index update sorted by key.
type packOp struct {
	key     []byte
	rec     []byte
	deleted bool
}

func parsePackLog(logData []byte) []packOp {
	var ops []packOp
	iterateLogFrames(logData, func(p []byte) {
		if len(p) < 1 {
			return
		}
		switch p[0] {
		case packLogPut:
			rec := p[1:]
			v, ok := parsePackRecord(rec)
			if !ok {
				return
			}
			ops = append(ops, packOp{key: v.key, rec: rec})
		case packLogDel:
			if len(p) < 5 {
				return
			}
			n := int(binary.LittleEndian.Uint32(p[1:5]))
			if n < 0 || 5+n > len(p) {
				return
			}
			ops = append(ops, packOp{key: p[5 : 5+n], deleted: true})
		}
	})
	if len(ops) == 0 {
		return nil
	}
	sort.SliceStable(ops, func(i, j int) bool {
		return bytes.Compare(ops[i].key, ops[j].key) < 0
	})
	out := ops[:0]
	for _, op := range ops {
		if len(out) > 0 && bytes.Equal(out[len(out)-1].key, op.key) {
			out[len(out)-1] = op
			continue
		}
		out = append(out, op)
	}
	return out
}

type fileStamp struct {
	size int64
	mod  int64
	ino  uint64
}

func statStamp(path string) fileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	s := fileStamp{size: fi.Size(), mod: fi.ModTime().UnixNano()}
	if ino := FileInode(fi); ino != 0 {
		s.ino = uint64(ino)
	}
	return s
}

// packIndexDoc is an immutable in-memory view of the pack index snapshot + log.
type packIndexDoc struct {
	snap      []byte
	snapCount int
	ops       []packOp
	snapStamp fileStamp
	logStamp  fileStamp
}

func loadPackIndexDoc(snapPath, logPath string, snapStamp, logStamp fileStamp) *packIndexDoc {
	doc := &packIndexDoc{snapStamp: snapStamp, logStamp: logStamp}
	doc.snap = readSnapshot(snapPath, packSnapMagic)
	doc.snapCount = snapshotCount(doc.snap)
	if logData := readLog(logPath); len(logData) > 0 {
		doc.ops = parsePackLog(logData)
	}
	return doc
}

func (doc *packIndexDoc) lookup(hash string) (LocatedChunk, bool) {
	if len(doc.ops) > 0 {
		idx := sort.Search(len(doc.ops), func(i int) bool {
			return strings.Compare(bytesViewString(doc.ops[i].key), hash) >= 0
		})
		if idx < len(doc.ops) && bytesViewString(doc.ops[idx].key) == hash {
			op := doc.ops[idx]
			if op.deleted {
				return LocatedChunk{}, false
			}
			if v, ok := parsePackRecord(op.rec); ok {
				return v.located(), true
			}
			return LocatedChunk{}, false
		}
	}
	lo, hi := 0, doc.snapCount-1
	for lo <= hi {
		mid := (lo + hi) / 2
		rec, ok := snapshotRecord(doc.snap, mid)
		if !ok {
			return LocatedChunk{}, false
		}
		v, ok := parsePackRecord(rec)
		if !ok {
			return LocatedChunk{}, false
		}
		cmp := strings.Compare(bytesViewString(v.key), hash)
		switch {
		case cmp == 0:
			return v.located(), true
		case cmp < 0:
			lo = mid + 1
		default:
			hi = mid - 1
		}
	}
	return LocatedChunk{}, false
}

func (doc *packIndexDoc) knownChunks() map[string]struct{} {
	out := make(map[string]struct{}, doc.snapCount+len(doc.ops))
	j := 0
	for i := 0; i < doc.snapCount; i++ {
		rec, ok := snapshotRecord(doc.snap, i)
		if !ok {
			break
		}
		v, ok := parsePackRecord(rec)
		if !ok {
			break
		}
		for j < len(doc.ops) && strings.Compare(bytesViewString(doc.ops[j].key), bytesViewString(v.key)) < 0 {
			if !doc.ops[j].deleted {
				out[bytesViewString(doc.ops[j].key)] = struct{}{}
			}
			j++
		}
		if j < len(doc.ops) && bytes.Equal(doc.ops[j].key, v.key) {
			if !doc.ops[j].deleted {
				out[bytesViewString(doc.ops[j].key)] = struct{}{}
			}
			j++
			continue
		}
		out[bytesViewString(v.key)] = struct{}{}
	}
	for ; j < len(doc.ops); j++ {
		if !doc.ops[j].deleted {
			out[bytesViewString(doc.ops[j].key)] = struct{}{}
		}
	}
	return out
}

func (doc *packIndexDoc) hasKey(hash string) bool {
	if len(doc.ops) > 0 {
		idx := sort.Search(len(doc.ops), func(i int) bool {
			return strings.Compare(bytesViewString(doc.ops[i].key), hash) >= 0
		})
		if idx < len(doc.ops) && bytesViewString(doc.ops[idx].key) == hash {
			return !doc.ops[idx].deleted
		}
	}
	lo, hi := 0, doc.snapCount-1
	for lo <= hi {
		mid := (lo + hi) / 2
		rec, ok := snapshotRecord(doc.snap, mid)
		if !ok {
			return false
		}
		v, ok := parsePackRecord(rec)
		if !ok {
			return false
		}
		cmp := strings.Compare(bytesViewString(v.key), hash)
		switch {
		case cmp == 0:
			return true
		case cmp < 0:
			lo = mid + 1
		default:
			hi = mid - 1
		}
	}
	return false
}

func packLogThreshold(snapSize int64) int64 {
	t := snapSize / 8
	if t < 256<<10 {
		t = 256 << 10
	}
	if t > 32<<20 {
		t = 32 << 20
	}
	return t
}

// rewritePackIndex merges the existing snapshot + log with extraOps into a new
// snapshot and clears the log. A nil transform writes records unchanged.
func (d *DB) rewritePackIndex(extraOps []packOp, transform func(v packRecordView) (keep bool, rec []byte)) error {
	snapPath := d.packSnapPath()
	logPath := d.packLogPath()
	snap := readSnapshot(snapPath, packSnapMagic)
	logData := readLog(logPath)
	ops := parsePackLog(logData)
	if len(extraOps) > 0 {
		ops = append(ops, extraOps...)
	}
	if len(ops) > 0 {
		sort.SliceStable(ops, func(i, j int) bool {
			return bytes.Compare(ops[i].key, ops[j].key) < 0
		})
		dedup := ops[:0]
		for _, op := range ops {
			if len(dedup) > 0 && bytes.Equal(dedup[len(dedup)-1].key, op.key) {
				dedup[len(dedup)-1] = op
				continue
			}
			dedup = append(dedup, op)
		}
		ops = dedup
	}
	w, err := newSnapshotWriter(snapPath, packSnapMagic)
	if err != nil {
		return err
	}
	writeRec := func(rec []byte, isView bool, v packRecordView) error {
		if transform != nil {
			if isView {
				keep, newRec := transform(v)
				if !keep {
					return nil
				}
				if newRec != nil {
					return w.WriteRecord(newRec)
				}
			} else if parsed, ok := parsePackRecord(rec); ok {
				keep, newRec := transform(parsed)
				if !keep {
					return nil
				}
				if newRec != nil {
					return w.WriteRecord(newRec)
				}
			}
		}
		return w.WriteRecord(rec)
	}
	count := snapshotCount(snap)
	i, j := 0, 0
	var snapRec packRecordView
	snapValid := false
	loadSnap := func() {
		snapValid = false
		for i < count {
			r, ok := snapshotRecord(snap, i)
			i++
			if !ok {
				i = count
				return
			}
			v, ok := parsePackRecord(r)
			if !ok {
				i = count
				return
			}
			snapRec = v
			snapValid = true
			return
		}
	}
	loadSnap()
	for snapValid || j < len(ops) {
		if !snapValid {
			op := ops[j]
			j++
			if !op.deleted {
				if err := writeRec(op.rec, false, packRecordView{}); err != nil {
					w.Abort()
					return err
				}
			}
			continue
		}
		if j >= len(ops) {
			if err := writeRec(snapRec.rec, true, snapRec); err != nil {
				w.Abort()
				return err
			}
			loadSnap()
			continue
		}
		op := ops[j]
		switch cmp := bytes.Compare(snapRec.key, op.key); {
		case cmp < 0:
			if err := writeRec(snapRec.rec, true, snapRec); err != nil {
				w.Abort()
				return err
			}
			loadSnap()
		case cmp > 0:
			j++
			if !op.deleted {
				if err := writeRec(op.rec, false, packRecordView{}); err != nil {
					w.Abort()
					return err
				}
			}
		default:
			j++
			if !op.deleted {
				if err := writeRec(op.rec, false, packRecordView{}); err != nil {
					w.Abort()
					return err
				}
			}
			loadSnap()
		}
	}
	restoreLog, removeLog, err := stashFile(logPath)
	if err != nil {
		w.Abort()
		return err
	}
	if err := w.Finish(); err != nil {
		restoreLog()
		return err
	}
	removeLog()
	d.invalidatePackDoc()
	return nil
}

func (d *DB) maybeCompactPack() error {
	logPath := d.packLogPath()
	logSize := fileSize(logPath)
	if logSize == 0 {
		return nil
	}
	snapSize := fileSize(d.packSnapPath())
	if logSize < packLogThreshold(snapSize) {
		return nil
	}
	return d.rewritePackIndex(nil, nil)
}

func appendPackLogFrames(logPath string, payloads [][]byte) error {
	_, err := appendLogFrames(logPath, payloads)
	return err
}
