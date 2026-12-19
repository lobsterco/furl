package manifest

import (
	"bytes"
	"context"
	"errors"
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

func TestDirIndexV2ReadmeAndFallback(t *testing.T) {
	ctx := context.Background()
	cipher := testCipher(t)
	entries := []Entry{
		{Path: "README.md", Kind: "file", Mode: 0o644, Size: 12, FileHash: strings.Repeat("a", 64)},
		{Path: "docs/a.txt", Kind: "file", Mode: 0o644, Size: 5, FileHash: strings.Repeat("b", 64)},
	}
	idx := BuildDirIndex("mh", entries)
	idx.SetReadmeLeafFromPages(nil)
	idx.ReadmeContent = "# Hello v2\n"

	// Write v2 plain and sealed; reader prefers it and preserves README content.
	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{"plain", nil},
		{"sealed", cipher},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteDirIndexV2Sealed(ctx, st, idx, tc.cipher); err != nil {
				t.Fatal(err)
			}
			got, err := ReadDirIndexSealed(ctx, st, "mh", tc.cipher)
			if err != nil {
				t.Fatalf("ReadDirIndexSealed v2: %v", err)
			}
			if got.Version != DirIndexV2Version || got.ReadmeContent != idx.ReadmeContent || len(got.Dirs) != len(idx.Dirs) {
				t.Fatalf("v2 dir index mismatch: %+v", got)
			}
			if _, _, err := st.Get(ctx, DirIndexKey("mh")); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("v2 write unexpectedly created v1 key: %v", err)
			}
		})
	}

	// Legacy v1 sidecar remains readable when v2 is absent.
	stV1, _ := store.NewLocalFS(t.TempDir())
	if err := WriteDirIndexSealed(ctx, stV1, idx, nil); err != nil {
		t.Fatal(err)
	}
	got, err := ReadDirIndexSealed(ctx, stV1, "mh", nil)
	if err != nil {
		t.Fatalf("ReadDirIndexSealed v1 fallback: %v", err)
	}
	if got.Version != DirIndexVersion || got.ReadmeContent != "" {
		t.Fatalf("v1 fallback = version %d content %q", got.Version, got.ReadmeContent)
	}

	// Corrupt v2 with no v1 must be rejected (caller falls back to manifests).
	stBad, _ := store.NewLocalFS(t.TempDir())
	if _, err := stBad.PutIfAbsent(ctx, DirIndexV2Key("mh"), strings.NewReader("garbage")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDirIndexSealed(ctx, stBad, "mh", nil); err == nil {
		t.Fatal("expected corrupt v2 dir index error when v1 is absent")
	}
	// Corrupt v2 with a valid v1 must degrade to v1 (availability).
	if err := WriteDirIndexSealed(ctx, stBad, idx, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadDirIndexSealed(ctx, stBad, "mh", nil); err != nil || got == nil || got.Version != DirIndexVersion {
		t.Fatalf("corrupt v2 fallback to v1 = (%+v, %v)", got, err)
	}

	// Concurrent writers racing on the same v2 key must both succeed idempotently.
	stRace, _ := store.NewLocalFS(t.TempDir())
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := WriteDirIndexV2Sealed(ctx, stRace, idx, nil); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent WriteDirIndexV2Sealed: %v", err)
	}
}

