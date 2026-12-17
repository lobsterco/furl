package hub

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/chunk"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

type countingStore struct {
	base     store.Store
	getCalls atomic.Int64
	mu       sync.Mutex
	getsByK  map[string]int
}

func newCountingStore(base store.Store) *countingStore {
	return &countingStore{base: base, getsByK: map[string]int{}}
}

func (c *countingStore) Unwrap() store.Store { return c.base }

func (c *countingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	c.getCalls.Add(1)
	c.mu.Lock()
	c.getsByK[key]++
	c.mu.Unlock()
	return c.base.Get(ctx, key)
}

func (c *countingStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	return c.base.GetRange(ctx, key, off, length)
}

func (c *countingStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	return c.base.PutIfAbsent(ctx, key, r)
}

func (c *countingStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	return c.base.CompareAndSwap(ctx, key, expectedETag, r)
}

func (c *countingStore) Delete(ctx context.Context, key string) error {
	return c.base.Delete(ctx, key)
}

func (c *countingStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	return c.base.List(ctx, prefix)
}

func (c *countingStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	return c.base.ListAfter(ctx, prefix, startAfter)
}

type fakePresignStore struct {
	store.Store
}

func (f *fakePresignStore) PresignGet(_ context.Context, key string, _ time.Duration) (store.PresignedRequest, error) {
	return store.PresignedRequest{Method: "GET", URL: "https://example.test/" + key}, nil
}

func (f *fakePresignStore) PresignPutIfAbsent(_ context.Context, key string, _ time.Duration) (store.PresignedRequest, error) {
	return store.PresignedRequest{Method: "PUT", URL: "https://example.test/" + key}, nil
}

