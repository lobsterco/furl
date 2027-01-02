package main

import (
	"context"
	"encoding/json"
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

	// Remove accelerator sidecars from the local store to simulate missing
	// derived metadata (packed history objects are tombstoned logically).
	opened, err := repo.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"dirs/", "locs/"} {
		infos, lerr := opened.Local.List(context.Background(), sub)
		if lerr != nil {
			t.Fatal(lerr)
		}
		for _, info := range infos {
			if derr := opened.Local.Delete(context.Background(), info.Key); derr != nil {
				t.Fatal(derr)
			}
		}
	}
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}

	dryOut := mustFurl(t, bin, dir, nil, "backfill", "--dry-run", "--json")
	var dry repo.BackfillReport
	if err := json.Unmarshal([]byte(dryOut), &dry); err != nil {
		t.Fatalf("parse dry-run json: %v\n%s", err, dryOut)
	}
	if !dry.DryRun || dry.DirsWritten == 0 || dry.LocsWritten == 0 || dry.Commits == 0 {
		t.Fatalf("dry-run report = %+v", dry)
	}
	if !strings.Contains(dryOut, `"commits"`) || strings.Contains(dryOut, `"snapshots"`) {
		t.Fatalf("dry-run JSON still uses snapshots key: %s", dryOut)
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

	allOut := mustFurl(t, bin, dir, nil, "backfill", "--all-commits", "--dry-run", "--json")
	var all repo.BackfillReport
	if err := json.Unmarshal([]byte(allOut), &all); err != nil {
		t.Fatalf("parse --all-commits json: %v\n%s", err, allOut)
	}
	if !all.DryRun || all.Commits == 0 {
		t.Fatalf("--all-commits report = %+v", all)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "backfill", "--all-snapshots", "--dry-run"); err == nil || !strings.Contains(stderr, "all-snapshots") {
		t.Fatalf("removed --all-snapshots flag accepted: err=%v stderr=%q", err, stderr)
	}
	help := mustFurl(t, bin, dir, nil, "backfill", "--help")
	if !strings.Contains(help, "furl backfill") || !strings.Contains(help, "--all-commits") {
		t.Fatalf("backfill --help incomplete:\n%s", help)
	}
}
