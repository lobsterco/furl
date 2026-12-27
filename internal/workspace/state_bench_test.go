package workspace

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
)

func buildStateBenchDB(b *testing.B, statRows, packRows int, pendingUpdates int) *DB {
	b.Helper()
	root := b.TempDir()
	db, err := OpenState(root)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	rows := make([]StatRow, statRows)
	hash := strings.Repeat("a", 64)
	chunkHash := strings.Repeat("b", 64)
	for i := range rows {
		rows[i] = StatRow{
			CheckoutID: "c1",
			Path:       fmt.Sprintf("data/mod%03d/file-%06d.txt", i/100, i),
			MtimeNS:    int64(i),
			Size:       int64(i),
			Inode:      int64(i + 1),
			Mode:       0o644,
			FileHash:   hash,
			Chunks:     []string{chunkHash},
		}
	}
	if err := db.FlushStats(rows); err != nil {
		b.Fatal(err)
	}
	updates := make([]StatRow, pendingUpdates)
	for i := range updates {
		updates[i] = StatRow{
			CheckoutID: "c1",
			Path:       fmt.Sprintf("data/mod%03d/file-%06d.txt", (i%statRows)/100, i%statRows),
			MtimeNS:    int64(i + 1),
			Size:       int64(i + 2),
			Inode:      int64(i + 2),
			Mode:       0o644,
			FileHash:   hash,
			Chunks:     []string{chunkHash},
		}
	}
	if len(updates) > 0 {
		if err := db.FlushStats(updates); err != nil {
			b.Fatal(err)
		}
	}
	if packRows > 0 {
		pack := strings.Repeat("c", 64)
		locRows := make([]ChunkLocationRow, packRows)
		for i := range locRows {
			locRows[i] = ChunkLocationRow{
				Hash:     fmt.Sprintf("%064x", i),
				Location: chunk.Location{PackHash: pack, Offset: int64(i), StoredLen: 10, RawLen: 20, Compression: 1},
				Source:   "remote",
			}
		}
		if err := db.PutChunkLocations(locRows); err != nil {
			b.Fatal(err)
		}
	}
	return db
}

func BenchmarkStatStream(b *testing.B) {
	for _, tc := range []struct {
		name    string
		rows    int
		updates int
	}{
		{"10k", 10000, 0},
		{"10k+1kLog", 10000, 1000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			db := buildStateBenchDB(b, tc.rows, 0, tc.updates)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s, err := db.OpenStatStreamSlim("c1")
				if err != nil {
					b.Fatal(err)
				}
				n := 0
				for s.Next() {
					n++
				}
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
				if n != tc.rows {
					b.Fatalf("rows = %d, want %d", n, tc.rows)
				}
			}
		})
	}
}

func BenchmarkPackLookupBatch(b *testing.B) {
	db := buildStateBenchDB(b, 0, 10000, 0)
	hashes := make([]string, 1000)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("%064x", i*7%10000)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := db.ChunkLocationsWithSource(hashes)
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(hashes) {
			b.Fatalf("found %d, want %d", len(got), len(hashes))
		}
	}
}

func BenchmarkKnownChunks(b *testing.B) {
	db := buildStateBenchDB(b, 0, 10000, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		known, err := db.KnownChunks()
		if err != nil {
			b.Fatal(err)
		}
		if len(known) != 10000 {
			b.Fatalf("known = %d", len(known))
		}
	}
}
