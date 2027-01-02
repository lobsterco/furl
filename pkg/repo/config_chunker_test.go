package repo

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func replaceRepoConfig(t *testing.T, r *Repo, body string) {
	t.Helper()
	ctx := context.Background()
	for _, st := range []store.Store{r.Local, r.Remote} {
		if st == nil {
			continue
		}
		if err := st.Delete(ctx, "config.json"); err != nil {
			t.Fatalf("delete config.json: %v", err)
		}
		if _, err := st.PutIfAbsent(ctx, "config.json", strings.NewReader(body)); err != nil {
			t.Fatalf("put config.json: %v", err)
		}
	}
}

func chunkHashes(t *testing.T, opts chunk.Options, data []byte) []string {
	t.Helper()
	var got []string
	if _, _, err := chunk.ChunkReader(bytes.NewReader(data), opts, func(h [32]byte, _ []byte) error {
		got = append(got, chunk.Hex(h))
		return nil
	}); err != nil {
		t.Fatalf("ChunkReader: %v", err)
	}
	return got
}

func manifestEntry(t *testing.T, r *Repo, path string) manifest.Entry {
	t.Helper()
	ctx := context.Background()
	commit, err := r.HeadCommit(ctx)
	if err != nil {
		t.Fatalf("HeadCommit: %v", err)
	}
	m, err := manifest.LoadSealed(ctx, r.Content, commit.Manifest, r.Cipher)
	if err != nil {
		t.Fatalf("LoadSealed: %v", err)
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		t.Fatalf("EntriesSealed: %v", err)
	}
	for _, e := range entries {
		if e.Path == path {
			return e
		}
	}
	t.Fatalf("manifest entry %q not found", path)
	return manifest.Entry{}
}

func TestConfigChunkerOptionsAreAuthoritative(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	custom := `{"format_version":1,"hash":"blake3","chunker":{"algorithm":"fastcdc","min_bytes":4096,"avg_bytes":8192,"max_bytes":16384},"compression":"zstd"}`
	replaceRepoConfig(t, r, custom)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = Open(dir)
	if err != nil {
		t.Fatalf("Open with custom chunker config: %v", err)
	}
	defer r.Close()

	opts := r.ChunkOptions()
	if opts.MinBytes != 4096 || opts.AvgBytes != 8192 || opts.MaxBytes != 16384 {
		t.Fatalf("ChunkOptions = %+v, want 4096/8192/16384", opts)
	}
	data := deterministicNoise(4242, 128<<10)
	writeFile(t, dir, "data.bin", data)
	mustCommit(t, r, "custom chunker")

	entry := manifestEntry(t, r, "data.bin")
	wantCustom := chunkHashes(t, chunk.Options{MinBytes: 4096, AvgBytes: 8192, MaxBytes: 16384}, data)
	if strings.Join(entry.Chunks, ",") != strings.Join(wantCustom, ",") {
		t.Fatalf("chunks did not use config.json parameters: got %d chunks, want %d", len(entry.Chunks), len(wantCustom))
	}
	wantDefault := chunkHashes(t, chunk.Options{}, data)
	if strings.Join(entry.Chunks, ",") == strings.Join(wantDefault, ",") {
		t.Fatal("custom chunker produced identical boundaries to defaults; test data is not discriminating")
	}

	// A later commit must chunk consistently with the same config.
	data2 := deterministicNoise(4243, 96<<10)
	writeFile(t, dir, "data.bin", data2)
	mustCommit(t, r, "second custom chunker commit")
	entry = manifestEntry(t, r, "data.bin")
	wantCustom2 := chunkHashes(t, chunk.Options{MinBytes: 4096, AvgBytes: 8192, MaxBytes: 16384}, data2)
	if strings.Join(entry.Chunks, ",") != strings.Join(wantCustom2, ",") {
		t.Fatalf("second commit chunks did not use config.json parameters: got %d, want %d", len(entry.Chunks), len(wantCustom2))
	}
}

