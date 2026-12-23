# 01 — Remote Store Interface (`pkg/store`)

`pkg/store` is the only package that touches remote storage (`file://` or `s3://`). Every higher layer—packs, indexes, manifests, snapshots, and refs—talks exclusively to `store.Store`.

---

## 1. Key Namespace

All keys are POSIX-style relative paths with forward slashes, no leading `/`, no `..`, and no trailing `/`.

```text
config.json                   # immutable repo format config (created at init)
packs/<blake3>.pack           # immutable chunk packs
indexes/<blake3>.idx          # immutable pack indexes (one written per push)
manifests/<blake3>.zst        # immutable Prolly manifest roots & leaves
snapshots/<blake3>.json       # immutable snapshot records
refs/branches/<name>          # mutable branch ref (CAS via CompareAndSwap)
refs/tags.pack                # one packed, zstd-compressed JSON map of all tags (CAS)
refs/tags/<name>              # legacy loose tag ref, read-only fallback (migrated on write)
```

Branch names may contain `/` (e.g., `refs/branches/exp/run-14`). Validate ref names to reject empty segments, `.`, `..`, whitespace, control characters, and leading/trailing `/`.

Tags are stored as a single mutable `refs/tags.pack` object: zstd-compressed JSON mapping tag names to their refs, updated with `CompareAndSwap` (first creation uses `PutIfAbsent`). Reading all tags is one `Get`; tag create/delete/push reads the whole map and CAS-writes it once (retrying on contention). Repositories written by older clients may still have loose `refs/tags/<name>` JSON objects; readers fall back to them only when `refs/tags.pack` is absent, and the first successful pack write merges those loose tags into the pack. The old loose objects are left in place (deleting N objects would add N round trips) and are ignored once the pack exists. The pack is authoritative: an old client writing loose tags afterwards is not overlaid. Until that first migration write, a single-tag read on a legacy repo must list and fetch all loose tag objects.

---

## 2. Go Interface & Error Sentinels

```go
package store

import (
    "context"
    "errors"
    "io"
    "time"
)

var (
    ErrNotFound           = errors.New("store: object not found")
    ErrAlreadyExists      = errors.New("store: object already exists")
    ErrPreconditionFailed = errors.New("store: etag mismatch")
    ErrInvalidKey         = errors.New("store: invalid key")
    // ErrNoBucket is split out because S3 reports a missing bucket as a 404,
    // indistinguishable from a missing key without reading the error code.
    ErrNoBucket           = errors.New("store: bucket does not exist")
)

type ObjectInfo struct {
    Key          string
    Size         int64
    ETag         string    // always normalized (unquoted)
    LastModified time.Time
}

type Store interface {
    // Get returns the full object body and its normalized ETag.
    // Returns ErrNotFound if key does not exist.
    Get(ctx context.Context, key string) (body io.ReadCloser, etag string, err error)

    // GetRange reads [offset, offset+length) bytes of an existing object.
    // Used to fetch individual chunks out of a pack without downloading the whole pack.
    // Returns ErrNotFound if key does not exist.
    GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)

    // PutIfAbsent creates key only if it does not already exist.
    // Returns ErrAlreadyExists if key already exists.
    // Callers writing immutable content-addressed objects (packs, indexes,
    // manifests, snapshots) MUST treat ErrAlreadyExists as idempotent success.
    // Callers creating a new branch or the initial packed tags object MUST surface ErrAlreadyExists.
    PutIfAbsent(ctx context.Context, key string, r io.Reader) (etag string, err error)

    // CompareAndSwap replaces key only if its current ETag equals expectedETag.
    // If expectedETag == "", behaves identically to PutIfAbsent.
    // Returns ErrPreconditionFailed if the current ETag does not match (or key is missing).
    CompareAndSwap(ctx context.Context, key string, expectedETag string, r io.Reader) (newETag string, err error)

    // List returns all objects whose key starts with prefix, sorted lexicographically by Key.
    List(ctx context.Context, prefix string) ([]ObjectInfo, error)

    // Delete removes key. Deleting a missing key returns nil (idempotent).
    Delete(ctx context.Context, key string) error
}
```

