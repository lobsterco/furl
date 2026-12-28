package workspace

import (
	"bytes"
	"encoding/binary"
	"sort"
	"unsafe"
)

// Stat cache snapshot format (v2):
//
//	header (32 bytes): magic [8]byte, recordCount u64, indexOffset u64, reserved u64
//	records: sorted by path, each:
//	  pathLen u32 | mode u32 | mtimeNS i64 | ctimeNS i64 | size i64 | inode i64 |
//	  chunkCount u32 | hashLen u32 | fileHash bytes |
//	  chunkCount * (u32 len | hash bytes) | path bytes
//	offset table: recordCount * u64 absolute record offsets
//
// Append log frames carry:
//	  op u8 (1=put, 2=delete) | record bytes (put) or pathLen u32 + path bytes (delete)
//
// Logs are only replayed when the snapshot header matches statSnapMagic, so a
// format bump discards both the old snapshot and its log.

var statSnapMagic = [8]byte{'F', 'S', 'T', 'A', 'T', '0', '0', '2'}

const statRecHeaderSize = 48

const (
	statLogPut byte = 1
	statLogDel byte = 2
)

func encodeStatRecord(dst []byte, row *StatRow) []byte {
	pathLen := len(row.Path)
	hashLen := len(row.FileHash)
	dst = dst[:0]
	dst = binary.LittleEndian.AppendUint32(dst, uint32(pathLen))
	dst = binary.LittleEndian.AppendUint32(dst, row.Mode)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(row.MtimeNS))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(row.CtimeNS))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(row.Size))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(row.Inode))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(row.Chunks)))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(hashLen))
	dst = append(dst, row.FileHash...)
	for _, c := range row.Chunks {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(c)))
		dst = append(dst, c...)
	}
	dst = append(dst, row.Path...)
	return dst
}

type statRecordView struct {
	rec        []byte
	path       []byte
	fileHash   []byte
	chunksOff  int
	chunkCount int
	mode       uint32
	mtimeNS    int64
	ctimeNS    int64
	size       int64
	inode      int64
}

func parseStatRecord(rec []byte) (statRecordView, bool) {
	if len(rec) < statRecHeaderSize {
		return statRecordView{}, false
	}
	pathLen := int(binary.LittleEndian.Uint32(rec[0:4]))
	mode := binary.LittleEndian.Uint32(rec[4:8])
	mtime := int64(binary.LittleEndian.Uint64(rec[8:16]))
	ctime := int64(binary.LittleEndian.Uint64(rec[16:24]))
	size := int64(binary.LittleEndian.Uint64(rec[24:32]))
	inode := int64(binary.LittleEndian.Uint64(rec[32:40]))
	chunkCount := int(binary.LittleEndian.Uint32(rec[40:44]))
	hashLen := int(binary.LittleEndian.Uint32(rec[44:48]))
	off := statRecHeaderSize
	if hashLen < 0 || off+hashLen > len(rec) {
		return statRecordView{}, false
	}
	hash := rec[off : off+hashLen]
	off += hashLen
	chunksOff := off
	for i := 0; i < chunkCount; i++ {
		if off+4 > len(rec) {
			return statRecordView{}, false
		}
		clen := int(binary.LittleEndian.Uint32(rec[off : off+4]))
		off += 4
		if clen < 0 || off+clen > len(rec) {
			return statRecordView{}, false
		}
		off += clen
	}
	if pathLen < 0 || off+pathLen != len(rec) {
		return statRecordView{}, false
	}
	return statRecordView{
		rec:        rec,
		path:       rec[off : off+pathLen],
		fileHash:   hash,
		chunksOff:  chunksOff,
		chunkCount: chunkCount,
		mode:       mode,
		mtimeNS:    mtime,
		ctimeNS:    ctime,
		size:       size,
		inode:      inode,
	}, true
}

// stringArena bump-allocates []string blocks so stat streams can hand out
// per-row chunk slices without one allocation per row.
type stringArena struct {
	block     []string
	blockSize int
}

