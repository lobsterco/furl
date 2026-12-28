package workspace

import (
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
)

// Local state files are advisory caches: writes use temp+rename (or framed
// appends) without fsync, and corruption is treated as an empty cache so the
// next operation rebuilds it.

func stateDirOf(repoRoot string) string { return StatePath(repoRoot) }

func (d *DB) checkoutsFile() string { return filepath.Join(d.stateDir, "checkouts.json") }
func (d *DB) metaFile() string      { return filepath.Join(d.stateDir, "meta.json") }
func (d *DB) ingestedFile() string  { return filepath.Join(d.stateDir, "ingested.json") }
func (d *DB) dirWalkFile() string   { return filepath.Join(d.stateDir, "dirwalk.bin") }
func (d *DB) statDir() string       { return filepath.Join(d.stateDir, "stat") }
func (d *DB) packDir() string       { return filepath.Join(d.stateDir, "pack") }
func (d *DB) statSnapPath(checkoutID string) string {
	return filepath.Join(d.statDir(), checkoutID+".snap")
}
func (d *DB) statLogPath(checkoutID string) string {
	return filepath.Join(d.statDir(), checkoutID+".log")
}
func (d *DB) packSnapPath() string { return filepath.Join(d.packDir(), "index.snap") }
func (d *DB) packLogPath() string  { return filepath.Join(d.packDir(), "index.log") }

// writeFileAtomic writes data to path via a temp file in the same directory.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name)
		}
	}()
	if len(data) > 0 {
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	renamed = true
	return nil
}

// snapshotMagic identifies a versioned sorted snapshot file.
type snapshotHeader struct {
	magic       [8]byte
	recordCount uint64
	indexOffset uint64
	reserved    uint64
}

const snapshotHeaderSize = 32

func encodeHeader(h snapshotHeader) []byte {
	b := make([]byte, snapshotHeaderSize)
	copy(b[0:8], h.magic[:])
	binary.LittleEndian.PutUint64(b[8:16], h.recordCount)
	binary.LittleEndian.PutUint64(b[16:24], h.indexOffset)
	binary.LittleEndian.PutUint64(b[24:32], h.reserved)
	return b
}

// snapshotWriter streams sorted records into a temp snapshot file, then appends
// the offset table and patches the header before renaming into place.
type snapshotWriter struct {
	path    string
	f       *os.File
	tmpName string
	magic   [8]byte
	offsets []uint64
	pos     int64
	closed  bool
}

func newSnapshotWriter(path string, magic [8]byte) (*snapshotWriter, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".snap-*")
	if err != nil {
		return nil, err
	}
	var hdr [snapshotHeaderSize]byte
	if _, err := f.Write(hdr[:]); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	return &snapshotWriter{path: path, f: f, tmpName: f.Name(), magic: magic, pos: snapshotHeaderSize}, nil
}

func (w *snapshotWriter) WriteRecord(rec []byte) error {
	w.offsets = append(w.offsets, uint64(w.pos))
	n, err := w.f.Write(rec)
	if err != nil {
		return err
	}
	w.pos += int64(n)
	return nil
}

func (w *snapshotWriter) Abort() {
	if w.closed {
		return
	}
	w.closed = true
	_ = w.f.Close()
	_ = os.Remove(w.tmpName)
}

func (w *snapshotWriter) Finish() error {
	if w.closed {
		return nil
	}
	w.closed = true
	indexOffset := w.pos
	var off [8]byte
	for _, o := range w.offsets {
		binary.LittleEndian.PutUint64(off[:], o)
		if _, err := w.f.Write(off[:]); err != nil {
			_ = w.f.Close()
			_ = os.Remove(w.tmpName)
			return err
		}
		w.pos += 8
	}
	hdr := encodeHeader(snapshotHeader{magic: w.magic, recordCount: uint64(len(w.offsets)), indexOffset: uint64(indexOffset)})
	if _, err := w.f.WriteAt(hdr, 0); err != nil {
		_ = w.f.Close()
		_ = os.Remove(w.tmpName)
		return err
	}
	if err := w.f.Close(); err != nil {
		_ = os.Remove(w.tmpName)
		return err
	}
	if err := os.Rename(w.tmpName, w.path); err != nil {
		_ = os.Remove(w.tmpName)
		return err
	}
	return nil
}

