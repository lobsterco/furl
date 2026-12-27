package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"
)

// Cache is the shared, bounded local chunk cache rooted at
// <repoRoot>/.furl/cache. Cache membership, sizes, and LRU order are derived
// from the chunk directory itself: file mtime is the last-used time, updated on
// hits, and eviction scans shard directories only when over budget.
type Cache struct {
	dir string
	max int64
	mu  sync.Mutex
}

// NewCache builds a cache rooted at <repoRoot>/.furl/cache.
func NewCache(repoRoot string, max int64) (*Cache, error) {
	dir := CacheDir(repoRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if max <= 0 {
		max = DefaultMaxCacheBytes
	}
	return &Cache{dir: dir, max: max}, nil
}

// Path is the on-disk location of a chunk.
func (c *Cache) Path(hash string) string {
	shard := "00"
	if len(hash) >= 2 {
		shard = hash[:2]
	}
	return filepath.Join(c.dir, shard, hash)
}

// Get returns cached chunk bytes and refreshes the chunk's last-used time.
func (c *Cache) Get(hash string) ([]byte, bool) {
	p := c.Path(hash)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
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

// PutBatch stores many chunks with bounded parallel file writes, then trims
// once if the cache exceeded its budget.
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
	return c.evict()
}

type cacheCandidate struct {
	path string
	size int64
	mod  time.Time
}

// scanCache lists cached chunk files with sizes and mtimes.
func (c *Cache) scanCache() ([]cacheCandidate, int64, error) {
	shards, err := os.ReadDir(c.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	var (
		out   []cacheCandidate
		total int64
	)
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != 2 {
			continue
		}
		dir := filepath.Join(c.dir, shard.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			name := ent.Name()
			if len(name) == 0 || name[0] == '.' {
				continue
			}
			info, err := ent.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			size := info.Size()
			out = append(out, cacheCandidate{
				path: filepath.Join(dir, name),
				size: size,
				mod:  info.ModTime(),
			})
			total += size
		}
	}
	return out, total, nil
}

// evict trims to 85% of the budget, oldest mtime first.
func (c *Cache) evict() error {
	candidates, total, err := c.scanCache()
	if err != nil {
		return err
	}
	if total <= c.max {
		return nil
	}
	target := int64(float64(c.max) * 0.85)
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].mod.Equal(candidates[j].mod) {
			return candidates[i].mod.Before(candidates[j].mod)
		}
		return candidates[i].path < candidates[j].path
	})
	for _, cand := range candidates {
		if total <= target {
			break
		}
		if err := os.Remove(cand.path); err == nil {
			total -= cand.size
		}
	}
	return nil
}

// Delete removes a single chunk from disk.
func (c *Cache) Delete(hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = os.Remove(c.Path(hash))
}

// Clear removes every cached chunk.
func (c *Cache) Clear() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	shards, err := os.ReadDir(c.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != 2 {
			continue
		}
		dir := filepath.Join(c.dir, shard.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			_ = os.Remove(filepath.Join(dir, ent.Name()))
		}
	}
	return nil
}

// Total reports the current cached byte count.
func (c *Cache) Total() (int64, error) {
	_, total, err := c.scanCache()
	return total, err
}
