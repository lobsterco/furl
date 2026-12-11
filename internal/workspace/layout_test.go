package workspace

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/internal/chunk"
)

func TestCopyFileCreatesParents(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src.bin")
	payload := bytes.Repeat([]byte("data"), 1000)
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "deep", "nested", "dst.bin")
	if err := CopyFile(src, dst); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("copy mismatch")
	}
}

func TestCloneOrCopyOverwritesExisting(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src.bin")
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "dst.bin")
	if err := os.WriteFile(dst, []byte("old-and-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CloneOrCopy(src, dst); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" {
		t.Fatalf("dst = %q", got)
	}
}

func TestFileInodeIsStable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	first := FileInode(fi)
	if first == 0 {
		t.Skip("inode unavailable on this platform")
	}
	fi2, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if FileInode(fi2) != first {
		t.Fatal("inode changed for an untouched file")
	}
}

func TestOpenStateIsIdempotent(t *testing.T) {
	root := t.TempDir()
	db1, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := db1.UpsertCheckout(CheckoutRow{CheckoutID: "c", DirPath: root, Branch: "main", Head: "s", ViewJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := db1.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := OpenState(root)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	rows, err := db2.ListCheckouts()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CheckoutID != "c" {
		t.Fatalf("state did not survive reopen: %+v", rows)
	}
}

func TestRepoConfigDefaults(t *testing.T) {
	root := t.TempDir()
	cfg, err := LoadRepoConfig(root)
	if err == nil {
		t.Fatal("expected ErrNotARepo for an uninitialized directory")
	}
	if err := SaveRepoConfig(root, RepoConfig{}); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadRepoConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxCacheBytes != DefaultMaxCacheBytes || cfg.Concurrency != DefaultConcurrency || cfg.Version != 1 {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if cfg.HasRemote() {
		t.Fatal("no remote expected")
	}
	cfg.Remote.URI = "s3://b/p"
	if !cfg.HasRemote() {
		t.Fatal("remote should be reported")
	}
}

func TestLoadStatsAndBatchPackIndex(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.UpsertCheckout(CheckoutRow{CheckoutID: "c1", DirPath: root, Branch: "main", Head: "h1", ViewJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertCheckout(CheckoutRow{CheckoutID: "c2", DirPath: filepath.Join(root, "fork"), Branch: "exp", Head: "h1", ViewJSON: "{}"}); err != nil {
		t.Fatal(err)
	}

	if err := db.FlushStats([]StatRow{
		{CheckoutID: "c1", Path: "a.go", MtimeNS: 1, Size: 10, Inode: 1, Mode: 0o644, FileHash: "ha", ChunksJSON: `["ca"]`},
		{CheckoutID: "c1", Path: "b.go", MtimeNS: 2, Size: 20, Inode: 2, Mode: 0o644, FileHash: "hb", ChunksJSON: `["cb"]`},
		{CheckoutID: "c2", Path: "other.go", MtimeNS: 3, Size: 30, Inode: 3, Mode: 0o644, FileHash: "hc", ChunksJSON: `["cc"]`},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := db.LoadStats("c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["a.go"].FileHash != "ha" || got["b.go"].FileHash != "hb" {
		t.Fatalf("LoadStats(c1) = %+v", got)
	}
	if _, leaked := got["other.go"]; leaked {
		t.Fatal("LoadStats leaked another checkout's stat rows")
	}

	if err := db.PutChunkLocations([]ChunkLocationRow{
		{Hash: "ca", Location: chunk.Location{PackHash: "p1", Offset: 12, StoredLen: 10, RawLen: 10}, Source: "local"},
		{Hash: "cb", Location: chunk.Location{PackHash: "p1", Offset: 22, StoredLen: 20, RawLen: 20}, Source: "local"},
		{Hash: "ca", Location: chunk.Location{PackHash: "p2", Offset: 99, StoredLen: 10, RawLen: 10}, Source: "remote"},
	}); err != nil {
		t.Fatal(err)
	}
	known, err := db.KnownChunks()
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 2 {
		t.Fatalf("KnownChunks len = %d, want 2", len(known))
	}
	if _, ok := known["ca"]; !ok {
		t.Fatal("missing ca")
	}
	if _, ok := known["cb"]; !ok {
		t.Fatal("missing cb")
	}
	// Duplicate insert must preserve the original pack location (ON CONFLICT DO NOTHING).
	loc, ok, err := db.ChunkLocation("ca")
	if err != nil || !ok || loc.PackHash != "p1" {
		t.Fatalf("ChunkLocation(ca) = %+v ok=%v err=%v", loc, ok, err)
	}
}
