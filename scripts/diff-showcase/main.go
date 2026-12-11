// Command diff-showcase spins up a temporary furl repository populated with
// realistic before/after diffs across all 13 built-in semantic file formats
// and launches `furl diff --web` (or prints terminal output with --terminal).
//
//	mise exec -- go run ./scripts/diff-showcase
//	mise exec -- go run ./scripts/diff-showcase --terminal
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"

	"github.com/parquet-go/parquet-go"
	_ "modernc.org/sqlite"

	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/repo"
)

func main() {
	terminalOnly := flag.Bool("terminal", false, "render to terminal instead of launching --web")
	noOpen := flag.Bool("no-open", false, "start --web server without auto-opening the browser")
	port := flag.Int("port", 0, "HTTP port for --web (0 picks a free port)")
	flag.Parse()

	if err := run(*terminalOnly, *noOpen, *port); err != nil {
		fmt.Fprintln(os.Stderr, "diff-showcase:", err)
		os.Exit(1)
	}
}

func run(terminalOnly, noOpen bool, port int) error {
	ctx := context.Background()
	tmp, err := os.MkdirTemp("", "furl-diff-showcase-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	repoDir := filepath.Join(tmp, "demo-repo")
	scratchDir := filepath.Join(tmp, "scratch")
	if err := os.MkdirAll(scratchDir, 0o755); err != nil {
		return err
	}

	r, err := repo.Init(repoDir, "", "", false)
	if err != nil {
		return err
	}
	defer r.Close()

	// Seed v1 across all 13 built-in diff formats.
	if err := writeV1(repoDir); err != nil {
		return fmt.Errorf("write v1: %w", err)
	}
	if _, err := r.Commit(ctx, "v1 baseline across 13 formats", nil, false); err != nil {
		return err
	}

	// Mutate to v2.
	if err := writeV2(repoDir); err != nil {
		return fmt.Errorf("write v2: %w", err)
	}

	report, err := r.Diff(ctx, repo.DiffOptions{
		From:       "HEAD",
		To:         "",
		ScratchDir: scratchDir,
	})
	if err != nil {
		return err
	}

	if terminalOnly {
		diff.RenderTerminal(os.Stdout, *report)
		return nil
	}
	return diff.ServeWebWithOptions(*report, port, !noOpen)
}

func writeFile(root, rel string, data []byte) error {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	return os.WriteFile(abs, data, 0o644)
}

func writeV1(dir string) error {
	if err := writeFile(dir, "src/train.py", []byte("import math\n\ndef train(lr=1e-3, epochs=10):\n    for e in range(epochs):\n        loss = math.exp(-e * lr * 100)\n        print(f'epoch={e} loss={loss:.4f}')\n")); err != nil {
		return err
	}
	if err := writeFile(dir, "configs/hyperparams.json", []byte(`{
  "model": {"name": "furl-7b", "dtype": "bf16", "context_len": 4096},
  "optimizer": {"lr": 0.001, "weight_decay": 0.01, "betas": [0.9, 0.95]},
  "seed": 42
}
`)); err != nil {
		return err
	}
	if err := writeFile(dir, "metrics/eval.csv", []byte("epoch,train_loss,val_loss,acc\n1,1.42,1.51,0.61\n2,0.98,1.04,0.74\n3,0.64,0.71,0.83\n")); err != nil {
		return err
	}
	if err := writeParquetV1(filepath.Join(dir, "data/eval.parquet")); err != nil {
		return err
	}
	if err := writeFile(dir, "notebooks/experiment.ipynb", []byte(`{"cells":[{"cell_type":"markdown","metadata":{},"source":["# Loss Ablation\n"]},{"cell_type":"code","execution_count":1,"metadata":{},"outputs":[],"source":["lr = 1e-3\n","epochs = 10\n"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`)); err != nil {
		return err
	}
	if err := writeSQLite(filepath.Join(dir, "state/runs.sqlite"), false); err != nil {
		return err
	}
	if err := writeChartPNG(filepath.Join(dir, "figures/loss_curve.png"), false); err != nil {
		return err
	}
	if err := writeFile(dir, "brand/mascot.svg", []byte(svgV1)); err != nil {
		return err
	}
	if err := writeWAV(filepath.Join(dir, "audio/chime.wav"), 440.0, 0.8); err != nil {
		return err
	}
	if err := writeSafetensors(filepath.Join(dir, "weights/model.safetensors"), false); err != nil {
		return err
	}
	if err := writeNPZ(filepath.Join(dir, "tensors/embeddings.npz"), false); err != nil {
		return err
	}
	if err := writeZip(filepath.Join(dir, "dist/bundle.zip"), map[string]string{
		"README.txt":   "furl bundle v1\n",
		"bin/tool.sh":  "#!/bin/sh\necho v1\n",
		"legacy.flags": "old=true\n",
	}); err != nil {
		return err
	}
	if err := writeMinimalPDF(filepath.Join(dir, "paper/report.pdf"), "Furl Architecture Draft", "Taylor Sather", []string{
		"Furl v0.1 Technical Note",
		"Status latency on 32k files: 1.86s - serial walk",
	}); err != nil {
		return err
	}
	return nil
}

func writeV2(dir string) error {
	if err := writeFile(dir, "src/train.py", []byte("import math\n\ndef train(lr=3e-4, epochs=25, warmup=5):\n    for e in range(epochs):\n        scale = min(1.0, (e + 1) / warmup)\n        loss = math.exp(-e * lr * scale * 100)\n        print(f'epoch={e} loss={loss:.4f}')\n")); err != nil {
		return err
	}
	// Reorder keys + modify nested values + add field to demonstrate semantic JSON diff!
	if err := writeFile(dir, "configs/hyperparams.json", []byte(`{
  "seed": 42,
  "optimizer": {"betas": [0.9, 0.99], "lr": 0.0003, "weight_decay": 0.01, "warmup_steps": 500},
  "model": {"context_len": 16384, "dtype": "fp8", "name": "furl-7b"}
}
`)); err != nil {
		return err
	}
	if err := writeFile(dir, "metrics/eval.csv", []byte("epoch,train_loss,val_loss,acc\n1,1.42,1.51,0.61\n2,0.98,1.04,0.74\n3,0.59,0.65,0.86\n4,0.41,0.48,0.91\n")); err != nil {
		return err
	}
	if err := writeParquetV2(filepath.Join(dir, "data/eval.parquet")); err != nil {
		return err
	}
	if err := writeFile(dir, "notebooks/experiment.ipynb", []byte(`{"cells":[{"cell_type":"markdown","metadata":{},"source":["# Loss Ablation (Cosine LR)\n"]},{"cell_type":"code","execution_count":19,"metadata":{},"outputs":[],"source":["lr = 3e-4\n","epochs = 25\n","warmup = 5\n"]}],"metadata":{},"nbformat":4,"nbformat_minor":5}`)); err != nil {
		return err
	}
	if err := writeSQLite(filepath.Join(dir, "state/runs.sqlite"), true); err != nil {
		return err
	}
	if err := writeChartPNG(filepath.Join(dir, "figures/loss_curve.png"), true); err != nil {
		return err
	}
	if err := writeFile(dir, "brand/mascot.svg", []byte(svgV2)); err != nil {
		return err
	}
	if err := writeWAV(filepath.Join(dir, "audio/chime.wav"), 587.33, 1.15); err != nil {
		return err
	}
	if err := writeSafetensors(filepath.Join(dir, "weights/model.safetensors"), true); err != nil {
		return err
	}
	if err := writeNPZ(filepath.Join(dir, "tensors/embeddings.npz"), true); err != nil {
		return err
	}
	if err := writeZip(filepath.Join(dir, "dist/bundle.zip"), map[string]string{
		"README.txt":    "furl bundle v2 with FastCDC packs\n",
		"bin/tool.sh":   "#!/bin/sh\necho v2\n",
		"checksums.txt": "deadbeef  bin/tool.sh\n",
	}); err != nil {
		return err
	}
	if err := writeMinimalPDF(filepath.Join(dir, "paper/report.pdf"), "Furl Architecture v1.0", "Taylor Sather", []string{
		"Furl v0.1 Technical Note",
		"Status latency on 32k files: 0.13s - parallel multi-core walk",
		"FastCDC dedup ratio on 512 MiB append: 99.78 percent",
	}); err != nil {
		return err
	}
	return nil
}

type evalRowV1 struct {
	ID    int64   `parquet:"id"`
	Split string  `parquet:"split"`
	Score float64 `parquet:"score"`
}

type evalRowV2 struct {
	ID       int64   `parquet:"id"`
	Split    string  `parquet:"split"`
	Score    float64 `parquet:"score"`
	Category string  `parquet:"category"`
}

func writeParquetV1(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return parquet.WriteFile(path, []evalRowV1{
		{ID: 1, Split: "val", Score: 0.81},
		{ID: 2, Split: "val", Score: 0.84},
		{ID: 3, Split: "test", Score: 0.79},
	})
}

func writeParquetV2(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return parquet.WriteFile(path, []evalRowV2{
		{ID: 1, Split: "val", Score: 0.89, Category: "code"},
		{ID: 2, Split: "val", Score: 0.92, Category: "math"},
		{ID: 3, Split: "test", Score: 0.87, Category: "code"},
		{ID: 4, Split: "test", Score: 0.94, Category: "vision"},
		{ID: 5, Split: "test", Score: 0.91, Category: "audio"},
	})
}

func writeSQLite(path string, v2 bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_ = os.Remove(path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE runs (id INTEGER PRIMARY KEY, name TEXT, loss REAL);
		INSERT INTO runs VALUES (1, 'baseline', 0.71), (2, 'lr-sweep', 0.64);`); err != nil {
		return err
	}
	if v2 {
		if _, err := db.Exec(`INSERT INTO runs VALUES (3, 'cosine-fp8', 0.48), (4, 'cosine-warmup', 0.41);
			CREATE TABLE checkpoints (id INTEGER PRIMARY KEY, step INTEGER, path TEXT);
			INSERT INTO checkpoints VALUES (1, 1000, 'weights/ckpt-01.safetensors'), (2, 2000, 'weights/ckpt-02.safetensors');`); err != nil {
			return err
		}
	}
	return nil
}

func writeChartPNG(path string, v2 bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	const w, h = 480, 260
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{251, 247, 239, 255}
	grid := color.RGBA{225, 218, 204, 255}
	axis := color.RGBA{20, 33, 61, 255}
	curve := color.RGBA{255, 107, 74, 255}
	if v2 {
		curve = color.RGBA{46, 196, 182, 255}
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, bg)
		}
	}
	for y := 40; y < h-30; y += 40 {
		for x := 40; x < w-20; x++ {
			img.SetRGBA(x, y, grid)
		}
	}
	for y := 20; y < h-30; y++ {
		img.SetRGBA(40, y, axis)
		img.SetRGBA(41, y, axis)
	}
	for x := 40; x < w-20; x++ {
		img.SetRGBA(x, h-30, axis)
		img.SetRGBA(x, h-29, axis)
	}
	decay := 2.4
	if v2 {
		decay = 4.6
	}
	for x := 42; x < w-24; x++ {
		t := float64(x-42) / float64(w-66)
		val := math.Exp(-decay * t)
		if v2 {
			val *= 0.85
		}
		cy := h - 34 - int(val*190)
		for dy := -2; dy <= 2; dy++ {
			if cy+dy >= 0 && cy+dy < h {
				img.SetRGBA(x, cy+dy, curve)
			}
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

const svgV1 = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 120" width="240" height="240">
  <rect width="120" height="120" rx="20" fill="#BAE6FD" stroke="#14213D" stroke-width="4"/>
  <path d="M60 18 C82 28 92 50 88 70 H60 Z" fill="#FF6B4A" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M54 30 C40 40 34 56 36 70 H54 Z" fill="#FBF7EF" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M24 74 H96 L88 98 H32 Z" fill="#FFD166" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <circle cx="48" cy="86" r="3.5" fill="#14213D"/>
  <circle cx="72" cy="86" r="3.5" fill="#14213D"/>
</svg>`

const svgV2 = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 120" width="240" height="240">
  <rect width="120" height="120" rx="20" fill="#FFD166" stroke="#14213D" stroke-width="4"/>
  <path d="M60 14 L82 22 L60 30 Z" fill="#FF6B4A" stroke="#14213D" stroke-width="3" stroke-linejoin="round"/>
  <path d="M60 24 C84 34 94 52 90 70 H60 Z" fill="#2EC4B6" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M54 34 C40 42 34 56 36 70 H54 Z" fill="#FBF7EF" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M24 74 H96 L88 98 H32 Z" fill="#FF6B4A" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <circle cx="48" cy="85" r="3.5" fill="#14213D"/>
  <circle cx="72" cy="85" r="3.5" fill="#14213D"/>
  <path d="M53 91 Q60 97 67 91" fill="none" stroke="#14213D" stroke-width="3" stroke-linecap="round"/>
</svg>`

func writeWAV(path string, freq, durationS float64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	const sampleRate = 16000
	numSamples := int(float64(sampleRate) * durationS)
	dataSize := numSamples * 2
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))
	for i := 0; i < numSamples; i++ {
		t := float64(i) / float64(sampleRate)
		env := math.Sin(math.Pi * t / durationS)
		s := env * (0.55*math.Sin(2*math.Pi*freq*t) + 0.25*math.Sin(2*math.Pi*freq*1.5*t))
		_ = binary.Write(&buf, binary.LittleEndian, int16(s*28000))
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func writeSafetensors(path string, v2 bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	hdr := map[string]any{
		"__metadata__": map[string]string{
			"format": "pt",
			"stage":  "pretrain",
		},
		"embed.weight": map[string]any{
			"dtype":        "BF16",
			"shape":        []int64{32000, 4096},
			"data_offsets": []int64{0, 64},
		},
		"layers.0.attn.q_proj": map[string]any{
			"dtype":        "BF16",
			"shape":        []int64{4096, 4096},
			"data_offsets": []int64{64, 128},
		},
		"layers.0.mlp.down_proj": map[string]any{
			"dtype":        "BF16",
			"shape":        []int64{4096, 11008},
			"data_offsets": []int64{128, 192},
		},
	}
	if v2 {
		hdr["__metadata__"] = map[string]string{
			"format": "pt",
			"stage":  "post-train-fp8",
		}
		hdr["layers.0.mlp.down_proj"] = map[string]any{
			"dtype":        "F8_E4M3",
			"shape":        []int64{4096, 14336},
			"data_offsets": []int64{128, 256},
		}
		hdr["norm.bias"] = map[string]any{
			"dtype":        "BF16",
			"shape":        []int64{4096},
			"data_offsets": []int64{256, 320},
		}
	}
	hdrBytes, err := json.Marshal(hdr)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint64(len(hdrBytes)))
	buf.Write(hdrBytes)
	buf.Write(make([]byte, 320))
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func makeNPYBytes(descr string, shape string) []byte {
	dict := fmt.Sprintf("{'descr': '%s', 'fortran_order': False, 'shape': %s, }\n", descr, shape)
	var buf bytes.Buffer
	buf.Write([]byte("\x93NUMPY\x01\x00"))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(dict)))
	buf.WriteString(dict)
	buf.Write(make([]byte, 32))
	return buf.Bytes()
}

func writeNPZ(path string, v2 bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	entries := map[string][]byte{
		"tokens.npy": makeNPYBytes("<i4", "(1024, 512)"),
		"vecs.npy":   makeNPYBytes("<f4", "(1024, 768)"),
	}
	if v2 {
		entries["vecs.npy"] = makeNPYBytes("<f2", "(2048, 1024)")
		entries["norms.npy"] = makeNPYBytes("<f4", "(2048,)")
	}
	for name, b := range entries {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	return zw.Close()
}

func writeZip(path string, entries map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		if _, err := w.Write([]byte(body)); err != nil {
			return err
		}
	}
	return zw.Close()
}

func writeMinimalPDF(path, title, author string, lines []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var stream bytes.Buffer
	stream.WriteString("BT /F1 12 Tf 50 720 Td\n")
	for _, l := range lines {
		fmt.Fprintf(&stream, "(%s) Tj 0 -18 Td\n", l)
	}
	stream.WriteString("ET\n")

	pdf := fmt.Sprintf("%%PDF-1.7\n1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n3 0 obj\n<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n6 0 obj\n<< /Title (%s) /Author (%s) /Producer (furl-showcase) >>\nendobj\n%%%%EOF\n",
		stream.Len(), stream.String(), title, author)
	return os.WriteFile(path, []byte(pdf), 0o644)
}
