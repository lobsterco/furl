package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

// sidecarGateStore fails packs/ PutIfAbsent calls only after at least one
// dirs/ or locs/ sidecar upload has succeeded, simulating a mid-push crash
// after sidecars are uploaded but before the remote ref is updated.
type sidecarGateStore struct {
	store.Store
	sidecarSeen chan struct{}
	seenOnce    sync.Once
	failPacks   atomic.Bool
	err         error
}

func newSidecarGateStore(base store.Store) *sidecarGateStore {
	return &sidecarGateStore{
		Store:       base,
		sidecarSeen: make(chan struct{}),
		err:         errors.New("injected mid-push failure on packs/"),
	}
}

func (s *sidecarGateStore) notePut(key string) {
	if strings.HasPrefix(key, "dirs/") || strings.HasPrefix(key, "locs/") || strings.HasPrefix(key, "ancestors/") {
		s.seenOnce.Do(func() { close(s.sidecarSeen) })
	}
}

func (s *sidecarGateStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if strings.HasPrefix(key, "packs/") && s.failPacks.Load() {
		select {
		case <-s.sidecarSeen:
			return "", s.err
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
			return "", s.err
		}
	}
	etag, err := s.Store.PutIfAbsent(ctx, key, r)
	if err == nil {
		s.notePut(key)
	}
	return etag, err
}

func TestChaosPushCrashBeforeRefLeavesRefIntactAndRetrySucceeds(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	raw := storetest.Open(t, ctx, p)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "src/a.txt", []byte("version one\n"))
	snap1 := mustSnap(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	remoteRef, _, err := manifest.ReadRef(ctx, raw, "main")
	if err != nil {
		t.Fatal(err)
	}
	if remoteRef.Snapshot != snap1 {
		t.Fatalf("remote ref after first push = %s, want %s", remoteRef.Snapshot, snap1)
	}
	if remoteRef.Manifest == "" {
		t.Fatal("remote ref missing manifest after first push")
	}

	writeFile(t, aliceDir, "src/a.txt", []byte("version two changes the pack and manifest\n"))
	snap2 := mustSnap(t, alice, "v2")
	snap2Obj, err := manifest.ReadSnapshotSealed(ctx, alice.Content, snap2, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}

	gate := newSidecarGateStore(alice.Remote)
	alice.Remote = gate
	alice.Content.remote = gate
	gate.failPacks.Store(true)

	if err := alice.Push(ctx); !errors.Is(err, gate.err) {
		t.Fatalf("Push with injected pack failure = %v, want injected error", err)
	}

	// Remote ref must remain at v1 since WriteRef must never run after upload failure.
	remoteRef, _, err = manifest.ReadRef(ctx, raw, "main")
	if err != nil {
		t.Fatal(err)
	}
	if remoteRef.Snapshot != snap1 {
		t.Fatalf("remote ref moved to %s despite failed push, want %s", remoteRef.Snapshot, snap1)
	}

	// The new sidecars should already be on the remote from before the crash.
	dirInfos, err := raw.List(ctx, "dirs/")
	if err != nil {
		t.Fatal(err)
	}
	foundDir := false
	wantDirKey := manifest.DirIndexV2Key(snap2Obj.Manifest)
	for _, info := range dirInfos {
		if info.Key == wantDirKey {
			foundDir = true
			break
		}
	}
	if !foundDir {
		t.Fatalf("expected %s to be uploaded before injected pack failure; got %d dirs objects", wantDirKey, len(dirInfos))
	}

	// Retry after clearing the fault succeeds cleanly.
	gate.failPacks.Store(false)
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("retry Push failed: %v", err)
	}
	remoteRef, _, err = manifest.ReadRef(ctx, raw, "main")
	if err != nil {
		t.Fatal(err)
	}
	if remoteRef.Snapshot != snap2 {
		t.Fatalf("remote ref after retry = %s, want %s", remoteRef.Snapshot, snap2)
	}
	if remoteRef.Manifest != snap2Obj.Manifest {
		t.Fatalf("remote ref manifest = %q, want %q", remoteRef.Manifest, snap2Obj.Manifest)
	}
}

