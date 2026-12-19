package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/lobsterco/furl/pkg/repo"
)

func cmdBackfill(args []string) error {
	fs := newFlagSet("backfill")
	remote := fs.Bool("remote", false, "upgrade accelerator sidecars in the remote bucket instead of local storage")
	allSnapshots := fs.Bool("all-snapshots", false, "upgrade every snapshot object instead of just branch/tag tips")
	only := fs.String("only", "", "comma-separated accelerators to upgrade: dirs,locs,ancestors,logs")
	dryRun := fs.Bool("dry-run", false, "report what would be written without writing objects")
	jobs := fs.Int("jobs", 8, "concurrent sidecar read/write workers")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("backfill accepts at most one remote name (got %q)", pos[1])
	}
	if *jobs < 1 {
		return fmt.Errorf("backfill: --jobs must be >= 1")
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}
	opts := repo.BackfillOptions{
		Remote:       *remote || remoteName != "",
		RemoteName:   remoteName,
		AllSnapshots: *allSnapshots,
		DryRun:       *dryRun,
		Concurrency:  *jobs,
	}
	if *only != "" {
		opts.Objects = []string{*only}
	}
	if err := repo.ValidateBackfillObjects(opts.Objects); err != nil {
		return err
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()

	rep, err := r.Backfill(context.Background(), opts)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		verb := "wrote"
		if rep.DryRun {
			verb = "would write"
		}
		fmt.Printf("backfill %s: %d snapshot(s), %d manifest(s)\n", rep.Target, rep.Snapshots, rep.Manifests)
		fmt.Printf("  dirs:         %s %d, present %d\n", verb, rep.DirsWritten, rep.DirsPresent)
		fmt.Printf("  locs/v2 leaf: %s %d, present %d\n", verb, rep.LocsWritten, rep.LocsPresent)
		fmt.Printf("  ancestors:    %s %d, present %d\n", verb, rep.AncestorsWritten, rep.AncestorsPresent)
		fmt.Printf("  logs:         %s %d, present %d\n", verb, rep.LogsWritten, rep.LogsPresent)
		for _, e := range rep.Errors {
			fmt.Fprintf(os.Stderr, "  error: %s\n", e)
		}
	}
	if len(rep.Errors) > 0 {
		return fmt.Errorf("backfill finished with %d error(s)", len(rep.Errors))
	}
	return nil
}
