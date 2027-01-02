package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/gitbridge"
	"github.com/lobsterco/furl/pkg/repo"
)

func TestTransferProgressAggregatesConcurrentPrefixesTTYAndNonTTY(t *testing.T) {
	t.Run("tty", func(t *testing.T) {
		var buf bytes.Buffer
		p := newTransferProgress(&buf, true)
		p.drawInterval = 0

		p.update(repo.ProgressEvent{Phase: "push", Label: "packs", DoneItems: 1, TotalItems: 2, DoneBytes: 512 << 10, TotalBytes: 1 << 20})
		p.update(repo.ProgressEvent{Phase: "push", Label: "commits", DoneItems: 50, TotalItems: 100, DoneBytes: 50 << 10, TotalBytes: 100 << 10})
		out := buf.String()
		if !strings.Contains(out, "pushing [") {
			t.Fatalf("expected aggregated pushing bar, got %q", out)
		}
		if !strings.Contains(out, "51/102 objects") {
			t.Fatalf("expected aggregated object count across packs+commits, got %q", out)
		}

		// Completing only one series should NOT clear the progress line yet.
		buf.Reset()
		p.update(repo.ProgressEvent{Phase: "push", Label: "packs", DoneItems: 2, TotalItems: 2, DoneBytes: 1 << 20, TotalBytes: 1 << 20, Done: true})
		if !p.visible {
			t.Fatal("progress cleared prematurely while commits series is still running")
		}

		// Completing the final series clears the TTY line.
		buf.Reset()
		p.update(repo.ProgressEvent{Phase: "push", Label: "commits", DoneItems: 100, TotalItems: 100, DoneBytes: 100 << 10, TotalBytes: 100 << 10, Done: true})
		if p.visible {
			t.Fatal("expected TTY progress to clear once all series complete")
		}
		if !strings.Contains(buf.String(), "\r\033[K") {
			t.Fatalf("expected ANSI clear sequence, got %q", buf.String())
		}
	})

	t.Run("non-tty-silent-when-fast", func(t *testing.T) {
		var buf bytes.Buffer
		p := newTransferProgress(&buf, false)
		p.nonTTYInterval = time.Hour

		p.update(repo.ProgressEvent{Phase: "push", Label: "packs", DoneItems: 1, TotalItems: 2, DoneBytes: 512 << 10, TotalBytes: 1 << 20})
		p.update(repo.ProgressEvent{Phase: "push", Label: "packs", DoneItems: 2, TotalItems: 2, DoneBytes: 1 << 20, TotalBytes: 1 << 20, Done: true})
		if buf.Len() != 0 {
			t.Fatalf("fast non-TTY push should emit zero stderr noise, got %q", buf.String())
		}
	})

	t.Run("non-tty-heartbeats", func(t *testing.T) {
		var buf bytes.Buffer
		p := newTransferProgress(&buf, false)
		p.nonTTYInterval = 5 * time.Millisecond

		p.update(repo.ProgressEvent{Phase: "push", Label: "manifests", DoneItems: 10, TotalItems: 100, DoneBytes: 100 << 10, TotalBytes: 1 << 20})
		time.Sleep(10 * time.Millisecond)
		p.update(repo.ProgressEvent{Phase: "push", Label: "manifests", DoneItems: 50, TotalItems: 100, DoneBytes: 512 << 10, TotalBytes: 1 << 20})
		p.update(repo.ProgressEvent{Phase: "push", Label: "manifests", DoneItems: 100, TotalItems: 100, DoneBytes: 1 << 20, TotalBytes: 1 << 20, Done: true})

		out := buf.String()
		if strings.Contains(out, "\r") || strings.Contains(out, "\033") {
			t.Fatalf("non-TTY CI progress must not emit ANSI/CR escapes: %q", out)
		}
		if !strings.Contains(out, "pushing manifests: 50%") || !strings.Contains(out, "pushing manifests: 100%") {
			t.Fatalf("expected non-TTY heartbeat and completion lines, got %q", out)
		}

		// Reusing the same (phase, label) for a second transfer (e.g. secondary packs)
		// must reset s.done and p.visible instead of spamming 100% completion lines.
		buf.Reset()
		p.nonTTYInterval = time.Hour
		p.update(repo.ProgressEvent{Phase: "push", Label: "manifests", DoneItems: 1, TotalItems: 10, DoneBytes: 10 << 10, TotalBytes: 100 << 10})
		p.update(repo.ProgressEvent{Phase: "push", Label: "manifests", DoneItems: 10, TotalItems: 10, DoneBytes: 100 << 10, TotalBytes: 100 << 10, Done: true})
		if buf.Len() != 0 {
			t.Fatalf("second fast non-TTY transfer on same label emitted unexpected output: %q", buf.String())
		}
	})
}

