package diff

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSafetensorsAdapter(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, hdr map[string]any) string {
		p := filepath.Join(dir, name)
		b, _ := json.Marshal(hdr)
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, uint64(len(b)))
		buf.Write(b)
		buf.Write(make([]byte, 64))
		_ = os.WriteFile(p, buf.Bytes(), 0o644)
		return p
	}
	oldP := mk("a.safetensors", map[string]any{
		"__metadata__": map[string]string{"stage": "v1"},
		"w1":           map[string]any{"dtype": "BF16", "shape": []int64{1024, 1024}, "data_offsets": []int64{0, 32}},
	})
	newP := mk("b.safetensors", map[string]any{
		"__metadata__": map[string]string{"stage": "v2"},
		"w1":           map[string]any{"dtype": "F8_E4M3", "shape": []int64{1024, 2048}, "data_offsets": []int64{0, 32}},
		"bias":         map[string]any{"dtype": "BF16", "shape": []int64{2048}, "data_offsets": []int64{32, 64}},
	})
	fd, err := SafetensorsAdapter(context.Background(), oldP, newP, "weights/m.safetensors", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if fd.Adapter != "safetensors" || !strings.Contains(fd.Summary, "+1 -0 ~1") {
		t.Fatalf("unexpected safetensors diff: %+v", fd)
	}
	if len(fd.Sections) != 2 {
		t.Fatalf("want Metadata + Tensors sections, got %d", len(fd.Sections))
	}
}

func TestJSONAdapterSemanticAndFallback(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.json")
	b := filepath.Join(dir, "b.json")
	_ = os.WriteFile(a, []byte(`{"b": 2, "a": {"lr": 0.001, "x": 1}}`), 0o644)
	_ = os.WriteFile(b, []byte(`{"a": {"x": 1, "lr": 0.0003}, "b": 2, "c": true}`), 0o644)

	fd, err := JSONAdapter(context.Background(), a, b, "cfg.json", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if fd.Adapter != "json" || !strings.Contains(fd.Summary, "+1 -0 ~1") {
		t.Fatalf("unexpected json diff: %+v", fd)
	}

	// Malformed JSON falls back cleanly to TextAdapter.
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte("{not json\n"), 0o644)
	fb, err := JSONAdapter(context.Background(), a, bad, "cfg.json", t.TempDir())
	if err != nil || fb.Adapter != "text" {
		t.Fatalf("malformed json fallback = %+v err=%v", fb, err)
	}
}

func TestSVGAndAudioAdaptersAndWebAssets(t *testing.T) {
	dir := t.TempDir()
	scratch := t.TempDir()

	svgA := filepath.Join(dir, "a.svg")
	svgB := filepath.Join(dir, "b.svg")
	_ = os.WriteFile(svgA, []byte(`<svg viewBox="0 0 10 10"><rect width="10" height="10"/></svg>`), 0o644)
	_ = os.WriteFile(svgB, []byte(`<svg viewBox="0 0 10 10"><rect width="10" height="10"/><circle cx="5" cy="5" r="2"/></svg>`), 0o644)
	svgFD, err := SVGAdapter(context.Background(), svgA, svgB, "icon.svg", scratch)
	if err != nil || svgFD.Adapter != "svg" || len(svgFD.Sections) < 2 {
		t.Fatalf("svg diff = %+v err=%v", svgFD, err)
	}

	mkWAV := func(name string, freq float64) string {
		p := filepath.Join(dir, name)
		const sr = 8000
		const n = 800
		var buf bytes.Buffer
		buf.WriteString("RIFF")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(36+n*2))
		buf.WriteString("WAVEfmt ")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(sr))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(sr*2))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
		buf.WriteString("data")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(n*2))
		for i := 0; i < n; i++ {
			s := math.Sin(2 * math.Pi * freq * float64(i) / float64(sr))
			_ = binary.Write(&buf, binary.LittleEndian, int16(s*20000))
		}
		_ = os.WriteFile(p, buf.Bytes(), 0o644)
		return p
	}
	wavA := mkWAV("a.wav", 440)
	wavB := mkWAV("b.wav", 660)
	audFD, err := AudioAdapter(context.Background(), wavA, wavB, "tone.wav", scratch)
	if err != nil || audFD.Adapter != "audio" {
		t.Fatalf("audio diff = %+v err=%v", audFD, err)
	}
	hasWave := false
	for _, s := range audFD.Sections {
		if s.Kind == KindAudio && s.DiffFile != "" {
			if _, statErr := os.Stat(s.DiffFile); statErr == nil {
				hasWave = true
			}
		}
	}
	if !hasWave {
		t.Fatalf("expected generated WAV waveform PNG in %+v", audFD.Sections)
	}

	// Verify WebHandler rewrites both SVG (with sandbox CSP) and Audio assets cleanly!
	h, err := WebHandler(Report{Version: 1, From: "v1", To: "v2", Files: []FileDiff{*svgFD, *audFD}})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/assets/img-1", nil)
	req.Host = "127.0.0.1"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("SVG asset response = %d csp=%q", rec.Code, rec.Header().Get("Content-Security-Policy"))
	}
}

