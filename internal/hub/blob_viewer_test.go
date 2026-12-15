package hub_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/hub/seed"
	"github.com/lobsterco/furl/internal/store"
)

func TestRichBlobViewersAcrossAllFormatsAndXSSSafety(t *testing.T) {
	ctx := context.Background()
	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "blob-viewers"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}

	env := &seed.Env{
		DB:                 pg,
		ManagedStore:       blobRoot,
		BaseURL:            "https://hub.furl.dev",
		PrimaryAdminHandle: "taylor",
		Now:                time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC),
	}
	if _, err := seed.Run(ctx, env, []string{"multiformat-pr"}); err != nil {
		t.Fatalf("seed multiformat-pr: %v", err)
	}

	// Add a second tiny repo with JSONL + hostile XSS notebook cell to verify
	// JSONL tabular viewer and strict HTML sanitization.
	team, err := env.EnsureTeam(ctx)
	if err != nil {
		t.Fatal(err)
	}
	extraRB, err := env.RecreateRepo(ctx, team.Owner, "viewer-edge", "JSONL + XSS edge cases", "public")
	if err != nil {
		t.Fatal(err)
	}
	hostileNB := `{
  "nbformat": 4, "nbformat_minor": 5, "metadata": {},
  "cells": [
    {"cell_type": "markdown", "metadata": {}, "source": ["# Safe <script>alert(1)</script> Heading"]},
    {"cell_type": "code", "execution_count": 1, "metadata": {}, "source": ["print(1)"], "outputs": [
      {"output_type": "display_data", "data": {"text/html": "<script>alert('xss')</script><img src=x onerror=alert(2)>", "text/plain": ["safe fallback"]}}
    ]}
  ]
}`
	_, err = extraRB.Commit(ctx, "main", team.Owner, "add jsonl, hostile notebook, and spoofed pdf", nil, seed.FileTree{}.
		SetString("events.jsonl", "{\"id\":1,\"kind\":\"push\",\"ok\":true}\n{\"id\":2,\"kind\":\"merge\",\"ok\":true}\n").
		SetString("hostile.ipynb", hostileNB).
		SetString("spoofed.pdf", "<html><script>alert('pdf-xss')</script></html>"))
	if err != nil {
		t.Fatal(err)
	}

	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("blob-viewer-test-secret-key-32b!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	getPage := func(p string) (string, http.Header) {
		t.Helper()
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200\n%s", p, resp.StatusCode, string(body))
		}
		return string(body), resp.Header
	}

	ref := url.PathEscape("feat/fp8-cosine-multimodal")
	cases := []struct {
		file  string
		wants []string
	}{
		{"README.md", []string{"Markdown", "Cosine Warmup", "Rendered", `id="L1"`, `href="#L1"`, `>Raw</a>`}},
		{"src/train.py", []string{"Python", "code-ln", "warmup=5", `id="L1"`, `class="code-ln-link"`, `insertBlobSelBar`, `>Raw</a>`}},
		{"configs/hyperparams.json", []string{"JSON", "warmup_steps", "Formatted", `id="L1"`, `>Raw</a>`}},
		{"metrics/eval.csv", []string{"CSV", "0.051", "Server preview", `id="R1"`, `id="L1"`, `tabular-tab-raw`, `>Raw</a>`}},
		{"data/eval.parquet", []string{"Parquet", "vision", "audio", "Server preview", `id="R1"`, `>Download</a>`}},
		{"state/runs.sqlite", []string{"SQLite", "checkpoints", "cosine-warmup-fp8", "Schema DDL", `id="T0-R1"`, `>Download</a>`}},
		{"figures/loss_curve.png", []string{"PNG", "480 × 260", "img-stage-light", `>Raw</a>`}},
		{"brand/mascot.svg", []string{"SVG", "SVG Source", "img-stage-check", `id="L1"`, `svg-tab-source`, `>Raw</a>`}},
		{"audio/chime.wav", []string{"WAV Audio", "16000 Hz", "<audio controls", `>Raw</a>`}},
		{"notebooks/experiment.ipynb", []string{"Jupyter Notebook", "Speech + Vision Ablation", "data:image/png;base64,", "data:audio/wav;base64,", "cosine_decay", `id="C1"`, `id="C2-L1"`, `id="C2-O1-L1"`, `>Raw</a>`}},
		{"weights/model.safetensors", []string{"Safetensors", "header-only byte-range inspect", "F8_E4M3", "layers.0.mlp.down_proj", "post-train-fp8", `id="R1"`, `data-unit="Tensor"`, `>Download</a>`}},
		{"tensors/embeddings.npz", []string{"NumPy NPZ", "vecs", "norms", "[2048, 1024]", `id="R1"`, `>Download</a>`}},
		{"dist/bundle.zip", []string{"ZIP Archive", "checksums.txt", "bin/eval.sh", `id="R1"`, `data-unit="Entry"`, `>Download</a>`}},
		{"releases/artifact.tar.gz", []string{"tar.gz Archive", "manifest.txt", "metrics.json", `id="R1"`, `>Download</a>`}},
		{"paper/report.pdf", []string{"PDF", "Furl Multimodal Training Report v2 - FP8", "-39 percent relative", `id="L1"`, `>Raw</a>`}},
	}

	for _, tc := range cases {
		body, _ := getPage("/taylor/ml-workbench/blob/" + ref + "/" + tc.file)
		for _, want := range tc.wants {
			if !strings.Contains(body, want) {
				t.Fatalf("blob %s missing %q", tc.file, want)
			}
		}
	}

	// Verify README.md on the main repo tree view renders Markdown HTML (not raw # heading text).
	repoBody, _ := getPage("/taylor/ml-workbench")
	if !strings.Contains(repoBody, `<div class="md-body"`) || !strings.Contains(repoBody, `<h1>ML Workbench</h1>`) {
		t.Fatalf("expected rendered Markdown README on repo tree page")
	}

	// Verify /raw/ inline rendering for text/CSV/JSON/PDF vs forced attachment for binary & ?download=1!
	for _, tc := range []struct {
		path      string
		wantCT    string
		inline    bool
		wantCSP   string
		wantCDPre string
	}{
		{"/taylor/ml-workbench/raw/" + ref + "/src/train.py", "text/plain; charset=utf-8", true, "sandbox", ""},
		{"/taylor/ml-workbench/raw/" + ref + "/metrics/eval.csv", "text/plain; charset=utf-8", true, "sandbox", ""},
		{"/taylor/ml-workbench/raw/" + ref + "/configs/hyperparams.json", "text/plain; charset=utf-8", true, "sandbox", ""},
		{"/taylor/ml-workbench/raw/" + ref + "/paper/report.pdf", "application/pdf", true, "frame-ancestors 'self'", "inline;"},
		{"/taylor/ml-workbench/raw/" + ref + "/data/eval.parquet", "application/octet-stream", false, "sandbox", "attachment;"},
		{"/taylor/ml-workbench/raw/" + ref + "/src/train.py?download=1", "application/octet-stream", false, "sandbox", "attachment;"},
	} {
		_, hdr := getPage(tc.path)
		if ct := hdr.Get("Content-Type"); ct != tc.wantCT {
			t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, ct, tc.wantCT)
		}
		if csp := hdr.Get("Content-Security-Policy"); !strings.Contains(csp, tc.wantCSP) {
			t.Fatalf("GET %s CSP = %q, want substring %q", tc.path, csp, tc.wantCSP)
		}
		cd := hdr.Get("Content-Disposition")
		if tc.wantCDPre == "" && cd != "" {
			t.Fatalf("GET %s Content-Disposition = %q, want empty (inline)", tc.path, cd)
		}
		if tc.wantCDPre != "" && !strings.HasPrefix(cd, tc.wantCDPre) {
			t.Fatalf("GET %s Content-Disposition = %q, want prefix %q", tc.path, cd, tc.wantCDPre)
		}
	}

	// Verify spoofed non-%PDF- file named .pdf NEVER renders an iframe on /blob/
	// and falls back to attachment + application/octet-stream + sandbox CSP on /raw/.
	spoofBlob, _ := getPage("/taylor/viewer-edge/blob/main/spoofed.pdf")
	if strings.Contains(spoofBlob, "<iframe") {
		t.Fatalf("spoofed.pdf blob page must not render an <iframe>!")
	}
	_, spoofRawHdr := getPage("/taylor/viewer-edge/raw/main/spoofed.pdf")
	if ct := spoofRawHdr.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("spoofed.pdf /raw/ Content-Type = %q, want application/octet-stream", ct)
	}
	if cd := spoofRawHdr.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Fatalf("spoofed.pdf /raw/ Content-Disposition = %q, want attachment", cd)
	}
	if csp := spoofRawHdr.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("spoofed.pdf /raw/ CSP = %q, want sandbox", csp)
	}

	// Verify /raw/ Content-Types + strict sandbox CSP for SVG & WAV!
	_, svgHdr := getPage("/taylor/ml-workbench/raw/" + ref + "/brand/mascot.svg")
	if ct := svgHdr.Get("Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("raw svg Content-Type = %q, want image/svg+xml", ct)
	}
	if csp := svgHdr.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("raw svg missing sandbox CSP: %q", csp)
	}
	_, wavHdr := getPage("/taylor/ml-workbench/raw/" + ref + "/audio/chime.wav")
	if ct := wavHdr.Get("Content-Type"); ct != "audio/wav" {
		t.Fatalf("raw wav Content-Type = %q, want audio/wav", ct)
	}
	if ar := wavHdr.Get("Accept-Ranges"); ar != "bytes" {
		t.Fatalf("raw wav missing Accept-Ranges: bytes (got %q)", ar)
	}
	// Safari requires HTTP 206 Partial Content for Range: bytes=0-1 on <audio> elements!
	rangeReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/taylor/ml-workbench/raw/"+ref+"/audio/chime.wav", nil)
	rangeReq.Header.Set("Range", "bytes=0-1")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("Range GET raw wav: %v", err)
	}
	rangeBytes, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || len(rangeBytes) != 2 || !strings.HasPrefix(rangeResp.Header.Get("Content-Range"), "bytes 0-1/") {
		t.Fatalf("Range GET wav = status %d len=%d Content-Range=%q, want 206 len=2", rangeResp.StatusCode, len(rangeBytes), rangeResp.Header.Get("Content-Range"))
	}

	// Verify JSONL tabular viewer renders cleanly and DuckDB-WASM is hidden by default.
	jsonlBody, _ := getPage("/taylor/viewer-edge/blob/main/events.jsonl")
	for _, want := range []string{"JSONL", "merge", "Server preview"} {
		if !strings.Contains(jsonlBody, want) {
			t.Fatalf("JSONL blob missing %q", want)
		}
	}
	if strings.Contains(jsonlBody, "Query in Browser with DuckDB-WASM") || strings.Contains(jsonlBody, "duckdb-wasm") {
		t.Fatalf("DuckDB-WASM panel and script must be hidden by default when EnableDuckDB=false")
	}

	// Verify DuckDB-WASM panel appears when explicitly enabled via Config.EnableDuckDB.
	duckSrv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("blob-viewer-duckdb-secret-32b!!!"),
		InviteOnly:   true,
		EnableDuckDB: true,
	})
	if err != nil {
		t.Fatalf("hub.New(EnableDuckDB): %v", err)
	}
	duckTS := httptest.NewServer(duckSrv)
	t.Cleanup(duckTS.Close)
	duckResp, err := http.Get(duckTS.URL + "/taylor/ml-workbench/blob/" + ref + "/data/eval.parquet")
	if err != nil {
		t.Fatalf("GET parquet with EnableDuckDB: %v", err)
	}
	duckBytes, _ := io.ReadAll(duckResp.Body)
	_ = duckResp.Body.Close()
	if duckResp.StatusCode != http.StatusOK || !strings.Contains(string(duckBytes), "Query in Browser with DuckDB-WASM") {
		t.Fatalf("expected DuckDB-WASM panel when EnableDuckDB=true (status=%d)", duckResp.StatusCode)
	}

	// Verify hostile notebook HTML/script payloads are strictly neutralized!
	nbBody, _ := getPage("/taylor/viewer-edge/blob/main/hostile.ipynb")
	if strings.Contains(nbBody, "<script>alert(") || strings.Contains(nbBody, "onerror=alert") {
		t.Fatalf("XSS payload leaked unescaped into hostile.ipynb HTML!")
	}
	if !strings.Contains(nbBody, "safe fallback") {
		t.Fatalf("expected safe text/plain fallback in hostile.ipynb")
	}

	// Verify truncated multi-byte UTF-8 file (>512 KiB with 3-byte runes) is NOT
	// misclassified as Binary when sliced at the 512 KiB boundary!
	bigUTF8 := strings.Repeat("🚀αβγ", (600<<10)/10)
	_, err = extraRB.Commit(ctx, "utf8-trunc", team.Owner, "add >512KiB multibyte UTF-8 text", nil, seed.FileTree{}.
		SetString("notes.txt", bigUTF8))
	if err != nil {
		t.Fatal(err)
	}
	utf8Body, _ := getPage("/taylor/viewer-edge/blob/utf8-trunc/notes.txt")
	if strings.Contains(utf8Body, "Binary blob") {
		t.Fatalf("truncated multi-byte UTF-8 file was misclassified as Binary")
	}
	if !strings.Contains(utf8Body, "Showing first 512 KiB") {
		t.Fatalf("expected truncation banner on >512 KiB UTF-8 file")
	}

	// Verify encrypted repository renders explicit zero-knowledge notice on /blob/
	// and returns 403 Forbidden on /raw/ instead of an opaque 404!
	encRB, err := env.RecreateRepo(ctx, team.Owner, "encrypted-vault", "Zero-knowledge encrypted repo", "public")
	if err != nil {
		t.Fatal(err)
	}
	_ = encRB.Store.Delete(ctx, "config.json")
	if _, err := encRB.Store.PutIfAbsent(ctx, "config.json", strings.NewReader(`{"format_version":1,"encryption":{"mode":"age","version":1}}`)); err != nil {
		t.Fatal(err)
	}
	encBlobBody, _ := getPage("/taylor/encrypted-vault/blob/main/secret.parquet")
	if !strings.Contains(encBlobBody, "Zero-knowledge encrypted repository") {
		t.Fatalf("expected explicit zero-knowledge encrypted notice on /blob/, got:\n%s", encBlobBody)
	}
	encRawResp, err := http.Get(ts.URL + "/taylor/encrypted-vault/raw/main/secret.parquet")
	if err != nil {
		t.Fatal(err)
	}
	_ = encRawResp.Body.Close()
	if encRawResp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET encrypted /raw/ = %d, want 403", encRawResp.StatusCode)
	}
}
