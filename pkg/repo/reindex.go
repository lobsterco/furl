package repo

import (
	"context"
	"fmt"

	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/store"
)

// ReindexOptions configures `furl reindex`, which rebuilds the history index
// from physical pack footers in the current (sharded) index format.
type ReindexOptions struct {
	Remote     bool
	RemoteName string
	DryRun     bool
	KeepOld    bool
}

// Reindex rebuilds the history metadata index on local storage (default) or a
// remote bucket.
func (r *Repo) Reindex(ctx context.Context, opts ReindexOptions) (*history.RebuildIndexReport, error) {
	var (
		st  store.Store
		err error
	)
	if opts.Remote || opts.RemoteName != "" {
		st, _, err = r.openRemoteByName(ctx, opts.RemoteName)
		if err != nil {
			return nil, err
		}
		r.configureHistoryStore(st, true)
	} else {
		st = r.Local
	}
	hs, ok := history.AsStore(st)
	if !ok {
		return nil, fmt.Errorf("repo: store is not history-pack-backed")
	}
	return hs.RebuildIndex(ctx, history.RebuildIndexOptions{
		DeleteOld: !opts.KeepOld,
		DryRun:    opts.DryRun,
	})
}