func (a *stringArena) alloc(n int) []string {
	if n == 0 {
		return nil
	}
	if a == nil || n > a.blockSize {
		return make([]string, n)
	}
	if cap(a.block)-len(a.block) < n {
		a.block = make([]string, 0, a.blockSize)
	}
	start := len(a.block)
	a.block = a.block[:start+n]
	return a.block[start : start+n : start+n]
}

func (v statRecordView) chunksInto(arena *stringArena) []string {
	if v.chunkCount == 0 {
		return nil
	}
	out := arena.alloc(v.chunkCount)
	off := v.chunksOff
	for i := 0; i < v.chunkCount; i++ {
		clen := int(binary.LittleEndian.Uint32(v.rec[off : off+4]))
		off += 4
		out[i] = bytesViewString(v.rec[off : off+clen])
		off += clen
	}
	return out
}

func bytesViewString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func stringBytes(s string) []byte {
	if len(s) == 0 {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

func statRowFromView(v statRecordView, checkoutID string, slim bool, withChunks bool, chunksArena *stringArena) StatRow {
	row := StatRow{
		Path:     bytesViewString(v.path),
		MtimeNS:  v.mtimeNS,
		CtimeNS:  v.ctimeNS,
		Size:     v.size,
		Inode:    v.inode,
		Mode:     v.mode,
		FileHash: bytesViewString(v.fileHash),
	}
	if !slim {
		row.CheckoutID = checkoutID
	}
	if withChunks {
		row.Chunks = v.chunksInto(chunksArena)
	}
	return row
}

func encodeStatLogPut(row *StatRow) []byte {
	rec := encodeStatRecord(nil, row)
	out := make([]byte, 0, 1+len(rec))
	out = append(out, statLogPut)
	out = append(out, rec...)
	return out
}

func encodeStatLogDelete(path string) []byte {
	out := make([]byte, 0, 1+4+len(path))
	out = append(out, statLogDel)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(path)))
	out = append(out, path...)
	return out
}

// statOp is one effective update (put or delete) sorted by path.
type statOp struct {
	key     []byte
	rec     []byte // record bytes for put; nil for delete
	deleted bool
}

