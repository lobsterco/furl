package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
)

// buildColdIndexBenchmarkStore creates a packed history store with entries
// spread across 1000-entry packs, one active cumulative index covering all
// packs, and supersededDocs corrupt legacy index objects listed in the active
// index's Supersedes. If cold loading ever reads a superseded document, the
// corrupt payload makes it fail loudly instead of silently inflating memory.
func buildColdIndexBenchmarkStore(tb testing.TB, entries, supersededDocs int) (store.Store, string) {
	tb.Helper()
	ctx := context.Background()
	raw, err := store.NewLocalFS(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	const perPack = 1000
	var (
		packs     []IndexPack
		sampleKey string
	)
	for p := 0; p*perPack < entries; p++ {
		count := perPack
		if rem := entries - p*perPack; rem < count {
			count = rem
		}
		members := make([]packMember, 0, count)
		for i := 0; i < count; i++ {
			idx := p*perPack + i
			payload := []byte(fmt.Sprintf("cold index benchmark member %06d", idx))
			hash := hashHex(payload)
			key := LogicalKey(KindCommit, hash)
			members = append(members, packMember{key: key, kind: KindCommit, hash: hash, plain: payload})
			sampleKey = key
		}
		rawPack, info, err := encodePack(members, nil)
		if err != nil {
			tb.Fatalf("encodePack: %v", err)
		}
		if _, err := raw.PutIfAbsent(ctx, PacksPrefix+info.PackHash+".pack", bytes.NewReader(rawPack)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			tb.Fatalf("put pack: %v", err)
		}
		packs = append(packs, IndexPack{PackHash: info.PackHash, PackSize: info.PackSize, Entries: info.Entries})
	}
	var supersedes []string
	for i := 0; i < supersededDocs; i++ {
		key := fmt.Sprintf("%slegacy-%04d.idx", IndexesPrefix, i)
		if _, err := raw.PutIfAbsent(ctx, key, bytes.NewReader([]byte("corrupt superseded index should never be parsed"))); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			tb.Fatalf("put legacy index: %v", err)
		}
		supersedes = append(supersedes, key)
	}
	if supersededDocs > 0 {
		time.Sleep(5 * time.Millisecond)
	}
	doc := IndexDoc{Version: IndexVersion, Packs: packs, Supersedes: supersedes}
	if _, _, err := writeIndexObject(ctx, raw, doc, "c-", nil); err != nil {
		tb.Fatalf("write active index: %v", err)
	}
	return raw, sampleKey
}

func TestColdIndexLoadWithManySupersededIndexes(t *testing.T) {
	raw, key := buildColdIndexBenchmarkStore(t, 2000, 50)
	hs := Wrap(raw)
	rc, _, err := hs.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("cold Get: %v", err)
	}
	_, _ = io.Copy(io.Discard, rc)
	_ = rc.Close()
}

func BenchmarkColdIndexLoad(b *testing.B) {
	for _, sc := range []struct {
		name       string
		superseded int
	}{
		{name: "ActiveOnly", superseded: 0},
		{name: "With32Superseded", superseded: 32},
	} {
		b.Run(sc.name, func(b *testing.B) {
			raw, key := buildColdIndexBenchmarkStore(b, 20000, sc.superseded)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				hs := Wrap(raw)
				rc, _, err := hs.Get(ctx, key)
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, rc)
				_ = rc.Close()
			}
		})
	}
}
