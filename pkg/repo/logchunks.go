package repo

import (
	"context"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

// BuildCommitLogChunk reads up to CommitLogPageSize first-parent commit
// summaries starting at anchor (newest first). Commits are minimal core
// objects (FURLCMIT v1, no embedded ancestor hints), so the walk follows
// Parents sequentially until the derived commit-graph accelerator lands.
func BuildCommitLogChunk(ctx context.Context, readSt store.Store, anchor string, cipher *furlcrypto.Cipher) (*manifest.CommitLogChunk, error) {
	return manifest.BuildCommitLogChunk(ctx, readSt, anchor, cipher)
}

// WriteCommitLogChunkForTip builds and persists a commit-log chunk anchored at
// the given commit hash.
func WriteCommitLogChunkForTip(ctx context.Context, readSt, writeSt store.Store, anchor string, cipher *furlcrypto.Cipher) error {
	chunk, err := manifest.BuildCommitLogChunk(ctx, readSt, anchor, cipher)
	if err != nil {
		return err
	}
	return manifest.WriteCommitLogChunkSealed(ctx, writeSt, chunk, cipher)
}
