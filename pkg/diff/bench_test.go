package diff

import (
	"context"
	"database/sql"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
)

func BenchmarkTextAdapter1000Lines(b *testing.B) {
	dir := b.TempDir()
	var a, c strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&a, "line %04d content\n", i)
		if i == 500 {
			fmt.Fprintf(&c, "line %04d MODIFIED\n", i)
		} else {
			fmt.Fprintf(&c, "line %04d content\n", i)
		}
	}
	p1 := filepath.Join(dir, "a.txt")
	p2 := filepath.Join(dir, "b.txt")
	_ = os.WriteFile(p1, []byte(a.String()), 0o644)
	_ = os.WriteFile(p2, []byte(c.String()), 0o644)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := TextAdapter(ctx, p1, p2, "a.txt", dir); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTextAdapter10000LinesSmallEdit(b *testing.B) {
	dir := b.TempDir()
	var a, c strings.Builder
	for i := 0; i < 10000; i++ {
		if i == 2500 || i == 7500 {
			fmt.Fprintf(&a, "line %05d content\n", i)
			fmt.Fprintf(&c, "line %05d MODIFIED\n", i)
		} else {
			fmt.Fprintf(&a, "line %05d content\n", i)
			fmt.Fprintf(&c, "line %05d content\n", i)
		}
	}
	p1 := filepath.Join(dir, "a.txt")
	p2 := filepath.Join(dir, "b.txt")
	_ = os.WriteFile(p1, []byte(a.String()), 0o644)
	_ = os.WriteFile(p2, []byte(c.String()), 0o644)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := TextAdapter(ctx, p1, p2, "a.txt", dir); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCSVAdapter5000Rows(b *testing.B) {
	dir := b.TempDir()
	var a, c strings.Builder
	a.WriteString("id,feature,label\n")
	c.WriteString("id,feature,label\n")
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&a, "%d,%.4f,%d\n", i, float64(i)*0.1, i%2)
		if i == 2500 {
			fmt.Fprintf(&c, "%d,999.0,%d\n", i, i%2)
		} else {
			fmt.Fprintf(&c, "%d,%.4f,%d\n", i, float64(i)*0.1, i%2)
		}
	}
	p1 := filepath.Join(dir, "a.csv")
	p2 := filepath.Join(dir, "b.csv")
	_ = os.WriteFile(p1, []byte(a.String()), 0o644)
	_ = os.WriteFile(p2, []byte(c.String()), 0o644)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := CSVAdapter(ctx, p1, p2, "a.csv", dir); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParquetAdapter10kRows(b *testing.B) {
	dir := b.TempDir()
	rows := make([]parquetRow, 10000)
	for i := range rows {
		rows[i] = parquetRow{ID: int64(i), Score: float64(i) * 0.01}
	}
	p1 := filepath.Join(dir, "a.parquet")
	p2 := filepath.Join(dir, "b.parquet")
	if err := parquet.WriteFile(p1, rows); err != nil {
		b.Fatal(err)
	}
	if err := parquet.WriteFile(p2, append(rows, parquetRow{ID: 10000, Score: 1.0})); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ParquetAdapter(ctx, p1, p2, "a.parquet", dir); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSQLiteAdapter(b *testing.B) {
	dir := b.TempDir()
	mk := func(name string, rows int) string {
		p := filepath.Join(dir, name)
		db, err := sql.Open("sqlite", "file:"+p)
		if err != nil {
			b.Fatal(err)
		}
		defer db.Close()
		_, _ = db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, val TEXT)`)
		tx, _ := db.Begin()
		stmt, _ := tx.Prepare(`INSERT INTO items (id, val) VALUES (?, ?)`)
		for i := 0; i < rows; i++ {
			_, _ = stmt.Exec(i, fmt.Sprintf("v%d", i))
		}
		_ = stmt.Close()
		_ = tx.Commit()
		return p
	}
	p1 := mk("a.db", 1000)
	p2 := mk("b.db", 1050)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := SQLiteAdapter(ctx, p1, p2, "a.db", dir); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkImageAdapter256x256(b *testing.B) {
	dir := b.TempDir()
	mk := func(name string, diffPx int) string {
		img := image.NewRGBA(image.Rect(0, 0, 256, 256))
		for y := 0; y < 256; y++ {
			for x := 0; x < 256; x++ {
				img.Set(x, y, color.RGBA{R: 40, G: 80, B: 120, A: 255})
			}
		}
		for i := 0; i < diffPx; i++ {
			img.Set(i%256, i/256, color.RGBA{R: 255, A: 255})
		}
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			b.Fatal(err)
		}
		_ = png.Encode(f, img)
		_ = f.Close()
		return p
	}
	p1 := mk("a.png", 0)
	p2 := mk("b.png", 500)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ImageAdapter(ctx, p1, p2, "a.png", dir); err != nil {
			b.Fatal(err)
		}
	}
}
