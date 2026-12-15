//go:build linux

package main

import (
	"bufio"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// readTerminalPassword reads a line from a terminal with local echo disabled.
func readTerminalPassword(f *os.File) (string, error) {
	fd := int(f.Fd())
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return "", err
	}
	next := *old
	next.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &next); err != nil {
		return "", err
	}
	defer func() { _ = unix.IoctlSetTermios(fd, unix.TCSETS, old) }()

	line, rerr := bufio.NewReader(f).ReadString('\n')
	if rerr != nil && rerr != io.EOF {
		return "", rerr
	}
	return strings.TrimRight(line, "\r\n"), nil
}
