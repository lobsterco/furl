package repo

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"

	"github.com/lobsterco/furl/internal/store"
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

// copyPrefix copies every object under prefix from src to dst, skipping
// objects dst already has. Content-addressed objects make this idempotent.
func copyPrefix(ctx context.Context, src, dst store.Store, prefix string) (int, error) {
	infos, err := src.List(ctx, prefix)
	if err != nil {
		return 0, err
	}
	copied := 0
	for _, info := range infos {
		if !strings.HasPrefix(info.Key, prefix) {
			continue
		}
		body, _, err := src.Get(ctx, info.Key)
		if err != nil {
			return copied, err
		}
		_, putErr := dst.PutIfAbsent(ctx, info.Key, body)
		closeErr := body.Close()
		if putErr != nil && !errors.Is(putErr, store.ErrAlreadyExists) {
			return copied, putErr
		}
		if closeErr != nil {
			return copied, closeErr
		}
		if putErr == nil {
			copied++
		}
	}
	return copied, nil
}