func parseStatLog(logData []byte) []statOp {
	var ops []statOp
	iterateLogFrames(logData, func(p []byte) {
		if len(p) < 1 {
			return
		}
		switch p[0] {
		case statLogPut:
			rec := p[1:]
			v, ok := parseStatRecord(rec)
			if !ok {
				return
			}
			ops = append(ops, statOp{key: v.path, rec: rec})
		case statLogDel:
			if len(p) < 5 {
				return
			}
			n := int(binary.LittleEndian.Uint32(p[1:5]))
			if n < 0 || 5+n > len(p) {
				return
			}
			ops = append(ops, statOp{key: p[5 : 5+n], deleted: true})
		}
	})
	if len(ops) == 0 {
		return nil
	}
	sort.SliceStable(ops, func(i, j int) bool {
		return bytes.Compare(ops[i].key, ops[j].key) < 0
	})
	// Later operations win for duplicate keys.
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

// writeStatSnapshotFromRows writes a fresh snapshot from rows (last row per
// path wins) and removes any append log.
func (d *DB) writeStatSnapshotFromRows(checkoutID string, rows []StatRow) error {
	ordered := make([]StatRow, len(rows))
	copy(ordered, rows)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	w, err := newSnapshotWriter(d.statSnapPath(checkoutID), statSnapMagic)
	if err != nil {
		return err
	}
	var scratch []byte
	for i := 0; i < len(ordered); {
		j := i + 1
		for j < len(ordered) && ordered[j].Path == ordered[i].Path {
			j++
		}
		rec := ordered[j-1]
		scratch = encodeStatRecord(scratch, &rec)
		if err := w.WriteRecord(scratch); err != nil {
			w.Abort()
			return err
		}
		i = j
	}
	if err := w.Finish(); err != nil {
		return err
	}
	if err := removeIfExists(d.statLogPath(checkoutID)); err != nil {
		return err
	}
	return nil
}

// rewriteStatSnapshot merges the existing snapshot + log with extra rows (or
// extra Ops) into a new snapshot and clears the log.
func (d *DB) rewriteStatSnapshot(checkoutID string, extraRows []StatRow, extraOps []statOp) error {
	snap := readSnapshot(d.statSnapPath(checkoutID), statSnapMagic)
	logData := readLog(d.statLogPath(checkoutID))
	if len(snap) == 0 {
		// Unversioned log records are only meaningful alongside a matching
		// snapshot header; discard them when the snapshot is legacy/corrupt.
		logData = nil
	}
	ops := parseStatLog(logData)
	if len(extraRows) > 0 {
		rows := make([]StatRow, len(extraRows))
		copy(rows, extraRows)
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Path < rows[j].Path })
		for i := 0; i < len(rows); {
			j := i + 1
			for j < len(rows) && rows[j].Path == rows[i].Path {
				j++
			}
			row := rows[j-1]
			rec := encodeStatRecord(nil, &row)
			ops = append(ops, statOp{key: []byte(row.Path), rec: rec})
			i = j
		}
	}
	if len(extraOps) > 0 {
		ops = append(ops, extraOps...)
	}
	if len(ops) > 0 {
		sort.SliceStable(ops, func(i, j int) bool {
			return bytes.Compare(ops[i].key, ops[j].key) < 0
		})
		// Dedupe keeping the last op per key. Extra rows were appended after
		// existing log ops so they win; put ops always come after deletes for
		// the same key because they were appended later in the stable order.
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
	w, err := newSnapshotWriter(d.statSnapPath(checkoutID), statSnapMagic)
	if err != nil {
		return err
	}
	count := snapshotCount(snap)
	i, j := 0, 0
	var snapRec statRecordView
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
			v, ok := parseStatRecord(r)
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
			if !ops[j].deleted {
				if err := w.WriteRecord(ops[j].rec); err != nil {
					w.Abort()
					return err
				}
			}
			j++
			continue
		}
		if j >= len(ops) {
			if err := w.WriteRecord(snapRec.rec); err != nil {
				w.Abort()
				return err
			}
			loadSnap()
			continue
		}
		op := ops[j]
		switch cmp := bytes.Compare(snapRec.path, op.key); {
		case cmp < 0:
			if err := w.WriteRecord(snapRec.rec); err != nil {
				w.Abort()
				return err
			}
			loadSnap()
		case cmp > 0:
			if !op.deleted {
				if err := w.WriteRecord(op.rec); err != nil {
					w.Abort()
					return err
				}
			}
			j++
		default:
			if !op.deleted {
				if err := w.WriteRecord(op.rec); err != nil {
					w.Abort()
					return err
				}
			}
			j++
			loadSnap()
		}
	}
	restoreLog, removeLog, err := stashFile(d.statLogPath(checkoutID))
	if err != nil {
		w.Abort()
		return err
	}
	if err := w.Finish(); err != nil {
		restoreLog()
		return err
	}
	removeLog()
	return nil
}

// statSnapshotView provides a merged sorted view over a snapshot and its log.
type statSnapshotView struct {
	checkoutID string
	snap       []byte
	logData    []byte
	ops        []statOp
	snapIdx    int
	snapCount  int
	opIdx      int
}

func (d *DB) loadStatView(checkoutID string) *statSnapshotView {
	v := &statSnapshotView{checkoutID: checkoutID}
	v.snap = readSnapshot(d.statSnapPath(checkoutID), statSnapMagic)
	if len(v.snap) == 0 {
		// A missing, corrupt, or legacy snapshot invalidates its append log too:
		// log records have no version header, so replaying them against a new
		// record layout would be unsafe. The cache rebuilds from the next scan.
		return v
	}
	v.snapCount = snapshotCount(v.snap)
	v.logData = readLog(d.statLogPath(checkoutID))
	if len(v.logData) > 0 {
		v.ops = parseStatLog(v.logData)
	}
	return v
}

