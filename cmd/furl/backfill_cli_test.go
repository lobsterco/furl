package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/repo"
)

func TestBackfillCLIJSONDryRunIdempotentAndHelp(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "README.md", "# CLI backfill\n")
	writeDemoFile(t, dir, "src/a.txt", "hello\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	// Remove v2 sidecars from the local store to simulate a pre-upgrade repo.
	localStore := filepath.Join(dir, ".furl", "local-store")
	for _, sub := range []string{"dirs", "locs"} {
		root := filepath.Join(localStore, sub)
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), "v2-") {
				_ = os.Remove(path)
			}
			return nil
		})
	}

	dryOut := mustFurl(t, bin, dir, nil, "backfill", "--dry-run", "--json")
	var dry repo.BackfillReport
	if err := json.Unmarshal([]byte(dryOut), &dry); err != nil {
		t.Fatalf("parse dry-run json: %v\n%s", err, dryOut)
	}
	if !dry.DryRun || dry.DirsWritten == 0 || dry.LocsWritten == 0 {
		t.Fatalf("dry-run report = %+v", dry)
	}

	runOut := mustFurl(t, bin, dir, nil, "backfill", "--json")
	var rep repo.BackfillReport
	if err := json.Unmarshal([]byte(runOut), &rep); err != nil {
		t.Fatalf("parse backfill json: %v\n%s", err, runOut)
	}
	if rep.DirsWritten == 0 || rep.LocsWritten == 0 || len(rep.Errors) != 0 {
		t.Fatalf("backfill report = %+v", rep)
	}

	againOut := mustFurl(t, bin, dir, nil, "backfill", "--json")
	var again repo.BackfillReport
	if err := json.Unmarshal([]byte(againOut), &again); err != nil {
		t.Fatal(err)
	}
	if again.DirsWritten != 0 || again.LocsWritten != 0 || again.DirsPresent == 0 || again.LocsPresent == 0 {
		t.Fatalf("second backfill report = %+v", again)
	}

	if _, stderr, err := runFurl(t, bin, dir, nil, "backfill", "--only", "bogus"); err == nil || !strings.Contains(stderr, "unknown backfill target") {
		t.Fatalf("bogus --only: err=%v stderr=%q", err, stderr)
	}
	help := mustFurl(t, bin, dir, nil, "backfill", "--help")
	if !strings.Contains(help, "furl backfill") || !strings.Contains(help, "--all-snapshots") {
		t.Fatalf("backfill --help incomplete:\n%s", help)
	}
}
