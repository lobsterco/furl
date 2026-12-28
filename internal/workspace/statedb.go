package workspace

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
)

// DB is the local, rebuildable state cache backed by ordinary files under
// .furl/state: JSON documents for tiny metadata, sorted binary snapshots +
// framed append logs for the hot stat and pack-index caches, and a
// directory-derived chunk cache (see Cache).
type DB struct {
	root     string
	stateDir string
	mu       sync.RWMutex
	packMu   sync.RWMutex
	packDoc  *packIndexDoc
}

// OpenState opens (creating if needed) the local state cache directory.
func OpenState(repoRoot string) (*DB, error) {
	dir := StatePath(repoRoot)
	if err := os.MkdirAll(filepath.Join(dir, "stat"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "pack"), 0o755); err != nil {
		return nil, err
	}
	return &DB{root: repoRoot, stateDir: dir}, nil
}

// Close releases any cached in-memory views.
func (d *DB) Close() error {
	d.invalidatePackDoc()
	return nil
}

func (d *DB) withRead(fn func() error) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	unlock, err := lockStateFile(d.root, false)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func (d *DB) withWrite(fn func() error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	unlock, err := lockStateFile(d.root, true)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func readJSONFile(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		// State files are rebuildable caches; treat corruption as empty.
		return nil
	}
	return nil
}

func writeJSONFile(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data)
}

// CheckoutRow is one registered working directory.
type CheckoutRow struct {
	CheckoutID string
	DirPath    string
	Branch     string
	Head       string
	ViewJSON   string
}

type checkoutRecord struct {
	DirPath   string `json:"dir_path"`
	Branch    string `json:"branch"`
	Head      string `json:"head"`
	ViewJSON  string `json:"view_json"`
	UpdatedAt int64  `json:"updated_at"`
}

type checkoutsFile struct {
	Version   int                       `json:"version"`
	Checkouts map[string]checkoutRecord `json:"checkouts"`
}

// UpsertCheckout registers or refreshes a checkout.
func (d *DB) UpsertCheckout(row CheckoutRow) error {
	return d.withWrite(func() error {
		var f checkoutsFile
		if err := readJSONFile(d.checkoutsFile(), &f); err != nil {
			return err
		}
		if f.Checkouts == nil {
			f.Checkouts = map[string]checkoutRecord{}
		}
		for id, rec := range f.Checkouts {
			if id != row.CheckoutID && rec.DirPath == row.DirPath {
				return fmt.Errorf("workspace: checkout directory %q already registered as %s", row.DirPath, id)
			}
		}
		f.Version = 1
		f.Checkouts[row.CheckoutID] = checkoutRecord{
			DirPath:   row.DirPath,
			Branch:    row.Branch,
			Head:      row.Head,
			ViewJSON:  row.ViewJSON,
			UpdatedAt: time.Now().UnixNano(),
		}
		return writeJSONFile(d.checkoutsFile(), &f)
	})
}

// DeleteCheckout removes a checkout and its stat cache files.
func (d *DB) DeleteCheckout(checkoutID string) error {
	return d.withWrite(func() error {
		var f checkoutsFile
		if err := readJSONFile(d.checkoutsFile(), &f); err != nil {
			return err
		}
		delete(f.Checkouts, checkoutID)
		if err := writeJSONFile(d.checkoutsFile(), &f); err != nil {
			return err
		}
		if err := removeIfExists(d.statSnapPath(checkoutID)); err != nil {
			return err
		}
		return removeIfExists(d.statLogPath(checkoutID))
	})
}

