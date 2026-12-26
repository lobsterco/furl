package workspace

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS checkouts (
    checkout_id TEXT PRIMARY KEY,
    dir_path    TEXT NOT NULL UNIQUE,
    branch      TEXT NOT NULL,
    head_snap   TEXT NOT NULL,
    view_json   TEXT NOT NULL,
    updated_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS stat_cache (
    checkout_id TEXT NOT NULL,
    path        TEXT NOT NULL,
    mtime_ns    INTEGER NOT NULL,
    size        INTEGER NOT NULL,
    inode       INTEGER NOT NULL,
    mode        INTEGER NOT NULL,
    file_hash   TEXT NOT NULL,
    chunks_json TEXT NOT NULL,
    PRIMARY KEY (checkout_id, path),
    FOREIGN KEY (checkout_id) REFERENCES checkouts(checkout_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS pack_index (
    chunk_hash  TEXT PRIMARY KEY,
    pack_hash   TEXT NOT NULL,
    offset      INTEGER NOT NULL,
    stored_len  INTEGER NOT NULL,
    raw_len     INTEGER NOT NULL,
    compression INTEGER NOT NULL,
    source      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS ingested_indexes (
    idx_key     TEXT PRIMARY KEY,
    ingested_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS chunk_cache (
    chunk_hash  TEXT PRIMARY KEY,
    size        INTEGER NOT NULL,
    last_used   INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_pack_index_pack_hash ON pack_index(pack_hash);
CREATE INDEX IF NOT EXISTS idx_pack_index_source ON pack_index(source);
CREATE INDEX IF NOT EXISTS idx_chunk_cache_last_used ON chunk_cache(last_used);
`

// DB is the local, rebuildable state cache.
type DB struct {
	sql *sql.DB
}

// OpenState opens (creating if needed) <repoRoot>/.furl/state.db with the
// concurrency pragmas every writer depends on.
func OpenState(repoRoot string) (*DB, error) {
	dir := Dir(repoRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := StatePath(repoRoot)
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	if _, err := conn.Exec(schema); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("workspace: init state db: %w", err)
	}
	return &DB{sql: conn}, nil
}

// Close releases the database handle.
func (d *DB) Close() error { return d.sql.Close() }

// SQL exposes the handle for tests and advanced queries.
func (d *DB) SQL() *sql.DB { return d.sql }

// CheckoutRow is one registered working directory.
type CheckoutRow struct {
	CheckoutID string
	DirPath    string
	Branch     string
	Head       string
	ViewJSON   string
}

// UpsertCheckout registers or refreshes a checkout.
func (d *DB) UpsertCheckout(row CheckoutRow) error {
	_, err := d.sql.Exec(`
INSERT INTO checkouts (checkout_id, dir_path, branch, head_snap, view_json, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_id) DO UPDATE SET
  dir_path=excluded.dir_path, branch=excluded.branch, head_snap=excluded.head_snap,
  view_json=excluded.view_json, updated_at=excluded.updated_at`,
		row.CheckoutID, row.DirPath, row.Branch, row.Head, row.ViewJSON, time.Now().UnixNano())
	return err
}

// DeleteCheckout removes a checkout and its stat rows.
func (d *DB) DeleteCheckout(checkoutID string) error {
	if _, err := d.sql.Exec(`DELETE FROM stat_cache WHERE checkout_id = ?`, checkoutID); err != nil {
		return err
	}
	_, err := d.sql.Exec(`DELETE FROM checkouts WHERE checkout_id = ?`, checkoutID)
	return err
}

// ListCheckouts returns every registered checkout.
func (d *DB) ListCheckouts() ([]CheckoutRow, error) {
	rows, err := d.sql.Query(`SELECT checkout_id, dir_path, branch, head_snap, view_json FROM checkouts ORDER BY branch`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckoutRow
	for rows.Next() {
		var r CheckoutRow
		if err := rows.Scan(&r.CheckoutID, &r.DirPath, &r.Branch, &r.Head, &r.ViewJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// StatRow is a cached working-tree file record.
type StatRow struct {
	CheckoutID string
	Path       string
	MtimeNS    int64
	Size       int64
	Inode      int64
	Mode       uint32
	FileHash   string
	ChunksJSON string
}

// GetStat returns the cached record for a path.
func (d *DB) GetStat(checkoutID, path string) (*StatRow, bool, error) {
	row := d.sql.QueryRow(`
SELECT checkout_id, path, mtime_ns, size, inode, mode, file_hash, chunks_json
FROM stat_cache WHERE checkout_id = ? AND path = ?`, checkoutID, path)
	var r StatRow
	err := row.Scan(&r.CheckoutID, &r.Path, &r.MtimeNS, &r.Size, &r.Inode, &r.Mode, &r.FileHash, &r.ChunksJSON)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &r, true, nil
}

// LoadStats prefetches every cached stat row for one checkout into a map in a
// single query. Avoiding one SQLite SELECT per file turns a 100k-file scan
// from ~100k DB round trips into one scan + in-memory map lookups.
func (d *DB) LoadStats(checkoutID string) (map[string]StatRow, error) {
	rows, err := d.sql.Query(`
SELECT checkout_id, path, mtime_ns, size, inode, mode, file_hash, chunks_json
FROM stat_cache WHERE checkout_id = ?`, checkoutID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]StatRow)
	for rows.Next() {
		var r StatRow
		if err := rows.Scan(&r.CheckoutID, &r.Path, &r.MtimeNS, &r.Size, &r.Inode, &r.Mode, &r.FileHash, &r.ChunksJSON); err != nil {
			return nil, err
		}
		out[r.Path] = r
	}
	return out, rows.Err()
}

// StatStream iterates cached stat rows for one checkout in path order without
// loading them into a map. The database has a single connection, so callers
// must Close the stream before issuing another query or write.
type StatStream struct {
	rows   *sql.Rows
	slim   bool
	cur    StatRow
	ok     bool
	err    error
	closed bool
}

// OpenStatStream opens a path-ordered stream over one checkout's stat cache.
func (d *DB) OpenStatStream(ctx context.Context, checkoutID string) (*StatStream, error) {
	return d.openStatStream(ctx, checkoutID, false)
}

// OpenStatStreamSlim opens a path-ordered stat stream without chunks_json or
// checkout_id for callers (status/diff) that only need stat metadata and the
// file hash.
func (d *DB) OpenStatStreamSlim(ctx context.Context, checkoutID string) (*StatStream, error) {
	return d.openStatStream(ctx, checkoutID, true)
}

func (d *DB) openStatStream(ctx context.Context, checkoutID string, slim bool) (*StatStream, error) {
	query := `
SELECT checkout_id, path, mtime_ns, size, inode, mode, file_hash, chunks_json
FROM stat_cache WHERE checkout_id = ? ORDER BY path`
	if slim {
		query = `
SELECT path, mtime_ns, size, inode, mode, file_hash
FROM stat_cache WHERE checkout_id = ? ORDER BY path`
	}
	rows, err := d.sql.QueryContext(ctx, query, checkoutID)
	if err != nil {
		return nil, err
	}
	return &StatStream{rows: rows, slim: slim}, nil
}

// Next advances the stream to the next row. It returns false at end of stream
// or on error; Err reports the error.
func (s *StatStream) Next() bool {
	if s.closed || s.err != nil {
		s.ok = false
		return false
	}
	if !s.rows.Next() {
		s.ok = false
		if err := s.rows.Err(); err != nil {
			s.err = err
		}
		return false
	}
	var r StatRow
	var err error
	if s.slim {
		err = s.rows.Scan(&r.Path, &r.MtimeNS, &r.Size, &r.Inode, &r.Mode, &r.FileHash)
	} else {
		err = s.rows.Scan(&r.CheckoutID, &r.Path, &r.MtimeNS, &r.Size, &r.Inode, &r.Mode, &r.FileHash, &r.ChunksJSON)
	}
	if err != nil {
		s.ok = false
		s.err = err
		return false
	}
	s.cur = r
	s.ok = true
	return true
}

// Row returns the row most recently returned by Next.
func (s *StatStream) Row() StatRow { return s.cur }

// Err returns the first iteration error, if any.
func (s *StatStream) Err() error { return s.err }

// Close releases the underlying query rows.
func (s *StatStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.ok = false
	return s.rows.Close()
}

// StatBuffer collects stat-cache rows during a tree walk so they can be
// written in one transaction. Writing 100k rows one statement at a time
// dominates a first snapshot of a large repo.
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

const statUpsert = `
INSERT INTO stat_cache (checkout_id, path, mtime_ns, size, inode, mode, file_hash, chunks_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_id, path) DO UPDATE SET
  mtime_ns=excluded.mtime_ns, size=excluded.size, inode=excluded.inode, mode=excluded.mode,
  file_hash=excluded.file_hash, chunks_json=excluded.chunks_json`

// FlushStats writes buffered rows in a single transaction. The cache is
// advisory, so a partial failure is reported but never corrupts repository
// state.
func (d *DB) FlushStats(rows []StatRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(statUpsert)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, r := range rows {
		if _, err := stmt.Exec(r.CheckoutID, r.Path, r.MtimeNS, r.Size, r.Inode, r.Mode, r.FileHash, r.ChunksJSON); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return err
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// PutStat stores a stat record.
func (d *DB) PutStat(r StatRow) error {
	_, err := d.sql.Exec(statUpsert, r.CheckoutID, r.Path, r.MtimeNS, r.Size, r.Inode, r.Mode, r.FileHash, r.ChunksJSON)
	return err
}

// DeleteStat drops a stat record.
func (d *DB) DeleteStat(checkoutID, path string) error {
	_, err := d.sql.Exec(`DELETE FROM stat_cache WHERE checkout_id = ? AND path = ?`, checkoutID, path)
	return err
}

// ChunkLocation looks up where a chunk lives.
func (d *DB) ChunkLocation(hash string) (chunk.Location, bool, error) {
	loc, _, ok, err := d.ChunkLocationWithSource(hash)
	return loc, ok, err
}

// ChunkLocationWithSource looks up where a chunk lives along with the source
// tier/remote name ("local", "remote", or a configured remote name) that
// indexed it.
func (d *DB) ChunkLocationWithSource(hash string) (chunk.Location, string, bool, error) {
	row := d.sql.QueryRow(`SELECT pack_hash, offset, stored_len, raw_len, compression, source FROM pack_index WHERE chunk_hash = ?`, hash)
	var (
		l      chunk.Location
		source string
	)
	err := row.Scan(&l.PackHash, &l.Offset, &l.StoredLen, &l.RawLen, &l.Compression, &source)
	if err == sql.ErrNoRows {
		return chunk.Location{}, "", false, nil
	}
	if err != nil {
		return chunk.Location{}, "", false, err
	}
	return l, source, true, nil
}

// LocatedChunk is one batched chunk-location lookup result.
type LocatedChunk struct {
	Location chunk.Location
	Source   string
}

// ChunkLocationsWithSource resolves many chunk hashes in a few batched SELECTs
// instead of one SQLite query per chunk on large checkouts.
func (d *DB) ChunkLocationsWithSource(hashes []string) (map[string]LocatedChunk, error) {
	out := make(map[string]LocatedChunk, len(hashes))
	const batchSize = 400
	for start := 0; start < len(hashes); start += batchSize {
		end := start + batchSize
		if end > len(hashes) {
			end = len(hashes)
		}
		batch := hashes[start:end]
		if len(batch) == 0 {
			continue
		}
		placeholders := strings.Repeat("?,", len(batch)-1) + "?"
		args := make([]any, len(batch))
		for i, h := range batch {
			args[i] = h
		}
		rows, err := d.sql.Query(
			`SELECT chunk_hash, pack_hash, offset, stored_len, raw_len, compression, source FROM pack_index WHERE chunk_hash IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				hash string
				loc  chunk.Location
				src  string
			)
			if err := rows.Scan(&hash, &loc.PackHash, &loc.Offset, &loc.StoredLen, &loc.RawLen, &loc.Compression, &src); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[hash] = LocatedChunk{Location: loc, Source: src}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

const packIndexInsert = `
INSERT INTO pack_index (chunk_hash, pack_hash, offset, stored_len, raw_len, compression, source)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(chunk_hash) DO NOTHING`

// ChunkLocationRow is one row for batched pack_index insertion.
type ChunkLocationRow struct {
	Hash     string
	Location chunk.Location
	Source   string
}

// KnownChunks prefetches every indexed chunk hash into a set in one query so
// snap and verifyStaged do not issue one SELECT per chunk.
func (d *DB) KnownChunks() (map[string]struct{}, error) {
	rows, err := d.sql.Query(`SELECT chunk_hash FROM pack_index`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = struct{}{}
	}
	return out, rows.Err()
}

// DeleteChunkLocation evicts one cached chunk location so a subsequent remote
// index sync can re-index it from a newer pack index.
func (d *DB) DeleteChunkLocation(hash string) error {
	_, err := d.sql.Exec(`DELETE FROM pack_index WHERE chunk_hash = ?`, hash)
	return err
}

// PutChunkLocation records a chunk location.
func (d *DB) PutChunkLocation(hash string, l chunk.Location, source string) error {
	_, err := d.sql.Exec(packIndexInsert, hash, l.PackHash, l.Offset, l.StoredLen, l.RawLen, l.Compression, source)
	return err
}

const packIndexUpsert = `
INSERT INTO pack_index (chunk_hash, pack_hash, offset, stored_len, raw_len, compression, source)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(chunk_hash) DO UPDATE SET
  pack_hash=excluded.pack_hash, offset=excluded.offset, stored_len=excluded.stored_len,
  raw_len=excluded.raw_len, compression=excluded.compression, source=excluded.source`

// UpsertChunkLocation records or replaces a chunk location so callers can
// repair a stale pack_index row after recovering a chunk from a live pack.
func (d *DB) UpsertChunkLocation(hash string, l chunk.Location, source string) error {
	_, err := d.sql.Exec(packIndexUpsert, hash, l.PackHash, l.Offset, l.StoredLen, l.RawLen, l.Compression, source)
	return err
}

// PutChunkLocations inserts many chunk locations in a single transaction.
func (d *DB) PutChunkLocations(rows []ChunkLocationRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(packIndexInsert)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, r := range rows {
		if _, err := stmt.Exec(r.Hash, r.Location.PackHash, r.Location.Offset, r.Location.StoredLen, r.Location.RawLen, r.Location.Compression, r.Source); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return err
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// IndexIngested reports whether an index object has been merged locally.
func (d *DB) IndexIngested(idxKey string) (bool, error) {
	var n int
	err := d.sql.QueryRow(`SELECT COUNT(*) FROM ingested_indexes WHERE idx_key = ?`, idxKey).Scan(&n)
	return n > 0, err
}

// MarkIndexIngested records an index object as merged.
func (d *DB) MarkIndexIngested(idxKey string) error {
	_, err := d.sql.Exec(`INSERT INTO ingested_indexes (idx_key, ingested_at) VALUES (?, ?) ON CONFLICT(idx_key) DO NOTHING`,
		idxKey, time.Now().UnixNano())
	return err
}

// CacheTouch records a cache hit.
func (d *DB) CacheTouch(hash string, size int64) error {
	_, err := d.sql.Exec(`
INSERT INTO chunk_cache (chunk_hash, size, last_used) VALUES (?, ?, ?)
ON CONFLICT(chunk_hash) DO UPDATE SET last_used=excluded.last_used`,
		hash, size, time.Now().UnixNano())
	return err
}

const cacheTouchInsert = `
INSERT INTO chunk_cache (chunk_hash, size, last_used) VALUES (?, ?, ?)
ON CONFLICT(chunk_hash) DO UPDATE SET last_used=excluded.last_used`

// CacheTouchMany records many cache writes in one transaction.
func (d *DB) CacheTouchMany(sizes map[string]int64) error {
	if len(sizes) == 0 {
		return nil
	}
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(cacheTouchInsert)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	now := time.Now().UnixNano()
	for hash, size := range sizes {
		if _, err := stmt.Exec(hash, size, now); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return err
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// CacheTotal returns the number of cached bytes.
func (d *DB) CacheTotal() (int64, error) {
	var total sql.NullInt64
	if err := d.sql.QueryRow(`SELECT SUM(size) FROM chunk_cache`).Scan(&total); err != nil {
		return 0, err
	}
	return total.Int64, nil
}

// CacheEvictionCandidate is one least-recently-used entry.
type CacheEvictionCandidate struct {
	Hash string
	Size int64
}

// CacheLRU returns cached chunks oldest-first.
func (d *DB) CacheLRU() ([]CacheEvictionCandidate, error) {
	rows, err := d.sql.Query(`SELECT chunk_hash, size FROM chunk_cache ORDER BY last_used ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CacheEvictionCandidate
	for rows.Next() {
		var c CacheEvictionCandidate
		if err := rows.Scan(&c.Hash, &c.Size); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CacheRemove drops one cache record.
func (d *DB) CacheRemove(hash string) error {
	_, err := d.sql.Exec(`DELETE FROM chunk_cache WHERE chunk_hash = ?`, hash)
	return err
}

// ClearChunkCache removes all rows from chunk_cache.
func (d *DB) ClearChunkCache() error {
	_, err := d.sql.Exec(`DELETE FROM chunk_cache`)
	return err
}

// DeletePackIndex removes pack_index entries pointing at a pruned pack.
func (d *DB) DeletePackIndex(packHash string) error {
	_, err := d.sql.Exec(`DELETE FROM pack_index WHERE pack_hash = ?`, packHash)
	return err
}

// DeleteIngestedIndex removes an ingested index marker when its .idx is pruned.
func (d *DB) DeleteIngestedIndex(idxKey string) error {
	_, err := d.sql.Exec(`DELETE FROM ingested_indexes WHERE idx_key = ?`, idxKey)
	return err
}

// RenamePackSource updates pack_index.source when a remote is renamed.
func (d *DB) RenamePackSource(oldSource, newSource string) error {
	_, err := d.sql.Exec(`UPDATE pack_index SET source = ? WHERE source = ?`, newSource, oldSource)
	return err
}

// DeletePackSource removes pack_index entries belonging to a removed or
// repointed remote and clears ingested_indexes so surviving remotes re-ingest
// any shared .idx keys cleanly.
func (d *DB) DeletePackSource(source string) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM pack_index WHERE source = ?`, source); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM ingested_indexes`); err != nil {
		return err
	}
	return tx.Commit()
}

// GetMeta reads a key from the local meta table.
func (d *DB) GetMeta(key string) (string, bool, error) {
	var v string
	err := d.sql.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// PutMeta writes a key into the local meta table.
func (d *DB) PutMeta(key, value string) error {
	_, err := d.sql.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// DeleteMeta removes a key from the local meta table.
func (d *DB) DeleteMeta(key string) error {
	_, err := d.sql.Exec(`DELETE FROM meta WHERE key = ?`, key)
	return err
}

// RenameMeta moves a meta value from oldKey to newKey if oldKey exists.
func (d *DB) RenameMeta(oldKey, newKey string) error {
	v, ok, err := d.GetMeta(oldKey)
	if err != nil || !ok {
		return err
	}
	if err := d.PutMeta(newKey, v); err != nil {
		return err
	}
	return d.DeleteMeta(oldKey)
}
