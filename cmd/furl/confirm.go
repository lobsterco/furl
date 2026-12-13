package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// confirmAction prompts for interactive confirmation before executing a
// destructive write unless autoYes (-y/--yes) is true. In non-interactive
// shells (stdin is not a TTY) without -y/--yes, it refuses safely so CI and
// scripts must opt in explicitly.
func confirmAction(autoYes bool, prompt string) error {
	if autoYes {
		return nil
	}
	if !isTerminal(os.Stdin) {
		return fmt.Errorf("non-interactive terminal: pass -y/--yes to confirm (%s)", prompt)
	}
	fmt.Fprintf(os.Stderr, "%s [y/N]: ", prompt)
	sc := bufio.NewScanner(os.Stdin)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return err
		}
		return fmt.Errorf("aborted")
	}
	ans := strings.ToLower(strings.TrimSpace(sc.Text()))
	if ans != "y" && ans != "yes" {
		return fmt.Errorf("aborted")
	}
	return nil
}