### ETag Normalization Rule

S3 returns ETags wrapped in literal double quotes (e.g. `"d41d8cd98f00b204e9800998ecf8427e"`). Both backends MUST:
- Strip surrounding `"` when returning ETags from `Get`, `PutIfAbsent`, `CompareAndSwap`, and `List`.
- When sending `If-Match` to S3, pass the ETag wrapped in quotes (`"` + etag + `"`).

---

## 3. LocalFS Backend (`pkg/store/localfs.go`)

URI forms: `file:///abs/path/to/remote` or a plain directory path.

- **Key validation:** Reject any key failing `fs.ValidPath(key)` (handles empty, leading `/`, `..`, `.`).
- **ETag calculation:** Compute lowercase hex BLAKE3-256 of the stored bytes. Return this as the ETag on `Get`, `PutIfAbsent`, `CompareAndSwap`, and `List`.
- **Atomic writes (`PutIfAbsent` & `CompareAndSwap`):**
  1. Acquire a file lock (`flock` / `LockFileEx` via `pkg/store/flock_*.go`, or per-key `.lock` file using `O_CREATE|O_EXCL` with retry/backoff) on `<root>/.locks/<blake3(key)>.lock` **for mutating operations**.
  2. For `PutIfAbsent`: `os.Stat` target; if exists, release lock and return `ErrAlreadyExists`.
  3. For `CompareAndSwap`: read current file and compute its ETag; if missing or ETag != `expectedETag`, release lock and return `ErrPreconditionFailed`.
  4. Write payload to a temp file in the same parent directory (`<dir>/.tmp-<rand>`), `Sync()`, `Close()`, and `os.Rename(tmp, target)`.
  5. Release and remove lock.
- **`GetRange`:** Open file, `Seek(offset, io.SeekStart)`, return a wrapper around `io.LimitReader(f, length)` whose `Close()` closes `f`.
- **`List`:** Walk `<root>`, skip `.locks/` and any `.tmp-*` temp files, collect entries matching `strings.HasPrefix(relKey, prefix)`, sort by `Key`.

---

## 4. S3 Backend (`pkg/store/s3.go`)

URI form: `s3://<bucket>/<optional-prefix>`.

- **SDK:** `github.com/aws/aws-sdk-go-v2/config` + `github.com/aws/aws-sdk-go-v2/service/s3`.
  - Load defaults via `config.LoadDefaultConfig(ctx)` so AWS profiles, `~/.aws/config`, AWS SSO, STS assume-role, and EC2/EKS instance roles work out of the box.
  - Support optional `FURL_S3_ENDPOINT` (or repo remote config) + `FURL_S3_PATH_STYLE=1` for R2, MinIO, and GCS S3-interop.
- **Prefix joining:** If URI has prefix `foo/bar`, map store key `packs/abc.pack` to S3 key `foo/bar/packs/abc.pack`. Strip `foo/bar/` from keys returned by `List`.
- **Conditional writes:**
  - `PutIfAbsent`: `PutObject` with `IfNoneMatch: aws.String("*")`. Map HTTP `412 Precondition Failed` (or S3 error code `PreconditionFailed`) to `ErrAlreadyExists`.
  - `CompareAndSwap`: if `expectedETag == ""` delegate to `PutIfAbsent`; otherwise `PutObject` with `IfMatch: aws.String("\"" + expectedETag + "\"")`. Map HTTP `412` / `PreconditionFailed` and `404` / `NoSuchKey` to `ErrPreconditionFailed`.
  - **Important for retries:** `PutObject` may need a seekable body for AWS SDK retries and checksums; buffer small objects (refs, snapshots, manifests, indexes) in `bytes.NewReader` and pass `*os.File` for pack files.
