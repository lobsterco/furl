package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lobsterco/furl/pkg/view"
)

func scanBenchEnvInt(name string, def int) int {
	if s := os.Getenv(name); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func writeScanBenchTree(b *testing.B, root, top string, count int) {
	b.Helper()
	dirs := count / 100
	if dirs < 1 {
		dirs = 1
	}
	for i := 0; i < count; i++ {
		rel := filepath.Join(top, fmt.Sprintf("mod%02d", i%dirs), fmt.Sprintf("f%05d.txt", i))
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(fmt.Sprintf("bench file %d\n", i)), 0o644); err != nil {
			b.Fatal(err)
		}
	}
}

func mutateScanBenchFile(b *testing.B, root, rel string, i int) {
	b.Helper()
	// Vary the size as well as mtime so rapid successive writes cannot look
	// unchanged to a stat cache with coarse timestamp resolution.
	data := make([]byte, i+1)
	for j := range data {
		data[j] = byte('a' + i%26)
	}
	if err := os.WriteFile(filepath.Join(root, rel), data, 0o644); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkScan benchmarks the working-tree scan path on a full checkout and
// on a sparse view checkout over the same large repository. It reports time
// and allocations so manifest-view skipping and streaming scans can be
// compared before/after. Sizes are configurable via FURL_BENCH_TOTAL_FILES and
// FURL_BENCH_VIEW_FILES.
func BenchmarkScan(b *testing.B) {
	ctx := context.Background()
	total := scanBenchEnvInt("FURL_BENCH_TOTAL_FILES", 20000)
	viewFiles := scanBenchEnvInt("FURL_BENCH_VIEW_FILES", 200)
	if viewFiles > total {
		viewFiles = total
	}
	dir := b.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()
	writeScanBenchTree(b, dir, "src", viewFiles)
	writeScanBenchTree(b, dir, "data", total-viewFiles)
	if _, err := r.Commit(ctx, "base", nil, false); err != nil {
		b.Fatal(err)
	}
	sparseDir, err := r.NewWorktree(ctx, "sparse", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		b.Fatal(err)
	}
	sr, err := Open(sparseDir)
	if err != nil {
		b.Fatal(err)
	}
	defer sr.Close()

	targetRel := filepath.Join("src", "mod00", "f00000.txt")

	b.Run("Full/Status", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := r.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SparseView/Status", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := sr.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("PathScoped/Status", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := r.StatusPaths(ctx, []string{"src"}); err != nil {
				b.Fatal(err)
			}
		}
	})
	fullSeq, sparseSeq := 0, 0
	b.Run("Full/Commit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			fullSeq++
			mutateScanBenchFile(b, dir, targetRel, fullSeq)
			if _, err := r.Commit(ctx, fmt.Sprintf("edit %d", fullSeq), nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SparseView/Commit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sparseSeq++
			mutateScanBenchFile(b, sparseDir, targetRel, sparseSeq)
			if _, err := sr.Commit(ctx, fmt.Sprintf("edit %d", sparseSeq), nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
}
