package diff

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pngWithHeaderDimensions(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // color type RGB
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(ihdr)))
	chunk.WriteString("IHDR")
	chunk.Write(ihdr)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte("IHDR"))
	_, _ = crc.Write(ihdr)
	_ = binary.Write(&chunk, binary.BigEndian, crc.Sum32())
	buf.Write(chunk.Bytes())
	return buf.Bytes()
}

func TestImageAdapterRejectsOversizedDimensions(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		w, h uint32
	}{
		{"huge-dimension", 16385, 1},
		{"huge-area", 5000, 5001},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".png")
			if err := os.WriteFile(p, pngWithHeaderDimensions(t, tc.w, tc.h), 0o644); err != nil {
				t.Fatal(err)
			}
			fd, err := ImageAdapter(context.Background(), "", p, tc.name+".png", dir)
			if err != nil {
				t.Fatalf("ImageAdapter returned error instead of safe fallback: %v", err)
			}
			if fd.Adapter != "binary" {
				t.Fatalf("adapter = %q, want binary fallback", fd.Adapter)
			}
			if fd.Warning == "" {
				t.Fatal("expected fallback warning describing rejected image")
			}
		})
	}
}

func TestImageAdapterScratchNamesDoNotCollide(t *testing.T) {
	dir := t.TempDir()
	scratch := t.TempDir()
	mk := func(name string, shade uint8) string {
		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		for y := 0; y < 4; y++ {
			for x := 0; x < 4; x++ {
				img.SetRGBA(x, y, color.RGBA{R: shade, G: 20, B: 30, A: 255})
			}
		}
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old1 := mk("old1.png", 1)
	new1 := mk("new1.png", 2)
	old2 := mk("old2.png", 3)
	new2 := mk("new2.png", 4)

	fd1, err := ImageAdapter(context.Background(), old1, new1, "a/plot.png", scratch)
	if err != nil {
		t.Fatal(err)
	}
	fd2, err := ImageAdapter(context.Background(), old2, new2, "b/plot.png", scratch)
	if err != nil {
		t.Fatal(err)
	}
	f1, f2 := fd1.Sections[0].DiffFile, fd2.Sections[0].DiffFile
	if f1 == "" || f2 == "" || f1 == f2 {
		t.Fatalf("same-basename images collided in scratch: %q vs %q", f1, f2)
	}
}

func TestSQLiteAdapterEscapesQuotedTableNameAndPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub #1?x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, rows int) string {
		p := filepath.Join(dir, name)
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: p}).String())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TABLE "weird""name" (id INTEGER PRIMARY KEY, val TEXT)`); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < rows; i++ {
			if _, err := db.Exec(`INSERT INTO "weird""name" (id, val) VALUES (?, ?)`, i, fmt.Sprintf("v%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	oldPath := mk("old%db.sqlite", 1)
	newPath := mk("new#db.sqlite", 2)

	fd, err := SQLiteAdapter(context.Background(), oldPath, newPath, "weird.db", t.TempDir())
	if err != nil {
		t.Fatalf("SQLiteAdapter: %v", err)
	}
	if fd.Stats["rows_before"].(int64) != 1 || fd.Stats["rows_after"].(int64) != 2 {
		t.Fatalf("stats = %+v", fd.Stats)
	}
	found := false
	for _, s := range fd.Sections {
		if s.Kind == KindTable {
			for _, row := range s.Rows {
				if len(row) > 0 && row[0] == `weird"name` {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("quoted table name missing from row count diff: %+v", fd.Sections)
	}
}

func TestResolveDeterministicOverCommands(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "data.file", "hello\n")
	cfg := Config{Commands: map[string]string{
		"*":    "builtin:binary",
		"*.f*": "builtin:text",
	}}
	firstName, _, _, _ := Resolve(p, cfg)
	for i := 0; i < 50; i++ {
		name, _, _, _ := Resolve(p, cfg)
		if name != firstName {
			t.Fatalf("Resolve not deterministic: %q vs %q", name, firstName)
		}
	}
	// Keys are sorted, so the lexicographically first matching pattern wins.
	if firstName != "binary" {
		t.Fatalf("deterministic winner = %q, want binary from '*'", firstName)
	}
}

func TestWebHandlerRejectsNonRegularAsset(t *testing.T) {
	dir := t.TempDir()
	report := Report{Version: 1, Files: []FileDiff{{
		Version: 1, Adapter: "image", Path: "x.png", Status: StatusModified,
		Sections: []Section{{Kind: KindImage, NewFile: dir}},
	}}}
	h, err := WebHandler(report)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/diff", nil)
	req.Host = "127.0.0.1"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/api/diff status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "/assets/") {
		t.Fatalf("directory path was registered as an asset: %s", rec.Body.String())
	}
}

func TestWebHandlerHostCheck(t *testing.T) {
	h, err := WebHandler(Report{Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"127.0.0.1:1", "localhost", "[::1]:8080"} {
		req := httptest.NewRequest("GET", "/api/diff", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("host %q status=%d, want 200", host, rec.Code)
		}
	}
	req := httptest.NewRequest("GET", "/api/diff", nil)
	req.Host = "attacker.example"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("external host status=%d, want 403", rec.Code)
	}
}

func TestIsLocalHostHeader(t *testing.T) {
	for _, h := range []string{"localhost", "localhost:8080", "127.0.0.1", "127.0.0.1:3000", "[::1]", "[::1]:9000"} {
		if !isLocalHostHeader(h) {
			t.Fatalf("isLocalHostHeader(%q) = false", h)
		}
	}
	for _, h := range []string{"", "evil.example", "hub.furl.sh", "localhost.evil.example"} {
		if isLocalHostHeader(h) {
			t.Fatalf("isLocalHostHeader(%q) = true", h)
		}
	}
}
