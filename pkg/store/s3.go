package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// S3 is a Store backed by an S3-compatible bucket prefix.
type S3 struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
	prefix  string
	// knownConditional is true for provider-guaranteed conditional writes
	// (AWS S3 default endpoint, Cloudflare R2) where clone can skip probing.
	knownConditional bool
}

// NewS3 builds an S3 store from a URI of the form s3://bucket/optional/prefix.
//
// Credentials come from the standard AWS chain (profiles, SSO, STS,
// instance/pod roles). Set FURL_S3_ENDPOINT and FURL_S3_PATH_STYLE to target
// R2, MinIO, or GCS interop endpoints.
func NewS3(ctx context.Context, uri string, endpoint string, pathStyle bool) (*S3, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("store: parse s3 uri: %w", err)
	}
	if u.Scheme != "s3" {
		return nil, fmt.Errorf("store: expected s3:// uri, got %q", uri)
	}
	bucket := u.Host
	if bucket == "" {
		return nil, fmt.Errorf("store: s3 uri missing bucket")
	}
	prefix := strings.Trim(u.Path, "/")

	opts := []func(*config.LoadOptions) error{}
	if strings.Contains(endpoint, ".r2.cloudflarestorage.com") {
		if r2Opts := r2LoadOptions(); len(r2Opts) > 0 {
			opts = append(opts, r2Opts...)
		}
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("store: load aws config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			// Non-AWS S3-compatible endpoints (Cloudflare R2, Backblaze B2,
			// RustFS) reject or omit the SDK v2 default CRC32 checksum headers.
			// furl already verifies every chunk's BLAKE3-256 digest on read.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
		o.UsePathStyle = pathStyle
	})
	customEndpointEnv := strings.TrimSpace(os.Getenv("AWS_ENDPOINT_URL")) != "" ||
		strings.TrimSpace(os.Getenv("AWS_ENDPOINT_URL_S3")) != ""
	if cfg.BaseEndpoint != nil && strings.TrimSpace(*cfg.BaseEndpoint) != "" {
		customEndpointEnv = true
	}
	return &S3{
		client:           client,
		presign:          s3.NewPresignClient(client),
		bucket:           bucket,
		prefix:           prefix,
		knownConditional: strings.TrimSpace(endpoint) == "" && !customEndpointEnv,
	}, nil
}

// NewR2 builds a Cloudflare R2 store from an r2://bucket/optional/prefix URI.
//
// Endpoint resolution order: explicit endpoint arg -> R2_ENDPOINT ->
// https://<R2_ACCOUNT_ID|CLOUDFLARE_ACCOUNT_ID>.r2.cloudflarestorage.com.
// Credentials prefer R2_ACCESS_KEY_ID / R2_SECRET_ACCESS_KEY (so AWS_* vars
// for real AWS are never clobbered), falling back to the default AWS chain.
func NewR2(ctx context.Context, uri, endpoint string) (*S3, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("store: parse r2 uri: %w", err)
	}
	if u.Scheme != "r2" {
		return nil, fmt.Errorf("store: expected r2:// uri, got %q", uri)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("store: r2 uri missing bucket")
	}

	ep := normalizeR2Endpoint(endpoint, u.Host)
	if ep == "" {
		ep = normalizeR2Endpoint(os.Getenv("R2_ENDPOINT"), u.Host)
	}
	if ep == "" {
		acct := strings.Trim(os.Getenv("R2_ACCOUNT_ID"), " \t\r\n\v\f")
		if acct == "" {
			acct = strings.Trim(os.Getenv("CLOUDFLARE_ACCOUNT_ID"), " \t\r\n\v\f")
		}
		if acct == "" {
			return nil, fmt.Errorf("store: r2 requires R2_ENDPOINT, R2_ACCOUNT_ID, or --endpoint")
		}
		ep = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", acct)
	}

	opts := []func(*config.LoadOptions) error{config.WithRegion("auto")}
	if ak, sk := r2StaticCreds(); ak != "" && sk != "" {
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(ak, sk, "")))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("store: load r2 config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(ep)
		o.UsePathStyle = true
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	return &S3{
		client:           client,
		presign:          s3.NewPresignClient(client),
		bucket:           u.Host,
		prefix:           strings.Trim(u.Path, "/"),
		knownConditional: true,
	}, nil
}

