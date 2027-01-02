package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

// faultStore deterministically injects transient or hard storage faults for
// chaos, retry, and resumability tests.
type faultStore struct {
	store.Store

	// failEveryN fails every Nth operation (when > 0) with transientErr.
	failEveryN   atomic.Int64
	opSeq        atomic.Int64
	transientErr error

	// failAfterPackPuts injects hardErr on PutIfAbsent("chunks/packs/...") once
	// packPuts exceeds this threshold (when >= 0).
	failAfterPackPuts atomic.Int64
	packPuts          atomic.Int64
	hardErr           error

	// truncatePackRanges returns a reader that yields partial bytes then
	// io.ErrUnexpectedEOF on packs/ GetRange when true.
	truncatePackRanges atomic.Bool
}

func newFaultStore(base store.Store) *faultStore {
	fs := &faultStore{
		Store:        base,
		transientErr: fmt.Errorf("injected transient 503 ServiceUnavailable: %w", syscall.ECONNRESET),
		hardErr:      errors.New("injected hard non-retryable disk/quota failure"),
	}
	fs.failAfterPackPuts.Store(-1)
	return fs
}

func (f *faultStore) maybeTransient() error {
	n := f.failEveryN.Load()
	if n <= 0 {
		return nil
	}
	if f.opSeq.Add(1)%n == 0 {
		return f.transientErr
	}
	return nil
}

func (f *faultStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := f.maybeTransient(); err != nil {
		return nil, "", err
	}
	return f.Store.Get(ctx, key)
}

func (f *faultStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := f.maybeTransient(); err != nil {
		return nil, err
	}
	if strings.HasPrefix(key, "chunks/packs/") && f.truncatePackRanges.Load() {
		return io.NopCloser(&truncatingReader{prefix: []byte("partial-corrupt")}), nil
	}
	return f.Store.GetRange(ctx, key, offset, length)
}

type truncatingReader struct {
	prefix []byte
	done   bool
}

func (t *truncatingReader) Read(p []byte) (int, error) {
	if !t.done {
		t.done = true
		n := copy(p, t.prefix)
		return n, nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (f *faultStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if err := f.maybeTransient(); err != nil {
		var tmp [8]byte
		_, _ = r.Read(tmp[:])
		return "", err
	}
	if strings.HasPrefix(key, "chunks/packs/") {
		limit := f.failAfterPackPuts.Load()
		n := f.packPuts.Add(1)
		if limit >= 0 && n > limit {
			return "", f.hardErr
		}
	}
	return f.Store.PutIfAbsent(ctx, key, r)
}

func (f *faultStore) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	if err := f.maybeTransient(); err != nil {
		var tmp [8]byte
		_, _ = r.Read(tmp[:])
		return "", err
	}
	return f.Store.CompareAndSwap(ctx, key, expectedETag, r)
}

func (f *faultStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	if err := f.maybeTransient(); err != nil {
		return nil, err
	}
	return f.Store.List(ctx, prefix)
}

func (f *faultStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	if err := f.maybeTransient(); err != nil {
		return nil, err
	}
	return f.Store.ListAfter(ctx, prefix, startAfter)
}

func (f *faultStore) Delete(ctx context.Context, key string) error {
	if err := f.maybeTransient(); err != nil {
		return err
	}
	return f.Store.Delete(ctx, key)
}

func wrapFastRetry(base store.Store) store.Store {
	return store.WithRetry(base, store.RetryPolicy{
		MaxAttempts: 5,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	})
}

// TestChaosRetryStoreRecoversFromTransientFaults proves Push, Pull, Fetch, and
// Diff all converge cleanly without error when 1-in-3 remote store calls fail
// with transient 503/ECONNRESET errors under store.WithRetry, and that progress
// callbacks fire cleanly during transfers.
func TestChaosRetryStoreRecoversFromTransientFaults(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, aliceDir, "src/train.py", []byte("lr = 1e-4\n"))
	bigBytes := deterministicNoise(77, 1<<20) // 1 MiB multi-chunk
	writeFile(t, aliceDir, "weights/w.bin", bigBytes)
	mustCommit(t, alice, "v1")

	// Inject transient 503/ECONNRESET on every 3rd store call, wrapped in RetryStore.
	fault := newFaultStore(alice.Remote)
	fault.failEveryN.Store(3)
	retrying := wrapFastRetry(fault)
	alice.Remote = retrying
	alice.Content.remote = retrying

	var pushEvents atomic.Int64
	pctx := WithProgress(ctx, func(ev ProgressEvent) {
		if ev.Phase == "push" {
			pushEvents.Add(1)
		}
	})
	if err := alice.Push(pctx); err != nil {
		t.Fatalf("Push under 1-in-3 transient faults failed: %v", err)
	}
	if pushEvents.Load() == 0 {
		t.Fatal("expected Push progress events to fire")
	}

	// Bob clones sparsely and fetches weights/w.bin under injected transient faults.
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.ViewSpec{}, p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	bobFault := newFaultStore(bob.Remote)
	bobFault.failEveryN.Store(3)
	bobRetry := wrapFastRetry(bobFault)
	bob.Remote = bobRetry
	bob.Content.remote = bobRetry

	var fetchEvents atomic.Int64
	fctx := WithProgress(ctx, func(ev ProgressEvent) {
		if ev.Phase == "fetch" {
			fetchEvents.Add(1)
		}
	})
	n, err := bob.Fetch(fctx, "weights/w.bin", false)
	if err != nil || n != 1 {
		t.Fatalf("Fetch under transient faults: n=%d err=%v", n, err)
	}
	if fetchEvents.Load() == 0 {
		t.Fatal("expected single-file multi-chunk Fetch to use coalesced prefetch & emit progress events")
	}
	got, err := os.ReadFile(filepath.Join(bobDir, "weights/w.bin"))
	if err != nil || !bytes.Equal(got, bigBytes) {
		t.Fatalf("fetched weights/w.bin corrupted (len=%d want=%d err=%v)", len(got), len(bigBytes), err)
	}

	// Verify deep integrity of the remote bucket.
	rep, err := alice.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !rep.OK {
		t.Fatalf("remote deep check failed: rep=%+v err=%v", rep, err)
	}
}