// ListCheckouts returns every registered checkout ordered by branch.
func (d *DB) ListCheckouts() ([]CheckoutRow, error) {
	var out []CheckoutRow
	err := d.withRead(func() error {
		var f checkoutsFile
		if err := readJSONFile(d.checkoutsFile(), &f); err != nil {
			return err
		}
		for id, rec := range f.Checkouts {
			out = append(out, CheckoutRow{
				CheckoutID: id,
				DirPath:    rec.DirPath,
				Branch:     rec.Branch,
				Head:       rec.Head,
				ViewJSON:   rec.ViewJSON,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Branch != out[j].Branch {
				return out[i].Branch < out[j].Branch
			}
			return out[i].CheckoutID < out[j].CheckoutID
		})
		return nil
	})
	return out, err
}

// StatRow is a cached working-tree file record.
type StatRow struct {
	CheckoutID string
	Path       string
	MtimeNS    int64
	CtimeNS    int64
	Size       int64
	Inode      int64
	Mode       uint32
	FileHash   string
	Chunks     []string
}

// GetStat returns the cached record for a path.
func (d *DB) GetStat(checkoutID, path string) (*StatRow, bool, error) {
	var out *StatRow
	var found bool
	err := d.withRead(func() error {
		view := d.loadStatView(checkoutID)
		rec, ok := view.lookup(path)
		if !ok {
			return nil
		}
		row := statRowFromView(rec, checkoutID, false, true, nil)
		out = &row
		found = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, found, nil
}

// LoadStats prefetches every cached stat row for one checkout into a map.
func (d *DB) LoadStats(checkoutID string) (map[string]StatRow, error) {
	out := map[string]StatRow{}
	err := d.withRead(func() error {
		view := d.loadStatView(checkoutID)
		arena := &stringArena{blockSize: 2048}
		for {
			rec, ok := view.next()
			if !ok {
				break
			}
			row := statRowFromView(rec, checkoutID, false, true, arena)
			out[row.Path] = row
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// StatStream iterates cached stat rows for one checkout in path order.
type StatStream struct {
	view   *statSnapshotView
	slim   bool
	chunks stringArena
	cur    StatRow
	ok     bool
	closed bool
}

// OpenStatStream opens a path-ordered stream over one checkout's stat cache.
func (d *DB) OpenStatStream(checkoutID string) (*StatStream, error) {
	return d.openStatStream(checkoutID, false)
}

// OpenStatStreamSlim opens a path-ordered stat stream without chunk lists for
// callers (status/diff) that only need stat metadata and the file hash.
func (d *DB) OpenStatStreamSlim(checkoutID string) (*StatStream, error) {
	return d.openStatStream(checkoutID, true)
}

func (d *DB) openStatStream(checkoutID string, slim bool) (*StatStream, error) {
	var view *statSnapshotView
	err := d.withRead(func() error {
		view = d.loadStatView(checkoutID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &StatStream{view: view, slim: slim, chunks: stringArena{blockSize: 2048}}, nil
}

// Next advances the stream to the next row.
func (s *StatStream) Next() bool {
	if s.closed || s.view == nil {
		s.ok = false
		return false
	}
	rec, ok := s.view.next()
	if !ok {
		s.ok = false
		return false
	}
	s.cur = statRowFromView(rec, s.view.checkoutID, s.slim, !s.slim, &s.chunks)
	s.ok = true
	return true
}

// Row returns the row most recently returned by Next.
func (s *StatStream) Row() StatRow { return s.cur }

// Err returns the first iteration error, if any.
func (s *StatStream) Err() error { return nil }

// Close releases the snapshot view.
func (s *StatStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.ok = false
	s.view = nil
	return nil
}

// StatBuffer collects stat-cache rows during a tree walk so they can be
// written in one batch.
type StatBuffer struct {
	rows []StatRow
}

// NewStatBuffer creates an empty buffer.
func NewStatBuffer() *StatBuffer { return &StatBuffer{} }

// Add appends a row.
func (b *StatBuffer) Add(r StatRow) { b.rows = append(b.rows, r) }

// Len reports the number of buffered rows.
func (b *StatBuffer) Len() int { return len(b.rows) }

// Rows returns the buffered rows.
func (b *StatBuffer) Rows() []StatRow { return b.rows }

// FlushStats writes buffered rows. Rows are grouped per checkout; small
// updates append to the checkout's log, while large updates or an empty cache
// rewrite the sorted snapshot.
func (d *DB) FlushStats(rows []StatRow) error {
	if len(rows) == 0 {
		return nil
	}
	groups := make(map[string][]StatRow)
	var order []string
	for _, r := range rows {
		if _, ok := groups[r.CheckoutID]; !ok {
			order = append(order, r.CheckoutID)
		}
		groups[r.CheckoutID] = append(groups[r.CheckoutID], r)
	}
	return d.withWrite(func() error {
		for _, checkoutID := range order {
			group := groups[checkoutID]
			if !d.statFilesExist(checkoutID) {
				if err := d.writeStatSnapshotFromRows(checkoutID, group); err != nil {
					return err
				}
				continue
			}
			snapSize := fileSize(d.statSnapPath(checkoutID))
			threshold := statLogThreshold(snapSize)
			ops, total := buildStatOps(group)
			if int64(total) > threshold {
				if err := d.rewriteStatSnapshot(checkoutID, nil, ops); err != nil {
					return err
				}
				continue
			}
			payloads := make([][]byte, 0, len(ops))
			for _, op := range ops {
				payload := make([]byte, 1+len(op.rec))
				payload[0] = statLogPut
				copy(payload[1:], op.rec)
				payloads = append(payloads, payload)
			}
			if _, err := appendLogFrames(d.statLogPath(checkoutID), payloads); err != nil {
				return err
			}
			if err := d.maybeCompactStat(checkoutID); err != nil {
				return err
			}
		}
		return nil
	})
}

func buildStatOps(rows []StatRow) ([]statOp, int) {
	ops := make([]statOp, 0, len(rows))
	total := 0
	for i := range rows {
		row := rows[i]
		rec := encodeStatRecord(nil, &row)
		view, ok := parseStatRecord(rec)
		if !ok {
			continue
		}
		ops = append(ops, statOp{key: view.path, rec: rec})
		total += len(rec) + 1 + logFrameHeader
	}
	return ops, total
}

// PutStat stores a stat record.
func (d *DB) PutStat(r StatRow) error {
	return d.withWrite(func() error {
		if !d.statFilesExist(r.CheckoutID) {
			return d.writeStatSnapshotFromRows(r.CheckoutID, []StatRow{r})
		}
		payload := encodeStatLogPut(&r)
		if _, err := appendLogFrames(d.statLogPath(r.CheckoutID), [][]byte{payload}); err != nil {
			return err
		}
		return d.maybeCompactStat(r.CheckoutID)
	})
}

// DeleteStat drops a stat record.
func (d *DB) DeleteStat(checkoutID, path string) error {
	return d.DeleteStats(checkoutID, []string{path})
}

// DeleteStats drops many stat records in one log append.
func (d *DB) DeleteStats(checkoutID string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	return d.withWrite(func() error {
		if !d.statFilesExist(checkoutID) {
			return nil
		}
		payloads := make([][]byte, 0, len(paths))
		for _, p := range paths {
			payloads = append(payloads, encodeStatLogDelete(p))
		}
		if _, err := appendLogFrames(d.statLogPath(checkoutID), payloads); err != nil {
			return err
		}
		return d.maybeCompactStat(checkoutID)
	})
}

// ClearStats removes the stat cache for one checkout.
func (d *DB) ClearStats(checkoutID string) error {
	return d.withWrite(func() error {
		if err := removeIfExists(d.statSnapPath(checkoutID)); err != nil {
			return err
		}
		return removeIfExists(d.statLogPath(checkoutID))
	})
}

// ClearAllStats removes every checkout's stat cache.
func (d *DB) ClearAllStats() error {
	return d.withWrite(func() error {
		if err := os.RemoveAll(d.statDir()); err != nil {
			return err
		}
		return os.MkdirAll(d.statDir(), 0o755)
	})
}

// LocatedChunk is one batched chunk-location lookup result.
type LocatedChunk struct {
	Location chunk.Location
	Source   string
}

func (d *DB) getPackDoc() *packIndexDoc {
	snapStamp := statStamp(d.packSnapPath())
	logStamp := statStamp(d.packLogPath())
	d.packMu.RLock()
	doc := d.packDoc
	d.packMu.RUnlock()
	if doc != nil && doc.snapStamp == snapStamp && doc.logStamp == logStamp {
		return doc
	}
	d.packMu.Lock()
	defer d.packMu.Unlock()
	if d.packDoc != nil && d.packDoc.snapStamp == snapStamp && d.packDoc.logStamp == logStamp {
		return d.packDoc
	}
	doc = loadPackIndexDoc(d.packSnapPath(), d.packLogPath(), snapStamp, logStamp)
	d.packDoc = doc
	return doc
}

func (d *DB) invalidatePackDoc() {
	d.packMu.Lock()
	d.packDoc = nil
	d.packMu.Unlock()
}

func (d *DB) loadPackDocFresh() *packIndexDoc {
	return loadPackIndexDoc(d.packSnapPath(), d.packLogPath(), statStamp(d.packSnapPath()), statStamp(d.packLogPath()))
}

// ChunkLocation looks up where a chunk lives.
func (d *DB) ChunkLocation(hash string) (chunk.Location, bool, error) {
	loc, _, ok, err := d.ChunkLocationWithSource(hash)
	return loc, ok, err
}

// ChunkLocationWithSource looks up where a chunk lives along with its source.
func (d *DB) ChunkLocationWithSource(hash string) (chunk.Location, string, bool, error) {
	var (
		loc    chunk.Location
		source string
		ok     bool
	)
	err := d.withRead(func() error {
		lc, found := d.getPackDoc().lookup(hash)
		if found {
			loc = lc.Location
			source = lc.Source
			ok = true
		}
		return nil
	})
	if err != nil {
		return chunk.Location{}, "", false, err
	}
	return loc, source, ok, nil
}

// ChunkLocationsWithSource resolves many chunk hashes in one pass over the
// pack index snapshot + log.
func (d *DB) ChunkLocationsWithSource(hashes []string) (map[string]LocatedChunk, error) {
	out := make(map[string]LocatedChunk, len(hashes))
	err := d.withRead(func() error {
		doc := d.getPackDoc()
		for _, h := range hashes {
			if lc, ok := doc.lookup(h); ok {
				out[h] = lc
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ChunkLocationRow is one row for batched pack_index insertion.
type ChunkLocationRow struct {
	Hash     string
	Location chunk.Location
	Source   string
}

// KnownChunks returns every indexed chunk hash.
func (d *DB) KnownChunks() (map[string]struct{}, error) {
	var out map[string]struct{}
	err := d.withRead(func() error {
		out = d.getPackDoc().knownChunks()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteChunkLocation evicts one cached chunk location.
func (d *DB) DeleteChunkLocation(hash string) error {
	return d.withWrite(func() error {
		if fileSize(d.packSnapPath()) == 0 && fileSize(d.packLogPath()) == 0 {
			return nil
		}
		if _, err := appendLogFrames(d.packLogPath(), [][]byte{encodePackLogDelete(hash)}); err != nil {
			return err
		}
		d.invalidatePackDoc()
		return d.maybeCompactPack()
	})
}

// PutChunkLocation records a chunk location if not already present.
func (d *DB) PutChunkLocation(hash string, l chunk.Location, source string) error {
	return d.PutChunkLocations([]ChunkLocationRow{{Hash: hash, Location: l, Source: source}})
}

// UpsertChunkLocation records or replaces a chunk location.
func (d *DB) UpsertChunkLocation(hash string, l chunk.Location, source string) error {
	return d.withWrite(func() error {
		rec := encodePackRecord(nil, hash, l, source)
		payload := make([]byte, 1+len(rec))
		payload[0] = packLogPut
		copy(payload[1:], rec)
		if _, err := appendLogFrames(d.packLogPath(), [][]byte{payload}); err != nil {
			return err
		}
		d.invalidatePackDoc()
		return d.maybeCompactPack()
	})
}

// PutChunkLocations inserts many chunk locations in one batch (existing keys
// win, mirroring INSERT OR IGNORE).
func (d *DB) PutChunkLocations(rows []ChunkLocationRow) error {
	if len(rows) == 0 {
		return nil
	}
	return d.withWrite(func() error {
		fresh := fileSize(d.packSnapPath()) == 0 && fileSize(d.packLogPath()) == 0
		if fresh {
			// Streaming fresh-index write avoids holding a second encoded copy
			// of a large clone's chunk rows in memory.
			uniq := make(map[string]int, len(rows))
			ordered := make([]ChunkLocationRow, 0, len(rows))
			for _, r := range rows {
				if r.Hash == "" {
					continue
				}
				if _, ok := uniq[r.Hash]; ok {
					continue
				}
				uniq[r.Hash] = len(ordered)
				ordered = append(ordered, r)
			}
			if len(ordered) == 0 {
				return nil
			}
			sort.Slice(ordered, func(i, j int) bool { return ordered[i].Hash < ordered[j].Hash })
			w, err := newSnapshotWriter(d.packSnapPath(), packSnapMagic)
			if err != nil {
				return err
			}
			var scratch []byte
			for _, r := range ordered {
				scratch = encodePackRecord(scratch, r.Hash, r.Location, r.Source)
				if err := w.WriteRecord(scratch); err != nil {
					w.Abort()
					return err
				}
			}
			if err := w.Finish(); err != nil {
				return err
			}
			d.invalidatePackDoc()
			return nil
		}
		doc := d.loadPackDocFresh()
		seen := make(map[string]struct{}, len(rows))
		ops := make([]packOp, 0, len(rows))
		total := 0
		for _, r := range rows {
			if r.Hash == "" {
				continue
			}
			if _, ok := seen[r.Hash]; ok {
				continue
			}
			seen[r.Hash] = struct{}{}
			if doc.hasKey(r.Hash) {
				continue
			}
			rec := encodePackRecord(nil, r.Hash, r.Location, r.Source)
			v, ok := parsePackRecord(rec)
			if !ok {
				continue
			}
			ops = append(ops, packOp{key: v.key, rec: rec})
			total += len(rec) + 1 + logFrameHeader
		}
		if len(ops) == 0 {
			return nil
		}
		snapSize := fileSize(d.packSnapPath())
		threshold := packLogThreshold(snapSize)
		if int64(total) > threshold {
			return d.rewritePackIndex(ops, nil)
		}
		payloads := make([][]byte, 0, len(ops))
		for _, op := range ops {
			payload := make([]byte, 1+len(op.rec))
			payload[0] = packLogPut
			copy(payload[1:], op.rec)
			payloads = append(payloads, payload)
		}
		if _, err := appendLogFrames(d.packLogPath(), payloads); err != nil {
			return err
		}
		d.invalidatePackDoc()
		return d.maybeCompactPack()
	})
}

// IndexIngested reports whether an index object has been merged locally.
func (d *DB) IndexIngested(idxKey string) (bool, error) {
	var found bool
	err := d.withRead(func() error {
		var f ingestedFile
		if err := readJSONFile(d.ingestedFile(), &f); err != nil {
			return err
		}
		_, found = f.Indexes[idxKey]
		return nil
	})
	return found, err
}

type ingestedFile struct {
	Version int              `json:"version"`
	Indexes map[string]int64 `json:"indexes"`
}

// MarkIndexIngested records an index object as merged.
func (d *DB) MarkIndexIngested(idxKey string) error {
	return d.withWrite(func() error {
		var f ingestedFile
		if err := readJSONFile(d.ingestedFile(), &f); err != nil {
			return err
		}
		if f.Indexes == nil {
			f.Indexes = map[string]int64{}
		}
		f.Version = 1
		f.Indexes[idxKey] = time.Now().UnixNano()
		return writeJSONFile(d.ingestedFile(), &f)
	})
}

// DeletePackIndex removes pack_index entries pointing at a pruned pack.
func (d *DB) DeletePackIndex(packHash string) error {
	return d.withWrite(func() error {
		if fileSize(d.packSnapPath()) == 0 && fileSize(d.packLogPath()) == 0 {
			return nil
		}
		return d.rewritePackIndex(nil, func(v packRecordView) (bool, []byte) {
			if bytesViewString(v.packHash) == packHash {
				return false, nil
			}
			return true, nil
		})
	})
}

// DeleteIngestedIndex removes an ingested index marker when its .idx is pruned.
func (d *DB) DeleteIngestedIndex(idxKey string) error {
	return d.withWrite(func() error {
		var f ingestedFile
		if err := readJSONFile(d.ingestedFile(), &f); err != nil {
			return err
		}
		if _, ok := f.Indexes[idxKey]; !ok {
			return nil
		}
		delete(f.Indexes, idxKey)
		if f.Indexes == nil {
			f.Indexes = map[string]int64{}
		}
		f.Version = 1
		return writeJSONFile(d.ingestedFile(), &f)
	})
}

// RenamePackSource updates pack_index.source when a remote is renamed.
func (d *DB) RenamePackSource(oldSource, newSource string) error {
	return d.withWrite(func() error {
		if fileSize(d.packSnapPath()) == 0 && fileSize(d.packLogPath()) == 0 {
			return nil
		}
		return d.rewritePackIndex(nil, func(v packRecordView) (bool, []byte) {
			if bytesViewString(v.source) != oldSource {
				return true, nil
			}
			lc := v.located()
			rec := encodePackRecord(nil, bytesViewString(v.key), lc.Location, newSource)
			return true, rec
		})
	})
}

// DeletePackSource removes pack_index entries belonging to a removed remote
// and clears ingested_indexes so surviving remotes re-ingest shared indexes.
func (d *DB) DeletePackSource(source string) error {
	return d.withWrite(func() error {
		if err := removeIfExists(d.ingestedFile()); err != nil {
			return err
		}
		if fileSize(d.packSnapPath()) == 0 && fileSize(d.packLogPath()) == 0 {
			return nil
		}
		return d.rewritePackIndex(nil, func(v packRecordView) (bool, []byte) {
			if bytesViewString(v.source) == source {
				return false, nil
			}
			return true, nil
		})
	})
}

type metaFile struct {
	Version int               `json:"version"`
	Values  map[string]string `json:"values"`
}

// GetMeta reads a key from the local meta document.
func (d *DB) GetMeta(key string) (string, bool, error) {
	var (
		v  string
		ok bool
	)
	err := d.withRead(func() error {
		var f metaFile
		if err := readJSONFile(d.metaFile(), &f); err != nil {
			return err
		}
		v, ok = f.Values[key]
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return v, ok, nil
}

// PutMeta writes a key into the local meta document.
func (d *DB) PutMeta(key, value string) error {
	return d.withWrite(func() error {
		var f metaFile
		if err := readJSONFile(d.metaFile(), &f); err != nil {
			return err
		}
		if f.Values == nil {
			f.Values = map[string]string{}
		}
		f.Version = 1
		f.Values[key] = value
		return writeJSONFile(d.metaFile(), &f)
	})
}

// DeleteMeta removes a key from the local meta document.
func (d *DB) DeleteMeta(key string) error {
	return d.withWrite(func() error {
		var f metaFile
		if err := readJSONFile(d.metaFile(), &f); err != nil {
			return err
		}
		if _, ok := f.Values[key]; !ok {
			return nil
		}
		delete(f.Values, key)
		if f.Values == nil {
			f.Values = map[string]string{}
		}
		f.Version = 1
		return writeJSONFile(d.metaFile(), &f)
	})
}

// RenameMeta moves a meta value from oldKey to newKey if oldKey exists.
func (d *DB) RenameMeta(oldKey, newKey string) error {
	return d.withWrite(func() error {
		var f metaFile
		if err := readJSONFile(d.metaFile(), &f); err != nil {
			return err
		}
		v, ok := f.Values[oldKey]
		if !ok {
			return nil
		}
		if f.Values == nil {
			f.Values = map[string]string{}
		}
		f.Values[newKey] = v
		delete(f.Values, oldKey)
		f.Version = 1
		return writeJSONFile(d.metaFile(), &f)
	})
}
