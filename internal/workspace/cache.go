package workspace

import (
	"os"
	"path/filepath"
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

// Put stores chunk bytes, then trims the cache to its budget.
func (c *Cache) Put(hash string, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	dst := c.Path(hash)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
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
	if err := c.db.CacheTouch(hash, int64(len(data))); err != nil {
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