func TestLeafAcceleratorV2RoundTripAndEntryLookup(t *testing.T) {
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
	acc := BuildLeafAccelerator("leaf1", entries, lookup)
	if acc == nil || len(acc.Entries) != 2 || len(acc.Chunks) != 3 {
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
			got, err := ReadLeafAcceleratorSealed(ctx, st, "leaf1", tc.cipher)
			if err != nil {
				t.Fatalf("ReadLeafAcceleratorSealed: %v", err)
			}
			if len(got.Entries) != 2 || len(got.Chunks) != 3 || len(got.Packs) != 2 {
				t.Fatalf("accelerator mismatch: %+v", got)
			}
			// Legacy locs reader must transparently fall back to the v2 accelerator.
			locs, err := ReadLeafChunkLocsSealed(ctx, st, "leaf1", tc.cipher)
			if err != nil {
				t.Fatalf("ReadLeafChunkLocsSealed v2 fallback: %v", err)
			}
			if len(locs) != 3 || locs["chunkB"].PackHash != "pack1" || locs["chunkC"].PackHash != "pack2" {
				t.Fatalf("fallback locs = %+v", locs)
			}
			if _, err := ReadLeafAcceleratorSealed(ctx, st, "leaf1", nil); tc.cipher != nil && err == nil {
				t.Fatal("encrypted accelerator read without cipher should fail")
			}
		})
	}

	// Multi-leaf manifest lookup via accelerator: one GET for the whole leaf.
	counting := &accelCountingStore{Store: base}
	if err := WriteLeafAcceleratorSealed(ctx, counting, acc, nil); err != nil {
		t.Fatal(err)
	}
	m := &Manifest{
		Version: Version, Kind: "root", TotalFiles: 2,
		Pages: []PageRef{{FirstPath: "a.txt", LastPath: "b.txt", Hash: "leaf1", FileCount: 2}},
	}
	counting.getCount.Store(0)
	entry, leafHash, locs, err := FindEntryAcceleratedSealed(ctx, counting, m, "rootHash", "b.txt", nil)
	if err != nil {
		t.Fatalf("FindEntryAcceleratedSealed: %v", err)
	}
	if entry == nil || entry.Size != 4 || leafHash != "leaf1" || len(locs) != 3 {
		t.Fatalf("lookup = entry:%+v leaf:%q locs:%d", entry, leafHash, len(locs))
	}
	if got := counting.getCount.Load(); got != 1 {
		t.Fatalf("accelerated lookup made %d GETs, want 1", got)
	}

	// Missing accelerator falls back to leaf manifest + v1 locs (2 GETs).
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

func TestIsAncestorUsesEmbeddedAncestorsHintInOneRead(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	counting := &accelCountingStore{Store: base}
	desc := Snapshot{
		Version:   1,
		Parents:   []string{"some-parent"},
		Manifest:  "mh",
		Ancestors: []string{"anc-target", "older"},
	}
	descHash, err := WriteSnapshot(ctx, counting, desc)
	if err != nil {
		t.Fatal(err)
	}
	counting.getCount.Store(0)
	ok, err := IsAncestor(ctx, counting, "anc-target", descHash)
	if err != nil || !ok {
		t.Fatalf("IsAncestor via Ancestors hint = (%v, %v)", ok, err)
	}
	if got := counting.getCount.Load(); got != 1 {
		t.Fatalf("IsAncestor hint lookup read %d snapshots, want 1 (target absent from store)", got)
	}
	// Negative path still walks real parents.
	parentHash, err := WriteSnapshot(ctx, base, Snapshot{Version: 1, Manifest: "mh"})
	if err != nil {
		t.Fatal(err)
	}
	childHash, err := WriteSnapshot(ctx, base, Snapshot{Version: 1, Parents: []string{parentHash}, Manifest: "mh"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := IsAncestor(ctx, base, parentHash, childHash); err != nil || !ok {
		t.Fatalf("parent chain IsAncestor = (%v, %v)", ok, err)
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

func TestListBranchesAndTagsPrefetchRefBodies(t *testing.T) {
	ctx := context.Background()
	base, _ := store.NewLocalFS(t.TempDir())
	counting := &accelCountingStore{Store: base}
	ref := Ref{Snapshot: strings.Repeat("1", 64), Manifest: strings.Repeat("2", 64)}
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
	counting.mu.Lock()
	prefetched := strings.Join(counting.prefetch, ",")
	counting.mu.Unlock()
	for _, want := range []string{"refs/branches/main", "refs/branches/dev", "refs/tags/v1", "refs/tags/v2"} {
		if !strings.Contains(prefetched, want) {
			t.Fatalf("prefetch keys %q missing %q", prefetched, want)
		}
	}
}
