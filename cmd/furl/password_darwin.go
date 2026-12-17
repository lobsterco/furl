//go:build darwin

package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// readTerminalPassword reads a line from a terminal with local echo disabled.
func readTerminalPassword(f *os.File) (string, error) {
	return readTerminalPasswordContext(context.Background(), f)
}

// readTerminalPasswordContext reads a line from a terminal with local echo
// disabled and restores terminal echo immediately if ctx is cancelled.
func readTerminalPasswordContext(ctx context.Context, f *os.File) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd := int(f.Fd())
	old, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		return "", err
	}
	next := *old
	next.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(fd, unix.TIOCSETA, &next); err != nil {
		return "", err
	}
	var restoreOnce sync.Once
	restore := func() {
		restoreOnce.Do(func() {
			_ = unix.IoctlSetTermios(fd, unix.TIOCSETA, old)
		})
	}
	defer restore()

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
		restore()
		return "", ctx.Err()
	case r := <-ch:
		restore()
		if r.err != nil && r.err != io.EOF {
			return "", r.err
		}
		return strings.TrimRight(r.line, "\r\n"), nil
	}
}
