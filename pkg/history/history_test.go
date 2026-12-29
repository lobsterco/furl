package history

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

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func logicalKeyFor(t *testing.T, kind, hash string) string {
	t.Helper()
	key := LogicalKey(kind, hash)
	if key == "" {
		t.Fatalf("unknown kind %q", kind)
	}
	return key
}

func TestStorePacksMetadataAndReadsByRange(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	payload := []byte(`{"version":1,"message":"hello"}`)
	hash := hashHex(payload)
	key := logicalKeyFor(t, KindCommit, hash)

	if _, err := hs.PutIfAbsent(ctx, key, bytes.NewReader(payload)); err != nil {
		t.Fatalf("PutIfAbsent: %v", err)
	}
	if _, err := hs.PutIfAbsent(ctx, key, bytes.NewReader(payload)); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("duplicate PutIfAbsent = %v, want ErrAlreadyExists", err)
	}
	if got, _, err := hs.Get(ctx, key); err != nil {
		t.Fatalf("pending Get: %v", err)
	} else {
		b, _ := io.ReadAll(got)
		_ = got.Close()
		if !bytes.Equal(b, payload) {
			t.Fatalf("pending Get = %q, want %q", b, payload)
		}
	}
	if err := hs.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	// Physical layout: only history packs/indexes, never loose logical keys.
	if infos, err := raw.List(ctx, "commits/"); err != nil || len(infos) != 0 {
		t.Fatalf("loose snapshots/ objects = %d err=%v", len(infos), err)
	}
	packs, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(packs) != 1 {
		t.Fatalf("history packs = %d err=%v, want 1", len(packs), err)
	}
	indexes, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(indexes) != 1 {
		t.Fatalf("history indexes = %d err=%v, want 1", len(indexes), err)
	}

	// A fresh wrapper resolves the member through the index with a range read.
	fresh := Wrap(raw)
	rc, _, err := fresh.Get(ctx, key)
	if err != nil {
		t.Fatalf("fresh Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("fresh Get = %q, want %q", got, payload)
	}
	// Logical List / ListAfter synthesize metadata keys.
	infos, err := fresh.List(ctx, "commits/")
	if err != nil || len(infos) != 1 || infos[0].Key != key {
		t.Fatalf("fresh List = %+v err=%v", infos, err)
	}
	infos, err = fresh.ListAfter(ctx, "commits/", "")
	if err != nil || len(infos) != 1 {
		t.Fatalf("fresh ListAfter = %+v err=%v", infos, err)
	}
	// Footer recovery: delete indexes and verify reads rebuild from pack footers.
	for _, info := range indexes {
		if err := raw.Delete(ctx, info.Key); err != nil {
			t.Fatal(err)
		}
	}
	recovered := Wrap(raw)
	rc, _, err = recovered.Get(ctx, key)
	if err != nil {
		t.Fatalf("recovered Get: %v", err)
	}
	got, _ = io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("recovered Get = %q, want %q", got, payload)
	}
}

