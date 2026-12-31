package history

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
)

func TestRefreshSkipsSupersededAndMissingIndexes(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	p1 := compactTestPayload(11, 4096, 1)
	p2 := compactTestPayload(12, 4096, 2)
	k1 := putCommitPlain(t, ctx, hs, p1, nil)
	k2 := putCommitPlain(t, ctx, hs, p2, nil)

	infos, err := raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 2 {
		t.Fatalf("setup fragments = %d, want 2", len(infos))
	}
	var packs []IndexPack
	var supersedes []string
	for _, info := range infos {
		data, rerr := storeIndexDocReader(raw)(ctx, info.Key, info.Size)
		if rerr != nil {
			t.Fatal(rerr)
		}
		doc, perr := ParseIndex(data, nil)
		if perr != nil {
			t.Fatal(perr)
		}
		packs = append(packs, doc.Packs...)
		supersedes = append(supersedes, info.Key)
	}
	// An older corrupt index object listed in the superseding doc's Supersedes
	// must never be downloaded or parsed.
	legacyKey := IndexesPrefix + "zzz-legacy-corrupt.idx"
	if _, err := raw.PutIfAbsent(ctx, legacyKey, bytes.NewReader([]byte("not-a-valid-history-index"))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	supersedes = append(supersedes, legacyKey)
	doc := IndexDoc{Version: IndexVersion, Supersedes: supersedes, Packs: packs}
	if _, _, err := writeIndexObject(ctx, raw, doc, "c-", nil); err != nil {
		t.Fatal(err)
	}
	// Superseded fragments may also be deleted concurrently by another writer.
	for _, info := range infos {
		if err := raw.Delete(ctx, info.Key); err != nil && !strings.Contains(err.Error(), "not found") {
			t.Fatal(err)
		}
	}

	fresh := Wrap(raw)
	for _, tc := range []struct {
		key  string
		want []byte
	}{{k1, p1}, {k2, p2}} {
		rc, _, gerr := fresh.Get(ctx, tc.key)
		if gerr != nil {
			t.Fatalf("fresh Get(%s): %v", tc.key, gerr)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, tc.want) {
			t.Fatalf("fresh Get(%s) payload mismatch", tc.key)
		}
	}
	count, err := ActiveIndexFragmentCount(ctx, raw)
	if err != nil {
		t.Fatalf("ActiveIndexFragmentCount: %v", err)
	}
	if count != 0 {
		t.Fatalf("active fragment count = %d, want 0 (only a cumulative index is active)", count)
	}
}

func TestIndexCompactionDeletesSupersededIndexesAndStaysBounded(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	var keys []string
	payloads := map[string][]byte{}
	for i := 0; i < compactThreshold; i++ {
		p := compactTestPayload(int64(100+i), 2048, byte(i))
		k := putCommitPlain(t, ctx, hs, p, nil)
		keys = append(keys, k)
		payloads[k] = p
	}
	// Local flushes keep the fragments they compacted (push uploads non-c-*
	// fragments and skips local c-* indexes), while the new cumulative index
	// supersedes them.
	infos, err := raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != compactThreshold+1 {
		t.Fatalf("after threshold flush indexes = %d (%v), want %d", len(infos), indexKeys(infos), compactThreshold+1)
	}
	if n, err := ActiveIndexFragmentCount(ctx, raw); err != nil || n != 0 {
		t.Fatalf("ActiveIndexFragmentCount = %d/%v, want 0 (fragments superseded by cumulative index)", n, err)
	}
	// Remote-side compaction (MaybeCompact) reclaims the superseded fragments
	// even when no new batch is needed.
	if err := hs.MaybeCompact(ctx); err != nil {
		t.Fatalf("MaybeCompact cleanup: %v", err)
	}
	infos, err = raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || !isCompactedIndexKey(infos[0].Key) {
		t.Fatalf("after remote cleanup indexes = %v, want one compacted index", indexKeys(infos))
	}

	// One more flush adds a single active fragment; it must not re-compact.
	p := compactTestPayload(199, 2048, 9)
	k := putCommitPlain(t, ctx, hs, p, nil)
	keys = append(keys, k)
	payloads[k] = p
	infos, err = raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 2 {
		t.Fatalf("indexes after one extra flush = %v, want compacted + fragment", indexKeys(infos))
	}
	if n, err := ActiveIndexFragmentCount(ctx, raw); err != nil || n != 1 {
		t.Fatalf("ActiveIndexFragmentCount = %d/%v, want 1", n, err)
	}

	// A second full threshold round must replace the previous cumulative index
	// instead of accumulating one multi-megabyte index per compaction.
	for i := 0; i < compactThreshold-1; i++ {
		p := compactTestPayload(int64(200+i), 2048, byte(i))
		k := putCommitPlain(t, ctx, hs, p, nil)
		keys = append(keys, k)
		payloads[k] = p
	}
	if err := hs.MaybeCompact(ctx); err != nil {
		t.Fatalf("MaybeCompact second cleanup: %v", err)
	}
	infos, err = raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || !isCompactedIndexKey(infos[0].Key) {
		t.Fatalf("indexes after second compaction = %v, want one compacted index", indexKeys(infos))
	}
	fresh := Wrap(raw)
	for _, k := range keys {
		rc, _, gerr := fresh.Get(ctx, k)
		if gerr != nil {
			t.Fatalf("fresh Get(%s): %v", k, gerr)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payloads[k]) {
			t.Fatalf("fresh Get(%s) payload mismatch", k)
		}
	}
}

// staleIndexListStore injects a ghost index object into the first
// history/indexes listing, then reports it missing on Get and omits it from
// subsequent listings, simulating an index deleted between List and Get by a
// concurrent compaction.
type staleIndexListStore struct {
	store.Store
	ghostKey   string
	injected   bool
	indexLists int
}

func (s *staleIndexListStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	infos, err := s.Store.List(ctx, prefix)
	if prefix != IndexesPrefix {
		return infos, err
	}
	s.indexLists++
	if !s.injected {
		s.injected = true
		infos = append(infos, store.ObjectInfo{
			Key:          s.ghostKey,
			Size:         16,
			LastModified: time.Now().Add(time.Hour),
		})
	}
	return infos, err
}

func (s *staleIndexListStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if key == s.ghostKey {
		return nil, "", store.ErrNotFound
	}
	return s.Store.Get(ctx, key)
}

func TestRefreshRetriesWhenListedIndexDisappears(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	payload := compactTestPayload(404, 2048, 7)
	key := putCommitPlain(t, ctx, hs, payload, nil)

	stale := &staleIndexListStore{Store: raw, ghostKey: IndexesPrefix + "ghost.idx"}
	fresh := Wrap(stale)
	rc, _, gerr := fresh.Get(ctx, key)
	if gerr != nil {
		t.Fatalf("fresh Get after stale listing: %v", gerr)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("fresh Get payload mismatch")
	}
	if !stale.injected || stale.indexLists < 2 {
		t.Fatalf("expected a retry List after listed index vanished; injected=%v indexLists=%d", stale.injected, stale.indexLists)
	}
}

func TestCleanupSupersededIndexesDeletesOnlySuperseded(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	keys := make([]string, 0, compactThreshold)
	for i := 0; i < compactThreshold; i++ {
		keys = append(keys, putCommitPlain(t, ctx, hs, compactTestPayload(int64(300+i), 1024, byte(i)), nil))
	}
	deleted, err := CleanupSupersededIndexes(ctx, raw)
	if err != nil {
		t.Fatalf("CleanupSupersededIndexes: %v", err)
	}
	if deleted != compactThreshold {
		t.Fatalf("deleted indexes = %d, want %d", deleted, compactThreshold)
	}
	infos, err := raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || !isCompactedIndexKey(infos[0].Key) {
		t.Fatalf("indexes after cleanup = %v, want one compacted index", indexKeys(infos))
	}
	fresh := Wrap(raw)
	for _, k := range keys {
		rc, _, gerr := fresh.Get(ctx, k)
		if gerr != nil {
			t.Fatalf("fresh Get(%s): %v", k, gerr)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
}

func indexKeys(infos []store.ObjectInfo) []string {
	out := make([]string, len(infos))
	for i, info := range infos {
		out[i] = info.Key
	}
	return out
}
