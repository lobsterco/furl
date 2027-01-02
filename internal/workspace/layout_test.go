package workspace

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/view"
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

func TestFileChangeTimeIsStable(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	first := FileChangeTimeNS(fi)
	if first == 0 {
		t.Skip("ctime unavailable on this platform")
	}
	fi2, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if FileChangeTimeNS(fi2) != first {
		t.Fatal("ctime changed for an untouched file")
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
	if cfg.Perf != (PerfConfig{
		PackTargetBytes:             DefaultPackTargetBytes,
		CoalesceGapBytes:            DefaultCoalesceGapBytes,
		CoalesceMaxRangeBytes:       DefaultCoalesceMaxRangeBytes,
		MaterializeCoalesceGapBytes: DefaultMaterializeCoalesceGapBytes,
		MaterializeBatchBytes:       DefaultMaterializeBatchBytes,
		MaxPrefetchBytes:            DefaultMaxPrefetchBytes,
		ScanReadWorkers:             DefaultScanReadWorkers,
		MaterializeWriteWorkers:     DefaultMaterializeWriteWorkers,
	}) {
		t.Fatalf("perf defaults not applied: %+v", cfg.Perf)
	}
	if cfg.HasRemote() {
		t.Fatal("no remote expected")
	}
	cfg.Remote.URI = "s3://b/p"
	if !cfg.HasRemote() {
		t.Fatal("remote should be reported")
	}
}

func TestLegacyRepoConfigMissingPerfGetsDefaults(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(Dir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{"version":1,"repo_id":"rep_legacy","remote":{"uri":""},"max_cache_bytes":21474836480,"concurrency":16}`
	if err := os.WriteFile(RepoConfigPath(root), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRepoConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Perf.PackTargetBytes != DefaultPackTargetBytes ||
		cfg.Perf.CoalesceGapBytes != DefaultCoalesceGapBytes ||
		cfg.Perf.MaterializeBatchBytes != DefaultMaterializeBatchBytes ||
		cfg.Perf.ScanReadWorkers != DefaultScanReadWorkers {
		t.Fatalf("legacy config perf defaults = %+v", cfg.Perf)
	}
}

func TestRepoConfigPerfCustomValuesPreserved(t *testing.T) {
	root := t.TempDir()
	want := PerfConfig{
		PackTargetBytes:             4 << 20,
		CoalesceGapBytes:            32 << 10,
		CoalesceMaxRangeBytes:       8 << 20,
		MaterializeCoalesceGapBytes: 8 << 10,
		MaterializeBatchBytes:       32 << 20,
		MaxPrefetchBytes:            64 << 20,
		ScanReadWorkers:             2,
		MaterializeWriteWorkers:     2,
	}
	if err := SaveRepoConfig(root, RepoConfig{Perf: want}); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRepoConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Perf != want {
		t.Fatalf("custom perf values = %+v, want %+v", cfg.Perf, want)
	}
}

func TestRepoConfigPerfClamp(t *testing.T) {
	root := t.TempDir()
	if err := SaveRepoConfig(root, RepoConfig{
		Perf: PerfConfig{
			PackTargetBytes:             1,
			CoalesceGapBytes:            -1,
			CoalesceMaxRangeBytes:       1,
			MaterializeCoalesceGapBytes: 1 << 40,
			MaterializeBatchBytes:       1,
			MaxPrefetchBytes:            1,
			ScanReadWorkers:             1000,
			MaterializeWriteWorkers:     -5,
		},
	}); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRepoConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Perf
	if p.PackTargetBytes != MinPackTargetBytes ||
		p.CoalesceGapBytes != DefaultCoalesceGapBytes ||
		p.CoalesceMaxRangeBytes != MinCoalesceMaxRangeBytes ||
		p.MaterializeCoalesceGapBytes != MaxCoalesceMaxRangeBytes ||
		p.MaterializeBatchBytes != MinMaterializeBatchBytes ||
		p.MaxPrefetchBytes != MinMaxPrefetchBytes ||
		p.ScanReadWorkers != MaxPerfWorkers ||
		p.MaterializeWriteWorkers != DefaultMaterializeWriteWorkers {
		t.Fatalf("perf clamps = %+v", p)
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
		{CheckoutID: "c1", Path: "a.go", MtimeNS: 1, Size: 10, Inode: 1, Mode: 0o644, FileHash: "ha", Chunks: []string{"ca"}},
		{CheckoutID: "c1", Path: "b.go", MtimeNS: 2, Size: 20, Inode: 2, Mode: 0o644, FileHash: "hb", Chunks: []string{"cb"}},
		{CheckoutID: "c2", Path: "other.go", MtimeNS: 3, Size: 30, Inode: 3, Mode: 0o644, FileHash: "hc", Chunks: []string{"cc"}},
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
	batchRows := make([]ChunkLocationRow, 0, 405)
	batchRows = append(batchRows,
		ChunkLocationRow{Hash: "ca", Location: chunk.Location{PackHash: "p1", Offset: 12, StoredLen: 10, RawLen: 10}, Source: "local"},
		ChunkLocationRow{Hash: "cb", Location: chunk.Location{PackHash: "p1", Offset: 22, StoredLen: 20, RawLen: 20}, Source: "remote"},
	)
	for i := 0; i < 405; i++ {
		h := fmt.Sprintf("batch-%03d", i)
		batchRows = append(batchRows, ChunkLocationRow{Hash: h, Location: chunk.Location{PackHash: "p2", Offset: int64(i), StoredLen: 1, RawLen: 1}, Source: "remote"})
	}
	if err := db.PutChunkLocations(batchRows); err != nil {
		t.Fatal(err)
	}
	hashes := []string{"ca", "cb", "missing"}
	for i := 0; i < 405; i++ {
		hashes = append(hashes, fmt.Sprintf("batch-%03d", i))
	}
	located, err := db.ChunkLocationsWithSource(hashes)
	if err != nil {
		t.Fatal(err)
	}
	if len(located) != 407 {
		t.Fatalf("ChunkLocationsWithSource len = %d, want 407", len(located))
	}
	if got := located["ca"]; got.Location.PackHash != "p1" || got.Source != "local" {
		t.Fatalf("located ca = %+v", got)
	}
	if got := located["batch-404"]; got.Location.PackHash != "p2" || got.Source != "remote" || got.Location.Offset != 404 {
		t.Fatalf("located batch-404 = %+v", got)
	}
	if _, ok := located["missing"]; ok {
		t.Fatal("ChunkLocationsWithSource invented a missing hash")
	}
}

func TestStatStreamOrderAndIsolation(t *testing.T) {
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
		{CheckoutID: "c1", Path: "z.go", MtimeNS: 1, Size: 1, Inode: 1, Mode: 0o644, FileHash: "hz", Chunks: []string{"cz"}},
		{CheckoutID: "c1", Path: "a.go", MtimeNS: 2, Size: 2, Inode: 2, Mode: 0o644, FileHash: "ha", Chunks: []string{"ca"}},
		{CheckoutID: "c1", Path: "m.go", MtimeNS: 3, Size: 3, Inode: 3, Mode: 0o644, FileHash: "hm", Chunks: []string{"cm"}},
		{CheckoutID: "c2", Path: "other.go", MtimeNS: 4, Size: 4, Inode: 4, Mode: 0o644, FileHash: "ho", Chunks: []string{"co"}},
	}); err != nil {
		t.Fatal(err)
	}

	stream, err := db.OpenStatStream("c1")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	var rows []StatRow
	for stream.Next() {
		row := stream.Row()
		paths = append(paths, row.Path)
		rows = append(rows, row)
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(paths), "[a.go m.go z.go]"; got != want {
		t.Fatalf("StatStream order = %s, want %s", got, want)
	}
	if len(rows) != 3 || rows[0].FileHash != "ha" || len(rows[2].Chunks) != 1 || rows[2].Chunks[0] != "cz" {
		t.Fatalf("StatStream rows = %+v", rows)
	}
	slim, err := db.OpenStatStreamSlim("c1")
	if err != nil {
		t.Fatal(err)
	}
	var slimRows []StatRow
	for slim.Next() {
		slimRows = append(slimRows, slim.Row())
	}
	if err := slim.Err(); err != nil {
		t.Fatal(err)
	}
	if err := slim.Close(); err != nil {
		t.Fatal(err)
	}
	if len(slimRows) != 3 || slimRows[0].Path != "a.go" || slimRows[0].FileHash != "ha" || slimRows[2].FileHash != "hz" || slimRows[2].MtimeNS != 1 {
		t.Fatalf("slim StatStream rows = %+v", slimRows)
	}
	for _, r := range slimRows {
		if len(r.Chunks) != 0 || r.CheckoutID != "" {
			t.Fatalf("slim StatStream should omit chunks/checkout: %+v", r)
		}
	}

	empty, err := db.OpenStatStream("missing")
	if err != nil {
		t.Fatal(err)
	}
	if empty.Next() {
		t.Fatal("StatStream returned rows for an unknown checkout")
	}
	if err := empty.Err(); err != nil {
		t.Fatal(err)
	}
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	// Closing twice is harmless and releases the single DB connection.
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "b.go", MtimeNS: 5, Size: 5, Inode: 5, Mode: 0o644, FileHash: "hb", Chunks: []string{"cb"}}); err != nil {
		t.Fatalf("DB unusable after stream close: %v", err)
	}
}

func TestCheckoutStateVersionAndCommitNaming(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(Dir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	// Version 1 state (pre-commit-rename) must fail loudly rather than decode
	// an empty PendingMerge/MergeRef commit hash from the removed field.
	legacy := `{"version":1,"checkout_id":"chk_old","repo_root":"` + root + `","branch":"main","head":"abc","merging":[{"ref":"exp","snapshot":"def"}],"merge":{"ref":"exp","snapshot":"def"}}`
	if err := os.WriteFile(CheckoutPath(root), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCheckoutFile(root); err == nil || !strings.Contains(err.Error(), "unsupported checkout state version 1") {
		t.Fatalf("LoadCheckoutFile(version 1) err=%v, want loud version rejection", err)
	}

	// Current state round-trips merge commit fields and writes the commit key.
	info := CheckoutInfo{
		CheckoutID:   "chk_new",
		RepoRoot:     root,
		Branch:       "main",
		Head:         "abc",
		View:         view.FullSpec(),
		Merging:      []MergeRef{{Ref: "exp", Commit: "def"}},
		PendingMerge: &PendingMerge{Ref: "exp", Commit: "def"},
	}
	if err := SaveCheckout(root, info); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(CheckoutPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"commit": "def"`) || strings.Contains(string(raw), `"snapshot"`) {
		t.Fatalf("checkout.json merge naming = %s", raw)
	}
	if !strings.Contains(string(raw), fmt.Sprintf(`"version": %d`, CheckoutVersion)) {
		t.Fatalf("checkout.json version = %s", raw)
	}
	got, err := LoadCheckoutFile(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != CheckoutVersion || got.PendingMerge == nil || got.PendingMerge.Commit != "def" || len(got.Merging) != 1 || got.Merging[0].Commit != "def" {
		t.Fatalf("checkout state round-trip = %+v", got)
	}
}
