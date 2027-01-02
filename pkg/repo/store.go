package repo

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// layered reads local first and falls back to the remote, while every write
// lands in the local store. Push moves objects from local to remote; pull and
// clone rely on this read-through to fetch only what they need.
type layered struct {
	local  store.Store
	remote store.Store
}

func (l *layered) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	body, etag, err := l.local.Get(ctx, key)
	if err == nil {
		return body, etag, nil
	}
	if !errors.Is(err, store.ErrNotFound) || l.remote == nil {
		return nil, "", err
	}
	return l.remote.Get(ctx, key)
}

func (l *layered) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	body, err := l.local.GetRange(ctx, key, offset, length)
	if err == nil {
		return body, nil
	}
	if !errors.Is(err, store.ErrNotFound) || l.remote == nil {
		return nil, err
	}
	return l.remote.GetRange(ctx, key, offset, length)
}

func (l *layered) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	return l.local.PutIfAbsent(ctx, key, r)
}

// Unsynced returns a layered view whose local writes skip per-object fsync.
// Callers must only use it for derived, fallback-safe objects.
func (l *layered) Unsynced() store.Store {
	out := *l
	if u, ok := l.local.(interface{ Unsynced() store.Store }); ok {
		out.local = u.Unsynced()
	}
	return &out
}

// Has reports whether key exists in the local layer without reading it.
func (l *layered) Has(key string) bool {
	if h, ok := l.local.(interface{ Has(string) bool }); ok {
		return h.Has(key)
	}
	return false
}

func (l *layered) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	return l.local.CompareAndSwap(ctx, key, expectedETag, r)
}

func (l *layered) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	infos, err := l.local.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	if l.remote == nil {
		return infos, nil
	}
	remoteInfos, err := l.remote.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(infos))
	for _, i := range infos {
		seen[i.Key] = struct{}{}
	}
	for _, i := range remoteInfos {
		if _, ok := seen[i.Key]; ok {
			continue
		}
		infos = append(infos, i)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Key < infos[j].Key })
	return infos, nil
}

func (l *layered) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	infos, err := l.local.ListAfter(ctx, prefix, startAfter)
	if err != nil {
		return nil, err
	}
	if l.remote == nil {
		return infos, nil
	}
	remoteInfos, err := l.remote.ListAfter(ctx, prefix, startAfter)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(infos))
	for _, i := range infos {
		seen[i.Key] = struct{}{}
	}
	for _, i := range remoteInfos {
		if _, ok := seen[i.Key]; ok {
			continue
		}
		infos = append(infos, i)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Key < infos[j].Key })
	return infos, nil
}

func (l *layered) Delete(ctx context.Context, key string) error {
	return l.local.Delete(ctx, key)
}

// PrefetchGetURLs forwards batch GET presigning to the remote store ONLY for
// keys absent from l.local, preserving zero-network/offline local reads.
func (l *layered) PrefetchGetURLs(ctx context.Context, keys []string) error {
	if l.remote == nil || len(keys) == 0 {
		return nil
	}
	pf := store.AsGetPrefetcher(l.remote)
	if pf == nil {
		return nil
	}
	type localHaser interface {
		Has(key string) bool
	}
	haser, _ := l.local.(localHaser)
	missing := make([]string, 0, len(keys))
	for _, key := range keys {
		if l.local != nil {
			if haser != nil {
				if haser.Has(key) {
					continue
				}
			} else {
				rc, _, err := l.local.Get(ctx, key)
				if err == nil {
					_ = rc.Close()
					continue
				}
			}
		}
		missing = append(missing, key)
	}
	if len(missing) == 0 {
		return nil
	}
	return pf.PrefetchGetURLs(ctx, missing)
}

// copyPrefix copies every object under prefix from src to dst, skipping
// objects dst already has (making interrupted uploads 100% resumable without
// re-streaming already-present packs) and uploading missing objects in
// parallel. Content-addressed objects make this idempotent.
func copyPrefix(ctx context.Context, src, dst store.Store, prefix string) (int, error) {
	return copyPrefixConcurrent(ctx, src, dst, prefix, workspace.DefaultConcurrency, "")
}