func TestImportProgressTTYAndNonTTY(t *testing.T) {
	t.Run("tty", func(t *testing.T) {
		var buf bytes.Buffer
		p := newImportProgress(&buf, true)
		p.drawInterval = 0

		p.update(gitbridge.ImportProgress{Phase: "commits", Done: 500, Total: 1000, BlobsChunked: 120, Elapsed: 2 * time.Second})
		p.update(gitbridge.ImportProgress{Phase: "packs", Done: 0, Total: 1, Elapsed: 3 * time.Second})
		p.update(gitbridge.ImportProgress{Phase: "commit-records", Done: 1000, Total: 1000, Elapsed: 4 * time.Second})
		p.clear()

		out := buf.String()
		for _, want := range []string{"importing commits [", "500/1,000", "120 blobs", "flushing packs & indexes", "writing commits [", "1,000/1,000"} {
			if !strings.Contains(out, want) {
				t.Fatalf("TTY import progress missing %q in %q", want, out)
			}
		}
	})

	t.Run("non-tty-silent-when-fast", func(t *testing.T) {
		var buf bytes.Buffer
		p := newImportProgress(&buf, false)
		p.nonTTYInterval = 5 * time.Second

		p.update(gitbridge.ImportProgress{Phase: "commits", Done: 10, Total: 10, Elapsed: 100 * time.Millisecond})
		p.update(gitbridge.ImportProgress{Phase: "packs", Done: 1, Total: 1, Elapsed: 120 * time.Millisecond})
		p.update(gitbridge.ImportProgress{Phase: "commit-records", Done: 10, Total: 10, Elapsed: 150 * time.Millisecond})
		if buf.Len() != 0 {
			t.Fatalf("fast non-TTY import should emit zero stderr noise, got %q", buf.String())
		}
	})

	t.Run("non-tty-heartbeats", func(t *testing.T) {
		var buf bytes.Buffer
		p := newImportProgress(&buf, false)
		p.nonTTYInterval = 5 * time.Millisecond

		p.update(gitbridge.ImportProgress{Phase: "commits", Done: 1200, Total: 2400, BlobsChunked: 300, Elapsed: 6 * time.Second})
		p.update(gitbridge.ImportProgress{Phase: "packs", Done: 0, Total: 1, Elapsed: 8 * time.Second})
		p.update(gitbridge.ImportProgress{Phase: "commit-records", Done: 2400, Total: 2400, Elapsed: 10 * time.Second})

		out := buf.String()
		if strings.Contains(out, "\r") || strings.Contains(out, "\033") {
			t.Fatalf("non-TTY import progress must not emit ANSI/CR escapes: %q", out)
		}
		for _, want := range []string{"importing commits: 1,200/2,400 (50%", "300 blobs", "flushing packs & indexes", "writing commits: 2,400/2,400 (100%"} {
			if !strings.Contains(out, want) {
				t.Fatalf("non-TTY import progress missing %q in %q", want, out)
			}
		}
	})
}

func TestProgressFormatHelpers(t *testing.T) {
	if got := formatInt(0); got != "0" {
		t.Fatalf("formatInt(0) = %q", got)
	}
	if got := formatInt(24604); got != "24,604" {
		t.Fatalf("formatInt(24604) = %q", got)
	}
	if got := formatInt(1234567); got != "1,234,567" {
		t.Fatalf("formatInt(1234567) = %q", got)
	}
	if got := formatShortDuration(450 * time.Millisecond); got != "450ms" {
		t.Fatalf("formatShortDuration(450ms) = %q", got)
	}
	if got := formatShortDuration(12 * time.Second); got != "12s" {
		t.Fatalf("formatShortDuration(12s) = %q", got)
	}
	if got := formatShortDuration(65 * time.Second); got != "1m05s" {
		t.Fatalf("formatShortDuration(65s) = %q", got)
	}
}

func TestTransferProgressIndeterminateStage(t *testing.T) {
	t.Run("tty", func(t *testing.T) {
		var buf bytes.Buffer
		p := newTransferProgress(&buf, true)
		p.drawInterval = 0
		p.update(repo.ProgressEvent{Phase: "clone", Label: "resolving repository metadata", Indeterminate: true})
		if !strings.Contains(buf.String(), "resolving repository metadata") {
			t.Fatalf("expected indeterminate stage line, got %q", buf.String())
		}
		buf.Reset()
		p.update(repo.ProgressEvent{Phase: "fetch", Label: "chunks", DoneItems: 1, TotalItems: 2, DoneBytes: 512 << 10, TotalBytes: 1 << 20})
		out := buf.String()
		if !strings.Contains(out, "fetching chunks") {
			t.Fatalf("expected transfer bar after metadata stage, got %q", out)
		}
	})

	t.Run("non-tty-silent-when-fast", func(t *testing.T) {
		var buf bytes.Buffer
		p := newTransferProgress(&buf, false)
		p.nonTTYInterval = time.Hour
		p.update(repo.ProgressEvent{Phase: "clone", Label: "resolving repository metadata", Indeterminate: true})
		if buf.Len() != 0 {
			t.Fatalf("fast non-TTY metadata stage should emit zero stderr noise, got %q", buf.String())
		}
	})
}
