package diff

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
)

type parquetRow struct {
	ID    int64   `parquet:"id"`
	Score float64 `parquet:"score"`
}

func TestParquetAdapter(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.parquet")
	newPath := filepath.Join(dir, "new.parquet")

	if err := parquet.WriteFile(oldPath, []parquetRow{{ID: 1, Score: 0.5}, {ID: 2, Score: 0.6}}); err != nil {
		t.Fatal(err)
	}
	if err := parquet.WriteFile(newPath, []parquetRow{{ID: 1, Score: 0.5}, {ID: 2, Score: 0.6}, {ID: 3, Score: 0.7}}); err != nil {
		t.Fatal(err)
	}

	fd, err := ParquetAdapter(context.Background(), oldPath, newPath, "data.parquet", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Stats["rows_before"].(int64) != 2 || fd.Stats["rows_after"].(int64) != 3 {
		t.Fatalf("stats = %+v", fd.Stats)
	}
	if !strings.Contains(fd.Summary, "+1 rows") {
		t.Fatalf("summary = %q", fd.Summary)
	}
}

func TestBinaryAdapterSizes(t *testing.T) {
	dir := t.TempDir()
	old := write(t, dir, "a.bin", "12345")
	nw := write(t, dir, "b.bin", "1234567890")

	fd, err := BinaryAdapter(context.Background(), old, nw, "x.bin", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Stats["bytes_before"].(int64) != 5 || fd.Stats["bytes_after"].(int64) != 10 {
		t.Fatalf("stats = %+v", fd.Stats)
	}
	if fd.Status != StatusModified {
		t.Fatalf("status = %q", fd.Status)
	}

	added, err := BinaryAdapter(context.Background(), "", nw, "x.bin", dir)
	if err != nil {
		t.Fatal(err)
	}
	if added.Status != StatusAdded {
		t.Fatalf("added status = %q", added.Status)
	}
}

func TestExtractAndResolve(t *testing.T) {
	cases := map[string]string{
		"a.ipynb":   "ipynb",
		"a.parquet": "parquet",
		"a.sqlite":  "sqlite",
		"a.sqlite3": "sqlite",
		"a.db":      "sqlite",
		"a.csv":     "csv",
		"a.tsv":     "csv",
		"a.PNG":     "image",
		"a.jpeg":    "image",
		"a.go":      "text",
		"a":         "text",
	}
	for path, want := range cases {
		if got := Extract(path); got != want {
			t.Fatalf("Extract(%q) = %q, want %q", path, got, want)
		}
	}

	existing := write(t, t.TempDir(), "a.go", "package main\n")
	name, fn, plugin, builtin := Resolve(existing, Config{})
	if !builtin || plugin != "" || fn == nil || name != "text" {
		t.Fatalf("text resolution = %q builtin=%v plugin=%q", name, builtin, plugin)
	}
}

func TestConfigBuiltinOverride(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "data.weird", "a\nb\n")
	cfg := Config{Commands: map[string]string{"*.weird": "builtin:text"}}
	name, fn, _, builtin := Resolve(path, cfg)
	if !builtin || name != "text" || fn == nil {
		t.Fatalf("builtin override failed: name=%q builtin=%v", name, builtin)
	}
}

func TestRenderTerminal(t *testing.T) {
	report := Report{Version: 1, Files: []FileDiff{
		{
			Version: 1, Adapter: "text", Path: "a.go", Status: StatusModified, Summary: "+1 −1 lines",
			Sections: []Section{{
				Kind:  KindText,
				Hunks: []TextHunk{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []string{"-old", "+new"}}},
			}},
		},
		{
			Version: 1, Adapter: "csv", Path: "d.csv", Status: StatusAdded, Summary: "1 row",
			Sections: []Section{{
				Kind: KindTable, Title: "Changed rows",
				Columns: []string{"op", "id"}, Rows: [][]string{{"+", "1"}}, Truncated: true,
			}},
		},
		{
			Version: 1, Adapter: "image", Path: "p.png", Status: StatusModified, Summary: "x",
			Sections: []Section{{
				Kind: KindImage, DiffPct: ptr(1.5), Width: 8, Height: 8,
			}},
		},
		{
			Version: 1, Adapter: "sqlite", Path: "db.sqlite", Status: StatusModified, Summary: "x",
			Sections: []Section{{
				Kind: KindKV, Title: "Schema changes",
				Items: []KVItem{{Op: "add", Key: "t", Value: "created"}, {Op: "del", Key: "u", OldValue: "dropped"}},
			}},
		},
	}}
	var sb strings.Builder
	RenderTerminal(&sb, report)
	out := sb.String()
	for _, want := range []string{"a.go", "-old", "+new", "Changed rows", "(truncated)", "1.5000% changed", "+ t = created", "- u (dropped)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("terminal output missing %q:\n%s", want, out)
		}
	}

	sb.Reset()
	RenderTerminal(&sb, Report{Version: 1})
	if !strings.Contains(sb.String(), "no differences") {
		t.Fatalf("empty report output = %q", sb.String())
	}
}

