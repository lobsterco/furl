// Package store defines the minimal object-storage contract that every
// higher layer of furl (chunks, manifests, snapshots, refs) talks to.
//
// Two backends implement it: LocalFS (a plain directory) and S3.
package store

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
)

// Sentinel errors. Backends must map their native failures onto these so
// callers can branch on storage semantics rather than on provider details.
var (
	// ErrNotFound means the requested key does not exist.
	ErrNotFound = errors.New("store: object not found")
	// ErrAlreadyExists means PutIfAbsent lost the race (or the key was present).
	ErrAlreadyExists = errors.New("store: object already exists")
	// ErrPreconditionFailed means CompareAndSwap observed a different ETag.
	ErrPreconditionFailed = errors.New("store: etag mismatch")
	// ErrInvalidKey means the key or ref name violates the namespace rules.
	ErrInvalidKey = errors.New("store: invalid key")
	// ErrNoBucket means the configured bucket does not exist. The S3 wire
	// answer is 404 NoSuchBucket, which is otherwise indistinguishable from a
	// missing key, so it gets its own sentinel and a readable message.
	ErrNoBucket = errors.New("store: bucket does not exist")
	// ErrPermissionDenied means the credentials cannot access the bucket or
	// object (HTTP 403 / AccessDenied). Bucket-scoped R2/IAM tokens also return
	// 403 when pointed at a non-existent bucket outside their scope.
	ErrPermissionDenied = errors.New("store: access denied")
)

// ObjectInfo describes one stored object.
type ObjectInfo struct {
	Key          string
	Size         int64
	ETag         string
	LastModified time.Time
}

// Store is the whole remote contract.
//
// ETags are opaque, non-empty, and normalized: never wrapped in quotes, even
// for S3 where the wire value is quoted.
type Store interface {
	// Get returns the object body and its ETag.
	Get(ctx context.Context, key string) (body io.ReadCloser, etag string, err error)

	// GetRange returns bytes [offset, offset+length) of an existing object.
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)

	// PutIfAbsent creates key only if it is absent.
	PutIfAbsent(ctx context.Context, key string, r io.Reader) (etag string, err error)

	// CompareAndSwap replaces key only when its current ETag equals
	// expectedETag. An empty expectedETag behaves like PutIfAbsent.
	//
	// A missing key is reported as ErrPreconditionFailed, not ErrNotFound:
	// S3's wire answer for If-Match against an absent key is 404, but every
	// caller only needs to know the swap did not happen, and both backends
	// must report the same sentinel.
	CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (newETag string, err error)

	// List returns objects whose key begins with prefix, sorted by Key.
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)

	// ListAfter returns objects whose key begins with prefix and is strictly
	// lexicographically greater than startAfter, sorted by Key. Uses native
	// cursor listing on S3 (StartAfter) and GCS (StartOffset).
	ListAfter(ctx context.Context, prefix, startAfter string) ([]ObjectInfo, error)

	// Delete removes key. Deleting a missing key succeeds.
	Delete(ctx context.Context, key string) error
}

// ConditionalProber is implemented by backends whose concurrency guarantee
// depends on conditional writes. Clone calls it once and fails fast when the
// bucket does not actually enforce preconditions.
type ConditionalProber interface {
	ProbeConditionalWrites(ctx context.Context) error
}

// ConditionalProbeSkipper reports whether a backend's conditional-write
// semantics are guaranteed by the provider itself (e.g. AWS S3, R2, native
// GCS), letting clone skip the probe round trips. Custom S3-compatible
// endpoints keep probing because emulators/older servers may ignore
// If-None-Match/If-Match.
type ConditionalProbeSkipper interface {
	SkipConditionalWriteProbe() bool
}

// PushPreflighter is optionally implemented by control-plane remotes (such as
// furl Hub) to reject disallowed pushes (e.g. protected branches, missing
// signatures, read-only repos) in a single fast round-trip before uploading
// packs or listing remote objects.
type PushPreflighter interface {
	PreflightPush(ctx context.Context, branch string, signed bool) error
}

