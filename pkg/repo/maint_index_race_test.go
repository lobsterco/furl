package repo

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/store"
)

type vanishingIndexGetStore struct {
	store.Store
	key string
}

func (s *vanishingIndexGetStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if key == s.key {
		return nil, "", store.ErrNotFound
	}
	return s.Store.Get(ctx, key)
}

// A chunk index listed before a concurrent compaction deletes it must surface
// as an error to clean's safety valve (which aborts instead of deleting packs
// using an incomplete live-pack set).
func TestLoadStoreChunkIndexReportsVanishedIndex(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key, err := chunk.WriteCompactedIndexWithCipher(ctx, base, []chunk.IndexEntry{{
		ChunkHash: strings.Repeat("a", 64),
		PackHash:  strings.Repeat("b", 64),
		StoredLen: 10,
		RawLen:    20,
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, errs := loadStoreChunkIndex(ctx, &vanishingIndexGetStore{Store: base, key: key}, nil)
	if len(errs) == 0 {
		t.Fatal("loadStoreChunkIndex hid vanished index; clean could delete live packs")
	}
}
