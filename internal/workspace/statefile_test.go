package workspace

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
)

func statPaths(db *DB, checkoutID string) []string {
	stream, err := db.OpenStatStream(checkoutID)
	if err != nil {
		panic(err)
	}
	defer stream.Close()
	var out []string
	for stream.Next() {
		out = append(out, stream.Row().Path)
	}
	return out
}

func TestStatCacheLogMergeAndCompaction(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertCheckout(CheckoutRow{CheckoutID: "c1", DirPath: root, Branch: "main", Head: "h", ViewJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := db.FlushStats([]StatRow{
		{CheckoutID: "c1", Path: "b.go", MtimeNS: 2, Size: 20, Inode: 2, Mode: 0o644, FileHash: "hb", Chunks: []string{"cb1", "cb2"}},
		{CheckoutID: "c1", Path: "a.go", MtimeNS: 1, Size: 10, Inode: 1, Mode: 0o644, FileHash: "ha", Chunks: []string{"ca"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(statPaths(db, "c1")); got != "[a.go b.go]" {
		t.Fatalf("initial stream = %s", got)
	}
	// Small updates append to the log: overwrite a.go, delete b.go, add c.go.
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "a.go", MtimeNS: 11, Size: 11, Inode: 11, Mode: 0o644, FileHash: "ha2", Chunks: []string{"ca2"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteStat("c1", "b.go"); err != nil {
		t.Fatal(err)
	}
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "c.go", MtimeNS: 3, Size: 30, Inode: 3, Mode: 0o644, FileHash: "hc", Chunks: []string{"cc"}}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(statPaths(db, "c1")); got != "[a.go c.go]" {
		t.Fatalf("merged stream = %s", got)
	}
	got, err := db.LoadStats("c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["a.go"].FileHash != "ha2" || got["a.go"].MtimeNS != 11 || len(got["a.go"].Chunks) != 1 || got["a.go"].Chunks[0] != "ca2" {
		t.Fatalf("LoadStats after log = %+v", got)
	}
	if _, ok := got["b.go"]; ok {
		t.Fatal("deleted b.go still present")
	}
	row, ok, err := db.GetStat("c1", "c.go")
	if err != nil || !ok || row.FileHash != "hc" {
		t.Fatalf("GetStat c.go = %+v ok=%v err=%v", row, ok, err)
	}
	if _, ok, err := db.GetStat("c1", "b.go"); err != nil || ok {
		t.Fatalf("GetStat deleted b.go ok=%v err=%v", ok, err)
	}
	// Re-add a previously deleted path.
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "b.go", MtimeNS: 21, Size: 21, Inode: 21, Mode: 0o755, FileHash: "hb2", Chunks: []string{"cb3"}}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(statPaths(db, "c1")); got != "[a.go b.go c.go]" {
		t.Fatalf("re-add stream = %s", got)
	}
	// Slim stream omits chunks/checkout; full stream includes chunks.
	slim, err := db.OpenStatStreamSlim("c1")
	if err != nil {
		t.Fatal(err)
	}
	for slim.Next() {
		r := slim.Row()
		if len(r.Chunks) != 0 || r.CheckoutID != "" {
			t.Fatalf("slim row = %+v", r)
		}
	}
	if err := slim.Close(); err != nil {
		t.Fatal(err)
	}
	// Batch delete.
	if err := db.DeleteStats("c1", []string{"a.go", "c.go"}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(statPaths(db, "c1")); got != "[b.go]" {
		t.Fatalf("batch delete stream = %s", got)
	}
	// Force a compaction and ensure the log is removed and state survives.
	if err := db.rewriteStatSnapshot("c1", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db.statLogPath("c1")); !os.IsNotExist(err) {
		t.Fatalf("log should be removed after compaction (err=%v)", err)
	}
	if got := fmt.Sprint(statPaths(db, "c1")); got != "[b.go]" {
		t.Fatalf("post-compaction stream = %s", got)
	}
	// A large FlushStats group rewrites directly instead of growing the log.
	big := make([]StatRow, 0, 1500)
	for i := 0; i < 1500; i++ {
		big = append(big, StatRow{
			CheckoutID: "c1",
			Path:       fmt.Sprintf("bulk/%04d/file.go", i),
			MtimeNS:    int64(i),
			Size:       int64(i),
			Inode:      int64(i),
			Mode:       0o644,
			FileHash:   strings.Repeat("a", 64),
			Chunks:     []string{strings.Repeat("b", 64)},
		})
	}
	if err := db.FlushStats(big); err != nil {
		t.Fatal(err)
	}
	if got, err := db.LoadStats("c1"); err != nil || len(got) != 1501 {
		t.Fatalf("bulk LoadStats len=%d err=%v", len(got), err)
	}
	// A corrupt/truncated log tail must be ignored without losing valid frames.
	f, err := os.OpenFile(db.statLogPath("c1"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{9, 0, 0, 0, 1, 2, 3, 4, 'x'}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if got := fmt.Sprint(statPaths(db, "c1")); !strings.HasPrefix(got, "[b.go bulk/0000/file.go") {
		t.Fatalf("stream after corrupt tail = %.80s", got)
	}
}

func TestStatCacheCompactionOnDeletes(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows := make([]StatRow, 0, 200)
	for i := 0; i < 200; i++ {
		rows = append(rows, StatRow{CheckoutID: "c1", Path: fmt.Sprintf("f%04d", i), MtimeNS: 1, Size: 1, Inode: 1, Mode: 0o644, FileHash: "h"})
	}
	if err := db.FlushStats(rows); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, 1500)
	long := strings.Repeat("p", 200)
	for i := 0; i < 1500; i++ {
		paths = append(paths, fmt.Sprintf("%s/%06d", long, i))
	}
	if err := db.DeleteStats("c1", paths); err != nil {
		t.Fatal(err)
	}
	// The delete batch exceeded the log threshold, so it compacted.
	if _, err := os.Stat(db.statLogPath("c1")); !os.IsNotExist(err) {
		t.Fatalf("expected delete batch to compact log (err=%v)", err)
	}
	if got := len(statPaths(db, "c1")); got != 200 {
		t.Fatalf("rows after unrelated deletes = %d, want 200", got)
	}
}

func TestStatCacheCorruptSnapshotSelfHeals(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "a.go", MtimeNS: 1, Size: 1, Inode: 1, Mode: 0o644, FileHash: "ha"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db.statSnapPath("c1"), []byte("not a snapshot"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadStats("c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("corrupt snapshot should read as empty, got %+v", got)
	}
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "b.go", MtimeNS: 2, Size: 2, Inode: 2, Mode: 0o644, FileHash: "hb"}); err != nil {
		t.Fatal(err)
	}
	got, err = db.LoadStats("c1")
	if err != nil || len(got) != 1 {
		t.Fatalf("self-heal LoadStats = %+v err=%v", got, err)
	}
}

func TestStatCacheLegacySnapshotAndLogIgnored(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "a.go", MtimeNS: 1, CtimeNS: 2, Size: 1, Inode: 1, Mode: 0o644, FileHash: "ha"}); err != nil {
		t.Fatal(err)
	}
	// Simulate a previous-format cache: old snapshot magic plus a log beside it.
	snapPath := db.statSnapPath("c1")
	data, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 8 || string(data[:8]) != string(statSnapMagic[:]) {
		t.Fatalf("unexpected snapshot header %q", data[:min(len(data), 8)])
	}
	copy(data[:8], "FSTAT001")
	if err := os.WriteFile(snapPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db.statLogPath("c1"), []byte("legacy-log"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := db.LoadStats("c1")
	if err != nil || len(got) != 0 {
		t.Fatalf("legacy cache LoadStats = %+v err=%v, want empty", got, err)
	}
	// The next write must replace the legacy snapshot and drop its log.
	if err := db.PutStat(StatRow{CheckoutID: "c1", Path: "b.go", MtimeNS: 2, CtimeNS: 3, Size: 2, Inode: 2, Mode: 0o644, FileHash: "hb"}); err != nil {
		t.Fatal(err)
	}
	got, err = db.LoadStats("c1")
	if err != nil || len(got) != 1 || got["b.go"].CtimeNS != 3 {
		t.Fatalf("healed LoadStats = %+v err=%v", got, err)
	}
	if _, err := os.Stat(db.statLogPath("c1")); !os.IsNotExist(err) {
		t.Fatalf("legacy log should be removed after snapshot rewrite (err=%v)", err)
	}
}

func TestPackIndexSnapshotLogAndMutations(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	loc := func(pack string, off int64) chunk.Location {
		return chunk.Location{PackHash: pack, Offset: off, StoredLen: 10, RawLen: 20, Compression: 1}
	}
	if err := db.PutChunkLocations([]ChunkLocationRow{
		{Hash: "ca", Location: loc("p1", 1), Source: "local"},
		{Hash: "cb", Location: loc("p1", 2), Source: "local"},
		{Hash: "ca", Location: loc("p2", 99), Source: "remote"}, // duplicate ignored (first wins)
	}); err != nil {
		t.Fatal(err)
	}
	l, src, ok, err := db.ChunkLocationWithSource("ca")
	if err != nil || !ok || l.PackHash != "p1" || l.Offset != 1 || src != "local" {
		t.Fatalf("ca = %+v src=%q ok=%v err=%v", l, src, ok, err)
	}
	// Append a log update + delete + insert.
	if err := db.UpsertChunkLocation("cb", loc("p9", 55), "remote"); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteChunkLocation("ca"); err != nil {
		t.Fatal(err)
	}
	if err := db.PutChunkLocation("cc", loc("p3", 3), "local"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := db.ChunkLocationWithSource("ca"); err != nil || ok {
		t.Fatalf("deleted ca ok=%v err=%v", ok, err)
	}
	l, src, ok, err = db.ChunkLocationWithSource("cb")
	if err != nil || !ok || l.PackHash != "p9" || l.Offset != 55 || src != "remote" {
		t.Fatalf("upserted cb = %+v src=%q ok=%v err=%v", l, src, ok, err)
	}
	known, err := db.KnownChunks()
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 2 {
		t.Fatalf("KnownChunks = %v, want cb,cc", known)
	}
	if _, ok := known["ca"]; ok {
		t.Fatal("deleted ca still known")
	}
	batch, err := db.ChunkLocationsWithSource([]string{"cb", "cc", "missing"})
	if err != nil || len(batch) != 2 || batch["cc"].Location.PackHash != "p3" {
		t.Fatalf("batch = %+v err=%v", batch, err)
	}
	// Delete by pack removes matching rows even when log overlays are active.
	if err := db.PutChunkLocation("cd", loc("p3", 4), "local"); err != nil {
		t.Fatal(err)
	}
	if err := db.DeletePackIndex("p3"); err != nil {
		t.Fatal(err)
	}
	known, err = db.KnownChunks()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := known["cc"]; ok {
		t.Fatal("cc should be removed by DeletePackIndex(p3)")
	}
	if _, ok := known["cb"]; !ok {
		t.Fatal("cb should survive DeletePackIndex(p3)")
	}
	// Rename source updates both snapshot and log entries.
	if err := db.UpsertChunkLocation("ce", loc("p4", 5), "old"); err != nil {
		t.Fatal(err)
	}
	if err := db.RenamePackSource("old", "new"); err != nil {
		t.Fatal(err)
	}
	if _, src, ok, err := db.ChunkLocationWithSource("ce"); err != nil || !ok || src != "new" {
		t.Fatalf("ce after rename src=%q ok=%v err=%v", src, ok, err)
	}
	// Ingested markers + DeletePackSource clearing them.
	if err := db.MarkIndexIngested("idx-1"); err != nil {
		t.Fatal(err)
	}
	if ingested, err := db.IndexIngested("idx-1"); err != nil || !ingested {
		t.Fatalf("IndexIngested = %v err=%v", ingested, err)
	}
	if err := db.DeletePackSource("new"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := db.ChunkLocationWithSource("ce"); err != nil || ok {
		t.Fatalf("ce after DeletePackSource ok=%v err=%v", ok, err)
	}
	if ingested, err := db.IndexIngested("idx-1"); err != nil || ingested {
		t.Fatalf("ingested should be cleared by DeletePackSource: %v err=%v", ingested, err)
	}
}

func TestPackIndexCompactionAndCorruption(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pack := strings.Repeat("a", 64)
	source := "remote"
	for i := 0; i < 2000; i++ {
		key := fmt.Sprintf("%064x", i)
		if err := db.UpsertChunkLocation(key, chunk.Location{PackHash: pack, Offset: int64(i), StoredLen: 1, RawLen: 1}, source); err != nil {
			t.Fatal(err)
		}
	}
	if fileSize(db.packSnapPath()) == 0 {
		t.Fatal("expected pack writes to compact into a snapshot")
	}
	// Explicit compaction must merge the remaining log tail into the snapshot.
	if err := db.rewritePackIndex(nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db.packLogPath()); !os.IsNotExist(err) {
		t.Fatalf("expected pack log to be removed after compaction (err=%v)", err)
	}
	known, err := db.KnownChunks()
	if err != nil || len(known) != 2000 {
		t.Fatalf("KnownChunks len=%d err=%v", len(known), err)
	}
	if l, _, ok, err := db.ChunkLocationWithSource(fmt.Sprintf("%064x", 1999)); err != nil || !ok || l.Offset != 1999 {
		t.Fatalf("lookup 1999 = %+v ok=%v err=%v", l, ok, err)
	}
	// Corrupt snapshot self-heals to empty.
	if err := os.WriteFile(db.packSnapPath(), []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	known, err = db.KnownChunks()
	if err != nil || len(known) != 0 {
		t.Fatalf("corrupt pack snapshot KnownChunks len=%d err=%v", len(known), err)
	}
	// Corrupt/truncated log tail is ignored.
	if err := db.UpsertChunkLocation("ck", chunk.Location{PackHash: pack, Offset: 123, StoredLen: 1, RawLen: 1}, source); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(db.packLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{50, 0, 0, 0, 1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if l, _, ok, err := db.ChunkLocationWithSource("ck"); err != nil || !ok || l.Offset != 123 {
		t.Fatalf("ck after corrupt log tail = %+v ok=%v err=%v", l, ok, err)
	}
}

func TestStateJSONAndMultiHandleWrites(t *testing.T) {
	root := t.TempDir()
	db1, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	if err := db1.UpsertCheckout(CheckoutRow{CheckoutID: "c1", DirPath: filepath.Join(root, "a"), Branch: "main", Head: "h", ViewJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := db1.UpsertCheckout(CheckoutRow{CheckoutID: "c2", DirPath: filepath.Join(root, "a"), Branch: "main", Head: "h", ViewJSON: "{}"}); err == nil {
		t.Fatal("duplicate dir_path should be rejected")
	}
	if err := db1.PutMeta("a", "1"); err != nil {
		t.Fatal(err)
	}
	if err := db1.RenameMeta("a", "b"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db1.GetMeta("a"); ok {
		t.Fatal("renamed meta key still present")
	}
	if v, ok, err := db1.GetMeta("b"); err != nil || !ok || v != "1" {
		t.Fatalf("meta b = %q/%v/%v", v, ok, err)
	}
	if err := db1.DeleteMeta("b"); err != nil {
		t.Fatal(err)
	}
	if err := db1.DeletePackSource("nothing"); err != nil {
		t.Fatal(err)
	}
	// Two independent DB handles on one repo exercise the cross-process flock
	// path within one process.
	db2, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 2; g++ {
		db := db1
		if g == 1 {
			db = db2
		}
		wg.Add(1)
		go func(db *DB, g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				if err := db.PutStat(StatRow{CheckoutID: "c1", Path: fmt.Sprintf("g%d/f%03d", g, i), MtimeNS: int64(i), Size: 1, Inode: 1, Mode: 0o644, FileHash: "h"}); err != nil {
					errs <- err
					return
				}
			}
		}(db, g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent DB handle write: %v", err)
	}
	got, err := db1.LoadStats("c1")
	if err != nil || len(got) != 50 {
		t.Fatalf("rows after multi-handle writes = %d err=%v", len(got), err)
	}
}

func TestStatCacheRandomizedOpsAgainstModel(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rng := rand.New(rand.NewSource(7))
	model := map[string]StatRow{}
	seq := 0
	mk := func(path string) StatRow {
		seq++
		return StatRow{
			CheckoutID: "c1",
			Path:       path,
			MtimeNS:    int64(seq),
			CtimeNS:    int64(seq * 7),
			Size:       int64(seq * 3),
			Inode:      int64(seq + 100),
			Mode:       0o644,
			FileHash:   fmt.Sprintf("hash-%04d", seq),
			Chunks:     []string{fmt.Sprintf("chunk-a-%04d", seq), fmt.Sprintf("chunk-b-%04d", seq)},
		}
	}
	check := func(step int) {
		t.Helper()
		got, err := db.LoadStats("c1")
		if err != nil {
			t.Fatalf("step %d LoadStats: %v", step, err)
		}
		if len(got) != len(model) {
			t.Fatalf("step %d rows=%d want %d", step, len(got), len(model))
		}
		for k, want := range model {
			r, ok := got[k]
			if !ok {
				t.Fatalf("step %d missing %s", step, k)
			}
			if r.FileHash != want.FileHash || r.MtimeNS != want.MtimeNS || r.CtimeNS != want.CtimeNS || r.Size != want.Size || r.Inode != want.Inode || r.Mode != want.Mode || fmt.Sprint(r.Chunks) != fmt.Sprint(want.Chunks) {
				t.Fatalf("step %d row %s = %+v, want %+v", step, k, r, want)
			}
		}
		// Stream must be sorted and match the model.
		s, err := db.OpenStatStream("c1")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		last := ""
		n := 0
		for s.Next() {
			row := s.Row()
			if n > 0 && row.Path <= last {
				t.Fatalf("step %d stream out of order: %s after %s", step, row.Path, last)
			}
			last = row.Path
			n++
			want := model[row.Path]
			if row.FileHash != want.FileHash || row.CtimeNS != want.CtimeNS {
				t.Fatalf("step %d stream %s hash=%s ctime=%d want hash=%s ctime=%d", step, row.Path, row.FileHash, row.CtimeNS, want.FileHash, want.CtimeNS)
			}
		}
		if n != len(model) {
			t.Fatalf("step %d stream count=%d want %d", step, n, len(model))
		}
	}
	for step := 0; step < 250; step++ {
		switch rng.Intn(5) {
		case 0:
			row := mk(fmt.Sprintf("p/%03d", rng.Intn(40)))
			if err := db.PutStat(row); err != nil {
				t.Fatal(err)
			}
			model[row.Path] = row
		case 1:
			n := 1 + rng.Intn(4)
			rows := make([]StatRow, n)
			for i := range rows {
				row := mk(fmt.Sprintf("p/%03d", rng.Intn(40)))
				rows[i] = row
				model[row.Path] = row
			}
			if err := db.FlushStats(rows); err != nil {
				t.Fatal(err)
			}
		case 2:
			n := 1 + rng.Intn(3)
			paths := make([]string, n)
			for i := range paths {
				paths[i] = fmt.Sprintf("p/%03d", rng.Intn(40))
				delete(model, paths[i])
			}
			if err := db.DeleteStats("c1", paths); err != nil {
				t.Fatal(err)
			}
		case 3:
			p := fmt.Sprintf("p/%03d", rng.Intn(40))
			if err := db.DeleteStat("c1", p); err != nil {
				t.Fatal(err)
			}
			delete(model, p)
		case 4:
			if step%17 == 0 {
				if err := db.rewriteStatSnapshot("c1", nil, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				row := mk(fmt.Sprintf("p/%03d", rng.Intn(40)))
				if err := db.PutStat(row); err != nil {
					t.Fatal(err)
				}
				model[row.Path] = row
			}
		}
		check(step)
	}
}

func TestPackIndexRandomizedOpsAgainstModel(t *testing.T) {
	root := t.TempDir()
	db, err := OpenState(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rng := rand.New(rand.NewSource(11))
	type val struct {
		loc chunk.Location
		src string
	}
	model := map[string]val{}
	seq := 0
	mk := func() (string, chunk.Location, string) {
		seq++
		key := fmt.Sprintf("%064x", rng.Intn(60))
		loc := chunk.Location{
			PackHash:    fmt.Sprintf("%064x", seq%7),
			Offset:      int64(seq),
			StoredLen:   int64(seq + 1),
			RawLen:      int64(seq + 2),
			Compression: seq % 3,
		}
		src := fmt.Sprintf("src%d", seq%4)
		return key, loc, src
	}
	check := func(step int) {
		t.Helper()
		known, err := db.KnownChunks()
		if err != nil {
			t.Fatalf("step %d KnownChunks: %v", step, err)
		}
		if len(known) != len(model) {
			t.Fatalf("step %d known=%d want %d", step, len(known), len(model))
		}
		for k, want := range model {
			got, src, ok, err := db.ChunkLocationWithSource(k)
			if err != nil || !ok {
				t.Fatalf("step %d lookup %s ok=%v err=%v", step, k, ok, err)
			}
			if got != want.loc || src != want.src {
				t.Fatalf("step %d lookup %s = %+v/%s want %+v/%s", step, k, got, src, want.loc, want.src)
			}
		}
		if len(model) > 0 {
			keys := make([]string, 0, len(model))
			for k := range model {
				keys = append(keys, k)
			}
			batch, err := db.ChunkLocationsWithSource(keys)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range keys {
				lc, ok := batch[k]
				if !ok || lc.Location != model[k].loc || lc.Source != model[k].src {
					t.Fatalf("step %d batch %s = %+v ok=%v", step, k, lc, ok)
				}
			}
		}
	}
	for step := 0; step < 250; step++ {
		switch rng.Intn(6) {
		case 0, 1:
			key, loc, src := mk()
			if _, exists := model[key]; exists {
				continue
			}
			if err := db.PutChunkLocation(key, loc, src); err != nil {
				t.Fatal(err)
			}
			model[key] = val{loc: loc, src: src}
		case 2:
			n := 1 + rng.Intn(4)
			rows := make([]ChunkLocationRow, n)
			for i := range rows {
				key, loc, src := mk()
				rows[i] = ChunkLocationRow{Hash: key, Location: loc, Source: src}
				if _, exists := model[key]; !exists {
					model[key] = val{loc: loc, src: src}
				}
			}
			if err := db.PutChunkLocations(rows); err != nil {
				t.Fatal(err)
			}
		case 3:
			key := fmt.Sprintf("%064x", rng.Intn(60))
			_, loc, src := mk()
			if err := db.UpsertChunkLocation(key, loc, src); err != nil {
				t.Fatal(err)
			}
			model[key] = val{loc: loc, src: src}
		case 4:
			key := fmt.Sprintf("%064x", rng.Intn(60))
			if err := db.DeleteChunkLocation(key); err != nil {
				t.Fatal(err)
			}
			delete(model, key)
		case 5:
			if step%13 == 0 {
				if err := db.rewritePackIndex(nil, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				key := fmt.Sprintf("%064x", rng.Intn(60))
				if err := db.DeleteChunkLocation(key); err != nil {
					t.Fatal(err)
				}
				delete(model, key)
			}
		}
		check(step)
	}
}

func TestStringArenaSpansBlocks(t *testing.T) {
	a := &stringArena{blockSize: 4}
	first := a.alloc(3)
	if cap(first) != 3 || len(first) != 3 {
		t.Fatalf("first slice cap=%d len=%d", cap(first), len(first))
	}
	for i := range first {
		first[i] = fmt.Sprintf("first-%d", i)
	}
	// Only one slot remains in the block, so a 4-item allocation must move to a
	// new block and leave the first slice intact.
	second := a.alloc(4)
	for i := range second {
		second[i] = fmt.Sprintf("second-%d", i)
	}
	if cap(second) != 4 {
		t.Fatalf("second cap=%d", cap(second))
	}
	oversized := a.alloc(9)
	for i := range oversized {
		oversized[i] = fmt.Sprintf("oversized-%d", i)
	}
	if cap(oversized) != 9 {
		t.Fatalf("oversized cap=%d", cap(oversized))
	}
	for i, want := range []string{"first-0", "first-1", "first-2"} {
		if first[i] != want {
			t.Fatalf("first[%d] = %q, want %q", i, first[i], want)
		}
	}
	for i := 0; i < 4; i++ {
		if second[i] != fmt.Sprintf("second-%d", i) {
			t.Fatalf("second[%d] = %q", i, second[i])
		}
	}
	for i := 0; i < 9; i++ {
		if oversized[i] != fmt.Sprintf("oversized-%d", i) {
			t.Fatalf("oversized[%d] = %q", i, oversized[i])
		}
	}
	if got := a.alloc(0); got != nil {
		t.Fatalf("zero alloc = %v", got)
	}
}