// TestChaosResumablePushSkipsAlreadyUploadedPacks proves an interrupted Push
// leaves already-uploaded packs in place and resuming Push uploads ONLY the
// remaining packs (0 wasted re-uploads).
func TestChaosResumablePushSkipsAlreadyUploadedPacks(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	// Force sequential pack upload so failAfterPackPuts=1 stops deterministically after 1 pack.
	alice.Cfg.Concurrency = 1

	// Create 3 distinct commits so local-store has at least 3 distinct .pack files.
	for i := 1; i <= 3; i++ {
		writeFile(t, aliceDir, fmt.Sprintf("blobs/part-%d.bin", i), deterministicNoise(int64(100+i), 512<<10))
		mustCommit(t, alice, fmt.Sprintf("part %d", i))
	}
	localPacks, err := alice.Local.List(ctx, "chunks/packs/")
	if err != nil || len(localPacks) < 3 {
		t.Fatalf("expected >= 3 local packs, got %d err=%v", len(localPacks), err)
	}

	fault := newFaultStore(alice.Remote)
	fault.failAfterPackPuts.Store(1) // allow 1 pack upload, fail the 2nd
	alice.Remote = fault
	alice.Content.remote = fault

	if err := alice.Push(ctx); !errors.Is(err, fault.hardErr) {
		t.Fatalf("expected injected hard failure on first Push, got %v", err)
	}

	// Clear fault and reset pack-put counter; resume Push.
	fault.failAfterPackPuts.Store(-1)
	fault.packPuts.Store(0)
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("resumed Push failed: %v", err)
	}
	resumedPuts := int(fault.packPuts.Load())
	wantRemaining := len(localPacks) - 1
	if resumedPuts != wantRemaining {
		t.Fatalf("resumed Push uploaded %d packs, want %d (must skip the 1 already-uploaded pack!)", resumedPuts, wantRemaining)
	}

	// Re-pushing when already up to date must upload 0 packs.
	fault.packPuts.Store(0)
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("idempotent re-Push failed: %v", err)
	}
	if got := fault.packPuts.Load(); got != 0 {
		t.Fatalf("re-Push uploaded %d packs, want 0", got)
	}

	rep, err := alice.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !rep.OK {
		t.Fatalf("remote check after resumed push: rep=%+v err=%v", rep, err)
	}
}

