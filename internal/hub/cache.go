package hub

import (
	"bytes"
	"container/list"
	"context"
	"io"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

const (
	hubObjCacheMaxBytes     = 32 << 20 // 32 MiB bounded in-memory LRU for immutable snapshots/manifests/indexes
	hubObjCacheMaxItems     = 4096     // hard item cap so zero/tiny objects cannot exhaust heap
	hubObjCacheMaxItemBytes = 4 << 20  // never pin single objects > 4 MiB in RAM
	hubObjCacheEntryBase    = 128      // per-entry map/list struct overhead estimate
	hubCompareCacheMaxItems = 64       // bounded LRU of immutable (baseSnap, headSnap) PR/Compare diffs
	hubCompareCacheMaxBytes = 24 << 20 // 24 MiB estimated cap for cached CompareResult payloads
	hubMetaCacheMaxItems    = 512      // bounded short-TTL LRU of repo branches/tags/encryption metadata
	hubMetaTTLManaged       = 15 * time.Second
	hubMetaTTLBYOBS         = 5 * time.Second
)

// isRepoMetaKey reports whether writing/deleting key mutates repo-level
// branches, tags, or encryption metadata cached in repoMetaLRU.
func isRepoMetaKey(key string) bool {
	return strings.HasPrefix(key, "refs/") || key == "config.json"
}

// isImmutableStoreKey reports whether key refers to a strictly content-addressed,
// immutable furl object safe to cache forever without invalidation.
// Mutable keys (refs/*, tags/*, events/*, config) are NEVER cached.
func isImmutableStoreKey(key string) bool {
	return strings.HasPrefix(key, "snapshots/") ||
		strings.HasPrefix(key, "manifests/") ||
		strings.HasPrefix(key, "indexes/") ||
		strings.HasPrefix(key, "dirs/") ||
		strings.HasPrefix(key, "locs/") ||
		strings.HasPrefix(key, "ancestors/")
}

// --- Bounded Byte LRU for Immutable Store Objects ---

type byteCacheItem struct {
	key  string
	data []byte
	etag string
	cost int64
}

type byteLRU struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int64
	curBytes int64
	ll       *list.List
	entries  map[string]*list.Element
}

func newByteLRU(maxBytes int64, maxItems int) *byteLRU {
	if maxItems <= 0 {
		maxItems = hubObjCacheMaxItems
	}
	return &byteLRU{
		maxItems: maxItems,
		maxBytes: maxBytes,
		ll:       list.New(),
		entries:  make(map[string]*list.Element),
	}
}

func (c *byteLRU) Get(key string) ([]byte, string, bool) {
	if c == nil {
		return nil, "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.ll.MoveToFront(el)
		it := el.Value.(*byteCacheItem)
		return it.data, it.etag, true
	}
	return nil, "", false
}

func (c *byteLRU) Delete(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		it := el.Value.(*byteCacheItem)
		delete(c.entries, key)
		c.ll.Remove(el)
		c.curBytes -= it.cost
	}
}

func (c *byteLRU) Put(key string, data []byte, etag string) {
	if c == nil || c.maxBytes <= 0 || int64(len(data)) > hubObjCacheMaxItemBytes {
		return
	}
	cost := int64(len(key)) + int64(len(data)) + int64(len(etag)) + hubObjCacheEntryBase
	if cost > c.maxBytes {
		return
	}
	cp := make([]byte, len(data))
	copy(cp, data)

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		it := el.Value.(*byteCacheItem)
		c.curBytes -= it.cost
		it.data = cp
		it.etag = etag
		it.cost = cost
		c.curBytes += cost
		c.ll.MoveToFront(el)
	} else {
		el := c.ll.PushFront(&byteCacheItem{key: key, data: cp, etag: etag, cost: cost})
		c.entries[key] = el
		c.curBytes += cost
	}
	for (c.curBytes > c.maxBytes || c.ll.Len() > c.maxItems) && c.ll.Len() > 0 {
		back := c.ll.Back()
		if back == nil {
			break
		}
		it := back.Value.(*byteCacheItem)
		delete(c.entries, it.key)
		c.ll.Remove(back)
		c.curBytes -= it.cost
	}
}

