package repo

import (
	"context"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

// BuildCommitLogChunk reads up to CommitLogPageSize first-parent commit
// summaries starting at anchor (newest first) using snapshot Ancestors hints
// with parallel prefetching and a sequential legacy fallback.
func BuildCommitLogChunk(ctx context.Context, readSt store.Store, anchor string, cipher *furlcrypto.Cipher) (*manifest.CommitLogChunk, error) {
	return manifest.BuildCommitLogChunk(ctx, readSt, anchor, cipher)
}

// WriteCommitLogChunkForTip builds and persists a commit-log chunk anchored at
// the given snapshot hash.
func WriteCommitLogChunkForTip(ctx context.Context, readSt, writeSt store.Store, anchor string, cipher *furlcrypto.Cipher) error {
	chunk, err := manifest.BuildCommitLogChunk(ctx, readSt, anchor, cipher)
	if err != nil {
		return err
	}
	return manifest.WriteCommitLogChunkSealed(ctx, writeSt, chunk, cipher)
}
