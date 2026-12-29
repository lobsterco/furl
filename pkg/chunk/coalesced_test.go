package chunk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"strings"
	"sync"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

type rangeCountingStore struct {
	store.Store
	mu            sync.Mutex
	rangeCalls    int
	prefetchCalls int
	prefetchKeys  []string
	corruptKey    string
}

func (s *rangeCountingStore) GetRange(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	s.rangeCalls++
	s.mu.Unlock()
	rc, err := s.Store.GetRange(ctx, key, off, length)
	if err != nil {
		return nil, err
	}
	if s.corruptKey == key {
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return nil, rerr
		}
		if len(data) > 0 {
			data[len(data)-1] ^= 0xff
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return rc, nil
}

func (s *rangeCountingStore) PrefetchGetURLs(ctx context.Context, keys []string) error {
	s.mu.Lock()
	s.prefetchCalls++
	s.prefetchKeys = append(s.prefetchKeys, keys...)
	s.mu.Unlock()
	return nil
}

func TestReadChunksCoalescedUsesFewRangeReadsAndVerifies(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wrapped := &rangeCountingStore{Store: base}
	w, err := NewPackWriter(wrapped)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 6<<20)
	rng := rand.New(rand.NewSource(77))
	_, _ = rng.Read(data)
	opts := Options{MinBytes: 8 << 10, AvgBytes: 32 << 10, MaxBytes: 96 << 10}
	var hashes []string
	var want [][]byte
	if _, _, err := ChunkReader(bytes.NewReader(data), opts, func(h [32]byte, raw []byte) error {
		cp := append([]byte(nil), raw...)
		if err := w.Add(h, cp); err != nil {
			return err
		}
		hashes = append(hashes, Hex(h))
		want = append(want, cp)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	packs := w.Packs()
	if len(packs) == 0 {
		t.Fatal("expected pack")
	}
	locs := map[string]Location{}
	for _, p := range packs {
		for _, e := range p.Entries {
			locs[e.Hash] = Location{
				PackHash: p.PackHash, Offset: e.Offset, StoredLen: e.StoredLen,
				RawLen: e.RawLen, Compression: e.Compression,
			}
		}
	}
	if len(want) < 20 {
		t.Fatalf("expected many chunks, got %d", len(want))
	}
	// Request in reverse order to ensure decoding follows hashes map, not assumption.
	req := make([]string, len(hashes))
	for i := range hashes {
		req[len(hashes)-1-i] = hashes[i]
	}
	wrapped.rangeCalls = 0
	wrapped.prefetchCalls = 0
	wrapped.prefetchKeys = nil
	got, err := ReadChunksCoalesced(ctx, wrapped, locs, req, nil, 8)
	if err != nil {
		t.Fatalf("ReadChunksCoalesced: %v", err)
	}
	if len(got) != len(hashes) {
		t.Fatalf("got %d chunks, want %d", len(got), len(hashes))
	}
	for i, h := range hashes {
		if !bytes.Equal(got[h], want[i]) {
			t.Fatalf("chunk %d mismatch", i)
		}
	}
	// Coalescing must issue far fewer range GETs than chunk count, and prefetch packs once.
	wrapped.mu.Lock()
	ranges := wrapped.rangeCalls
	prefetches := wrapped.prefetchCalls
	prefetchKeys := append([]string(nil), wrapped.prefetchKeys...)
	wrapped.mu.Unlock()
	if ranges == 0 || ranges >= len(hashes)/2 {
		t.Fatalf("rangeCalls = %d for %d chunks, want >0 and << chunks", ranges, len(hashes))
	}
	if prefetches != 1 {
		t.Fatalf("prefetchCalls = %d, want 1", prefetches)
	}
	for _, k := range prefetchKeys {
		if !strings.HasPrefix(k, "chunks/packs/") || !strings.HasSuffix(k, ".pack") {
			t.Fatalf("unexpected prefetch key %q", k)
		}
	}

	// Corruption must be detected (hash mismatch).
	packKey := "chunks/packs/" + packs[0].PackHash + ".pack"
	bad := &rangeCountingStore{Store: base, corruptKey: packKey}
	if _, err := ReadChunksCoalesced(ctx, bad, locs, []string{hashes[0]}, nil, 8); err == nil || !errors.Is(err, ErrCorruptChunk) {
		t.Fatalf("corrupt read err = %v, want ErrCorruptChunk", err)
	}
}

func TestReadChunksCoalescedEncrypted(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	for i := range key {
		key[i] = byte(i*7 + 3)
	}
	cipher, err := furlcrypto.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewPackWriterWithCipher(base, cipher)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 512<<10)
	rng := rand.New(rand.NewSource(99))
	_, _ = rng.Read(data)
	var hashes []string
	var want [][]byte
	opts := Options{MinBytes: 8 << 10, AvgBytes: 32 << 10, MaxBytes: 96 << 10, HashFunc: cipher.ChunkID}
	if _, _, err := ChunkReader(bytes.NewReader(data), opts, func(h [32]byte, raw []byte) error {
		cp := append([]byte(nil), raw...)
		if err := w.Add(h, cp); err != nil {
			return err
		}
		hashes = append(hashes, Hex(h))
		want = append(want, cp)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	locs := map[string]Location{}
	for _, p := range w.Packs() {
		for _, e := range p.Entries {
			locs[e.Hash] = Location{PackHash: p.PackHash, Offset: e.Offset, StoredLen: e.StoredLen, RawLen: e.RawLen, Compression: e.Compression}
		}
	}
	got, err := ReadChunksCoalesced(ctx, base, locs, hashes, cipher, 4)
	if err != nil {
		t.Fatalf("ReadChunksCoalesced encrypted: %v", err)
	}
	for i, h := range hashes {
		if !bytes.Equal(got[h], want[i]) {
			t.Fatalf("encrypted chunk %d mismatch", i)
		}
	}
	// Wrong cipher must fail.
	var badKey [32]byte
	badCipher, _ := furlcrypto.NewCipher(badKey)
	if _, err := ReadChunksCoalesced(ctx, base, locs, hashes, badCipher, 4); err == nil {
		t.Fatal("expected wrong-cipher decrypt failure")
	}
}
