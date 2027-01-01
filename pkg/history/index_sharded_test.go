package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

// indexIOStore records Get/GetRange calls per key so tests can assert that
// cold lookups read only metadata prefixes and the requested bucket pages.
type indexIOStore struct {
	store.Store
	mu       sync.Mutex
	gets     map[string]int
	ranges   map[string][]string
	rangeOff []int64
}

func newIndexIOStore(base store.Store) *indexIOStore {
	return &indexIOStore{Store: base, gets: map[string]int{}, ranges: map[string][]string{}}
}

func (s *indexIOStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.mu.Lock()
	s.gets[key]++
	s.mu.Unlock()
	return s.Store.Get(ctx, key)
}

func (s *indexIOStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	s.ranges[key] = append(s.ranges[key], fmt.Sprintf("%d+%d", off, length))
	if strings.HasPrefix(key, IndexesPrefix) {
		s.rangeOff = append(s.rangeOff, off)
	}
	s.mu.Unlock()
	return s.Store.GetRange(ctx, key, off, length)
}

func (s *indexIOStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets = map[string]int{}
	s.ranges = map[string][]string{}
	s.rangeOff = nil
}

func (s *indexIOStore) indexRangeCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key, calls := range s.ranges {
		if strings.HasPrefix(key, IndexesPrefix) {
			n += len(calls)
		}
	}
	return n
}

func (s *indexIOStore) indexGetCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key, c := range s.gets {
		if strings.HasPrefix(key, IndexesPrefix) {
			n += c
		}
	}
	return n
}

func (s *indexIOStore) pageRangeCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, off := range s.rangeOff {
		if off > 0 {
			n++
		}
	}
	return n
}

// buildShardedIndexStore creates a store with one pack holding n commit
// members (one cumulative v4 index) and returns the raw store, its index key,
// the member keys, and the base indexIOStore.
func buildShardedIndexStore(tb testing.TB, n int) (store.Store, *indexIOStore, string, []string) {
	tb.Helper()
	ctx := context.Background()
	raw, err := store.NewLocalFS(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	members := make([]packMember, 0, n)
	keys := make([]string, 0, n)
	for i := 0; i < n; i++ {
		payload := []byte(fmt.Sprintf("sharded index test member %04d", i))
		hash := hashHex(payload)
		key := LogicalKey(KindCommit, hash)
		members = append(members, packMember{key: key, kind: KindCommit, hash: hash, plain: payload})
		keys = append(keys, key)
	}
	rawPack, info, err := encodePack(members, nil)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, PacksPrefix+info.PackHash+".pack", bytes.NewReader(rawPack)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		tb.Fatal(err)
	}
	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: info.Entries}}}
	idxKey, _, err := writeIndexObject(ctx, raw, doc, "c-", nil)
	if err != nil {
		tb.Fatal(err)
	}
	ioStore := newIndexIOStore(raw)
	return raw, ioStore, idxKey, keys
}