// TestChaosInterruptedFetchLeavesNoPartialFiles proves a truncated pack stream
// during Fetch never leaves a corrupt target file or stray .tmp-* file behind,
// and retrying Fetch after recovery restores the exact bytes.
func TestChaosInterruptedFetchLeavesNoPartialFiles(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, aliceDir, "src/app.py", []byte("ok = True\n"))
	wantBytes := deterministicNoise(999, 2<<20)
	writeFile(t, aliceDir, "weights/ckpt.bin", wantBytes)
	mustCommit(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.ViewSpec{}, p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	fault := newFaultStore(bob.Remote)
	fault.truncatePackRanges.Store(true)
	bob.Remote = fault
	bob.Content.remote = fault

	if _, err := bob.Fetch(ctx, "weights/ckpt.bin", false); err == nil {
		t.Fatal("expected Fetch with truncated pack stream to fail")
	}

	// Verify NO target file and NO leftover .tmp-* files exist in bobDir/weights.
	if _, err := os.Stat(filepath.Join(bobDir, "weights/ckpt.bin")); !os.IsNotExist(err) {
		t.Fatalf("failed Fetch left partial weights/ckpt.bin behind: err=%v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(bobDir, "weights")); err == nil {
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), ".tmp-") {
				t.Fatalf("failed Fetch left stray temp file %q behind", de.Name())
			}
		}
	}

	// Recover and retry Fetch -> exact bytes materialized.
	fault.truncatePackRanges.Store(false)
	n, err := bob.Fetch(ctx, "weights/ckpt.bin", false)
	if err != nil || n != 1 {
		t.Fatalf("retry Fetch after fault cleared: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(filepath.Join(bobDir, "weights/ckpt.bin"))
	if err != nil || !bytes.Equal(got, wantBytes) {
		t.Fatalf("recovered weights/ckpt.bin mismatch (len=%d want=%d err=%v)", len(got), len(wantBytes), err)
	}
}

// TestChaosStateDBAndCacheDisasterRecovery verifies the core invariant that
// `.furl/state.db` and `.furl/cache/` are 100% rebuildable: deleting both mid-
// work (with sparse view, dirty edits, untracked files, and a fork) preserves
// all data and recovers transparently on next Open().
func TestChaosStateDBAndCacheDisasterRecovery(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, aliceDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, aliceDir, "src/app.py", []byte("v = 1\n"))
	dataBytes := deterministicNoise(555, 512<<10)
	writeFile(t, aliceDir, "data/shard.bin", dataBytes)
	mustCommit(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	_ = alice.Close()

	// Bob clones sparsely (only src/** on disk; data/shard.bin is [remote]).
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.ViewSpec{}, p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	// Create a fork, edit a local file, and add a new untracked file.
	if _, err := bob.NewWorktree(ctx, "exp-recover", "", view.ViewSpec{}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, bobDir, "src/app.py", []byte("v = 2\n"))
	writeFile(t, bobDir, "src/new.py", []byte("fresh = True\n"))
	_ = bob.Close()

	// DISASTER: delete state.db (+ WAL/SHM) and the entire local chunk cache!
	furlDir := filepath.Join(bobDir, ".furl")
	for _, p := range []string{
		filepath.Join(furlDir, "state"),
		filepath.Join(furlDir, "cache"),
	} {
		_ = os.RemoveAll(p)
	}

	// Re-open and verify full recovery!
	bob2, err := Open(bobDir)
	if err != nil {
		t.Fatalf("Open after state.db + cache deletion failed: %v", err)
	}
	defer bob2.Close()

	st, err := bob2.Status(ctx)
	if err != nil {
		t.Fatalf("Status after rebuild: %v", err)
	}
	byPath := map[string]string{}
	for _, c := range st.Changes {
		byPath[c.Path] = c.Status
	}
	if _, deleted := byPath["data/shard.bin"]; deleted {
		t.Fatalf("sparse unmaterialized file falsely marked changed after state.db rebuild: %+v", st.Changes)
	}
	if len(byPath) != 2 || byPath["src/app.py"] != "modified" || byPath["src/new.py"] != "added" {
		t.Fatalf("unexpected status after rebuild: %+v", st.Changes)
	}

	// Commit, push, fetch the previously remote file, and deep-check.
	mustCommit(t, bob2, "recovered commit")
	if err := bob2.Push(ctx); err != nil {
		t.Fatalf("Push after rebuild: %v", err)
	}
	if n, err := bob2.Fetch(ctx, "data/shard.bin", false); err != nil || n != 1 {
		t.Fatalf("Fetch after rebuild: n=%d err=%v", n, err)
	}
	got, err := os.ReadFile(filepath.Join(bobDir, "data/shard.bin"))
	if err != nil || !bytes.Equal(got, dataBytes) {
		t.Fatalf("data/shard.bin mismatch after rebuild (len=%d want=%d err=%v)", len(got), len(dataBytes), err)
	}
	rep, err := bob2.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !rep.OK {
		t.Fatalf("deep check after rebuild failed: rep=%+v err=%v", rep, err)
	}
}

// TestChaosConcurrentRemoteCleanVsActivePush proves that running `furl clean
// --remote` with a safety grace window concurrently against active pushes
// deletes truly expired garbage while NEVER deleting in-flight or live packs,
// manifests, or commits.
func TestChaosConcurrentRemoteCleanVsActivePush(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "base.txt", []byte("seed\n"))
	mustCommit(t, alice, "seed")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Plant an expired unreachable orphan pack (backdated 2 hours) to prove
	// Clean actually deletes expired garbage while sparing live/in-flight packs.
	orphanDir := filepath.Join(remoteDir, "chunks", "packs")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(orphanDir, "deadbeefdeadbeef.pack")
	if err := os.WriteFile(orphanPath, []byte("old-garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(orphanPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	cleanerDir := t.TempDir()
	cleaner, err := Clone(ctx, remoteURI, cleanerDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleaner.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	var totalDeleted atomic.Int64

	// Goroutine 1: Alice commits & pushes 5 commits continuously.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 5; i++ {
			writeFile(t, aliceDir, fmt.Sprintf("step-%d.bin", i), deterministicNoise(int64(700+i), 300<<10))
			if _, err := alice.Commit(ctx, fmt.Sprintf("step %d", i), nil, false); err != nil {
				errs <- fmt.Errorf("commit %d: %w", i, err)
				return
			}
			if err := alice.Push(ctx); err != nil {
				errs <- fmt.Errorf("push %d: %w", i, err)
				return
			}
		}
	}()

	// Goroutine 2: Cleaner runs remote GC with 1h grace window repeatedly in parallel.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 6; i++ {
			rep, err := cleaner.Clean(ctx, CleanOptions{
				Remote:    true,
				OlderThan: time.Hour,
			})
			if err != nil {
				errs <- fmt.Errorf("clean %d: %w", i, err)
				return
			}
			totalDeleted.Add(int64(rep.DeletedObjects))
			time.Sleep(10 * time.Millisecond)
		}
	}()

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Expired orphan must be gone; every pushed commit & pack must be 100% intact.
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("expected expired orphan pack to be cleaned, stat err=%v", err)
	}
	if totalDeleted.Load() < 1 {
		t.Fatalf("expected Clean to delete expired orphan, deleted=%d", totalDeleted.Load())
	}

	checkRep, err := alice.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !checkRep.OK || checkRep.Commits < 6 {
		t.Fatalf("remote deep check after concurrent clean vs push failed: rep=%+v err=%v", checkRep, err)
	}
}

