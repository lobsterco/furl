package diff

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

type ansiPalette struct {
	on bool
}

func paletteFor(w io.Writer) ansiPalette {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return ansiPalette{on: false}
	}
	f, ok := w.(*os.File)
	if !ok {
		return ansiPalette{on: false}
	}
	fi, err := f.Stat()
	if err != nil {
		return ansiPalette{on: false}
	}
	return ansiPalette{on: fi.Mode()&os.ModeCharDevice != 0}
}

func (p ansiPalette) wrap(code, s string) string {
	if !p.on || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (p ansiPalette) bold(s string) string   { return p.wrap("1", s) }
func (p ansiPalette) dim(s string) string    { return p.wrap("2", s) }
func (p ansiPalette) red(s string) string    { return p.wrap("31", s) }
func (p ansiPalette) green(s string) string  { return p.wrap("32", s) }
func (p ansiPalette) yellow(s string) string { return p.wrap("33", s) }
func (p ansiPalette) cyan(s string) string   { return p.wrap("36", s) }

// RenderJSON writes the report as indented JSON.
func RenderJSON(w io.Writer, report Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

// RenderTerminal writes a human-readable report, enabling ANSI color when w is
// a terminal and NO_COLOR is unset.
func RenderTerminal(w io.Writer, report Report) {
	p := paletteFor(w)
	if len(report.Files) == 0 {
		fmt.Fprintln(w, p.dim("no differences"))
		return
	}
	for _, f := range report.Files {
		symbol := p.yellow("M")
		switch f.Status {
		case StatusAdded:
			symbol = p.green("A")
		case StatusDeleted:
			symbol = p.red("D")
		}
		fmt.Fprintf(w, "%s %s %s — %s\n", symbol, p.bold(f.Path), p.dim("["+f.Adapter+"]"), f.Summary)
		if f.Warning != "" {
			fmt.Fprintf(w, "    %s\n", p.yellow("warning: "+f.Warning))
		}
		for _, s := range f.Sections {
			switch s.Kind {
			case KindText:
				renderText(w, s, p)
			case KindKV:
				renderKV(w, s, p)
			case KindTable:
				renderTable(w, s)
			case KindImage:
				renderImage(w, s)
			case KindAudio:
				renderAudio(w, s)
			case KindMarkdown:
				for _, line := range strings.Split(s.Body, "\n") {
					fmt.Fprintf(w, "    %s\n", line)
				}
			}
		}
	}
}

func renderText(w io.Writer, s Section, p ansiPalette) {
	if s.Title != "" {
		fmt.Fprintf(w, "  %s\n", p.bold(s.Title))
	}
	for _, h := range s.Hunks {
		hdr := fmt.Sprintf("@@ -%d,%d +%d,%d @@", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
		fmt.Fprintf(w, "    %s\n", p.cyan(hdr))
		for _, line := range h.Lines {
			switch {
			case strings.HasPrefix(line, "+"):
				fmt.Fprintf(w, "    %s\n", p.green(line))
			case strings.HasPrefix(line, "-"):
				fmt.Fprintf(w, "    %s\n", p.red(line))
			default:
				fmt.Fprintf(w, "    %s\n", line)
			}
		}
	}
}

func renderKV(w io.Writer, s Section, p ansiPalette) {
	if s.Title != "" {
		fmt.Fprintf(w, "  %s\n", p.bold(s.Title))
	}
	for _, item := range s.Items {
		switch item.Op {
		case "add":
			fmt.Fprintf(w, "    %s\n", p.green(fmt.Sprintf("+ %s = %s", item.Key, item.Value)))
		case "del":
			fmt.Fprintf(w, "    %s\n", p.red(fmt.Sprintf("- %s (%s)", item.Key, item.OldValue)))
		default:
			fmt.Fprintf(w, "    %s %s: %s → %s\n", p.yellow("~"), item.Key, p.red(item.OldValue), p.green(item.Value))
		}
	}
}

func renderTable(w io.Writer, s Section) {
	if s.Title != "" {
		fmt.Fprintf(w, "  %s\n", s.Title)
	}
	widths := make([]int, len(s.Columns))
	for i, c := range s.Columns {
		widths[i] = len(c)
	}
	for _, row := range s.Rows {
		for i := range s.Columns {
			if i < len(row) && len(row[i]) > widths[i] {
				widths[i] = len(row[i])
			}
		}
	}
	writeRow := func(row []string) {
		var b strings.Builder
		b.WriteString("    ")
		for i := range s.Columns {
			cell := ""
			if i < len(row) {
				cell = row[i]
			}
			b.WriteString(cell)
			if i < len(s.Columns)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-len(cell)+2))
			}
		}
		fmt.Fprintln(w, b.String())
	}
	writeRow(s.Columns)
	for _, row := range s.Rows {
		writeRow(row)
	}
	if s.Truncated {
		fmt.Fprintln(w, "    (truncated)")
	}
}

func renderImage(w io.Writer, s Section) {
	if s.Title != "" {
		fmt.Fprintf(w, "  %s\n", s.Title)
	}
	detail := ""
	if s.Width > 0 {
		detail = fmt.Sprintf(" %dx%d", s.Width, s.Height)
	}
	if s.DiffPct != nil {
		detail += fmt.Sprintf(" (%.4f%% changed)", *s.DiffPct)
	}
	fmt.Fprintf(w, "    image%s — run with --web to inspect\n", detail)
	if s.DiffFile != "" {
		fmt.Fprintf(w, "    diff: %s\n", s.DiffFile)
	}
}

func renderAudio(w io.Writer, s Section) {
	if s.Title != "" {
		fmt.Fprintf(w, "  %s\n", s.Title)
	}
	fmt.Fprintln(w, "    audio — run with --web to listen and inspect waveforms")
	if s.DiffFile != "" {
		fmt.Fprintf(w, "    waveform: %s\n", s.DiffFile)
	}
}

// SortFiles orders a report deterministically.
func SortFiles(r *Report) {
	sort.Slice(r.Files, func(i, j int) bool { return r.Files[i].Path < r.Files[j].Path })
}
