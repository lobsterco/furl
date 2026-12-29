package store

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type pagedMockStore struct {
	keys           []string
	pageCalls      atomic.Int64
	listCalls      atomic.Int64
	listAfterCalls atomic.Int64
	failFirstPage  bool
	failedOnce     atomic.Bool
}

func (m *pagedMockStore) Get(context.Context, string) (io.ReadCloser, string, error) {
	return nil, "", ErrNotFound
}

func (m *pagedMockStore) GetRange(context.Context, string, int64, int64) (io.ReadCloser, error) {
	return nil, ErrNotFound
}

func (m *pagedMockStore) PutIfAbsent(context.Context, string, io.Reader) (string, error) {
	return "", ErrAlreadyExists
}

func (m *pagedMockStore) CompareAndSwap(context.Context, string, string, io.Reader) (string, error) {
	return "", ErrPreconditionFailed
}

func (m *pagedMockStore) List(context.Context, string) ([]ObjectInfo, error) {
	m.listCalls.Add(1)
	return nil, errors.New("List must not be called for paginated listing")
}

func (m *pagedMockStore) ListAfter(context.Context, string, string) ([]ObjectInfo, error) {
	m.listAfterCalls.Add(1)
	return nil, errors.New("ListAfter must not be called for paginated listing")
}

func (m *pagedMockStore) Delete(context.Context, string) error { return nil }

func (m *pagedMockStore) ListPage(_ context.Context, prefix, startAfter string, limit int) ([]ObjectInfo, bool, error) {
	m.pageCalls.Add(1)
	if m.failFirstPage && !m.failedOnce.Swap(true) {
		return nil, false, errors.New("s3: status code: 503 ServiceUnavailable")
	}
	var out []ObjectInfo
	for _, key := range m.keys {
		if strings.HasPrefix(key, prefix) && key > startAfter {
			out = append(out, ObjectInfo{Key: key})
		}
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

func collectPages(t *testing.T, pl PageLister, prefix string, limit int) ([]string, int) {
	t.Helper()
	var (
		got   []string
		after string
		pages int
	)
	for {
		items, truncated, err := pl.ListPage(context.Background(), prefix, after, limit)
		if err != nil {
			t.Fatalf("ListPage(page %d): %v", pages+1, err)
		}
		pages++
		if pages > 20 {
			t.Fatal("ListPage pagination did not terminate")
		}
		for _, item := range items {
			got = append(got, item.Key)
		}
		if !truncated {
			return got, pages
		}
		if len(items) == 0 {
			t.Fatal("truncated page returned no items")
		}
		after = items[len(items)-1].Key
	}
}

func TestPageListerRetryStoreMakesOneCallPerPage(t *testing.T) {
	keys := []string{
		"chunks/packs/a.pack", "chunks/packs/b.pack", "chunks/packs/c.pack",
		"chunks/packs/d.pack", "chunks/packs/e.pack",
	}
	base := &pagedMockStore{keys: keys}
	wrapped := WithRetry(base, RetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   time.Millisecond,
		MaxDelay:    time.Millisecond,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	})
	pl := AsPageLister(wrapped)
	if pl == nil {
		t.Fatal("AsPageLister(RetryStore) = nil, want PageLister")
	}
	got, pages := collectPages(t, pl, "chunks/packs/", 2)
	if strings.Join(got, ",") != strings.Join(keys, ",") {
		t.Fatalf("keys = %v, want %v", got, keys)
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3", pages)
	}
	if base.pageCalls.Load() != 3 {
		t.Fatalf("ListPage calls = %d, want 3", base.pageCalls.Load())
	}
	if base.listCalls.Load() != 0 || base.listAfterCalls.Load() != 0 {
		t.Fatalf("List calls=%d ListAfter calls=%d, want 0/0", base.listCalls.Load(), base.listAfterCalls.Load())
	}
}

func TestPageListerRetryStoreRetriesTransientFailure(t *testing.T) {
	base := &pagedMockStore{
		keys:          []string{"chunks/packs/a.pack", "chunks/packs/b.pack"},
		failFirstPage: true,
	}
	wrapped := WithRetry(base, RetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   time.Millisecond,
		MaxDelay:    time.Millisecond,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	})
	pl := AsPageLister(wrapped)
	if pl == nil {
		t.Fatal("AsPageLister(RetryStore) = nil, want PageLister")
	}
	items, truncated, err := pl.ListPage(context.Background(), "chunks/packs/", "", 2)
	if err != nil {
		t.Fatalf("ListPage: %v", err)
	}
	if truncated || len(items) != 2 {
		t.Fatalf("ListPage = %v truncated=%v, want 2 items and not truncated", items, truncated)
	}
	if base.pageCalls.Load() != 2 {
		t.Fatalf("ListPage calls = %d, want 2 (one transient failure + one retry)", base.pageCalls.Load())
	}
}

// listOnlyStore deliberately implements only Store (no PageLister) so
// RetryStore.ListPage must fall back to ListAfter and slice the result.
type listOnlyStore struct {
	keys           []string
	listCalls      atomic.Int64
	listAfterCalls atomic.Int64
}

func (m *listOnlyStore) Get(context.Context, string) (io.ReadCloser, string, error) {
	return nil, "", ErrNotFound
}

func (m *listOnlyStore) GetRange(context.Context, string, int64, int64) (io.ReadCloser, error) {
	return nil, ErrNotFound
}