// normalizeR2Endpoint trims whitespace/trailing slashes and strips a redundant
// `/<bucket>` suffix when a user copies Cloudflare's bucket-specific S3 URL
// into R2_ENDPOINT.
func normalizeR2Endpoint(raw, bucket string) string {
	ep := strings.TrimRight(strings.Trim(raw, " \t\r\n\v\f"), "/")
	if ep == "" {
		return ""
	}
	if u, err := url.Parse(ep); err == nil && bucket != "" && strings.Trim(u.Path, "/") == bucket {
		u.Path = ""
		return strings.TrimRight(u.String(), "/")
	}
	return ep
}

func r2StaticCreds() (string, string) {
	ak := strings.Trim(os.Getenv("R2_ACCESS_KEY_ID"), " \t\r\n\v\f")
	sk := strings.Trim(os.Getenv("R2_SECRET_ACCESS_KEY"), " \t\r\n\v\f")
	return ak, sk
}

func r2LoadOptions() []func(*config.LoadOptions) error {
	var opts []func(*config.LoadOptions) error
	if ak, sk := r2StaticCreds(); ak != "" && sk != "" {
		opts = append(opts,
			config.WithRegion("auto"),
			config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(ak, sk, "")),
		)
	} else if os.Getenv("AWS_REGION") == "" && os.Getenv("AWS_DEFAULT_REGION") == "" {
		opts = append(opts, config.WithRegion("auto"))
	}
	return opts
}

// SkipConditionalWriteProbe reports whether this endpoint is a provider whose
// conditional-write semantics are guaranteed (AWS S3 default endpoint, R2).
func (s *S3) SkipConditionalWriteProbe() bool { return s.knownConditional }

func (s *S3) key(k string) string {
	if s.prefix == "" {
		return k
	}
	return s.prefix + "/" + k
}

func (s *S3) trim(k string) string {
	if s.prefix == "" {
		return k
	}
	return strings.TrimPrefix(k, s.prefix+"/")
}

// Bucket returns the S3/R2 bucket name backing this store.
func (s *S3) Bucket() string { return s.bucket }

// Sub derives a child S3 store scoped to an additional key prefix while
// sharing the parent's S3 and presign clients.
func (s *S3) Sub(prefix string) (Store, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	clean := strings.Trim(prefix, "/")
	if clean == "" {
		return s, nil
	}
	next := clean
	if s.prefix != "" {
		next = s.prefix + "/" + clean
	}
	return &S3{
		client:           s.client,
		presign:          s.presign,
		bucket:           s.bucket,
		prefix:           next,
		knownConditional: s.knownConditional,
	}, nil
}

// PresignGet mints a short-lived presigned GET URL directly against S3/R2.
func (s *S3) PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error) {
	if err := ValidateKey(key); err != nil {
		return PresignedRequest{}, err
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	ps := s.presign
	if ps == nil {
		ps = s3.NewPresignClient(s.client)
	}
	req, err := ps.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.key(key)),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedRequest{}, err
	}
	return presignedFromAWS(req.URL, req.Method, req.SignedHeader), nil
}

// PresignPutIfAbsent mints a short-lived create-only presigned PUT URL directly
// against S3/R2 (signing If-None-Match: * so existing immutable objects cannot
// be overwritten).
func (s *S3) PresignPutIfAbsent(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error) {
	if err := ValidateKey(key); err != nil {
		return PresignedRequest{}, err
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	ps := s.presign
	if ps == nil {
		ps = s3.NewPresignClient(s.client)
	}
	req, err := ps.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(s.key(key)),
		IfNoneMatch: aws.String("*"),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedRequest{}, err
	}
	return presignedFromAWS(req.URL, req.Method, req.SignedHeader), nil
}

func presignedFromAWS(rawURL, method string, signedHeader map[string][]string) PresignedRequest {
	hdrs := make(map[string]string, len(signedHeader))
	for k, vals := range signedHeader {
		// Host is derived automatically by net/http from the URL; copying it
		// verbatim is harmless or redundant so skip it.
		if strings.EqualFold(k, "Host") {
			continue
		}
		if len(vals) > 0 {
			hdrs[k] = strings.Join(vals, ",")
		}
	}
	return PresignedRequest{
		URL:     rawURL,
		Method:  method,
		Headers: hdrs,
	}
}

