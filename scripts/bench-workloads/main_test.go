package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseScenarios(t *testing.T) {
	got, err := parseScenarios("all")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 6 {
		t.Fatalf("all scenarios = %v", got)
	}
	if _, err := parseScenarios("bogus"); err == nil {
		t.Fatal("expected unknown scenario error")
	}
	got, err = parseScenarios("views,big-single,views")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "views" || got[1] != "big-single" {
		t.Fatalf("deduped scenarios = %v", got)
	}
}

func TestFillNoiseDeterministicAndIncompressibleish(t *testing.T) {
	b1 := make([]byte, 4096)
	b2 := make([]byte, 4096)
	b3 := make([]byte, 4096)
	s1, s2, s3 := uint64(1), uint64(1), uint64(2)
	fillNoise(b1, &s1)
	fillNoise(b2, &s2)
	fillNoise(b3, &s3)
	if string(b1) != string(b2) {
		t.Fatal("fillNoise is not deterministic for the same seed")
	}
	if string(b1) == string(b3) {
		t.Fatal("fillNoise produced identical output for different seeds")
	}
	zeros := make([]byte, 4096)
	fillNoise(zeros, &s3)
	distinct := map[byte]int{}
	for _, b := range zeros {
		distinct[b] = 1
	}
	if len(distinct) < 128 {
		t.Fatalf("fillNoise output has only %d distinct byte values", len(distinct))
	}
}

func TestStatsDirSkipsMetadata(t *testing.T) {
	root := t.TempDir()
	write := func(rel, data string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("src/a.txt", "abc")
	write("src/b.txt", "de")
	write(".furl/views/default.view", "src/**\n")
	write(".git/HEAD", "ref: refs/heads/main\n")
	files, bytes := statsDir(root, true)
	if files != 2 || bytes != 5 {
		t.Fatalf("statsDir skip metadata = (%d,%d), want (2,5)", files, bytes)
	}
	files, bytes = statsDir(root, false)
	if files != 4 || bytes != 5+int64(len("src/**\n"))+int64(len("ref: refs/heads/main\n")) {
		t.Fatalf("statsDir all = (%d,%d), want 4 files", files, bytes)
	}
}
