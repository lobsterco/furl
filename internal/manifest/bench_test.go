package manifest

import (
	"context"
	"testing"

	"github.com/lobsterco/furl/internal/store"
)

func BenchmarkManifestBuild10k(b *testing.B) {
	entries := mkEntries(10000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Build(entries); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkManifestDiff100kOneChange(b *testing.B) {
	ctx := context.Background()
	st, err := store.NewLocalFS(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	entries := mkEntries(100000)
	before, err := Build(entries)
	if err != nil {
		b.Fatal(err)
	}
	beforeHash, err := PersistAll(ctx, st, before)
	if err != nil {
		b.Fatal(err)
	}

	mod := make([]Entry, len(entries))
	copy(mod, entries)
	mod[len(mod)/2].FileHash = "deadbeef"
	after, err := Build(mod)
	if err != nil {
		b.Fatal(err)
	}
	afterHash, err := PersistAll(ctx, st, after)
	if err != nil {
		b.Fatal(err)
	}
	rootA, _ := Load(ctx, st, beforeHash)
	rootB, _ := Load(ctx, st, afterHash)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		changes, err := DiffManifests(ctx, st, rootA, rootB, beforeHash, afterHash)
		if err != nil || len(changes) != 1 {
			b.Fatalf("diff failed: len=%d err=%v", len(changes), err)
		}
	}
}