func TestArchivePDFAndNPYAdapters(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// 1. Archive (.zip + .tar.gz)
	mkZip := func(name string, m map[string]string) string {
		p := filepath.Join(dir, name)
		f, _ := os.Create(p)
		zw := zip.NewWriter(f)
		for k, v := range m {
			w, _ := zw.Create(k)
			_, _ = w.Write([]byte(v))
		}
		_ = zw.Close()
		_ = f.Close()
		return p
	}
	z1 := mkZip("a.zip", map[string]string{"a.txt": "v1", "old.txt": "bye"})
	z2 := mkZip("b.zip", map[string]string{"a.txt": "v2-longer", "new.txt": "hi"})
	zFD, err := ArchiveAdapter(ctx, z1, z2, "pkg.zip", t.TempDir())
	if err != nil || zFD.Adapter != "archive" || !strings.Contains(zFD.Summary, "+1 -1 ~1") {
		t.Fatalf("zip archive diff = %+v err=%v", zFD, err)
	}

	mkTGZ := func(name string, content string) string {
		p := filepath.Join(dir, name)
		f, _ := os.Create(p)
		gw := gzip.NewWriter(f)
		tw := tar.NewWriter(gw)
		_ = tw.WriteHeader(&tar.Header{Name: "app.txt", Mode: 0o644, Size: int64(len(content))})
		_, _ = tw.Write([]byte(content))
		_ = tw.Close()
		_ = gw.Close()
		_ = f.Close()
		return p
	}
	t1 := mkTGZ("a.tar.gz", "hello")
	t2 := mkTGZ("b.tar.gz", "hello world")
	tFD, err := ArchiveAdapter(ctx, t1, t2, "rel.tar.gz", t.TempDir())
	if err != nil || tFD.Adapter != "archive" || !strings.Contains(tFD.Summary, "~1") {
		t.Fatalf("tar.gz archive diff = %+v err=%v", tFD, err)
	}

	// 2. PDF
	pdfA := filepath.Join(dir, "a.pdf")
	pdfB := filepath.Join(dir, "b.pdf")
	_ = os.WriteFile(pdfA, []byte("%PDF-1.7\n<< /Type /Page /Title (Draft) >>\nstream\n(Hello v1) Tj\nendstream\n%%EOF\n"), 0o644)
	_ = os.WriteFile(pdfB, []byte("%PDF-1.7\n<< /Type /Page /Title (Final) >>\n<< /Type /Page >>\nstream\n(Hello v2) Tj\nendstream\n%%EOF\n"), 0o644)
	pFD, err := PDFAdapter(ctx, pdfA, pdfB, "doc.pdf", t.TempDir())
	if err != nil || pFD.Adapter != "pdf" || !strings.Contains(pFD.Summary, "1 → 2 page(s)") {
		t.Fatalf("pdf diff = %+v err=%v", pFD, err)
	}

	// 3. NPY
	mkNPY := func(name, descr, shape string) string {
		p := filepath.Join(dir, name)
		d := "{'descr': '" + descr + "', 'fortran_order': False, 'shape': " + shape + ", }\n"
		var buf bytes.Buffer
		buf.Write([]byte("\x93NUMPY\x01\x00"))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(len(d)))
		buf.WriteString(d)
		buf.Write(make([]byte, 16))
		_ = os.WriteFile(p, buf.Bytes(), 0o644)
		return p
	}
	n1 := mkNPY("a.npy", "<f4", "(64, 128)")
	n2 := mkNPY("b.npy", "<f2", "(128, 256)")
	nFD, err := NPYAdapter(ctx, n1, n2, "arr.npy", t.TempDir())
	if err != nil || nFD.Adapter != "npy" || !strings.Contains(nFD.Summary, "<f4 [64, 128] → <f2 [128, 256]") {
		t.Fatalf("npy diff = %+v err=%v", nFD, err)
	}
}

