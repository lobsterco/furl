package repo

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func readStoredIndexMap(t *testing.T, ctx context.Context, st store.Store, cipher *furlcrypto.Cipher, infos []store.ObjectInfo) map[string]chunk.IndexEntry {
	t.Helper()
	out := make(map[string]chunk.IndexEntry)
	for _, info := range infos {
		rc, _, err := st.Get(ctx, info.Key)
		if err != nil {
			t.Fatalf("Get(%s): %v", info.Key, err)
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			t.Fatalf("read %s: %v", info.Key, rerr)
		}
		idx, err := chunk.ParseIndexWithCipher(data, cipher)
		if err != nil {
			t.Fatalf("ParseIndexWithCipher(%s): %v", info.Key, err)
		}
		for _, p := range idx.Packs {
			for _, c := range p.Chunks {
				out[c.Hash] = chunk.IndexEntry{
					ChunkHash:   c.Hash,
					PackHash:    p.PackHash,
					Offset:      c.Offset,
					StoredLen:   c.StoredLen,
					RawLen:      c.RawLen,
					Compression: c.Compression,
				}
			}
		}
	}
	return out
}

func splitIndexInfos(infos []store.ObjectInfo) (compacted, uncompacted []store.ObjectInfo) {
	for _, info := range infos {
		if strings.HasPrefix(info.Key, "chunks/indexes/c-") {
			compacted = append(compacted, info)
		} else if strings.HasPrefix(info.Key, "chunks/indexes/") && strings.HasSuffix(info.Key, ".idx") {
			uncompacted = append(uncompacted, info)
		}
	}
	return compacted, uncompacted
}

func TestPushBestEffortCompactsRemoteIndexes(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	for i := 0; i < compactIndexThreshold; i++ {
		writeFile(t, dir, "data.txt", []byte(fmt.Sprintf("revision-%d\n", i)))
		mustCommit(t, r, fmt.Sprintf("rev %d", i))
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push rev %d: %v", i, err)
		}
	}

	remoteStore, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := remoteStore.List(ctx, "chunks/indexes/")
	if err != nil {
		t.Fatal(err)
	}
	compacted, uncompacted := splitIndexInfos(infos)
	if len(uncompacted) < compactIndexThreshold {
		t.Fatalf("uncompacted indexes = %d, want >= %d", len(uncompacted), compactIndexThreshold)
	}
	if len(compacted) != 1 {
		t.Fatalf("compacted indexes = %v, want exactly 1", compacted)
	}
	if !strings.HasPrefix(compacted[0].Key, "chunks/indexes/c-") || !strings.HasSuffix(compacted[0].Key, ".idx") {
		t.Fatalf("compacted key = %q", compacted[0].Key)
	}
	wantEntries := readStoredIndexMap(t, ctx, remoteStore, r.Cipher, uncompacted)
	gotEntries := readStoredIndexMap(t, ctx, remoteStore, r.Cipher, compacted)
	if !reflect.DeepEqual(gotEntries, wantEntries) {
		t.Fatalf("compacted entries mismatch: got %d entries, want %d", len(gotEntries), len(wantEntries))
	}

	// One newer uncompacted index (< threshold) must not trigger another
	// compacted object, and push must stay green.
	time.Sleep(10 * time.Millisecond)
	writeFile(t, dir, "data.txt", []byte("revision-next\n"))
	mustCommit(t, r, "rev next")
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push rev next: %v", err)
	}
	infos2, err := remoteStore.List(ctx, "chunks/indexes/")
	if err != nil {
		t.Fatal(err)
	}
	compacted2, _ := splitIndexInfos(infos2)
	if len(compacted2) != 1 {
		t.Fatalf("compacted indexes after 1 new revision = %v, want still 1", compacted2)
	}
}

type failCompactedIndexPutStore struct {
	store.Store
}

func (s *failCompactedIndexPutStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if strings.HasPrefix(key, "chunks/indexes/c-") {
		return "", fmt.Errorf("injected compaction failure")
	}
	return s.Store.PutIfAbsent(ctx, key, r)
}