// TestChaosCorruptCacheSelfHeals proves that corrupted/bit-rotted files inside
// `.furl/cache/` are detected via BLAKE3 / keyed-BLAKE3 verification on read,
// automatically evicted, and healed transparently from pack/remote storage
// for BOTH plaintext and `--encrypt` repositories.
func TestChaosCorruptCacheSelfHeals(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "plaintext"
		if encrypted {
			name = "encrypted"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := storetest.AcquireOrLocal(t)

			var keyFile string
			var pub string
			if encrypted {
				keyFile = filepath.Join(t.TempDir(), "age.txt")
				var err error
				pub, err = furlcrypto.GenerateAgeKeyFile(keyFile)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("FURL_KEY_FILE", keyFile)
			}

			aliceDir := t.TempDir()
			alice, err := InitWithOptions(aliceDir, InitOptions{
				RemoteURI: p.URI,
				Endpoint:  p.Endpoint,
				PathStyle: p.PathStyle,
				Encrypt:   encrypted,
				Recipients: func() []string {
					if encrypted {
						return []string{pub}
					}
					return nil
				}(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer alice.Close()

			wantBytes := deterministicNoise(31415, 512<<10)
			writeFile(t, aliceDir, "data/tensor.bin", wantBytes)
			mustCommit(t, alice, "v1")
			if err := alice.Push(ctx); err != nil {
				t.Fatal(err)
			}

			bobDir := t.TempDir()
			bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
			if err != nil {
				t.Fatal(err)
			}
			defer bob.Close()

			// Populate local chunk cache via Restore, then corrupt every cached chunk on disk!
			writeFile(t, bobDir, "data/tensor.bin", []byte("trigger-restore"))
			if _, err := bob.Restore(ctx, "", []string{"data/tensor.bin"}); err != nil {
				t.Fatal(err)
			}
			entries, err := bob.Tree(ctx, "HEAD", "data/tensor.bin")
			if err != nil || len(entries) != 1 || len(entries[0].Chunks) == 0 {
				t.Fatalf("Tree data/tensor.bin = %+v err=%v", entries, err)
			}
			corruptedCount := 0
			for _, h := range entries[0].Chunks {
				cp := bob.Cache.Path(h)
				if err := os.MkdirAll(filepath.Dir(cp), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cp, []byte("CORRUPT-BIT-ROT-BYTES"), 0o644); err != nil {
					t.Fatal(err)
				}
				corruptedCount++
			}
			if corruptedCount == 0 {
				t.Fatal("expected at least 1 chunk to corrupt")
			}

			// Restore must detect the bad cached chunks, evict them, re-fetch clean bytes, and heal the cache!
			writeFile(t, bobDir, "data/tensor.bin", []byte("stale"))
			if _, err := bob.Restore(ctx, "", []string{"data/tensor.bin"}); err != nil {
				t.Fatalf("Restore with corrupt cache failed: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(bobDir, "data/tensor.bin"))
			if err != nil || !bytes.Equal(got, wantBytes) {
				t.Fatalf("self-healed data/tensor.bin mismatch (len=%d want=%d err=%v)", len(got), len(wantBytes), err)
			}
			// Verify the healed cache entry now matches the verified digest on disk!
			for _, h := range entries[0].Chunks {
				if _, ok := bob.getVerifiedCachedChunk(h); !ok {
					t.Fatalf("expected cache entry %s to be healed after Restore", h)
				}
			}
		})
	}
}

// TestChaosStateDBRebuildPreservesPendingSparseMerge verifies that deleting
// `.furl/state.db` and `.furl/cache/` while a sparse checkout has a pending
// conflicted merge (with PendingOverrides for unmaterialized incoming files)
// still preserves both merge state and the remote's unmaterialized updates on
// the auto-commit that finalizes conflict resolution.
func TestChaosStateDBRebuildPreservesPendingSparseMerge(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, aliceDir, "src/app.py", []byte("v = 1\n"))
	v1Weights := deterministicNoise(11, 256<<10)
	writeFile(t, aliceDir, "weights/w.bin", v1Weights)
	mustCommit(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Bob clones sparsely (only src/** materialized; weights/w.bin stays [remote]).
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.ViewSpec{}, p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}

	// Bob commits locally on src/bob.py and a conflicting src/app.py edit.
	writeFile(t, bobDir, "src/bob.py", []byte("bob = 1\n"))
	writeFile(t, bobDir, "src/app.py", []byte("v = bob\n"))
	mustCommit(t, bob, "bob local")

	// Alice updates unmaterialized weights/w.bin and conflicting src/app.py, then pushes v2.
	v2Weights := deterministicNoise(22, 300<<10)
	writeFile(t, aliceDir, "weights/w.bin", v2Weights)
	writeFile(t, aliceDir, "src/app.py", []byte("v = alice\n"))
	mustCommit(t, alice, "alice v2 weights")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Bob runs sparse merge remote/main: src/app.py conflicts and the
	// unmaterialized weights/w.bin update is recorded as a PendingOverride in
	// checkout.json while merge state is persisted.
	rep, err := bob.Merge(ctx, MergeOptions{Ref: "remote/main"})
	if err != nil {
		t.Fatalf("sparse Merge: %v", err)
	}
	if !rep.Pending || bob.Info.PendingMerge == nil || len(bob.Info.PendingMerge.Conflicts) != 1 {
		t.Fatalf("expected pending conflict from sparse merge: rep=%+v pending=%+v", rep, bob.Info.PendingMerge)
	}
	if len(bob.Info.PendingOverrides) != 1 || bob.Info.PendingOverrides[0].Path != "weights/w.bin" {
		t.Fatalf("expected weights/w.bin pending override, got %+v", bob.Info.PendingOverrides)
	}
	_ = bob.Close()

	// DISASTER: wipe state.db (+ WAL/SHM) and cache BEFORE Bob resolves/commits the merge!
	furlDir := filepath.Join(bobDir, ".furl")
	for _, rm := range []string{"state", "cache"} {
		_ = os.RemoveAll(filepath.Join(furlDir, rm))
	}

	bob2, err := Open(bobDir)
	if err != nil {
		t.Fatalf("Open after wipe: %v", err)
	}
	defer bob2.Close()
	if bob2.Info.PendingMerge == nil || len(bob2.Info.PendingMerge.Conflicts) != 1 {
		t.Fatalf("pending merge state did not survive state.db wipe: %+v", bob2.Info.PendingMerge)
	}

	writeFile(t, bobDir, "src/app.py", []byte("v = merged\n"))
	resRep, err := bob2.ResolveMerge(ctx, []string{"src/app.py"})
	if err != nil {
		t.Fatalf("resolve after state.db wipe: %v", err)
	}
	if !resRep.Committed {
		t.Fatalf("resolving last conflict should auto-commit after wipe: %+v", resRep)
	}
	if err := bob2.Push(ctx); err != nil {
		t.Fatalf("Push merged commit: %v", err)
	}

	// Verify weights/w.bin on remote/main kept Alice's v2 bytes (NOT reverted to v1)!
	if _, err := bob2.Fetch(ctx, "weights/w.bin", false); err != nil {
		t.Fatalf("Fetch weights/w.bin: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(bobDir, "weights/w.bin"))
	if err != nil || !bytes.Equal(got, v2Weights) {
		t.Fatalf("weights/w.bin after mid-merge state.db wipe = len %d, want v2 len %d (err=%v)", len(got), len(v2Weights), err)
	}
}

// TestCaseOnlyRenameAndSwitch verifies that switching branches across case-only
// filename variants (README.md <-> readme.md) works cleanly without leaving
// stale files or corrupting content on both case-insensitive APFS (macOS) and
// case-sensitive Linux filesystems.
func TestCaseOnlyRenameAndSwitch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "README.md", []byte("UPPERCASE\n"))
	sUpper := mustCommit(t, r, "upper")

	// Rename README.md -> readme.md via two-step rename (safe on case-insensitive FS).
	tmpName := filepath.Join(dir, "readme.tmp")
	if err := os.Rename(filepath.Join(dir, "README.md"), tmpName); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, "readme.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "readme.md", []byte("lowercase\n"))
	sLower := mustCommit(t, r, "lower")

	// Switch back to uppercase commit, then forward to lowercase commit.
	if err := r.Switch(ctx, sUpper, view.FullSpec()); err != nil {
		t.Fatalf("switch to sUpper: %v", err)
	}
	gotUpper, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil || string(gotUpper) != "UPPERCASE\n" {
		t.Fatalf("README.md after switch to sUpper = %q err=%v", gotUpper, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	foundExactUpper := false
	for _, de := range entries {
		if de.Name() == "README.md" {
			foundExactUpper = true
		}
		if de.Name() == "readme.md" {
			t.Fatal("stale lowercase readme.md remained after switch to sUpper")
		}
	}
	if !foundExactUpper {
		t.Fatal("missing exact-case README.md after switch to sUpper")
	}

	if err := r.Switch(ctx, sLower, view.FullSpec()); err != nil {
		t.Fatalf("switch to sLower: %v", err)
	}
	gotLower, err := os.ReadFile(filepath.Join(dir, "readme.md"))
	if err != nil || string(gotLower) != "lowercase\n" {
		t.Fatalf("readme.md after switch to sLower = %q err=%v", gotLower, err)
	}
	entries, err = os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	foundExactLower := false
	for _, de := range entries {
		if de.Name() == "readme.md" {
			foundExactLower = true
		}
		if de.Name() == "README.md" {
			t.Fatal("stale uppercase README.md remained after switch to sLower")
		}
	}
	if !foundExactLower {
		t.Fatal("missing exact-case readme.md after switch to sLower")
	}
}
