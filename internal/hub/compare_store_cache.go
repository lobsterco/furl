package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

const (
	compareStoreCacheVersion           = "v1"
	compareStoreCacheKeyPrefix         = "hub-cache/compare/" + compareStoreCacheVersion + "/"
	maxCompareStoreCacheBytes          = 4 << 20  // 4 MiB cap on compressed persistent CompareResult payloads
	maxCompareStoreDecompressedBytes   = 16 << 20 // 16 MiB cap on decoded CompareResult JSON
	compareStoreCacheReadTimeout       = 2 * time.Second
	compareStoreCacheWriteTimeout      = 3 * time.Second
	compareStoreCacheInvalidateTimeout = time.Second
	compareStoreCacheMaxTokenLength    = 128
)

// compareStoreCacheEnvelope binds a cached CompareResult to the repository
// identity and snapshot pair it was computed for. OwnerHandle/RepoName let a
// repository rename invalidate cached results whose repo-relative URLs may be
// stale.
type compareStoreCacheEnvelope struct {
	Version      string         `json:"version"`
	RepoID       string         `json:"repo_id"`
	OwnerHandle  string         `json:"owner_handle"`
	RepoName     string         `json:"repo_name"`
	BaseSnapshot string         `json:"base_snapshot"`
	HeadSnapshot string         `json:"head_snapshot"`
	Result       *CompareResult `json:"result"`
}

// isCleanCompareCacheToken reports whether s is a safe path token (repo ID or
// snapshot hash) containing only ASCII letters, digits, '_' or '-'. No '.', '/'
// or path traversal sequences can ever reach a store key.
func isCleanCompareCacheToken(s string) bool {
	if s == "" || len(s) > compareStoreCacheMaxTokenLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// compareStoreCacheKey returns the immutable hub-cache object key for a
// (repoID, baseSnap, headSnap) comparison. Keys live outside repos/{id}/ so
// repository VCS storage stays pure and BYOBS buckets are never written.
func compareStoreCacheKey(repoID, baseSnap, headSnap string) (string, bool) {
	if !isCleanCompareCacheToken(repoID) || !isCleanCompareCacheToken(baseSnap) || !isCleanCompareCacheToken(headSnap) {
		return "", false
	}
	return compareStoreCacheKeyPrefix + repoID + "/" + baseSnap + "_" + headSnap + ".json.zst", true
}

// encodeCompareStoreCacheEnvelope serializes env to JSON and compresses it
// with bounded-concurrency zstd.
func encodeCompareStoreCacheEnvelope(env compareStoreCacheEnvelope) ([]byte, error) {
	plain, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	return enc.EncodeAll(plain, nil), nil
}

// decodeCompareStoreCacheEnvelope decompresses and decodes a persistent
// compare cache payload while enforcing both compressed and decompressed size
// bounds.
func decodeCompareStoreCacheEnvelope(compressed []byte) (*compareStoreCacheEnvelope, error) {
	if len(compressed) == 0 {
		return nil, errors.New("compare cache: empty payload")
	}
	if len(compressed) > maxCompareStoreCacheBytes {
		return nil, fmt.Errorf("compare cache: compressed payload %d exceeds %d bytes", len(compressed), maxCompareStoreCacheBytes)
	}
	dec, err := zstd.NewReader(
		bytes.NewReader(compressed),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(maxCompareStoreDecompressedBytes),
	)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	plain, err := io.ReadAll(io.LimitReader(dec, maxCompareStoreDecompressedBytes+1))
	if err != nil {
		return nil, err
	}
	if len(plain) > maxCompareStoreDecompressedBytes {
		return nil, fmt.Errorf("compare cache: decompressed payload exceeds %d bytes", maxCompareStoreDecompressedBytes)
	}
	var env compareStoreCacheEnvelope
	if err := json.Unmarshal(plain, &env); err != nil {
		return nil, err
	}
	if env.Version != compareStoreCacheVersion {
		return nil, fmt.Errorf("compare cache: unsupported version %q", env.Version)
	}
	if env.Result == nil {
		return nil, errors.New("compare cache: missing result")
	}
	return &env, nil
}

func (s *Server) invalidateCompareStoreCacheEntry(ctx context.Context, key, reason string, err error) {
	if s == nil || s.managedStore == nil {
		return
	}
	if s.logger != nil {
		attrs := []any{"key", key, "reason", reason}
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		s.logger.Warn("hub: discarding invalid compare cache entry", attrs...)
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compareStoreCacheInvalidateTimeout)
	defer cancel()
	_ = s.managedStore.Delete(delCtx, key)
}

// getCompareStoreCache reads an immutable CompareResult snapshot from
// s.managedStore on an in-memory compareLRU miss. Mutable per-request state
// (BaseRef/HeadRef, live tags, Postgres commit statuses) is hydrated fresh
// before returning, and the server's compareLRU is warmed.
func (s *Server) getCompareStoreCache(ctx context.Context, rp *db.Repo, baseSnap, headSnap, baseRef, headRef string, tagsBySnap map[string][]string) (*CompareResult, bool) {
	if s == nil || s.managedStore == nil || rp == nil || baseSnap == "" || headSnap == "" {
		return nil, false
	}
	key, ok := compareStoreCacheKey(rp.ID, baseSnap, headSnap)
	if !ok {
		return nil, false
	}
	readCtx, cancel := context.WithTimeout(ctx, compareStoreCacheReadTimeout)
	defer cancel()
	rc, _, err := s.managedStore.Get(readCtx, key)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && s.logger != nil {
			s.logger.Debug("hub: compare cache read failed", "key", key, "err", err)
		}
		return nil, false
	}
	compressed, rerr := io.ReadAll(io.LimitReader(rc, maxCompareStoreCacheBytes+1))
	_ = rc.Close()
	if rerr != nil {
		if s.logger != nil {
			s.logger.Debug("hub: compare cache read failed", "key", key, "err", rerr)
		}
		return nil, false
	}
	if len(compressed) > maxCompareStoreCacheBytes {
		s.invalidateCompareStoreCacheEntry(ctx, key, "oversized-compressed", nil)
		return nil, false
	}
	env, derr := decodeCompareStoreCacheEnvelope(compressed)
	if derr != nil {
		s.invalidateCompareStoreCacheEntry(ctx, key, "corrupt", derr)
		return nil, false
	}
	if env.RepoID != rp.ID || env.OwnerHandle != rp.OwnerHandle || env.RepoName != rp.Name ||
		env.BaseSnapshot != baseSnap || env.HeadSnapshot != headSnap ||
		env.Result.Encrypted || env.Result.MergeStatus == "missing-branch" || env.Result.degraded ||
		(env.Result.BaseSnapshot != "" && env.Result.BaseSnapshot != baseSnap) ||
		(env.Result.HeadSnapshot != "" && env.Result.HeadSnapshot != headSnap) {
		s.invalidateCompareStoreCacheEntry(ctx, key, "metadata-mismatch", nil)
		return nil, false
	}
	hit := cloneCompareForRequest(env.Result, baseRef, headRef)
	hydrateCompareMutableState(ctx, tagsBySnap, s.db, rp.ID, hit)
	if s.compareCache != nil {
		cacheKey := rp.ID + ":" + rp.OwnerHandle + "/" + rp.Name + ":" + baseSnap + ":" + headSnap
		s.compareCache.Put(cacheKey, hit)
	}
	return hit, true
}

