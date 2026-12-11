package diff

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// FuzzBuiltInAdapters feeds arbitrary (often malformed) bytes into every
// built-in diff adapter to guarantee zero panics on corrupt notebooks, CSVs,
// SQLite files, Parquet files, PNGs, and arbitrary binary text.
func FuzzBuiltInAdapters(f *testing.F) {
	f.Add([]byte("a\nb\n"), []byte("a\nc\n"))
	f.Add([]byte(`{"cells":[{"cell_type":"code","source":["x=1"]}]}`), []byte(`{"cells":[]}`))
	f.Add([]byte("id,v\n1,2\n"), []byte("id,v,w\n1,3,4\n"))
	f.Add([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte("not a png"))
	f.Add([]byte("PAR1garbagePAR1"), []byte("SQLite format 3\x00bad"))

	f.Fuzz(func(t *testing.T, oldBytes, newBytes []byte) {
		if len(oldBytes) > 32768 || len(newBytes) > 32768 {
			return
		}
		dir := t.TempDir()
		oldPath := filepath.Join(dir, "old")
		newPath := filepath.Join(dir, "new")
		scratch := filepath.Join(dir, "scratch")
		if err := os.MkdirAll(scratch, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(oldPath, oldBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(newPath, newBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()

		// None of these may panic; errors on malformed inputs are fine.
		_, _ = TextAdapter(ctx, oldPath, newPath, "f.txt", scratch)
		_, _ = BinaryAdapter(ctx, oldPath, newPath, "f.bin", scratch)
		_, _ = CSVAdapter(ctx, oldPath, newPath, "f.csv", scratch)
		_, _ = IPYNBAdapter(ctx, oldPath, newPath, "f.ipynb", scratch)
		_, _ = ImageAdapter(ctx, oldPath, newPath, "f.png", scratch)
		_, _ = ParquetAdapter(ctx, oldPath, newPath, "f.parquet", scratch)
		_, _ = SQLiteAdapter(ctx, oldPath, newPath, "f.sqlite", scratch)
		_, _ = SafetensorsAdapter(ctx, oldPath, newPath, "f.safetensors", scratch)
		_, _ = JSONAdapter(ctx, oldPath, newPath, "f.json", scratch)
		_, _ = SVGAdapter(ctx, oldPath, newPath, "f.svg", scratch)
		_, _ = AudioAdapter(ctx, oldPath, newPath, "f.wav", scratch)
		_, _ = ArchiveAdapter(ctx, oldPath, newPath, "f.zip", scratch)
		_, _ = ArchiveAdapter(ctx, oldPath, newPath, "f.tar.gz", scratch)
		_, _ = PDFAdapter(ctx, oldPath, newPath, "f.pdf", scratch)
		_, _ = NPYAdapter(ctx, oldPath, newPath, "f.npy", scratch)
		_, _ = NPYAdapter(ctx, oldPath, newPath, "f.npz", scratch)
	})
}
