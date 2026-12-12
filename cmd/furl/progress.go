package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/internal/repo"
)

type ttyProgress struct {
	mu       sync.Mutex
	w        io.Writer
	started  time.Time
	lastDraw time.Time
	lastKey  string
	visible  bool
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// withTTYProgress returns a context carrying a throttled TTY progress bar on
// stderr (disabled automatically when stderr is not a TTY or FURL_NO_PROGRESS
// is set) and a cleanup function that clears any active progress line.
func withTTYProgress(ctx context.Context) (context.Context, func()) {
	if os.Getenv("FURL_NO_PROGRESS") != "" || !isTerminal(os.Stderr) {
		return ctx, func() {}
	}
	p := &ttyProgress{w: os.Stderr}
	return repo.WithProgress(ctx, p.update), p.clear
}

func (p *ttyProgress) update(ev repo.ProgressEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	key := ev.Phase + ":" + ev.Label
	if key != p.lastKey {
		p.lastKey = key
		p.started = now
		p.lastDraw = time.Time{}
	}
	if ev.Done {
		if p.visible {
			fmt.Fprint(p.w, "\r\033[K")
			p.visible = false
		}
		return
	}
	// Only show progress once there is meaningful work (> 1 item or >= 256 KiB)
	// and throttle redraws to ~10 Hz to keep stderr snappy.
	if ev.TotalItems <= 1 && ev.TotalBytes < 256<<10 {
		return
	}
	if !p.lastDraw.IsZero() && now.Sub(p.lastDraw) < 100*time.Millisecond {
		return
	}
	p.lastDraw = now

	pct := 0
	if ev.TotalBytes > 0 {
		pct = int((ev.DoneBytes * 100) / ev.TotalBytes)
	} else if ev.TotalItems > 0 {
		pct = int((ev.DoneItems * 100) / ev.TotalItems)
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}

	const barW = 18
	filled := (pct * barW) / 100
	bar := strings.Repeat("█", filled) + strings.Repeat("░", barW-filled)

	var detail string
	if ev.TotalBytes > 0 {
		detail = fmt.Sprintf("%s / %s", formatBytes(ev.DoneBytes), formatBytes(ev.TotalBytes))
		if elapsed := now.Sub(p.started).Seconds(); elapsed >= 0.2 && ev.DoneBytes > 0 {
			rate := float64(ev.DoneBytes) / elapsed
			detail += fmt.Sprintf(" · %s/s", formatBytes(int64(rate)))
		}
	} else {
		detail = fmt.Sprintf("%d/%d", ev.DoneItems, ev.TotalItems)
	}

	verb := ev.Phase
	if verb == "push" {
		verb = "pushing"
	} else if verb == "fetch" {
		verb = "fetching"
	}
	fmt.Fprintf(p.w, "\r\033[K%s %s [%s] %3d%% %s", verb, ev.Label, bar, pct, detail)
	p.visible = true
}

func (p *ttyProgress) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.visible {
		fmt.Fprint(p.w, "\r\033[K")
		p.visible = false
	}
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