func clearColdState(t *testing.T, r *Repo, dir string) {
	t.Helper()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	furlDir := filepath.Join(dir, ".furl")
	for _, name := range []string{"state.db", "state.db-wal", "state.db-shm", "cache"} {
		if err := os.RemoveAll(filepath.Join(furlDir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func resetColdState(t *testing.T, r *Repo, dir string) *Repo {
	t.Helper()
	clearColdState(t, r, dir)
	cold, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen cold repo: %v", err)
	}
	return cold
}

func TestChaosCorruptOrMissingLocsFallsBackToIndexes(t *testing.T) {
	ctx := context.Background()
	wantBytes := deterministicNoise(4242, 96<<10)

	for _, mode := range []string{"corrupt", "delete"} {
		t.Run(mode, func(t *testing.T) {
			p := storetest.AcquireOrLocal(t)
			raw := storetest.Open(t, ctx, p)

			aliceDir := t.TempDir()
			alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
			if err != nil {
				t.Fatal(err)
			}
			defer alice.Close()
			writeFile(t, aliceDir, "src/data.bin", wantBytes)
			snap := mustSnap(t, alice, "v1")
			if err := alice.Push(ctx); err != nil {
				t.Fatal(err)
			}
			snapObj, err := manifest.ReadSnapshotSealed(ctx, alice.Content, snap, alice.Cipher)
			if err != nil {
				t.Fatal(err)
			}
			locsKeys := []string{manifest.LeafAcceleratorKey(snapObj.Manifest), manifest.ChunkLocsKey(snapObj.Manifest)}
			for _, locsKey := range locsKeys {
				if _, _, err := raw.Get(ctx, locsKey); err != nil {
					t.Fatalf("expected locs sidecar %s on remote: %v", locsKey, err)
				}
			}
			for _, locsKey := range locsKeys {
				switch mode {
				case "corrupt":
					if err := raw.Delete(ctx, locsKey); err != nil {
						t.Fatal(err)
					}
					if _, err := raw.PutIfAbsent(ctx, locsKey, bytes.NewReader([]byte("not-a-valid-locs-sidecar"))); err != nil {
						t.Fatal(err)
					}
				case "delete":
					if err := raw.Delete(ctx, locsKey); err != nil {
						t.Fatal(err)
					}
				}
			}

			bobDir := t.TempDir()
			bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
			if err != nil {
				t.Fatal(err)
			}
			bob = resetColdState(t, bob, bobDir)
			defer bob.Close()

			var buf bytes.Buffer
			if err := bob.Cat(ctx, "", "src/data.bin", &buf); err != nil {
				t.Fatalf("Cat after %s locs: %v", mode, err)
			}
			if !bytes.Equal(buf.Bytes(), wantBytes) {
				t.Fatalf("Cat returned %d bytes, want %d exact bytes", buf.Len(), len(wantBytes))
			}
		})
	}
}

func TestChaosLogToleratesMissingHashAndTamperedAncestorsSidecar(t *testing.T) {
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
	const commits = 12
	legacyHashes := []string{r.Info.Head}
	prev := r.Info.Head
	for i := 1; i < commits; i++ {
		snap := manifest.Snapshot{
			Version:   1,
			Parents:   []string{prev},
			Manifest:  baseSnap.Manifest,
			CreatedAt: time.Now().UTC().Add(time.Duration(i) * time.Second),
			Author:    "Legacy <legacy@example.com>",
			Message:   fmt.Sprintf("legacy %d", i),
		}
		h, werr := manifest.WriteSnapshotSealed(ctx, r.Content, snap, r.Cipher)
		if werr != nil {
			t.Fatal(werr)
		}
		legacyHashes = append(legacyHashes, h)
		prev = h
	}
	r.Info.Head = prev

	writeSidecar := func(anc []string) {
		t.Helper()
		if derr := r.Local.Delete(ctx, manifest.AncestorsKey(prev)); derr != nil && !errors.Is(derr, store.ErrNotFound) {
			t.Fatalf("delete ancestors sidecar: %v", derr)
		}
		if werr := manifest.WriteAncestorsSealed(ctx, r.Content, &manifest.AncestorList{
			Version:   manifest.AncestorListVersion,
			Snapshot:  prev,
			Ancestors: anc,
		}, r.Cipher); werr != nil {
			t.Fatalf("write ancestors sidecar: %v", werr)
		}
	}
	assertTrueChain := func(label string) {
		t.Helper()
		entries, lerr := r.Log(ctx, 30)
		if lerr != nil {
			t.Fatalf("%s: Log: %v", label, lerr)
		}
		if len(entries) != len(legacyHashes) {
			t.Fatalf("%s: Log returned %d entries, want %d", label, len(entries), len(legacyHashes))
		}
		for i, e := range entries {
			want := legacyHashes[len(legacyHashes)-1-i]
			if e.Hash != want {
				t.Fatalf("%s: Log[%d].Hash = %s, want %s", label, i, e.Hash, want)
			}
		}
	}

	t.Run("missing_hash", func(t *testing.T) {
		writeSidecar([]string{strings.Repeat("e", 64), legacyHashes[commits-2]})
		assertTrueChain("missing_hash")
	})
	t.Run("tampered_valid_hashes", func(t *testing.T) {
		writeSidecar([]string{legacyHashes[3], legacyHashes[4], legacyHashes[5]})
		assertTrueChain("tampered_valid_hashes")
	})
	t.Run("self_cycle", func(t *testing.T) {
		writeSidecar([]string{prev, legacyHashes[commits-2]})
		assertTrueChain("self_cycle")
	})
}

func TestChaosCatRecoversWhenOldIndexStillExistsAndNewIndexAlreadyIngested(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	raw := storetest.Open(t, ctx, p)

	keepBytes := deterministicNoise(31337, 64<<10)
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	writeFile(t, aliceDir, "keep.txt", keepBytes)
	if _, err := alice.Commit(ctx, "v1", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	ref, _, err := manifest.ReadRef(ctx, alice.Content, "main")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := manifest.ReadSnapshotSealed(ctx, alice.Content, ref.Snapshot, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	rootM, err := manifest.LoadSealed(ctx, alice.Content, snap.Manifest, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	entry, _, err := manifest.FindEntrySealed(ctx, alice.Content, rootM, "keep.txt", alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	if len(entry.Chunks) == 0 {
		t.Fatal("keep.txt has no chunks")
	}
	keepChunk := entry.Chunks[0]
	oldLoc, _, ok, err := alice.DB.ChunkLocationWithSource(keepChunk)
	if err != nil || !ok {
		t.Fatalf("alice chunk location: loc=%+v ok=%v err=%v", oldLoc, ok, err)
	}

	oldPacks, err := raw.List(ctx, "packs/")
	if err != nil {
		t.Fatal(err)
	}
	oldIndexInfos, err := raw.List(ctx, "indexes/")
	if err != nil {
		t.Fatal(err)
	}
	if len(oldPacks) == 0 || len(oldIndexInfos) == 0 {
		t.Fatal("expected alice pack and index on remote")
	}
	var oldIndexData [][]byte
	for _, info := range oldIndexInfos {
		rc, _, gerr := raw.Get(ctx, info.Key)
		if gerr != nil {
			t.Fatal(gerr)
		}
		b, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			t.Fatal(rerr)
		}
		oldIndexData = append(oldIndexData, b)
	}

	// Second repo stores the same chunk hash inside a distinct newer pack + index.
	charlieDir := t.TempDir()
	charlie, err := Init(charlieDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer charlie.Close()
	writeFile(t, charlieDir, "copy.txt", keepBytes)
	writeFile(t, charlieDir, "extra.txt", []byte("distinct newer pack payload\n"))
	if _, err := charlie.Commit(ctx, "v1", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := copyPrefixConcurrent(ctx, charlie.Local, raw, "packs/", 4, "test"); err != nil {
		t.Fatal(err)
	}
	newIndexInfos, err := charlie.Local.List(ctx, "indexes/")
	if err != nil {
		t.Fatal(err)
	}
	for i, info := range newIndexInfos {
		rc, _, gerr := charlie.Local.Get(ctx, info.Key)
		if gerr != nil {
			t.Fatal(gerr)
		}
		b, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			t.Fatal(rerr)
		}
		key := fmt.Sprintf("indexes/zzzz-new-%02d.idx", i)
		if _, perr := raw.PutIfAbsent(ctx, key, bytes.NewReader(b)); perr != nil {
			t.Fatal(perr)
		}
	}

	// Rewrite old indexes under keys that sort lexicographically BEFORE the
	// new indexes, keeping both old and new .idx objects alongside each other.
	for _, info := range oldIndexInfos {
		if derr := raw.Delete(ctx, info.Key); derr != nil {
			t.Fatal(derr)
		}
	}
	for i, b := range oldIndexData {
		key := fmt.Sprintf("indexes/0000-old-%02d.idx", i)
		if _, perr := raw.PutIfAbsent(ctx, key, bytes.NewReader(b)); perr != nil {
			t.Fatal(perr)
		}
	}

	// Warm clone ingests BOTH indexes while the old pack still exists; because
	// the old index sorts first, the chunk location row points at the old pack.
	warmDir := t.TempDir()
	warm, err := Clone(ctx, p.URI, warmDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	loc, _, ok, err := warm.DB.ChunkLocationWithSource(keepChunk)
	if err != nil || !ok {
		t.Fatalf("warm chunk location: loc=%+v ok=%v err=%v", loc, ok, err)
	}
	if loc.PackHash != oldLoc.PackHash {
		t.Fatalf("warm pre-ingested location pack = %s, want old pack %s (old.idx must sort first)", loc.PackHash, oldLoc.PackHash)
	}

	if err := warm.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(warmDir, ".furl", "cache")); err != nil {
		t.Fatal(err)
	}
	for _, info := range oldPacks {
		if derr := raw.Delete(ctx, info.Key); derr != nil {
			t.Fatal(derr)
		}
	}
	warm, err = Open(warmDir)
	if err != nil {
		t.Fatal(err)
	}
	defer warm.Close()

	var buf bytes.Buffer
	if err := warm.Cat(ctx, "", "keep.txt", &buf); err != nil {
		t.Fatalf("warm Cat with old index present and old pack deleted: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), keepBytes) {
		t.Fatalf("warm Cat returned %d bytes, want %d exact bytes", buf.Len(), len(keepBytes))
	}

	recoveredLoc, _, ok, err := warm.DB.ChunkLocationWithSource(keepChunk)
	if err != nil || !ok {
		t.Fatalf("warm recovered chunk location: loc=%+v ok=%v err=%v", recoveredLoc, ok, err)
	}
	if recoveredLoc.PackHash == oldLoc.PackHash {
		t.Fatalf("warm DB location still points at dead pack %s after recovery", oldLoc.PackHash)
	}

	// Subsequent read after cache eviction must use the repaired DB location.
	for _, h := range entry.Chunks {
		warm.Cache.Delete(h)
	}
	var buf2 bytes.Buffer
	if err := warm.Cat(ctx, "", "keep.txt", &buf2); err != nil {
		t.Fatalf("second warm Cat after cache clear: %v", err)
	}
	if !bytes.Equal(buf2.Bytes(), keepBytes) {
		t.Fatalf("second warm Cat returned %d bytes, want %d exact bytes", buf2.Len(), len(keepBytes))
	}
}

func TestChaosCatRecoversFromDeletedPackReferencedByLocs(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	raw := storetest.Open(t, ctx, p)

	keepBytes := deterministicNoise(777, 64<<10)
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	writeFile(t, aliceDir, "keep.txt", keepBytes)
	aliceSnap := mustSnap(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	aliceSnapObj, err := manifest.ReadSnapshotSealed(ctx, alice.Content, aliceSnap, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}

	oldPacks, err := raw.List(ctx, "packs/")
	if err != nil {
		t.Fatal(err)
	}
	oldIndexes, err := raw.List(ctx, "indexes/")
	if err != nil {
		t.Fatal(err)
	}
	if len(oldPacks) == 0 || len(oldIndexes) == 0 {
		t.Fatal("expected alice pack and index on remote")
	}

	// Warm clone created while the old pack/index still exist, to exercise the
	// stale-DB-location recovery path after remote re-packing.
	warmDir := t.TempDir()
	warm, err := Clone(ctx, p.URI, warmDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}

	// Second repo stores the same chunk hash inside a distinct newer pack + index.
	charlieDir := t.TempDir()
	charlie, err := Init(charlieDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer charlie.Close()
	writeFile(t, charlieDir, "copy.txt", keepBytes)
	writeFile(t, charlieDir, "extra.txt", []byte("distinct pack payload\n"))
	if _, err := charlie.Commit(ctx, "v1", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := copyPrefixConcurrent(ctx, charlie.Local, raw, "packs/", 4, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := copyPrefixConcurrent(ctx, charlie.Local, raw, "indexes/", 4, "test"); err != nil {
		t.Fatal(err)
	}
	for _, info := range oldPacks {
		if err := raw.Delete(ctx, info.Key); err != nil {
			t.Fatal(err)
		}
	}
	for _, info := range oldIndexes {
		if err := raw.Delete(ctx, info.Key); err != nil {
			t.Fatal(err)
		}
	}

	// Confirm the locs sidecar still points at a missing pack.
	locs, err := manifest.ReadLeafChunkLocs(ctx, raw, aliceSnapObj.Manifest)
	if err != nil {
		t.Fatalf("read remote locs sidecar: %v", err)
	}
	var referencedPacks []string
	for _, loc := range locs {
		referencedPacks = append(referencedPacks, loc.PackHash)
	}
	if len(referencedPacks) == 0 {
		t.Fatal("expected locs sidecar to reference at least one pack")
	}
	for _, ph := range referencedPacks {
		if _, _, err := raw.Get(ctx, "packs/"+ph+".pack"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected old pack %s to be deleted, Get err = %v", ph, err)
		}
	}

	if err := warm.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(warmDir, ".furl", "cache")); err != nil {
		t.Fatal(err)
	}
	warm, err = Open(warmDir)
	if err != nil {
		t.Fatal(err)
	}
	defer warm.Close()
	var warmBuf bytes.Buffer
	if err := warm.Cat(ctx, "", "keep.txt", &warmBuf); err != nil {
		t.Fatalf("warm Cat did not recover via indexes after old pack deletion: %v", err)
	}
	if !bytes.Equal(warmBuf.Bytes(), keepBytes) {
		t.Fatalf("warm Cat returned %d bytes, want %d exact bytes", warmBuf.Len(), len(keepBytes))
	}

	bobDir := t.TempDir()
	bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, false)
	if err != nil {
		t.Fatal(err)
	}
	bob = resetColdState(t, bob, bobDir)
	defer bob.Close()

	var buf bytes.Buffer
	if err := bob.Cat(ctx, "", "keep.txt", &buf); err != nil {
		t.Fatalf("Cat did not recover via indexes after old pack deletion: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), keepBytes) {
		t.Fatalf("Cat returned %d bytes, want %d exact bytes", buf.Len(), len(keepBytes))
	}
}

type listCountingStore struct {
	store.Store
	mu        sync.Mutex
	prefixes  []string
	gets      map[string]int
	listCalls atomic.Int64
}

func newListCountingStore(base store.Store) *listCountingStore {
	return &listCountingStore{Store: base, gets: map[string]int{}}
}

func (s *listCountingStore) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	s.mu.Lock()
	s.prefixes = append(s.prefixes, prefix)
	s.mu.Unlock()
	s.listCalls.Add(1)
	return s.Store.List(ctx, prefix)
}

func (s *listCountingStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	s.mu.Lock()
	s.prefixes = append(s.prefixes, prefix)
	s.mu.Unlock()
	s.listCalls.Add(1)
	return s.Store.ListAfter(ctx, prefix, startAfter)
}

func (s *listCountingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	s.mu.Lock()
	s.gets[key]++
	s.mu.Unlock()
	return s.Store.Get(ctx, key)
}

func (s *listCountingStore) indexListCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.prefixes {
		if strings.HasPrefix(p, "indexes/") {
			n++
		}
	}
	return n
}

func TestColdCatWithLocsMakesZeroIndexListCalls(t *testing.T) {
	ctx := context.Background()
	p := storetest.AcquireOrLocal(t)
	wantBytes := deterministicNoise(90210, 80<<10)

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	writeFile(t, aliceDir, "asset.bin", wantBytes)
	snap := mustSnap(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	snapObj, err := manifest.ReadSnapshotSealed(ctx, alice.Content, snap, alice.Cipher)
	if err != nil {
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

	var buf bytes.Buffer
	if err := bob.Cat(ctx, "", "asset.bin", &buf); err != nil {
		t.Fatalf("cold Cat with locs: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wantBytes) {
		t.Fatalf("Cat returned %d bytes, want %d exact bytes", buf.Len(), len(wantBytes))
	}
	if n := counter.indexListCount(); n != 0 {
		t.Fatalf("cold Cat with locs made %d remote List(indexes/) calls, want 0", n)
	}
	locsKey := manifest.LeafAcceleratorKey(snapObj.Manifest)
	if counter.gets[locsKey] == 0 {
		t.Fatalf("expected Cat to fetch locs sidecar %s, gets=%v", locsKey, counter.gets)
	}
}

type concurrentGetStore struct {
	store.Store
	delay       time.Duration
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	gets        atomic.Int64
}

func (s *concurrentGetStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	n := s.inFlight.Add(1)
	for {
		m := s.maxInFlight.Load()
		if n <= m || s.maxInFlight.CompareAndSwap(m, n) {
			break
		}
	}
	s.gets.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	rc, etag, err := s.Store.Get(ctx, key)
	s.inFlight.Add(-1)
	return rc, etag, err
}

type getPrefetchCountingStore struct {
	store.Store
	delay       time.Duration
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	gets        atomic.Int64
	mu          sync.Mutex
	prefetches  [][]string
}

func (s *getPrefetchCountingStore) PrefetchGetURLs(ctx context.Context, keys []string) error {
	s.mu.Lock()
	s.prefetches = append(s.prefetches, append([]string(nil), keys...))
	s.mu.Unlock()
	return nil
}

func (s *getPrefetchCountingStore) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	n := s.inFlight.Add(1)
	for {
		m := s.maxInFlight.Load()
		if n <= m || s.maxInFlight.CompareAndSwap(m, n) {
			break
		}
	}
	s.gets.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	rc, etag, err := s.Store.Get(ctx, key)
	s.inFlight.Add(-1)
	return rc, etag, err
}

func (s *getPrefetchCountingStore) prefetchedKeys() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.prefetches))
	for i, k := range s.prefetches {
		out[i] = append([]string(nil), k...)
	}
	return out
}

func TestSyncIndexesFromRunsInParallelAndPrefetchesGetURLs(t *testing.T) {
	ctx := context.Background()

	remote, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const indexCount = 10
	wantChunks := make(map[string]string, indexCount)
	for i := 0; i < indexCount; i++ {
		packHash := fmt.Sprintf("%064x", i+1)
		chunkHash := fmt.Sprintf("%064x", 1000+i)
		key, werr := chunk.WriteIndex(ctx, remote, []chunk.PackInfo{{
			PackHash: packHash,
			PackSize: 64,
			Entries: []chunk.PackEntry{{
				Hash:        chunkHash,
				Offset:      0,
				StoredLen:   10,
				RawLen:      10,
				Compression: 0,
			}},
		}})
		if werr != nil {
			t.Fatalf("WriteIndex %d: %v", i, werr)
		}
		if key == "" {
			t.Fatalf("WriteIndex %d returned empty key", i)
		}
		wantChunks[chunkHash] = packHash
	}
	infos, err := remote.List(ctx, "indexes/")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != indexCount {
		t.Fatalf("remote indexes = %d, want %d", len(infos), indexCount)
	}
	wantKeys := make([]string, len(infos))
	for i, info := range infos {
		wantKeys[i] = info.Key
	}
	sort.Strings(wantKeys)

	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	wrapped := &getPrefetchCountingStore{Store: remote, delay: 5 * time.Millisecond}
	if err := r.syncIndexesFromRemote(ctx, wrapped, "origin"); err != nil {
		t.Fatalf("syncIndexesFromRemote: %v", err)
	}
	if got := wrapped.gets.Load(); got != indexCount {
		t.Fatalf("index Gets = %d, want %d", got, indexCount)
	}
	if got := wrapped.maxInFlight.Load(); got < 2 {
		t.Fatalf("index fetch peak in-flight = %d, want >= 2", got)
	}
	prefetches := wrapped.prefetchedKeys()
	if len(prefetches) != 1 {
		t.Fatalf("PrefetchGetURLs calls = %d, want 1: %v", len(prefetches), prefetches)
	}
	if len(prefetches[0]) != indexCount {
		t.Fatalf("prefetched keys = %v, want %d keys", prefetches[0], indexCount)
	}
	gotKeys := append([]string(nil), prefetches[0]...)
	sort.Strings(gotKeys)
	for i := range wantKeys {
		if gotKeys[i] != wantKeys[i] {
			t.Fatalf("prefetched key[%d] = %q, want %q", i, gotKeys[i], wantKeys[i])
		}
	}

	for chunkHash, packHash := range wantChunks {
		loc, source, ok, lerr := r.DB.ChunkLocationWithSource(chunkHash)
		if lerr != nil {
			t.Fatalf("ChunkLocationWithSource(%s): %v", chunkHash, lerr)
		}
		if !ok {
			t.Fatalf("chunk %s not ingested", chunkHash)
		}
		if loc.PackHash != packHash {
			t.Fatalf("chunk %s pack = %s, want %s", chunkHash, loc.PackHash, packHash)
		}
		if source != "origin" {
			t.Fatalf("chunk %s source = %q, want origin", chunkHash, source)
		}
	}
}

func TestLayeredPrefetchGetURLsSkipsLocalKeys(t *testing.T) {
	ctx := context.Background()
	local, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remoteBase, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.PutIfAbsent(ctx, "manifests/local-a.zst", bytes.NewReader([]byte("a"))); err != nil {
		t.Fatal(err)
	}
	if _, err := local.PutIfAbsent(ctx, "manifests/local-b.zst", bytes.NewReader([]byte("b"))); err != nil {
		t.Fatal(err)
	}

	remote := &getPrefetchCountingStore{Store: remoteBase}
	ly := &layered{local: local, remote: remote}

	// All keys present locally -> 0 remote PrefetchGetURLs calls (offline-safe).
	if err := ly.PrefetchGetURLs(ctx, []string{"manifests/local-a.zst", "manifests/local-b.zst"}); err != nil {
		t.Fatalf("PrefetchGetURLs all-local: %v", err)
	}
	if got := remote.prefetchedKeys(); len(got) != 0 {
		t.Fatalf("all-local PrefetchGetURLs forwarded %v to remote, want 0 calls", got)
	}

	// Mixed local + remote keys -> only missing keys forwarded to remote.
	if err := ly.PrefetchGetURLs(ctx, []string{"manifests/local-a.zst", "manifests/remote-c.zst", "packs/remote-d.pack"}); err != nil {
		t.Fatalf("PrefetchGetURLs partial-local: %v", err)
	}
	got := remote.prefetchedKeys()
	if len(got) != 1 || len(got[0]) != 2 || got[0][0] != "manifests/remote-c.zst" || got[0][1] != "packs/remote-d.pack" {
		t.Fatalf("partial-local forwarded %v, want [[manifests/remote-c.zst packs/remote-d.pack]]", got)
	}
}

func TestLogFetchesAncestorsInParallelAndLegacyWorks(t *testing.T) {
	ctx := context.Background()

	// New-style history with Ancestors populated.
	newDir := t.TempDir()
	newRepo, err := Init(newDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer newRepo.Close()
	hashes := []string{newRepo.Info.Head}
	for i := 1; i < 30; i++ {
		writeFile(t, newDir, "counter.txt", []byte(fmt.Sprintf("v%d\n", i)))
		h, cerr := newRepo.Commit(ctx, fmt.Sprintf("commit %d", i), nil, false)
		if cerr != nil {
			t.Fatal(cerr)
		}
		hashes = append(hashes, h)
	}
	tipSnap, err := manifest.ReadSnapshotSealed(ctx, newRepo.Content, newRepo.Info.Head, newRepo.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	if len(tipSnap.Ancestors) != 29 {
		t.Fatalf("tip ancestors = %d, want 29", len(tipSnap.Ancestors))
	}

	concurrent := &concurrentGetStore{Store: newRepo.Local, delay: 2 * time.Millisecond}
	newRepo.Local = concurrent
	newRepo.Content.local = concurrent

	entries, err := newRepo.Log(ctx, 30)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	if len(entries) != len(hashes) {
		t.Fatalf("Log returned %d entries, want %d", len(entries), len(hashes))
	}
	for i, e := range entries {
		want := hashes[len(hashes)-1-i]
		if e.Hash != want {
			t.Fatalf("Log[%d].Hash = %s, want %s", i, e.Hash, want)
		}
	}
	if got := concurrent.maxInFlight.Load(); got < 2 {
		t.Fatalf("Log ancestor fetches were not parallel: max in-flight = %d, want >= 2", got)
	}
	if got := concurrent.maxInFlight.Load(); got > 16 {
		t.Fatalf("Log ancestor fetch concurrency = %d, want <= 16", got)
	}

	// Legacy history: snapshots without Ancestors still walk identically.
	legacyDir := t.TempDir()
	legacy, err := Init(legacyDir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	baseSnap, err := manifest.ReadSnapshotSealed(ctx, legacy.Content, legacy.Info.Head, legacy.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	legacyHashes := []string{legacy.Info.Head}
	prev := legacy.Info.Head
	for i := 1; i < 30; i++ {
		snap := manifest.Snapshot{
			Version:   1,
			Parents:   []string{prev},
			Manifest:  baseSnap.Manifest,
			CreatedAt: time.Now().UTC().Add(time.Duration(i) * time.Second),
			Author:    "Legacy <legacy@example.com>",
			Message:   fmt.Sprintf("legacy %d", i),
		}
		encoded, jerr := json.Marshal(snap)
		if jerr != nil {
			t.Fatal(jerr)
		}
		if strings.Contains(string(encoded), "ancestors") {
			t.Fatal("legacy snapshot unexpectedly serialized ancestors")
		}
		h, werr := manifest.WriteSnapshotSealed(ctx, legacy.Content, snap, legacy.Cipher)
		if werr != nil {
			t.Fatal(werr)
		}
		legacyHashes = append(legacyHashes, h)
		prev = h
	}
	legacy.Info.Head = prev
	legacyEntries, err := legacy.Log(ctx, 30)
	if err != nil {
		t.Fatalf("legacy Log: %v", err)
	}
	if len(legacyEntries) != len(legacyHashes) {
		t.Fatalf("legacy Log returned %d entries, want %d", len(legacyEntries), len(legacyHashes))
	}
	for i, e := range legacyEntries {
		want := legacyHashes[len(legacyHashes)-1-i]
		if e.Hash != want {
			t.Fatalf("legacy Log[%d].Hash = %s, want %s", i, e.Hash, want)
		}
	}
}