func (m *listOnlyStore) PutIfAbsent(context.Context, string, io.Reader) (string, error) {
	return "", ErrAlreadyExists
}

func (m *listOnlyStore) CompareAndSwap(context.Context, string, string, io.Reader) (string, error) {
	return "", ErrPreconditionFailed
}

func (m *listOnlyStore) List(context.Context, string) ([]ObjectInfo, error) {
	m.listCalls.Add(1)
	return nil, errors.New("List must not be called")
}

func (m *listOnlyStore) ListAfter(_ context.Context, prefix, startAfter string) ([]ObjectInfo, error) {
	m.listAfterCalls.Add(1)
	var out []ObjectInfo
	for _, key := range m.keys {
		if strings.HasPrefix(key, prefix) && key > startAfter {
			out = append(out, ObjectInfo{Key: key})
		}
	}
	return out, nil
}

func (m *listOnlyStore) Delete(context.Context, string) error { return nil }

type pageUnwrapper struct {
	Store
	base Store
}

func (u *pageUnwrapper) Unwrap() Store { return u.base }

func TestPageListerUnwrapsWrappersAndFallsBackForNonPagedStores(t *testing.T) {
	base := &pagedMockStore{keys: []string{"chunks/packs/a.pack", "chunks/packs/b.pack"}}
	wrapped := &pageUnwrapper{Store: base, base: base}
	pl := AsPageLister(wrapped)
	if pl == nil {
		t.Fatal("AsPageLister(unwrapper) = nil, want unwrapped PageLister")
	}
	if _, ok := pl.(*pagedMockStore); !ok {
		t.Fatalf("AsPageLister(unwrapper) = %T, want *pagedMockStore", pl)
	}

	only := &listOnlyStore{keys: []string{"chunks/packs/a.pack", "chunks/packs/b.pack", "chunks/packs/c.pack"}}
	rs := WithRetry(only, RetryPolicy{
		MaxAttempts: 2,
		BaseDelay:   time.Millisecond,
		MaxDelay:    time.Millisecond,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	})
	fallback := AsPageLister(rs)
	if fallback == nil {
		t.Fatal("AsPageLister(RetryStore{listOnlyStore}) = nil, want fallback PageLister")
	}
	items, truncated, err := fallback.ListPage(context.Background(), "chunks/packs/", "", 2)
	if err != nil {
		t.Fatalf("fallback ListPage: %v", err)
	}
	if len(items) != 2 || !truncated || items[1].Key != "chunks/packs/b.pack" {
		t.Fatalf("fallback ListPage = %v truncated=%v, want first 2 keys and truncated", items, truncated)
	}
	if only.listAfterCalls.Load() != 1 || only.listCalls.Load() != 0 {
		t.Fatalf("ListAfter calls=%d List calls=%d, want 1/0", only.listAfterCalls.Load(), only.listCalls.Load())
	}
}

func TestPageListerS3SubStoreTranslatesPrefixAndBoundsRequests(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("list-type") != "2" {
			t.Errorf("list-type = %q, want 2", q.Get("list-type"))
		}
		if got, want := q.Get("prefix"), "root/repo/chunks/packs/"; got != want {
			t.Errorf("prefix = %q, want %q", got, want)
		}
		if got, want := q.Get("start-after"), "root/repo/chunks/packs/a.pack"; got != want {
			t.Errorf("start-after = %q, want %q", got, want)
		}
		if got, want := q.Get("max-keys"), "3"; got != want {
			t.Errorf("max-keys = %q, want %q", got, want)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>bucket</Name>
  <Prefix>root/repo/chunks/packs/</Prefix>
  <KeyCount>3</KeyCount>
  <MaxKeys>3</MaxKeys>
  <IsTruncated>false</IsTruncated>
  <Contents>
    <Key>root/repo/chunks/packs/b.pack</Key>
    <LastModified>2024-01-01T00:00:00.000Z</LastModified>
    <ETag>"etag-b"</ETag>
    <Size>1</Size>
  </Contents>
  <Contents>
    <Key>root/repo/chunks/packs/c.pack</Key>
    <LastModified>2024-01-01T00:00:00.000Z</LastModified>
    <ETag>"etag-c"</ETag>
    <Size>1</Size>
  </Contents>
  <Contents>
    <Key>root/repo/chunks/packs/d.pack</Key>
    <LastModified>2024-01-01T00:00:00.000Z</LastModified>
    <ETag>"etag-d"</ETag>
    <Size>1</Size>
  </Contents>
</ListBucketResult>`)
	}))
	defer srv.Close()

	client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
	})
	root := &S3{client: client, bucket: "bucket", prefix: "root"}
	sub, err := SubStore(root, "repo")
	if err != nil {
		t.Fatalf("SubStore: %v", err)
	}
	pl := AsPageLister(sub)
	if pl == nil {
		t.Fatal("AsPageLister(SubStore) = nil, want PageLister")
	}
	items, truncated, err := pl.ListPage(context.Background(), "chunks/packs/", "chunks/packs/a.pack", 2)
	if err != nil {
		t.Fatalf("ListPage: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("S3 ListObjectsV2 calls = %d, want 1", calls.Load())
	}
	if !truncated {
		t.Fatal("truncated = false, want true when 3 items returned for limit 2")
	}
	if len(items) != 2 || items[0].Key != "chunks/packs/b.pack" || items[1].Key != "chunks/packs/c.pack" {
		t.Fatalf("items = %+v, want packs/b.pack and packs/c.pack with prefix stripped", items)
	}
}