func TestPushCompactionFailureIsBestEffortAndNeverFailsPush(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	failing := &failCompactedIndexPutStore{Store: r.Remote}
	r.Remote = failing
	r.Content.remote = failing

	for i := 0; i < compactIndexThreshold; i++ {
		writeFile(t, dir, "data.txt", []byte(fmt.Sprintf("failing-revision-%d\n", i)))
		mustCommit(t, r, fmt.Sprintf("rev %d", i))
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push rev %d should ignore compaction failure, got: %v", i, err)
		}
	}
	remoteStore, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := remoteStore.List(ctx, "chunks/indexes/")
	if err != nil {
		t.Fatal(err)
	}
	compacted, uncompacted := splitIndexInfos(infos)
	if len(compacted) != 0 {
		t.Fatalf("compacted indexes = %v, want 0 when compaction write failed", compacted)
	}
	if len(uncompacted) < compactIndexThreshold {
		t.Fatalf("uncompacted indexes = %d, want >= %d", len(uncompacted), compactIndexThreshold)
	}
}

type latencyCountingStore struct {
	store.Store
	rtt     time.Duration
	getCnt  atomic.Int64
	putCnt  atomic.Int64
	lastPut atomic.Value // string
}

func (s *latencyCountingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if s.rtt > 0 {
		select {
		case <-time.After(s.rtt):
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	s.getCnt.Add(1)
	return s.Store.Get(ctx, key)
}

func (s *latencyCountingStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if s.rtt > 0 {
		select {
		case <-time.After(s.rtt):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	s.putCnt.Add(1)
	s.lastPut.Store(key)
	return s.Store.PutIfAbsent(ctx, key, r)
}

// seedSyntheticIndexHistory writes oldCount old uncompacted indexes (at t0-2h),
// one latest compacted index covering them (at t0-15m), and freshCount new
// uncompacted indexes (at t0-1m), returning synthetic ObjectInfos with exact
// timestamps plus the full expected chunk map.
func seedSyntheticIndexHistory(tb testing.TB, ctx context.Context, st store.Store, oldCount, freshCount, chunksPerIdx int) ([]store.ObjectInfo, map[string]chunk.IndexEntry) {
	tb.Helper()
	t0 := time.Now().UTC()
	var infos []store.ObjectInfo
	expected := make(map[string]chunk.IndexEntry, (oldCount+freshCount)*chunksPerIdx)

	writeOne := func(packNum int, ts time.Time) []chunk.IndexEntry {
		packHash := fmt.Sprintf("%064x", packNum+1)
		entries := make([]chunk.PackEntry, chunksPerIdx)
		idxEntries := make([]chunk.IndexEntry, chunksPerIdx)
		for j := 0; j < chunksPerIdx; j++ {
			ch := fmt.Sprintf("%032x%032x", packNum+1, j+1)
			pe := chunk.PackEntry{
				Hash:        ch,
				Offset:      int64(j * 4096),
				StoredLen:   2048,
				RawLen:      4096,
				Compression: chunk.CompressionZstd,
			}
			entries[j] = pe
			ie := chunk.IndexEntry{
				ChunkHash:   ch,
				PackHash:    packHash,
				Offset:      pe.Offset,
				StoredLen:   pe.StoredLen,
				RawLen:      pe.RawLen,
				Compression: pe.Compression,
			}
			idxEntries[j] = ie
			expected[ch] = ie
		}
		key, err := chunk.WriteIndex(ctx, st, []chunk.PackInfo{{PackHash: packHash, Entries: entries}})
		if err != nil {
			tb.Fatalf("WriteIndex(%d): %v", packNum, err)
		}
		infos = append(infos, store.ObjectInfo{Key: key, Size: 512, LastModified: ts})
		return idxEntries
	}

	oldEntries := make([]chunk.IndexEntry, 0, oldCount*chunksPerIdx)
	for i := 0; i < oldCount; i++ {
		oldEntries = append(oldEntries, writeOne(i, t0.Add(-2*time.Hour+time.Duration(i)*time.Second))...)
	}

	// Write an older superseded compacted index (t0-1h) + the newest compacted index (t0-15m).
	if len(oldEntries) > chunksPerIdx {
		oldCKey, err := chunk.WriteCompactedIndexWithCipher(ctx, st, oldEntries[:chunksPerIdx], nil)
		if err != nil {
			tb.Fatalf("WriteCompactedIndex old: %v", err)
		}
		infos = append(infos, store.ObjectInfo{Key: oldCKey, Size: 1024, LastModified: t0.Add(-1 * time.Hour)})
	}
	newestCKey, err := chunk.WriteCompactedIndexWithCipher(ctx, st, oldEntries, nil)
	if err != nil {
		tb.Fatalf("WriteCompactedIndex newest: %v", err)
	}
	infos = append(infos, store.ObjectInfo{Key: newestCKey, Size: 8192, LastModified: t0.Add(-15 * time.Minute)})

	for i := 0; i < freshCount; i++ {
		writeOne(oldCount+i, t0.Add(-1*time.Minute+time.Duration(i)*time.Second))
	}
	return infos, expected
}

func TestPushCompactionIsIncrementalAndParallelUnderLatency(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// 120 historical uncompacted indexes + 2 compacted indexes + 8 fresh uncompacted = 130 total.
	infos, expected := seedSyntheticIndexHistory(t, ctx, base, 120, compactIndexThreshold, 10)

	// Simulate a 25ms-RTT remote store and an empty local store (worst case: fresh CI runner).
	emptyLocal, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := &latencyCountingStore{Store: base, rtt: 25 * time.Millisecond}
	r := &Repo{Local: emptyLocal}

	start := time.Now()
	r.maybeCompactRemoteIndexes(ctx, remote, infos)
	elapsed := time.Since(start)

	gets := remote.getCnt.Load()
	puts := remote.putCnt.Load()
	// Incremental compaction must read ONLY 1 newest compacted + compactIndexThreshold (8) = 9 objects,
	// never all 130 historical indexes!
	wantMaxGets := int64(1 + compactIndexThreshold)
	if gets != wantMaxGets {
		t.Fatalf("remote GETs = %d, want %d (must not re-read 120 historical indexes)", gets, wantMaxGets)
	}
	if puts != 1 {
		t.Fatalf("remote PUTs = %d, want 1", puts)
	}
	// With 8-way parallelism at 25ms RTT: 9 GETs = 2 parallel waves (~50ms) + 1 PUT (~25ms) = ~75-95ms,
	// far faster than 130 serial GETs (3.25s). Use a generous 750ms ceiling to stay flake-free on busy CI.
	if elapsed > 750*time.Millisecond {
		t.Fatalf("incremental parallel compaction took %v, expected < 750ms (serial O(N) would be >= 3.25s)", elapsed)
	}
	t.Logf("120 historical + %d new indexes compacted in %v with %d remote GETs, %d PUT (25ms simulated RTT)",
		compactIndexThreshold, elapsed.Round(time.Millisecond), gets, puts)

	newKey, _ := remote.lastPut.Load().(string)
	if !strings.HasPrefix(newKey, "chunks/indexes/c-") {
		t.Fatalf("compacted key = %q, want indexes/c-*.idx", newKey)
	}
	gotEntries := readStoredIndexMap(t, ctx, base, nil, []store.ObjectInfo{{Key: newKey}})
	if !reflect.DeepEqual(gotEntries, expected) {
		t.Fatalf("compacted entries count = %d, want %d", len(gotEntries), len(expected))
	}

	// Local-first fast path: when r.Local already holds the 8 fresh uncompacted
	// indexes (the common developer push case), only the 1 newest compacted index
	// needs to be fetched from the remote. The first compaction reclaimed the old
	// compacted indexes, so the fresh listing carries only the new compacted key.
	for _, info := range infos[len(infos)-compactIndexThreshold:] {
		rc, _, gerr := base.Get(ctx, info.Key)
		if gerr != nil {
			t.Fatal(gerr)
		}
		_, perr := emptyLocal.PutIfAbsent(ctx, info.Key, rc)
		_ = rc.Close()
		if perr != nil {
			t.Fatal(perr)
		}
	}
	var infos2 []store.ObjectInfo
	for _, info := range infos {
		if strings.HasPrefix(strings.TrimPrefix(info.Key, "chunks/indexes/"), "c-") {
			continue
		}
		infos2 = append(infos2, info)
	}
	infos2 = append(infos2, store.ObjectInfo{Key: newKey, Size: 8192, LastModified: time.Now().Add(-2 * time.Minute)})
	remote2 := &latencyCountingStore{Store: base, rtt: 0}
	r.maybeCompactRemoteIndexes(ctx, remote2, infos2)
	if got := remote2.getCnt.Load(); got != 1 {
		t.Fatalf("local-first remote GETs = %d, want 1 (only newest compacted index)", got)
	}
}

func TestPushCompactionIncludesBackdatedOfflineLocalIndexes(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	// First wave: reach threshold and create initial compacted index on remote.
	for i := 0; i < compactIndexThreshold; i++ {
		writeFile(t, dir, "data.txt", []byte(fmt.Sprintf("wave1-%d\n", i)))
		mustCommit(t, r, fmt.Sprintf("wave1 %d", i))
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push wave1 %d: %v", i, err)
		}
	}

	// Second wave: create compactIndexThreshold offline commits and backdate their
	// local .idx mtimes to 2 hours in the past (before remote's newest c-*.idx!).
	for i := 0; i < compactIndexThreshold; i++ {
		writeFile(t, dir, "data.txt", []byte(fmt.Sprintf("wave2-offline-%d\n", i)))
		mustCommit(t, r, fmt.Sprintf("wave2 %d", i))
	}
	localIdxDir := filepath.Join(dir, ".furl", "local-store", "chunks", "indexes")
	entries, err := os.ReadDir(localIdxDir)
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	for _, de := range entries {
		_ = os.Chtimes(filepath.Join(localIdxDir, de.Name()), oldTime, oldTime)
	}

	// Pushing the offline commits must stamp uploaded .idx infos with upload time,
	// trigger incremental compaction, and include ALL offline chunks in the new c-*.idx.
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push wave2 offline: %v", err)
	}
	remoteStore, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := remoteStore.List(ctx, "chunks/indexes/")
	if err != nil {
		t.Fatal(err)
	}
	compacted, uncompacted := splitIndexInfos(infos)
	if len(compacted) != 1 {
		t.Fatalf("compacted indexes = %d, want 1 (new compaction reclaims the old compacted index)", len(compacted))
	}
	newest := compacted[0]
	wantAll := readStoredIndexMap(t, ctx, remoteStore, r.Cipher, uncompacted)
	gotNewest := readStoredIndexMap(t, ctx, remoteStore, r.Cipher, []store.ObjectInfo{newest})
	if !reflect.DeepEqual(gotNewest, wantAll) {
		t.Fatalf("newest compacted index has %d chunks, want all %d chunks (including backdated offline commits)", len(gotNewest), len(wantAll))
	}
}

func BenchmarkCompactIndexMerge10kChunks(b *testing.B) {
	entries := make([]chunk.IndexEntry, 10_000)
	for i := range entries {
		entries[i] = chunk.IndexEntry{
			ChunkHash:   fmt.Sprintf("%064x", 10_000-i), // reverse order to exercise sort
			PackHash:    fmt.Sprintf("%064x", i/64+1),
			Offset:      int64((i % 64) * 4096),
			StoredLen:   2048,
			RawLen:      4096,
			Compression: chunk.CompressionZstd,
		}
	}
	ctx := context.Background()
	st, err := store.NewLocalFS(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := chunk.WriteCompactedIndexWithCipher(ctx, st, entries, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIncrementalCompaction200HistoryIndexes(b *testing.B) {
	ctx := context.Background()
	base, err := store.NewLocalFS(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	infos, _ := seedSyntheticIndexHistory(b, ctx, base, 200, compactIndexThreshold, 25) // 5,200 total chunks
	emptyLocal, err := store.NewLocalFS(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	r := &Repo{Local: emptyLocal}

	b.ReportAllocs()
	b.ResetTimer()
	var totalGets int64
	for i := 0; i < b.N; i++ {
		remote := &latencyCountingStore{Store: base}
		r.maybeCompactRemoteIndexes(ctx, remote, infos)
		totalGets += remote.getCnt.Load()
	}
	b.ReportMetric(float64(totalGets)/float64(b.N), "remote_gets/op")
}

type syntheticIndexListStore struct {
	store.Store
	infos   []store.ObjectInfo
	mu      sync.Mutex
	getKeys []string
}

func (s *syntheticIndexListStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	if prefix == "chunks/indexes/" {
		return s.infos, nil
	}
	return s.Store.List(ctx, prefix)
}

func (s *syntheticIndexListStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.mu.Lock()
	s.getKeys = append(s.getKeys, key)
	s.mu.Unlock()
	return s.Store.Get(ctx, key)
}

type vanishOnceIndexStore struct {
	store.Store
	key    string
	failed bool
	gets   int
}

func (s *vanishOnceIndexStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if key == s.key {
		s.gets++
		if !s.failed {
			s.failed = true
			return nil, "", store.ErrNotFound
		}
	}
	return s.Store.Get(ctx, key)
}

func TestSyncIndexesRetriesWhenListedIndexVanishes(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key, err := chunk.WriteCompactedIndexWithCipher(ctx, base, []chunk.IndexEntry{{
		ChunkHash:   strings.Repeat("a", 64),
		PackHash:    strings.Repeat("b", 64),
		StoredLen:   10,
		RawLen:      20,
		Compression: chunk.CompressionZstd,
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	db, err := workspace.OpenState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wrapped := &vanishOnceIndexStore{Store: base, key: key}
	r := &Repo{DB: db}
	if err := r.syncIndexesFrom(ctx, wrapped, "origin"); err != nil {
		t.Fatalf("syncIndexesFrom after vanished listing: %v", err)
	}
	if wrapped.gets < 2 {
		t.Fatalf("index GETs = %d, want retry after vanished index", wrapped.gets)
	}
	if _, _, ok, err := db.ChunkLocationWithSource(strings.Repeat("a", 64)); err != nil || !ok {
		t.Fatalf("chunk location missing after retry: ok=%v err=%v", ok, err)
	}
}

func TestSyncIndexesSkipsSupersededCompactedIndexes(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	infos, expected := seedSyntheticIndexHistory(t, ctx, base, 10, 2, 5)
	synthetic := &syntheticIndexListStore{Store: base, infos: infos}
	repoRoot := t.TempDir()
	db, err := workspace.OpenState(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := &Repo{DB: db}
	if err := r.syncIndexesFrom(ctx, synthetic, "origin"); err != nil {
		t.Fatal(err)
	}
	// Only newest compacted + uncompacted inside the overlap window are read:
	// never old compacted commits or uncompacted indexes folded into them.
	if len(synthetic.getKeys) != 3 {
		t.Fatalf("index GETs = %d (%v), want 3 (newest compacted + 2 fresh uncompacted)", len(synthetic.getKeys), synthetic.getKeys)
	}
	var compactedInfos []store.ObjectInfo
	for _, info := range infos {
		if strings.HasPrefix(info.Key, "chunks/indexes/c-") {
			compactedInfos = append(compactedInfos, info)
		}
	}
	if len(compactedInfos) != 2 {
		t.Fatalf("compacted infos = %d, want 2", len(compactedInfos))
	}
	oldCompactedKey := compactedInfos[0].Key
	if compactedInfos[1].LastModified.Before(compactedInfos[0].LastModified) {
		oldCompactedKey = compactedInfos[1].Key
	}
	for _, key := range synthetic.getKeys {
		if key == oldCompactedKey {
			t.Fatalf("syncIndexesFrom fetched superseded compacted index %q", key)
		}
	}
	hashes := make([]string, 0, len(expected))
	for h := range expected {
		hashes = append(hashes, h)
	}
	got, err := db.ChunkLocationsWithSource(hashes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(expected) {
		t.Fatalf("ingested chunk locations = %d, want %d", len(got), len(expected))
	}
}
