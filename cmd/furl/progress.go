package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/internal/gitbridge"
	"github.com/lobsterco/furl/pkg/repo"
)

const (
	ttyDrawInterval    = 100 * time.Millisecond
	nonTTYDrawInterval = 5 * time.Second
)

type progressSeries struct {
	doneItems  int64
	totalItems int64
	doneBytes  int64
	totalBytes int64
	done       bool
}

type ttyProgress struct {
	mu             sync.Mutex
	w              io.Writer
	tty            bool
	drawInterval   time.Duration
	nonTTYInterval time.Duration
	phase          string
	series         map[string]*progressSeries
	started        time.Time
	lastDraw       time.Time
	visible        bool
	indeterminate  bool
	stageLabel     string
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// withTTYProgress returns a context carrying a throttled progress reporter on
// stderr (disabled when FURL_NO_PROGRESS is set). On a TTY it draws an inline
// animated progress bar; on non-TTY streams (e.g. CI logs) it emits periodic
// newline-terminated status lines every 5s once meaningful work is running.
func withTTYProgress(ctx context.Context) (context.Context, func()) {
	if os.Getenv("FURL_NO_PROGRESS") != "" {
		return ctx, func() {}
	}
	p := newTransferProgress(os.Stderr, isTerminal(os.Stderr))
	return repo.WithProgress(ctx, p.update), p.clear
}

func newTransferProgress(w io.Writer, tty bool) *ttyProgress {
	return &ttyProgress{
		w:              w,
		tty:            tty,
		drawInterval:   ttyDrawInterval,
		nonTTYInterval: nonTTYDrawInterval,
		series:         make(map[string]*progressSeries),
	}
}

func (p *ttyProgress) update(ev repo.ProgressEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	if ev.Phase != p.phase || ev.Indeterminate != p.indeterminate {
		if p.tty && p.visible {
			fmt.Fprint(p.w, "\r\033[K")
			p.visible = false
		}
		p.phase = ev.Phase
		p.indeterminate = ev.Indeterminate
		p.series = make(map[string]*progressSeries)
		p.started = now
		p.lastDraw = time.Time{}
	}
	if ev.Indeterminate {
		if ev.Label != p.stageLabel {
			p.lastDraw = time.Time{}
		}
		p.stageLabel = ev.Label
		if p.tty {
			if !p.lastDraw.IsZero() && now.Sub(p.lastDraw) < p.drawInterval {
				return
			}
			p.lastDraw = now
			fmt.Fprintf(p.w, "\r\033[K%s · %s", p.stageLabel, formatShortDuration(now.Sub(p.started)))
			p.visible = true
			return
		}
		ref := p.lastDraw
		if ref.IsZero() {
			ref = p.started
		}
		if now.Sub(ref) < p.nonTTYInterval {
			return
		}
		p.lastDraw = now
		fmt.Fprintf(p.w, "%s (elapsed %s)\n", p.stageLabel, formatShortDuration(now.Sub(p.started)))
		p.visible = true
		return
	}
	if p.series == nil {
		p.series = make(map[string]*progressSeries)
	}
	s := p.series[ev.Label]
	if s == nil {
		s = &progressSeries{}
		p.series[ev.Label] = s
	} else if !ev.Done && s.done {
		*s = progressSeries{}
	}
	if ev.TotalItems > s.totalItems {
		s.totalItems = ev.TotalItems
	}
	if ev.TotalBytes > s.totalBytes {
		s.totalBytes = ev.TotalBytes
	}
	if ev.DoneItems > s.doneItems {
		s.doneItems = ev.DoneItems
	}
	if ev.DoneBytes > s.doneBytes {
		s.doneBytes = ev.DoneBytes
	}
	if ev.Done {
		s.done = true
		if s.doneItems < s.totalItems {
			s.doneItems = s.totalItems
		}
		if s.doneBytes < s.totalBytes {
			s.doneBytes = s.totalBytes
		}
	}

	var (
		doneItems  int64
		totalItems int64
		doneBytes  int64
		totalBytes int64
		allDone    = true
		singleLbl  string
	)
	for lbl, st := range p.series {
		doneItems += st.doneItems
		totalItems += st.totalItems
		doneBytes += st.doneBytes
		totalBytes += st.totalBytes
		if !st.done {
			allDone = false
		}
		singleLbl = lbl
	}

	if allDone {
		if p.tty {
			if p.visible {
				fmt.Fprint(p.w, "\r\033[K")
				p.visible = false
			}
		} else if p.visible {
			// Emit one clean completion line in CI logs only if we already printed heartbeats.
			p.emitNonTTYLine(now, singleLbl, doneItems, totalItems, doneBytes, totalBytes)
			p.visible = false
		}
		return
	}

	// Only show progress once there is meaningful work (> 1 item or >= 256 KiB).
	if totalItems <= 1 && totalBytes < 256<<10 {
		return
	}

	if p.tty {
		if !p.lastDraw.IsZero() && now.Sub(p.lastDraw) < p.drawInterval {
			return
		}
		p.lastDraw = now
		p.emitTTYLine(now, singleLbl, doneItems, totalItems, doneBytes, totalBytes)
		return
	}

	// Non-TTY / CI mode: wait at least nonTTYInterval before first line so fast
	// commands and tests emit zero stderr noise, then print one line per interval.
	ref := p.lastDraw
	if ref.IsZero() {
		ref = p.started
	}
	if now.Sub(ref) < p.nonTTYInterval {
		return
	}
	p.lastDraw = now
	p.emitNonTTYLine(now, singleLbl, doneItems, totalItems, doneBytes, totalBytes)
}

func (p *ttyProgress) emitTTYLine(now time.Time, singleLbl string, doneItems, totalItems, doneBytes, totalBytes int64) {
	pct := progressPercent(doneItems, totalItems, doneBytes, totalBytes)
	bar := progressBar(pct)
	verb := transferVerb(p.phase)
	label := ""
	if len(p.series) == 1 && singleLbl != "" {
		label = " " + singleLbl
	}
	detail := transferDetail(now.Sub(p.started), len(p.series) > 1, doneItems, totalItems, doneBytes, totalBytes)
	fmt.Fprintf(p.w, "\r\033[K%s%s [%s] %3d%% %s", verb, label, bar, pct, detail)
	p.visible = true
}

func (p *ttyProgress) emitNonTTYLine(now time.Time, singleLbl string, doneItems, totalItems, doneBytes, totalBytes int64) {
	pct := progressPercent(doneItems, totalItems, doneBytes, totalBytes)
	verb := transferVerb(p.phase)
	label := ""
	if len(p.series) == 1 && singleLbl != "" {
		label = " " + singleLbl
	}
	elapsed := now.Sub(p.started)
	detail := transferDetail(elapsed, len(p.series) > 1, doneItems, totalItems, doneBytes, totalBytes)
	fmt.Fprintf(p.w, "%s%s: %d%% (%s, elapsed %s)\n", verb, label, pct, detail, formatShortDuration(elapsed))
	p.visible = true
}

func (p *ttyProgress) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tty && p.visible {
		fmt.Fprint(p.w, "\r\033[K")
		p.visible = false
	}
}

