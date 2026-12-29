package history

import (
	"container/list"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	// DefaultMemberCacheBytes bounds decoded plaintext members (including delta
	// bases/dictionaries) cached in memory per history store wrapper.
	DefaultMemberCacheBytes = 64 << 20
	// DefaultRangeCacheBytes bounds raw pack range bytes cached in memory.
	DefaultRangeCacheBytes = 32 << 20
	// DefaultDiskCacheBytes bounds the optional on-disk decoded-member cache.
	DefaultDiskCacheBytes = 256 << 20
)

// byteLRU is a concurrency-safe byte-bounded LRU map. Values are treated as
// immutable by callers (decoded plaintext bytes are never mutated after put).
type byteLRU struct {
	mu    sync.Mutex
	max   int64
	size  int64
	ll    *list.List
	items map[string]*list.Element
}

type lruItem struct {
	key string
	val []byte
}

func newByteLRU(max int64) *byteLRU {
	return &byteLRU{max: max, ll: list.New(), items: map[string]*list.Element{}}
}

func (c *byteLRU) setMax(max int64) {
	c.mu.Lock()
	c.max = max
	c.evictLocked()
	c.mu.Unlock()
}

func (c *byteLRU) get(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*lruItem).val, true
}

func (c *byteLRU) put(key string, val []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.max <= 0 || int64(len(val)) > c.max {
		return
	}
	if el, ok := c.items[key]; ok {
		item := el.Value.(*lruItem)
		c.size -= int64(len(item.val))
		item.val = val
		c.size += int64(len(val))
		c.ll.MoveToFront(el)
		c.evictLocked()
		return
	}
	item := &lruItem{key: key, val: val}
	el := c.ll.PushFront(item)
	c.items[key] = el
	c.size += int64(len(val))
	c.evictLocked()
}

func (c *byteLRU) evictLocked() {
	for c.size > c.max && c.ll.Len() > 0 {
		el := c.ll.Back()
		item := el.Value.(*lruItem)
		c.ll.Remove(el)
		delete(c.items, item.key)
		c.size -= int64(len(item.val))
	}
}

func (c *byteLRU) stats() (items int, bytes int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len(), c.size
}

// diskCache is a bounded on-disk cache of decoded plaintext members keyed by
// pack location. Best-effort: all failures are ignored (reads fall back to the
// pack).
type diskCache struct {
	dir      string
	max      int64
	mu       sync.Mutex
	approx   int64
	trimmed  bool
	opsSince int
}

func newDiskCache(dir string, max int64) *diskCache {
	if dir == "" || max <= 0 {
		return nil
	}
	_ = os.MkdirAll(dir, 0o755)
	return &diskCache{dir: dir, max: max}
}

func diskCacheKey(packHash string, off, storedLen, rawLen int64) string {
	return packHash + "-" + strconv.FormatInt(off, 10) + "-" + strconv.FormatInt(storedLen, 10) + "-" + strconv.FormatInt(rawLen, 10)
}

func (d *diskCache) path(key string) string {
	return filepath.Join(d.dir, key)
}

func (d *diskCache) get(key string) ([]byte, bool) {
	if d == nil {
		return nil, false
	}
	data, err := os.ReadFile(d.path(key))
	if err != nil {
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(d.path(key), now, now)
	return data, true
}

func (d *diskCache) put(key string, val []byte) {
	if d == nil || int64(len(val)) > d.max {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	dst := d.path(key)
	tmp, err := os.CreateTemp(d.dir, ".tmp-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(val); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(name, dst); err != nil {
		return
	}
	renamed = true
	d.approx += int64(len(val))
	d.opsSince++
	if d.approx > d.max || d.opsSince >= 256 {
		d.opsSince = 0
		d.trimLocked()
	}
}

func (d *diskCache) trimLocked() {
	type cand struct {
		path string
		size int64
		mod  time.Time
	}
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return
	}
	var (
		cands []cand
		total int64
	)
	for _, e := range entries {
		if e.IsDir() || len(e.Name()) > 0 && e.Name()[0] == '.' {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		cands = append(cands, cand{path: filepath.Join(d.dir, e.Name()), size: info.Size(), mod: info.ModTime()})
		total += info.Size()
	}
	d.approx = total
	if total <= d.max {
		return
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.Before(cands[j].mod) })
	target := d.max * 3 / 4
	for _, c := range cands {
		if total <= target {
			break
		}
		if err := os.Remove(c.path); err == nil {
			total -= c.size
		}
	}
	d.approx = total
}
