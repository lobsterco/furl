package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

// GCS is a Store backed by Google Cloud Storage.
//
// GCS is a separate backend rather than an S3-interop endpoint on purpose: the
// XML/S3 interoperability API does not honour If-None-Match / If-Match on PUT.
// GCS expresses the same primitive through generation preconditions
// (ifGenerationMatch), so this backend maps:
//
//	create-once     -> DoesNotExist      (ifGenerationMatch=0)
//	compare-and-swap -> GenerationMatch   (ifGenerationMatch=<generation>)
//	ETag             -> object generation
//
// Generation numbers are monotonic and consistent across the JSON and XML
// APIs, which makes them a better CAS token than GCS ETags.
type GCS struct {
	client *storage.Client
	bucket string
	prefix string
	// knownConditional is true for native GCS (no emulator endpoint).
	knownConditional bool

	bucketMu      sync.Mutex
	bucketChecked bool
	bucketErr     error
}

// NewGCS builds a GCS store from a gs://bucket/optional/prefix URI.
//
// Credentials come from Application Default Credentials. Set FURL_GCS_ENDPOINT
// to target a local emulator, which also disables authentication.
func NewGCS(ctx context.Context, uri, endpoint string) (*GCS, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("store: parse gcs uri: %w", err)
	}
	if u.Scheme != "gs" {
		return nil, fmt.Errorf("store: expected gs:// uri, got %q", uri)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("store: gs uri missing bucket")
	}

	var opts []option.ClientOption
	if endpoint != "" {
		opts = append(opts, option.WithEndpoint(endpoint), option.WithoutAuthentication())
	}
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("store: create gcs client: %w", err)
	}
	return &GCS{
		client:           client,
		bucket:           u.Host,
		prefix:           strings.Trim(u.Path, "/"),
		knownConditional: strings.TrimSpace(endpoint) == "" && strings.TrimSpace(os.Getenv("STORAGE_EMULATOR_HOST")) == "",
	}, nil
}

// SkipConditionalWriteProbe reports whether this is native GCS (known
// generation preconditions) rather than an emulator endpoint.
func (g *GCS) SkipConditionalWriteProbe() bool { return g.knownConditional }

// Bucket returns the GCS bucket name backing this store.
func (g *GCS) Bucket() string { return g.bucket }

// Sub derives a child GCS store scoped to an additional prefix while sharing
// the parent's storage.Client.
func (g *GCS) Sub(prefix string) (Store, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	clean := strings.Trim(prefix, "/")
	if clean == "" {
		return g, nil
	}
	next := clean
	if g.prefix != "" {
		next = g.prefix + "/" + clean
	}
	return &GCS{client: g.client, bucket: g.bucket, prefix: next, knownConditional: g.knownConditional}, nil
}

// Close releases the underlying client.
func (g *GCS) Close() error { return g.client.Close() }

func (g *GCS) key(k string) string {
	if g.prefix == "" {
		return k
	}
	return g.prefix + "/" + k
}

func (g *GCS) trim(k string) string {
	if g.prefix == "" {
		return k
	}
	return strings.TrimPrefix(k, g.prefix+"/")
}

// ensureBucket distinguishes a missing bucket from a missing object once.
// Transient errors are NOT permanently cached so RetryStore can recover on
// cold-start 503s.
func (g *GCS) ensureBucket(ctx context.Context) error {
	g.bucketMu.Lock()
	defer g.bucketMu.Unlock()
	if g.bucketChecked {
		return g.bucketErr
	}
	_, err := g.client.Bucket(g.bucket).Attrs(ctx)
	if err == nil {
		g.bucketChecked = true
		g.bucketErr = nil
		return nil
	}
	if errors.Is(err, storage.ErrBucketNotExist) {
		g.bucketChecked = true
		g.bucketErr = fmt.Errorf("%w: %s", ErrNoBucket, g.bucket)
		return g.bucketErr
	}
	if mapped := mapGCSError(err); errors.Is(mapped, ErrPermissionDenied) {
		g.bucketChecked = true
		g.bucketErr = fmt.Errorf("%w: %s", ErrPermissionDenied, g.bucket)
		return g.bucketErr
	}
	return err
}