type importProgress struct {
	mu             sync.Mutex
	w              io.Writer
	tty            bool
	drawInterval   time.Duration
	nonTTYInterval time.Duration
	lastPhase      string
	lastDraw       time.Time
	visible        bool
}

func newImportProgress(w io.Writer, tty bool) *importProgress {
	return &importProgress{
		w:              w,
		tty:            tty,
		drawInterval:   ttyDrawInterval,
		nonTTYInterval: nonTTYDrawInterval,
	}
}

func (p *importProgress) update(ev gitbridge.ImportProgress) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	phaseChanged := ev.Phase != p.lastPhase
	if phaseChanged {
		p.lastPhase = ev.Phase
	}

	if p.tty {
		if !phaseChanged && ev.Done < ev.Total && !p.lastDraw.IsZero() && now.Sub(p.lastDraw) < p.drawInterval {
			return
		}
		p.lastDraw = now
		fmt.Fprintf(p.w, "\r\033[K%s", formatImportTTY(ev))
		p.visible = true
		return
	}

	// Non-TTY / CI mode: stay silent for quick imports (< nonTTYInterval); once
	// running long enough, emit clean heartbeat lines every nonTTYInterval (and
	// on phase transitions after heartbeats have started).
	if !p.visible {
		if ev.Elapsed < p.nonTTYInterval {
			return
		}
	} else if !phaseChanged && now.Sub(p.lastDraw) < p.nonTTYInterval {
		return
	}
	p.lastDraw = now
	fmt.Fprintf(p.w, "%s\n", formatImportLine(ev))
	p.visible = true
}

func (p *importProgress) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tty && p.visible {
		fmt.Fprint(p.w, "\r\033[K")
		p.visible = false
	}
}

