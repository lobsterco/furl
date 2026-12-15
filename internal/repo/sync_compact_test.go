package repo

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
)

func readStoredIndexMap(t *testing.T, ctx context.Context, st store.Store, cipher *furlcrypto.Cipher, infos []store.ObjectInfo) map[string]chunk.IndexEntry {
	t.Helper()
	out := make(map[string]chunk.IndexEntry)
	for _, info := range infos {
		rc, _, err := st.Get(ctx, info.Key)
		if err != nil {
			t.Fatalf("Get(%s): %v", info.Key, err)
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			t.Fatalf("read %s: %v", info.Key, rerr)
		}
		idx, err := chunk.ParseIndexWithCipher(data, cipher)
		if err != nil {
			t.Fatalf("ParseIndexWithCipher(%s): %v", info.Key, err)
		}
		for _, p := range idx.Packs {
			for _, c := range p.Chunks {
				out[c.Hash] = chunk.IndexEntry{
					ChunkHash:   c.Hash,
					PackHash:    p.PackHash,
					Offset:      c.Offset,
					StoredLen:   c.StoredLen,
					RawLen:      c.RawLen,
					Compression: c.Compression,
				}
			}
		}
	}
	return out
}

func splitIndexInfos(infos []store.ObjectInfo) (compacted, uncompacted []store.ObjectInfo) {
	for _, info := range infos {
		if strings.HasPrefix(info.Key, "indexes/c-") {
			compacted = append(compacted, info)
		} else if strings.HasPrefix(info.Key, "indexes/") && strings.HasSuffix(info.Key, ".idx") {
			uncompacted = append(uncompacted, info)
		}
	}
	return compacted, uncompacted
}

func TestPushBestEffortCompactsRemoteIndexes(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	for i := 0; i < compactIndexThreshold; i++ {
		writeFile(t, dir, "data.txt", []byte(fmt.Sprintf("revision-%d\n", i)))
		mustSnap(t, r, fmt.Sprintf("rev %d", i))
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push rev %d: %v", i, err)
		}
	}

	remoteStore, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := remoteStore.List(ctx, "indexes/")
	if err != nil {
		t.Fatal(err)
	}
	compacted, uncompacted := splitIndexInfos(infos)
	if len(uncompacted) < compactIndexThreshold {
		t.Fatalf("uncompacted indexes = %d, want >= %d", len(uncompacted), compactIndexThreshold)
	}
	if len(compacted) != 1 {
		t.Fatalf("compacted indexes = %v, want exactly 1", compacted)
	}
	if !strings.HasPrefix(compacted[0].Key, "indexes/c-") || !strings.HasSuffix(compacted[0].Key, ".idx") {
		t.Fatalf("compacted key = %q", compacted[0].Key)
	}
	wantEntries := readStoredIndexMap(t, ctx, remoteStore, r.Cipher, uncompacted)
	gotEntries := readStoredIndexMap(t, ctx, remoteStore, r.Cipher, compacted)
	if !reflect.DeepEqual(gotEntries, wantEntries) {
		t.Fatalf("compacted entries mismatch: got %d entries, want %d", len(gotEntries), len(wantEntries))
	}

	// One newer uncompacted index (< threshold) must not trigger another
	// compacted object, and push must stay green.
	time.Sleep(10 * time.Millisecond)
	writeFile(t, dir, "data.txt", []byte("revision-next\n"))
	mustSnap(t, r, "rev next")
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push rev next: %v", err)
	}
	infos2, err := remoteStore.List(ctx, "indexes/")
	if err != nil {
		t.Fatal(err)
	}
	compacted2, _ := splitIndexInfos(infos2)
	if len(compacted2) != 1 {
		t.Fatalf("compacted indexes after 1 new revision = %v, want still 1", compacted2)
	}
}

type failCompactedIndexPutStore struct {
	store.Store
}

func (s *failCompactedIndexPutStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if strings.HasPrefix(key, "indexes/c-") {
		return "", fmt.Errorf("injected compaction failure")
	}
	return s.Store.PutIfAbsent(ctx, key, r)
}

func TestPushCompactionFailureIsBestEffortAndNeverFailsPush(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, "file://"+remoteDir, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	failing := &failCompactedIndexPutStore{Store: r.Remote}
	r.Remote = failing
	r.Content.remote = failing

	for i := 0; i < compactIndexThreshold; i++ {
		writeFile(t, dir, "data.txt", []byte(fmt.Sprintf("failing-revision-%d\n", i)))
		mustSnap(t, r, fmt.Sprintf("rev %d", i))
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push rev %d should ignore compaction failure, got: %v", i, err)
		}
	}
	remoteStore, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := remoteStore.List(ctx, "indexes/")
	if err != nil {
		t.Fatal(err)
	}
	compacted, uncompacted := splitIndexInfos(infos)
	if len(compacted) != 0 {
		t.Fatalf("compacted indexes = %v, want 0 when compaction write failed", compacted)
	}
	if len(uncompacted) < compactIndexThreshold {
		t.Fatalf("uncompacted indexes = %d, want >= %d", len(uncompacted), compactIndexThreshold)
	}
}
