package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/view"
)

// scanMatrixShapes lists the pathological tree shapes exercised by
// BenchmarkScanMatrix. FURL_BENCH_MATRIX_SHAPES can narrow the set to
// comma-separated names (balanced, wide, deep, skewed, unicode).
func scanMatrixShapes() []string {
	all := []string{"balanced", "wide", "deep", "skewed", "unicode"}
	raw := strings.TrimSpace(os.Getenv("FURL_BENCH_MATRIX_SHAPES"))
	if raw == "" {
		return all
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return all
	}
	return out
}

func scanMatrixTotal() int {
	return scanBenchEnvInt("FURL_BENCH_MATRIX_FILES", 10000)
}

func scanMatrixViewFiles(total int) int {
	v := scanBenchEnvInt("FURL_BENCH_MATRIX_VIEW_FILES", 200)
	if v > total {
		v = total
	}
	if v < 1 {
		v = 1
	}
	return v
}

func scanMatrixSrcPath(i, count int) string {
	dirs := count / 100
	if dirs < 1 {
		dirs = 1
	}
	return filepath.Join("src", fmt.Sprintf("mod%02d", i%dirs), fmt.Sprintf("f%05d.txt", i))
}

// scanMatrixDeepPath builds a 16-level directory chain while keeping the
// number of unique directories bounded (first ten levels derive from the
// file index, the remaining six are shared tails).
func scanMatrixDeepPath(i int) string {
	parts := []string{"data"}
	v := i % 1024
	for level := 0; level < 10; level++ {
		parts = append(parts, fmt.Sprintf("l%02d", v&1))
		v >>= 1
	}
	for level := 0; level < 6; level++ {
		parts = append(parts, fmt.Sprintf("deep%d", level))
	}
	parts = append(parts, fmt.Sprintf("f%05d.txt", i))
	return filepath.Join(parts...)
}

func scanMatrixUnicodePath(i int) string {
	return filepath.Join("data",
		fmt.Sprintf("日本語モジュール%02d", i%25),
		fmt.Sprintf("café-naïve-résumé-%06d-αβγδεζηθικλμνξοπρστυφχψω-long-τμήμα-파일-%05d.txt", i, i))
}

func scanMatrixDataPath(shape string, i, count int) string {
	switch shape {
	case "wide":
		return filepath.Join("data", "flat", fmt.Sprintf("f%06d.txt", i))
	case "deep":
		return scanMatrixDeepPath(i)
	case "skewed":
		giant := count * 4 / 5
		if i < giant {
			return filepath.Join("data", "giant", fmt.Sprintf("f%05d.txt", i))
		}
		return filepath.Join("data", fmt.Sprintf("mod%04d", i-giant), "one.txt")
	case "unicode":
		return scanMatrixUnicodePath(i)
	default:
		dirs := count / 100
		if dirs < 1 {
			dirs = 1
		}
		return filepath.Join("data", fmt.Sprintf("mod%02d", i%dirs), fmt.Sprintf("f%05d.txt", i))
	}
}

func writeScanMatrixFile(tb testing.TB, root, rel string, data []byte) {
	tb.Helper()
	abs := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		tb.Fatal(err)
	}
}

func scanMatrixContent(i int) []byte {
	return []byte(fmt.Sprintf("matrix file %d\n", i))
}

type scanMatrixFixture struct {
	shape      string
	dir        string
	r          *Repo
	sparseDir  string
	sr         *Repo
	srcFiles   []string
	dataFiles  []string
	dataPrefix string
	toggleRel  string
	seq        int
}

func (f *scanMatrixFixture) nextSeq() int {
	f.seq++
	return f.seq
}