- **Range reads:** `GetRange` calls `GetObject` with `Range: aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))`. Validate `length > 0` (return empty reader for `length == 0`).
- **Pagination:** `List` MUST paginate through `s3.NewListObjectsV2Paginator` until all pages are consumed.
- **Capability probe (`ProbeConditionalWrites`):** During `furl init` against S3, write a probe key `.furl-probe-<rand>` with `PutIfAbsent`, confirm a second `PutIfAbsent` returns `ErrAlreadyExists`, confirm `CompareAndSwap` with a bogus ETag returns `ErrPreconditionFailed`, then `Delete` the probe key. Fail fast with a clear error if the S3-compatible endpoint does not support conditional writes.

---

## 5. Conformance Test Suite

Write a shared `RunStoreContractTests(t *testing.T, s store.Store)` helper in `pkg/store/store_test.go` that tests:
1. `Get` / `GetRange` on missing key returns `ErrNotFound`.
2. `PutIfAbsent` creates key, returns non-empty unquoted ETag; second `PutIfAbsent` returns `ErrAlreadyExists` without overwriting bytes.
3. `GetRange` reads exact byte slices from start, middle, and end of an object.
4. `CompareAndSwap` succeeds with matching ETag and returns a new ETag; fails with `ErrPreconditionFailed` using stale ETag **or on a missing key** (S3's wire answer is 404, the backend normalizes it).
5. Concurrent `CompareAndSwap` race: launch 16 goroutines racing to CAS the same key from the same ETag; assert **exactly 1** succeeds and 15 get `ErrPreconditionFailed`.
6. `List` returns sorted keys filtered by prefix and excludes deleted keys.
7. `Delete` is idempotent.

Run this suite against **both** backends. The local one uses `localfs`; the remote one uses a real S3 server — RustFS in Docker via `internal/s3test` — so conditional writes, ETag quoting, pagination, and read-after-write are exercised on the wire rather than against an in-code mock. Tests skip cleanly when Docker or the image is absent (`docker pull rustfs/rustfs:1.0.3`). A stub server is used only for the negative case: proving `ProbeConditionalWrites` rejects an endpoint that ignores preconditions.

---

## 6. GCS Backend (`pkg/store/gcs.go`)

URI form: `gs://<bucket>/<optional-prefix>`. Credentials come from Application
Default Credentials; `FURL_GCS_ENDPOINT` targets a local emulator and disables
authentication.

GCS is a **separate backend, not an S3-interop endpoint**. The GCS XML/S3
interoperability API does not honour `If-Match` / `If-None-Match` on `PUT`;
GCS exposes the same primitive as generation preconditions. The mapping is:

| Store operation | GCS mechanism |
|---|---|
| `PutIfAbsent` | `DoesNotExist` → `ifGenerationMatch=0`; a conflict is `412` |
| `CompareAndSwap` | `GenerationMatch` → `ifGenerationMatch=<generation>` |
| ETag | object **generation** (decimal), not the GCS ETag |

Generation numbers are monotonic and identical across the JSON and XML APIs,
which makes them a stronger CAS token than ETags, which are not consistent
across APIs.

- **Missing bucket:** `Bucket.Attrs` is checked once per store instance and
  surfaced as `ErrNoBucket` with the bucket name, because a 404 alone cannot
  distinguish a missing bucket from a missing object.
- **Missing key on CAS:** GCS answers `404` where a stale generation answers
  `412`. Both are normalized to `ErrPreconditionFailed`, matching the S3 and
  local backends.
- **`GetRange`:** `Object.NewRangeReader(offset, length)`; a zero length
  returns an empty reader without a request.
- **`ProbeConditionalWrites`:** creates a probe object once, asserts a second
  create fails, asserts a bogus generation fails, then deletes it. `Clone`
  calls this through the `store.ConditionalProber` interface, so any backend
  that relies on preconditions is validated before it is trusted.
