package history

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

type rangeLatencyStore struct {
	store.Store
	delay  time.Duration
	ranges atomic.Int64
	gets   atomic.Int64
	mu     sync.Mutex
	keys   []string
}

func (s *rangeLatencyStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.gets.Add(1)
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return s.Store.Get(ctx, key)
}

func (s *rangeLatencyStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	s.ranges.Add(1)
	s.mu.Lock()
	s.keys = append(s.keys, fmt.Sprintf("%s@%d+%d", key, off, length))
	s.mu.Unlock()
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Store.GetRange(ctx, key, off, length)
}

func (s *rangeLatencyStore) reset() {
	s.ranges.Store(0)
	s.gets.Store(0)
	s.mu.Lock()
	s.keys = nil
	s.mu.Unlock()
}

func coalesceEntries(n int) []manifest.Entry {
	out := make([]manifest.Entry, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, manifest.Entry{
			Path:     fmt.Sprintf("src/pkg%03d/file%05d.go", i%97, i),
			Kind:     "file",
			Mode:     0o644,
			Size:     int64(100 + i),
			FileHash: fmt.Sprintf("%064x", i+1),
		})
	}
	return out
}

func TestManifestTreeWalkCoalescesRangesAndCaches(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	slow := &rangeLatencyStore{Store: raw, delay: 2 * time.Millisecond}
	hs := Wrap(slow)

	entries := coalesceEntries(20000)
	built, err := manifest.Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Internal) == 0 || len(built.Leaves) <= manifest.MaxRootChildren {
		t.Fatalf("setup: expected a 3-level tree, leaves=%d internal=%d", len(built.Leaves), len(built.Internal))
	}
	rootHash, err := manifest.PersistAllSealed(ctx, hs, built, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	fresh := Wrap(slow)
	fresh.SetCoalesce(256<<10, 8<<20)
	root, err := manifest.LoadSealed(ctx, fresh, rootHash, nil)
	if err != nil {
		t.Fatalf("load root: %v", err)
	}
	slow.reset()
	start := time.Now()
	got, err := manifest.EntriesSealed(ctx, fresh, root, nil)
	if err != nil {
		t.Fatalf("EntriesSealed: %v", err)
	}
	elapsed := time.Since(start)
	if len(got) != len(entries) {
		t.Fatalf("entries = %d, want %d", len(got), len(entries))
	}
	ranges := slow.ranges.Load()
	// 3-level walk should coalesce the internal pages and leaves into a
	// handful of pack ranges, far below the leaf count.
	if ranges == 0 || ranges > 4 {
		t.Fatalf("manifest tree walk issued %d range reads for %d leaves (want <=4): %v", ranges, len(built.Leaves), slow.keys)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("coalesced walk took %v with 2ms injected latency", elapsed)
	}

	// The decoded members are cached: a second walk does no pack I/O.
	slow.reset()
	if _, err := manifest.EntriesSealed(ctx, fresh, root, nil); err != nil {
		t.Fatal(err)
	}
	if slow.ranges.Load() != 0 {
		t.Fatalf("cached second walk issued %d range reads", slow.ranges.Load())
	}

	// Prefix walk loads only overlapping leaves and coalesces them too.
	slow.reset()
	pref, err := manifest.WalkPrefixSealed(ctx, fresh, root, "src/pkg001/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pref) == 0 {
		t.Fatal("prefix walk returned no entries")
	}
	if slow.ranges.Load() > 2 {
		t.Fatalf("prefix walk issued %d range reads, want <=2", slow.ranges.Load())
	}
}

func TestPrefetchObjectsCoalescesDeltaBasesAndWarmsCache(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	shared := compactTestPayload(41, 8192, 0)
	var keys []string
	for i := 0; i < 6; i++ {
		p := append([]byte(nil), shared...)
		p[len(p)/2] = byte(i + 1)
		keys = append(keys, putCommitPlain(t, ctx, hs, p, nil))
	}
	if _, err := hs.Compact(ctx, CompactOptions{
		Delta: true, HotPacks: 0, TargetBytes: 1 << 20, MaxInputBytes: 1 << 20, MinPackBytes: 1 << 20, DeleteOld: true,
	}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	slow := &rangeLatencyStore{Store: raw, delay: time.Millisecond}
	fresh := Wrap(slow)
	// Warm index only.
	if err := fresh.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	slow.reset()
	target := keys[len(keys)-1] // deep in the delta chain
	if err := fresh.PrefetchObjects(ctx, []string{target}); err != nil {
		t.Fatalf("PrefetchObjects: %v", err)
	}
	// The sharded index loads only the target's bucket page, and the delta
	// chain (base + member) was coalesced into one pack range read.
	packRanges, indexRanges := countRangesByPrefix(slow.keys)
	if packRanges != 1 {
		t.Fatalf("prefetch of delta member issued %d pack range reads, want 1 (keys=%v)", packRanges, slow.keys)
	}
	if indexRanges != 1 {
		t.Fatalf("prefetch of delta member issued %d index range reads, want 1 bucket page (keys=%v)", indexRanges, slow.keys)
	}
	slow.reset()
	plain, ok, err := fresh.GetPlain(ctx, target, nil)
	if err != nil || !ok {
		t.Fatalf("GetPlain after prefetch: ok=%v err=%v", ok, err)
	}
	if len(plain) != 8192 {
		t.Fatalf("unexpected plaintext length %d", len(plain))
	}
	if slow.ranges.Load() != 0 {
		t.Fatalf("GetPlain after prefetch issued %d extra range reads (%v)", slow.ranges.Load(), slow.keys)
	}
}

func countRangesByPrefix(keys []string) (packRanges, indexRanges int) {
	for _, k := range keys {
		switch {
		case strings.HasPrefix(k, PacksPrefix):
			packRanges++
		case strings.HasPrefix(k, IndexesPrefix):
			indexRanges++
		}
	}
	return packRanges, indexRanges
}

func TestCacheBoundsForMembersRangesAndDisk(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	// Tiny memory caches and a tiny disk cache must stay bounded.
	hs.SetCacheLimits(4096, 4096)
	cacheDir := t.TempDir()
	hs.SetCacheDir(cacheDir, 8192)
	var keys []string
	for i := 0; i < 40; i++ {
		p := compactTestPayload(int64(i+100), 2048, byte(i+1))
		hash := hashHex(p)
		key := LogicalKey(KindCommit, hash)
		if _, err := hs.PutPlainObject(ctx, store.PlainObject{Key: key, Plain: p, Codec: store.CodecRaw}); err != nil {
			t.Fatal(err)
		}
		if err := hs.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	fresh := Wrap(raw)
	fresh.SetCacheLimits(4096, 4096)
	fresh.SetCacheDir(cacheDir, 8192)
	fresh.SetCoalesce(0, 1<<20)
	for _, key := range keys {
		if _, ok, err := fresh.GetPlain(ctx, key, nil); err != nil || !ok {
			t.Fatalf("GetPlain(%s): ok=%v err=%v", key, ok, err)
		}
	}
	if _, bytes := fresh.memberCache.stats(); bytes > 4096 {
		t.Fatalf("member cache bytes = %d, want <= 4096", bytes)
	}
	if _, bytes := fresh.rangeCache.stats(); bytes > 4096 {
		t.Fatalf("range cache bytes = %d, want <= 4096", bytes)
	}
	// Disk cache directory must stay within its budget.
	var diskTotal int64
	err = filepath.Walk(cacheDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() {
			return nil
		}
		diskTotal += info.Size()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if diskTotal > 8192 {
		t.Fatalf("disk cache bytes = %d, want <= 8192", diskTotal)
	}
}
