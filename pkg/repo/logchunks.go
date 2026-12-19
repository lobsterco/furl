package repo

import (
	"context"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// BuildCommitLogChunk reads up to CommitLogPageSize first-parent commit
// summaries starting at anchor (newest first) using snapshot Ancestors hints
// with parallel prefetching and a sequential legacy fallback.
func BuildCommitLogChunk(ctx context.Context, readSt store.Store, anchor string, cipher *furlcrypto.Cipher) (*manifest.CommitLogChunk, error) {
	anchorSnap, err := manifest.ReadSnapshotSealed(ctx, readSt, anchor, cipher)
	if err != nil {
		return nil, err
	}
	pageSize := manifest.CommitLogPageSize
	entries := make([]manifest.CommitLogEntry, 0, pageSize)
	entries = append(entries, manifest.CommitLogEntry{Hash: anchor, Snapshot: *anchorSnap})
	seen := map[string]struct{}{anchor: {}}
	curHash := anchor
	curSnap := anchorSnap
	next := ""
	if len(anchorSnap.Parents) > 0 {
		next = anchorSnap.Parents[0]
	}

	for next != "" && len(entries) < pageSize {
		if _, dup := seen[next]; dup {
			break
		}
		chain := curSnap.Ancestors
		if len(chain) == 0 {
			if anc, aerr := manifest.ReadAncestorsSealed(ctx, readSt, curHash, cipher); aerr == nil {
				chain = anc
			}
		}
		if len(chain) > 0 {
			need := pageSize - len(entries)
			n := len(chain)
			if n > need {
				n = need
			}
			hashes := make([]string, n)
			copy(hashes, chain[:n])
			if pf := store.AsGetPrefetcher(readSt); pf != nil && n > 1 {
				keys := make([]string, n)
				for i, h := range hashes {
					keys[i] = "snapshots/" + h + ".json"
				}
				_ = pf.PrefetchGetURLs(ctx, keys)
			}
			snaps := make([]*manifest.Snapshot, n)
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(16)
			for i := range hashes {
				i := i
				g.Go(func() error {
					s, serr := manifest.ReadSnapshotSealed(gctx, readSt, hashes[i], cipher)
					if serr == nil {
						snaps[i] = s
					}
					return nil
				})
			}
			if err := g.Wait(); err != nil {
				return nil, err
			}
			progressed := false
			for i := 0; i < n; i++ {
				h := hashes[i]
				if _, dup := seen[h]; dup {
					break
				}
				if snaps[i] == nil || h != next {
					break
				}
				seen[h] = struct{}{}
				entries = append(entries, manifest.CommitLogEntry{Hash: h, Snapshot: *snaps[i]})
				curHash = h
				curSnap = snaps[i]
				progressed = true
				if len(snaps[i].Parents) == 0 {
					next = ""
					break
				}
				next = snaps[i].Parents[0]
				if len(entries) >= pageSize {
					break
				}
			}
			if progressed {
				continue
			}
		}
		if _, dup := seen[next]; dup {
			break
		}
		snap, serr := manifest.ReadSnapshotSealed(ctx, readSt, next, cipher)
		if serr != nil {
			return nil, serr
		}
		seen[next] = struct{}{}
		entries = append(entries, manifest.CommitLogEntry{Hash: next, Snapshot: *snap})
		curHash = next
		curSnap = snap
		if len(snap.Parents) == 0 {
			next = ""
			break
		}
		next = snap.Parents[0]
	}
	return &manifest.CommitLogChunk{Anchor: anchor, Next: next, Entries: entries}, nil
}

// WriteCommitLogChunkForTip builds and persists a commit-log chunk anchored at
// the given snapshot hash.
func WriteCommitLogChunkForTip(ctx context.Context, readSt, writeSt store.Store, anchor string, cipher *furlcrypto.Cipher) error {
	chunk, err := BuildCommitLogChunk(ctx, readSt, anchor, cipher)
	if err != nil {
		return err
	}
	return manifest.WriteCommitLogChunkSealed(ctx, writeSt, chunk, cipher)
}
