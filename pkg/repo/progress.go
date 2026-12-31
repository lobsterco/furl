package repo

import "context"

// ProgressEvent describes incremental progress during push, clone, pull,
// fetch, or backfill operations.
type ProgressEvent struct {
	Phase      string // "push", "clone", "pull", "fetch", "backfill"
	Label      string // e.g. "packs", "files", "chunks"
	DoneItems  int64
	TotalItems int64
	DoneBytes  int64
	TotalBytes int64
	Done       bool
	// Indeterminate marks an activity stage with no byte/item total yet (for
	// example resolving a snapshot manifest before the checkout plan is known).
	// Reporters should show the Label with elapsed time rather than a bar.
	Indeterminate bool
}

// ProgressFunc receives live transfer progress updates. Implementations must
// be safe for concurrent calls from worker goroutines.
type ProgressFunc func(ProgressEvent)

type progressCtxKey struct{}

// WithProgress attaches a progress callback to ctx for Push, Pull, Clone, and Fetch.
func WithProgress(ctx context.Context, fn ProgressFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressCtxKey{}, fn)
}

func progressFrom(ctx context.Context) ProgressFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(progressCtxKey{}).(ProgressFunc)
	return fn
}

func reportProgress(ctx context.Context, ev ProgressEvent) {
	if fn := progressFrom(ctx); fn != nil {
		fn(ev)
	}
}

// reportStage emits an indeterminate progress activity (metadata resolution,
// plan building) so callers never sit silent before transfer totals exist.
func reportStage(ctx context.Context, phase, label string) {
	reportProgress(ctx, ProgressEvent{Phase: phase, Label: label, Indeterminate: true})
}