func TestCachedImmutableStoreCachesOnlyImmutableKeysEvictsAndDeletes(t *testing.T) {
	ctx := context.Background()
	fs, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := newCountingStore(fs)
	// Cap at 2 items / 2 KiB so eviction & per-entry overhead are exercised deterministically.
	lru := newByteLRU(2048, 2)
	wrapped := &cachedImmutableStore{base: cs, namespace: "repo-1", cache: lru}

	if _, err := wrapped.PutIfAbsent(ctx, "snapshots/aaa.json", bytes.NewReader([]byte("0123456789abcdef"))); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.PutIfAbsent(ctx, "manifests/bbb", bytes.NewReader([]byte("fedcba9876543210"))); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.PutIfAbsent(ctx, "indexes/ccc.idx", bytes.NewReader([]byte("zzzzzzzzzzzzzzzz"))); err != nil {
		t.Fatal(err)
	}
	refETag, err := wrapped.PutIfAbsent(ctx, "refs/heads/main", bytes.NewReader([]byte("ref-v1")))
	if err != nil {
		t.Fatal(err)
	}

	readAll := func(k string) string {
		t.Helper()
		rc, _, err := wrapped.Get(ctx, k)
		if err != nil {
			t.Fatalf("Get(%s): %v", k, err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		return string(b)
	}

	// First read populates cache; second read must NOT hit underlying store.
	if got := readAll("snapshots/aaa.json"); got != "0123456789abcdef" {
		t.Fatalf("got %q", got)
	}
	if got := readAll("snapshots/aaa.json"); got != "0123456789abcdef" {
		t.Fatalf("got %q", got)
	}
	if cs.getsByK["snapshots/aaa.json"] != 1 {
		t.Fatalf("immutable snapshot Get count = %d, want 1", cs.getsByK["snapshots/aaa.json"])
	}

	// Delete must evict from cache so subsequent Get returns store.ErrNotFound.
	if err := wrapped.Delete(ctx, "snapshots/aaa.json"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := wrapped.Get(ctx, "snapshots/aaa.json"); err != store.ErrNotFound {
		t.Fatalf("Get after Delete = %v, want store.ErrNotFound", err)
	}
	// Re-create for LRU eviction test.
	if _, err := wrapped.PutIfAbsent(ctx, "snapshots/aaa.json", bytes.NewReader([]byte("0123456789abcdef"))); err != nil {
		t.Fatal(err)
	}
	_ = readAll("snapshots/aaa.json")
	prevGets := cs.getsByK["snapshots/aaa.json"]

	// Mutable refs must NEVER be cached (updated ref must be visible immediately).
	if got := readAll("refs/heads/main"); got != "ref-v1" {
		t.Fatalf("got %q", got)
	}
	if _, err := wrapped.CompareAndSwap(ctx, "refs/heads/main", refETag, bytes.NewReader([]byte("ref-v2"))); err != nil {
		t.Fatal(err)
	}
	if got := readAll("refs/heads/main"); got != "ref-v2" {
		t.Fatalf("stale ref read: got %q, want ref-v2", got)
	}
	if cs.getsByK["refs/heads/main"] != 2 {
		t.Fatalf("mutable ref Get count = %d, want 2", cs.getsByK["refs/heads/main"])
	}

	// Loading two more items evicts snapshots/aaa.json under maxItems=2.
	_ = readAll("manifests/bbb")
	_ = readAll("indexes/ccc.idx")
	if lru.ll.Len() > 2 || lru.curBytes > 2048 {
		t.Fatalf("LRU exceeded cap: len=%d curBytes=%d", lru.ll.Len(), lru.curBytes)
	}
	_ = readAll("snapshots/aaa.json")
	if cs.getsByK["snapshots/aaa.json"] != prevGets+1 {
		t.Fatalf("expected evicted snapshot to re-fetch from base store, gets=%d want=%d", cs.getsByK["snapshots/aaa.json"], prevGets+1)
	}

	// Zero-byte immutable entries still count toward maxItems and per-entry overhead.
	tinyLRU := newByteLRU(1024, 3)
	for i := 0; i < 10; i++ {
		tinyLRU.Put(fmt.Sprintf("repo/snapshots/%d.json", i), nil, "e")
	}
	if tinyLRU.ll.Len() > 3 || tinyLRU.curBytes > 1024 {
		t.Fatalf("zero-byte objects bypassed byteLRU cap: len=%d curBytes=%d", tinyLRU.ll.Len(), tinyLRU.curBytes)
	}

	// Oversized (> hubObjCacheMaxItemBytes) immutable objects stream cleanly without truncation or caching.
	big := bytes.Repeat([]byte("A"), hubObjCacheMaxItemBytes+1024)
	if _, err := wrapped.PutIfAbsent(ctx, "manifests/huge", bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	gotBig := readAll("manifests/huge")
	if len(gotBig) != len(big) {
		t.Fatalf("oversized stream len = %d, want %d", len(gotBig), len(big))
	}
	if _, _, cached := lru.Get("repo-1/manifests/huge"); cached {
		t.Fatalf("oversized object should not be cached in byteLRU")
	}

	// Unwrap() preserves store.AsPresigner.
	psWrapped := &cachedImmutableStore{base: &fakePresignStore{Store: fs}, namespace: "repo-2", cache: lru}
	if _, ok := store.AsPresigner(psWrapped); !ok {
		t.Fatalf("store.AsPresigner failed to unwrap cachedImmutableStore")
	}
}

func TestPrefetchDiffChunksRejectsMalformedAndOverflowBounds(t *testing.T) {
	ctx := context.Background()
	fs, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// None of these malformed index locations should panic or trigger oversized reads.
	badLocs := map[string]chunk.Location{
		"neg-off":   {PackHash: "p1", Offset: -10, StoredLen: 64, RawLen: 64},
		"huge-len":  {PackHash: "p1", Offset: 0, StoredLen: 512 << 20, RawLen: 64},
		"overflow":  {PackHash: "p1", Offset: 100, StoredLen: math.MaxInt64, RawLen: 64},
		"zero-raw":  {PackHash: "p1", Offset: 0, StoredLen: 64, RawLen: 0},
		"zero-stor": {PackHash: "p1", Offset: 0, StoredLen: 0, RawLen: 64},
	}
	got := prefetchDiffChunks(ctx, fs, badLocs)
	if len(got) != 0 {
		t.Fatalf("expected malformed locations to be skipped cleanly, got %d chunks", len(got))
	}
}

func TestCompareLRUClonesIsolatedPerRequestStateAndSkipsDegraded(t *testing.T) {
	cache := newCompareLRU(8, 1<<20)
	orig := &CompareResult{
		BaseRef:      "main",
		HeadRef:      "exp",
		BaseSnapshot: "aaaa",
		HeadSnapshot: "bbbb",
		MergeStatus:  "clean-3way",
		Commits:      []BrowseCommit{{Hash: "bbbb", Message: "feat"}},
		Files: []WebDiffFile{
			{Path: "src/train.py", Slug: diffFileSlug("src/train.py"), Adapter: "text", RawTextHunks: []WebDiffHunk{{}}},
		},
	}
	cache.Put("repo:a:b", orig)

	// Concurrently read from compareLRU and mutate InlineComments/Statuses — must be 100% -race clean!
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hit, ok := cache.Get("repo:a:b", "main", "exp")
			if !ok || len(hit.Files) != 1 {
				t.Errorf("cache miss or corrupt hit: ok=%v", ok)
				return
			}
			attachInlineComments(hit.Files, []db.PRComment{{
				ID:         "c1",
				FilePath:   "src/train.py",
				AnchorKind: "line",
				Side:       "new",
				LineStart:  1,
				LineEnd:    1,
			}})
			hit.Commits[0].Statuses = []db.CommitStatus{{Context: "ci", State: "success"}}
			if len(hit.Files[0].InlineComments) != 1 || hit.Files[0].RawLineCommentCount != 1 {
				t.Errorf("expected isolated inline comments, got %+v", hit.Files[0])
			}
		}()
	}
	wg.Wait()

	// Fresh read after concurrent mutations must still have clean zeroed per-request fields.
	clean, ok := cache.Get("repo:a:b", "main", "exp")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if clean.Files[0].InlineComments != nil || clean.Files[0].CommentedRanges != nil || clean.Files[0].RawLineCommentCount != 0 || len(clean.Commits[0].Statuses) != 0 {
		t.Fatalf("cached entry mutated across requests: %+v", clean)
	}

	// Degraded results must never be accepted by compareCache.Put even if called directly.
	degraded := &CompareResult{BaseSnapshot: "c", HeadSnapshot: "d", MergeStatus: "conflict", degraded: true}
	cache.Put("repo:c:d", degraded)
	if _, ok := cache.Get("repo:c:d", "main", "exp"); ok {
		t.Fatal("degraded CompareResult must never be cached")
	}
}

func TestRepoMetaLRUTTLWriteThroughInvalidationAndBatchedStatuses(t *testing.T) {
	ctx := context.Background()
	fs, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	metaLRU := newRepoMetaLRU(4)
	wrapped := &cachedImmutableStore{base: fs, namespace: "repo-meta", metaCache: metaLRU}

	metaLRU.Put("repo-meta", cachedRepoMeta{Encrypted: false}, 10*time.Second)
	if _, ok := metaLRU.Get("repo-meta"); !ok {
		t.Fatal("expected metaLRU hit")
	}
	// Writing any refs/* key through cachedImmutableStore must invalidate metaCache immediately.
	etag, err := wrapped.PutIfAbsent(ctx, "refs/heads/main", bytes.NewReader([]byte(`{"snapshot":"abc"}`)))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := metaLRU.Get("repo-meta"); ok {
		t.Fatal("PutIfAbsent on refs/heads/main did not invalidate metaCache")
	}

	metaLRU.Put("repo-meta", cachedRepoMeta{Encrypted: false}, 10*time.Second)
	if _, err := wrapped.CompareAndSwap(ctx, "refs/heads/main", etag, bytes.NewReader([]byte(`{"snapshot":"def"}`))); err != nil {
		t.Fatal(err)
	}
	if _, ok := metaLRU.Get("repo-meta"); ok {
		t.Fatal("CompareAndSwap on refs/heads/main did not invalidate metaCache")
	}

	metaLRU.Put("repo-meta", cachedRepoMeta{Encrypted: false}, 10*time.Second)
	if err := wrapped.Delete(ctx, "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if _, ok := metaLRU.Get("repo-meta"); ok {
		t.Fatal("Delete on refs/heads/main did not invalidate metaCache")
	}

	// TTL expiry drops stale entries automatically.
	metaLRU.Put("repo-ttl", cachedRepoMeta{Encrypted: true}, 5*time.Millisecond)
	time.Sleep(15 * time.Millisecond)
	if _, ok := metaLRU.Get("repo-ttl"); ok {
		t.Fatal("expired metaLRU entry was still returned")
	}

	// Verify batched Postgres ListCommitStatusesForSnapshots returns grouped statuses in 1 query.
	pg := db.OpenTestDB(t)
	u, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle:       "batcher",
		Email:        "batcher@example.com",
		PasswordHash: "pw",
		DisplayName:  "Batcher",
	})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{OwnerID: u.ID, Name: "batch-repo", Visibility: "public", StorageMode: "managed", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertCommitStatus(ctx, db.CommitStatus{RepoID: rp.ID, SnapshotHash: "snap1", Context: "ci/a", State: "success"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertCommitStatus(ctx, db.CommitStatus{RepoID: rp.ID, SnapshotHash: "snap1", Context: "ci/b", State: "pending"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertCommitStatus(ctx, db.CommitStatus{RepoID: rp.ID, SnapshotHash: "snap2", Context: "ci/a", State: "failure"}); err != nil {
		t.Fatal(err)
	}
	got, err := pg.ListCommitStatusesForSnapshots(ctx, rp.ID, []string{"snap1", "snap2", "snap3"})
	if err != nil {
		t.Fatalf("ListCommitStatusesForSnapshots: %v", err)
	}
	if len(got["snap1"]) != 2 || len(got["snap2"]) != 1 || len(got["snap3"]) != 0 {
		t.Fatalf("unexpected batched statuses: %+v", got)
	}
}

type failingMetaStore struct {
	store.Store
	failConfig bool
	failTags   bool
}

func (f *failingMetaStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if f.failConfig && key == "config.json" {
		return nil, "", fmt.Errorf("transient 503 reading config.json")
	}
	return f.Store.Get(ctx, key)
}

func (f *failingMetaStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	if f.failTags && strings.HasPrefix(prefix, "refs/tags/") {
		return nil, fmt.Errorf("transient 503 listing tags")
	}
	return f.Store.List(ctx, prefix)
}

func TestGetRepoMetaDoesNotCacheTransientConfigOrTagErrors(t *testing.T) {
	ctx := context.Background()
	fs, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{metaCache: newRepoMetaLRU(16)}
	rp := &db.Repo{ID: "repo-err", StorageMode: "managed"}

	// Transient config.json read error must NOT poison metaCache with Encrypted=false.
	cfgFail := &failingMetaStore{Store: fs, failConfig: true}
	if _, err := srv.getRepoMeta(ctx, cfgFail, rp); err != nil {
		t.Fatalf("getRepoMeta(failConfig): %v", err)
	}
	if _, cached := srv.metaCache.Get(rp.ID); cached {
		t.Fatal("transient config.json error poisoned metaCache")
	}

	// Transient ListTags error must NOT poison metaCache with empty Tags.
	tagFail := &failingMetaStore{Store: fs, failTags: true}
	if _, err := srv.getRepoMeta(ctx, tagFail, rp); err != nil {
		t.Fatalf("getRepoMeta(failTags): %v", err)
	}
	if _, cached := srv.metaCache.Get(rp.ID); cached {
		t.Fatal("transient ListTags error poisoned metaCache")
	}

	// Clean call (with missing config.json == store.ErrNotFound) DOES cache cleanly.
	if _, err := srv.getRepoMeta(ctx, fs, rp); err != nil {
		t.Fatalf("getRepoMeta(clean): %v", err)
	}
	if _, cached := srv.metaCache.Get(rp.ID); !cached {
		t.Fatal("expected clean getRepoMeta to populate metaCache")
	}
}
