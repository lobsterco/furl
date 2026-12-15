package seed

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/parquet-go/parquet-go"
	"golang.org/x/crypto/ssh"
	_ "modernc.org/sqlite"
)

// --- Multi-format pure-Go fixture generators ---
// Every generator returns deterministic raw bytes in-memory (using only brief
// temp files where SQLite/Parquet APIs require a file path) so seeds can
// assemble complex diffs across all 13+ built-in semantic diff formats.

type evalParquetRowV1 struct {
	ID    int64   `parquet:"id"`
	Split string  `parquet:"split"`
	Score float64 `parquet:"score"`
}

type evalParquetRowV2 struct {
	ID       int64   `parquet:"id"`
	Split    string  `parquet:"split"`
	Score    float64 `parquet:"score"`
	Category string  `parquet:"category"`
}

func makeParquetBytes(v2 bool) ([]byte, error) {
	tmp, err := os.CreateTemp("", "furl-seed-parquet-*.parquet")
	if err != nil {
		return nil, err
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(path) }()

	if !v2 {
		err = parquet.WriteFile(path, []evalParquetRowV1{
			{ID: 1, Split: "val", Score: 0.81},
			{ID: 2, Split: "val", Score: 0.84},
			{ID: 3, Split: "test", Score: 0.79},
		})
	} else {
		err = parquet.WriteFile(path, []evalParquetRowV2{
			{ID: 1, Split: "val", Score: 0.89, Category: "code"},
			{ID: 2, Split: "val", Score: 0.92, Category: "math"},
			{ID: 3, Split: "test", Score: 0.87, Category: "code"},
			{ID: 4, Split: "test", Score: 0.94, Category: "vision"},
			{ID: 5, Split: "test", Score: 0.91, Category: "audio"},
		})
	}
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func makeSQLiteBytes(v2 bool) ([]byte, error) {
	tmp, err := os.CreateTemp("", "furl-seed-sqlite-*.sqlite")
	if err != nil {
		return nil, err
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(path) }()

	sdb, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	if _, err := sdb.Exec(`
		CREATE TABLE runs (id INTEGER PRIMARY KEY, name TEXT, loss REAL, status TEXT);
		INSERT INTO runs VALUES
			(1, 'baseline-bf16', 0.71, 'done'),
			(2, 'lr-sweep-1e3', 0.64, 'done');
	`); err != nil {
		_ = sdb.Close()
		return nil, err
	}
	if v2 {
		if _, err := sdb.Exec(`
			INSERT INTO runs VALUES
				(3, 'cosine-fp8', 0.48, 'done'),
				(4, 'cosine-warmup-fp8', 0.41, 'best');
			CREATE TABLE checkpoints (id INTEGER PRIMARY KEY, step INTEGER, path TEXT, val_loss REAL);
			INSERT INTO checkpoints VALUES
				(1, 1000, 'weights/ckpt-1000.safetensors', 0.52),
				(2, 2000, 'weights/ckpt-2000.safetensors', 0.41);
		`); err != nil {
			_ = sdb.Close()
			return nil, err
		}
	}
	if err := sdb.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func makeLossCurvePNG(variant int) ([]byte, error) {
	const w, h = 480, 260
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{251, 247, 239, 255}
	grid := color.RGBA{225, 218, 204, 255}
	axis := color.RGBA{20, 33, 61, 255}

	curve := color.RGBA{255, 107, 74, 255}
	decay := 2.4
	scale := 1.0
	switch variant {
	case 1:
		curve = color.RGBA{46, 196, 182, 255}
		decay = 4.6
		scale = 0.85
	case 2:
		curve = color.RGBA{99, 102, 241, 255}
		decay = 3.3
		scale = 0.92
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
	for x := 42; x < w-24; x++ {
		t := float64(x-42) / float64(w-66)
		val := math.Exp(-decay*t) * scale
		cy := h - 34 - int(val*190)
		for dy := -2; dy <= 2; dy++ {
			if cy+dy >= 0 && cy+dy < h {
				img.SetRGBA(x, cy+dy, curve)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

const seedSVGV1 = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 120" width="240" height="240">
  <rect width="120" height="120" rx="20" fill="#BAE6FD" stroke="#14213D" stroke-width="4"/>
  <path d="M60 18 C82 28 92 50 88 70 H60 Z" fill="#FF6B4A" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M54 30 C40 40 34 56 36 70 H54 Z" fill="#FBF7EF" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M24 74 H96 L88 98 H32 Z" fill="#FFD166" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <circle cx="48" cy="86" r="3.5" fill="#14213D"/>
  <circle cx="72" cy="86" r="3.5" fill="#14213D"/>
</svg>
`

const seedSVGV2 = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 120" width="240" height="240">
  <rect width="120" height="120" rx="20" fill="#FFD166" stroke="#14213D" stroke-width="4"/>
  <path d="M60 14 L82 22 L60 30 Z" fill="#FF6B4A" stroke="#14213D" stroke-width="3" stroke-linejoin="round"/>
  <path d="M60 24 C84 34 94 52 90 70 H60 Z" fill="#2EC4B6" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M54 34 C40 42 34 56 36 70 H54 Z" fill="#FBF7EF" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <path d="M24 74 H96 L88 98 H32 Z" fill="#FF6B4A" stroke="#14213D" stroke-width="4" stroke-linejoin="round"/>
  <circle cx="48" cy="85" r="3.5" fill="#14213D"/>
  <circle cx="72" cy="85" r="3.5" fill="#14213D"/>
  <path d="M53 91 Q60 97 67 91" fill="none" stroke="#14213D" stroke-width="3" stroke-linecap="round"/>
</svg>
`

func makeWAVBytes(freq, durationS float64) []byte {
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
	return buf.Bytes()
}

func makeSafetensorsBytes(v2 bool) ([]byte, error) {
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
		return nil, err
	}
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint64(len(hdrBytes)))
	buf.Write(hdrBytes)
	buf.Write(make([]byte, 320))
	return buf.Bytes(), nil
}

func makeNPYBytes(descr, shape string) []byte {
	dict := fmt.Sprintf("{'descr': '%s', 'fortran_order': False, 'shape': %s, }\n", descr, shape)
	var buf bytes.Buffer
	buf.Write([]byte("\x93NUMPY\x01\x00"))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(dict)))
	buf.WriteString(dict)
	buf.Write(make([]byte, 32))
	return buf.Bytes()
}

func makeNPZBytes(v2 bool) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string][]byte{
		"tokens.npy": makeNPYBytes("<i4", "(1024, 512)"),
		"vecs.npy":   makeNPYBytes("<f4", "(1024, 768)"),
	}
	if v2 {
		entries["vecs.npy"] = makeNPYBytes("<f2", "(2048, 1024)")
		entries["norms.npy"] = makeNPYBytes("<f4", "(2048,)")
	}
	names := make([]string, 0, len(entries))
	for k := range entries {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(entries[name]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func makeZipBytes(entries map[string]string) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for k := range entries {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(entries[name])); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func makeTarGzBytes(entries map[string]string) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	names := make([]string, 0, len(entries))
	for k := range entries {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		body := []byte(entries[name])
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(body); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func makeNotebookBytes(pngBytes, wavBytes []byte, v2 bool) ([]byte, error) {
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)
	wavB64 := base64.StdEncoding.EncodeToString(wavBytes)

	mdSrc := []string{"# Speech + Vision Ablation\n", "Comparing baseline BF16 run against cosine-warmup schedule.\n"}
	codeSrc := []string{"lr = 1e-3\n", "epochs = 10\n", "dtype = 'bf16'\n"}
	streamOut := []string{"epoch 1  loss=1.420  val=1.510\n", "epoch 10 loss=0.640  val=0.710\n"}
	metricsJSON := map[string]any{"val_loss": 0.71, "wer": 0.084, "params_m": 192.9, "dtype": "bf16"}
	execCount := 1

	if v2 {
		mdSrc = []string{"# Speech + Vision Ablation (FP8 Cosine)\n", "Switched to FP8 down_proj with 5-epoch warmup and cosine decay.\n"}
		codeSrc = []string{"lr = 3e-4\n", "epochs = 25\n", "warmup = 5\n", "dtype = 'fp8'\n"}
		streamOut = []string{"epoch 1  loss=1.420  val=1.510\n", "epoch 10 loss=0.512  val=0.580\n", "epoch 25 loss=0.391  val=0.442\n"}
		metricsJSON = map[string]any{"val_loss": 0.442, "wer": 0.051, "params_m": 206.6, "dtype": "fp8", "cosine_decay": true}
		execCount = 27
	}

	nb := map[string]any{
		"nbformat":       4,
		"nbformat_minor": 5,
		"metadata":       map[string]any{"kernelspec": map[string]any{"display_name": "Python 3", "name": "python3"}},
		"cells": []any{
			map[string]any{"cell_type": "markdown", "metadata": map[string]any{}, "source": mdSrc},
			map[string]any{
				"cell_type":       "code",
				"execution_count": execCount,
				"metadata":        map[string]any{},
				"source":          codeSrc,
				"outputs": []any{
					map[string]any{"output_type": "stream", "name": "stdout", "text": streamOut},
				},
			},
			map[string]any{
				"cell_type":       "code",
				"execution_count": execCount + 1,
				"metadata":        map[string]any{},
				"source":          []string{"plot_loss_curve(history)\n"},
				"outputs": []any{
					map[string]any{
						"output_type": "display_data",
						"data": map[string]any{
							"image/png":  pngB64,
							"text/plain": []string{"<Figure size 480x260>"},
						},
					},
				},
			},
			map[string]any{
				"cell_type":       "code",
				"execution_count": execCount + 2,
				"metadata":        map[string]any{},
				"source":          []string{"IPython.display.Audio(synth_sample, rate=16000)\n"},
				"outputs": []any{
					map[string]any{
						"output_type": "display_data",
						"data": map[string]any{
							"text/html":  fmt.Sprintf(`<audio controls src="data:audio/wav;base64,%s"></audio>`, wavB64),
							"text/plain": []string{"<IPython.lib.display.Audio object>"},
						},
					},
				},
			},
			map[string]any{
				"cell_type":       "code",
				"execution_count": execCount + 3,
				"metadata":        map[string]any{},
				"source":          []string{"IPython.display.JSON(eval_summary)\n"},
				"outputs": []any{
					map[string]any{
						"output_type": "display_data",
						"data": map[string]any{
							"application/json": metricsJSON,
						},
					},
				},
			},
		},
	}
	raw, err := json.MarshalIndent(nb, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func escapePDFText(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`)
	return r.Replace(s)
}

func makePDFBytes(v2 bool) []byte {
	title := "Furl Multimodal Training Report Draft"
	producer := "furl-seed-v1"
	pages := [][]string{
		{
			"1. Abstract",
			"furl stores code, datasets, and model checkpoints in one immutable snapshot graph.",
			"Any file size from 50 bytes to 500 GB works natively without Git LFS.",
		},
		{
			"2. Storage Primitives",
			"FastCDC content-defined slicing with BLAKE3-256 digests and 8 MiB zstd packs.",
			"Two-level Prolly manifests keep 200k-file diffs down to 2 GETs.",
		},
		{
			"3. Baseline Metrics",
			"BF16 pretrain val_loss=0.71, WER=8.4 percent",
			"512 MiB checkpoint dedup: 99.78 percent",
		},
	}
	imgCount := 1
	if v2 {
		title = "Furl Multimodal Training Report v2 - FP8"
		producer = "furl-seed-v2"
		pages = [][]string{
			{
				"1. Abstract",
				"furl stores code, datasets, and model checkpoints directly in S3, R2, and GCS.",
				"Any file size from 50 bytes to 500 GB works natively without Git LFS.",
			},
			{
				"2. Storage Primitives",
				"FastCDC content-defined slicing with BLAKE3-256 digests and 8 MiB zstd packs.",
				"Two-level Prolly manifests keep 200k-file diffs down to 2 GETs in 1.2ms.",
				"Atomic branch updates use If-Match on S3/R2 and ifGenerationMatch on GCS.",
			},
			{
				"3. FP8 Cosine Results",
				"FP8 cosine warmup val_loss=0.41, WER=5.1 percent (-39 percent relative)",
				"512 MiB checkpoint dedup: 99.78 percent",
			},
			{
				"4. Zero-Knowledge Encryption and Signing",
				"Envelope encryption with XChaCha20-Poly1305 and age/SSH key wrapping.",
				"OpenSSH SSHSIG commit signing via ssh-agent and tracked allowed_signers.",
			},
		}
		imgCount = 2
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n%\xE2\xE3\xCF\xD3\n")
	offsets := []int{0} // 1-indexed object byte offsets
	writeObj := func(num int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}

	kidRefs := make([]string, len(pages))
	nextObj := 5
	for i := range pages {
		kidRefs[i] = fmt.Sprintf("%d 0 R", nextObj+i*2)
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d /MediaBox [0 0 612 792] >>", strings.Join(kidRefs, " "), len(pages)))
	writeObj(3, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	writeObj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold >>")

	objNum := 5
	for pi, pageLines := range pages {
		pageObj := objNum
		streamObj := objNum + 1
		objNum += 2
		writeObj(pageObj, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>", streamObj))

		var rawStream bytes.Buffer
		// Crisp header rule & title on page 1, clean section typography on every page.
		rawStream.WriteString("0.08 0.13 0.24 rg\n")
		if pi == 0 {
			fmt.Fprintf(&rawStream, "BT /F2 17 Tf 54 742 Td (%s) Tj ET\n", escapePDFText(title))
			rawStream.WriteString("0.08 0.13 0.24 RG 1.5 w 54 728 m 558 728 l S\n")
			rawStream.WriteString("BT /F1 12 Tf 54 700 Td\n")
		} else {
			rawStream.WriteString("BT /F1 12 Tf 54 740 Td\n")
		}
		for li, l := range pageLines {
			if li == 0 {
				fmt.Fprintf(&rawStream, "/F2 14 Tf (%s) Tj /F1 12 Tf 0 -24 Td\n", escapePDFText(l))
			} else {
				fmt.Fprintf(&rawStream, "(%s) Tj 0 -20 Td\n", escapePDFText(l))
			}
		}
		rawStream.WriteString("ET\n")
		fmt.Fprintf(&rawStream, "0.45 0.48 0.55 rg BT /F1 9 Tf 54 36 Td (%s  |  Page %d of %d) Tj ET\n", escapePDFText(title), pi+1, len(pages))

		var comp bytes.Buffer
		zw := zlib.NewWriter(&comp)
		_, _ = zw.Write(rawStream.Bytes())
		_ = zw.Close()

		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n<< /Filter /FlateDecode /Length %d >>\nstream\n", streamObj, comp.Len())
		buf.Write(comp.Bytes())
		buf.WriteString("\nendstream\nendobj\n")
	}

	for i := 0; i < imgCount; i++ {
		writeObj(objNum, "<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length 3 >>\nstream\n\xFF\xD1\x66\nendstream")
		objNum++
	}
	infoObj := objNum
	writeObj(infoObj, fmt.Sprintf("<< /Title (%s) /Author (furl seed) /Producer (%s) >>", title, producer))

	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(offsets))
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i < len(offsets); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Info %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), infoObj, xrefOffset)
	return buf.Bytes()
}

// writeTempEd25519Key generates an ephemeral OpenSSH Ed25519 private key file
// for seeding real SSHSIG-signed snapshots (caller removes cleanupDir).
func writeTempEd25519Key() (keyPath, pubLine, cleanupDir string, err error) {
	dir, err := os.MkdirTemp("", "furl-seed-ssh-*")
	if err != nil {
		return "", "", "", err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", "", err
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "furl-seed@furl.dev")
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", "", err
	}
	keyPath = filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", "", err
	}
	pubLine = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	return keyPath, pubLine, dir, nil
}
