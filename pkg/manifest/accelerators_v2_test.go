package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

type accelCountingStore struct {
	store.Store
	mu          sync.Mutex
	gets        map[string]int
	prefetch    []string
	delay       time.Duration
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	getCount    atomic.Int64
}

func (s *accelCountingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.mu.Lock()
	if s.gets == nil {
		s.gets = map[string]int{}
	}
	s.gets[key]++
	s.mu.Unlock()
	s.getCount.Add(1)
	n := s.inFlight.Add(1)
	for {
		m := s.maxInFlight.Load()
		if n <= m || s.maxInFlight.CompareAndSwap(m, n) {
			break
		}
	}
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			s.inFlight.Add(-1)
			return nil, "", ctx.Err()
		}
	}
	rc, etag, err := s.Store.Get(ctx, key)
	s.inFlight.Add(-1)
	return rc, etag, err
}

func (s *accelCountingStore) PrefetchGetURLs(ctx context.Context, keys []string) error {
	s.mu.Lock()
	s.prefetch = append(s.prefetch, keys...)
	s.mu.Unlock()
	return nil
}

func (s *accelCountingStore) get(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[key]
}

func TestLeafAcceleratorRoundTripAndEntryLookup(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cipher := testCipher(t)
	entries := []Entry{
		{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 3, FileHash: strings.Repeat("c", 64), Chunks: []string{"chunkA"}},
		{Path: "b.txt", Kind: "file", Mode: 0o644, Size: 4, FileHash: strings.Repeat("d", 64), Chunks: []string{"chunkB", "chunkC"}},
	}
	locByChunk := map[string]string{"chunkA": "pack1", "chunkB": "pack1", "chunkC": "pack2"}
	lookup := func(h string) (chunk.Location, bool) {
		p, ok := locByChunk[h]
		if !ok {
			return chunk.Location{}, false
		}
		return chunk.Location{PackHash: p, Offset: 10, StoredLen: 5, RawLen: 4, Compression: 1}, true
	}
	leafHash, err := WriteSealed(ctx, base, Manifest{Version: Version, Kind: KindLeaf, Entries: entries}, nil)
	if err != nil {
		t.Fatal(err)
	}
	acc := BuildLeafAccelerator(leafHash, entries, lookup)
	if acc == nil || len(acc.Chunks) != 3 || len(acc.Packs) != 2 {
		t.Fatalf("BuildLeafAccelerator = %+v", acc)
	}
	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{"plain", nil},
		{"sealed", cipher},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := store.NewLocalFS(t.TempDir())
			if err := WriteLeafAcceleratorSealed(ctx, st, acc, tc.cipher); err != nil {
				t.Fatal(err)
			}
			got, err := ReadLeafAcceleratorSealed(ctx, st, leafHash, tc.cipher)
			if err != nil {
				t.Fatalf("ReadLeafAcceleratorSealed: %v", err)
			}
			if len(got.Chunks) != 3 || len(got.Packs) != 2 {
				t.Fatalf("accelerator mismatch: %+v", got)
			}
			// ReadLeafChunkLocsSealed resolves chunk locations from the accelerator.
			locs, err := ReadLeafChunkLocsSealed(ctx, st, leafHash, tc.cipher)
			if err != nil {
				t.Fatalf("ReadLeafChunkLocsSealed: %v", err)
			}
			if len(locs) != 3 || locs["chunkB"].PackHash != "pack1" || locs["chunkC"].PackHash != "pack2" {
				t.Fatalf("fallback locs = %+v", locs)
			}
			if _, err := ReadLeafAcceleratorSealed(ctx, st, leafHash, nil); tc.cipher != nil && err == nil {
				t.Fatal("encrypted accelerator read without cipher should fail")
			}
		})
	}

	// Leaf accelerator v2 stores locations only: entry lookup fetches the leaf
	// manifest and locs sidecar together (one parallel RTT wave, 2 GETs).
	counting := &accelCountingStore{Store: base}
	if err := WriteLeafAcceleratorSealed(ctx, counting, acc, nil); err != nil {
		t.Fatal(err)
	}
	m := &Manifest{
		Version: Version, Kind: "root", TotalFiles: 2,
		Pages: []PageRef{{FirstPath: "a.txt", LastPath: "b.txt", Hash: leafHash, FileCount: 2}},
	}
	counting.getCount.Store(0)
	entry, gotLeafHash, locs, err := FindEntryAcceleratedSealed(ctx, counting, m, "rootHash", "b.txt", nil)
	if err != nil {
		t.Fatalf("FindEntryAcceleratedSealed: %v", err)
	}
	if entry == nil || entry.Size != 4 || gotLeafHash != leafHash || len(locs) != 3 {
		t.Fatalf("lookup = entry:%+v leaf:%q locs:%d", entry, gotLeafHash, len(locs))
	}
	if got := counting.getCount.Load(); got != 2 {
		t.Fatalf("accelerated lookup made %d GETs, want 2 (leaf + locs)", got)
	}

	// Missing accelerator falls back to the leaf manifest.
	stFallback, _ := store.NewLocalFS(t.TempDir())
	leafHash2, err := WriteSealed(ctx, stFallback, Manifest{Version: Version, Kind: "leaf", Entries: entries}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Need m.Pages point at that leaf.
	page := PageRef{FirstPath: "a.txt", LastPath: "b.txt", Hash: leafHash2, FileCount: 2}
	m2 := &Manifest{Version: Version, Kind: "root", TotalFiles: 2, Pages: []PageRef{page}}
	entry2, lh2, _, err := FindEntryAcceleratedSealed(ctx, stFallback, m2, "root2", "a.txt", nil)
	if err != nil || entry2 == nil || lh2 != leafHash2 {
		t.Fatalf("fallback lookup = entry:%+v leaf:%q err:%v", entry2, lh2, err)
	}

	// Corrupt accelerator must fall back cleanly to the leaf manifest.
	stCorrupt, _ := store.NewLocalFS(t.TempDir())
	lh3, err := WriteSealed(ctx, stCorrupt, Manifest{Version: Version, Kind: "leaf", Entries: entries}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stCorrupt.PutIfAbsent(ctx, LeafAcceleratorKey(lh3), bytes.NewReader([]byte("corrupt"))); err != nil {
		t.Fatal(err)
	}
	m3 := &Manifest{Version: Version, Kind: "root", TotalFiles: 2, Pages: []PageRef{{FirstPath: "a.txt", LastPath: "b.txt", Hash: lh3, FileCount: 2}}}
	entry3, _, _, err := FindEntryAcceleratedSealed(ctx, stCorrupt, m3, "root3", "a.txt", nil)
	if err != nil || entry3 == nil {
		t.Fatalf("corrupt accelerator fallback = %+v err=%v", entry3, err)
	}
}

// TestIsAncestorWalksParentsOnly verifies ancestry comes from Parents BFS:
// commits carry no ancestor hints, so a match on a parent hash returns before
// the ancestor commit itself is read, and a negative answer reads the whole
// reachable chain.
func TestIsAncestorWalksParentsOnly(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootHash, err := WriteCommit(ctx, base, Commit{Version: 1, Manifest: "mh"})
	if err != nil {
		t.Fatal(err)
	}
	parentHash, err := WriteCommit(ctx, base, Commit{Version: 1, Parents: []string{rootHash}, Manifest: "mh"})
	if err != nil {
		t.Fatal(err)
	}
	childHash, err := WriteCommit(ctx, base, Commit{Version: 1, Parents: []string{parentHash}, Manifest: "mh"})
	if err != nil {
		t.Fatal(err)
	}
	// child -> parent -> root: parent is read, root is never fetched.
	counting := &accelCountingStore{Store: base}
	if ok, err := IsAncestor(ctx, counting, rootHash, childHash); err != nil || !ok {
		t.Fatalf("IsAncestor(root, child) = (%v, %v)", ok, err)
	}
	if got := counting.getCount.Load(); got != 2 {
		t.Fatalf("IsAncestor(root, child) read %d commits, want 2 (child + parent, root short-circuited)", got)
	}
	// Direct parent match reads only the descendant.
	counting.getCount.Store(0)
	if ok, err := IsAncestor(ctx, counting, parentHash, childHash); err != nil || !ok {
		t.Fatalf("IsAncestor(parent, child) = (%v, %v)", ok, err)
	}
	if got := counting.getCount.Load(); got != 1 {
		t.Fatalf("IsAncestor(parent, child) read %d commits, want 1", got)
	}
	// Negative answer walks every reachable commit and reports false.
	counting.getCount.Store(0)
	if ok, err := IsAncestor(ctx, counting, "absent-ancestor", childHash); err != nil || ok {
		t.Fatalf("IsAncestor(absent, child) = (%v, %v), want false,nil", ok, err)
	}
	if got := counting.getCount.Load(); got != 3 {
		t.Fatalf("IsAncestor(absent, child) read %d commits, want 3 (child, parent, root)", got)
	}
	// An unrelated commit is not an ancestor.
	otherHash, err := WriteCommit(ctx, base, Commit{Version: 1, Manifest: "other-mh"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := IsAncestor(ctx, base, otherHash, childHash); err != nil || ok {
		t.Fatalf("IsAncestor(other, child) = (%v, %v), want false,nil", ok, err)
	}
}

func TestDiffManifestsParallelLeafLoadAndPrefetch(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	makeEntries := func(prefix string) []Entry {
		out := make([]Entry, 9000)
		for i := range out {
			out[i] = Entry{
				Path:     fmt.Sprintf("dir%02d/file%05d.txt", i/200, i),
				Kind:     "file",
				Mode:     0o644,
				Size:     int64(i + 1),
				FileHash: fmt.Sprintf("%064x", i+1) + prefix[:0],
			}
		}
		return out
	}
	aBuilt, err := Build(makeEntries("a"))
	if err != nil {
		t.Fatal(err)
	}
	bEntries := makeEntries("b")
	for i := range bEntries {
		bEntries[i].Size += 100000
	}
	bBuilt, err := Build(bEntries)
	if err != nil {
		t.Fatal(err)
	}
	if len(aBuilt.Leaves) < 3 || len(bBuilt.Leaves) < 3 {
		t.Fatalf("expected multi-leaf manifests, got %d/%d leaves", len(aBuilt.Leaves), len(bBuilt.Leaves))
	}
	aHash, err := PersistAllSealed(ctx, base, aBuilt, nil)
	if err != nil {
		t.Fatal(err)
	}
	bHash, err := PersistAllSealed(ctx, base, bBuilt, nil)
	if err != nil {
		t.Fatal(err)
	}
	counting := &accelCountingStore{Store: base, delay: 2 * time.Millisecond}
	changes, err := DiffManifests(ctx, counting, &aBuilt.Root, &bBuilt.Root, aHash, bHash)
	if err != nil {
		t.Fatalf("DiffManifests: %v", err)
	}
	if len(changes) != 9000 {
		t.Fatalf("changes = %d, want 9000", len(changes))
	}
	if counting.maxInFlight.Load() < 2 {
		t.Fatalf("maxInFlight = %d, want >=2 (parallel leaf loads)", counting.maxInFlight.Load())
	}
	if len(counting.prefetch) == 0 {
		t.Fatal("expected leaf keys to be batch-prefetched")
	}
}

func TestListBranchesPrefetchRefBodiesAndTagsPackSingleGet(t *testing.T) {
	ctx := context.Background()
	base, _ := store.NewLocalFS(t.TempDir())
	counting := &accelCountingStore{Store: base}
	ref := Ref{Commit: strings.Repeat("1", 64), Manifest: strings.Repeat("2", 64)}
	for _, name := range []string{"main", "dev"} {
		if _, err := WriteRef(ctx, base, name, ref, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"v1", "v2"} {
		if _, err := WriteTag(ctx, base, name, ref, ""); err != nil {
			t.Fatal(err)
		}
	}
	branches, err := ListBranches(ctx, counting)
	if err != nil || len(branches) != 2 {
		t.Fatalf("ListBranches = %d err=%v", len(branches), err)
	}
	tags, err := ListTags(ctx, counting)
	if err != nil || len(tags) != 2 {
		t.Fatalf("ListTags = %d err=%v", len(tags), err)
	}
	if got := counting.get(TagPackKey); got != 1 {
		t.Fatalf("ListTags fetched %s %d times, want 1", TagPackKey, got)
	}
	counting.mu.Lock()
	prefetched := strings.Join(counting.prefetch, ",")
	counting.mu.Unlock()
	for _, want := range []string{"refs/branches/main", "refs/branches/dev"} {
		if !strings.Contains(prefetched, want) {
			t.Fatalf("prefetch keys %q missing %q", prefetched, want)
		}
	}
	if strings.Contains(prefetched, "refs/tags/") {
		t.Fatalf("packed tags should not prefetch loose tag refs: %q", prefetched)
	}
}