func TestStoreCompactionTombstonesAndEncryption(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	master, err := furlcrypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := furlcrypto.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	hs.SetCipher(cipher)
	hs.SetTargetBytes(MinPackTargetBytes)

	var keys []string
	for i := 0; i < compactThreshold+1; i++ {
		hash := strings.Repeat(string(rune('a'+i%26)), 64)
		// Make each key unique by suffixing the hash with an index.
		hash = hash[:60] + strings.Repeat("0", 3) + string(rune('0'+i%10))
		key := logicalKeyFor(t, KindManifest, hash)
		keys = append(keys, key)
		payload := []byte("member-" + string(rune('a'+i)))
		if _, err := hs.PutIfAbsent(ctx, key, bytes.NewReader(payload)); err != nil {
			t.Fatalf("PutIfAbsent %d: %v", i, err)
		}
		if err := hs.Flush(ctx); err != nil {
			t.Fatalf("Flush %d: %v", i, err)
		}
	}
	indexes, err := raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	foundCompacted := false
	for _, info := range indexes {
		if strings.HasPrefix(info.Key, IndexesPrefix+"c-") {
			foundCompacted = true
		}
		// Footer/index objects are sealed and must not contain logical key text.
		rc, _, err := raw.Get(ctx, info.Key)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		if bytes.Contains(b, []byte("manifests/")) {
			t.Fatalf("encrypted index %s leaked logical key text", info.Key)
		}
	}
	if !foundCompacted {
		t.Fatalf("expected deterministic compacted history index, got %d indexes", len(indexes))
	}
	fresh := Wrap(raw)
	fresh.SetCipher(cipher)
	for i, key := range keys {
		rc, _, err := fresh.Get(ctx, key)
		if err != nil {
			t.Fatalf("Get after compaction %d: %v", i, err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !strings.HasPrefix(string(b), "member-") {
			t.Fatalf("member %d = %q", i, b)
		}
	}

	// Tombstone delete hides the object across a fresh wrapper; a later write
	// revives it and clears the tombstone.
	target := keys[0]
	if err := fresh.Delete(ctx, target); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := fresh.Get(ctx, target); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
	}
	again := Wrap(raw)
	again.SetCipher(cipher)
	if _, _, err := again.Get(ctx, target); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("fresh Get after tombstone = %v, want ErrNotFound", err)
	}
	if _, err := again.PutIfAbsent(ctx, target, bytes.NewReader([]byte("revived"))); err != nil {
		t.Fatalf("revive PutIfAbsent: %v", err)
	}
	if err := again.Flush(ctx); err != nil {
		t.Fatalf("revive Flush: %v", err)
	}
	rc, _, err := again.Get(ctx, target)
	if err != nil {
		t.Fatalf("revived Get: %v", err)
	}
	b, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(b) != "revived" {
		t.Fatalf("revived value = %q", b)
	}
}

func TestParseIndexRejectsMalformed(t *testing.T) {
	// Deterministic bytes, bad zstd/json, wrong version, out-of-bounds entry.
	for _, data := range [][]byte{
		nil,
		[]byte("not-zstd"),
	} {
		if _, err := ParseIndex(data, nil); err == nil {
			t.Fatalf("ParseIndex(%q) succeeded, want error", data)
		}
	}
	bad := IndexDoc{Version: 999}
	marshaled, _ := encodeIndexPayload(bad)
	if _, err := ParseIndex(marshaled, nil); err == nil {
		t.Fatal("ParseIndex accepted unsupported version")
	}
	bad = IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("a", 64),
		PackSize: 100,
		Entries: []Entry{{
			Key:       "commits/" + strings.Repeat("b", 64) + ".json",
			Kind:      KindCommit,
			Hash:      strings.Repeat("b", 64),
			Offset:    90,
			StoredLen: 50,
		}},
	}}}
	marshaled, _ = encodeIndexPayload(bad)
	if _, err := ParseIndex(marshaled, nil); err == nil {
		t.Fatal("ParseIndex accepted out-of-bounds entry")
	}
}

func TestEncodePackFooterRoundTripAndRecovery(t *testing.T) {
	ctx := context.Background()
	key := LogicalKey(KindDir, strings.Repeat("c", 64))
	payload := []byte("dir-sidecar-bytes")
	raw2, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw2)
	if _, err := hs.PutIfAbsent(ctx, key, bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	if err := hs.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	packs, err := raw2.List(ctx, PacksPrefix)
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs = %v err=%v", packs, err)
	}
	packHash := strings.TrimSuffix(strings.TrimPrefix(packs[0].Key, PacksPrefix), ".pack")
	entries, err := ReadPackFooter(ctx, raw2, packHash, packs[0].Size, nil)
	if err != nil || len(entries) != 1 || entries[0].Key != key {
		t.Fatalf("ReadPackFooter = %+v err=%v", entries, err)
	}
	// Missing pack returns an error, never panics.
	if _, err := ReadPackFooter(ctx, raw2, strings.Repeat("f", 64), 1<<20, nil); err == nil {
		t.Fatal("ReadPackFooter on missing pack succeeded")
	}
}