func copyPrefixConcurrent(ctx context.Context, src, dst store.Store, prefix string, concurrency int, phase string) (int, error) {
	copied, _, err := copyPrefixConcurrentListing(ctx, src, dst, prefix, concurrency, phase)
	return copied, err
}

const (
	smallMetaDirectLimit = 2048
	smallMetaMaxBytes    = 32 << 20
)

// manifestObjectHash reports whether key names an encoded manifest object
// (manifests/<hash>.zst) and returns its hash. Recipe objects share the
// manifests/ namespace with a .rcp suffix and are not manifest objects.
func manifestObjectHash(key string) (string, bool) {
	const prefix = "manifests/"
	const suffix = ".zst"
	if len(key) <= len(prefix)+len(suffix) || !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, suffix) {
		return "", false
	}
	hash := key[len(prefix) : len(key)-len(suffix)]
	if strings.Contains(hash, "/") {
		return "", false
	}
	return hash, true
}

// useDirectMetaUpload reports whether metadata prefixes should upload directly
// via idempotent PutIfAbsent instead of paging the entire remote prefix to
// compute a missing set. keys/ is not content-addressed but PutIfAbsent still
// makes direct upload safe.
func useDirectMetaUpload(prefix string, count int, totalBytes int64) bool {
	switch prefix {
	case "manifests/", manifest.CommitKeyPrefix, "files/", "dirs/", "locs/", "logs/", "keys/":
		return count <= smallMetaDirectLimit && totalBytes <= smallMetaMaxBytes
	default:
		return false
	}
}

// copyPrefixConcurrentListing behaves like copyPrefixConcurrent and also
// returns the destination object list after a successful copy (existing
// destination objects unioned with newly uploaded source objects) so callers
// can inspect it without an extra remote List round-trip.
func copyPrefixConcurrentListing(ctx context.Context, src, dst store.Store, prefix string, concurrency int, phase string) (int, []store.ObjectInfo, error) {
	return copyPrefixConcurrentListingSince(ctx, src, dst, prefix, concurrency, phase, time.Time{})
}

func copyPrefixConcurrentListingSince(ctx context.Context, src, dst store.Store, prefix string, concurrency int, phase string, directSince time.Time) (int, []store.ObjectInfo, error) {
	return copyPrefixConcurrentListingSinceFiltered(ctx, src, dst, prefix, concurrency, phase, directSince, nil)
}

