package workspace

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/view"
)

func TestStateDBConcurrentWrites(t *testing.T) {
	root := t.TempDir()
	if err := SaveRepoConfig(root, RepoConfig{}); err != nil {
		t.Fatal(err)
	}
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ids := make([]string, 8)
	for i := 0; i < 8; i++ {
		ids[i] = NewID("chk")
		if err := db.UpsertCheckout(CheckoutRow{
			CheckoutID: ids[i],
			DirPath:    filepath.Join(root, "co", string(rune('a'+i))),
			Branch:     "main",
			Head:       "snap",
			ViewJSON:   "{}",
		}); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if err := db.PutStat(StatRow{
					CheckoutID: ids[g],
					Path:       filepath.Join("dir", string(rune('a'+i))),
					MtimeNS:    int64(i),
					Size:       int64(i * 10),
					Mode:       0o644,
					FileHash:   "hash",
					Chunks:     []string{},
				}); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}
}

func TestStatCacheRoundTrip(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.UpsertCheckout(CheckoutRow{CheckoutID: "c1", DirPath: filepath.Join(root, "c1"), Branch: "main", Head: "snap", ViewJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	row := StatRow{
		CheckoutID: "c1", Path: "a/b.txt", MtimeNS: 123, Size: 45, Inode: 7,
		Mode: 0o644, FileHash: "abc", Chunks: []string{"x"},
	}
	if err := db.PutStat(row); err != nil {
		t.Fatal(err)
	}
	got, ok, err := db.GetStat("c1", "a/b.txt")
	if err != nil || !ok {
		t.Fatalf("get stat: ok=%v err=%v", ok, err)
	}
	if got.FileHash != "abc" || got.Size != 45 || len(got.Chunks) != 1 || got.Chunks[0] != "x" {
		t.Fatalf("unexpected row %+v", got)
	}
}

func TestChunkCacheLRUEviction(t *testing.T) {
	root := t.TempDir()
	cache, err := NewCache(root, 1024)
	if err != nil {
		t.Fatal(err)
	}
	// Two 800-byte chunks exceed the 1024 budget; the oldest must be evicted.
	first := chunk.Hex(chunk.HashBytes([]byte("first")))
	second := chunk.Hex(chunk.HashBytes([]byte("second")))
	if err := cache.Put(first, bytes.Repeat([]byte("a"), 800)); err != nil {
		t.Fatal(err)
	}
	// Directory-derived LRU uses mtime; pin distinct timestamps so the test is
	// deterministic on filesystems with coarse timestamp resolution.
	older := time.Now().Add(-time.Hour)
	if err := os.Chtimes(cache.Path(first), older, older); err != nil {
		t.Fatal(err)
	}
	if err := cache.Put(second, bytes.Repeat([]byte("b"), 800)); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Get(first); ok {
		t.Fatal("oldest chunk should have been evicted")
	}
	if _, ok := cache.Get(second); !ok {
		t.Fatal("newest chunk must survive")
	}
	total, err := cache.Total()
	if err != nil {
		t.Fatal(err)
	}
	if total > 1024 {
		t.Fatalf("cache over budget: %d", total)
	}
}

func TestChunkCachePutBatch(t *testing.T) {
	root := t.TempDir()
	cache, err := NewCache(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	items := make(map[string][]byte)
	for i := 0; i < 32; i++ {
		data := bytes.Repeat([]byte{byte(i)}, 128)
		items[chunk.Hex(chunk.HashBytes(data))] = data
	}
	if err := cache.PutBatch(items); err != nil {
		t.Fatalf("PutBatch: %v", err)
	}
	for hash := range items {
		if _, ok := cache.Get(hash); !ok {
			t.Fatalf("PutBatch missing %s", hash)
		}
	}
	total, err := cache.Total()
	if err != nil {
		t.Fatal(err)
	}
	if total != int64(len(items)*128) {
		t.Fatalf("cache total = %d, want %d", total, len(items)*128)
	}
}

func TestReflinkMutationIsolation(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "main", "data.bin")
	dst := filepath.Join(root, "fork", "data.bin")
	payload := bytes.Repeat([]byte("0123456789"), 500)
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CloneOrCopy(src, dst); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(dst, []byte("mutated"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("mutating a forked file corrupted the source checkout")
	}
}

func TestStateFilesLayout(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertCheckout(CheckoutRow{CheckoutID: "c1", DirPath: root, Branch: "main", Head: "s", ViewJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutMeta("cursor", "42"); err != nil {
		t.Fatal(err)
	}
	if err := db.PutChunkLocations([]ChunkLocationRow{{
		Hash: "ca", Location: chunk.Location{PackHash: "p1", Offset: 1, StoredLen: 2, RawLen: 2}, Source: "local",
	}}); err != nil {
		t.Fatal(err)
	}
	stateDir := StatePath(root)
	if _, err := os.Stat(filepath.Join(stateDir, "checkouts.json")); err != nil {
		t.Fatalf("missing checkouts.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "meta.json")); err != nil {
		t.Fatalf("missing meta.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "stat")); err != nil {
		t.Fatalf("missing stat dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "pack")); err != nil {
		t.Fatalf("missing pack dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(Dir(root), "state.db")); !os.IsNotExist(err) {
		t.Fatalf("state.db should no longer be created (err=%v)", err)
	}
	if v, ok, err := db.GetMeta("cursor"); err != nil || !ok || v != "42" {
		t.Fatalf("meta round-trip = %q/%v/%v", v, ok, err)
	}
}

func TestFindCheckoutFromNestedDir(t *testing.T) {
	root := t.TempDir()
	info := CheckoutInfo{
		CheckoutID: NewID("chk"), RepoRoot: root, Branch: "main", Head: "snap",
		View: view.FullSpec(),
	}
	if err := SaveCheckout(root, info); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	co, err := FindCheckout(nested)
	if err != nil {
		t.Fatal(err)
	}
	if co.RepoRoot != root {
		t.Fatalf("repo root = %q, want %q", co.RepoRoot, root)
	}
	if co.Info.CheckoutID != info.CheckoutID {
		t.Fatalf("checkout id mismatch")
	}
}
