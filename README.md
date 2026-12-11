# furl

Zero-server, S3-native version control and workspace snapshot engine written in Go, with unified parallel branches, first-class sparse views, and a pluggable semantic diff framework.

> **Status:** Early release (`v0.1.0-dev`) working end to end on `file://`, `s3://`, `r2://`, and native `gs://` stores.

## Try it

```sh
# Install the binary onto your PATH (rebuild after every change).
GOBIN="$HOME/.local/bin" CGO_ENABLED=0 mise exec -- go install ./cmd/furl
which furl && furl version

# Optional: enable `furl cd <branch>` and `furl branch cd <branch>` in your shell (~/.zshrc or ~/.bashrc)
eval "$(furl shell-init zsh)"

mkdir demo && cd demo
furl init                          # or: furl init r2://my-bucket/proj --encrypt
echo 'print(1)' > train.py
furl commit "first" -k lr=3e-4     # positional message (-m still works as alias)
furl log
furl ls                            # directory listing with [local]/[remote]/[mixed] tags & sizes (-R recursive)
furl tree                          # Unix tree view with [local] / [remote] tags
furl diff                          # semantic diff: text, ipynb, csv, parquet, sqlite, images (--web opens browser)
furl restore train.py              # discard local edits back to HEAD (or --from <ref> to cherry-pick)
furl cd -n exp-1                   # fork exp-1 from HEAD and jump into it (uses default.view if present)
furl merge main --incoming         # pull non-overlapping changes + link parent for next commit
furl commit "reconcile main"       # codifies linked parent(s) cleanly
```

`go install ./cmd/furl` writes one self-contained binary (no runtime deps, no
CGo). Set `GOBIN` to any directory on `PATH`; `$HOME/.local/bin` is the default
used above. For an S3-compatible endpoint other than AWS, add
`--endpoint http://localhost:9000 --path-style` to `init`/`clone`, or set
`FURL_S3_ENDPOINT` / `FURL_S3_PATH_STYLE=1`.

## What works today

