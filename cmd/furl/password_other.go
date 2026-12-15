//go:build !darwin && !linux

package main

import (
	"bufio"
	"io"
	"os"
	"strings"
)

// readTerminalPassword reads a line from stdin. Platforms without a tty
// termios helper fall back to line input.
func readTerminalPassword(f *os.File) (string, error) {
	line, rerr := bufio.NewReader(f).ReadString('\n')
	if rerr != nil && rerr != io.EOF {
		return "", rerr
	}
	return strings.TrimRight(line, "\r\n"), nil
}