// cachedImmutableStore wraps a repo Store with a bounded in-memory LRU for
// content-addressed immutable objects (snapshots/*, manifests/*, indexes/*).
// Implements Unwrap() so store.AsPresigner continues to work transparently.
type cachedImmutableStore struct {
	base      store.Store
	namespace string
	cache     *byteLRU
	metaCache *repoMetaLRU
}

func (s *cachedImmutableStore) Unwrap() store.Store { return s.base }

func (s *cachedImmutableStore) cacheKey(key string) string {
	return s.namespace + "/" + key
}

func (s *cachedImmutableStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if s.cache != nil && isImmutableStoreKey(key) {
		ck := s.cacheKey(key)
		if data, etag, ok := s.cache.Get(ck); ok {
			return io.NopCloser(bytes.NewReader(data)), etag, nil
		}
		rc, etag, err := s.base.Get(ctx, key)
		if err != nil {
			return nil, "", err
		}
		// Read up to hubObjCacheMaxItemBytes+1 so oversized objects still stream cleanly.
		limited, rerr := io.ReadAll(io.LimitReader(rc, hubObjCacheMaxItemBytes+1))
		if rerr != nil {
			_ = rc.Close()
			return nil, "", rerr
		}
		if int64(len(limited)) > hubObjCacheMaxItemBytes {
			return &chainedReadCloser{r: io.MultiReader(bytes.NewReader(limited), rc), c: rc}, etag, nil
		}
		_ = rc.Close()
		s.cache.Put(ck, limited, etag)
		return io.NopCloser(bytes.NewReader(limited)), etag, nil
	}
	return s.base.Get(ctx, key)
}

type chainedReadCloser struct {
	r io.Reader
	c io.Closer
}

func (c *chainedReadCloser) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *chainedReadCloser) Close() error               { return c.c.Close() }

func (s *cachedImmutableStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	return s.base.GetRange(ctx, key, off, length)
}

func (s *cachedImmutableStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	etag, err := s.base.PutIfAbsent(ctx, key, r)
	if err == nil && s.metaCache != nil && isRepoMetaKey(key) {
		s.metaCache.Delete(s.namespace)
	}
	return etag, err
}

func (s *cachedImmutableStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	etag, err := s.base.CompareAndSwap(ctx, key, expectedETag, r)
	if err == nil && s.metaCache != nil && isRepoMetaKey(key) {
		s.metaCache.Delete(s.namespace)
	}
	return etag, err
}

func (s *cachedImmutableStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	return s.base.List(ctx, prefix)
}

func (s *cachedImmutableStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	return s.base.ListAfter(ctx, prefix, startAfter)
}

func (s *cachedImmutableStore) Delete(ctx context.Context, key string) error {
	err := s.base.Delete(ctx, key)
	if err == nil {
		if s.cache != nil && isImmutableStoreKey(key) {
			s.cache.Delete(s.cacheKey(key))
		}
		if s.metaCache != nil && isRepoMetaKey(key) {
			s.metaCache.Delete(s.namespace)
		}
	}
	return err
}

// --- Short-TTL Write-Through-Invalidated Repo Metadata LRU ---

// cachedRepoMeta holds a repository's branch tips, tags, and encryption flag
// so switching between Code & Data, Commits, PRs, and Settings avoids repeating
// 6-8 sequential object-storage round-trips.
type cachedRepoMeta struct {
	Encrypted bool
	Branches  map[string]manifest.Ref
	Tags      map[string]manifest.Ref
	expiresAt time.Time
}

type repoMetaCacheItem struct {
	repoID string
	meta   cachedRepoMeta
}

