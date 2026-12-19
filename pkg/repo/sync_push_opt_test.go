package repo

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
)

type spyPushStore struct {
	store.Store
	mu              sync.Mutex
	listPrefixes    []string
	prefetchBatches []int
}

func (s *spyPushStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	s.mu.Lock()
	s.listPrefixes = append(s.listPrefixes, prefix)
	s.mu.Unlock()
	return s.Store.List(ctx, prefix)
}

func (s *spyPushStore) PrefetchPutURLs(ctx context.Context, keys []string) error {
	s.mu.Lock()
	s.prefetchBatches = append(s.prefetchBatches, len(keys))
	s.mu.Unlock()
	return nil
}

func TestCopyPrefixSkipsRemoteListForSmallMetaAndWindowsPrefetch(t *testing.T) {
	ctx := context.Background()
	src, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dstBase, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst := &spyPushStore{Store: dstBase}

	// Seed 2 manifests in src (1 already present in dst) and 1 pack in src.
	for _, k := range []string{"manifests/a.zst", "manifests/b.zst"} {
		if _, err := src.PutIfAbsent(ctx, k, strings.NewReader("manifest-"+k)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := dstBase.PutIfAbsent(ctx, "manifests/a.zst", strings.NewReader("manifest-manifests/a.zst")); err != nil {
		t.Fatal(err)
	}
	if _, err := src.PutIfAbsent(ctx, "packs/p1.pack", strings.NewReader("packdata")); err != nil {
		t.Fatal(err)
	}

	// Small manifests/ batch must NOT call dst.List("manifests/"), and must copy only the 1 missing key.
	copied, _, err := copyPrefixConcurrentListing(ctx, src, dst, "manifests/", 64, "push")
	if err != nil {
		t.Fatalf("copy manifests: %v", err)
	}
	if copied != 1 {
		t.Fatalf("copied=%d, want 1", copied)
	}
	if len(dst.listPrefixes) != 0 {
		t.Fatalf("expected zero dst.List calls for small manifests/ batch, got %v", dst.listPrefixes)
	}

	// packs/ must STILL call dst.List("packs/") so large packs are never re-uploaded speculatively.
	copiedPacks, _, err := copyPrefixConcurrentListing(ctx, src, dst, "packs/", 16, "push")
	if err != nil {
		t.Fatalf("copy packs: %v", err)
	}
	if copiedPacks != 1 {
		t.Fatalf("copiedPacks=%d, want 1", copiedPacks)
	}
	if len(dst.listPrefixes) != 1 || dst.listPrefixes[0] != "packs/" {
		t.Fatalf("expected dst.List(\"packs/\"), got %v", dst.listPrefixes)
	}

	// Moderate snapshots/ batch (950 objects) uploads directly without listing dst
	// and splits PrefetchPutURLs into rolling windows of <= 400 keys (400, 400, 150).
	dst.listPrefixes = nil
	dst.prefetchBatches = nil
	for i := 0; i < 950; i++ {
		key := fmt.Sprintf("snapshots/s%04d.json", i)
		if _, err := src.PutIfAbsent(ctx, key, strings.NewReader(`{"version":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	copiedSnaps, _, err := copyPrefixConcurrentListing(ctx, src, dst, "snapshots/", 64, "push")
	if err != nil {
		t.Fatalf("copy 950 snapshots: %v", err)
	}
	if copiedSnaps != 950 {
		t.Fatalf("copiedSnaps=%d, want 950", copiedSnaps)
	}
	if len(dst.listPrefixes) != 0 {
		t.Fatalf("expected direct upload with no dst.List for moderate snapshots batch, got %v", dst.listPrefixes)
	}
	if len(dst.prefetchBatches) != 3 || dst.prefetchBatches[0] != 400 || dst.prefetchBatches[1] != 400 || dst.prefetchBatches[2] != 150 {
		t.Fatalf("prefetchBatches = %v, want [400 400 150]", dst.prefetchBatches)
	}
	if !useDirectMetaUpload("dirs/", 1, 1) || !useDirectMetaUpload("locs/", 1, 1) || !useDirectMetaUpload("ancestors/", 1, 1) || !useDirectMetaUpload("logs/", 1, 1) {
		t.Fatal("expected sidecar prefixes to use direct upload")
	}
	if useDirectMetaUpload("snapshots/", smallMetaDirectLimit+1, 1) || useDirectMetaUpload("packs/", 1, 1) {
		t.Fatal("expected large or pack prefixes to require remote listing")
	}
}
