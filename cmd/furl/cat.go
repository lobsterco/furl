package main

import (
	"context"
	"fmt"
	"os"
)

func cmdCat(args []string) error {
	fs := newFlagSet("cat")
	ref := fs.String("ref", "", "ref to read from (default HEAD)")
	from := fs.String("from", "", "alias for --ref")
	out := fs.String("out", "", "write atomically to this file instead of stdout")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("cat requires exactly one <path>")
	}
	if *ref != "" && *from != "" && *ref != *from {
		return fmt.Errorf("cat: pass only one of --ref and --from")
	}
	effectiveRef := *ref
	if effectiveRef == "" {
		effectiveRef = *from
	}
	r, err := open()
	if err != nil {
		return err
	}
	defer r.Close()
	rel, err := resolveRepoPath(r, pos[0])
	if err != nil {
		return err
	}
	if rel == "" {
		return fmt.Errorf("cat requires a file path")
	}
	if *out != "" && *out != "-" {
		return r.CatToFile(context.Background(), effectiveRef, rel, *out)
	}
	return r.Cat(context.Background(), effectiveRef, rel, os.Stdout)
}