// copyPrefixConcurrentListingSinceFiltered is copyPrefixConcurrentListingSince
// with an optional key filter (nil = all keys).
func copyPrefixConcurrentListingSinceFiltered(ctx context.Context, src, dst store.Store, prefix string, concurrency int, phase string, directSince time.Time, allow func(string) bool) (int, []store.ObjectInfo, error) {
	if concurrency <= 0 {
		concurrency = workspace.DefaultConcurrency
	}
	srcInfos, err := src.List(ctx, prefix)
	if err != nil {
		return 0, nil, err
	}
	var (
		filteredSrc   []store.ObjectInfo
		totalSrcBytes int64
	)
	for _, info := range srcInfos {
		if !strings.HasPrefix(info.Key, prefix) {
			continue
		}
		if allow != nil && !allow(info.Key) {
			continue
		}
		filteredSrc = append(filteredSrc, info)
		totalSrcBytes += info.Size
	}

	// Skip remote dst.List when src has nothing to upload (except indexes/,
	// whose remote listing feeds best-effort remote index compaction) or when
	// pushing a small/moderate batch of immutable metadata objects, where
	// PutIfAbsent is idempotent and skips ErrAlreadyExists without paginating
	// tens of thousands of remote keys. This is critical for ephemeral CI
	// mirror pushes whose local delta is tiny while remote history is huge.
	if len(filteredSrc) == 0 && prefix != "chunks/indexes/" && prefix != "history/indexes/" {
		return 0, nil, nil
	}

	var (
		dstInfos   []store.ObjectInfo
		missing    []store.ObjectInfo
		totalBytes int64
	)
	if useDirectMetaUpload(prefix, len(filteredSrc), totalSrcBytes) {
		missing = filteredSrc
		if !directSince.IsZero() {
			filtered := make([]store.ObjectInfo, 0, len(missing))
			for _, info := range missing {
				if info.LastModified.IsZero() || info.LastModified.After(directSince) {
					filtered = append(filtered, info)
				}
			}
			missing = filtered
		}
		totalBytes = 0
		for _, info := range missing {
			totalBytes += info.Size
		}
	} else {
		dstInfos, err = dst.List(ctx, prefix)
		if err != nil {
			return 0, nil, err
		}
		have := make(map[string]struct{}, len(dstInfos))
		for _, info := range dstInfos {
			have[info.Key] = struct{}{}
		}
		for _, info := range filteredSrc {
			if _, exists := have[info.Key]; exists {
				continue
			}
			missing = append(missing, info)
			totalBytes += info.Size
		}
	}
	remoteInfos := append([]store.ObjectInfo(nil), dstInfos...)
	if len(missing) == 0 {
		return 0, remoteInfos, nil
	}

	label := strings.TrimSuffix(prefix, "/")
	totalItems := int64(len(missing))
	if phase != "" {
		reportProgress(ctx, ProgressEvent{
			Phase:      phase,
			Label:      label,
			TotalItems: totalItems,
			TotalBytes: totalBytes,
		})
	}

	// Upload in rolling windows so batch-presigning (PutPrefetcher) starts
	// transferring immediately instead of blocking on thousands of upfront
	// sign-batch calls, keeps presigned URL cache memory bounded, and avoids
	// presigned URL TTL expiry during huge pushes (e.g. 25k+ commits).
	const uploadPrefetchWindow = 400
	pf := store.AsPutPrefetcher(dst)

	var (
		copied    atomic.Int64
		doneItems atomic.Int64
		doneBytes atomic.Int64
	)
	for start := 0; start < len(missing); start += uploadPrefetchWindow {
		end := start + uploadPrefetchWindow
		if end > len(missing) {
			end = len(missing)
		}
		window := missing[start:end]
		if pf != nil {
			keys := make([]string, len(window))
			for i := range window {
				keys[i] = window[i].Key
			}
			_ = pf.PrefetchPutURLs(ctx, keys)
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(concurrency)
		for _, info := range window {
			info := info
			g.Go(func() error {
				body, _, err := src.Get(gctx, info.Key)
				if err != nil {
					return err
				}
				_, putErr := dst.PutIfAbsent(gctx, info.Key, body)
				closeErr := body.Close()
				if putErr != nil && !errors.Is(putErr, store.ErrAlreadyExists) {
					return putErr
				}
				if closeErr != nil {
					return closeErr
				}
				if putErr == nil {
					copied.Add(1)
				}
				items := doneItems.Add(1)
				bytesDone := doneBytes.Add(info.Size)
				if phase != "" {
					reportProgress(ctx, ProgressEvent{
						Phase:      phase,
						Label:      label,
						DoneItems:  items,
						TotalItems: totalItems,
						DoneBytes:  bytesDone,
						TotalBytes: totalBytes,
					})
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return int(copied.Load()), nil, err
		}
	}
	// Stamp newly uploaded objects with a remote-consistent upload time (never
	// their old local filesystem mtime from when `furl commit` ran offline, and
	// clamped ahead of any existing dst timestamp to guard against client clock skew).
	uploadTS := time.Now().UTC()
	for _, info := range remoteInfos {
		if !info.LastModified.IsZero() && !uploadTS.After(info.LastModified) {
			uploadTS = info.LastModified.Add(time.Second)
		}
	}
	for _, m := range missing {
		m.LastModified = uploadTS
		remoteInfos = append(remoteInfos, m)
	}
	if phase != "" {
		reportProgress(ctx, ProgressEvent{
			Phase:      phase,
			Label:      label,
			DoneItems:  totalItems,
			TotalItems: totalItems,
			DoneBytes:  totalBytes,
			TotalBytes: totalBytes,
			Done:       true,
		})
	}
	return int(copied.Load()), remoteInfos, nil
}