// PutPrefetcher is an optional capability implemented by stores (such as
// Hub) that can batch-presign upcoming immutable PutIfAbsent keys in one RTT.
type PutPrefetcher interface {
	PrefetchPutURLs(ctx context.Context, keys []string) error
}

// AsPutPrefetcher unwraps wrapper stores (such as RetryStore) to locate an
// underlying PutPrefetcher implementation, returning nil when unsupported.
func AsPutPrefetcher(s Store) PutPrefetcher {
	for s != nil {
		if p, ok := s.(PutPrefetcher); ok {
			return p
		}
		u, ok := s.(interface{ Unwrap() Store })
		if !ok {
			return nil
		}
		s = u.Unwrap()
	}
	return nil
}

// GetPrefetcher is an optional capability implemented by stores (such as
// Hub) that can batch-presign upcoming Get/GetRange keys in a single
// control-plane round-trip instead of signing one key at a time.
type GetPrefetcher interface {
	PrefetchGetURLs(ctx context.Context, keys []string) error
}

// AsGetPrefetcher unwraps wrapper stores (such as RetryStore) to locate an
// underlying GetPrefetcher implementation, returning nil when unsupported.
func AsGetPrefetcher(s Store) GetPrefetcher {
	for s != nil {
		if p, ok := s.(GetPrefetcher); ok {
			return p
		}
		u, ok := s.(interface{ Unwrap() Store })
		if !ok {
			return nil
		}
		s = u.Unwrap()
	}
	return nil
}

// BulkPrefetcher is optionally implemented by metadata stores that pack
// logical objects and can coalesce nearby pack ranges for a batch of logical
// keys (for example a manifest tree walk: internal pages, leaves, sidecars,
// and recipes). Prefetching is advisory: subsequent Get calls must still work
// if prefetch is skipped or fails.
type BulkPrefetcher interface {
	PrefetchObjects(ctx context.Context, keys []string) error
}

// ObjectCodec describes how a logical metadata object's canonical plaintext
// bytes are framed (compressed) for loose storage.
type ObjectCodec uint8

const (
	// CodecRaw stores canonical plaintext bytes unchanged.
	CodecRaw ObjectCodec = iota
	// CodecZstd stores canonical plaintext bytes zstd-compressed.
	CodecZstd
)

// PlainObject is a logical metadata object supplied as canonical plaintext,
// plus the codec/sealing metadata that loose-object storage would apply.
// AAD is empty for unsealed objects; when non-empty the object is sealed with
// the repository cipher (DomainMeta) using AAD when writing wire bytes.
type PlainObject struct {
	Key   string
	Plain []byte
	Codec ObjectCodec
	AAD   string
}

// PlainObjectWriter is optionally implemented by metadata stores that pack
// logical metadata and can encode canonical plaintext directly instead of
// accepting already-compressed/sealed wire bytes.
type PlainObjectWriter interface {
	PutPlainObject(ctx context.Context, obj PlainObject) (etag string, err error)
}

// PlainObjectSource is optionally implemented by metadata stores that can
// export a logical metadata object as canonical plaintext plus codec/AAD
// metadata for a metadata-preserving copy.
type PlainObjectSource interface {
	GetPlainObject(ctx context.Context, key string) (PlainObject, bool, error)
}

// PlainObjectReader is optionally implemented by metadata stores that can
// return canonical plaintext bytes for a logical key. cipher is the caller's
// repository cipher; ok is false when the object is not available as plaintext
// under that cipher (the caller should fall back to Get plus its own
// decryption/decompression, which preserves cipher separation).
type PlainObjectReader interface {
	GetPlain(ctx context.Context, key string, cipher *furlcrypto.Cipher) (plain []byte, ok bool, err error)
}