func mapGCSError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrObjectNotExist) {
		return ErrNotFound
	}
	if errors.Is(err, storage.ErrBucketNotExist) {
		return ErrNoBucket
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case 403:
			return ErrPermissionDenied
		case 412:
			return ErrPreconditionFailed
		case 404:
			return ErrNotFound
		case 409:
			return ErrAlreadyExists
		}
	}
	return err
}

func generationETag(gen int64) string { return strconv.FormatInt(gen, 10) }

func (g *GCS) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := ValidateKey(key); err != nil {
		return nil, "", err
	}
	if err := g.ensureBucket(ctx); err != nil {
		return nil, "", err
	}
	r, err := g.client.Bucket(g.bucket).Object(g.key(key)).NewReader(ctx)
	if err != nil {
		return nil, "", mapGCSError(err)
	}
	return r, generationETag(r.Attrs.Generation), nil
}

func (g *GCS) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if length < 0 || offset < 0 {
		return nil, fmt.Errorf("store: negative range")
	}
	if length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	if err := g.ensureBucket(ctx); err != nil {
		return nil, err
	}
	r, err := g.client.Bucket(g.bucket).Object(g.key(key)).NewRangeReader(ctx, offset, length)
	if err != nil {
		return nil, mapGCSError(err)
	}
	return r, nil
}

func (g *GCS) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	if err := g.ensureBucket(ctx); err != nil {
		return "", err
	}
	w := g.client.Bucket(g.bucket).Object(g.key(key)).
		If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	if _, err := io.Copy(w, r); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		err = mapGCSError(err)
		if errors.Is(err, ErrPreconditionFailed) {
			return "", ErrAlreadyExists
		}
		return "", err
	}
	return generationETag(w.Attrs().Generation), nil
}

func (g *GCS) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	if expectedETag == "" {
		return g.PutIfAbsent(ctx, key, r)
	}
	gen, err := strconv.ParseInt(expectedETag, 10, 64)
	if err != nil {
		// Only a generation can be a CAS token here.
		return "", ErrPreconditionFailed
	}
	if err := g.ensureBucket(ctx); err != nil {
		return "", err
	}
	w := g.client.Bucket(g.bucket).Object(g.key(key)).
		If(storage.Conditions{GenerationMatch: gen}).NewWriter(ctx)
	if _, err := io.Copy(w, r); err != nil {
		_ = w.Close()
		return "", err
	}
	if err := w.Close(); err != nil {
		err = mapGCSError(err)
		// A generation match against a missing object answers 404 while a stale
		// generation answers 412. Both mean the swap did not happen.
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrPreconditionFailed) {
			return "", ErrPreconditionFailed
		}
		return "", err
	}
	return generationETag(w.Attrs().Generation), nil
}

func (g *GCS) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	return g.ListAfter(ctx, prefix, "")
}

func (g *GCS) ListAfter(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	if err := g.ensureBucket(ctx); err != nil {
		return nil, err
	}
	q := &storage.Query{Prefix: g.key(prefix)}
	if startAfter != "" {
		// GCS StartOffset is inclusive; we filter out <= startAfter below so
		// semantics match S3's exclusive StartAfter identically.
		q.StartOffset = g.key(startAfter)
	}
	it := g.client.Bucket(g.bucket).Objects(ctx, q)
	var out []ObjectInfo
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, mapGCSError(err)
		}
		key := g.trim(attrs.Name)
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if startAfter != "" && key <= startAfter {
			continue
		}
		out = append(out, ObjectInfo{
			Key:          key,
			Size:         attrs.Size,
			ETag:         generationETag(attrs.Generation),
			LastModified: attrs.Updated,
		})
	}
	return out, nil
}