// wrapBucket names the bucket on bucket-level failures so the message tells
// the user what to fix instead of an opaque wire error.
func (s *S3) wrapBucket(err error) error {
	if errors.Is(err, ErrNoBucket) {
		return fmt.Errorf("%w: %s", ErrNoBucket, s.bucket)
	}
	if errors.Is(err, ErrPermissionDenied) {
		return fmt.Errorf("%w: %s", ErrPermissionDenied, s.bucket)
	}
	return err
}

func normalizeETag(tag *string) string {
	if tag == nil {
		return ""
	}
	return strings.Trim(*tag, `"`)
}

func quoteETag(tag string) string { return `"` + tag + `"` }

// mapGetError maps read failures.
func mapGetError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchBucket":
			return ErrNoBucket
		case "AccessDenied":
			return ErrPermissionDenied
		case "NoSuchKey", "NotFound":
			return ErrNotFound
		}
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case 403:
			return ErrPermissionDenied
		case 404:
			return ErrNotFound
		}
	}
	return err
}

func mapConditionalError(err error) error {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchBucket":
			return ErrNoBucket
		case "AccessDenied":
			return ErrPermissionDenied
		case "PreconditionFailed", "ConditionalRequestConflict":
			return ErrPreconditionFailed
		}
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.HTTPStatusCode() {
		case 403:
			return ErrPermissionDenied
		case 412:
			return ErrPreconditionFailed
		case 404:
			return ErrNotFound
		}
	}
	return err
}

func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := ValidateKey(key); err != nil {
		return nil, "", err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.key(key)),
	})
	if err != nil {
		return nil, "", s.wrapBucket(mapGetError(err))
	}
	return out.Body, normalizeETag(out.ETag), nil
}

func (s *S3) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if length < 0 || offset < 0 {
		return nil, fmt.Errorf("store: negative range")
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.key(key)),
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)),
	})
	if err != nil {
		return nil, s.wrapBucket(mapGetError(err))
	}
	return out.Body, nil
}

func (s *S3) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	body, cleanup, err := seekableBody(r)
	if err != nil {
		return "", err
	}
	defer cleanup()
	out, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(s.key(key)),
		Body:        body,
		IfNoneMatch: aws.String("*"),
	})
	if err != nil {
		err = s.wrapBucket(mapConditionalError(err))
		if errors.Is(err, ErrPreconditionFailed) {
			return "", ErrAlreadyExists
		}
		return "", err
	}
	return normalizeETag(out.ETag), nil
}

func (s *S3) CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	if expectedETag == "" {
		return s.PutIfAbsent(ctx, key, r)
	}
	body, cleanup, err := seekableBody(r)
	if err != nil {
		return "", err
	}
	defer cleanup()
	out, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:  aws.String(s.bucket),
		Key:     aws.String(s.key(key)),
		Body:    body,
		IfMatch: aws.String(quoteETag(expectedETag)),
	})
	if err != nil {
		err = s.wrapBucket(mapConditionalError(err))
		// S3 answers If-Match against a missing key with 404 NoSuchKey while a
		// stale ETag gets 412. Both mean "the swap did not happen", and the
		// local backend reports the same single sentinel, so normalize here.
		if errors.Is(err, ErrNotFound) {
			return "", ErrPreconditionFailed
		}
		return "", err
	}
	return normalizeETag(out.ETag), nil
}

// seekableBody guarantees PutObject gets a rewindable body. The AWS SDK
// computes a header checksum by default and refuses an unseekable stream over
// plain HTTP (so a local MinIO or R2 endpoint would fail without TLS). Pack
// uploads already pass bytes.Reader or *os.File; this covers the rest, such as
// object copies whose source is a response body.
func seekableBody(r io.Reader) (io.Reader, func(), error) {
	if _, ok := r.(io.ReadSeeker); ok {
		return r, func() {}, nil
	}
	tmp, err := os.CreateTemp("", "furl-s3-body-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
	if _, err := io.Copy(tmp, r); err != nil {
		cleanup()
		return nil, nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, err
	}
	return tmp, cleanup, nil
}

func (s *S3) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	return s.ListAfter(ctx, prefix, "")
}

