package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := mcp.NewServer(target, version)
	return srv.Serve(ctx, os.Stdin, os.Stdout)
}