// ListPage returns one bounded lexicographical page starting strictly after
// startAfter, reading only until limit+1 objects have been observed.
func (g *GCS) ListPage(ctx context.Context, prefix, startAfter string, limit int) ([]ObjectInfo, bool, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, false, err
	}
	if limit <= 0 {
		return nil, false, nil
	}
	if err := g.ensureBucket(ctx); err != nil {
		return nil, false, err
	}
	q := &storage.Query{Prefix: g.key(prefix)}
	if startAfter != "" {
		// GCS StartOffset is inclusive; we filter out <= startAfter below so
		// semantics match S3's exclusive StartAfter identically.
		q.StartOffset = g.key(startAfter)
	}
	it := g.client.Bucket(g.bucket).Objects(ctx, q)
	pageSize := limit + 1
	if pageSize > 1000 {
		pageSize = 1000
	}
	it.PageInfo().MaxSize = pageSize
	out := make([]ObjectInfo, 0, limit)
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, false, nil
		}
		if err != nil {
			return nil, false, mapGCSError(err)
		}
		key := g.trim(attrs.Name)
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if startAfter != "" && key <= startAfter {
			continue
		}
		out = append(out, ObjectInfo{
			Key:          key,
			Size:         attrs.Size,
			ETag:         generationETag(attrs.Generation),
			LastModified: attrs.Updated,
		})
		if len(out) > limit {
			return out[:limit], true, nil
		}
	}
}

func (g *GCS) Delete(ctx context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	if err := g.ensureBucket(ctx); err != nil {
		return err
	}
	err := g.client.Bucket(g.bucket).Object(g.key(key)).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return mapGCSError(err)
}

// ProbeConditionalWrites verifies create-once and compare-and-swap actually
// hold on this bucket. GCS emulators without generation preconditions fail
// here, which is the same fail-fast contract the S3 backend has.
func (g *GCS) ProbeConditionalWrites(ctx context.Context) error {
	keys := []string{"probes/conditional-1", "probes/conditional-2", "probes/conditional-3"}
	body := []byte("probe")
	type putRes struct {
		idx int
		tag string
		err error
	}
	putCh := make(chan putRes, len(keys))
	for i, key := range keys {
		i, key := i, key
		go func() {
			tag, err := g.PutIfAbsent(ctx, key, strings.NewReader(string(body)))
			putCh <- putRes{idx: i, tag: tag, err: err}
		}()
	}
	tags := make([]string, len(keys))
	var createErr error
	for range keys {
		r := <-putCh
		tags[r.idx] = r.tag
		if r.err != nil && createErr == nil {
			createErr = r.err
		}
	}
	cleanup := func() error {
		delCh := make(chan error, len(keys))
		for _, key := range keys {
			key := key
			go func() { delCh <- g.Delete(ctx, key) }()
		}
		var firstErr error
		for range keys {
			if err := <-delCh; err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
	if createErr != nil {
		_ = cleanup()
		return fmt.Errorf("store: conditional write probe (create-once): %w", createErr)
	}
	checkCh := make(chan error, 3)
	go func() {
		_, err := g.PutIfAbsent(ctx, keys[0], strings.NewReader(string(body)))
		if errors.Is(err, ErrAlreadyExists) {
			checkCh <- nil
			return
		}
		checkCh <- fmt.Errorf("store: bucket does not enforce create-once (got %v)", err)
	}()
	go func() {
		wrongTag := "1"
		if gen, perr := strconv.ParseInt(tags[1], 10, 64); perr == nil {
			wrongTag = strconv.FormatInt(gen+1, 10)
		}
		_, err := g.CompareAndSwap(ctx, keys[1], wrongTag, strings.NewReader("nope"))
		if errors.Is(err, ErrPreconditionFailed) {
			checkCh <- nil
			return
		}
		checkCh <- fmt.Errorf("store: bucket does not enforce compare-and-swap (got %v)", err)
	}()
	go func() {
		_, err := g.CompareAndSwap(ctx, keys[2], tags[2], strings.NewReader("probe2"))
		if err != nil {
			checkCh <- fmt.Errorf("store: conditional replace failed: %w", err)
			return
		}
		checkCh <- nil
	}()
	var checkErr error
	for i := 0; i < 3; i++ {
		if err := <-checkCh; err != nil && checkErr == nil {
			checkErr = err
		}
	}
	if checkErr != nil {
		_ = cleanup()
		return checkErr
	}
	return cleanup()
}