func TestRenderWebEscapesAndEmbeds(t *testing.T) {
	report := Report{Version: 1, Files: []FileDiff{
		*NewFileDiff("text", "a.go", StatusModified, "x"),
	}}
	var sb strings.Builder
	if err := RenderWeb(&sb, report); err != nil {
		t.Fatal(err)
	}
	out := sb.String()
	if !strings.Contains(out, "<!doctype html>") {
		t.Fatal("web render missing html shell")
	}
	if !strings.Contains(out, `"a.go"`) {
		t.Fatal("web render missing embedded report")
	}
}

func TestWebHandlerServesImageAssets(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "plot.png")
	// Minimal valid PNG header bytes.
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	report := Report{
		Version: 1,
		From:    "HEAD",
		To:      "working-tree",
		Files: []FileDiff{{
			Version: 1,
			Adapter: "image",
			Path:    "plot.png",
			Status:  StatusModified,
			Sections: []Section{{
				Kind:     KindImage,
				NewFile:  imgPath,
				DiffFile: imgPath,
			}},
		}},
	}

	handler, err := WebHandler(report)
	if err != nil {
		t.Fatal(err)
	}

	// /api/diff must rewrite local paths to /assets/... (zero file:// URLs).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/diff", nil)
	req.Host = "127.0.0.1:8080"
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/api/diff status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "file://") || !strings.Contains(body, `"/assets/img-1"`) {
		t.Fatalf("expected /assets/ URLs in /api/diff, got:\n%s", body)
	}

	// /assets/img-1 must serve the actual PNG bytes over HTTP 200.
	assetRec := httptest.NewRecorder()
	assetReq := httptest.NewRequest("GET", "/assets/img-1", nil)
	assetReq.Host = "localhost"
	handler.ServeHTTP(assetRec, assetReq)
	if assetRec.Code != 200 || !strings.HasPrefix(assetRec.Body.String(), "\x89PNG") {
		t.Fatalf("/assets/img-1 status=%d len=%d", assetRec.Code, assetRec.Body.Len())
	}

	// Non-localhost Host headers are rejected to prevent DNS-rebinding access.
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest("GET", "/api/diff", nil)
	badReq.Host = "evil.example"
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != 403 {
		t.Fatalf("non-localhost host status = %d, want 403", badRec.Code)
	}
}

func TestLooksTextual(t *testing.T) {
	dir := t.TempDir()
	text := write(t, dir, "t.bin", "hello world")
	bin := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(bin, []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	if !looksTextual(text) {
		t.Fatal("text file misdetected")
	}
	if looksTextual(bin) {
		t.Fatal("binary file misdetected")
	}
	if looksTextual(filepath.Join(dir, "missing")) {
		t.Fatal("missing file must not look textual")
	}
}

func TestSplitLinesAndHunks(t *testing.T) {
	if got := splitLines("a\nb\n"); len(got) != 2 {
		t.Fatalf("splitLines = %v", got)
	}
	if got := splitLines(""); got != nil {
		t.Fatalf("splitLines empty = %v", got)
	}
	if got := splitLines("a\r\nb\r\n"); len(got) != 2 || got[0] != "a" {
		t.Fatalf("splitLines crlf = %v", got)
	}

	ops := diffLines([]string{"a", "b"}, []string{"a", "c"})
	hunks := buildHunks(ops, 3)
	if len(hunks) != 1 {
		t.Fatalf("hunks = %+v", hunks)
	}
	added, removed := countOps(ops)
	if added != 1 || removed != 1 {
		t.Fatalf("ops = +%d -%d", added, removed)
	}
}

func ptr(f float64) *float64 { return &f }