func (v *statSnapshotView) next() (statRecordView, bool) {
	for {
		var snapRec statRecordView
		hasSnap := false
		for v.snapIdx < v.snapCount {
			rec, ok := snapshotRecord(v.snap, v.snapIdx)
			if !ok {
				v.snapIdx = v.snapCount
				break
			}
			parsed, ok := parseStatRecord(rec)
			if !ok {
				v.snapIdx = v.snapCount
				break
			}
			snapRec = parsed
			hasSnap = true
			break
		}
		var op statOp
		hasOp := v.opIdx < len(v.ops)
		if hasOp {
			op = v.ops[v.opIdx]
		}
		if !hasSnap && !hasOp {
			return statRecordView{}, false
		}
		if !hasSnap {
			v.opIdx++
			if op.deleted {
				continue
			}
			if parsed, ok := parseStatRecord(op.rec); ok {
				return parsed, true
			}
			continue
		}
		if !hasOp {
			v.snapIdx++
			return snapRec, true
		}
		cmp := bytes.Compare(snapRec.path, op.key)
		switch {
		case cmp < 0:
			v.snapIdx++
			return snapRec, true
		case cmp > 0:
			v.opIdx++
			if op.deleted {
				continue
			}
			if parsed, ok := parseStatRecord(op.rec); ok {
				return parsed, true
			}
			continue
		default:
			v.snapIdx++
			v.opIdx++
			if op.deleted {
				continue
			}
			if parsed, ok := parseStatRecord(op.rec); ok {
				return parsed, true
			}
			continue
		}
	}
}

func (v *statSnapshotView) lookup(path string) (statRecordView, bool) {
	// Overlay wins over the snapshot.
	if len(v.ops) > 0 {
		key := stringBytes(path)
		idx := sort.Search(len(v.ops), func(i int) bool {
			return bytes.Compare(v.ops[i].key, key) >= 0
		})
		if idx < len(v.ops) && bytes.Equal(v.ops[idx].key, key) {
			op := v.ops[idx]
			if op.deleted {
				return statRecordView{}, false
			}
			rec, ok := parseStatRecord(op.rec)
			return rec, ok
		}
		// fall through to snapshot
	}
	lo, hi := 0, v.snapCount-1
	for lo <= hi {
		mid := (lo + hi) / 2
		rec, ok := snapshotRecord(v.snap, mid)
		if !ok {
			return statRecordView{}, false
		}
		parsed, ok := parseStatRecord(rec)
		if !ok {
			return statRecordView{}, false
		}
		cmp := bytes.Compare(parsed.path, stringBytes(path))
		switch {
		case cmp == 0:
			return parsed, true
		case cmp < 0:
			lo = mid + 1
		default:
			hi = mid - 1
		}
	}
	return statRecordView{}, false
}

func statLogThreshold(snapSize int64) int64 {
	t := snapSize / 8
	if t < 256<<10 {
		t = 256 << 10
	}
	if t > 32<<20 {
		t = 32 << 20
	}
	return t
}

func (d *DB) maybeCompactStat(checkoutID string) error {
	logPath := d.statLogPath(checkoutID)
	logSize := fileSize(logPath)
	if logSize == 0 {
		return nil
	}
	snapSize := fileSize(d.statSnapPath(checkoutID))
	if logSize < statLogThreshold(snapSize) {
		return nil
	}
	return d.rewriteStatSnapshot(checkoutID, nil, nil)
}

// statFilesExist reports whether a current-format stat snapshot exists for
// checkoutID. Legacy or corrupt snapshots (and any logs beside them) are
// treated as absent so the next write rebuilds a clean snapshot.
func (d *DB) statFilesExist(checkoutID string) bool {
	return snapshotHeaderValid(d.statSnapPath(checkoutID), statSnapMagic)
}