// PageLister is an optional capability implemented by stores that can
// return one bounded lexicographical page of objects starting strictly
// after startAfter without scanning the rest of the bucket.
type PageLister interface {
	ListPage(ctx context.Context, prefix, startAfter string, limit int) (items []ObjectInfo, truncated bool, err error)
}

// AsPageLister unwraps wrapper stores (such as RetryStore) to locate an
// underlying PageLister implementation, returning nil when unsupported.
func AsPageLister(s Store) PageLister {
	for s != nil {
		if p, ok := s.(PageLister); ok {
			return p
		}
		u, ok := s.(interface{ Unwrap() Store })
		if !ok {
			return nil
		}
		s = u.Unwrap()
	}
	return nil
}

// PreflightPush runs a remote push preflight check when supported by s.
func PreflightPush(ctx context.Context, s Store, branch string, signed bool) error {
	for cur := s; cur != nil; {
		if pf, ok := cur.(PushPreflighter); ok {
			return pf.PreflightPush(ctx, branch, signed)
		}
		u, ok := cur.(interface{ Unwrap() Store })
		if !ok {
			return nil
		}
		cur = u.Unwrap()
	}
	return nil
}

// PresignedRequest describes a short-lived direct-to-object-storage HTTP
// request minted by a backend that supports presigning (S3 / R2).
type PresignedRequest struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Presigner is implemented by object-storage backends that can mint
// direct-to-bucket presigned URLs so clients transfer packs without proxying
// through an intermediate server.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error)
	PresignPutIfAbsent(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error)
}

// SubStorer derives a prefix-isolated child Store reusing the parent's
// underlying client and credentials.
type SubStorer interface {
	Sub(prefix string) (Store, error)
}

// AsPresigner unwraps wrapper stores (such as RetryStore) to locate an
// underlying Presigner implementation.
func AsPresigner(s Store) (Presigner, bool) {
	for s != nil {
		if p, ok := s.(Presigner); ok {
			return p, true
		}
		u, ok := s.(interface{ Unwrap() Store })
		if !ok {
			return nil, false
		}
		s = u.Unwrap()
	}
	return nil, false
}

// SubStore derives a prefix-isolated child store from s.
func SubStore(s Store, prefix string) (Store, error) {
	if err := ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	for cur := s; cur != nil; {
		if ss, ok := cur.(SubStorer); ok {
			return ss.Sub(prefix)
		}
		u, ok := cur.(interface{ Unwrap() Store })
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	return nil, errors.New("store: backend does not support prefix sub-stores")
}

// ValidateKey enforces the shared key namespace: POSIX-style relative paths,
// no empty or dot segments, no backslashes, no control characters.
func ValidateKey(key string) error {
	if key == "" {
		return ErrInvalidKey
	}
	if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return ErrInvalidKey
	}
	if strings.ContainsRune(key, '\\') {
		return ErrInvalidKey
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return ErrInvalidKey
		}
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ErrInvalidKey
		}
	}
	return nil
}

// ValidateKeyPrefix allows the empty string and a trailing slash, and applies
// the same segment rules as ValidateKey to everything before it.
func ValidateKeyPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if strings.HasPrefix(prefix, "/") || strings.ContainsRune(prefix, '\\') {
		return ErrInvalidKey
	}
	for _, r := range prefix {
		if r < 0x20 || r == 0x7f {
			return ErrInvalidKey
		}
	}
	for _, seg := range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ErrInvalidKey
		}
	}
	return nil
}

// ValidateRefName enforces branch and tag naming: one or more non-empty
// segments separated by '/', none of which is '.' or '..', with no
// whitespace, control characters, or leading/trailing slash.
func ValidateRefName(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return ErrInvalidKey
	}
	if strings.ContainsRune(name, '\\') {
		return ErrInvalidKey
	}
	for _, r := range name {
		if r <= ' ' || r == 0x7f {
			return ErrInvalidKey
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ErrInvalidKey
		}
	}
	return nil
}
