package repo

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

type cloneProgressRecorder struct {
	mu      sync.Mutex
	events  []string
	byPhase map[string]int
}

func (r *cloneProgressRecorder) record(ev ProgressEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byPhase == nil {
		r.byPhase = map[string]int{}
	}
	if ev.Indeterminate {
		r.events = append(r.events, "stage:"+ev.Label)
		r.byPhase["stage"]++
		return
	}
	r.events = append(r.events, fmt.Sprintf("%s:%s", ev.Phase, ev.Label))
	r.byPhase[ev.Phase]++
}

type rangeDedupStore struct {
	store.Store
	calls  atomic.Int64
	bytes  atomic.Int64
	mu     sync.Mutex
	seen   map[string]struct{}
	repeat bool
}

func (s *rangeDedupStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.calls.Add(1)
	s.bytes.Add(length)
	s.mu.Lock()
	if s.seen == nil {
		s.seen = map[string]struct{}{}
	}
	sig := fmt.Sprintf("%s|%d|%d", key, offset, length)
	if _, dup := s.seen[sig]; dup {
		s.repeat = true
	}
	s.seen[sig] = struct{}{}
	s.mu.Unlock()
	return s.Store.GetRange(ctx, key, offset, length)
}

func TestCloneEmitsMetadataProgressBeforeChunkFetch(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	srcDir := t.TempDir()
	src, err := Init(srcDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	for i := 0; i < 40; i++ {
		writeFile(t, srcDir, filepath.Join("src", fmt.Sprintf("f%02d.txt", i)), deterministicNoise(int64(100+i), 32<<10))
	}
	if _, err := src.Commit(ctx, "progress base", nil, false); err != nil {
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
	rec := &cloneProgressRecorder{}
	pctx := WithProgress(ctx, rec.record)
	if err := cloneFromRemote(pctx, cloned, "main", view.FullSpec(), false); err != nil {
		rollback()
		t.Fatal(err)
	}
	defer cloned.Close()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.events) == 0 {
		t.Fatal("clone emitted no progress events")
	}
	if rec.byPhase["stage"] == 0 {
		t.Fatalf("clone never reported an indeterminate metadata stage: %v", rec.events)
	}
	if rec.events[0] != "stage:resolving repository metadata" {
		t.Fatalf("first progress event = %q, want metadata stage", rec.events[0])
	}
	if rec.byPhase["fetch"] == 0 {
		t.Fatalf("clone never reported chunk fetch progress: %v", rec.events)
	}
}

func TestClonePipelinedMaterializationFetchesSharedChunksOnce(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	srcDir := t.TempDir()
	src, err := Init(srcDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	// Two identical files each exceed half of materializeBatchBytes, so the
	// materializer puts them in consecutive batches while they share every
	// chunk. The pipeline carry map must avoid re-fetching those chunks in the
	// second batch.
	data := deterministicNoise(777, 33<<20)
	writeFile(t, srcDir, "data/a.bin", data)
	writeFile(t, srcDir, "data/b.bin", data)
	if _, err := src.Commit(ctx, "duplicate large files", nil, false); err != nil {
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
	rangeStore := &rangeDedupStore{Store: cloned.Remote}
	cloned.Remote = rangeStore
	cloned.Content.remote = rangeStore
	if err := cloneFromRemote(ctx, cloned, "main", view.FullSpec(), false); err != nil {
		rollback()
		t.Fatal(err)
	}
	defer cloned.Close()

	if rangeStore.repeat {
		t.Fatal("materialization requested the same pack range more than once")
	}
	var uniqueChunks int64
	if err := cloned.DB.SQL().QueryRow(`SELECT COUNT(*) FROM pack_index`).Scan(&uniqueChunks); err != nil {
		t.Fatal(err)
	}
	if uniqueChunks == 0 {
		t.Fatal("expected pack_index rows after clone")
	}
	if calls := rangeStore.calls.Load(); calls >= uniqueChunks {
		t.Fatalf("range calls = %d, unique chunks = %d: second batch appears to have refetched chunks", calls, uniqueChunks)
	}
	for _, rel := range []string{"data/a.bin", "data/b.bin"} {
		got, err := os.ReadFile(filepath.Join(cloneDir, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("%s content mismatch: len=%d want=%d", rel, len(got), len(data))
		}
	}
}

func TestStreamingLargeFileWindowsCarryDuplicates(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	srcDir := t.TempDir()
	src, err := Init(srcDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	const blockSize = 1 << 20
	block := deterministicNoise(4242, blockSize)
	data := bytes.Repeat(block, 3)
	writeFile(t, srcDir, "weights/big.bin", data)
	snap, err := src.Commit(ctx, "big repeated", nil, false)
	if err != nil {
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
	defer func() {
		rollback()
		_ = cloned.Close()
	}()
	entries, locs, err := cloned.loadCloneMetadata(ctx, cloned.Remote, snap, "")
	if err != nil {
		t.Fatal(err)
	}
	var entry manifest.Entry
	for _, e := range entries {
		if e.Path == "weights/big.bin" {
			entry = e
			break
		}
	}
	if len(entry.Chunks) < 4 {
		t.Fatalf("expected multi-chunk fixture, got %d chunks", len(entry.Chunks))
	}
	source := cloned.Cfg.DefaultRemote
	if source == "" {
		t.Fatal("expected default remote in clone config")
	}
	plan, err := cloned.planChunkFetchWithSeed(ctx, []manifest.Entry{entry}, locs, source)
	if err != nil {
		t.Fatal(err)
	}
	if plan.totalItems == 0 {
		t.Fatal("expected chunk fetch plan")
	}
	rangeStore := &rangeDedupStore{Store: cloned.Remote}
	cloned.Remote = rangeStore
	cloned.Content.remote = rangeStore
	progress := &chunkFetchProgress{ctx: ctx, plan: plan, counted: map[string]struct{}{}}
	abs := filepath.Join(cloneDir, "weights", "big.bin")
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	target := materializeTarget{entry: entry, abs: abs}
	if err := cloned.materializeLargeTarget(ctx, target, plan, progress, 4, false, 256<<10); err != nil {
		t.Fatal(err)
	}
	if rangeStore.repeat {
		t.Fatal("streaming large-file windows refetched an identical pack range")
	}
	got, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("streamed file mismatch: got %d bytes want %d", len(got), len(data))
	}
	if gotItems := progress.doneItems.Load(); gotItems != plan.totalItems {
		t.Fatalf("progress done items = %d, want %d", gotItems, plan.totalItems)
	}
}

type probeCountingStore struct {
	store.Store
	skip  bool
	calls atomic.Int64
}

func (s *probeCountingStore) ProbeConditionalWrites(ctx context.Context) error {
	s.calls.Add(1)
	return nil
}

func (s *probeCountingStore) SkipConditionalWriteProbe() bool { return s.skip }

func TestCloneHonoursConditionalProbeSkipPolicy(t *testing.T) {
	for _, skip := range []bool{true, false} {
		t.Run(fmt.Sprintf("skip=%t", skip), func(t *testing.T) {
			ctx := context.Background()
			p := storetest.AcquireOrLocal(t)
			srcDir := t.TempDir()
			src, err := Init(srcDir, p.URI, p.Endpoint, p.PathStyle)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			writeFile(t, srcDir, "src/a.txt", []byte("a"))
			if _, err := src.Commit(ctx, "base", nil, false); err != nil {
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
			probe := &probeCountingStore{Store: cloned.Remote, skip: skip}
			cloned.Remote = probe
			cloned.Content.remote = probe
			if err := cloneFromRemote(ctx, cloned, "main", view.FullSpec(), true); err != nil {
				rollback()
				t.Fatal(err)
			}
			defer func() {
				_ = cloned.Close()
			}()
			want := int64(1)
			if skip {
				want = 0
			}
			if got := probe.calls.Load(); got != want {
				t.Fatalf("probe calls = %d, want %d", got, want)
			}
		})
	}
}

func TestLoadCloneMetadataFallsBackOnStaleRefManifestHint(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	srcDir := t.TempDir()
	src, err := Init(srcDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "src/a.txt", []byte("a"))
	writeFile(t, srcDir, "src/b.txt", []byte("b"))
	snap, err := src.Commit(ctx, "base", nil, false)
	if err != nil {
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
	defer func() {
		rollback()
		_ = cloned.Close()
	}()
	entries, locs, err := cloned.loadCloneMetadata(ctx, cloned.Remote, snap, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || len(locs) == 0 {
		t.Fatalf("fallback metadata = %d entries, %d locs; want 2 entries and locs", len(entries), len(locs))
	}
}
