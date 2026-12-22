package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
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

func TestCloneDefaultBranchFallsBackToOnlyRemoteBranch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote")
	srcDir := filepath.Join(root, "src")
	src, err := Init(srcDir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "hello.txt", []byte("hi\n"))
	if _, err := src.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}
	rs, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	ref, _, err := manifest.ReadRef(ctx, rs, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.WriteRef(ctx, rs, "master", *ref, ""); err != nil {
		t.Fatal(err)
	}
	if err := rs.Delete(ctx, "refs/branches/main"); err != nil {
		t.Fatal(err)
	}

	explicitDir := filepath.Join(root, "clone-explicit")
	if _, err := Clone(ctx, "file://"+remoteDir, explicitDir, "main", view.FullSpec(), "", false, false); err == nil || !strings.Contains(err.Error(), "master") {
		t.Fatalf("explicit missing branch error = %v, want available branch list", err)
	}
	if _, statErr := os.Stat(explicitDir); !os.IsNotExist(statErr) {
		t.Fatalf("failed clone left destination directory behind: %v", statErr)
	}

	defaultDir := filepath.Join(root, "clone-default")
	cloned, err := Clone(ctx, "file://"+remoteDir, defaultDir, "", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cloned.Close()
	if cloned.Info.Branch != "master" {
		t.Fatalf("default clone branch = %q, want master", cloned.Info.Branch)
	}
	got, err := os.ReadFile(filepath.Join(defaultDir, "hello.txt"))
	if err != nil || string(got) != "hi\n" {
		t.Fatalf("cloned file = %q err=%v", got, err)
	}
}

func TestCloneRefusesNonEmptyDestination(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote")
	srcDir := filepath.Join(root, "src")
	src, err := Init(srcDir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "x.txt", []byte("remote\n"))
	if _, err := src.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "existing")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dst, "x.txt", []byte("local-important\n"))
	if _, err := Clone(ctx, "file://"+remoteDir, dst, "", view.FullSpec(), "", false, false); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("clone into non-empty dir error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "x.txt"))
	if err != nil || string(got) != "local-important\n" {
		t.Fatalf("existing file was modified: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".furl")); !os.IsNotExist(err) {
		t.Fatalf("failed clone created .furl in destination: %v", err)
	}
}

func TestPullRefusesToOverwriteDirtyFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote")
	srcDir := filepath.Join(root, "src")
	src, err := Init(srcDir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "a.txt", []byte("base\n"))
	writeFile(t, srcDir, "b.txt", []byte("base-b\n"))
	if _, err := src.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}
	cloneDir := filepath.Join(root, "clone")
	cloned, err := Clone(ctx, "file://"+remoteDir, cloneDir, "", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cloned.Close()
	// Remote changes a.txt; locally modify a.txt and b.txt.
	writeFile(t, srcDir, "a.txt", []byte("remote-a\n"))
	if _, err := src.Commit(ctx, "remote edit", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, cloneDir, "a.txt", []byte("local-dirty-a\n"))
	writeFile(t, cloneDir, "b.txt", []byte("local-dirty-b\n"))
	if _, err := cloned.Pull(ctx); err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("pull over dirty conflict error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cloneDir, "a.txt"))
	if err != nil || string(got) != "local-dirty-a\n" {
		t.Fatalf("dirty a.txt was overwritten: %q err=%v", got, err)
	}
	// Clean the conflicting file back to HEAD; unrelated dirty b.txt should survive pull.
	writeFile(t, cloneDir, "a.txt", []byte("base\n"))
	if _, err := cloned.Pull(ctx); err != nil {
		t.Fatalf("pull with unrelated dirty file: %v", err)
	}
	gotA, _ := os.ReadFile(filepath.Join(cloneDir, "a.txt"))
	gotB, _ := os.ReadFile(filepath.Join(cloneDir, "b.txt"))
	if string(gotA) != "remote-a\n" || string(gotB) != "local-dirty-b\n" {
		t.Fatalf("after pull a=%q b=%q", gotA, gotB)
	}
}

func TestPullRefusesAncestorPathCollisionAndDetached(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote")
	srcDir := filepath.Join(root, "src")
	src, err := Init(srcDir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "a.txt", []byte("base\n"))
	if _, err := src.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}
	cloneDir := filepath.Join(root, "clone")
	cloned, err := Clone(ctx, "file://"+remoteDir, cloneDir, "", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cloned.Close()
	// Remote adds foo/bar while local has untracked file foo.
	writeFile(t, srcDir, "foo/bar", []byte("incoming\n"))
	if _, err := src.Commit(ctx, "add nested", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := src.Push(ctx); err != nil {
		t.Fatal(err)
	}
	writeFile(t, cloneDir, "foo", []byte("local-blocker\n"))
	if _, err := cloned.Pull(ctx); err == nil || !strings.Contains(err.Error(), "foo") {
		t.Fatalf("pull ancestor collision error = %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(cloneDir, "foo")); string(got) != "local-blocker\n" {
		t.Fatalf("local blocker modified: %q", got)
	}
	cloned.Info.Branch = ""
	if _, err := cloned.Pull(ctx); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("detached pull error = %v", err)
	}
}

func TestCleanStatusJSONUsesEmptyArray(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	st, err := r.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"changes":[]`) {
		t.Fatalf("clean status JSON = %s, want empty changes array", b)
	}
}

func TestRemoteConfigReadsProviderEnvEndpoints(t *testing.T) {
	t.Setenv("FURL_S3_ENDPOINT", "http://127.0.0.1:9000")
	t.Setenv("FURL_S3_PATH_STYLE", "1")
	t.Setenv("FURL_GCS_ENDPOINT", "http://127.0.0.1:4443")
	s3rc := resolveRemoteConfig(workspace.RemoteConfig{URI: "s3://bucket/prefix"})
	if s3rc.Endpoint != "http://127.0.0.1:9000" || !s3rc.PathStyle {
		t.Fatalf("s3 env config = %+v", s3rc)
	}
	gcsrc := resolveRemoteConfig(workspace.RemoteConfig{URI: "gs://bucket/prefix"})
	if gcsrc.Endpoint != "http://127.0.0.1:4443" {
		t.Fatalf("gcs env config = %+v", gcsrc)
	}
}