func TestShardedIndexLazyPageReadsAndRequestLocalCache(t *testing.T) {
	ctx := context.Background()
	_, ioStore, _, keys := buildShardedIndexStore(t, 80)
	hs := Wrap(ioStore)

	// Cold Get loads only the metadata prefix (one range read) and the target's
	// bucket page; it must never download the whole index object.
	ioStore.reset()
	rc, _, err := hs.Get(ctx, keys[0])
	if err != nil {
		t.Fatalf("cold Get: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Contains(body, []byte("member 0000")) {
		t.Fatalf("unexpected body %q", body)
	}
	if got := ioStore.indexGetCalls(); got != 0 {
		t.Fatalf("cold Get made %d whole-index GETs, want 0 (lazy bucket page)", got)
	}
	if got := ioStore.indexRangeCalls(); got != 2 {
		t.Fatalf("cold Get made %d index range reads, want 2 (prefix + one bucket page): %v", got, ioStore.ranges)
	}
	if got := ioStore.pageRangeCalls(); got != 1 {
		t.Fatalf("cold Get made %d bucket page range reads, want 1", got)
	}

	// A second key in the same bucket reuses the request-local page cache.
	var sameBucket string
	for _, k := range keys[1:] {
		_, hash, _ := ParseLogicalKey(k)
		_, h0, _ := ParseLogicalKey(keys[0])
		if logicalBucket(hash) == logicalBucket(h0) {
			sameBucket = k
			break
		}
	}
	if sameBucket == "" {
		t.Skip("no second key in the same bucket")
	}
	ioStore.reset()
	if _, ok, err := hs.GetPlain(ctx, sameBucket, nil); err != nil || !ok {
		t.Fatalf("same-bucket GetPlain: ok=%v err=%v", ok, err)
	}
	if got := ioStore.indexRangeCalls(); got != 0 {
		t.Fatalf("same-bucket read made %d index range reads, want 0 (page cached)", got)
	}

	// A key in a different bucket loads exactly one more bucket page.
	var otherBucket string
	for _, k := range keys[1:] {
		_, hash, _ := ParseLogicalKey(k)
		_, h0, _ := ParseLogicalKey(keys[0])
		if logicalBucket(hash) != logicalBucket(h0) {
			otherBucket = k
			break
		}
	}
	if otherBucket != "" {
		ioStore.reset()
		if _, ok, err := hs.GetPlain(ctx, otherBucket, nil); err != nil || !ok {
			t.Fatalf("other-bucket GetPlain: ok=%v err=%v", ok, err)
		}
		if got := ioStore.pageRangeCalls(); got != 1 {
			t.Fatalf("other-bucket read made %d page range reads, want 1", got)
		}
	}
}

func TestShardedIndexPrefetchOnlyLoadsRequestedBuckets(t *testing.T) {
	ctx := context.Background()
	_, ioStore, _, keys := buildShardedIndexStore(t, 80)
	hs := Wrap(ioStore)
	ioStore.reset()
	if err := hs.PrefetchObjects(ctx, []string{keys[0]}); err != nil {
		t.Fatalf("PrefetchObjects: %v", err)
	}
	if got := ioStore.indexGetCalls(); got != 0 {
		t.Fatalf("prefetch made %d whole-index GETs, want 0", got)
	}
	if got := ioStore.indexRangeCalls(); got != 2 {
		t.Fatalf("prefetch made %d index range reads, want 2 (prefix + one page)", got)
	}
	// The prefetched member is served without further index I/O.
	ioStore.reset()
	if _, ok, err := hs.GetPlain(ctx, keys[0], nil); err != nil || !ok {
		t.Fatalf("GetPlain after prefetch: ok=%v err=%v", ok, err)
	}
	if got := ioStore.indexRangeCalls(); got != 0 {
		t.Fatalf("read after prefetch made %d index range reads, want 0", got)
	}
}

func TestShardedIndexWideLookupFallsBackToWholeIndex(t *testing.T) {
	ctx := context.Background()
	_, ioStore, _, keys := buildShardedIndexStore(t, 400)
	hs := Wrap(ioStore)
	// Pick keys across more than indexLazyMaxBatchPages distinct buckets.
	seen := map[uint16]struct{}{}
	var batch []string
	for _, k := range keys {
		_, hash, _ := ParseLogicalKey(k)
		b := logicalBucket(hash)
		if _, ok := seen[b]; ok {
			continue
		}
		seen[b] = struct{}{}
		batch = append(batch, k)
		if len(batch) > indexLazyMaxBatchPages {
			break
		}
	}
	if len(batch) <= indexLazyMaxBatchPages {
		t.Skipf("fixture covers only %d buckets", len(batch))
	}
	ioStore.reset()
	if err := hs.PrefetchObjects(ctx, batch); err != nil {
		t.Fatalf("wide PrefetchObjects: %v", err)
	}
	if got := ioStore.indexGetCalls(); got != 1 {
		t.Fatalf("wide prefetch made %d whole-index GETs, want 1 (adaptive fallback): %v", got, ioStore.ranges)
	}
	if got := ioStore.pageRangeCalls(); got != 0 {
		t.Fatalf("wide prefetch made %d bucket page range reads, want 0 (whole-index fallback)", got)
	}
	for _, k := range batch {
		if _, ok, err := hs.GetPlain(ctx, k, nil); err != nil || !ok {
			t.Fatalf("GetPlain(%s) after wide prefetch: ok=%v err=%v", k, ok, err)
		}
	}
}

func TestShardedIndexSealedWholeUsesWholeObjectReads(t *testing.T) {
	ctx := context.Background()
	master, err := furlcrypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := furlcrypto.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plainStore := Wrap(raw)
	plainStore.SetCipher(cipher)
	payload := []byte("sealed sharded index member")
	sum := cipher.ChunkID(payload)
	hash := fmt.Sprintf("%x", sum[:])
	key := LogicalKey(KindCommit, hash)
	if _, err := plainStore.PutPlainObject(ctx, store.PlainObject{Key: key, Plain: payload, Codec: store.CodecRaw, AAD: aadFor(KindCommit, hash)}); err != nil {
		t.Fatalf("PutPlainObject: %v", err)
	}
	if err := plainStore.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := plainStore.MaybeCompact(ctx); err != nil {
		t.Fatalf("MaybeCompact: %v", err)
	}
	ioStore := newIndexIOStore(raw)
	fresh := Wrap(ioStore)
	fresh.SetCipher(cipher)
	got, ok, err := fresh.GetPlain(ctx, key, cipher)
	if err != nil || !ok {
		t.Fatalf("sealed GetPlain: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("sealed payload = %q, want %q", got, payload)
	}
	// Sealed-whole indexes are read whole; no ranged page reads are attempted.
	if got := ioStore.pageRangeCalls(); got != 0 {
		t.Fatalf("encrypted repository made %d index range reads, want 0 (sealed-whole)", got)
	}
	if got := ioStore.indexGetCalls(); got == 0 {
		t.Fatal("encrypted repository did not read the sealed index object")
	}
}

func TestShardedIndexStalePageTriggersRefreshAndRetry(t *testing.T) {
	ctx := context.Background()
	raw, _, idxKey, keys := buildShardedIndexStore(t, 20)
	hs := Wrap(raw)
	// Load descriptors only (prefix metadata), not bucket pages, so the target's
	// bucket page is still unread.
	if err := hs.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	// Simulate another writer compacting: publish a replacement cumulative index
	// covering the same pack, then delete the old index object.
	infos, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(infos) != 1 {
		t.Fatalf("packs = %v err=%v", infos, err)
	}
	hash := strings.TrimSuffix(strings.TrimPrefix(infos[0].Key, PacksPrefix), ".pack")
	entries, err := ReadPackFooter(ctx, raw, hash, infos[0].Size, nil)
	if err != nil {
		t.Fatalf("ReadPackFooter: %v", err)
	}
	newDoc := IndexDoc{Version: IndexVersion, Supersedes: []string{idxKey}, Packs: []IndexPack{{PackHash: hash, PackSize: infos[0].Size, Entries: entries}}}
	if _, _, err := writeIndexObject(ctx, raw, newDoc, "c-", nil); err != nil {
		t.Fatalf("write replacement index: %v", err)
	}
	if err := raw.Delete(ctx, idxKey); err != nil {
		t.Fatalf("delete stale index: %v", err)
	}
	// Reading a key whose bucket page was never loaded must refresh and retry
	// against the replacement index instead of returning ErrNotFound.
	got, ok, err := hs.GetPlain(ctx, keys[0], nil)
	if err != nil || !ok {
		t.Fatalf("GetPlain after stale index deletion: ok=%v err=%v", ok, err)
	}
	if len(got) == 0 {
		t.Fatal("empty payload after stale-page retry")
	}
}

func TestShardedIndexStaleEntryOverriddenByNewCumulative(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	member := []byte("same logical member across compactions")
	hash := hashHex(member)
	key := LogicalKey(KindCommit, hash)
	extra := []byte("extra member to change pack hash")
	extraHash := hashHex(extra)
	extraKey := LogicalKey(KindCommit, extraHash)

	// Pack A holds only the target member; pack B holds target + extra so it has
	// a different pack hash and location for the same key.
	packA, infoA, err := encodePack([]packMember{{key: key, kind: KindCommit, hash: hash, plain: member}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, PacksPrefix+infoA.PackHash+".pack", bytes.NewReader(packA)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatal(err)
	}
	docA := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: infoA.PackHash, PackSize: infoA.PackSize, Entries: infoA.Entries}}}
	idxA, _, err := writeIndexObject(ctx, raw, docA, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	if _, ok, err := hs.GetPlain(ctx, key, nil); err != nil || !ok {
		t.Fatalf("initial GetPlain: ok=%v err=%v", ok, err)
	}

	packB, infoB, err := encodePack([]packMember{
		{key: key, kind: KindCommit, hash: hash, plain: member},
		{key: extraKey, kind: KindCommit, hash: extraHash, plain: extra},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, PacksPrefix+infoB.PackHash+".pack", bytes.NewReader(packB)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatal(err)
	}
	docB := IndexDoc{Version: IndexVersion, Supersedes: []string{idxA}, Packs: []IndexPack{{PackHash: infoB.PackHash, PackSize: infoB.PackSize, Entries: infoB.Entries}}}
	if _, _, err := writeIndexObject(ctx, raw, docB, "c-", nil); err != nil {
		t.Fatal(err)
	}
	// Delete the superseded index and old pack, simulating remote compaction.
	if err := raw.Delete(ctx, idxA); err != nil {
		t.Fatal(err)
	}
	if err := raw.Delete(ctx, PacksPrefix+infoA.PackHash+".pack"); err != nil {
		t.Fatal(err)
	}
	// The cached location points at the deleted pack; refresh must materialize
	// the new cumulative index eagerly so the retry reads the new location.
	got, ok, err := hs.GetPlain(ctx, key, nil)
	if err != nil || !ok {
		t.Fatalf("GetPlain after compaction: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, member) {
		t.Fatalf("payload = %q, want %q", got, member)
	}
}

func TestShardedIndexRebuildFromPackFooters(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Build two packs + valid fragments, then plant a corrupt legacy index
	// object (rebuild must never read it) and capture expected keys.
	hs := Wrap(raw)
	var keys []string
	payloads := map[string][]byte{}
	for i := 0; i < 3; i++ {
		p := compactTestPayload(int64(700+i), 2048, byte(i))
		k := putCommitPlain(t, ctx, hs, p, nil)
		keys = append(keys, k)
		payloads[k] = p
	}
	// Force a couple of separate packs too.
	for i := 0; i < 2; i++ {
		p := compactTestPayload(int64(800+i), 2048, byte(10+i))
		k := putCommitPlain(t, ctx, hs, p, nil)
		keys = append(keys, k)
		payloads[k] = p
	}
	legacyKey := IndexesPrefix + "legacy-corrupt.idx"
	if _, err := raw.PutIfAbsent(ctx, legacyKey, bytes.NewReader([]byte("not a valid index"))); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatal(err)
	}
	before, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(before) == 0 {
		t.Fatalf("index listing before rebuild = %v err=%v", before, err)
	}

	// Dry run writes/deletes nothing.
	dryStore := Wrap(raw)
	dryRep, err := dryStore.RebuildIndex(ctx, RebuildIndexOptions{DryRun: true, DeleteOld: true})
	if err != nil {
		t.Fatalf("RebuildIndex dry run: %v", err)
	}
	if !dryRep.DryRun || dryRep.Packs == 0 || dryRep.Entries < len(keys) {
		t.Fatalf("dry run report = %+v", dryRep)
	}
	afterDry, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(afterDry) != len(before) {
		t.Fatalf("dry run changed indexes: %d -> %d err=%v", len(before), len(afterDry), err)
	}

	// Real rebuild publishes one cumulative v4 index and deletes every old index.
	rep, err := dryStore.RebuildIndex(ctx, RebuildIndexOptions{DeleteOld: true})
	if err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if rep.IndexKey == "" || rep.DeletedIndexes != len(before) {
		t.Fatalf("rebuild report = %+v (before=%d)", rep, len(before))
	}
	after, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(after) != 1 || after[0].Key != rep.IndexKey {
		t.Fatalf("indexes after rebuild = %v err=%v, want only %s", after, err, rep.IndexKey)
	}
	// Every member is readable from a fresh store using the rebuilt index.
	fresh := Wrap(raw)
	for k, want := range payloads {
		got, ok, gerr := fresh.GetPlain(ctx, k, nil)
		if gerr != nil || !ok {
			t.Fatalf("fresh GetPlain(%s): ok=%v err=%v", k, ok, gerr)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("fresh GetPlain(%s) payload mismatch", k)
		}
	}
	// Idempotent: a second rebuild supersedes and replaces the first index,
	// converging to one index object with every member still readable.
	rep2, err := Wrap(raw).RebuildIndex(ctx, RebuildIndexOptions{DeleteOld: true})
	if err != nil {
		t.Fatalf("second RebuildIndex: %v", err)
	}
	after2, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(after2) != 1 || after2[0].Key != rep2.IndexKey {
		t.Fatalf("indexes after second rebuild = %v err=%v, want only %s", after2, err, rep2.IndexKey)
	}
	if rep2.DeletedIndexes != 1 {
		t.Fatalf("second rebuild deleted %d indexes, want 1", rep2.DeletedIndexes)
	}
	fresh2 := Wrap(raw)
	for k, want := range payloads {
		got, ok, gerr := fresh2.GetPlain(ctx, k, nil)
		if gerr != nil || !ok || !bytes.Equal(got, want) {
			t.Fatalf("fresh2 GetPlain(%s): ok=%v err=%v", k, ok, gerr)
		}
	}
}

func TestShardedIndexPageDecoderRejectsCorrupt(t *testing.T) {
	hashFor := func(prefix byte, n int) string {
		return fmt.Sprintf("%02x%s", prefix, strings.Repeat(fmt.Sprintf("%x", n%16), 62))
	}
	entries := []Entry{
		{Key: LogicalKey(KindCommit, hashFor(0x12, 1)), Kind: KindCommit, Hash: hashFor(0x12, 1), Offset: PackHeaderLen, StoredLen: 10, RawLen: 10},
		{Key: LogicalKey(KindManifest, hashFor(0x12, 2)), Kind: KindManifest, Hash: hashFor(0x12, 2), Offset: PackHeaderLen + 10, StoredLen: 10, RawLen: 10},
	}
	pagePlain, err := encodeIndexPage([]IndexPack{{PackHash: strings.Repeat("a", 64), PackSize: 1000, Entries: entries}}, 0x12)
	if err != nil {
		t.Fatalf("encodeIndexPage: %v", err)
	}
	frame, err := zstdCompress(pagePlain)
	if err != nil {
		t.Fatal(err)
	}
	meta := indexPageMeta{bucket: 0x12, storedLen: len(frame), rawLen: len(pagePlain)}
	if packs, err := decodeIndexPage(frame, meta); err != nil || len(packs) != 1 || len(packs[0].Entries) != 2 {
		t.Fatalf("valid page decode = %v err=%v", packs, err)
	}
	rawFrame := func(plain []byte) []byte {
		f, cerr := zstdCompress(plain)
		if cerr != nil {
			t.Fatal(cerr)
		}
		return f
	}
	mutatePlain := func(fn func(b []byte) []byte) []byte {
		b := append([]byte(nil), pagePlain...)
		return rawFrame(fn(b))
	}
	// Entry record start: page header (24) + pack hash tag+digest (33) +
	// pack_size (8) + entry_count (4).
	entryStart := indexPageHeaderSize + 1 + 32 + 8 + 4
	cases := []struct {
		name string
		data []byte
		meta indexPageMeta
	}{
		{"empty", nil, meta},
		{"garbage zstd", []byte("not zstd"), meta},
		{"raw len mismatch", frame, indexPageMeta{bucket: 0x12, storedLen: len(frame), rawLen: len(pagePlain) + 1}},
		{"short page", rawFrame(pagePlain[:indexPageHeaderSize-1]), indexPageMeta{bucket: 0x12, rawLen: indexPageHeaderSize - 1}},
		{"bad magic", mutatePlain(func(b []byte) []byte { b[0] = 'X'; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"bad version", mutatePlain(func(b []byte) []byte { b[8] = 2; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"bucket mismatch", mutatePlain(func(b []byte) []byte { b[12] = 0x13; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"reserved set", mutatePlain(func(b []byte) []byte { b[14] = 1; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"reserved2 set", mutatePlain(func(b []byte) []byte { b[20] = 1; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"huge pack count", mutatePlain(func(b []byte) []byte { b[16], b[17], b[18], b[19] = 0xff, 0xff, 0xff, 0xff; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"invalid pack hash", mutatePlain(func(b []byte) []byte { b[indexPageHeaderSize] = indexHashTagString; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"bad entry kind", mutatePlain(func(b []byte) []byte { b[entryStart] = 9; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"entry reserved", mutatePlain(func(b []byte) []byte { b[entryStart+3] = 1; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"bad hash tag", mutatePlain(func(b []byte) []byte { b[entryStart+4] = 7; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"non-canonical digest tag", mutatePlain(func(b []byte) []byte { b[entryStart+4] = indexHashTagString; return b }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain)}},
		{"trailing page bytes", mutatePlain(func(b []byte) []byte { return append(b, 0) }), indexPageMeta{bucket: 0x12, rawLen: len(pagePlain) + 1}},
	}
	for _, tc := range cases {
		if _, derr := decodeIndexPage(tc.data, tc.meta); derr == nil {
			t.Fatalf("decodeIndexPage accepted %s", tc.name)
		} else if !errors.Is(derr, ErrCorruptPack) {
			t.Fatalf("decodeIndexPage %s error %v does not wrap ErrCorruptPack", tc.name, derr)
		}
	}

	// Entry-order and bucket-validation checks via hand-built pages.
	build := func(es []Entry, bucket uint16) ([]byte, int) {
		plain, perr := encodeIndexPage([]IndexPack{{PackHash: strings.Repeat("b", 64), PackSize: 1000, Entries: es}}, bucket)
		if perr != nil {
			t.Fatalf("encodeIndexPage: %v", perr)
		}
		return plain, len(plain)
	}
	dupOff := append([]Entry(nil), entries...)
	dupOff[1].Offset = dupOff[0].Offset
	plain, n := build(dupOff, 0x12)
	if _, derr := decodeIndexPage(rawFrame(plain), indexPageMeta{bucket: 0x12, rawLen: n}); derr == nil {
		t.Fatal("decodeIndexPage accepted duplicate offsets")
	}
	overlap := append([]Entry(nil), entries...)
	overlap[0].StoredLen = 500
	plain, n = build(overlap, 0x12)
	if _, derr := decodeIndexPage(rawFrame(plain), indexPageMeta{bucket: 0x12, rawLen: n}); derr == nil {
		t.Fatal("decodeIndexPage accepted overlapping entries")
	}
	wrongBucket := []Entry{{Key: LogicalKey(KindCommit, hashFor(0x34, 1)), Kind: KindCommit, Hash: hashFor(0x34, 1), Offset: PackHeaderLen, StoredLen: 10, RawLen: 10}}
	plain, n = build(wrongBucket, 0x12)
	if _, derr := decodeIndexPage(rawFrame(plain), indexPageMeta{bucket: 0x12, rawLen: n}); derr == nil {
		t.Fatal("decodeIndexPage accepted entry from another bucket")
	}
	dupKeys := []Entry{
		{Key: LogicalKey(KindCommit, hashFor(0x12, 1)), Kind: KindCommit, Hash: hashFor(0x12, 1), Offset: PackHeaderLen, StoredLen: 10, RawLen: 10},
		{Key: LogicalKey(KindCommit, hashFor(0x12, 1)), Kind: KindCommit, Hash: hashFor(0x12, 1), Offset: PackHeaderLen + 10, StoredLen: 10, RawLen: 10},
	}
	// encodeIndexPage sorts stably; duplicate keys encode fine but decode rejects.
	plain, n = build(dupKeys, 0x12)
	if _, derr := decodeIndexPage(rawFrame(plain), indexPageMeta{bucket: 0x12, rawLen: n}); derr == nil {
		t.Fatal("decodeIndexPage accepted duplicate keys in one pack")
	}
}

func TestShardedIndexMultiBucketRoundTripAndDeterminism(t *testing.T) {
	doc := indexCodecBenchDoc(66)
	wantEntries := 0
	for _, p := range doc.Packs {
		wantEntries += len(p.Entries)
	}
	wire, err := encodeIndexPayload(doc)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	prefix, err := parseIndexPrefix(wire)
	if err != nil {
		t.Fatalf("parseIndexPrefix: %v", err)
	}
	if len(prefix.pages) < 8 {
		t.Fatalf("page count = %d, want multi-bucket pages", len(prefix.pages))
	}
	for _, meta := range prefix.pages {
		packs, perr := decodeIndexPage(wire[meta.offset:meta.offset+int64(meta.storedLen)], meta)
		if perr != nil {
			t.Fatalf("page %d decode: %v", meta.bucket, perr)
		}
		for _, p := range packs {
			for _, e := range p.Entries {
				if got := logicalBucket(e.Hash); got != meta.bucket {
					t.Fatalf("page bucket %d contains entry %q in bucket %d", meta.bucket, e.Key, got)
				}
			}
		}
	}
	got, err := ParseIndex(wire, nil)
	if err != nil {
		t.Fatalf("ParseIndex: %v", err)
	}
	total := 0
	for _, p := range got.Packs {
		total += len(p.Entries)
	}
	if total != wantEntries {
		t.Fatalf("round-trip entries = %d, want %d", total, wantEntries)
	}
	// Encoding is deterministic regardless of input pack/entry order.
	rev := doc
	rev.Packs = make([]IndexPack, len(doc.Packs))
	for pi := range doc.Packs {
		ip := doc.Packs[pi]
		ip.Entries = append([]Entry(nil), ip.Entries...)
		for i, j := 0, len(ip.Entries)-1; i < j; i, j = i+1, j-1 {
			ip.Entries[i], ip.Entries[j] = ip.Entries[j], ip.Entries[i]
		}
		rev.Packs[len(doc.Packs)-1-pi] = ip
	}
	wire2, err := encodeIndexPayload(rev)
	if err != nil {
		t.Fatalf("encode reversed: %v", err)
	}
	if !bytes.Equal(wire, wire2) {
		t.Fatal("sharded index encoding is not deterministic across input order")
	}
	// Sealed whole decodes with the cipher and rejects without it.
	master, err := furlcrypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := furlcrypto.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	sealedPlain, err := encodeShardedIndex(doc, true)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := cipher.Seal(furlcrypto.DomainMeta, "history-index", sealedPlain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseIndex(sealed, nil); err == nil {
		t.Fatal("ParseIndex accepted sealed index without cipher")
	}
	if _, err := ParseIndex(sealed, cipher); err != nil {
		t.Fatalf("ParseIndex sealed: %v", err)
	}
	// Unencrypted docs leave the sealed flag clear.
	if binaryFlag := wire[12]; binaryFlag != 0 {
		t.Fatalf("unsealed flags = %d, want 0", binaryFlag)
	}
}

// rebuildListHookStore triggers a concurrent-index write once, right after the
// first List(PacksPrefix) snapshot is taken (returned) so the pack listing and
// the later index listing disagree.
type rebuildListHookStore struct {
	store.Store
	once sync.Once
	hook func()
}

func (s *rebuildListHookStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	infos, err := s.Store.List(ctx, prefix)
	if err == nil && prefix == PacksPrefix {
		s.once.Do(s.hook)
	}
	return infos, err
}

func TestShardedIndexRebuildRetriesWhenConcurrentFlushSkewedListings(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldPayload := []byte("initial rebuild race member")
	oldHash := hashHex(oldPayload)
	oldKey := LogicalKey(KindCommit, oldHash)
	pack1, info1, err := encodePack([]packMember{{key: oldKey, kind: KindCommit, hash: oldHash, plain: oldPayload}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, PacksPrefix+info1.PackHash+".pack", bytes.NewReader(pack1)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatal(err)
	}
	doc1 := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info1.PackHash, PackSize: info1.PackSize, Entries: info1.Entries}}}
	if _, _, err := writeIndexObject(ctx, raw, doc1, "", nil); err != nil {
		t.Fatal(err)
	}

	newPayload := []byte("member flushed concurrently with reindex")
	newHash := hashHex(newPayload)
	newKey := LogicalKey(KindCommit, newHash)
	hook := &rebuildListHookStore{Store: raw}
	hook.hook = func() {
		// Simulate another writer flushing a new pack + fragment index in the
		// window after the pack listing snapshot and before the index listing.
		pack2, info2, perr := encodePack([]packMember{{key: newKey, kind: KindCommit, hash: newHash, plain: newPayload}}, nil)
		if perr != nil {
			t.Fatalf("hook encodePack: %v", perr)
		}
		if _, perr := raw.PutIfAbsent(ctx, PacksPrefix+info2.PackHash+".pack", bytes.NewReader(pack2)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
			t.Fatalf("hook put pack: %v", perr)
		}
		doc2 := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info2.PackHash, PackSize: info2.PackSize, Entries: info2.Entries}}}
		if _, _, perr := writeIndexObject(ctx, raw, doc2, "", nil); perr != nil {
			t.Fatalf("hook write index: %v", perr)
		}
	}

	hs := Wrap(hook)
	rep, err := hs.RebuildIndex(ctx, RebuildIndexOptions{DeleteOld: true})
	if err != nil {
		t.Fatalf("RebuildIndex with concurrent flush: %v", err)
	}
	if rep.Packs != 2 {
		t.Fatalf("rebuilt packs = %d, want 2 (old + concurrently flushed)", rep.Packs)
	}
	fresh := Wrap(raw)
	for key, want := range map[string][]byte{oldKey: oldPayload, newKey: newPayload} {
		got, ok, gerr := fresh.GetPlain(ctx, key, nil)
		if gerr != nil || !ok {
			t.Fatalf("fresh GetPlain(%s) after concurrent rebuild: ok=%v err=%v", key, ok, gerr)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("fresh GetPlain(%s) payload mismatch", key)
		}
	}
}

// tombstoneListBarrierStore blocks TombstonesPrefix listings until an
// IndexesPrefix listing has started, proving the two independent List calls
// overlap. A serial implementation times out and fails the test.
type tombstoneListBarrierStore struct {
	store.Store
	indexStarted chan struct{}
	once         sync.Once
}

func (s *tombstoneListBarrierStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	if prefix == TombstonesPrefix {
		select {
		case <-s.indexStarted:
		case <-time.After(2 * time.Second):
			return nil, fmt.Errorf("tombstone list did not overlap index list")
		}
	}
	if prefix == IndexesPrefix {
		s.once.Do(func() { close(s.indexStarted) })
	}
	return s.Store.List(ctx, prefix)
}

func TestShardedIndexRefreshOverlapsTombstoneAndIndexLists(t *testing.T) {
	ctx := context.Background()
	raw, _, _, keys := buildShardedIndexStore(t, 8)
	barrier := &tombstoneListBarrierStore{Store: raw, indexStarted: make(chan struct{})}
	hs := Wrap(barrier)
	got, ok, err := hs.GetPlain(ctx, keys[0], nil)
	if err != nil || !ok {
		t.Fatalf("GetPlain with parallel tombstone/index lists: ok=%v err=%v", ok, err)
	}
	if len(got) == 0 {
		t.Fatal("empty payload")
	}
}

// prefixRangeBarrierStore blocks the first prefix GetRange for waitKey until
// the first prefix GetRange for triggerKey starts, proving concurrent prefix
// reads for the remaining active index candidates.
type prefixRangeBarrierStore struct {
	store.Store
	waitKey    string
	triggerKey string
	triggered  chan struct{}
	waitOnce   sync.Once
	trigOnce   sync.Once
	waitErr    error
}

func (s *prefixRangeBarrierStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	if off == 0 && key == s.waitKey {
		s.waitOnce.Do(func() {
			select {
			case <-s.triggered:
			case <-time.After(2 * time.Second):
				s.waitErr = fmt.Errorf("prefix range reads did not run concurrently")
			}
		})
		if s.waitErr != nil {
			return nil, s.waitErr
		}
	}
	if off == 0 && key == s.triggerKey {
		s.trigOnce.Do(func() { close(s.triggered) })
	}
	return s.Store.GetRange(ctx, key, off, length)
}

func TestShardedIndexPrefixReadsRunConcurrently(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	payloads := [][]byte{
		[]byte("parallel prefix member one"),
		[]byte("parallel prefix member two"),
		[]byte("parallel prefix member three"),
	}
	members := make([]packMember, len(payloads))
	keys := make([]string, len(payloads))
	hashes := make([]string, len(payloads))
	for i, p := range payloads {
		hashes[i] = hashHex(p)
		keys[i] = LogicalKey(KindCommit, hashes[i])
		members[i] = packMember{key: keys[i], kind: KindCommit, hash: hashes[i], plain: p}
	}
	rawPack, info, err := encodePack(members, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, PacksPrefix+info.PackHash+".pack", bytes.NewReader(rawPack)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatal(err)
	}
	var idxKeys []string
	for i := range members {
		doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
			PackHash: info.PackHash, PackSize: info.PackSize,
			Entries: []Entry{info.Entries[i]},
		}}}
		k, _, werr := writeIndexObject(ctx, raw, doc, "", nil)
		if werr != nil {
			t.Fatal(werr)
		}
		idxKeys = append(idxKeys, k)
		time.Sleep(15 * time.Millisecond)
	}
	// Oldest doc is idxKeys[0]; rest are fetched concurrently after the newest
	// timestamp batch (idxKeys[2]). Make the middle doc wait for the oldest.
	barrier := &prefixRangeBarrierStore{
		Store:      raw,
		waitKey:    idxKeys[1],
		triggerKey: idxKeys[0],
		triggered:  make(chan struct{}),
	}
	hs := Wrap(barrier)
	if _, ok, gerr := hs.GetPlain(ctx, keys[1], nil); gerr != nil || !ok {
		t.Fatalf("GetPlain with concurrent prefix reads: ok=%v err=%v", ok, gerr)
	}
}

func TestShardedIndexNewestCumulativeSkipsSupersededPrefixReads(t *testing.T) {
	ctx := context.Background()
	raw, ioStore, _, keys := buildShardedIndexStore(t, 8)
	// Publish a newer cumulative index superseding the original one; cold refresh
	// should read only the newest prefix (one range) plus the target bucket page.
	infos, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(infos) != 1 {
		t.Fatalf("packs = %v err=%v", infos, err)
	}
	hash := strings.TrimSuffix(strings.TrimPrefix(infos[0].Key, PacksPrefix), ".pack")
	entries, err := ReadPackFooter(ctx, raw, hash, infos[0].Size, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldIdx, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(oldIdx) != 1 {
		t.Fatalf("setup indexes = %v err=%v", oldIdx, err)
	}
	doc := IndexDoc{Version: IndexVersion, Supersedes: []string{oldIdx[0].Key}, Packs: []IndexPack{{PackHash: hash, PackSize: infos[0].Size, Entries: entries}}}
	if _, _, err := writeIndexObject(ctx, raw, doc, "c-", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	ioStore.reset()
	hs := Wrap(ioStore)
	if _, ok, gerr := hs.GetPlain(ctx, keys[0], nil); gerr != nil || !ok {
		t.Fatalf("GetPlain after cumulative supersedes: ok=%v err=%v", ok, gerr)
	}
	if got := ioStore.indexRangeCalls(); got != 2 {
		t.Fatalf("cold read made %d index range calls, want 2 (newest prefix + bucket page; superseded prefix skipped): %v", got, ioStore.ranges)
	}
	if got := ioStore.pageRangeCalls(); got != 1 {
		t.Fatalf("cold read made %d bucket page reads, want 1", got)
	}
}

func TestShardedIndexSupersededCorruptIndexIgnoredInSecondWave(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p1 := []byte("second wave member one")
	p2 := []byte("second wave member two")
	h1, h2 := hashHex(p1), hashHex(p2)
	k1, k2 := LogicalKey(KindCommit, h1), LogicalKey(KindCommit, h2)
	members := []packMember{
		{key: k1, kind: KindCommit, hash: h1, plain: p1},
		{key: k2, kind: KindCommit, hash: h2, plain: p2},
	}
	rawPack, info, err := encodePack(members, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, PacksPrefix+info.PackHash+".pack", bytes.NewReader(rawPack)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatal(err)
	}
	oldDoc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: []Entry{info.Entries[0]}}}}
	oldKey, _, err := writeIndexObject(ctx, raw, oldDoc, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	legacyKey := IndexesPrefix + "legacy-corrupt-second-wave.idx"
	if _, err := raw.PutIfAbsent(ctx, legacyKey, bytes.NewReader([]byte("corrupt superseded index"))); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	cumDoc := IndexDoc{
		Version:    IndexVersion,
		Supersedes: []string{oldKey, legacyKey},
		Packs:      []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: info.Entries}},
	}
	if _, _, err := writeIndexObject(ctx, raw, cumDoc, "c-", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	// A newer ordinary fragment after the cumulative puts the cumulative (and
	// the corrupt superseded object it covers) into the second parallel wave.
	newerDoc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: []Entry{info.Entries[1]}}}}
	if _, _, err := writeIndexObject(ctx, raw, newerDoc, "", nil); err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	for key, want := range map[string][]byte{k1: p1, k2: p2} {
		got, ok, gerr := hs.GetPlain(ctx, key, nil)
		if gerr != nil || !ok {
			t.Fatalf("GetPlain(%s) with corrupt superseded index in second wave: ok=%v err=%v", key, ok, gerr)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("GetPlain(%s) payload mismatch", key)
		}
	}
}

// buildShortCircuitStore builds one pack with a target member plus five
// same-bucket ("collision") members, a cumulative index, and five active
// ordinary fragment indexes whose keys all collide on the target's bucket.
// targetInCumulative and targetInFragment choose where the target entry is
// indexed (fragment -1 = only cumulative).
func buildShortCircuitStore(tb testing.TB, targetInCumulative bool, targetInFragment int) (store.Store, *indexIOStore, string, []byte) {
	tb.Helper()
	ctx := context.Background()
	raw, err := store.NewLocalFS(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	payload := []byte("short circuit target payload")
	targetHash := hashHex(payload)
	bucketPrefix := targetHash[:2]
	targetKey := LogicalKey(KindCommit, targetHash)
	members := []packMember{{key: targetKey, kind: KindCommit, hash: targetHash, plain: payload}}
	collisionKeys := make([]string, 5)
	for i := 0; i < 5; i++ {
		h := fmt.Sprintf("%s%062x", bucketPrefix, i+1)
		if h == targetHash {
			h = fmt.Sprintf("%s%062x", bucketPrefix, i+100)
		}
		key := LogicalKey(KindCommit, h)
		collisionKeys[i] = key
		members = append(members, packMember{key: key, kind: KindCommit, hash: h, plain: []byte(fmt.Sprintf("collision member %d", i))})
	}
	rawPack, info, err := encodePack(members, nil)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, PacksPrefix+info.PackHash+".pack", bytes.NewReader(rawPack)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		tb.Fatal(err)
	}
	entryByKey := map[string]Entry{}
	for _, e := range info.Entries {
		entryByKey[e.Key] = e
	}
	for i := 0; i < 5; i++ {
		entries := []Entry{entryByKey[collisionKeys[i]]}
		if i == targetInFragment {
			entries = append(entries, entryByKey[targetKey])
		}
		doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: entries}}}
		if _, _, err := writeIndexObject(ctx, raw, doc, "", nil); err != nil {
			tb.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	cumEntries := []Entry{entryByKey[collisionKeys[0]]}
	if targetInCumulative {
		cumEntries = append(cumEntries, entryByKey[targetKey])
	}
	cumDoc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: cumEntries}}}
	if _, _, err := writeIndexObject(ctx, raw, cumDoc, "c-", nil); err != nil {
		tb.Fatal(err)
	}
	ioStore := newIndexIOStore(raw)
	return raw, ioStore, targetKey, payload
}

func TestShardedIndexShortCircuitSkipsFragmentsWhenResolvedInWaveOne(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		inCum      bool
		inFragment int
	}{
		{"resolved_in_cumulative", true, -1},
		{"resolved_in_newest_fragment", false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ioStore, targetKey, payload := buildShortCircuitStore(t, tc.inCum, tc.inFragment)
			ioStore.reset()
			hs := Wrap(ioStore)
			got, ok, err := hs.GetPlain(ctx, targetKey, nil)
			if err != nil || !ok {
				t.Fatalf("GetPlain: ok=%v err=%v", ok, err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("payload mismatch")
			}
			if got := ioStore.pageRangeCalls(); got != 2 {
				t.Fatalf("index page reads = %d, want 2 (cumulative + newest fragment only; older fragments must be short-circuited): %v", got, ioStore.ranges)
			}
		})
	}
}

func TestShardedIndexShortCircuitLoadsOlderFragmentsWhenNeeded(t *testing.T) {
	ctx := context.Background()
	_, ioStore, targetKey, payload := buildShortCircuitStore(t, false, 0)
	ioStore.reset()
	hs := Wrap(ioStore)
	got, ok, err := hs.GetPlain(ctx, targetKey, nil)
	if err != nil || !ok {
		t.Fatalf("GetPlain: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch")
	}
	// Wave one reads cumulative + newest fragment (2 pages); the target only
	// exists in the oldest fragment, so wave two reads the remaining 4 pages.
	if got := ioStore.pageRangeCalls(); got != 6 {
		t.Fatalf("index page reads = %d, want 6 (wave one + remaining fragments): %v", got, ioStore.ranges)
	}
}