// readSnapshot reads a snapshot file into memory. Missing or malformed files
// are reported as an empty snapshot so cache corruption self-heals.
func readSnapshot(path string, magic [8]byte) []byte {
	data, err := os.ReadFile(path)
	if err != nil || len(data) < snapshotHeaderSize {
		return nil
	}
	if string(data[0:8]) != string(magic[:]) {
		return nil
	}
	count := binary.LittleEndian.Uint64(data[8:16])
	indexOff := binary.LittleEndian.Uint64(data[16:24])
	if indexOff < snapshotHeaderSize || indexOff > uint64(len(data)) {
		return nil
	}
	if count > (uint64(len(data))-indexOff)/8 {
		return nil
	}
	if indexOff+count*8 != uint64(len(data)) {
		return nil
	}
	return data
}

// snapshotHeaderValid reports whether path currently holds a structurally valid
// snapshot header for magic, without reading the record body. It lets cache
// writers distinguish a live snapshot from a legacy or corrupt one cheaply.
func snapshotHeaderValid(path string, magic [8]byte) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	var hdr [snapshotHeaderSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	if string(hdr[0:8]) != string(magic[:]) {
		return false
	}
	count := binary.LittleEndian.Uint64(hdr[8:16])
	indexOff := binary.LittleEndian.Uint64(hdr[16:24])
	size := uint64(info.Size())
	if indexOff < snapshotHeaderSize || indexOff > size {
		return false
	}
	if count > (size-indexOff)/8 {
		return false
	}
	return indexOff+count*8 == size
}

func snapshotCount(data []byte) int {
	if len(data) < snapshotHeaderSize {
		return 0
	}
	return int(binary.LittleEndian.Uint64(data[8:16]))
}

func snapshotRecord(data []byte, i int) ([]byte, bool) {
	if len(data) < snapshotHeaderSize {
		return nil, false
	}
	count := binary.LittleEndian.Uint64(data[8:16])
	indexOff := binary.LittleEndian.Uint64(data[16:24])
	if uint64(i) >= count {
		return nil, false
	}
	table := indexOff + uint64(i)*8
	if table+8 > uint64(len(data)) {
		return nil, false
	}
	off := binary.LittleEndian.Uint64(data[table : table+8])
	if off < snapshotHeaderSize || off > uint64(len(data)) {
		return nil, false
	}
	end := uint64(len(data))
	if i+1 < int(count) {
		nextOff := binary.LittleEndian.Uint64(data[table+8 : table+16])
		if nextOff < off || nextOff > end {
			return nil, false
		}
		end = nextOff
	} else {
		end = indexOff
	}
	if off > end {
		return nil, false
	}
	return data[off:end], true
}

// Log frame: u32 payload length, u32 crc32, payload bytes.
const logFrameHeader = 8

func appendLogFrames(path string, payloads [][]byte) (int64, error) {
	if len(payloads) == 0 {
		return 0, nil
	}
	var buf []byte
	for _, p := range payloads {
		if len(p) == 0 {
			continue
		}
		var hdr [logFrameHeader]byte
		binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(p)))
		binary.LittleEndian.PutUint32(hdr[4:8], crc32.ChecksumIEEE(p))
		buf = append(buf, hdr[:]...)
		buf = append(buf, p...)
	}
	if len(buf) == 0 {
		return 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	return fileSize(path), nil
}

func readLog(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

// iterateLogFrames visits valid frames, stopping at an incomplete or corrupt
// tail. payload aliases data.
func iterateLogFrames(data []byte, fn func(payload []byte)) {
	off := 0
	for off+logFrameHeader <= len(data) {
		n := int(binary.LittleEndian.Uint32(data[off : off+4]))
		want := binary.LittleEndian.Uint32(data[off+4 : off+8])
		start := off + logFrameHeader
		if n <= 0 || start+n > len(data) {
			return
		}
		payload := data[start : start+n]
		if crc32.ChecksumIEEE(payload) != want {
			return
		}
		fn(payload)
		off = start + n
	}
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// stashFile renames path out of the way so a compaction can swap a new
// snapshot in without a crash window where a reader could apply an old log on
// top of the merged snapshot and resurrect stale updates.
func stashFile(path string) (restore func(), remove func(), err error) {
	bak := path + ".bak"
	_ = os.Remove(bak)
	if _, statErr := os.Stat(path); statErr != nil {
		if os.IsNotExist(statErr) {
			return func() {}, func() {}, nil
		}
		return nil, nil, statErr
	}
	if err := os.Rename(path, bak); err != nil {
		return nil, nil, err
	}
	return func() { _ = os.Rename(bak, path) }, func() { _ = os.Remove(bak) }, nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