func TestAdaptersAddedDeletedAndAdversarialInputs(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// 1. Crafted 44-byte WAV claiming 65535 channels + 0xFFFFFFFF dataSize must not OOM or panic.
	badWAV := filepath.Join(dir, "evil.wav")
	var wb bytes.Buffer
	wb.WriteString("RIFF")
	_ = binary.Write(&wb, binary.LittleEndian, uint32(36))
	wb.WriteString("WAVEfmt ")
	_ = binary.Write(&wb, binary.LittleEndian, uint32(16))
	_ = binary.Write(&wb, binary.LittleEndian, uint16(1))     // PCM
	_ = binary.Write(&wb, binary.LittleEndian, uint16(65535)) // absurd channel count
	_ = binary.Write(&wb, binary.LittleEndian, uint32(44100))
	_ = binary.Write(&wb, binary.LittleEndian, uint32(44100))
	_ = binary.Write(&wb, binary.LittleEndian, uint16(2))
	_ = binary.Write(&wb, binary.LittleEndian, uint16(16))
	wb.WriteString("data")
	_ = binary.Write(&wb, binary.LittleEndian, uint32(0xffffffff))
	_ = os.WriteFile(badWAV, wb.Bytes(), 0o644)

	audDel, err := AudioAdapter(ctx, badWAV, "", "clip.mp3", t.TempDir())
	if err != nil || !strings.Contains(audDel.Summary, "MP3 audio removed") {
		t.Fatalf("deleted mp3 summary = %+v err=%v", audDel, err)
	}
	audAdd, err := AudioAdapter(ctx, "", badWAV, "clip.wav", t.TempDir())
	if err != nil || !strings.Contains(audAdd.Summary, "WAV") {
		t.Fatalf("added crafted wav = %+v err=%v", audAdd, err)
	}

	// 2. 8-byte crafted safetensors declaring 64 MiB header must fail fast without allocating 64 MiB.
	badST := filepath.Join(dir, "tiny.safetensors")
	var sb bytes.Buffer
	_ = binary.Write(&sb, binary.LittleEndian, uint64(64<<20))
	_ = os.WriteFile(badST, sb.Bytes(), 0o644)
	stFD, err := SafetensorsAdapter(ctx, "", badST, "tiny.safetensors", t.TempDir())
	if err != nil || stFD.Adapter != "binary" {
		t.Fatalf("crafted safetensors should fall back to binary: %+v err=%v", stFD, err)
	}

	// 3. 0-byte archive entry renders "0 B", never blank.
	emptyZip := filepath.Join(dir, "empty.zip")
	f, _ := os.Create(emptyZip)
	zw := zip.NewWriter(f)
	_, _ = zw.Create("zero.txt")
	_ = zw.Close()
	_ = f.Close()
	zAdd, err := ArchiveAdapter(ctx, "", emptyZip, "empty.zip", t.TempDir())
	if err != nil || len(zAdd.Sections) != 1 || zAdd.Sections[0].Rows[0][2] != "0 B" {
		t.Fatalf("0-byte zip entry = %+v err=%v", zAdd, err)
	}

	// 4. Added PDF must not emit a spurious empty '-' line.
	onePDF := filepath.Join(dir, "one.pdf")
	_ = os.WriteFile(onePDF, []byte("%PDF-1.7\n<< /Type /Page >>\nstream\n(Only line) Tj\nendstream\n%%EOF\n"), 0o644)
	pdfAdd, err := PDFAdapter(ctx, "", onePDF, "one.pdf", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range pdfAdd.Sections {
		if s.Kind == KindText {
			for _, h := range s.Hunks {
				for _, l := range h.Lines {
					if strings.HasPrefix(l, "-") {
						t.Fatalf("added PDF emitted spurious deletion line: %q", l)
					}
				}
			}
		}
	}
}

func TestIPYNBRecursiveEmbeddedOutputs(t *testing.T) {
	dir := t.TempDir()
	scratch := t.TempDir()

	mkPNG := func(c color.RGBA) string {
		img := image.NewRGBA(image.Rect(0, 0, 16, 16))
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				img.SetRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		return base64.StdEncoding.EncodeToString(buf.Bytes())
	}
	mkWAV := func(freq float64) string {
		const sr, n = 8000, 800
		var buf bytes.Buffer
		buf.WriteString("RIFF")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(36+n*2))
		buf.WriteString("WAVEfmt ")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(sr))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(sr*2))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
		buf.WriteString("data")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(n*2))
		for i := 0; i < n; i++ {
			s := math.Sin(2 * math.Pi * freq * float64(i) / float64(sr))
			_ = binary.Write(&buf, binary.LittleEndian, int16(s*20000))
		}
		return base64.StdEncoding.EncodeToString(buf.Bytes())
	}

	writeNB := func(name string, pngB64, wavB64 string, score float64) string {
		nb := map[string]any{
			"cells": []any{
				map[string]any{
					"cell_type": "code",
					"source":    []string{"plot()\n"},
					"outputs": []any{
						map[string]any{"output_type": "display_data", "data": map[string]any{"image/png": pngB64}},
					},
				},
				map[string]any{
					"cell_type": "code",
					"source":    []string{"Audio(x)\n"},
					"outputs": []any{
						map[string]any{"output_type": "display_data", "data": map[string]any{
							"text/html": `<audio controls src="data:audio/wav;base64,` + wavB64 + `"></audio>`,
						}},
					},
				},
				map[string]any{
					"cell_type": "code",
					"source":    []string{"JSON(m)\n"},
					"outputs": []any{
						map[string]any{"output_type": "display_data", "data": map[string]any{
							"application/json": map[string]any{"score": score},
						}},
					},
				},
			},
		}
		b, _ := json.Marshal(nb)
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, b, 0o644)
		return p
	}

	oldNB := writeNB("old.ipynb", mkPNG(color.RGBA{255, 0, 0, 255}), mkWAV(440), 0.71)
	newNB := writeNB("new.ipynb", mkPNG(color.RGBA{0, 255, 0, 255}), mkWAV(660), 0.92)

	fd, err := IPYNBAdapter(context.Background(), oldNB, newNB, "exp.ipynb", scratch)
	if err != nil {
		t.Fatal(err)
	}
	var gotImg, gotAud, gotKV bool
	for _, s := range fd.Sections {
		if s.Kind == KindImage && s.OldFile != "" && s.NewFile != "" && s.DiffFile != "" {
			gotImg = true
		}
		if s.Kind == KindAudio && s.OldFile != "" && s.NewFile != "" && s.DiffFile != "" {
			gotAud = true
		}
		if s.Kind == KindKV && len(s.Items) == 1 && s.Items[0].Key == "score" {
			gotKV = true
		}
	}
	if !gotImg || !gotAud || !gotKV {
		t.Fatalf("expected recursive image+audio+json sections in ipynb diff (img=%v aud=%v kv=%v): %+v", gotImg, gotAud, gotKV, fd.Sections)
	}

	// Regression 1: scratch == "" still diffs embedded JSON/media without leaking deleted temp paths.
	fdNoScratch, err := IPYNBAdapter(context.Background(), oldNB, newNB, "exp.ipynb", "")
	if err != nil {
		t.Fatal(err)
	}
	foundKVNoScratch := false
	for _, s := range fdNoScratch.Sections {
		if s.Kind == KindKV && len(s.Items) == 1 && s.Items[0].Key == "score" {
			foundKVNoScratch = true
		}
		if (s.Kind == KindImage || s.Kind == KindAudio) && (s.OldFile != "" || s.NewFile != "" || s.DiffFile != "") {
			t.Fatalf("scratch==\"\" must not leak ephemeral temp paths: %+v", s)
		}
	}
	if !foundKVNoScratch {
		t.Fatalf("scratch==\"\" missed embedded JSON diff: %+v", fdNoScratch.Sections)
	}

	// Regression 2: same-basename notebooks in different subdirs get distinct diff PNG paths without '#'.
	fd1, err := IPYNBAdapter(context.Background(), oldNB, newNB, "dir1/exp.ipynb", scratch)
	if err != nil {
		t.Fatal(err)
	}
	fd2, err := IPYNBAdapter(context.Background(), oldNB, newNB, "dir2/exp.ipynb", scratch)
	if err != nil {
		t.Fatal(err)
	}
	var diff1, diff2 string
	for _, s := range fd1.Sections {
		if s.Kind == KindImage {
			diff1 = s.DiffFile
		}
	}
	for _, s := range fd2.Sections {
		if s.Kind == KindImage {
			diff2 = s.DiffFile
		}
	}
	if diff1 == "" || diff2 == "" || diff1 == diff2 || strings.Contains(diff1, "#") || strings.Contains(diff2, "#") {
		t.Fatalf("same-basename notebook diff files collided or contained '#': %q vs %q", diff1, diff2)
	}

	// Regression 3: data:audio/mp3;base64,... inside text/html is normalized and emitted.
	mp3Old := filepath.Join(dir, "mp3_old.ipynb")
	mp3New := filepath.Join(dir, "mp3_new.ipynb")
	_ = os.WriteFile(mp3Old, []byte(`{"cells":[{"cell_type":"code","source":["a"],"outputs":[{"output_type":"display_data","data":{"text/html":"<audio src=\"data:audio/mp3;base64,SUQzAw==\"></audio>"}}]}]}`), 0o644)
	_ = os.WriteFile(mp3New, []byte(`{"cells":[{"cell_type":"code","source":["a"],"outputs":[{"output_type":"display_data","data":{"text/html":"<audio src=\"data:audio/mp3;base64,SUQzBA==\"></audio>"}}]}]}`), 0o644)
	fdMP3, err := IPYNBAdapter(context.Background(), mp3Old, mp3New, "mp3.ipynb", scratch)
	if err != nil {
		t.Fatal(err)
	}
	hasMP3Audio := false
	for _, s := range fdMP3.Sections {
		if s.Kind == KindAudio {
			hasMP3Audio = true
		}
	}
	if !hasMP3Audio {
		t.Fatalf("expected data:audio/mp3 to emit KindAudio section, got %+v", fdMP3.Sections)
	}
}