// buildScanMatrixFixture builds a committed repository shaped according to
// shape with total files (viewFiles under src/, the rest under data/), plus a
// sparse secondary checkout scoped to src/**.
func buildScanMatrixFixture(tb testing.TB, shape string, total, viewFiles int) *scanMatrixFixture {
	tb.Helper()
	ctx := context.Background()
	dir := tb.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = r.Close() })

	f := &scanMatrixFixture{shape: shape, dir: dir, r: r, dataPrefix: "data", toggleRel: filepath.Join("tog", "entry")}
	for i := 0; i < viewFiles; i++ {
		rel := scanMatrixSrcPath(i, viewFiles)
		writeScanMatrixFile(tb, dir, rel, scanMatrixContent(i))
		f.srcFiles = append(f.srcFiles, rel)
	}
	dataCount := total - viewFiles
	if dataCount < 0 {
		dataCount = 0
	}
	for i := 0; i < dataCount; i++ {
		rel := scanMatrixDataPath(shape, i, dataCount)
		writeScanMatrixFile(tb, dir, rel, scanMatrixContent(i))
		f.dataFiles = append(f.dataFiles, rel)
	}
	writeScanMatrixFile(tb, dir, f.toggleRel, []byte("file form\n"))

	if _, err := r.Commit(ctx, "matrix base", nil, false); err != nil {
		tb.Fatal(err)
	}
	sparseDir, err := r.NewWorktree(ctx, "matrix-sparse", "", view.ViewSpec{Include: []string{"src/**"}})
	if err != nil {
		tb.Fatal(err)
	}
	sr, err := Open(sparseDir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = sr.Close() })
	f.sparseDir = sparseDir
	f.sr = sr
	return f
}

func (f *scanMatrixFixture) clearStatCache(tb testing.TB) {
	tb.Helper()
	if _, err := f.r.DB.SQL().Exec(`DELETE FROM stat_cache WHERE checkout_id = ?`, f.r.checkoutID()); err != nil {
		tb.Fatal(err)
	}
}

func scanMatrixMutation(iter int, rel string) []byte {
	// Vary the size as well as the content: a stat cache with coarse mtime
	// resolution must still see every iteration as a change.
	pad := strings.Repeat("x", iter%1000+1)
	return []byte(fmt.Sprintf("matrix edit %d for %s\n%s", iter, rel, pad))
}

func (f *scanMatrixFixture) mutate(tb testing.TB, rel string) {
	tb.Helper()
	writeScanMatrixFile(tb, f.dir, rel, scanMatrixMutation(f.nextSeq(), rel))
}

