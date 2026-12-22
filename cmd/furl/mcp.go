package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/lobsterco/furl/internal/mcp"
)

func cmdMCP(args []string) error {
	fs := newFlagSet("mcp")
	dir := fs.String("dir", "", "repository / working directory exposed to MCP tools (default: current directory)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("mcp takes no positional arguments (got %q)", pos[0])
	}
	target := *dir
	if target == "" {
		target, err = os.Getwd()
		if err != nil {
			return err
		}
	} else {
		target, err = filepath.Abs(target)
		if err != nil {
			return err
		}
	}
	ctx := commandContext()
	srv := mcp.NewServer(target, version)
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		return err
	}
	return ctx.Err()
}