func formatImportTTY(ev gitbridge.ImportProgress) string {
	elapsed := formatShortDuration(ev.Elapsed)
	switch ev.Phase {
	case "packs":
		return fmt.Sprintf("flushing packs & indexes... (%s)", elapsed)
	case "commit-records":
		pct := progressPercent(int64(ev.Done), int64(ev.Total), 0, 0)
		return fmt.Sprintf("writing commits [%s] %3d%% · %s/%s · %s",
			progressBar(pct), pct, formatInt(int64(ev.Done)), formatInt(int64(ev.Total)), elapsed)
	default:
		pct := progressPercent(int64(ev.Done), int64(ev.Total), 0, 0)
		extra := ""
		if secs := ev.Elapsed.Seconds(); secs >= 0.3 && ev.Done > 0 {
			extra = fmt.Sprintf(" · %s/s", formatInt(int64(float64(ev.Done)/secs)))
		}
		if ev.BlobsChunked > 0 {
			extra += fmt.Sprintf(" · %s blobs", formatInt(int64(ev.BlobsChunked)))
		}
		return fmt.Sprintf("importing commits [%s] %3d%% · %s/%s%s · %s",
			progressBar(pct), pct, formatInt(int64(ev.Done)), formatInt(int64(ev.Total)), extra, elapsed)
	}
}

func formatImportLine(ev gitbridge.ImportProgress) string {
	elapsed := formatShortDuration(ev.Elapsed)
	switch ev.Phase {
	case "packs":
		return fmt.Sprintf("importing: flushing packs & indexes (elapsed %s)", elapsed)
	case "commit-records":
		pct := progressPercent(int64(ev.Done), int64(ev.Total), 0, 0)
		return fmt.Sprintf("writing commits: %s/%s (%d%%, elapsed %s)",
			formatInt(int64(ev.Done)), formatInt(int64(ev.Total)), pct, elapsed)
	default:
		pct := progressPercent(int64(ev.Done), int64(ev.Total), 0, 0)
		parts := []string{fmt.Sprintf("%d%%", pct)}
		if secs := ev.Elapsed.Seconds(); secs >= 0.3 && ev.Done > 0 {
			parts = append(parts, fmt.Sprintf("%s commits/s", formatInt(int64(float64(ev.Done)/secs))))
		}
		if ev.BlobsChunked > 0 {
			parts = append(parts, fmt.Sprintf("%s blobs", formatInt(int64(ev.BlobsChunked))))
		}
		parts = append(parts, "elapsed "+elapsed)
		return fmt.Sprintf("importing commits: %s/%s (%s)",
			formatInt(int64(ev.Done)), formatInt(int64(ev.Total)), strings.Join(parts, ", "))
	}
}

func progressPercent(doneItems, totalItems, doneBytes, totalBytes int64) int {
	pct := 0
	if totalBytes > 0 {
		pct = int((doneBytes * 100) / totalBytes)
	} else if totalItems > 0 {
		pct = int((doneItems * 100) / totalItems)
	}
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func progressBar(pct int) string {
	const barW = 18
	filled := (pct * barW) / 100
	if filled < 0 {
		filled = 0
	}
	if filled > barW {
		filled = barW
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", barW-filled)
}

func transferVerb(phase string) string {
	switch phase {
	case "push":
		return "pushing"
	case "fetch":
		return "fetching"
	default:
		return phase
	}
}

func transferDetail(elapsed time.Duration, multiSeries bool, doneItems, totalItems, doneBytes, totalBytes int64) string {
	var parts []string
	if multiSeries && totalItems > 0 {
		parts = append(parts, fmt.Sprintf("%s/%s objects", formatInt(doneItems), formatInt(totalItems)))
	}
	if totalBytes > 0 {
		bytePart := fmt.Sprintf("%s / %s", formatBytes(doneBytes), formatBytes(totalBytes))
		if secs := elapsed.Seconds(); secs >= 0.2 && doneBytes > 0 {
			bytePart += fmt.Sprintf(" · %s/s", formatBytes(int64(float64(doneBytes)/secs)))
		}
		parts = append(parts, bytePart)
	} else if totalItems > 0 && !multiSeries {
		parts = append(parts, fmt.Sprintf("%s/%s", formatInt(doneItems), formatInt(totalItems)))
	}
	return strings.Join(parts, " · ")
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatInt(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatShortDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	secs := int64(d.Round(time.Second).Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	rem := secs % 60
	if mins < 60 {
		return fmt.Sprintf("%dm%02ds", mins, rem)
	}
	hrs := mins / 60
	return fmt.Sprintf("%dh%02dm%02ds", hrs, mins%60, rem)
}
