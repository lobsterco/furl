//go:build !darwin && !linux

package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"strings"
)

// readTerminalPassword reads a line from stdin. Platforms without a tty
// termios helper fall back to line input.
func readTerminalPassword(f *os.File) (string, error) {
	return readTerminalPasswordContext(context.Background(), f)
}

func readTerminalPasswordContext(ctx context.Context, f *os.File) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		line, rerr := bufio.NewReader(f).ReadString('\n')
		ch <- res{line: line, err: rerr}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-ch:
		if r.err != nil && r.err != io.EOF {
			return "", r.err
		}
		return strings.TrimRight(r.line, "\r\n"), nil
	}
}
