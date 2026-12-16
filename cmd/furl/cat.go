package main

import (
	"context"
	"fmt"
	"os"
)

func cmdCat(args []string) error {
	fs := newFlagSet("cat")
	ref := fs.String("ref", "", "ref to read from (default HEAD)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("cat requires exactly one <path>")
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
	return r.Cat(context.Background(), *ref, rel, os.Stdout)
}
