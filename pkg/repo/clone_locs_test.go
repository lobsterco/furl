package repo

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

type prefixCountingStore struct {
	store.Store
	mu   sync.Mutex
	gets map[string]int
}

func (s *prefixCountingStore) note(key string) {
	prefix := key
	if i := strings.IndexByte(prefix, '/'); i >= 0 {
		prefix = prefix[:i+1]
	}
	s.mu.Lock()
	if s.gets == nil {
		s.gets = map[string]int{}
	}
	s.gets[prefix]++
	s.mu.Unlock()
}

func (s *prefixCountingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.note(key)
	return s.Store.Get(ctx, key)
}

func (s *prefixCountingStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.note(key)
	return s.Store.GetRange(ctx, key, offset, length)
}

func (s *prefixCountingStore) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.gets))
	for k, v := range s.gets {
		out[k] = v
	}
	return out
}

func TestCloneUsesLeafLocsSidecarsWithoutIndexDownloads(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	srcDir := t.TempDir()
	src, err := Init(srcDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	// Exceed InlineMaxEntries so the manifest has multiple leaf pages.
	for i := 0; i < 2100; i++ {
		rel := filepath.Join("src", fmt.Sprintf("f%04d.txt", i))
		writeFile(t, srcDir, rel, []byte(fmt.Sprintf("file-%d\n", i)))
	}
	if _, err := src.Commit(ctx, "multi-leaf base", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}

	cloneDir := t.TempDir()
	cloned, rollback, err := initSkeleton(cloneDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	rec := &prefixCountingStore{Store: cloned.Remote}
	cloned.Remote = rec
	cloned.Content.remote = rec
	if err := cloneFromRemote(ctx, cloned, "main", view.FullSpec(), false); err != nil {
		rollback()
		t.Fatal(err)
	}
	defer cloned.Close()

	counts := rec.counts()
	if counts["chunks/indexes/"] != 0 {
		t.Fatalf("clone fetched %d indexes/ objects, want 0 (locs sidecars should resolve current chunks): %v", counts["chunks/indexes/"], counts)
	}
	if counts["locs/"] == 0 {
		t.Fatalf("clone did not use locs sidecars: %v", counts)
	}
	got, err := os.ReadFile(filepath.Join(cloneDir, "src", "f2099.txt"))
	if err != nil || string(got) != "file-2099\n" {
		t.Fatalf("cloned file mismatch: %q err=%v", got, err)
	}
	st, err := cloned.Status(ctx)
	if err != nil || len(st.Changes) != 0 {
		t.Fatalf("Status after clone = %+v err=%v", st, err)
	}
}
