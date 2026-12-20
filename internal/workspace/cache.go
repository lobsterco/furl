package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// Cache is the shared, bounded local chunk cache.
type Cache struct {
	dir string
	db  *DB
	max int64
	mu  sync.Mutex
}

// NewCache builds a cache rooted at <repoRoot>/.furl/cache.
func NewCache(repoRoot string, db *DB, max int64) (*Cache, error) {
	dir := CacheDir(repoRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if max <= 0 {
		max = DefaultMaxCacheBytes
	}
	return &Cache{dir: dir, db: db, max: max}, nil
}

// Path is the on-disk location of a chunk.
func (c *Cache) Path(hash string) string {
	shard := "00"
	if len(hash) >= 2 {
		shard = hash[:2]
	}
	return filepath.Join(c.dir, shard, hash)
}

// Get returns cached chunk bytes.
func (c *Cache) Get(hash string) ([]byte, bool) {
	data, err := os.ReadFile(c.Path(hash))
	if err != nil {
		return nil, false
	}
	_ = c.db.CacheTouch(hash, int64(len(data)))
	return data, true
}

func writeCacheFile(dst string, data []byte) error {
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
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		return err
	}
	renamed = true
	return nil
}

// Put stores chunk bytes, then trims the cache to its budget.
func (c *Cache) Put(hash string, data []byte) error {
	return c.PutBatch(map[string][]byte{hash: data})
}

// PutBatch stores many chunks with bounded parallel file writes and one
// batched SQLite touch/eviction pass. Large checkouts otherwise pay one
// global mutex lock, one SQLite write, and one eviction query per chunk.
func (c *Cache) PutBatch(items map[string][]byte) error {
	if len(items) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	dirs := make(map[string]struct{})
	for hash := range items {
		dirs[filepath.Dir(c.Path(hash))] = struct{}{}
	}
	for dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	workers := runtime.GOMAXPROCS(0)
	if workers < 2 {
		workers = 2
	}
	if workers > 16 {
		workers = 16
	}
	if workers > len(items) {
		workers = len(items)
	}
	type cacheJob struct {
		hash string
		data []byte
	}
	jobs := make(chan cacheJob, len(items))
	for hash, data := range items {
		jobs <- cacheJob{hash: hash, data: data}
	}
	close(jobs)
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if err := writeCacheFile(c.Path(job.hash), job.data); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	sizes := make(map[string]int64, len(items))
	for hash, data := range items {
		sizes[hash] = int64(len(data))
	}
	if err := c.db.CacheTouchMany(sizes); err != nil {
		return err
	}
	return c.evict()
}

// evict trims to 85% of the budget, oldest first.
func (c *Cache) evict() error {
	total, err := c.db.CacheTotal()
	if err != nil {
		return err
	}
	if total <= c.max {
		return nil
	}
	target := int64(float64(c.max) * 0.85)
	candidates, err := c.db.CacheLRU()
	if err != nil {
		return err
	}
	for _, cand := range candidates {
		if total <= target {
			break
		}
		_ = os.Remove(c.Path(cand.Hash))
		if err := c.db.CacheRemove(cand.Hash); err != nil {
			return err
		}
		total -= cand.Size
	}
	return nil
}

// Delete removes a single chunk from disk and the local cache index.
func (c *Cache) Delete(hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = os.Remove(c.Path(hash))
	_ = c.db.CacheRemove(hash)
}

// Total reports the current cached byte count.
func (c *Cache) Total() (int64, error) { return c.db.CacheTotal() }
