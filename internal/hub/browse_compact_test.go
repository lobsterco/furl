package hub

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/chunk"
	"github.com/lobsterco/furl/internal/store"
)

type listOverrideStore struct {
	*countingStore
	adjust func([]store.ObjectInfo)
}

func (s *listOverrideStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	infos, err := s.countingStore.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	if s.adjust != nil {
		s.adjust(infos)
	}
	return infos, nil
}

func TestLocateChunksReadsCompactedIndexFirstAndStopsAfterOneGet(t *testing.T) {
	ctx := context.Background()
	fs, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	compactEntries := []chunk.IndexEntry{
		{ChunkHash: "chunk-aaa", PackHash: "pack-1", Offset: 10, StoredLen: 20, RawLen: 30, Compression: chunk.CompressionZstd},
		{ChunkHash: "chunk-bbb", PackHash: "pack-2", Offset: 40, StoredLen: 50, RawLen: 60, Compression: chunk.CompressionNone},
	}
	compactKey, err := chunk.WriteCompactedIndexWithCipher(ctx, fs, compactEntries, nil)
	if err != nil {
		t.Fatalf("WriteCompactedIndexWithCipher: %v", err)
	}
	if !strings.HasPrefix(compactKey, "indexes/c-") {
		t.Fatalf("compact key = %q, want indexes/c-*.idx", compactKey)
	}

	// Older uncompacted indexes: deliberately mark them NEWER and SMALLER so
	// the ordering must prefer indexes/c-* regardless of LastModified.
	for i := 0; i < 5; i++ {
		if _, err := chunk.WriteIndex(ctx, fs, []chunk.PackInfo{{
			PackHash: fmt.Sprintf("old-pack-%d", i),
			PackSize: 10,
			Entries: []chunk.PackEntry{{
				Hash: fmt.Sprintf("old-chunk-%d", i), Offset: 0, StoredLen: 1, RawLen: 1, Compression: chunk.CompressionNone,
			}},
		}}); err != nil {
			t.Fatalf("WriteIndex old %d: %v", i, err)
		}
	}

	cs := newCountingStore(fs)
	st := &listOverrideStore{
		countingStore: cs,
		adjust: func(infos []store.ObjectInfo) {
			now := time.Now()
			for i := range infos {
				if strings.HasPrefix(infos[i].Key, "indexes/c-") {
					infos[i].LastModified = now.Add(-time.Hour)
					infos[i].Size = 4096
				} else {
					infos[i].LastModified = now
					infos[i].Size = 64
				}
			}
		},
	}

	needed := map[string]struct{}{"chunk-aaa": {}, "chunk-bbb": {}}
	locs, err := locateChunks(ctx, st, needed)
	if err != nil {
		t.Fatalf("locateChunks: %v", err)
	}
	if len(locs) != 2 {
		t.Fatalf("located %d chunks, want 2: %+v", len(locs), locs)
	}
	if locs["chunk-aaa"].PackHash != "pack-1" || locs["chunk-aaa"].Offset != 10 ||
		locs["chunk-bbb"].PackHash != "pack-2" || locs["chunk-bbb"].RawLen != 60 {
		t.Fatalf("unexpected locations: %+v", locs)
	}
	if cs.getCalls.Load() != 1 {
		t.Fatalf("locateChunks issued %d GETs, want 1 (compacted index only)", cs.getCalls.Load())
	}
	if cs.getsByK[compactKey] != 1 || len(cs.getsByK) != 1 {
		t.Fatalf("GETs by key = %v, want only %s", cs.getsByK, compactKey)
	}
}

func TestSortIndexInfosForLookupOrdersCompactedFirstThenNewest(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	infos := []store.ObjectInfo{
		{Key: "indexes/old-small.idx", Size: 10, LastModified: base.Add(-3 * time.Hour)},
		{Key: "indexes/c-old.idx", Size: 100, LastModified: base.Add(-2 * time.Hour)},
		{Key: "indexes/new-small.idx", Size: 20, LastModified: base},
		{Key: "indexes/c-new.idx", Size: 50, LastModified: base.Add(-1 * time.Hour)},
		{Key: "indexes/c-new-big.idx", Size: 200, LastModified: base.Add(-1 * time.Hour)},
	}
	got := sortIndexInfosForLookup(infos)
	want := []string{
		"indexes/c-new-big.idx",
		"indexes/c-new.idx",
		"indexes/c-old.idx",
		"indexes/new-small.idx",
		"indexes/old-small.idx",
	}
	for i := range want {
		if got[i].Key != want[i] {
			t.Fatalf("order = %v, want %v", keysOf(got), want)
		}
	}
}

func keysOf(infos []store.ObjectInfo) []string {
	out := make([]string, len(infos))
	for i, info := range infos {
		out[i] = info.Key
	}
	return out
}
