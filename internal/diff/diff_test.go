package diff

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTextAdapter(t *testing.T) {
	dir := t.TempDir()
	old := write(t, dir, "old", "alpha\nbeta\ngamma\n")
	nw := write(t, dir, "new", "alpha\nBETA\ngamma\ndelta\n")

	fd, err := TextAdapter(context.Background(), old, nw, "f.txt", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Status != StatusModified {
		t.Fatalf("status = %q", fd.Status)
	}
	if len(fd.Sections) != 1 || fd.Sections[0].Kind != KindText {
		t.Fatalf("unexpected sections: %+v", fd.Sections)
	}
	var joined []string
	for _, h := range fd.Sections[0].Hunks {
		joined = append(joined, h.Lines...)
	}
	text := strings.Join(joined, "\n")
	if !strings.Contains(text, "-beta") || !strings.Contains(text, "+BETA") || !strings.Contains(text, "+delta") {
		t.Fatalf("hunks missing expected lines:\n%s", text)
	}
}

func TestTextAddedAndDeleted(t *testing.T) {
	dir := t.TempDir()
	nw := write(t, dir, "new", "one\ntwo\n")

	added, err := TextAdapter(context.Background(), "", nw, "f.txt", dir)
	if err != nil {
		t.Fatal(err)
	}
	if added.Status != StatusAdded {
		t.Fatalf("added status = %q", added.Status)
	}
	deleted, err := TextAdapter(context.Background(), nw, "", "f.txt", dir)
	if err != nil {
		t.Fatal(err)
	}
	if deleted.Status != StatusDeleted {
		t.Fatalf("deleted status = %q", deleted.Status)
	}
}

func TestTextAdapterWithContextFullFile(t *testing.T) {
	dir := t.TempDir()
	var oldLines, newLines []string
	for i := 1; i <= 20; i++ {
		line := fmt.Sprintf("line %02d", i)
		oldLines = append(oldLines, line)
		if i == 10 {
			newLines = append(newLines, "line 10 MODIFIED")
		} else {
			newLines = append(newLines, line)
		}
	}
	old := write(t, dir, "old.txt", strings.Join(oldLines, "\n")+"\n")
	nw := write(t, dir, "new.txt", strings.Join(newLines, "\n")+"\n")

	compact, err := TextAdapter(context.Background(), old, nw, "a.txt", dir)
	if err != nil {
		t.Fatal(err)
	}
	full, err := TextAdapterWithContext(context.Background(), old, nw, "a.txt", dir, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(compact.Sections) != 1 || len(full.Sections) != 1 {
		t.Fatalf("expected 1 text section each")
	}
	if len(compact.Sections[0].Hunks[0].Lines) >= 15 {
		t.Fatalf("compact diff should only show 3 context lines around line 10, got %d lines", len(compact.Sections[0].Hunks[0].Lines))
	}
	// Full file diff should have 19 context + 1 deleted + 1 added = 21 lines starting at 1,1.
	fh := full.Sections[0].Hunks[0]
	if fh.OldStart != 1 || fh.NewStart != 1 || len(fh.Lines) != 21 {
		t.Fatalf("full file hunk = start(%d,%d) lines=%d, want (1,1) 21", fh.OldStart, fh.NewStart, len(fh.Lines))
	}
}

func TestIPYNBNoiseSuppression(t *testing.T) {
	dir := t.TempDir()
	nb := func(exec int, src string) string {
		payload := map[string]any{
			"cells": []map[string]any{{
				"cell_type":       "code",
				"execution_count": exec,
				"metadata":        map[string]any{},
				"source":          []string{src},
				"outputs":         []any{},
			}},
			"metadata": map[string]any{},
		}
		raw, _ := json.Marshal(payload)
		return string(raw)
	}

	old := write(t, dir, "a.ipynb", nb(1, "print(1)\n"))
	same := write(t, dir, "b.ipynb", nb(99, "print(1)\n"))
	changed := write(t, dir, "c.ipynb", nb(3, "print(2)\n"))

	fd, err := IPYNBAdapter(context.Background(), old, same, "a.ipynb", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(fd.Sections) != 0 {
		t.Fatalf("execution-count-only change must not produce sections: %+v", fd.Sections)
	}

	fd, err = IPYNBAdapter(context.Background(), old, changed, "a.ipynb", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(fd.Sections) == 0 {
		t.Fatal("a code change must produce a section")
	}
}

func TestCSVAdapter(t *testing.T) {
	dir := t.TempDir()
	old := write(t, dir, "a.csv", "id,name,score\n1,ann,10\n2,bob,20\n")
	nw := write(t, dir, "b.csv", "id,name,score,split\n1,ann,11,train\n2,bob,20,train\n3,cal,30,train\n")

	fd, err := CSVAdapter(context.Background(), old, nw, "data.csv", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Stats["rows_before"].(int) != 2 || fd.Stats["rows_after"].(int) != 3 {
		t.Fatalf("stats = %+v", fd.Stats)
	}
	var sawSchema bool
	var tbl *Section
	for i := range fd.Sections {
		switch fd.Sections[i].Kind {
		case KindKV:
			sawSchema = true
		case KindTable:
			tbl = &fd.Sections[i]
		}
	}
	if !sawSchema || tbl == nil {
		t.Fatalf("expected schema and table sections: %+v", fd.Sections)
	}
	wantCols := []string{"op", "id", "name", "score", "+ split"}
	if len(tbl.Columns) != len(wantCols) {
		t.Fatalf("columns = %v, want %v", tbl.Columns, wantCols)
	}
	for i := range wantCols {
		if tbl.Columns[i] != wantCols[i] {
			t.Fatalf("column[%d] = %q, want %q (all=%v)", i, tbl.Columns[i], wantCols[i], tbl.Columns)
		}
	}
	// Row 1 modified score (10 → 11) and gained split=train; row 2 gained split=train; row 3 added.
	if len(tbl.Rows) != 3 {
		t.Fatalf("rows = %v, want 3 changed rows", tbl.Rows)
	}
	if tbl.Rows[0][0] != "~" || tbl.Rows[0][3] != "10 → 11" || tbl.Rows[0][4] != "train" {
		t.Fatalf("row 0 = %v, want [~ 1 ann 10 → 11 train]", tbl.Rows[0])
	}
	if tbl.Rows[1][0] != "~" || tbl.Rows[1][3] != "20" || tbl.Rows[1][4] != "train" {
		t.Fatalf("row 1 = %v, want [~ 2 bob 20 train]", tbl.Rows[1])
	}
	if tbl.Rows[2][0] != "+" || tbl.Rows[2][1] != "3" || tbl.Rows[2][4] != "train" {
		t.Fatalf("row 2 = %v, want [+ 3 cal 30 train]", tbl.Rows[2])
	}
}

func TestCSVAdapterDeletedColumnAndDuplicateRows(t *testing.T) {
	dir := t.TempDir()
	// Deleted column + removed row with key matching.
	old := write(t, dir, "old.csv", "id,val,legacy\n1,a,x\n2,b,y\n")
	nw := write(t, dir, "new.csv", "id,val\n1,a\n")
	fd, err := CSVAdapter(context.Background(), old, nw, "t.csv", dir)
	if err != nil {
		t.Fatal(err)
	}
	var tbl *Section
	for i := range fd.Sections {
		if fd.Sections[i].Kind == KindTable {
			tbl = &fd.Sections[i]
		}
	}
	if tbl == nil {
		t.Fatalf("expected table section: %+v", fd.Sections)
	}
	if len(tbl.Columns) != 4 || tbl.Columns[3] != "- legacy" {
		t.Fatalf("columns = %v, want [op id val - legacy]", tbl.Columns)
	}
	if len(tbl.Rows) != 2 || tbl.Rows[0][0] != "~" || tbl.Rows[0][3] != "x" || tbl.Rows[1][0] != "-" || tbl.Rows[1][1] != "2" || tbl.Rows[1][3] != "y" {
		t.Fatalf("rows = %v", tbl.Rows)
	}

	// Duplicate rows (no unique key column) + added column.
	oldDup := write(t, dir, "old_dup.csv", "tag,val\na,1\na,1\n")
	newDup := write(t, dir, "new_dup.csv", "tag,val,extra\na,1,foo\na,1,bar\n")
	fdDup, err := CSVAdapter(context.Background(), oldDup, newDup, "dup.csv", dir)
	if err != nil {
		t.Fatal(err)
	}
	tbl = nil
	for i := range fdDup.Sections {
		if fdDup.Sections[i].Kind == KindTable {
			tbl = &fdDup.Sections[i]
		}
	}
	if tbl == nil || len(tbl.Columns) != 4 || tbl.Columns[3] != "+ extra" || len(tbl.Rows) != 2 {
		t.Fatalf("duplicate CSV diff table = %+v", tbl)
	}
	if tbl.Rows[0][0] != "~" || tbl.Rows[0][3] != "foo" || tbl.Rows[1][0] != "~" || tbl.Rows[1][3] != "bar" {
		t.Fatalf("duplicate CSV rows = %v", tbl.Rows)
	}
}

func TestCSVAdapterAddedAndDeletedPreserveColumns(t *testing.T) {
	dir := t.TempDir()
	nw := write(t, dir, "new.csv", "id,loss\n1,0.50\n2,0.35\n")

	added, err := CSVAdapter(context.Background(), "", nw, "metrics.csv", dir)
	if err != nil {
		t.Fatal(err)
	}
	var tbl *Section
	for i := range added.Sections {
		if added.Sections[i].Kind == KindTable {
			tbl = &added.Sections[i]
		}
	}
	if tbl == nil {
		t.Fatalf("expected table section for added CSV: %+v", added.Sections)
	}
	if len(tbl.Columns) != 3 || tbl.Columns[0] != "op" || tbl.Columns[1] != "id" || tbl.Columns[2] != "loss" {
		t.Fatalf("added CSV columns = %v, want [op id loss]", tbl.Columns)
	}
	if len(tbl.Rows) != 2 || tbl.Rows[0][0] != "+" || tbl.Rows[0][1] != "1" || tbl.Rows[0][2] != "0.50" {
		t.Fatalf("added CSV rows = %v", tbl.Rows)
	}

	deleted, err := CSVAdapter(context.Background(), nw, "", "metrics.csv", dir)
	if err != nil {
		t.Fatal(err)
	}
	tbl = nil
	for i := range deleted.Sections {
		if deleted.Sections[i].Kind == KindTable {
			tbl = &deleted.Sections[i]
		}
	}
	if tbl == nil || len(tbl.Columns) != 3 || tbl.Columns[1] != "id" || tbl.Rows[0][0] != "-" || tbl.Rows[0][2] != "0.50" {
		t.Fatalf("deleted CSV table = %+v", tbl)
	}
}

func TestSQLiteAdapter(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, addColumn bool, rows int) string {
		p := filepath.Join(dir, name)
		db, err := sql.Open("sqlite", "file:"+p)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ddl := `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT)`
		if addColumn {
			ddl = `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, score REAL)`
		}
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < rows; i++ {
			if _, err := db.Exec(`INSERT INTO t (id, name) VALUES (?, ?)`, i, fmt.Sprintf("n%d", i)); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	old := mk("old.db", false, 2)
	nw := mk("new.db", true, 5)

	fd, err := SQLiteAdapter(context.Background(), old, nw, "x.db", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Stats["rows_before"].(int64) != 2 || fd.Stats["rows_after"].(int64) != 5 {
		t.Fatalf("stats = %+v", fd.Stats)
	}
	var sawSchema, sawCounts bool
	for _, s := range fd.Sections {
		if s.Kind == KindKV && s.Title == "Schema changes" {
			sawSchema = true
		}
		if s.Kind == KindTable && s.Title == "Row count changes" {
			sawCounts = true
		}
	}
	if !sawSchema || !sawCounts {
		t.Fatalf("expected schema and row-count sections: %+v", fd.Sections)
	}
}

func TestImageAdapter(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, changed int) string {
		img := image.NewRGBA(image.Rect(0, 0, 64, 64))
		for y := 0; y < 64; y++ {
			for x := 0; x < 64; x++ {
				img.Set(x, y, color.RGBA{R: 10, G: 20, B: 30, A: 255})
			}
		}
		for i := 0; i < changed; i++ {
			img.Set(i, 0, color.RGBA{R: 255, G: 255, B: 255, A: 255})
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
	old := mk("a.png", 0)
	nw := mk("b.png", 10)

	fd, err := ImageAdapter(context.Background(), old, nw, "plot.png", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(fd.Sections) != 1 || fd.Sections[0].Kind != KindImage {
		t.Fatalf("unexpected sections: %+v", fd.Sections)
	}
	if fd.Sections[0].DiffPct == nil {
		t.Fatal("expected a pixel-diff percentage")
	}
	want := 10.0 / 4096.0 * 100
	if diff := *fd.Sections[0].DiffPct - want; diff > 1e-6 || diff < -1e-6 {
		t.Fatalf("diff pct = %v, want %v", *fd.Sections[0].DiffPct, want)
	}
	if fd.Sections[0].DiffFile == "" {
		t.Fatal("expected a generated diff image")
	}
	if _, err := os.Stat(fd.Sections[0].DiffFile); err != nil {
		t.Fatalf("diff image missing: %v", err)
	}
}

func TestPluginDiscoveryAndFallback(t *testing.T) {
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(binDir, "furl-diff-custom")
	if err := os.WriteFile(good, []byte("#!/bin/sh\necho '{\"version\":1,\"adapter\":\"custom\",\"path\":\"x\",\"status\":\"modified\",\"summary\":\"plugin ok\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(binDir, "furl-diff-broken")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho boom >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	target := write(t, dir, "file.custom", "hello")

	cfg := Config{AllowPlugins: true, AllowPathPlugins: true}
	name, fn, plugin, builtin := Resolve(target, cfg)
	if builtin || plugin == "" {
		t.Fatalf("expected external plugin, got name=%q builtin=%v", name, builtin)
	}
	_ = fn

	fd, err := RunPlugin(context.Background(), plugin, "", target, "file.custom", dir, 0)
	if err != nil {
		t.Fatalf("plugin run: %v", err)
	}
	if fd.Summary != "plugin ok" {
		t.Fatalf("summary = %q", fd.Summary)
	}

	brokenTarget := write(t, dir, "file.broken", "data")
	_, _, brokenPlugin, _ := Resolve(brokenTarget, cfg)
	if brokenPlugin == "" {
		t.Fatal("expected broken plugin to be discovered")
	}
	if _, err := RunPlugin(context.Background(), brokenPlugin, "", brokenTarget, "file.broken", dir, 0); err == nil {
		t.Fatal("expected plugin failure")
	}
}

func reconstructOps(ops []lineOp) (oldLines, newLines []string) {
	for _, op := range ops {
		switch op.kind {
		case ' ':
			oldLines = append(oldLines, op.text)
			newLines = append(newLines, op.text)
		case '-':
			oldLines = append(oldLines, op.text)
		case '+':
			newLines = append(newLines, op.text)
		}
	}
	return oldLines, newLines
}

func assertReconstructs(t *testing.T, a, b []string, ops []lineOp) {
	t.Helper()
	gotOld, gotNew := reconstructOps(ops)
	if strings.Join(gotOld, "\x00") != strings.Join(a, "\x00") {
		t.Fatalf("old reconstruction mismatch:\n got=%q\nwant=%q", gotOld, a)
	}
	if strings.Join(gotNew, "\x00") != strings.Join(b, "\x00") {
		t.Fatalf("new reconstruction mismatch:\n got=%q\nwant=%q", gotNew, b)
	}
}

func TestTextAdapterMyersLargeFileScatteredEdits(t *testing.T) {
	dir := t.TempDir()
	const total = 5000
	var oldB, newB strings.Builder
	for i := 0; i < total; i++ {
		line := fmt.Sprintf("line %04d content", i)
		oldB.WriteString(line)
		oldB.WriteByte('\n')
		if i == 1000 || i == 4000 {
			fmt.Fprintf(&newB, "line %04d MODIFIED\n", i)
		} else {
			fmt.Fprintf(&newB, "%s\n", line)
		}
	}
	oldPath := write(t, dir, "old.txt", oldB.String())
	newPath := write(t, dir, "new.txt", newB.String())

	fd, err := TextAdapter(context.Background(), oldPath, newPath, "big.txt", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Summary != "+2 −2 lines" {
		t.Fatalf("summary = %q, want %q", fd.Summary, "+2 −2 lines")
	}
	if fd.Stats["lines_added"] != 2 || fd.Stats["lines_removed"] != 2 {
		t.Fatalf("stats = %+v, want lines_added=2 lines_removed=2", fd.Stats)
	}
	if len(fd.Sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(fd.Sections))
	}
	hunks := fd.Sections[0].Hunks
	if len(hunks) != 2 {
		t.Fatalf("hunks = %d, want 2 (compact hunks around the two edits)", len(hunks))
	}
	for i, h := range hunks {
		var minus, plus int
		for _, l := range h.Lines {
			switch {
			case strings.HasPrefix(l, "-"):
				minus++
			case strings.HasPrefix(l, "+"):
				plus++
			}
		}
		if minus != 1 || plus != 1 {
			t.Fatalf("hunk %d has %d removed and %d added lines, want 1 and 1: %v", i, minus, plus, h.Lines)
		}
	}
	if hunks[0].OldStart != 998 || hunks[0].NewStart != 998 {
		t.Fatalf("hunk 0 starts at (%d,%d), want (998,998)", hunks[0].OldStart, hunks[0].NewStart)
	}
	if hunks[1].OldStart != 3998 || hunks[1].NewStart != 3998 {
		t.Fatalf("hunk 1 starts at (%d,%d), want (3998,3998)", hunks[1].OldStart, hunks[1].NewStart)
	}
}

func TestTextAdapterIdenticalAndEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	oldPath := write(t, dir, "same-old.txt", "a\nb\nc\n")
	newPath := write(t, dir, "same-new.txt", "a\nb\nc\n")
	fd, err := TextAdapter(context.Background(), oldPath, newPath, "same.txt", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Status != StatusModified || fd.Summary != "+0 −0 lines" {
		t.Fatalf("identical file diff = (%q, %q), want modified +0 −0 lines", fd.Status, fd.Summary)
	}
	if len(fd.Sections) != 0 {
		t.Fatalf("identical file should have no sections: %+v", fd.Sections)
	}

	emptyOld := write(t, dir, "empty-old.txt", "")
	emptyNew := write(t, dir, "empty-new.txt", "")
	fd, err = TextAdapter(context.Background(), emptyOld, emptyNew, "empty.txt", dir)
	if err != nil {
		t.Fatal(err)
	}
	if fd.Summary != "+0 −0 lines" || len(fd.Sections) != 0 {
		t.Fatalf("empty file diff = (%q, %+v), want no changes", fd.Summary, fd.Sections)
	}
}

func TestDiffLinesReconstructionInvariant(t *testing.T) {
	cases := []struct {
		name string
		a, b []string
	}{
		{"both-empty", nil, nil},
		{"identical", []string{"a", "b", "c"}, []string{"a", "b", "c"}},
		{"added", nil, []string{"x", "y"}},
		{"deleted", []string{"x", "y"}, nil},
		{"single-line", []string{"a"}, []string{"b"}},
		{"single-line-equal", []string{"a"}, []string{"a"}},
		{"repeated-blocks", []string{"A", "B", "C", "A", "B", "C", "D"}, []string{"C", "B", "A", "C", "B", "A", "X"}},
		{"reordered", []string{"one", "two", "three", "four"}, []string{"four", "one", "three", "two"}},
		{"insert-front", []string{"b", "c"}, []string{"a", "b", "c"}},
		{"append-end", []string{"a", "b"}, []string{"a", "b", "c"}},
		{"prefix-suffix-preserved", []string{"p1", "p2", "mid-old", "s1", "s2"}, []string{"p1", "p2", "mid-new", "s1", "s2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := diffLines(tc.a, tc.b)
			assertReconstructs(t, tc.a, tc.b, ops)
		})
	}

	rng := rand.New(rand.NewSource(42))
	alphabet := []string{"a", "b", "c", "d", ""}
	for iter := 0; iter < 500; iter++ {
		a := make([]string, rng.Intn(12))
		b := make([]string, rng.Intn(12))
		for i := range a {
			a[i] = alphabet[rng.Intn(len(alphabet))]
		}
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		ops := diffLines(a, b)
		assertReconstructs(t, a, b, ops)
	}
}

func TestMyersDiffRespectsMaxD(t *testing.T) {
	a := []string{"x1", "x2", "x3"}
	b := []string{"y1", "y2", "y3"}
	if _, ok := myersDiff(a, b, 5); ok {
		t.Fatal("myersDiff succeeded beyond maxD (shortest script is 6 edits)")
	}
	ops, ok := myersDiff(a, b, 6)
	if !ok {
		t.Fatal("myersDiff failed at exact edit distance 6")
	}
	assertReconstructs(t, a, b, ops)
}

func TestDiffLinesFallbackPreservesPrefixAndSuffix(t *testing.T) {
	const mid = 2500
	prefix := []string{"head 0", "head 1", "head 2"}
	suffix := []string{"tail 0", "tail 1", "tail 2"}
	a := append([]string{}, prefix...)
	b := append([]string{}, prefix...)
	for i := 0; i < mid; i++ {
		a = append(a, fmt.Sprintf("old %05d", i))
		b = append(b, fmt.Sprintf("new %05d", i))
	}
	a = append(a, suffix...)
	b = append(b, suffix...)

	ops := diffLines(a, b)
	assertReconstructs(t, a, b, ops)

	var shared, added, removed int
	for _, op := range ops {
		switch op.kind {
		case ' ':
			shared++
		case '+':
			added++
		case '-':
			removed++
		}
	}
	if shared != len(prefix)+len(suffix) {
		t.Fatalf("shared lines = %d, want %d (prefix+suffix preserved)", shared, len(prefix)+len(suffix))
	}
	if added != mid || removed != mid {
		t.Fatalf("fallback ops = +%d −%d, want +%d −%d", added, removed, mid, mid)
	}
	for i, line := range prefix {
		if ops[i].kind != ' ' || ops[i].text != line {
			t.Fatalf("prefix op[%d] = %+v, want shared %q", i, ops[i], line)
		}
	}
	tailStart := len(ops) - len(suffix)
	for i, line := range suffix {
		if ops[tailStart+i].kind != ' ' || ops[tailStart+i].text != line {
			t.Fatalf("suffix op[%d] = %+v, want shared %q", i, ops[tailStart+i], line)
		}
	}
}

func TestRenderJSONRoundTrip(t *testing.T) {
	report := Report{Version: 1, From: "HEAD", To: "working-tree", Files: []FileDiff{
		*NewFileDiff("text", "a.txt", StatusModified, "+1 −1 lines"),
	}}
	var buf strings.Builder
	if err := RenderJSON(&buf, report); err != nil {
		t.Fatal(err)
	}
	var decoded Report
	if err := json.Unmarshal([]byte(buf.String()), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Version != 1 || len(decoded.Files) != 1 || decoded.Files[0].Path != "a.txt" {
		t.Fatalf("round trip lost data: %+v", decoded)
	}
}
