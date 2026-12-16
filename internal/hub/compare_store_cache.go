package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

const (
	compareStoreCacheSchemaVersion     = "v2"
	maxCompareStoreCacheBytes          = 4 << 20  // 4 MiB cap on compressed persistent CompareResult payloads
	maxCompareStoreDecompressedBytes   = 16 << 20 // 16 MiB cap on decoded CompareResult JSON
	compareStoreCacheReadTimeout       = 2 * time.Second
	compareStoreCacheWriteTimeout      = 3 * time.Second
	compareStoreCacheInvalidateTimeout = time.Second
	compareStoreCacheMaxTokenLength    = 128
)

var (
	compareStoreCacheVersion   = resolveCompareStoreCacheVersion()
	compareStoreCacheKeyPrefix = "hub-cache/compare/" + compareStoreCacheVersion + "/"
)

// resolveCompareStoreCacheVersion namespaces the persistent R2 compare cache by
// the deployed binary revision (Cloud Run K_REVISION, explicit HUB_BUILD_SHA,
// or embedded Go vcs.revision) so every new deploy automatically gets a clean
// cache namespace while all instances/cold starts of the same revision share it.
func resolveCompareStoreCacheVersion() string {
	raw := strings.TrimSpace(os.Getenv("K_REVISION"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("HUB_BUILD_SHA"))
	}
	if raw == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			var rev, dirty string
			for _, s := range bi.Settings {
				switch s.Key {
				case "vcs.revision":
					rev = s.Value
				case "vcs.modified":
					if s.Value == "true" {
						dirty = "-dirty"
					}
				}
			}
			if len(rev) > 12 {
				rev = rev[:12]
			}
			if rev != "" {
				raw = rev + dirty
			}
		}
	}
	suffix := sanitizeCompareCacheRevision(raw)
	if suffix == "" {
		return compareStoreCacheSchemaVersion
	}
	return compareStoreCacheSchemaVersion + "-" + suffix
}

func sanitizeCompareCacheRevision(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw) && b.Len() < 40; i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// compareStoreCacheEnvelope binds a cached CompareResult to the repository
// identity and snapshot pair it was computed for. OwnerHandle/RepoName let a
// repository rename invalidate cached results whose repo-relative URLs may be
// stale. SignersDigest pins the allowed-signer set used to compute signature
// badges so key/collaborator membership changes invalidate the entry.
type compareStoreCacheEnvelope struct {
	Version       string         `json:"version"`
	RepoID        string         `json:"repo_id"`
	OwnerHandle   string         `json:"owner_handle"`
	RepoName      string         `json:"repo_name"`
	BaseSnapshot  string         `json:"base_snapshot"`
	HeadSnapshot  string         `json:"head_snapshot"`
	SignersDigest string         `json:"signers_digest"`
	Result        *CompareResult `json:"result"`
}

// compareAllowedSignersDigest returns a deterministic SHA-256 hex digest of an
// allowed-signer set, canonically sorted by principals and key line.
func compareAllowedSignersDigest(signers []furlcrypto.AllowedSigner) string {
	lines := make([]string, 0, len(signers))
	for _, signer := range signers {
		principals := append([]string(nil), signer.Principals...)
		sort.Strings(principals)
		keyLine := signer.KeyLine
		if keyLine == "" && signer.PublicKey != nil {
			keyLine = string(signer.PublicKey.Marshal())
		}
		lines = append(lines, strings.Join(principals, ",")+"\x00"+keyLine)
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, line := range lines {
		h.Write([]byte(line))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func compareStoreSignersDigest(ctx context.Context, hubDB *db.Store, rp *db.Repo) string {
	return compareAllowedSignersDigest(allowedSignersForRepo(ctx, hubDB, rp))
}

var errCompareCacheTooLarge = errors.New("compare cache: payload exceeds size limit")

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
	if len(plain) > maxCompareStoreDecompressedBytes {
		return nil, errCompareCacheTooLarge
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
	if env.SignersDigest != compareStoreSignersDigest(ctx, s.db, rp) {
		s.invalidateCompareStoreCacheEntry(ctx, key, "signers-mismatch", nil)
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
		Version:       compareStoreCacheVersion,
		RepoID:        rp.ID,
		OwnerHandle:   rp.OwnerHandle,
		RepoName:      rp.Name,
		BaseSnapshot:  baseSnap,
		HeadSnapshot:  headSnap,
		SignersDigest: compareStoreSignersDigest(ctx, s.db, rp),
		Result:        stored,
	}
	payload, err := encodeCompareStoreCacheEnvelope(env)
	if err != nil {
		if errors.Is(err, errCompareCacheTooLarge) {
			if s.logger != nil {
				s.logger.Debug("hub: compare cache payload too large; skipping", "key", key, "err", err)
			}
			return
		}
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
	if _, err := s.managedStore.PutIfAbsent(writeCtx, key, bytes.NewReader(payload)); err == nil {
		return
	} else if !errors.Is(err, store.ErrAlreadyExists) {
		if s.logger != nil {
			s.logger.Warn("hub: compare cache write failed", "key", key, "err", err)
		}
		return
	}
	// The key holds a stale entry (e.g. old signer digest or repo metadata).
	// Overwrite it deterministically so cold reads stop serving the stale one.
	rc, etag, gerr := s.managedStore.Get(writeCtx, key)
	if gerr != nil {
		if s.logger != nil {
			s.logger.Warn("hub: compare cache overwrite read failed", "key", key, "err", gerr)
		}
		return
	}
	_ = rc.Close()
	if _, err := s.managedStore.CompareAndSwap(writeCtx, key, etag, bytes.NewReader(payload)); err != nil {
		if errors.Is(err, store.ErrPreconditionFailed) {
			if s.logger != nil {
				s.logger.Debug("hub: compare cache overwrite raced; ignoring", "key", key)
			}
			return
		}
		if s.logger != nil {
			s.logger.Warn("hub: compare cache overwrite failed", "key", key, "err", err)
		}
	}
}