- **Content-addressed storage on S3 or a local directory** — FastCDC chunking, BLAKE3, zstd, 8 MiB immutable packs, `.idx` pack indexes, and S3 conditional writes (`If-None-Match` / `If-Match`) for atomic refs with zero servers.
- **Two-level Prolly manifest** — one inlined object for small repos, content-defined leaf pages for large ones, so diff skips untouched pages and prefix queries prune ranges.
- **No staging area (with selective commits + local ignore)** — `furl commit "<msg>"` captures the working tree directly; pass paths (`furl commit "<msg>" src/a.py`) to commit only selected files while leaving other edits uncommitted; personal scratch rules live in untracked `.furl/ignore` alongside shared `.furlignore`.
- **Integrity check & grace-window GC** — `furl check` verifies reachability (`--deep` re-hashes every reachable chunk's BLAKE3 digest; `--remote` checks the bucket); `furl clean` clears `.furl/cache/` (`--cache`) or deletes unreferenced snapshots/manifests/packs older than the 24h safety grace window (`--dry-run`, `--older-than`, `--remote`).
- **Optional envelope encryption at rest (`age` + SSH keys)** — `furl init --encrypt` derives domain-separated subkeys via BLAKE3 `DeriveKey` (keyed BLAKE3 chunk IDs preserving intra-repo dedup + XChaCha20-Poly1305 with fresh 24-byte nonces and AAD binding across chunks, footers, indexes, manifests, snapshots, and events). Manage recipients in ~50 ms with `furl key gen|add|ls|rm` using `age1…` (SOPS-compatible) or existing SSH keys (`~/.ssh/id_ed25519`).
- **Watermarked push event stream (`furl watch`)** — every `furl push` appends an immutable UTC-ordered `events/<ts>_<rand>.json` record; `furl watch` polls via native cursor listing (`StartAfter` on S3/R2, `StartOffset` on GCS) with a 30s clock-skew lookback window and persisted dedup cursor (`--once`, `--json`, `--cursor`).
- **Unified branches and parallel workspaces** — `furl branch fork` creates a branch and a CoW folder (`clonefile` / `FICLONE`), enforcing **1 branch = at most 1 checkout directory**; `furl cd <branch>` (or `furl cd -n <new>`) jumps straight into any branch (lazily pulling remote-only branches via `furl shell-init`); `furl branch switch` supports in-place single-folder workflows (and detached snapshot inspection).
- **Stateless `furl merge`** — computes the common ancestor, reports incoming changes and conflicts (with clean `base`/`theirs` copies under `.furl/merge/` and `--json` for AI), copies `--incoming`, specific paths, or `--all`, and links the ref so your next `furl commit "<msg>"` records provenance cleanly without `<<<<<<<` markers or merge state lock-in.
- **First-class sparse views & local/remote file controls** — versioned `.furl/views/*.view` files (including optional `.furl/views/default.view` applied automatically by `clone`/`fork`/`cd` unless `--full` is passed), `furl ls` and `furl tree` with `[local]`/`[remote]` tags, `furl fetch` / `furl evict` for local disk hydration, and `furl rm` for deleting either `[local]` or `[remote]` files (zero-download deletion). Unmaterialized paths are carried forward untouched, and collisions are refused rather than silently clobbered.
- **Pluggable semantic diff** — built-in `text`, `ipynb`, `csv`, `parquet`, `sqlite`, `image`, and `binary` adapters, external `furl-diff-<ext>` executables speaking one `v1` JSON schema, and terminal / `--json` / `--web` renderers.
- **Remote lifecycle** — `push` copies only immutable objects then CAS-updates the remote ref; `clone` and `pull` read through to the remote and materialize only what the view needs; divergence is rejected with a clear error.

## Documents

- [`DESIGN.md`](DESIGN.md) — architecture, principles, CLI surface, and implementation notes
- [`ROADMAP.md`](ROADMAP.md) — the ordered build plan this prototype followed, plus post-spike follow-ups
- [`AGENTS.md`](AGENTS.md) — implementation contract, toolchain rules, required checks, and traps
- `docs/` — detailed subsystem specs (wire formats, schemas, DDL, invariants):
  - [`docs/01-store.md`](docs/01-store.md) — `Store` interface, `localfs` CAS, and S3 conditional writes
  - [`docs/02-chunks-and-packs.md`](docs/02-chunks-and-packs.md) — FastCDC, BLAKE3, `.pack` binary format, `.idx` codec
  - [`docs/03-manifest-and-snapshots.md`](docs/03-manifest-and-snapshots.md) — canonical JSON, `.furlignore`, 2-level Prolly manifest, snapshots & refs
  - [`docs/04-workspace-and-state.md`](docs/04-workspace-and-state.md) — `.furl/` layout, local SQLite DDL, LRU cache, CoW reflinks, unified branches
  - [`docs/05-views-and-sparse.md`](docs/05-views-and-sparse.md) — `.furl/views/*.view` syntax, `unfurl`/`shed`, sparse-snapshot invariant
  - [`docs/06-diff-protocol.md`](docs/06-diff-protocol.md) — pluggable diff wire protocol (`v1`), built-in adapters, renderers

## Checks

```sh
CGO_ENABLED=0 mise exec -- go build ./cmd/furl
mise exec -- go vet ./...
mise exec -- go test -race -count=1 ./...
gofmt -l .                                  # must print nothing

# Native Go fuzzers (run longer before any release)
mise exec -- go test -fuzz=FuzzFastCDCRoundTrip -fuzztime=30s ./internal/chunk/
mise exec -- go test -fuzz=FuzzPackRoundTrip    -fuzztime=30s ./internal/chunk/
mise exec -- go test -fuzz=FuzzGlobAndView      -fuzztime=30s ./internal/view/
mise exec -- go test -fuzz=FuzzBuiltInAdapters  -fuzztime=30s ./internal/diff/

# Microbenchmarks + full end-to-end operation matrix
mise exec -- go test -run='^$' -bench=. -benchmem ./internal/chunk/ ./internal/manifest/ ./internal/diff/
FURL_PERF=1 mise exec -- go test -count=1 -v -run TestPerf ./internal/perf/
```

## Test coverage

`go test -cover ./...` currently reports 68–97% per package (command package
included). The suite covers the invariants that matter rather than chasing a
number:

| Area | What is pinned |
|---|---|
| `store` | the **same contract suite run against every backend and provider**: `localfs`, RustFS, and whatever `FURL_TEST_STORE_URI` names (AWS S3, GCS, R2, MinIO), covering conditional PUT, 16-way CAS race, pagination, ranged reads, error mapping, and probe rejection of non-conditional endpoints |
| `chunk` | determinism, FastCDC shift resilience, empty files, pack round-trip, corruption detection, footer recovery, index coalescing |
| `manifest` | inline fast path, Prolly leaf stability, leaf-skipping diff (GET-counted), add/delete/modify, prefix pruning, canonical encoding, refs, ancestry |
| `workspace` | concurrent SQLite writes under `-race`, stat cache, LRU eviction, CoW mutation isolation, config defaults |
| `repo` | sparse carry-forward, delete-inside-view, collision guard, unfurl/shed (incl. refusal and force), reflink isolation, symlink and exec-bit round-trip, ignore rules, dirty-switch refusal, drop, clone/push/pull, divergence rejection, plugin fallback, diff between refs and path filters, status-then-snap staging regression |
| `diff` | every built-in adapter (text, ipynb noise suppression, csv, parquet, sqlite, image pixel math, binary), plugin discovery and fallback, terminal/JSON/web renderers, adapter resolution |
| `cmd/furl` | end-to-end command flows, JSON shape, flag/positional ordering, error paths |
| `repo` (S3) | two working copies over real HTTP: push, clone, fast-forward pull, divergence refusal, sparse clone + unfurl from remote packs, and atomic init failure |

## Performance

Opt-in harness (skipped in the normal suite):

```sh
FURL_PERF=1 mise exec -- go test -count=1 -v -run TestPerf ./internal/perf/
# sizes: FURL_PERF_BLOB_MB (512), FURL_PERF_FILES (100000), FURL_PERF_ENTRIES (200000)
# provider: FURL_TEST_STORE_URI=gs://… (or s3://…) to measure a real remote
```

Measured on an 18-core Apple Silicon laptop against RustFS over local HTTP —
the friendliest possible network, so treat the throughput numbers as CPU/disk,
not provider, ceilings:

| Workload | Result |
|---|---|
| 512 MiB incompressible blob, chunking only | 952 MiB/s |
| 512 MiB blob snapshot (chunk + zstd + stage) | 1.74 s |
| 512 MiB blob push over local HTTP | 2.45 s (209 MiB/s) |
| Append 1 MiB, re-snapshot upload | 1.13 MiB (**99.78% dedup**) |
| 100k distinct files, first snapshot | **3.1 s** (32k files/s) |
| 100k files, remote objects after push | **1 pack + 1 index + 56 manifests** |
| 100k files, cached `status` | **0.48 s** |
| One file changed in 100k: snap / push / upload | **0.73 s** / 0.14 s / 0.2 KiB |
| Diff two 200k-entry manifests, one change | **2 GETs, 1.2 ms** |
| Sparse fork of a 512 MiB repo | **40 ms, 0 MiB extra** (reflink) |

Known cost: re-snapshotting a *modified* multi-GB file re-reads and re-chunks
the whole file. The upload is deduped; the read is not. Incremental re-chunking
from the changed region is a follow-up.

## Testing against real providers

The remote tests run against a **real object store**, never an in-code mock,
because the behaviour furl depends on is wire-level: conditional writes, ETag
semantics, pagination, and read-after-write. Point one environment variable at
a bucket to run the same suite against any provider:

```sh
# default: throwaway RustFS container per test
mise exec -- go test ./...

# Google Cloud Storage (native backend, Application Default Credentials)
FURL_TEST_STORE_URI=gs://my-furl-test-bucket mise exec -- go test ./internal/store/ ./internal/repo/

# AWS S3
FURL_TEST_STORE_URI=s3://my-furl-test-bucket FURL_TEST_STORE_REGION=us-east-1 \
  mise exec -- go test ./internal/store/ ./internal/repo/

# Cloudflare R2 (first-class r2:// scheme with R2_* credentials)
FURL_TEST_STORE_URI=r2://my-bucket \
  R2_ACCOUNT_ID=<account-id> \
  R2_ACCESS_KEY_ID=... R2_SECRET_ACCESS_KEY=... \
  mise exec -- go test ./internal/store/ ./internal/repo/

# MinIO / any custom S3-compatible endpoint
FURL_TEST_STORE_URI=s3://my-bucket \
FURL_TEST_STORE_ENDPOINT=http://127.0.0.1:9000 \
FURL_TEST_S3_PATH_STYLE=1 \
  AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... \
  mise exec -- go test ./internal/store/ ./internal/repo/
```

Each test writes under a unique `furl-test-<random>` prefix and deletes it on
teardown, so one bucket safely hosts concurrent runs. Skip the emulator with
`FURL_SKIP_S3_EMULATOR=1`; pin a different emulator image with
`FURL_S3_EMULATOR_IMAGE`.

### Provider support

| Provider | Scheme | Conditional writes | Status |
|---|---|---|---|
| AWS S3 | `s3://` | `If-None-Match` / `If-Match` | supported, tested |
| Cloudflare R2 | `r2://` or `s3://` | `If-None-Match` / `If-Match` | supported, tested |
| Google Cloud Storage | `gs://` | generation preconditions | supported, tested |
| RustFS | `s3://` | `If-None-Match` / `If-Match` | supported, tested (default) |
| MinIO (archived Apr 2026) | `s3://` | `If-None-Match` / `If-Match` | supported |
| Garage | — | eventually consistent | not supported |

**Why GCS has its own backend.** The GCS XML/S3 interoperability API does not
honour `If-Match`/`If-None-Match` on `PUT`; GCS expresses the same primitive as
`ifGenerationMatch` (`0` for create-once, `<generation>` for CAS). Pointing the
S3 backend at `storage.googleapis.com` would therefore break the ref update
that makes the zero-server design safe. The `gs://` backend maps create-once
and compare-and-swap onto generation preconditions and uses the object
generation as its ETag, which is monotonic and consistent across APIs.

### Manual testing

```sh
./scripts/s3-emulator.sh start        # prints credentials and a furl init line
./scripts/s3-emulator.sh stop
```

furl never creates buckets itself, so `scripts/s3mkbucket` (or the emulator
script) does it explicitly — a typo cannot provision a bucket.


The S3 conformance suite is skipped unless an endpoint is provided:

```sh
FURL_TEST_S3_URI=s3://bucket/prefix \
FURL_TEST_S3_ENDPOINT=http://localhost:9000 \
FURL_TEST_S3_PATH_STYLE=1 \
mise exec -- go test -race -run TestS3Contract ./internal/store/
```
