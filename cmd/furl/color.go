package main

import (
	"os"
)

type cliPalette struct {
	on bool
}

func stdoutPalette() cliPalette {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return cliPalette{on: false}
	}
	fi, err := os.Stdout.Stat()
	if err != nil {
		return cliPalette{on: false}
	}
	return cliPalette{on: fi.Mode()&os.ModeCharDevice != 0}
}

func (p cliPalette) wrap(code, s string) string {
	if !p.on || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (p cliPalette) bold(s string) string     { return p.wrap("1", s) }
func (p cliPalette) dim(s string) string      { return p.wrap("2", s) }
func (p cliPalette) red(s string) string      { return p.wrap("31", s) }
func (p cliPalette) green(s string) string    { return p.wrap("32", s) }
func (p cliPalette) yellow(s string) string   { return p.wrap("33", s) }
func (p cliPalette) blue(s string) string     { return p.wrap("34", s) }
func (p cliPalette) boldBlue(s string) string { return p.wrap("1;34", s) }
func (p cliPalette) cyan(s string) string     { return p.wrap("36", s) }
