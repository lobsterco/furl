package repo

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

type packCountingStore struct {
	store.Store
	packBytes atomic.Int64
	packReads atomic.Int64
	failPacks atomic.Bool
}

var errInjectedPackFetch = errors.New("injected pack fetch failure")

func (c *packCountingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if strings.HasPrefix(key, "chunks/packs/") && c.failPacks.Load() {
		return nil, "", errInjectedPackFetch
	}
	rc, tag, err := c.Store.Get(ctx, key)
	if err != nil {
		return nil, "", err
	}
	if strings.HasPrefix(key, "chunks/packs/") {
		c.packReads.Add(1)
		return &countingReader{ReadCloser: rc, counter: &c.packBytes}, tag, nil
	}
	return rc, tag, nil
}

func (c *packCountingStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if strings.HasPrefix(key, "chunks/packs/") && c.failPacks.Load() {
		return nil, errInjectedPackFetch
	}
	rc, err := c.Store.GetRange(ctx, key, offset, length)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(key, "chunks/packs/") {
		c.packReads.Add(1)
		return &countingReader{ReadCloser: rc, counter: &c.packBytes}, nil
	}
	return rc, nil
}

type countingReader struct {
	io.ReadCloser
	counter *atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.counter.Add(int64(n))
	}
	return n, err
}

func deterministicNoise(seed int64, size int) []byte {
	rng := rand.New(rand.NewSource(seed))
	buf := make([]byte, size)
	_, _ = rng.Read(buf)
	return buf
}

func buildBigSafetensors(seed int64, payloadBytes int, v2 bool) []byte {
	hdr := map[string]any{
		"__metadata__": map[string]string{"stage": "v1"},
		"w1":           map[string]any{"dtype": "BF16", "shape": []int64{1024, 1024}, "data_offsets": []int64{0, int64(payloadBytes)}},
	}
	if v2 {
		hdr["__metadata__"] = map[string]string{"stage": "v2"}
		hdr["w1"] = map[string]any{"dtype": "F8_E4M3", "shape": []int64{1024, 2048}, "data_offsets": []int64{0, int64(payloadBytes)}}
		hdr["norm.bias"] = map[string]any{"dtype": "BF16", "shape": []int64{2048}, "data_offsets": []int64{0, 64}}
	}
	hdrBytes, _ := json.Marshal(hdr)
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint64(len(hdrBytes)))
	buf.Write(hdrBytes)
	buf.Write(deterministicNoise(seed, payloadBytes))
	return buf.Bytes()
}

func buildBigNPY(seed int64, payloadBytes int, descr, shape string) []byte {
	dict := "{'descr': '" + descr + "', 'fortran_order': False, 'shape': " + shape + ", }\n"
	var buf bytes.Buffer
	buf.Write([]byte("\x93NUMPY\x01\x00"))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(dict)))
	buf.WriteString(dict)
	buf.Write(deterministicNoise(seed, payloadBytes))
	return buf.Bytes()
}