func (s *S3) ListAfter(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucket),
		Prefix: aws.String(s.key(prefix)),
	}
	if startAfter != "" {
		input.StartAfter = aws.String(s.key(startAfter))
	}
	var out []ObjectInfo
	paginator := s3.NewListObjectsV2Paginator(s.client, input)
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, s.wrapBucket(mapGetError(err))
		}
		for _, obj := range page.Contents {
			key := s.trim(aws.ToString(obj.Key))
			if key == "" || !strings.HasPrefix(key, prefix) {
				continue
			}
			if startAfter != "" && key <= startAfter {
				continue
			}
			out = append(out, ObjectInfo{
				Key:          key,
				Size:         aws.ToInt64(obj.Size),
				ETag:         normalizeETag(obj.ETag),
				LastModified: aws.ToTime(obj.LastModified),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// ListPage returns one bounded lexicographical page starting strictly after
// startAfter using at most O(limit) objects per request instead of draining
// the rest of the bucket.
func (s *S3) ListPage(ctx context.Context, prefix, startAfter string, limit int) ([]ObjectInfo, bool, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, false, err
	}
	if limit <= 0 {
		return nil, false, nil
	}
	startAfterKey := ""
	if startAfter != "" {
		startAfterKey = s.key(startAfter)
	}
	var token *string
	out := make([]ObjectInfo, 0, limit)
	for {
		remaining := limit - len(out) + 1
		maxKeys := remaining
		if maxKeys > 1000 {
			maxKeys = 1000
		}
		input := &s3.ListObjectsV2Input{
			Bucket:  aws.String(s.bucket),
			Prefix:  aws.String(s.key(prefix)),
			MaxKeys: aws.Int32(int32(maxKeys)),
		}
		if token != nil {
			input.ContinuationToken = token
		} else if startAfterKey != "" {
			input.StartAfter = aws.String(startAfterKey)
		}
		page, err := s.client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, false, s.wrapBucket(mapGetError(err))
		}
		truncated := false
		for _, obj := range page.Contents {
			key := s.trim(aws.ToString(obj.Key))
			if key == "" || !strings.HasPrefix(key, prefix) {
				continue
			}
			if startAfter != "" && key <= startAfter {
				continue
			}
			out = append(out, ObjectInfo{
				Key:          key,
				Size:         aws.ToInt64(obj.Size),
				ETag:         normalizeETag(obj.ETag),
				LastModified: aws.ToTime(obj.LastModified),
			})
			if len(out) > limit {
				truncated = true
				break
			}
		}
		if truncated {
			return out[:limit], true, nil
		}
		if !aws.ToBool(page.IsTruncated) {
			return out, false, nil
		}
		if tok := aws.ToString(page.NextContinuationToken); tok != "" {
			token = aws.String(tok)
			continue
		}
		if len(page.Contents) == 0 {
			return out, false, nil
		}
		startAfterKey = aws.ToString(page.Contents[len(page.Contents)-1].Key)
		token = nil
	}
}

func (s *S3) Delete(ctx context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.key(key)),
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// ProbeConditionalWrites verifies the endpoint implements If-None-Match and
// If-Match preconditions. The checks run as parallel waves across independent
// probe keys to keep clone startup round trips low on high-latency remotes.
func (s *S3) ProbeConditionalWrites(ctx context.Context) error {
	keys := []string{".furl-probe-1", ".furl-probe-2", ".furl-probe-3"}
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
			tag, err := s.PutIfAbsent(ctx, key, bytes.NewReader(body))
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
			go func() { delCh <- s.Delete(ctx, key) }()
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
		return fmt.Errorf("store: conditional write probe (if-none-match): %w", createErr)
	}

	checkCh := make(chan error, 3)
	go func() {
		_, err := s.PutIfAbsent(ctx, keys[0], bytes.NewReader(body))
		if errors.Is(err, ErrAlreadyExists) {
			checkCh <- nil
			return
		}
		checkCh <- fmt.Errorf("store: endpoint does not honour If-None-Match (got %v)", err)
	}()
	go func() {
		_, err := s.CompareAndSwap(ctx, keys[1], "definitely-not-the-etag", bytes.NewReader(body))
		if errors.Is(err, ErrPreconditionFailed) {
			checkCh <- nil
			return
		}
		checkCh <- fmt.Errorf("store: endpoint does not honour If-Match (got %v)", err)
	}()
	go func() {
		_, err := s.CompareAndSwap(ctx, keys[2], tags[2], bytes.NewReader([]byte("probe2")))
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
	if err := cleanup(); err != nil {
		return err
	}
	return nil
}