func TestCloneCarriesChunkerConfigAndUsesIt(t *testing.T) {
	ctx := context.Background()
	originURI := "file://" + filepath.Join(t.TempDir(), "origin")
	srcDir := t.TempDir()
	src, err := Init(srcDir, originURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	custom := `{"format_version":1,"hash":"blake3","chunker":{"algorithm":"fastcdc","min_bytes":2048,"avg_bytes":4096,"max_bytes":8192},"compression":"zstd"}`
	replaceRepoConfig(t, src, custom)
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	src, err = Open(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	writeFile(t, srcDir, "seed.bin", deterministicNoise(101, 32<<10))
	mustCommit(t, src, "seed")
	if err := src.Push(ctx); err != nil {
		t.Fatalf("push: %v", err)
	}

	cloneDir := filepath.Join(t.TempDir(), "clone")
	bob, err := Clone(ctx, originURI, cloneDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	defer bob.Close()
	opts := bob.ChunkOptions()
	if opts.MinBytes != 2048 || opts.AvgBytes != 4096 || opts.MaxBytes != 8192 {
		t.Fatalf("cloned ChunkOptions = %+v, want 2048/4096/8192", opts)
	}
	data := deterministicNoise(102, 64<<10)
	writeFile(t, cloneDir, "new.bin", data)
	mustCommit(t, bob, "clone commit")
	entry := manifestEntry(t, bob, "new.bin")
	want := chunkHashes(t, chunk.Options{MinBytes: 2048, AvgBytes: 4096, MaxBytes: 8192}, data)
	if strings.Join(entry.Chunks, ",") != strings.Join(want, ",") {
		t.Fatalf("clone commit did not use remote chunker config: got %d chunks, want %d", len(entry.Chunks), len(want))
	}
}

func TestMissingChunkerConfigFallsBackToDefaults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
	}{
		{"missing block", `{"format_version":1,"hash":"blake3","compression":"zstd"}`},
		{"zero fields", `{"format_version":1,"chunker":{"algorithm":"","min_bytes":0,"avg_bytes":0,"max_bytes":0}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r, err := Init(dir, "", "", false)
			if err != nil {
				t.Fatal(err)
			}
			replaceRepoConfig(t, r, tc.config)
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			r, err = Open(dir)
			if err != nil {
				t.Fatalf("Open fallback config: %v", err)
			}
			defer r.Close()
			opts := r.ChunkOptions()
			if opts.MinBytes != chunk.DefaultMinBytes || opts.AvgBytes != chunk.DefaultAvgBytes || opts.MaxBytes != chunk.DefaultMaxBytes {
				t.Fatalf("fallback ChunkOptions = %+v, want defaults", opts)
			}
		})
	}
}

func TestInvalidChunkerConfigRejected(t *testing.T) {
	cases := []struct {
		name   string
		config string
		want   string
	}{
		{
			name:   "unknown algorithm",
			config: `{"format_version":1,"chunker":{"algorithm":"rolling-hash","min_bytes":1024,"avg_bytes":2048,"max_bytes":4096}}`,
			want:   "unsupported chunker algorithm",
		},
		{
			name:   "negative size",
			config: `{"format_version":1,"chunker":{"algorithm":"fastcdc","min_bytes":-1,"avg_bytes":2048,"max_bytes":4096}}`,
			want:   "negative chunker size",
		},
		{
			name:   "min above max",
			config: `{"format_version":1,"chunker":{"algorithm":"fastcdc","min_bytes":8192,"avg_bytes":4096,"max_bytes":4096}}`,
			want:   "invalid chunker bounds",
		},
		{
			name:   "avg outside range",
			config: `{"format_version":1,"chunker":{"algorithm":"fastcdc","min_bytes":1024,"avg_bytes":8192,"max_bytes":4096}}`,
			want:   "invalid chunker bounds",
		},
		{
			name:   "partial config avg below default min",
			config: `{"format_version":1,"chunker":{"algorithm":"fastcdc","min_bytes":0,"avg_bytes":8192,"max_bytes":0}}`,
			want:   "invalid chunker bounds",
		},
		{
			name:   "max exceeds supported limit",
			config: `{"format_version":1,"chunker":{"algorithm":"fastcdc","min_bytes":4096,"avg_bytes":8192,"max_bytes":33554432}}`,
			want:   "exceeds supported limit",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r, err := Init(dir, "", "", false)
			if err != nil {
				t.Fatal(err)
			}
			replaceRepoConfig(t, r, tc.config)
			_ = r.Close()
			if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Open invalid config = %v, want error containing %q", err, tc.want)
			}
			// Ensure the failure path cleans up any opened local resources.
			if _, err := os.Stat(filepath.Join(dir, ".furl", "repo.json")); err != nil {
				t.Fatalf("repo.json unexpectedly removed after invalid config: %v", err)
			}
		})
	}
}