type shortRangeStore struct{ store.Store }

func (s shortRangeStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader([]byte{1, 2, 3})), nil
}

func TestReadPackFooterShortRangeReturnsError(t *testing.T) {
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPackFooter(context.Background(), shortRangeStore{Store: raw}, strings.Repeat("a", 64), 1024, nil); err == nil {
		t.Fatal("ReadPackFooter accepted a short trailer range")
	}
}

type trackingRangeStore struct {
	store.Store
	delay       time.Duration
	inFlight    *int32
	maxInFlight *int32
}

func (s trackingRangeStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	n := atomic.AddInt32(s.inFlight, 1)
	for {
		old := atomic.LoadInt32(s.maxInFlight)
		if n <= old || atomic.CompareAndSwapInt32(s.maxInFlight, old, n) {
			break
		}
	}
	time.Sleep(s.delay)
	rc, err := s.Store.GetRange(ctx, key, offset, length)
	atomic.AddInt32(s.inFlight, -1)
	return rc, err
}

func TestMetadataReadsRunConcurrently(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writer := Wrap(raw)
	var keys []string
	for i := 0; i < 8; i++ {
		hash := fmt.Sprintf("%060d%04d", i, i)
		key := LogicalKey(KindManifest, hash)
		keys = append(keys, key)
		if _, err := writer.PutIfAbsent(ctx, key, bytes.NewReader([]byte("payload-"+string(rune('a'+i))))); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var inFlight, maxInFlight int32
	slow := trackingRangeStore{Store: raw, delay: 20 * time.Millisecond, inFlight: &inFlight, maxInFlight: &maxInFlight}
	reader := Wrap(slow)
	if _, err := reader.List(ctx, "manifests/"); err != nil { // warm the index cache
		t.Fatal(err)
	}
	start := make(chan struct{})
	errc := make(chan error, len(keys))
	var wg sync.WaitGroup
	for _, key := range keys {
		key := key
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rc, _, err := reader.Get(ctx, key)
			if err != nil {
				errc <- err
				return
			}
			_, _ = io.ReadAll(rc)
			_ = rc.Close()
		}()
	}
	close(start)
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatalf("concurrent Get: %v", err)
	}
	if got := atomic.LoadInt32(&maxInFlight); got < 2 {
		t.Fatalf("metadata range reads serialized: maxInFlight=%d, want >=2", got)
	}
}

func TestRecipeKindIsPackedUnderManifestsNamespace(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	payload := []byte("recipe-bytes")
	hash := hashHex(payload)
	key := LogicalKey(KindRecipe, hash)
	if !strings.HasSuffix(key, ".rcp") || key != "manifests/"+hash+".rcp" {
		t.Fatalf("LogicalKey(recipe) = %q", key)
	}
	if kind, gotHash, ok := ParseLogicalKey(key); !ok || kind != KindRecipe || gotHash != hash {
		t.Fatalf("ParseLogicalKey(%q) = (%q,%q,%v)", key, kind, gotHash, ok)
	}
	if _, err := hs.PutIfAbsent(ctx, key, bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	if err := hs.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// Recipes share the manifests/ prefix with manifests (<hash>.zst); List
	// returns both, and a fresh wrapper resolves the recipe through the pack.
	fresh := Wrap(raw)
	infos, err := fresh.List(ctx, "manifests/")
	if err != nil || len(infos) != 1 || infos[0].Key != key {
		t.Fatalf("List manifests/ = %+v err=%v", infos, err)
	}
	rc, _, err := fresh.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("recipe payload = %q, want %q", got, payload)
	}
	packs, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs = %d err=%v", len(packs), err)
	}
	packHash := strings.TrimSuffix(strings.TrimPrefix(packs[0].Key, PacksPrefix), ".pack")
	entries, err := ReadPackFooter(ctx, raw, packHash, packs[0].Size, nil)
	if err != nil || len(entries) != 1 || entries[0].Kind != KindRecipe {
		t.Fatalf("pack footer entries = %+v err=%v", entries, err)
	}
}
