package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

func deleteAccelerators(t *testing.T, ctx context.Context, st store.Store) {
	t.Helper()
	for _, prefix := range []string{"dirs/", "locs/"} {
		infos, err := st.List(ctx, prefix)
		if err != nil {
			t.Fatalf("list %s: %v", prefix, err)
		}
		for _, info := range infos {
			if err := st.Delete(ctx, info.Key); err != nil {
				t.Fatalf("delete %s: %v", info.Key, err)
			}
		}
	}
}

func TestBackfillAcceleratorsIdempotentDryRunAndSelective(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	raw := storetest.Open(t, ctx, p)
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	readme := "# Backfill Test\nReadme preview content.\n"
	writeFile(t, aliceDir, "README.md", []byte(readme))
	writeFile(t, aliceDir, "src/a.txt", []byte("alpha content\n"))
	writeFile(t, aliceDir, "src/b.txt", []byte("beta content\n"))
	snap1 := mustSnap(t, alice, "c1")
	writeFile(t, aliceDir, "src/a.txt", []byte("alpha content v2\n"))
	snap2 := mustSnap(t, alice, "c2")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	snap2Obj, err := manifest.ReadSnapshotSealed(ctx, alice.Content, snap2, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	_ = snap1

	// Simulate a pre-upgrade bucket with no accelerator sidecars.
	deleteAccelerators(t, ctx, raw)

	// Dry run must report work without writing anything.
	dry, err := alice.Backfill(ctx, BackfillOptions{Remote: true, DryRun: true})
	if err != nil {
		t.Fatalf("Backfill dry-run: %v", err)
	}
	if !dry.DryRun || dry.DirsWritten == 0 || dry.LocsWritten == 0 || dry.LogsWritten == 0 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	for _, prefix := range []string{"dirs/", "locs/", "logs/"} {
		if infos, err := raw.List(ctx, prefix); err != nil || len(infos) != 0 {
			t.Fatalf("dry-run wrote %s keys: %d err=%v", prefix, len(infos), err)
		}
	}

	// Real run writes dirs v1 + dual-write v1/v2 leaf accelerators.
	rep, err := alice.Backfill(ctx, BackfillOptions{Remote: true})
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if len(rep.Errors) != 0 {
		t.Fatalf("Backfill errors: %v", rep.Errors)
	}
	if rep.Snapshots != 1 || rep.DirsWritten == 0 || rep.LocsWritten == 0 || rep.LogsWritten == 0 {
		t.Fatalf("backfill report = %+v", rep)
	}
	logChunk, err := manifest.ReadCommitLogChunkSealed(ctx, raw, snap2, nil)
	if err != nil || len(logChunk.Entries) != 3 || logChunk.Anchor != snap2 {
		t.Fatalf("backfilled log chunk = %+v err=%v", logChunk, err)
	}
	if _, _, err := raw.Get(ctx, manifest.DirIndexKey(snap2Obj.Manifest)); err != nil {
		t.Fatalf("expected dirs sidecar on remote: %v", err)
	}
	idx, err := manifest.ReadDirIndexSealed(ctx, raw, snap2Obj.Manifest, nil)
	if err != nil {
		t.Fatalf("ReadDirIndexSealed after backfill: %v", err)
	}
	if idx.ReadmeEntry == nil || idx.ReadmeEntry.Path != "README.md" {
		t.Fatalf("backfilled dir index missing README entry: %+v", idx.ReadmeEntry)
	}
	// All leaf accelerators for the tip manifest should exist and be readable.
	root, err := manifest.LoadSealed(ctx, raw, snap2Obj.Manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	leafHashes := []string{snap2Obj.Manifest}
	if len(root.Pages) > 0 {
		leafHashes = leafHashes[:0]
		for _, p := range root.Pages {
			leafHashes = append(leafHashes, p.Hash)
		}
	}
	for _, lh := range leafHashes {
		acc, err := manifest.ReadLeafAcceleratorSealed(ctx, raw, lh, nil)
		if err != nil {
			t.Fatalf("ReadLeafAcceleratorSealed(%s): %v", lh, err)
		}
		if acc == nil || len(acc.Entries) == 0 {
			t.Fatalf("empty leaf accelerator %s", lh)
		}
		if _, _, err := raw.Get(ctx, manifest.ChunkLocsKey(lh)); err != nil {
			t.Fatalf("v1 locs sidecar for %s: %v", lh, err)
		}
	}

	// Idempotent second run: nothing written, everything reported present.
	rep2, err := alice.Backfill(ctx, BackfillOptions{Remote: true})
	if err != nil {
		t.Fatalf("second Backfill: %v", err)
	}
	if len(rep2.Errors) != 0 || rep2.DirsWritten != 0 || rep2.LocsWritten != 0 || rep2.LogsWritten != 0 || rep2.DirsPresent == 0 || rep2.LocsPresent == 0 || rep2.LogsPresent == 0 {
		t.Fatalf("idempotent backfill report = %+v", rep2)
	}

	// Selective --only: delete locs and confirm dirs-only does not recreate them.
	deleteAccelerators(t, ctx, raw)
	onlyDirs, err := alice.Backfill(ctx, BackfillOptions{Remote: true, Objects: []string{"dirs"}})
	if err != nil {
		t.Fatalf("dirs-only Backfill: %v", err)
	}
	if onlyDirs.DirsWritten == 0 || onlyDirs.LocsWritten != 0 {
		t.Fatalf("dirs-only report = %+v", onlyDirs)
	}
	if infos, err := raw.List(ctx, "locs/"); err != nil || len(infos) != 0 {
		t.Fatalf("dirs-only wrote locs keys: %d err=%v", len(infos), err)
	}
	onlyLocs, err := alice.Backfill(ctx, BackfillOptions{Remote: true, Objects: []string{"locs"}})
	if err != nil || onlyLocs.LocsWritten == 0 || onlyLocs.DirsWritten != 0 || onlyLocs.LogsWritten != 0 {
		t.Fatalf("locs-only Backfill = %+v err=%v", onlyLocs, err)
	}
	if infos, lerr := raw.List(ctx, "logs/"); lerr != nil {
		t.Fatal(lerr)
	} else {
		for _, info := range infos {
			if derr := raw.Delete(ctx, info.Key); derr != nil {
				t.Fatal(derr)
			}
		}
	}
	onlyLogs, err := alice.Backfill(ctx, BackfillOptions{Remote: true, Objects: []string{"logs"}, DryRun: true})
	if err != nil || onlyLogs.LogsWritten == 0 || onlyLogs.DirsWritten != 0 || onlyLogs.LocsWritten != 0 {
		t.Fatalf("logs-only dry-run Backfill = %+v err=%v", onlyLogs, err)
	}
	if err := ValidateBackfillObjects([]string{"bogus"}); err == nil {
		t.Fatal("expected unknown backfill target error")
	}
}

func TestBackfillLegacyAncestorsSidecar(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "a.txt", []byte("one\n"))
	s1 := mustSnap(t, r, "c1")
	writeFile(t, dir, "a.txt", []byte("two\n"))
	s2 := mustSnap(t, r, "c2")
	s2Obj, err := manifest.ReadSnapshotSealed(ctx, r.Content, s2, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Create an unreferenced legacy snapshot (no embedded Ancestors field)
	// whose parent is s1 and is included by --all-snapshots discovery.
	legacy := manifest.Snapshot{
		Version:   1,
		Parents:   []string{s1},
		Manifest:  s2Obj.Manifest,
		Author:    "Legacy <legacy@example.com>",
		Message:   "legacy snapshot",
		CreatedAt: s2Obj.CreatedAt,
	}
	legacyHash, err := manifest.WriteSnapshot(ctx, r.Local, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.ReadAncestors(ctx, r.Local, legacyHash); err == nil {
		t.Fatal("legacy snapshot unexpectedly has ancestors sidecar before backfill")
	}
	rep, err := r.Backfill(ctx, BackfillOptions{AllSnapshots: true, Objects: []string{"ancestors"}})
	if err != nil {
		t.Fatalf("Backfill ancestors: %v", err)
	}
	if len(rep.Errors) != 0 || rep.AncestorsWritten == 0 {
		t.Fatalf("ancestors backfill report = %+v", rep)
	}
	anc, err := manifest.ReadAncestors(ctx, r.Local, legacyHash)
	if err != nil {
		t.Fatalf("ReadAncestors legacy: %v", err)
	}
	if len(anc) == 0 || anc[0] != s1 {
		t.Fatalf("legacy ancestors = %v, want first parent %s", anc, s1)
	}
	_ = s2
}

func TestBackfillConcurrentRunsConflictSafe(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	raw := storetest.Open(t, ctx, p)
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	writeFile(t, aliceDir, "README.md", []byte("concurrent backfill\n"))
	writeFile(t, aliceDir, "data/a.bin", deterministicNoise(17, 128<<10))
	mustSnap(t, alice, "c1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	deleteAccelerators(t, ctx, raw)

	bob, err := Open(aliceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	start := make(chan struct{})
	run := func(r *Repo) {
		defer wg.Done()
		<-start
		rep, err := r.Backfill(ctx, BackfillOptions{Remote: true, Concurrency: 4})
		if err != nil {
			errCh <- err
			return
		}
		if len(rep.Errors) > 0 {
			errCh <- fmt.Errorf("backfill errors: %v", rep.Errors)
		}
	}
	wg.Add(2)
	go run(alice)
	go run(bob)
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Backfill: %v", err)
	}
	// The result must be readable after racing PutIfAbsent writers.
	if infos, err := raw.List(ctx, "dirs/"); err != nil || len(infos) == 0 {
		t.Fatalf("dirs after concurrent backfill = %d err=%v", len(infos), err)
	}
	if infos, err := raw.List(ctx, "locs/"); err != nil || len(infos) == 0 {
		t.Fatalf("locs after concurrent backfill = %d err=%v", len(infos), err)
	}
}

type rangeCountingRemote struct {
	store.Store
	mu         sync.Mutex
	rangeCalls int
}

func (s *rangeCountingRemote) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	s.rangeCalls++
	s.mu.Unlock()
	return s.Store.GetRange(ctx, key, off, length)
}

func (s *rangeCountingRemote) ranges() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rangeCalls
}

func TestColdCatCoalescesMultiChunkRanges(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	data := deterministicNoise(5150, 1440<<10)
	writeFile(t, aliceDir, "big.bin", data)
	mustSnap(t, alice, "big")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	bob = resetColdState(t, bob, bobDir)
	defer bob.Close()
	counter := &rangeCountingRemote{Store: bob.Remote}
	bob.Remote = counter
	bob.Content.remote = counter

	var buf bytes.Buffer
	if err := bob.Cat(ctx, "", "big.bin", &buf); err != nil {
		t.Fatalf("Cat big.bin: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("Cat bytes mismatch (%d != %d)", buf.Len(), len(data))
	}
	// 1.4 MiB with ~256 KiB chunks is ~5+ chunks; coalescing should issue far
	// fewer range GETs (typically 1 in the same pack).
	if ranges := counter.ranges(); ranges == 0 || ranges > 2 {
		t.Fatalf("coalesced Cat range calls = %d, want 1-2", ranges)
	}
}

func TestPullUpToDateSkipsIndexList(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	writeFile(t, aliceDir, "a.txt", []byte("one\n"))
	mustSnap(t, alice, "c1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	bob = resetColdState(t, bob, bobDir)
	defer bob.Close()
	counter := newListCountingStore(bob.Remote)
	bob.Remote = counter
	bob.Content.remote = counter
	msg, err := bob.Pull(ctx)
	if err != nil {
		t.Fatalf("up-to-date Pull: %v", err)
	}
	if msg != "already up to date" {
		t.Fatalf("Pull msg = %q", msg)
	}
	if n := counter.indexListCount(); n != 0 {
		t.Fatalf("up-to-date pull listed indexes %d times, want 0", n)
	}
}

type tagWriteSpy struct {
	store.Store
	mu          sync.Mutex
	packWrites  map[string]int
	looseWrites map[string]int
	tagLists    int
}

func (s *tagWriteSpy) recordWrite(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == manifest.TagPackKey {
		if s.packWrites == nil {
			s.packWrites = map[string]int{}
		}
		s.packWrites[key]++
		return
	}
	if strings.HasPrefix(key, "refs/tags/") {
		if s.looseWrites == nil {
			s.looseWrites = map[string]int{}
		}
		s.looseWrites[key]++
	}
}

func (s *tagWriteSpy) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	s.recordWrite(key)
	return s.Store.PutIfAbsent(ctx, key, r)
}

func (s *tagWriteSpy) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	s.recordWrite(key)
	return s.Store.CompareAndSwap(ctx, key, expectedETag, r)
}

func (s *tagWriteSpy) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	if prefix == "refs/tags/" {
		s.mu.Lock()
		s.tagLists++
		s.mu.Unlock()
	}
	return s.Store.List(ctx, prefix)
}

func TestSyncMissingTagsSkipsExistingWithoutConditionalPuts(t *testing.T) {
	ctx := context.Background()
	srcBase, _ := store.NewLocalFS(t.TempDir())
	dstBase, _ := store.NewLocalFS(t.TempDir())
	spy := &tagWriteSpy{Store: dstBase}
	ref := manifest.Ref{Snapshot: strings.Repeat("a", 64), Manifest: strings.Repeat("b", 64)}
	for _, name := range []string{"v1", "v2"} {
		if _, err := manifest.WriteTag(ctx, srcBase, name, ref, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := manifest.WriteTag(ctx, dstBase, name, ref, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := syncMissingTags(ctx, srcBase, spy); err != nil {
		t.Fatalf("syncMissingTags all-existing: %v", err)
	}
	if len(spy.packWrites) != 0 || len(spy.looseWrites) != 0 {
		t.Fatalf("existing tags triggered writes: pack=%v loose=%v", spy.packWrites, spy.looseWrites)
	}
	if spy.tagLists != 0 {
		t.Fatalf("packed tag sync listed legacy refs/tags/ %d times, want 0", spy.tagLists)
	}
	if _, err := manifest.WriteTag(ctx, srcBase, "v3", ref, ""); err != nil {
		t.Fatal(err)
	}
	if err := syncMissingTags(ctx, srcBase, spy); err != nil {
		t.Fatalf("syncMissingTags missing v3: %v", err)
	}
	if spy.packWrites[manifest.TagPackKey] != 1 || len(spy.packWrites) != 1 {
		t.Fatalf("pack writes = %v, want only %s once", spy.packWrites, manifest.TagPackKey)
	}
	if len(spy.looseWrites) != 0 {
		t.Fatalf("tag sync wrote loose objects: %v", spy.looseWrites)
	}
	if spy.tagLists != 0 {
		t.Fatalf("tag sync listed legacy refs/tags/ %d times, want 0", spy.tagLists)
	}
	dstTags, err := manifest.ListTags(ctx, dstBase)
	if err != nil {
		t.Fatal(err)
	}
	if len(dstTags) != 3 || dstTags["v3"].Snapshot != ref.Snapshot {
		t.Fatalf("destination tags after sync = %+v", dstTags)
	}
}

func TestBackfillEncryptedV2SidecarsAreSealed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	keyFile := filepath.Join(t.TempDir(), "age.txt")
	pub, err := furlcrypto.GenerateAgeKeyFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FURL_KEY_FILE", keyFile)
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	r, err := InitWithOptions(dir, InitOptions{Encrypt: true, Recipients: []string{pub}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "README.md", []byte("encrypted readme\n"))
	writeFile(t, dir, "data.bin", deterministicNoise(33, 100<<10))
	mustSnap(t, r, "c1")
	deleteAccelerators(t, ctx, r.Local)
	rep, err := r.Backfill(ctx, BackfillOptions{})
	if err != nil {
		t.Fatalf("encrypted Backfill: %v", err)
	}
	if len(rep.Errors) != 0 || rep.DirsWritten == 0 || rep.LocsWritten == 0 || rep.LogsWritten == 0 {
		t.Fatalf("encrypted backfill report = %+v", rep)
	}
	snapObj, err := manifest.ReadSnapshotSealed(ctx, r.Content, r.Info.Head, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	// Reading without cipher must fail; with cipher succeeds.
	if _, err := manifest.ReadDirIndexSealed(ctx, r.Local, snapObj.Manifest, nil); err == nil {
		t.Fatal("encrypted dirs readable without cipher")
	}
	if idx, err := manifest.ReadDirIndexSealed(ctx, r.Local, snapObj.Manifest, r.Cipher); err != nil || idx == nil {
		t.Fatalf("encrypted dirs read = %+v err=%v", idx, err)
	}
	if _, err := manifest.ReadLeafAcceleratorSealed(ctx, r.Local, snapObj.Manifest, r.Cipher); err != nil {
		t.Fatalf("encrypted leaf accelerator read: %v", err)
	}
	if _, err := manifest.ReadLeafChunkLocsSealed(ctx, r.Local, snapObj.Manifest, r.Cipher); err != nil {
		t.Fatalf("encrypted v1 locs read: %v", err)
	}
	if _, err := manifest.ReadCommitLogChunkSealed(ctx, r.Local, r.Info.Head, nil); err == nil {
		t.Fatal("encrypted log chunk readable without cipher")
	}
	if lc, err := manifest.ReadCommitLogChunkSealed(ctx, r.Local, r.Info.Head, r.Cipher); err != nil || len(lc.Entries) == 0 {
		t.Fatalf("encrypted log chunk read = %+v err=%v", lc, err)
	}
}

func TestBackfillMultiLeafManifestWritesEveryLeafAccelerator(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	entries := make([]manifest.Entry, 5000)
	packEntries := make([]chunk.PackEntry, 5000)
	for i := range entries {
		ch := fmt.Sprintf("%064x", i+1)
		entries[i] = manifest.Entry{
			Path:     fmt.Sprintf("pkg%02d/file%05d.txt", i/100, i),
			Kind:     "file",
			Mode:     0o644,
			Size:     int64(i + 1),
			FileHash: fmt.Sprintf("%064x", i+1),
			Chunks:   []string{ch},
		}
		packEntries[i] = chunk.PackEntry{Hash: ch, Offset: int64(i * 10), StoredLen: 5, RawLen: 4, Compression: 0}
	}
	if _, err := chunk.WriteIndex(ctx, r.Local, []chunk.PackInfo{{PackHash: strings.Repeat("f", 64), PackSize: 100000, Entries: packEntries}}); err != nil {
		t.Fatal(err)
	}
	built, err := manifest.Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Leaves) < 2 {
		t.Fatalf("expected multi-leaf manifest, got %d leaves", len(built.Leaves))
	}
	mh, err := manifest.PersistAllSealed(ctx, r.Local, built, nil)
	if err != nil {
		t.Fatal(err)
	}
	snapHash, err := manifest.WriteSnapshot(ctx, r.Local, manifest.Snapshot{
		Version: 1, Manifest: mh, Author: "Test <t@example.com>", Message: "multi-leaf",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = snapHash
	// Remove any accelerator sidecars, then backfill only new manifest.
	deleteAccelerators(t, ctx, r.Local)
	rep, err := r.Backfill(ctx, BackfillOptions{AllSnapshots: true, Objects: []string{"dirs", "locs"}})
	if err != nil {
		t.Fatalf("Backfill multi-leaf: %v", err)
	}
	if len(rep.Errors) != 0 {
		t.Fatalf("Backfill errors: %v", rep.Errors)
	}
	if _, err := manifest.ReadDirIndexSealed(ctx, r.Local, mh, nil); err != nil {
		t.Fatalf("dirs for multi-leaf manifest: %v", err)
	}
	for _, leaf := range built.Leaves {
		acc, err := manifest.ReadLeafAcceleratorSealed(ctx, r.Local, leaf.Hash, nil)
		if err != nil {
			t.Fatalf("leaf accelerator %s: %v", leaf.Hash, err)
		}
		if len(acc.Entries) != len(leaf.Manifest.Entries) {
			t.Fatalf("leaf accelerator entries = %d, want %d", len(acc.Entries), len(leaf.Manifest.Entries))
		}
		if _, _, err := r.Local.Get(ctx, manifest.ChunkLocsKey(leaf.Hash)); err != nil {
			t.Fatalf("v1 locs sidecar for leaf %s: %v", leaf.Hash, err)
		}
	}
}

func TestCommitDualWritesV1AndV2Accelerators(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	raw := storetest.Open(t, ctx, p)
	dir := t.TempDir()
	r, err := Init(dir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "README.md", []byte("# Dual write\n"))
	writeFile(t, dir, "a.txt", []byte("alpha\n"))
	snap := mustSnap(t, r, "c1")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}
	snapObj, err := manifest.ReadSnapshotSealed(ctx, r.Content, snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Old readers (furl <=0.6.2 / current deployed Hub) read only v1 keys.
	for _, key := range []string{
		manifest.DirIndexKey(snapObj.Manifest),
		manifest.ChunkLocsKey(snapObj.Manifest),
		manifest.LeafAcceleratorKey(snapObj.Manifest),
	} {
		if _, _, err := raw.Get(ctx, key); err != nil {
			t.Fatalf("expected %s on remote after commit, got %v", key, err)
		}
	}
	if idx, err := manifest.ReadDirIndexSealed(ctx, raw, snapObj.Manifest, nil); err != nil || idx == nil {
		t.Fatalf("new reader dirs = %+v err=%v", idx, err)
	}
}

func TestCatFallsBackAfterCoalescedWindowFailure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	const nChunks = 129 // forces two windows (> maxWindowChunks=128)
	w, err := chunk.NewPackWriter(r.Local)
	if err != nil {
		t.Fatal(err)
	}
	var hashes []string
	var wantBytes bytes.Buffer
	for i := 0; i < nChunks; i++ {
		raw := []byte(fmt.Sprintf("chunk-%03d-data\n", i))
		h := chunk.HashBytes(raw)
		if err := w.Add(h, raw); err != nil {
			t.Fatal(err)
		}
		hashes = append(hashes, chunk.Hex(h))
		wantBytes.Write(raw)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := chunk.WriteIndex(ctx, r.Local, w.Packs()); err != nil {
		t.Fatal(err)
	}
	if err := r.SyncLocalIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	entries := []manifest.Entry{{
		Path: "many.bin", Kind: "file", Mode: 0o644, Size: int64(wantBytes.Len()),
		FileHash: strings.Repeat("e", 64), Chunks: hashes,
	}}
	built, err := manifest.Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	mh, err := manifest.PersistAllSealed(ctx, r.Content, built, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeManifestAccelerators(ctx, r.Content, built, entries, nil, r.lookupChunk); err != nil {
		t.Fatal(err)
	}
	snapHash, err := manifest.WriteSnapshot(ctx, r.Content, manifest.Snapshot{
		Version: 1, Manifest: mh, Author: "Test <t@example.com>", Message: "many chunks",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Point main at the new snapshot.
	existing, etag, rerr := manifest.ReadRef(ctx, r.Local, "main")
	if rerr == nil {
		existing.Snapshot = snapHash
		existing.Manifest = mh
		if _, err := manifest.WriteRef(ctx, r.Local, "main", *existing, etag); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := manifest.WriteRef(ctx, r.Local, "main", manifest.Ref{Snapshot: snapHash, Manifest: mh}, ""); err != nil {
			t.Fatal(err)
		}
	}

	// Fail only the second coalesced range GET once, forcing the second window
	// onto the per-chunk dead-pack recovery path.
	failSecond := &failNthRangeStore{Store: r.Local, failAt: 2}
	r.Content.local = failSecond
	var buf bytes.Buffer
	if err := r.Cat(ctx, "main", "many.bin", &buf); err != nil {
		t.Fatalf("Cat many chunks: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wantBytes.Bytes()) {
		t.Fatalf("Cat output mismatch len=%d want=%d", buf.Len(), wantBytes.Len())
	}
}

type failNthRangeStore struct {
	store.Store
	failAt int
	n      int
}

func (s *failNthRangeStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	s.n++
	if s.n == s.failAt {
		return nil, fmt.Errorf("injected range failure")
	}
	return s.Store.GetRange(ctx, key, off, length)
}

func TestLogArbitrarilyFarWalksAncestorWindowsInParallel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	baseSnap, err := manifest.ReadSnapshotSealed(ctx, r.Content, r.Info.Head, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	const commits = 130
	hashes := []string{r.Info.Head}
	prev := r.Info.Head
	prevSnap := baseSnap
	now := time.Now().UTC()
	for i := 1; i < commits; i++ {
		snap := manifest.Snapshot{
			Version:   1,
			Parents:   []string{prev},
			Manifest:  baseSnap.Manifest,
			CreatedAt: now.Add(time.Duration(i) * time.Second),
			Author:    "Test <t@example.com>",
			Message:   fmt.Sprintf("commit %03d", i),
			Ancestors: manifest.BuildAncestors(prev, prevSnap),
		}
		h, werr := manifest.WriteSnapshotSealed(ctx, r.Content, snap, r.Cipher)
		if werr != nil {
			t.Fatal(werr)
		}
		hashes = append(hashes, h)
		prev = h
		snapCopy := snap
		prevSnap = &snapCopy
	}
	r.Info.Head = prev

	counter := &getPrefetchCountingStore{Store: r.Local, delay: time.Millisecond}
	r.Content.local = counter
	entries, err := r.Log(ctx, commits)
	if err != nil {
		t.Fatalf("Log(%d): %v", commits, err)
	}
	if len(entries) != commits {
		t.Fatalf("Log returned %d entries, want %d", len(entries), commits)
	}
	for i, e := range entries {
		want := hashes[len(hashes)-1-i]
		if e.Hash != want {
			t.Fatalf("Log[%d].Hash = %s, want %s", i, e.Hash, want)
		}
	}
	if got := counter.maxInFlight.Load(); got < 2 {
		t.Fatalf("Log over %d commits maxInFlight = %d, want >=2 (batched windows)", commits, got)
	}
	// Full history (limit 0) must also terminate cleanly at the root.
	counter.maxInFlight.Store(0)
	all, err := r.Log(ctx, 0)
	if err != nil || len(all) != commits {
		t.Fatalf("Log(0) = %d entries err=%v, want %d", len(all), err, commits)
	}
}

func TestBackfillRepairsCorruptLogChunk(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	hashes := makeSnapshotChain(t, r, 12)
	tip := hashes[len(hashes)-1]
	if err := manifest.WriteCommitLogChunkSealed(ctx, r.Local, &manifest.CommitLogChunk{Anchor: tip, Entries: []manifest.CommitLogEntry{{Hash: tip}}}, nil); err != nil {
		t.Fatal(err)
	}
	// Corrupt it on disk.
	if err := r.Local.Delete(ctx, manifest.CommitLogChunkKey(tip)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Local.PutIfAbsent(ctx, manifest.CommitLogChunkKey(tip), strings.NewReader("corrupt-log-chunk")); err != nil {
		t.Fatal(err)
	}
	rep, err := r.Backfill(ctx, BackfillOptions{Objects: []string{"logs"}})
	if err != nil {
		t.Fatalf("Backfill repair logs: %v", err)
	}
	if len(rep.Errors) != 0 || rep.LogsWritten == 0 {
		t.Fatalf("repair report = %+v", rep)
	}
	chunk, err := manifest.ReadCommitLogChunkSealed(ctx, r.Local, tip, nil)
	if err != nil || len(chunk.Entries) != 12 {
		t.Fatalf("repaired chunk = %+v err=%v", chunk, err)
	}
}

func TestCleanGCsOrphanedDerivedSidecarsAndLogs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "a.txt", []byte("live\n"))
	snap := mustSnap(t, r, "c1")
	snapObj, err := manifest.ReadSnapshotSealed(ctx, r.Content, snap, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	orphan := strings.Repeat("f", 64)
	orphanKeys := []string{
		manifest.DirIndexKey(orphan),
		manifest.ChunkLocsKey(orphan),
		manifest.AncestorsKey(orphan),
		manifest.CommitLogChunkKey(orphan),
	}
	for _, k := range orphanKeys {
		if _, err := r.Local.PutIfAbsent(ctx, k, strings.NewReader("orphan-sidecar")); err != nil {
			t.Fatal(err)
		}
	}
	// Ensure live sidecars exist and must be preserved.
	for _, k := range []string{manifest.DirIndexKey(snapObj.Manifest), manifest.CommitLogChunkKey(snap)} {
		if _, perr := r.Local.PutIfAbsent(ctx, k, strings.NewReader("live-sidecar")); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
			t.Fatal(perr)
		}
	}
	graceRep, err := r.Clean(ctx, CleanOptions{OlderThan: time.Hour})
	if err != nil || graceRep.DeletedObjects != 0 || graceRep.SkippedGrace == 0 {
		t.Fatalf("grace clean should skip fresh sidecars: %+v err=%v", graceRep, err)
	}
	dryRep, err := r.Clean(ctx, CleanOptions{OlderThan: 0, DryRun: true})
	if err != nil || dryRep.DeletedObjects == 0 {
		t.Fatalf("dry-run clean should report sidecars: %+v err=%v", dryRep, err)
	}
	for _, k := range orphanKeys {
		if _, _, gerr := r.Local.Get(ctx, k); gerr != nil {
			t.Fatalf("dry-run deleted orphan sidecar %s: %v", k, gerr)
		}
	}
	rep, err := r.Clean(ctx, CleanOptions{OlderThan: 0})
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if rep.DeletedObjects == 0 {
		t.Fatal("expected clean to delete orphaned sidecars")
	}
	for _, k := range orphanKeys {
		if _, _, gerr := r.Local.Get(ctx, k); !errors.Is(gerr, store.ErrNotFound) {
			t.Fatalf("orphan sidecar %s not deleted: %v", k, gerr)
		}
	}
	for _, k := range []string{manifest.DirIndexKey(snapObj.Manifest), manifest.CommitLogChunkKey(snap)} {
		if _, _, gerr := r.Local.Get(ctx, k); gerr != nil {
			t.Fatalf("live sidecar %s was deleted: %v", k, gerr)
		}
	}
}
