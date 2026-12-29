// Package perf holds opt-in performance tests. They are skipped unless
// FURL_PERF=1 so the normal suite stays fast; run them explicitly:
//
//	FURL_PERF=1 mise exec -- go test -run TestPerf -v ./internal/perf/
//
// Sizes are configurable: FURL_PERF_BLOB_MB (default 512),
// FURL_PERF_FILES (default 100000), FURL_PERF_ENTRIES (default 200000).
// Set FURL_TEST_STORE_URI to run against GCS, S3, or R2 instead of RustFS.
package perf

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
	"github.com/zeebo/blake3"
)

func requirePerf(t *testing.T) {
	t.Helper()
	if os.Getenv("FURL_PERF") == "" {
		t.Skip("set FURL_PERF=1 to run performance tests")
	}
}

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func mb(bytes int64) float64 { return float64(bytes) / (1 << 20) }

func report(t *testing.T, rows [][3]string) {
	t.Helper()
	t.Logf("PERF|metric|value|unit")
	for _, r := range rows {
		t.Logf("PERF|%s|%s|%s", r[0], r[1], r[2])
	}
}

// writeRandomFile writes size bytes of incompressible data.
func writeRandomFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rng := rand.New(rand.NewSource(1))
	buf := make([]byte, 1<<20)
	var written int64
	for written < size {
		n := int64(len(buf))
		if size-written < n {
			n = size - written
		}
		if _, err := rng.Read(buf[:n]); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(buf[:n]); err != nil {
			t.Fatal(err)
		}
		written += n
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// appendRandom appends n bytes to a file.
func appendRandom(t *testing.T, path string, n int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, n)
	if _, err := rand.New(rand.NewSource(2)).Read(buf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(buf); err != nil {
		t.Fatal(err)
	}
}

// prefixBytes returns the object count and total size under a prefix.
func prefixBytes(t *testing.T, ctx context.Context, st store.Store, prefix string) (int, int64) {
	t.Helper()
	infos, err := st.List(ctx, prefix)
	if err != nil {
		t.Fatalf("list %s: %v", prefix, err)
	}
	var total int64
	for _, i := range infos {
		total += i.Size
	}
	return len(infos), total
}

func TestPerfChunkThroughput(t *testing.T) {
	requirePerf(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bin")
	size := int64(envInt("FURL_PERF_BLOB_MB", 512)) << 20
	t.Logf("generating %d MiB of incompressible data", size>>20)
	writeRandomFile(t, path, size)

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var chunks int
	start := time.Now()
	hash, total, err := chunk.ChunkReader(f, chunk.Options{}, func(_ [32]byte, _ []byte) error {
		chunks++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	throughput := mb(total) / elapsed.Seconds()

	report(t, [][3]string{
		{"chunk_bytes", fmt.Sprintf("%.0f", mb(total)), "MiB"},
		{"chunk_count", fmt.Sprintf("%d", chunks), "chunks"},
		{"chunk_seconds", fmt.Sprintf("%.3f", elapsed.Seconds()), "s"},
		{"chunk_throughput", fmt.Sprintf("%.1f", throughput), "MiB/s"},
		{"chunk_avg_size", fmt.Sprintf("%.1f", 1024*mb(total)/float64(chunks)), "KiB"},
	})
	t.Logf("file hash %x", hash[:4])

	// Isolate hashing cost: a single BLAKE3 pass over the same bytes.
	f2, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	h := blake3.New()
	start = time.Now()
	if _, err := io.Copy(h, f2); err != nil {
		t.Fatal(err)
	}
	hashOnly := time.Since(start)
	report(t, [][3]string{
		{"hash_only_seconds", fmt.Sprintf("%.3f", hashOnly.Seconds()), "s"},
		{"hash_only_throughput", fmt.Sprintf("%.1f", mb(size)/hashOnly.Seconds()), "MiB/s"},
	})

	if throughput < 150 {
		t.Errorf("chunking throughput %.1f MiB/s is below the 150 MiB/s floor", throughput)
	}
}

func TestPerfBigBlobPushAndDedup(t *testing.T) {
	requirePerf(t)
	ctx := context.Background()
	p := storetest.Acquire(t)
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	dir := t.TempDir()
	r, err := repo.Init(dir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	defer r.Close()

	size := int64(envInt("FURL_PERF_BLOB_MB", 512)) << 20
	blob := filepath.Join(dir, "big.bin")
	t.Logf("generating %d MiB blob", size>>20)
	writeRandomFile(t, blob, size)

	start := time.Now()
	if _, err := r.Commit(ctx, "big", nil, false); err != nil {
		t.Fatalf("snap: %v", err)
	}
	snapDur := time.Since(start)

	start = time.Now()
	if err := r.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}
	pushDur := time.Since(start)

	_, firstBytes := prefixBytes(t, ctx, raw, "chunks/packs/")
	firstPacks, _ := prefixBytes(t, ctx, raw, "chunks/packs/")

	// Append 1 MiB: content-defined chunking should invalidate only the tail.
	appendRandom(t, blob, 1<<20)
	start = time.Now()
	if _, err := r.Commit(ctx, "append", nil, false); err != nil {
		t.Fatalf("resnap: %v", err)
	}
	resnapDur := time.Since(start)
	start = time.Now()
	if err := r.Push(ctx); err != nil {
		t.Fatalf("repush: %v", err)
	}
	repushDur := time.Since(start)

	secondPacks, secondBytes := prefixBytes(t, ctx, raw, "chunks/packs/")
	uploaded := secondBytes - firstBytes
	ratio := 100 * (1 - float64(uploaded)/float64(size))

	report(t, [][3]string{
		{"blob_size", fmt.Sprintf("%.0f", mb(size)), "MiB"},
		{"snap_seconds", fmt.Sprintf("%.2f", snapDur.Seconds()), "s"},
		{"snap_throughput", fmt.Sprintf("%.1f", mb(size)/snapDur.Seconds()), "MiB/s"},
		{"push_seconds", fmt.Sprintf("%.2f", pushDur.Seconds()), "s"},
		{"push_throughput", fmt.Sprintf("%.1f", mb(size)/pushDur.Seconds()), "MiB/s"},
		{"packs_after_first", fmt.Sprintf("%d", firstPacks), "objects"},
		{"append_uploaded", fmt.Sprintf("%.2f", mb(uploaded)), "MiB"},
		{"dedup_ratio", fmt.Sprintf("%.2f", ratio), "%"},
		{"append_snap_seconds", fmt.Sprintf("%.2f", resnapDur.Seconds()), "s"},
		{"append_push_seconds", fmt.Sprintf("%.2f", repushDur.Seconds()), "s"},
		{"packs_after_append", fmt.Sprintf("%d", secondPacks), "objects"},
	})

	if ratio < 99 {
		t.Errorf("appending 1 MiB to a %d MiB blob uploaded %.2f MiB (dedup %.2f%%), want >99%%", size>>20, mb(uploaded), ratio)
	}
}

func TestPerfManyFiles(t *testing.T) {
	requirePerf(t)
	ctx := context.Background()
	p := storetest.Acquire(t)
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	dir := t.TempDir()
	r, err := repo.Init(dir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	defer r.Close()

	n := envInt("FURL_PERF_FILES", 100000)
	t.Logf("creating %d files", n)
	startCreate := time.Now()
	for i := 0; i < n; i++ {
		sub := filepath.Join(dir, "pkg", fmt.Sprintf("%03d", i/1000))
		if i%1000 == 0 {
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(sub, fmt.Sprintf("file_%06d.go", i))
		// Distinct bodies: identical files would dedup to a single chunk and
		// hide the packing behaviour this test is about.
		body := []byte(fmt.Sprintf("package pkg%03d\n\nfunc F%d() int { return %d }\n", i/1000, i, i))
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	createDur := time.Since(startCreate)

	start := time.Now()
	if _, err := r.Commit(ctx, "many", nil, false); err != nil {
		t.Fatalf("snap: %v", err)
	}
	snapDur := time.Since(start)

	start = time.Now()
	if _, err := r.Status(ctx); err != nil {
		t.Fatalf("status: %v", err)
	}
	statusCachedDur := time.Since(start)

	start = time.Now()
	if err := r.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}
	pushDur := time.Since(start)

	packObjects, packBytes := prefixBytes(t, ctx, raw, "chunks/packs/")
	indexObjects, _ := prefixBytes(t, ctx, raw, "chunks/indexes/")
	manifestObjects, _ := prefixBytes(t, ctx, raw, "manifests/")

	// Change one file: snapshot cost and upload should be small.
	if err := os.WriteFile(filepath.Join(dir, "pkg", "000", "file_000000.go"), []byte("package changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, err := r.Commit(ctx, "one change", nil, false); err != nil {
		t.Fatalf("resnap: %v", err)
	}
	oneChangeDur := time.Since(start)
	start = time.Now()
	if err := r.Push(ctx); err != nil {
		t.Fatalf("incremental push: %v", err)
	}
	oneChangePushDur := time.Since(start)
	_, afterBytes := prefixBytes(t, ctx, raw, "chunks/packs/")
	oneChangeUploadKB := 1024 * mb(afterBytes-packBytes)

	report(t, [][3]string{
		{"files", fmt.Sprintf("%d", n), "files"},
		{"create_seconds", fmt.Sprintf("%.2f", createDur.Seconds()), "s"},
		{"snap_seconds", fmt.Sprintf("%.2f", snapDur.Seconds()), "s"},
		{"snap_files_per_sec", fmt.Sprintf("%.0f", float64(n)/snapDur.Seconds()), "files/s"},
		{"status_cached_seconds", fmt.Sprintf("%.3f", statusCachedDur.Seconds()), "s"},
		{"push_seconds", fmt.Sprintf("%.2f", pushDur.Seconds()), "s"},
		{"pack_objects", fmt.Sprintf("%d", packObjects), "objects"},
		{"pack_bytes", fmt.Sprintf("%.2f", mb(packBytes)), "MiB"},
		{"index_objects", fmt.Sprintf("%d", indexObjects), "objects"},
		{"manifest_objects", fmt.Sprintf("%d", manifestObjects), "objects"},
		{"one_change_snap_seconds", fmt.Sprintf("%.3f", oneChangeDur.Seconds()), "s"},
		{"one_change_push_seconds", fmt.Sprintf("%.3f", oneChangePushDur.Seconds()), "s"},
		{"one_change_upload", fmt.Sprintf("%.1f", oneChangeUploadKB), "KiB"},
	})

	// A 100k-file repo must not turn into 100k objects.
	if packObjects > n/100 {
		t.Errorf("%d files produced %d pack objects; packing is not effective", n, packObjects)
	}
}

// TestPerfDiffLocality verifies that diffing two large manifests costs reads
// proportional to changed leaves, not to repo size.
func TestPerfDiffLocality(t *testing.T) {
	requirePerf(t)
	ctx := context.Background()
	p := storetest.Acquire(t)
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	n := envInt("FURL_PERF_ENTRIES", 200000)
	entries := make([]manifest.Entry, n)
	for i := range entries {
		entries[i] = manifest.Entry{
			Path:     fmt.Sprintf("pkg/%03d/file_%06d.go", i/1000, i),
			Kind:     "file",
			Mode:     0o644,
			Size:     int64(100 + i),
			FileHash: fmt.Sprintf("%064x", i+1),
		}
	}
	before, err := manifest.Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	beforeHash, err := manifest.PersistAll(ctx, raw, before)
	if err != nil {
		t.Fatal(err)
	}

	modified := make([]manifest.Entry, n)
	copy(modified, entries)
	modified[n/2].FileHash = "deadbeef"
	after, err := manifest.Build(modified)
	if err != nil {
		t.Fatal(err)
	}
	afterHash, err := manifest.PersistAll(ctx, raw, after)
	if err != nil {
		t.Fatal(err)
	}

	rootA, err := manifest.Load(ctx, raw, beforeHash)
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := manifest.Load(ctx, raw, afterHash)
	if err != nil {
		t.Fatal(err)
	}

	counting := &countingStore{Store: raw}
	start := time.Now()
	changes, err := manifest.DiffManifests(ctx, counting, rootA, rootB, beforeHash, afterHash)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)

	report(t, [][3]string{
		{"entries", fmt.Sprintf("%d", n), "entries"},
		{"leaves", fmt.Sprintf("%d", len(before.Leaves)), "pages"},
		{"internal_pages", fmt.Sprintf("%d", len(before.Internal)), "pages"},
		{"root_pages", fmt.Sprintf("%d", len(before.Root.Pages)), "children"},
		{"diff_seconds", fmt.Sprintf("%.4f", elapsed.Seconds()), "s"},
		{"diff_gets", fmt.Sprintf("%d", counting.gets), "objects"},
		{"changes", fmt.Sprintf("%d", len(changes)), "files"},
	})

	if len(changes) != 1 {
		t.Fatalf("expected 1 change, got %d", len(changes))
	}
	if counting.gets > 4 {
		t.Errorf("diff of one changed file in %d entries fetched %d objects; leaf skipping is not working", n, counting.gets)
	}
}

func TestPerfSparseFork(t *testing.T) {
	requirePerf(t)
	ctx := context.Background()
	p := storetest.Acquire(t)
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	dir := t.TempDir()
	r, err := repo.Init(dir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	size := int64(envInt("FURL_PERF_BLOB_MB", 512)) << 20
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeRandomFile(t, filepath.Join(dir, "big.bin"), size)
	for i := 0; i < 500; i++ {
		sub := filepath.Join(dir, "src")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%03d.go", i)), []byte("package src\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Commit(ctx, "base", nil, false); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	forkDir, err := r.NewWorktree(ctx, "sparse", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	forkBytes := treeSize(t, forkDir)
	mainBytes := treeSize(t, dir)

	report(t, [][3]string{
		{"repo_bytes", fmt.Sprintf("%.1f", mb(mainBytes)), "MiB"},
		{"fork_bytes_used", fmt.Sprintf("%.1f", mb(forkBytes)), "MiB"},
		{"fork_seconds", fmt.Sprintf("%.3f", elapsed.Seconds()), "s"},
		{"fork_savings", fmt.Sprintf("%.1f", 100*(1-float64(forkBytes)/float64(mainBytes))), "%"},
	})

	if forkBytes > mainBytes/10 {
		t.Errorf("sparse fork used %.1f MiB of a %.1f MiB repo; the view did not avoid the big blob", mb(forkBytes), mb(mainBytes))
	}
	if elapsed > 2*time.Second {
		t.Errorf("sparse fork took %v; expected sub-second with reflinks", elapsed)
	}
}

// TestPerfMLCheckpointPartialMutation simulates a realistic ML checkpoint
// workflow: commit + push a multi-layer .safetensors file (default 64 MiB via
// FURL_PERF_CHECKPOINT_MB), fine-tune 1 of 16 layers (~6% of bytes) + add a
// new tensor, commit + push v2, and assert:
//  1. FastCDC deduplication keeps incremental pack upload < 25% of full size.
//  2. Streaming chunk/pack writes keep heap memory bounded (no full-file blowup).
//  3. Header-only semantic diff against remote/main succeeds cleanly.
func TestPerfMLCheckpointPartialMutation(t *testing.T) {
	requirePerf(t)
	ctx := context.Background()
	p := storetest.Acquire(t)
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	totalMB := envInt("FURL_PERF_CHECKPOINT_MB", 64)
	const numLayers = 16
	layerBytes := (int64(totalMB) << 20) / numLayers

	dir := t.TempDir()
	r, err := repo.Init(dir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeCheckpoint := func(mutateLast bool) int64 {
		hdr := map[string]any{
			"__metadata__": map[string]string{"epoch": "1"},
		}
		if mutateLast {
			hdr["__metadata__"] = map[string]string{"epoch": "2"}
		}
		var off int64
		for i := 0; i < numLayers; i++ {
			hdr[fmt.Sprintf("layers.%d.weight", i)] = map[string]any{
				"dtype":        "BF16",
				"shape":        []int64{layerBytes / 2},
				"data_offsets": []int64{off, off + layerBytes},
			}
			off += layerBytes
		}
		if mutateLast {
			hdr["head.bias"] = map[string]any{
				"dtype":        "BF16",
				"shape":        []int64{1024},
				"data_offsets": []int64{off, off + 2048},
			}
		}
		hdrBytes, _ := json.Marshal(hdr)
		ckptPath := filepath.Join(dir, "weights", "model.safetensors")
		if err := os.MkdirAll(filepath.Dir(ckptPath), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(ckptPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var hdrLen [8]byte
		binary.LittleEndian.PutUint64(hdrLen[:], uint64(len(hdrBytes)))
		if _, err := f.Write(hdrLen[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(hdrBytes); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < numLayers; i++ {
			seed := int64(1000 + i)
			if mutateLast && i == numLayers-1 {
				seed = 99999 // fine-tuned final layer only
			}
			rng := rand.New(rand.NewSource(seed))
			if _, err := io.CopyN(f, rng, layerBytes); err != nil {
				t.Fatal(err)
			}
		}
		if mutateLast {
			if _, err := f.Write(bytes.Repeat([]byte{0x42}, 2048)); err != nil {
				t.Fatal(err)
			}
		}
		fi, _ := f.Stat()
		return fi.Size()
	}

	v1Size := writeCheckpoint(false)
	start := time.Now()
	v1Snap, err := r.Commit(ctx, "checkpoint v1", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	v1CommitDur := time.Since(start)
	start = time.Now()
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}
	v1PushDur := time.Since(start)
	_, v1PackBytes := prefixBytes(t, ctx, raw, "chunks/packs/")

	// Fine-tune last layer (1/16 = 6.25% of bytes) + add head.bias.
	writeCheckpoint(true)
	runtime.GC()
	var msBefore, msAfter runtime.MemStats
	runtime.ReadMemStats(&msBefore)

	start = time.Now()
	v2Snap, err := r.Commit(ctx, "checkpoint v2 (fine-tune last layer)", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	v2CommitDur := time.Since(start)
	runtime.ReadMemStats(&msAfter)

	start = time.Now()
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}
	v2PushDur := time.Since(start)
	_, v2PackBytes := prefixBytes(t, ctx, raw, "chunks/packs/")
	deltaPackBytes := v2PackBytes - v1PackBytes
	dedupSavingsPct := 100 * (1 - float64(deltaPackBytes)/float64(v1Size))

	// Verify header-only semantic diff of v1 -> v2 reports the safetensors delta.
	start = time.Now()
	diffRep, err := r.Diff(ctx, repo.DiffOptions{From: v1Snap, To: v2Snap})
	if err != nil {
		t.Fatalf("header-only safetensors diff: %v", err)
	}
	diffDur := time.Since(start)
	if len(diffRep.Files) != 1 || diffRep.Files[0].Adapter != "safetensors" {
		t.Fatalf("expected safetensors semantic diff, got %+v", diffRep.Files)
	}

	var heapDelta int64
	if msAfter.HeapAlloc > msBefore.HeapAlloc {
		heapDelta = int64(msAfter.HeapAlloc - msBefore.HeapAlloc)
	}

	report(t, [][3]string{
		{"checkpoint_size", fmt.Sprintf("%.1f", mb(v1Size)), "MiB"},
		{"v1_commit_seconds", fmt.Sprintf("%.3f", v1CommitDur.Seconds()), "s"},
		{"v1_push_seconds", fmt.Sprintf("%.3f", v1PushDur.Seconds()), "s"},
		{"v2_commit_seconds", fmt.Sprintf("%.3f", v2CommitDur.Seconds()), "s"},
		{"v2_push_seconds", fmt.Sprintf("%.3f", v2PushDur.Seconds()), "s"},
		{"v2_delta_pack_bytes", fmt.Sprintf("%.1f", mb(deltaPackBytes)), "MiB"},
		{"fastcdc_dedup_savings", fmt.Sprintf("%.1f", dedupSavingsPct), "%"},
		{"header_diff_seconds", fmt.Sprintf("%.4f", diffDur.Seconds()), "s"},
		{"heap_delta_v2", fmt.Sprintf("%.1f", mb(heapDelta)), "MiB"},
	})

	if deltaPackBytes > v1Size/4 {
		t.Fatalf("v2 incremental pack upload was %.1f MiB (> 25%% of %.1f MiB checkpoint); FastCDC dedup regressed", mb(deltaPackBytes), mb(v1Size))
	}
}

// treeSize sums regular file sizes under root, skipping .furl metadata.
func treeSize(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == ".furl" {
				return filepath.SkipDir
			}
			return nil
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

type countingStore struct {
	store.Store
	gets int
}

func (c *countingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	c.gets++
	return c.Store.Get(ctx, key)
}