// putCompareStoreCache best-effort persists an immutable CompareResult snapshot
// to s.managedStore. Errors are logged and never fail the HTTP request.
func (s *Server) putCompareStoreCache(ctx context.Context, rp *db.Repo, baseSnap, headSnap string, res *CompareResult) {
	if s == nil || s.managedStore == nil || rp == nil || res == nil {
		return
	}
	if res.degraded || res.Encrypted || res.MergeStatus == "missing-branch" {
		return
	}
	key, ok := compareStoreCacheKey(rp.ID, baseSnap, headSnap)
	if !ok {
		return
	}
	stored := cloneCompareForRequest(res, res.BaseRef, res.HeadRef)
	env := compareStoreCacheEnvelope{
		Version:      compareStoreCacheVersion,
		RepoID:       rp.ID,
		OwnerHandle:  rp.OwnerHandle,
		RepoName:     rp.Name,
		BaseSnapshot: baseSnap,
		HeadSnapshot: headSnap,
		Result:       stored,
	}
	payload, err := encodeCompareStoreCacheEnvelope(env)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("hub: compare cache encode failed", "key", key, "err", err)
		}
		return
	}
	if len(payload) > maxCompareStoreCacheBytes {
		if s.logger != nil {
			s.logger.Debug("hub: compare cache payload too large; skipping", "key", key, "bytes", len(payload))
		}
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compareStoreCacheWriteTimeout)
	defer cancel()
	if _, err := s.managedStore.PutIfAbsent(writeCtx, key, bytes.NewReader(payload)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		if s.logger != nil {
			s.logger.Warn("hub: compare cache write failed", "key", key, "err", err)
		}
	}
}