// TestRemoteRefResolutionEverywhere verifies `remote/<branch>` works uniformly
// across diff, restore, ls, fork, verify, and error paths over a real remote
// (RustFS or FURL_TEST_STORE_URI).
func TestRemoteRefResolutionEverywhere(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	// Alice initializes and pushes v1.
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "src/app.py", []byte("version = 1\n"))
	mustCommit(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Bob clones v1.
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	// Alice commits and pushes v2 (so Bob's local main != remote/main).
	writeFile(t, aliceDir, "src/app.py", []byte("version = 2\nfeature = True\n"))
	writeFile(t, aliceDir, "src/remote_only.py", []byte("remote = 1\n"))
	mustCommit(t, alice, "v2")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. `furl diff HEAD remote/main` sees Alice's v2 changes cleanly.
	rep, err := bob.Diff(ctx, DiffOptions{From: "HEAD", To: "remote/main"})
	if err != nil {
		t.Fatalf("diff HEAD remote/main: %v", err)
	}
	if len(rep.Files) != 2 {
		t.Fatalf("expected 2 changed files vs remote/main, got %+v", rep.Files)
	}

	// 2. `furl diff remote/main` (working tree vs remote/main) also works.
	repWT, err := bob.Diff(ctx, DiffOptions{From: "remote/main"})
	if err != nil || len(repWT.Files) != 2 {
		t.Fatalf("diff remote/main vs worktree = %+v err=%v", repWT, err)
	}

	// 3. `furl ls --ref remote/main` lists src/remote_only.py.
	files, err := bob.ListFiles(ctx, "remote/main", "src")
	if err != nil {
		t.Fatalf("ListFiles remote/main: %v", err)
	}
	foundRemoteOnly := false
	for _, f := range files {
		if f.Path == "src/remote_only.py" {
			foundRemoteOnly = true
		}
	}
	if !foundRemoteOnly {
		t.Fatalf("remote/main listing missing src/remote_only.py: %+v", files)
	}

	// 4. `furl restore --from remote/main src/app.py` cherry-picks without pulling or merge-linking.
	if n, err := bob.Restore(ctx, "remote/main", []string{"src/app.py"}); err != nil || n != 1 {
		t.Fatalf("restore --from remote/main: n=%d err=%v", n, err)
	}
	gotApp, _ := os.ReadFile(filepath.Join(bobDir, "src/app.py"))
	if string(gotApp) != "version = 2\nfeature = True\n" {
		t.Fatalf("restored src/app.py = %q", gotApp)
	}

	// 5. `furl branch new from-remote --from remote/main` starts at v2.
	forkDir, err := bob.NewWorktree(ctx, "from-remote", "remote/main", view.FullSpec())
	if err != nil {
		t.Fatalf("fork --from remote/main: %v", err)
	}
	if _, err := os.Stat(filepath.Join(forkDir, "src/remote_only.py")); err != nil {
		t.Fatalf("fork from remote/main missing src/remote_only.py: %v", err)
	}

	// 6. `furl verify remote/main` resolves without error.
	vr, err := bob.Verify(ctx, "remote/main")
	if err != nil || vr.Message != "v2" {
		t.Fatalf("verify remote/main = %+v err=%v", vr, err)
	}

	// 7. Missing remote branch & no-remote repo return clear errors.
	if _, err := bob.ResolveRef(ctx, "remote/nonexistent"); err == nil {
		t.Fatal("expected error for remote/nonexistent")
	}
	localOnly, err := Init(t.TempDir(), "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer localOnly.Close()
	if _, err := localOnly.ResolveRef(ctx, "remote/main"); err == nil || !strings.Contains(err.Error(), "no remote") {
		t.Fatalf("expected no remote error, got %v", err)
	}
}

// TestRemoteDiffHeaderOnlyAndSizeGuard verifies BOTH:
//  1. Multi-chunk remote `.safetensors` and `.npy` blobs diff semantically by
//     fetching ONLY their leading header chunk(s) (< 15% of total blob bytes),
//     bypassing the remote size guard cleanly.
//  2. Arbitrary large unmaterialized remote blobs exceeding MaxRemoteBytes are
//     skipped with ZERO pack bytes downloaded unless DownloadRemote (--download)
//     is explicitly set.
func TestRemoteDiffHeaderOnlyAndSizeGuard(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	// Seed default.view so Bob only materializes src/** and keeps weights/** & blobs/** remote!
	writeFile(t, aliceDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, aliceDir, "src/train.py", []byte("v = 1\n"))
	const blobSize = 3 << 20 // 3 MiB incompressible -> ~12 FastCDC chunks each!
	writeFile(t, aliceDir, "weights/model.safetensors", buildBigSafetensors(101, blobSize, false))
	writeFile(t, aliceDir, "weights/emb.npy", buildBigNPY(102, blobSize, "<f4", "(1024, 768)"))
	writeFile(t, aliceDir, "blobs/raw.bin", deterministicNoise(103, blobSize))
	mustCommit(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Bob clones sparsely (only src/** on disk; weights/** & blobs/** are [remote]).
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.ViewSpec{}, p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	// Alice commits & pushes v2 with updated safetensors, npy, and raw.bin.
	writeFile(t, aliceDir, "weights/model.safetensors", buildBigSafetensors(201, blobSize, true))
	writeFile(t, aliceDir, "weights/emb.npy", buildBigNPY(202, blobSize, "<f2", "(2048, 1024)"))
	writeFile(t, aliceDir, "blobs/raw.bin", deterministicNoise(203, blobSize+1024))
	mustCommit(t, alice, "v2")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Attach byte-counting wrapper around Bob's remote store.
	counter := &packCountingStore{Store: bob.Remote}
	bob.Remote = counter
	bob.Content.remote = counter

	// 1. Diff ONLY blobs/raw.bin with 512 KiB guard -> ZERO pack bytes downloaded!
	repGuard, err := bob.Diff(ctx, DiffOptions{
		From:           "HEAD",
		To:             "remote/main",
		Paths:          []string{"blobs/raw.bin"},
		MaxRemoteBytes: 512 << 10,
	})
	if err != nil {
		t.Fatalf("guarded diff: %v", err)
	}
	if len(repGuard.Files) != 1 || repGuard.Files[0].Adapter != "stat" || !strings.Contains(repGuard.Files[0].Summary, "--download") {
		t.Fatalf("expected guarded stat diff, got %+v", repGuard.Files)
	}
	if got := counter.packBytes.Load(); got != 0 {
		t.Fatalf("guarded remote diff downloaded %d pack bytes, want 0", got)
	}

	// 2. Diff blobs/raw.bin WITH DownloadRemote=true -> downloads and runs BinaryAdapter!
	repFull, err := bob.Diff(ctx, DiffOptions{
		From:           "HEAD",
		To:             "remote/main",
		Paths:          []string{"blobs/raw.bin"},
		MaxRemoteBytes: 512 << 10,
		DownloadRemote: true,
	})
	if err != nil {
		t.Fatalf("download diff: %v", err)
	}
	if len(repFull.Files) != 1 || repFull.Files[0].Adapter != "binary" {
		t.Fatalf("expected full binary diff with --download, got %+v", repFull.Files)
	}
	if counter.packBytes.Load() < blobSize {
		t.Fatalf("expected --download to fetch full blob bytes, got %d", counter.packBytes.Load())
	}

	// 3. Reset counter and diff weights/ (6 MiB safetensors + 6 MiB npy = 12 MiB total!)
	//    with a strict 512 KiB guard: header-only prefix fetches ONLY chunk[0] of each!
	counter.packBytes.Store(0)
	counter.packReads.Store(0)
	repWeights, err := bob.Diff(ctx, DiffOptions{
		From:           "HEAD",
		To:             "remote/main",
		Paths:          []string{"weights"},
		MaxRemoteBytes: 512 << 10,
	})
	if err != nil {
		t.Fatalf("header-only weights diff: %v", err)
	}
	if len(repWeights.Files) != 2 {
		t.Fatalf("expected 2 weight diffs, got %+v", repWeights.Files)
	}
	byPath := map[string]string{}
	byAdapter := map[string]string{}
	for _, f := range repWeights.Files {
		byPath[f.Path] = f.Summary
		byAdapter[f.Path] = f.Adapter
	}
	if byAdapter["weights/model.safetensors"] != "safetensors" || !strings.Contains(byPath["weights/model.safetensors"], "+1 -0 ~1") {
		t.Fatalf("safetensors header-only diff = (%s, %q)", byAdapter["weights/model.safetensors"], byPath["weights/model.safetensors"])
	}
	if byAdapter["weights/emb.npy"] != "npy" || !strings.Contains(byPath["weights/emb.npy"], "<f4 [1024, 768] → <f2 [2048, 1024]") {
		t.Fatalf("npy header-only diff = (%s, %q)", byAdapter["weights/emb.npy"], byPath["weights/emb.npy"])
	}
	// Total payload across old+new safetensors + old+new npy is 12 MiB; header-only
	// prefix fetches only 4 single chunks (~1–2 MiB max, well under 4 MiB)!
	readBytes := counter.packBytes.Load()
	if readBytes == 0 || readBytes > 4<<20 {
		t.Fatalf("header-only diff read %d pack bytes (expected >0 and << 12 MiB)", readBytes)
	}
	t.Logf("header-only diff of 12 MiB remote weights read only %.1f KiB across %d pack range reads!", float64(readBytes)/1024, counter.packReads.Load())

	// 4. Corrupt multi-chunk .safetensors (plausible 8-byte header len, invalid JSON)
	//    must fall back to binary reporting the TRUE manifest size (not truncated prefix size).
	var corruptST bytes.Buffer
	_ = binary.Write(&corruptST, binary.LittleEndian, uint64(64))
	corruptST.Write(bytes.Repeat([]byte("!"), 64))
	corruptST.Write(deterministicNoise(303, blobSize))
	corruptSize := int64(corruptST.Len())
	writeFile(t, aliceDir, "weights/corrupt.safetensors", corruptST.Bytes())
	mustCommit(t, alice, "v3 corrupt st")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	repCorrupt, err := bob.Diff(ctx, DiffOptions{
		From:           "HEAD",
		To:             "remote/main",
		Paths:          []string{"weights/corrupt.safetensors"},
		MaxRemoteBytes: 512 << 10,
	})
	if err != nil {
		t.Fatalf("corrupt safetensors diff: %v", err)
	}
	if len(repCorrupt.Files) != 1 || repCorrupt.Files[0].Adapter != "binary" {
		t.Fatalf("expected binary fallback for corrupt safetensors, got %+v", repCorrupt.Files)
	}
	if gotAfter, _ := repCorrupt.Files[0].Stats["bytes_after"].(int64); gotAfter != corruptSize {
		t.Fatalf("corrupt safetensors fallback reported bytes_after=%d, want true manifest size %d", gotAfter, corruptSize)
	}
	if len(repCorrupt.Files[0].Sections) != 1 || len(repCorrupt.Files[0].Sections[0].Items) != 1 || repCorrupt.Files[0].Sections[0].Items[0].Value != fmt.Sprint(corruptSize) {
		t.Fatalf("corrupt safetensors fallback sections reported truncated size: %+v", repCorrupt.Files[0].Sections)
	}

	// 5. Real pack fetch failure during writeHeaderPrefix on a fresh uncached
	//    multi-chunk .safetensors file (> MaxRemoteBytes) must propagate the
	//    error rather than silently falling through to remoteStatDiff.
	writeFile(t, aliceDir, "weights/uncached.safetensors", buildBigSafetensors(404, blobSize, true))
	mustCommit(t, alice, "v4 uncached st")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	counter.failPacks.Store(true)
	defer counter.failPacks.Store(false)
	_, err = bob.Diff(ctx, DiffOptions{
		From:           "HEAD",
		To:             "remote/main",
		Paths:          []string{"weights/uncached.safetensors"},
		MaxRemoteBytes: 512 << 10,
	})
	if !errors.Is(err, errInjectedPackFetch) {
		t.Fatalf("expected errInjectedPackFetch to propagate from writeHeaderPrefix, got %v", err)
	}
}

// Regression: local blobs in a repo that also has a remote must be classified
// as locally available (chunks live under local-store/chunks/packs/), so a
// large local change diffs normally instead of falling into the remote-stat
// size guard.
func TestDiffLocalBlobsWithRemoteUsesLocalPacks(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	payload := deterministicNoise(9876, 128<<10)
	writeFile(t, dir, "weights/blob.bin", payload)
	s1 := mustCommit(t, r, "v1")
	writeFile(t, dir, "weights/blob.bin", append(append([]byte(nil), payload...), []byte("changed-tail\n")...))
	s2 := mustCommit(t, r, "v2")

	counter := &packCountingStore{Store: r.Remote}
	r.Remote = counter
	r.Content.remote = counter

	rep, err := r.Diff(ctx, DiffOptions{
		From:           s1,
		To:             s2,
		MaxRemoteBytes: 1024,
	})
	if err != nil {
		t.Fatalf("Diff local large blob: %v", err)
	}
	if len(rep.Files) != 1 {
		t.Fatalf("expected 1 diff, got %+v", rep.Files)
	}
	if rep.Files[0].Adapter == "stat" {
		t.Fatalf("local blob misclassified as remote: %+v", rep.Files[0])
	}
	if got := counter.packBytes.Load(); got != 0 {
		t.Fatalf("local diff fetched %d remote pack bytes, want 0", got)
	}
}