type repoMetaLRU struct {
	mu       sync.Mutex
	maxItems int
	ll       *list.List
	entries  map[string]*list.Element
}

func newRepoMetaLRU(maxItems int) *repoMetaLRU {
	if maxItems <= 0 {
		maxItems = hubMetaCacheMaxItems
	}
	return &repoMetaLRU{
		maxItems: maxItems,
		ll:       list.New(),
		entries:  make(map[string]*list.Element),
	}
}

func cloneRepoMeta(src cachedRepoMeta) cachedRepoMeta {
	cp := cachedRepoMeta{
		Encrypted: src.Encrypted,
		expiresAt: src.expiresAt,
	}
	if src.Branches != nil {
		cp.Branches = make(map[string]manifest.Ref, len(src.Branches))
		maps.Copy(cp.Branches, src.Branches)
	}
	if src.Tags != nil {
		cp.Tags = make(map[string]manifest.Ref, len(src.Tags))
		maps.Copy(cp.Tags, src.Tags)
	}
	return cp
}

func (c *repoMetaLRU) Get(repoID string) (cachedRepoMeta, bool) {
	if c == nil {
		return cachedRepoMeta{}, false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[repoID]
	if !ok {
		return cachedRepoMeta{}, false
	}
	it := el.Value.(*repoMetaCacheItem)
	if now.After(it.meta.expiresAt) {
		delete(c.entries, repoID)
		c.ll.Remove(el)
		return cachedRepoMeta{}, false
	}
	c.ll.MoveToFront(el)
	return cloneRepoMeta(it.meta), true
}

func (c *repoMetaLRU) Put(repoID string, meta cachedRepoMeta, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	stored := cloneRepoMeta(meta)
	stored.expiresAt = time.Now().Add(ttl)

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[repoID]; ok {
		it := el.Value.(*repoMetaCacheItem)
		it.meta = stored
		c.ll.MoveToFront(el)
	} else {
		el := c.ll.PushFront(&repoMetaCacheItem{repoID: repoID, meta: stored})
		c.entries[repoID] = el
	}
	for c.ll.Len() > c.maxItems {
		back := c.ll.Back()
		if back == nil {
			break
		}
		it := back.Value.(*repoMetaCacheItem)
		delete(c.entries, it.repoID)
		c.ll.Remove(back)
	}
}

func (c *repoMetaLRU) Delete(repoID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[repoID]; ok {
		delete(c.entries, repoID)
		c.ll.Remove(el)
	}
}

// --- Bounded LRU for Rendered Immutable CompareResults ---

type compareCacheItem struct {
	key   string
	bytes int64
	res   *CompareResult
}

type compareLRU struct {
	mu       sync.Mutex
	maxItems int
	maxBytes int64
	curBytes int64
	ll       *list.List
	entries  map[string]*list.Element
}

func newCompareLRU(maxItems int, maxBytes int64) *compareLRU {
	return &compareLRU{
		maxItems: maxItems,
		maxBytes: maxBytes,
		ll:       list.New(),
		entries:  make(map[string]*list.Element),
	}
}

func estimateCompareBytes(r *CompareResult) int64 {
	if r == nil {
		return 0
	}
	var total int64 = 1024 + int64(len(r.Changes))*160
	for _, f := range r.Files {
		total += 256 + int64(len(f.Path)+len(f.Summary))
		for _, sec := range f.Sections {
			total += 128 + int64(len(sec.Body)+len(sec.OldImgURL)+len(sec.NewImgURL)+len(sec.DiffImgData)+len(sec.OldAudioURL)+len(sec.NewAudioURL))
			for _, h := range sec.TextHunks {
				for _, l := range h.Lines {
					total += 64 + int64(len(l.Text))
				}
			}
			for _, row := range sec.Rows {
				for _, cell := range row {
					total += 16 + int64(len(cell))
				}
			}
			for _, it := range sec.Items {
				total += 48 + int64(len(it.Key)+len(it.OldValue)+len(it.Value))
			}
		}
		for _, h := range f.RawTextHunks {
			for _, l := range h.Lines {
				total += 64 + int64(len(l.Text))
			}
		}
	}
	return total
}

// cloneCompareForRequest creates an isolated copy of CompareResult whose
// mutable per-request fields (Files[i].InlineComments, Files[i].CommentedRanges,
// RawLineCommentCount, BaseRef/HeadRef, and Commits[i].Statuses/Tags) can be
// mutated safely without
// racing against other concurrent HTTP requests sharing the cached diff data.
func cloneCompareForRequest(src *CompareResult, baseRef, headRef string) *CompareResult {
	if src == nil {
		return nil
	}
	cp := *src
	cp.BaseRef = baseRef
	cp.HeadRef = headRef
	if len(src.Files) > 0 {
		cp.Files = make([]WebDiffFile, len(src.Files))
		for i, f := range src.Files {
			f.InlineComments = nil
			f.CommentedRanges = nil
			f.RawLineCommentCount = 0
			cp.Files[i] = f
		}
	}
	if len(src.Commits) > 0 {
		cp.Commits = make([]BrowseCommit, len(src.Commits))
		for i, c := range src.Commits {
			c.Statuses = nil
			c.Tags = nil
			cp.Commits[i] = c
		}
	}
	return &cp
}

func (c *compareLRU) Get(key, baseRef, headRef string) (*CompareResult, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.ll.MoveToFront(el)
		it := el.Value.(*compareCacheItem)
		return cloneCompareForRequest(it.res, baseRef, headRef), true
	}
	return nil, false
}

