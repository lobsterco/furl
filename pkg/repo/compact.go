package repo

import (
	"context"
	"math"

	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/store"
)

// CompactOptions configures `furl compact`, which rewrites cold history packs
// into delta/dictionary-packed packs (geometric pack-size progression).
type CompactOptions struct {
	Remote        bool
	RemoteName    string
	All           bool // include hot/tip packs (HotPacks=0) and do not stop at MinPackBytes
	HotPacks      int
	Delta         bool
	DeleteOld     bool
	TargetBytes   int64
	MaxInputBytes int64
	MinPackBytes  int64
	MaxBatches    int
}

// Compact runs history pack compaction on local storage (default) or a remote.
func (r *Repo) Compact(ctx context.Context, opts CompactOptions) (*history.CompactReport, error) {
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
	hopt := history.CompactOptions{
		Delta:         opts.Delta,
		HotPacks:      opts.HotPacks,
		TargetBytes:   opts.TargetBytes,
		MaxInputBytes: opts.MaxInputBytes,
		MinPackBytes:  opts.MinPackBytes,
		DeleteOld:     opts.DeleteOld,
		MaxBatches:    opts.MaxBatches,
	}
	if opts.All {
		hopt.HotPacks = 0
		hopt.MinPackBytes = math.MaxInt64 / 2
	}
	return history.CompactStore(ctx, st, hopt)
}
