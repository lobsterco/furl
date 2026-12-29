package manifest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

// ErrUnsupportedCommitLogChunkVersion indicates a chunk written by a newer format version.
var ErrUnsupportedCommitLogChunkVersion = errors.New("manifest: unsupported commit log chunk version")

const (
	// CommitLogChunkVersion is the current commit-log chunk sidecar format version.
	CommitLogChunkVersion = 1
	// CommitLogPageSize is the number of first-parent commit summaries per chunk.
	// Kept equal to MaxSnapshotAncestors+1 so anchor + one embedded Ancestors
	// window fills a page in a single parallel snapshot wave.
	CommitLogPageSize = MaxSnapshotAncestors + 1
)

// CommitLogEntry is one compact commit summary inside a commit-log chunk.
type CommitLogEntry struct {
	Hash     string   `json:"hash"`
	Snapshot Snapshot `json:"snapshot"`
}

// CommitLogChunk is an immutable page of first-parent commit summaries starting
// at Anchor (newest first), with Next naming the anchor of the next older page.
type CommitLogChunk struct {
	Version int              `json:"version"`
	Anchor  string           `json:"anchor"`
	Next    string           `json:"next,omitempty"`
	Entries []CommitLogEntry `json:"entries"`
}

// CommitLogChunkKey returns the content-addressed key for a log page anchored
// at the given snapshot hash.
func CommitLogChunkKey(anchor string) string { return "logs/" + anchor + ".zst" }

// WriteCommitLogChunkSealed persists an optionally encrypted commit-log chunk
// sidecar. PutIfAbsent keeps concurrent writers idempotent.
func WriteCommitLogChunkSealed(ctx context.Context, st store.Store, chunk *CommitLogChunk, cipher *furlcrypto.Cipher) error {
	if chunk == nil || chunk.Anchor == "" {
		return fmt.Errorf("manifest: commit log chunk requires anchor")
	}
	v := *chunk
	v.Version = CommitLogChunkVersion
	plain, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return putLogicalPlain(ctx, st, CommitLogChunkKey(v.Anchor), plain, store.CodecZstd, canonicalAAD(cipher, "logs:v1:", v.Anchor), cipher)
}

// ReadCommitLogChunkSealed loads and validates a commit-log chunk sidecar.
func ReadCommitLogChunkSealed(ctx context.Context, st store.Store, anchor string, cipher *furlcrypto.Cipher) (*CommitLogChunk, error) {
	plain, err := readLogicalPlain(ctx, st, CommitLogChunkKey(anchor), store.CodecZstd, canonicalAAD(cipher, "logs:v1:", anchor), cipher)
	if err != nil {
		if errors.Is(err, furlcrypto.ErrCorruptCipher) {
			return nil, fmt.Errorf("manifest: decrypt commit log %s: %w", anchor, err)
		}
		return nil, err
	}
	var chunk CommitLogChunk
	if err := json.Unmarshal(plain, &chunk); err != nil {
		return nil, fmt.Errorf("manifest: decode commit log %s: %w", anchor, err)
	}
	if chunk.Version != CommitLogChunkVersion {
		return nil, fmt.Errorf("%w: %s version %d", ErrUnsupportedCommitLogChunkVersion, anchor, chunk.Version)
	}
	if chunk.Anchor != anchor {
		return nil, fmt.Errorf("manifest: commit log %s anchor mismatch %q", anchor, chunk.Anchor)
	}
	if len(chunk.Entries) == 0 {
		return nil, fmt.Errorf("manifest: commit log %s is empty", anchor)
	}
	if chunk.Entries[0].Hash != anchor {
		return nil, fmt.Errorf("manifest: commit log %s first entry %q != anchor", anchor, chunk.Entries[0].Hash)
	}
	for i, e := range chunk.Entries {
		if e.Hash == "" {
			return nil, fmt.Errorf("manifest: commit log %s entry %d missing hash", anchor, i)
		}
	}
	return &chunk, nil
}