func (f *scanMatrixFixture) benchOps(b *testing.B) {
	ctx := context.Background()

	b.Run("Status/Full", func(b *testing.B) {
		if _, err := f.r.Status(ctx); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := f.r.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Status/PathScoped/Narrow", func(b *testing.B) {
		if _, err := f.r.StatusPaths(ctx, []string{"src"}); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := f.r.StatusPaths(ctx, []string{"src"}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Status/PathScoped/Wide", func(b *testing.B) {
		if _, err := f.r.StatusPaths(ctx, []string{f.dataPrefix}); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := f.r.StatusPaths(ctx, []string{f.dataPrefix}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Status/SparseView", func(b *testing.B) {
		if _, err := f.sr.Status(ctx); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := f.sr.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Diff/WorkingTreeOneChange", func(b *testing.B) {
		if len(f.srcFiles) == 0 {
			b.Skip("no src files")
		}
		rel := f.srcFiles[0]
		abs := filepath.Join(f.dir, rel)
		orig, err := os.ReadFile(abs)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := f.r.Diff(ctx, DiffOptions{DisablePlugins: true}); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if err := os.WriteFile(abs, []byte(fmt.Sprintf("diff edit %d\n%s", i, strings.Repeat("x", i%1000+1))), 0o644); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			if _, err := f.r.Diff(ctx, DiffOptions{DisablePlugins: true}); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if err := os.WriteFile(abs, orig, 0o644); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	})
	b.Run("Status/Cold", func(b *testing.B) {
		if _, err := f.r.Status(ctx); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			f.clearStatCache(b)
			b.StartTimer()
			if _, err := f.r.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Commit/OneFile", func(b *testing.B) {
		if len(f.dataFiles) == 0 {
			b.Skip("no data files")
		}
		rel := f.dataFiles[0]
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			f.mutate(b, rel)
			b.StartTimer()
			if _, err := f.r.Commit(ctx, fmt.Sprintf("one file %d", f.seq), nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Commit/Batch64", func(b *testing.B) {
		batch := 64
		if len(f.dataFiles) < batch {
			batch = len(f.dataFiles)
		}
		if batch == 0 {
			b.Skip("no data files")
		}
		// Reserve files used by the single-file benchmark.
		pool := f.dataFiles
		if len(pool) > 1 {
			pool = pool[1:]
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			for j := 0; j < batch; j++ {
				f.mutate(b, pool[j%len(pool)])
			}
			b.StartTimer()
			if _, err := f.r.Commit(ctx, fmt.Sprintf("batch %d", f.seq), nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Commit/Delete32", func(b *testing.B) {
		const batch = 32
		if len(f.dataFiles) == 0 {
			b.Skip("no data files")
		}
		poolSize := len(f.dataFiles)
		pool := append([]string(nil), f.dataFiles...)
		// Benchmark functions are invoked once with N=1 and then with the
		// calibrated N, so restore files deleted by a previous invocation.
		restored := false
		for _, rel := range pool {
			if _, err := os.Stat(filepath.Join(f.dir, rel)); os.IsNotExist(err) {
				writeScanMatrixFile(b, f.dir, rel, scanMatrixContent(0))
				restored = true
			}
		}
		if restored {
			if _, err := f.r.Commit(ctx, "restore deleted files", nil, false); err != nil {
				b.Fatal(err)
			}
		}
		var deleted []string
		step := batch
		if len(pool) < step {
			step = len(pool)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if len(pool) < step {
				b.StopTimer()
				for _, rel := range deleted {
					writeScanMatrixFile(b, f.dir, rel, scanMatrixContent(0))
				}
				if _, err := f.r.Commit(ctx, "replenish", nil, false); err != nil {
					b.Fatal(err)
				}
				pool = append(pool[:0], f.dataFiles[:poolSize]...)
				deleted = deleted[:0]
				b.StartTimer()
			}
			b.StopTimer()
			take := pool[len(pool)-step:]
			pool = pool[:len(pool)-step]
			for _, rel := range take {
				if err := os.Remove(filepath.Join(f.dir, rel)); err != nil {
					b.Fatal(err)
				}
			}
			deleted = append(deleted, take...)
			b.StartTimer()
			if _, err := f.r.Commit(ctx, fmt.Sprintf("delete %d", i), nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Commit/FileDirTransition", func(b *testing.B) {
		abs := filepath.Join(f.dir, f.toggleRel)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			info, err := os.Stat(abs)
			if err != nil {
				b.Fatal(err)
			}
			if info.IsDir() {
				if err := os.RemoveAll(abs); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(abs, []byte(fmt.Sprintf("file form %d\n", i)), 0o644); err != nil {
					b.Fatal(err)
				}
			} else {
				if err := os.Remove(abs); err != nil {
					b.Fatal(err)
				}
				if err := os.MkdirAll(abs, 0o755); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(abs, "child.txt"), []byte(fmt.Sprintf("dir form %d\n", i)), 0o644); err != nil {
					b.Fatal(err)
				}
			}
			b.StartTimer()
			if _, err := f.r.Commit(ctx, fmt.Sprintf("transition %d", i), nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Status/DirtyHeavy", func(b *testing.B) {
		if len(f.srcFiles) == 0 {
			b.Skip("no src files")
		}
		count := len(f.srcFiles) / 4
		if count < 1 {
			count = 1
		}
		if count > 100 {
			count = 100
		}
		dirty := f.srcFiles[:count]
		if _, err := f.r.Status(ctx); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			for _, rel := range dirty {
				f.mutate(b, rel)
			}
			b.StartTimer()
			if _, err := f.r.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkScanMatrix benchmarks status, diff, and commit across pathological
// tree shapes (balanced, wide flat directory, deep nesting, skewed modules,
// unicode/long paths) and checkout scopes (full, path-scoped, sparse worktree,
// cold stat cache, dirty-heavy). Sizes are configurable via
// FURL_BENCH_MATRIX_FILES, FURL_BENCH_MATRIX_VIEW_FILES, and
// FURL_BENCH_MATRIX_SHAPES.
func BenchmarkScanMatrix(b *testing.B) {
	total := scanMatrixTotal()
	viewFiles := scanMatrixViewFiles(total)
	for _, shape := range scanMatrixShapes() {
		shape := shape
		b.Run(shape, func(b *testing.B) {
			f := buildScanMatrixFixture(b, shape, total, viewFiles)
			f.benchOps(b)
		})
	}
}

func writeScanMatrixNoise(tb testing.TB, path string, size int) {
	tb.Helper()
	buf := make([]byte, size)
	state := uint64(0x9e3779b97f4a7c15)
	for i := 0; i < len(buf); i += 8 {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		z ^= z >> 31
		for j := 0; j < 8 && i+j < len(buf); j++ {
			buf[i+j] = byte(z >> (8 * j))
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		tb.Fatal(err)
	}
}

// BenchmarkScanExtras covers cases outside the shape matrix: ignored-heavy
// working trees, chunk-heavy large files, and a full secondary worktree.
func BenchmarkScanExtras(b *testing.B) {
	ctx := context.Background()
	total := scanBenchEnvInt("FURL_BENCH_EXTRAS_FILES", 5000)
	chunkMB := scanBenchEnvInt("FURL_BENCH_CHUNK_MB", 8)

	b.Run("IgnoredHeavy", func(b *testing.B) {
		dir := b.TempDir()
		r, err := Init(dir, "", "", false)
		if err != nil {
			b.Fatal(err)
		}
		defer r.Close()
		for i := 0; i < total; i++ {
			rel := filepath.Join("src", fmt.Sprintf("mod%02d", i%50), fmt.Sprintf("f%05d.txt", i))
			writeScanMatrixFile(b, dir, rel, scanMatrixContent(i))
		}
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored/**\n*.tmp\n"), 0o644); err != nil {
			b.Fatal(err)
		}
		for i := 0; i < total; i++ {
			rel := filepath.Join("ignored", fmt.Sprintf("mod%02d", i%50), fmt.Sprintf("f%05d.tmp", i))
			writeScanMatrixFile(b, dir, rel, scanMatrixContent(i))
		}
		if _, err := r.Commit(ctx, "ignored base", nil, false); err != nil {
			b.Fatal(err)
		}
		if _, err := r.Status(ctx); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := r.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ChunkHeavy", func(b *testing.B) {
		dir := b.TempDir()
		r, err := Init(dir, "", "", false)
		if err != nil {
			b.Fatal(err)
		}
		defer r.Close()
		for i := 0; i < 200; i++ {
			rel := filepath.Join("src", fmt.Sprintf("f%04d.txt", i))
			writeScanMatrixFile(b, dir, rel, scanMatrixContent(i))
		}
		bigRel := filepath.Join("weights", "model.bin")
		writeScanMatrixNoise(b, filepath.Join(dir, bigRel), chunkMB<<20)
		if _, err := r.Commit(ctx, "chunk base", nil, false); err != nil {
			b.Fatal(err)
		}
		b.Run("Status", func(b *testing.B) {
			if _, err := r.Status(ctx); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := r.Status(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("StatusCold", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if _, err := r.DB.SQL().Exec(`DELETE FROM stat_cache WHERE checkout_id = ?`, r.checkoutID()); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if _, err := r.Status(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
		chunkSeq := 0
		b.Run("CommitOneFile", func(b *testing.B) {
			rel := filepath.Join("src", "f0000.txt")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				chunkSeq++
				b.StopTimer()
				writeScanMatrixFile(b, dir, rel, []byte(fmt.Sprintf("edit %d\n%s", chunkSeq, strings.Repeat("x", chunkSeq%1000+1))))
				b.StartTimer()
				if _, err := r.Commit(ctx, fmt.Sprintf("chunk edit %d", chunkSeq), nil, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	})

	b.Run("FullWorktree", func(b *testing.B) {
		dir := b.TempDir()
		r, err := Init(dir, "", "", false)
		if err != nil {
			b.Fatal(err)
		}
		defer r.Close()
		for i := 0; i < total; i++ {
			rel := filepath.Join("src", fmt.Sprintf("mod%02d", i%50), fmt.Sprintf("f%05d.txt", i))
			writeScanMatrixFile(b, dir, rel, scanMatrixContent(i))
		}
		if _, err := r.Commit(ctx, "worktree base", nil, false); err != nil {
			b.Fatal(err)
		}
		wtDir, err := r.NewWorktree(ctx, "full-wt", "", view.FullSpec())
		if err != nil {
			b.Fatal(err)
		}
		wr, err := Open(wtDir)
		if err != nil {
			b.Fatal(err)
		}
		defer wr.Close()
		if _, err := wr.Status(ctx); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := wr.Status(ctx); err != nil {
				b.Fatal(err)
			}
		}
	})
}