func (c *compareLRU) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*list.Element)
	c.ll.Init()
	c.curBytes = 0
}

func (c *compareLRU) Put(key string, res *CompareResult) {
	if c == nil || res == nil || res.Encrypted || res.MergeStatus == "missing-branch" || res.degraded {
		return
	}
	est := estimateCompareBytes(res)
	if est > c.maxBytes/2 {
		// Do not let a single huge diff evict the entire cache.
		return
	}
	stored := cloneCompareForRequest(res, res.BaseRef, res.HeadRef)

	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		it := el.Value.(*compareCacheItem)
		c.curBytes -= it.bytes
		it.res = stored
		it.bytes = est
		c.curBytes += est
		c.ll.MoveToFront(el)
	} else {
		el := c.ll.PushFront(&compareCacheItem{key: key, bytes: est, res: stored})
		c.entries[key] = el
		c.curBytes += est
	}
	for (c.ll.Len() > c.maxItems || c.curBytes > c.maxBytes) && c.ll.Len() > 0 {
		back := c.ll.Back()
		if back == nil {
			break
		}
		it := back.Value.(*compareCacheItem)
		delete(c.entries, it.key)
		c.ll.Remove(back)
		c.curBytes -= it.bytes
	}
}

// hydrateCompareMutableState attaches fresh Postgres commit statuses (in one
// batched query) and live repo tags onto a cached CompareResult so mutable
// metadata is never stale.
func hydrateCompareMutableState(ctx context.Context, tagsBySnap map[string][]string, hubDB *db.Store, repoID string, res *CompareResult) {
	if res == nil || len(res.Commits) == 0 {
		return
	}
	var statusMap map[string][]db.CommitStatus
	if hubDB != nil {
		hashes := make([]string, len(res.Commits))
		for i, c := range res.Commits {
			hashes[i] = c.Hash
		}
		statusMap, _ = hubDB.ListCommitStatusesForSnapshots(ctx, repoID, hashes)
	}
	for i := range res.Commits {
		res.Commits[i].Tags = tagsBySnap[res.Commits[i].Hash]
		if statusMap != nil {
			res.Commits[i].Statuses = statusMap[res.Commits[i].Hash]
		}
	}
}
