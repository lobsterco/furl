package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/lobsterco/furl/pkg/repo"
)

func cmdReindex(args []string) error {
	fs := newFlagSet("reindex")
	remote := fs.Bool("remote", false, "rebuild the history index in the remote bucket")
	dryRun := fs.Bool("dry-run", false, "read pack footers and validate the rebuilt index without writing")
	keepOld := fs.Bool("keep-old", false, "keep superseded index objects after publishing the rebuilt index")
	asJSON := fs.Bool("json", false, "emit JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("reindex accepts at most one remote name (got %q)", pos[1])
	}
	remoteName := ""
	if len(pos) == 1 {
		remoteName = pos[0]
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	rep, err := r.Reindex(commandContext(), repo.ReindexOptions{
		Remote:     *remote || remoteName != "",
		RemoteName: remoteName,
		DryRun:     *dryRun,
		KeepOld:    *keepOld,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	action := "reindex"
	if rep.DryRun {
		action = "reindex (dry run)"
	}
	fmt.Printf("%s: %d pack(s), %d member(s), index %s; deleted %d old index(es)\n",
		action, rep.Packs, rep.Entries, humanBytes(rep.IndexBytes), rep.DeletedIndexes)
	return nil
}
