# Performance benchmark suite

This suite is the measurement gate for scan, working-tree, local-cache, and
remote workloads. It has three layers, each targeting a different question:

1. **In-process matrix (`pkg/repo`)** — precise per-operation timing and
   allocations for status, diff, and commit across pathological tree shapes,
   view scopes, and stat-cache states. Use this for before/after comparisons of
   `pkg/repo`, `pkg/manifest`, and `internal/workspace` changes (including the
   file-backed state-cache replacement in `docs/08` item #21).
2. **`scripts/bench-workloads`** — end-to-end subprocess workloads comparing
   furl against Git (and raw object downloads) for clone/checkout plus
   post-clone operations (`-ops`): warm/cold status, one-file commit,
   dirty-heavy status/batch commit, delete-heavy commit, file↔directory
   transition commits, push, diff, and log.
3. **`internal/perf`** — full operations against a real S3-compatible store
   (RustFS or `FURL_TEST_STORE_URI`); requires the emulator/remote.

## In-process scan matrix

```sh
# all shapes, default 10k files / 200-file src view, 3 iterations
CGO_ENABLED=0 mise exec -- go test -run '^$' -bench '^BenchmarkScanMatrix$' \
  -benchmem -benchtime=3x -count=1 ./pkg/repo

# one shape / one operation
FURL_BENCH_MATRIX_SHAPES=deep \
  CGO_ENABLED=0 mise exec -- go test -run '^$' \
  -bench '^BenchmarkScanMatrix/deep/Status' -benchmem ./pkg/repo

# extras: ignored-heavy, chunk-heavy, full secondary worktree
CGO_ENABLED=0 mise exec -- go test -run '^$' -bench '^BenchmarkScanExtras$' \
  -benchmem -benchtime=3x -count=1 ./pkg/repo
```

Environment knobs:

- `FURL_BENCH_MATRIX_FILES` (default 10000) — total files per shape.
- `FURL_BENCH_MATRIX_VIEW_FILES` (default 200) — files under `src/` (sparse
  view scope); the rest live under `data/`.
- `FURL_BENCH_MATRIX_SHAPES` — comma-separated subset of
  `balanced,wide,deep,skewed,unicode`.
- `FURL_BENCH_EXTRAS_FILES` (default 5000) and `FURL_BENCH_CHUNK_MB`
  (default 8) apply to `BenchmarkScanExtras`.

Shapes exercised:

| shape | tree |
| --- | --- |
| `balanced` | 100 files per directory, split `src/` + `data/` |
| `wide` | all `data/` files in one flat directory |
| `deep` | `data/` files under 16-level directory chains |
| `skewed` | 80% of `data/` in one giant directory + one-file modules |
| `unicode` | long Unicode directory and file names |

Operations per shape: `Status/Full`, `Status/PathScoped/{Narrow,Wide}`,
`Status/SparseView` (secondary worktree under `.furl/work/`),
`Diff/WorkingTreeOneChange`, `Status/Cold` (stat cache cleared every
iteration), `Commit/{OneFile,Batch64,Delete32,FileDirTransition}`, and
`Status/DirtyHeavy` (quarter of `src/`, capped at 100 files, modified before
each scan). Fixture creation runs before timing; mutations are outside the
timer. Benchmarks are replay-safe across Go's calibration run (`N=1` then
`N`).

`pkg/repo/scan_pathology_test.go` verifies correctness of the same shapes and
cases at small scale (clean/cold status, path-scoped filtering, sparse
worktree isolation, unicode materialization, file↔directory transitions,
ignored trees, and chunk-heavy files).

## CLI / Git workload harness

```sh
# state-cache micro-benchmarks (stat stream, pack lookups, KnownChunks)
CGO_ENABLED=0 mise exec -- go test -run '^$' \
  -bench '^Benchmark(StatStream|PackLookupBatch|KnownChunks)$' -benchmem ./internal/workspace

# fast smoke pass of every scenario with ops
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads -quick -ops -ops-cold

# new pathological scenarios against Git
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -scenarios wide-files,deep-files,skewed-files,unicode-files,ignored-heavy,chunk-heavy \
  -ops -ops-cold

# worst-case single big file
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -scenarios big-single -big-single-mb 10240

# real remote (per-scenario prefix; cleans up)
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -remote 's3://my-bucket/furl-bench/{scenario}' -cleanup-remote \
  -scenarios all -json /tmp/furl-bench.json
```

`-ops` now measures, for both furl and Git on their own clone destinations:
`status`, `status-cold` (furl only; stat cache cleared), one-file `commit`,
dirty-heavy `status` + batch `commit` (`-ops-dirty-files`), delete-heavy
`commit` (`-ops-delete-files`), `commit-filetodir`/`commit-dirtofile`,
`push`, `diff`/`diff-stat`, and `log`. View scenarios pair `furl-default`
with `git-sparse-default`; see `scripts/bench-workloads/README.md` for the
full scenario table.

## State cache baseline vs binary caches

Recorded on Apple M4 Max (16 CPUs), Go 1.27.3, `CGO_ENABLED=0`. The "before"
column is the SQLite `state.db` implementation (`docs/08` item #21); "after" is
the file-backed `.furl/state/` cache implementation on `perf/binary-caches`.

`BenchmarkScanMatrix`, 10k files / 200-file `src` view, 3x iterations,
`balanced` shape:

| operation | before (`state.db`) | after (`.furl/state/`) | allocs before → after |
| --- | ---: | ---: | ---: |
| Status/Full | 12.1 ms | 11.2 ms | 112k → 62k |
| Status/PathScoped/Narrow | 5.64 ms | 2.05 ms | 57k → 7.0k |
| Status/PathScoped/Wide | 11.6 ms | 10.8 ms | 112k → 62k |
| Status/SparseView | 1.43 ms | 1.42 ms | 8.0k → 7.0k |
| Diff/WorkingTreeOneChange | 65.0 ms | 67.4 ms | 175k → 125k |
| Status/Cold | 140.5 ms | 145.4 ms | 343k → 183k |
| Commit/OneFile | 95.5 ms | 85.2 ms | 345k → 156k |
| Commit/Batch64 | 122.5 ms | 112.8 ms | 356k → 166k |
| Commit/Delete32 | 93.0 ms | 88.4 ms | 347k → 157k |
| Commit/FileDirTransition | 87.4 ms | 78.1 ms | 338k → 149k |
| Status/DirtyHeavy | 13.2 ms | 12.9 ms | 113k → 63k |

`BenchmarkScan` (20k files / 200-file view, 5x, same host, compared against an
`origin/main` worktree):

| operation | before | after |
| --- | ---: | ---: |
| Full/Status | 22.5 ms / 224k allocs | 22.1 ms / 124k allocs |
| SparseView/Status | 0.59 ms | 0.54 ms |
| PathScoped/Status | 9.5 ms / 103k | 1.65 ms / 2.7k |
| Full/Commit | 128 ms / 673k | 102.7 ms / 293k |
| SparseView/Commit | 101 ms / 411k | 75 ms / 229k |

After arena + zero-copy manifest decode (`perf/manifest-fast-decode`, 20k files
/ 200-file view, 5x, same host):

| operation | before | after |
| --- | ---: | ---: |
| Full/Status | 22.5 ms / 224k allocs | 20.0 ms / 1.4k allocs |
| SparseView/Status | 0.59 ms / 3.7k | 0.51 ms / 383 allocs |
| PathScoped/Status | 9.5 ms / 103k | 1.46 ms / 357 allocs |
| Full/Commit | 128 ms / 673k | 101 ms / 70k allocs |
| SparseView/Commit | 101 ms / 411k | 72 ms / 68k allocs |

Harness profiles on the 20k fixture also dropped diff from ~126 ms to ~90 ms
and commit from ~123 ms to ~75 ms after the fast manifest decoder.

Cold status (stat cache cleared each iteration) after parallel cache-miss
hashing (`perf/cold-parallel-scan`, 4-worker batches; warm status unchanged):

| benchmark | before | after |
| --- | ---: | ---: |
Cold clone (20k tiny files, local `file://` remote, 5 fresh full clones):

| metric | before | after |
| --- | ---: | ---: |
| cold clone wall/clone | 3.24 s | **1.60 s** |

| 20k harness cold status | ~465 ms/op | ~218 ms/op |
| Matrix balanced/Status/Cold | 145.4 ms | 89.0 ms |
| Matrix deep/Status/Cold | 187.9 ms | 171.1 ms |

50k files / 500-file view (`BenchmarkScan`, 3x, same worktree comparison):

| operation | before | after |
| --- | ---: | ---: |
| Full/Status | 57.0 ms / 858 MB / 561k allocs | 54.0 ms / 809 MB / 310k allocs |
| PathScoped/Status | 25.6 ms / 264k allocs | 4.98 ms / 13.8k allocs |
| Full/Commit | 297 ms / 1.68M allocs | 211 ms / 734k allocs |
| SparseView/Commit | 243 ms / 1.03M allocs | 164 ms / 571k allocs |

Shape effect on warm `Status/Full` and `Status/PathScoped/Narrow` (after):

| shape | Full | PathScoped/Narrow |
| --- | ---: | ---: |
| balanced | 12.1 ms | 5.64 ms |
| wide | 14.2 ms | 5.05 ms |
| deep | 99.8 ms | 6.10 ms |
| skewed | 33.1 ms | 4.94 ms |
| unicode | 13.8 ms | 7.75 ms |

Extras (`FURL_BENCH_EXTRAS_FILES=5000`, `FURL_BENCH_CHUNK_MB=8`, 3x):

| benchmark | before (`state.db`) | after (`.furl/state/`) |
| --- | --- | --- |
| IgnoredHeavy (5k tracked + 5k ignored) | 8.66 ms / 73k allocs | 8.39 ms / 48k allocs |
| ChunkHeavy/Status (200 files + 8 MB) | 0.39 ms / 2.5k | 0.42 ms / 1.5k |
| ChunkHeavy/StatusCold | 10.5 ms / 7.3k | 12.5 ms / 4.1k |
| ChunkHeavy/CommitOneFile | 30.0 ms / 8.4k | 33.3 ms / 4.4k |
| FullWorktree/Status | 6.27 ms / 56k | 6.14 ms / 31k |

State-cache micro-benchmarks (`internal/workspace`, 10k rows, 3x):

| benchmark | result |
| --- | ---: |
| `BenchmarkStatStream/10k` | 0.56 ms / 2.1 MB / 24 allocs |
| `BenchmarkStatStream/10k+1kLog` | 0.72 ms / 2.4 MB / 41 allocs |
| `BenchmarkPackLookupBatch` (1k lookups) | 0.34 ms / 0.8 MB / 28 allocs |
| `BenchmarkKnownChunks` (10k keys) | 0.39 ms / 1.0 MB / 56 allocs |

Commit path (`perf/commit-path`, 20k files, 5x):

| operation | before | after |
| --- | ---: | ---: |
| Full/Commit | 106 ms / 70k allocs / 120 MB | 87 ms / 6.9k allocs / 64 MB |
| SparseView/Commit | 72 ms / 68k / 93 MB | 61 ms / 4.9k / 45 MB |
| Matrix one-file commit | 80 ms | 76 ms |
| Matrix batch-64 commit | 126 ms | 100 ms |
| Matrix delete-32 commit | 119 ms | 78 ms |
| Matrix file↔dir commit | 99 ms | 67 ms |
| 20k harness one-file commit | ~78 ms | ~64 ms |

During suite bring-up the ignored-tree case exposed repeated manifest prefix
lookups for nested ignored directories: `IgnoredHeavy` measured **149.9 ms /
236 MB / 882k allocs** before memoizing `parentContainsDir`; with the
top-down prefix cache it is 8.66 ms / 12.7 MB / 73k allocs.

### Working-tree diff (`perf/diff-direct-entries`)

One modified file in a 5k-file fixture (warm stat cache, Apple M4 Max 16 CPU).
Before: working-tree diff built and persisted a throwaway manifest (2 leaves +
root) to a temp `LocalFS`, paying canonical fsyncs and temp-dir cleanup.
After: `manifest.DiffEntries` compares scan entries directly against the
left-side entries; when the left ref is HEAD, `scan` captures the `FileChange`s
during its existing parent/working merge, and cold cache-miss hashing fans out
across a bounded per-batch worker pool instead of one goroutine per file.

| measurement | before | after |
| --- | ---: | ---: |
| in-process `diff --stat` | 25.2 ms | **3.7 ms** |
| in-process `diff` | 25.9 ms | **4.7 ms** |
| CLI `diff --stat` (5k small-files) | 41.3 ms | **18.3 ms** |
| CLI `diff` (5k small-files) | 41.4 ms | **19.7 ms** |
| CLI `diff --stat` (5k deep-files, ~7k dirs) | 171.9 ms | **103.1 ms** |
| in-process cold status (stat cache cleared) | 40.1 ms | **32.9 ms** |
| in-process cold `diff --stat` | 40.0 ms | **33.1 ms** |

The deep-files remainder is dominated by ~7k `readScanDirBulk` directory
opens (Git's `diff` baseline skips untracked scanning, so it is not directly
equivalent there). Full-diff and `--stat` outputs are byte-identical.

### Commit small wins (`perf/commit-small-wins`)

One-file commit on a 5k-file fixture, in-process, Apple M4 Max/16 CPU:

| measurement | before | after |
| --- | ---: | ---: |
| one-file commit | 54.9 ms | **45.1 ms** |
| allocations per commit | 29.4 MB | **24.5 MB** |

Work: accelerator chunk lookup scoped to leaves being written; dir index and
leaf accelerator built concurrently; zstd encoders pooled across pack/index
writers; binary-encoder buffers pre-sized; pack/index/verify overlapped with
manifest load+build; manifest persistence overlapped with derived accelerator
construction. Canonical fsyncs are unchanged.

### Leaf accelerator v2 (`perf/accel-v2`)

Fresh 5k-file repository through one commit (zstd-compressed objects):

| prefix | v1 sidecars | v2 sidecars |
| --- | ---: | ---: |
| `locs/` (2 leaves) | 460 KB | **212 KB** (~54% smaller) |
| `dirs/` (large dir index) | 22 KB | **10.5 KB** (~52% smaller; total 28→16 KB) |
| `manifests/` (canonical, unchanged) | 388 KB | 388 KB |

`locs` v2 drops duplicated `Entry` records and varint-encodes location fields;
`dirs` v2 drops redundant child paths, byte-encodes child kind, and
varint-encodes counts/size/files. Point reads still issue one leaf-manifest +
locs pair in parallel; Hub paths that already loaded the manifest now download
only the compact location table. Canonical `manifests/`, `packs/`, `indexes/`,
`snapshots/` are unchanged; `logs/` scroll windows remain small JSON.

### Push sidecars + deep walk cache (`perf/deep-walk-push`)

Local `file://` remote, default 5k fixtures, one run:

| op | before | after |
| --- | ---: | ---: |
| small-files push | 243 ms | **181 ms** |
| deep-files push | 248 ms | **199 ms** |
| deep-files status | 151 ms | **135 ms** |
| deep-files cold status | 240 ms | **105 ms** |
| deep-files commit | 157 ms | **111 ms** |
| deep-files dirty commit | 151 ms | **89 ms** |
| deep-files diff / diff --stat | 110 ms | **45 ms** |

Push uploads only tip derived sidecars (historical sidecars backfilled lazily);
the advisory `.furl/state/dirwalk.bin` skips opening fileless directories after
validating mtime/ctime/size/inode, while leaf directories with files are always
re-read. File stat-cache rows include ctime as well (tamper/rollback guard for
mtime-preserving rewrites).

### CLI/Git comparison (`scripts/bench-workloads -ops -ops-cold`)

Default scenario sizes (5,000 files except `unicode-files` 2,000,
`ignored-heavy` 2,000 tracked + 5,000 ignored, `chunk-heavy` 500 files + 64 MB),
local `file://` remote, real CLI subprocesses (startup included), one run.
Latest run on the binary-manifest/clean-start branch (Apple M4 Max, 16 CPUs):

| scenario | clone furl | clone git | status furl | status git | cold status furl | commit furl | commit git | dirty commit furl | dirty commit git | push furl | push git | diff furl | diff git |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| small-files | 0.63s | 0.33s | 19 ms | 48 ms | 93 ms | 90 ms | 29 ms | 80 ms | 61 ms | 313 ms | 44 ms | 44 ms | 7.8 ms |
| wide-files | 0.61s | 0.34s | 18 ms | 98 ms | 89 ms | 95 ms | 40 ms | 79 ms | 64 ms | 268 ms | 58 ms | 43 ms | 8.1 ms |
| deep-files | 0.95s | 0.70s | 122 ms | 273 ms | 226 ms | 182 ms | 151 ms | 186 ms | 236 ms | 315 ms | 72 ms | 134 ms | 15 ms |
| skewed-files | 0.71s | 0.36s | 30 ms | 116 ms | 116 ms | 94 ms | 41 ms | 87 ms | 76 ms | 285 ms | 47 ms | 51 ms | 8.5 ms |
| unicode-files | 0.29s | 0.16s | 17 ms | 48 ms | 45 ms | 82 ms | 24 ms | 63 ms | 57 ms | 259 ms | 42 ms | 24 ms | 5.5 ms |
| ignored-heavy | 0.26s | 0.14s | 16 ms | 41 ms | 48 ms | 73 ms | 19 ms | 59 ms | 52 ms | 244 ms | 41 ms | 27 ms | 4.7 ms |
| chunk-heavy | 0.12s | 0.31s | 15 ms | 114 ms | 90 ms | 57 ms | 19 ms | 50 ms | 55 ms | 222 ms | 44 ms | 18 ms | 4.5 ms |

Compared with the pre-binary-manifest baseline on the same host, warm status
improved across every scenario (e.g. deep 163 ms -> 122 ms, small 22 ms -> 19 ms),
one-file commit dropped ~15-40% (deep 304 ms -> 182 ms, small 123 ms -> 90 ms),
and deep clone dropped 3.30 s -> 0.95 s. `-ops` also records delete-heavy
commit, file↔dir transition commits, `diff --stat`, and `log` rows for both
tools; pass `-json` to capture the full report. Re-run this matrix after each
local-cache or scan change and compare against these baselines.

### Public claim verification (2026-12-29, Apple M4 Max 16 CPU, Go 1.27.3)

Re-measured the furl.sh hero/README figures after the v0.7.0 perf work:

```sh
# 32,381-file warm/cold status + ops vs Git (local file:// remote)
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -scenarios small-files -small-files 32381 -ops -ops-cold

# 512 MiB slicing, append dedup, 200k-entry diff locality, sparse fork, 100k snapshot
FURL_PERF=1 CGO_ENABLED=0 mise exec -- go test -v -count=1 \
  -run 'TestPerf(ChunkThroughput|BigBlobPushAndDedup|DiffLocality|SparseFork|ManyFiles)$' \
  ./internal/perf

# 1k-file sparse-view clone (views scenario)
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads -scenarios views -ops -ops-cold -skip-git
```

| Claim | Fresh measurement |
| --- | ---: |
| 32,381-file warm `furl status` | **42–45 ms** (Git 59 ms on same fixture) |
| 32,381-file cold status (stat cache cleared) | 456 ms |
| 32,381-file clone / one-file commit | 1.25–1.35 s / 124–147 ms |
| 512 MiB FastCDC + BLAKE3 slicing | **972.5 MiB/s** (~1.0 GB/s) |
| Append 1 MiB to 512 MiB blob, re-upload | **1.13 MiB (99.78% dedup)** |
| 100k distinct files, first snapshot | **3.24 s** (~30.9k files/s) |
| Diff two 200k-entry manifests (1 change) | **2 GETs, 1.2 ms** (109 pages) |
| Sparse worktree of 512 MiB repo | **43 ms, 0.0 MiB extra** |
| 1k-file sparse-view clone (33 MiB default view) | **94 ms** (full 161 MiB clone 113 ms) |

These are the numbers used on the `furl.sh` hero/README. Warm status dropped
from the older 0.13 s figure; dedup, slicing throughput, diff locality, and
sparse-fork claims remain current.

### Local perf config & tuning sweep (2026-12-29, Apple M4 Max 16 CPU, Go 1.27.3)

*One-off sweep using temporary harnesses (to be made reproducible by the
follow-up auto-tuner / tuning tool); sizes, seeds, and ratios are stated so the
runs can be recreated in a temporary test.*

Shared format/dedup params stay in immutable `config.json` (`chunker`,
`hash`, `compression`, `encryption`). Machine/network knobs moved into local
`.furl/repo.json` `perf` (`pack_target_bytes`, coalescing gaps/max range,
`materialize_batch_bytes`, `max_prefetch_bytes`, `scan_read_workers`,
`materialize_write_workers`, all normalized/clamped; defaults preserve the
previous compiled constants).

**FastCDC avg sweep** — 64 MiB incompressible data + 1 MiB append, `min=avg/16`,
`max=avg*4`:

| avg | chunks (64 MiB) | throughput | new bytes on +1 MiB append | append dedup |
| ---: | ---: | ---: | ---: | ---: |
| 128 KiB | 518 | 924.7 MiB/s | 1.09 MiB | 98.295% |
| **256 KiB (default)** | **261** | **942.7 MiB/s** | **1.22 MiB** | **98.100%** |
| 512 KiB | 128 | 943.7 MiB/s | 1.25 MiB | 98.046% |

Keep **256 KiB**: 128 KiB gains ~0.2 pp append dedup but doubles chunk metadata
and object-index pressure; 512 KiB loses dedup and granularity for negligible
throughput.

**Pack target sweep** — 2,000 × 8 KiB files (15.7 MiB), local `file://` remote:

| target | packs | commit | push |
| ---: | ---: | ---: | ---: |
| 1 MiB | 16 | 183 ms | 128 ms |
| 2 MiB | 8 | 165 ms | 94 ms |
| 4 MiB | 4 | 140 ms | 68 ms |
| **8 MiB (default)** | **2** | **133 ms** | **62 ms** |
| 16 MiB | 1 | 132 ms | 59 ms |

Keep **8 MiB**: 16 MiB is only ~3 ms faster on local file:// while reducing
upload parallelism and widening sparse range-read waste on real object stores.
Pack target is exposed in `repo.json` for machine/network-specific tuning.

**Manifest split / coalescing / worker heuristics** — reviewed, no default
change: 200k entries → 109 pages and 2-GET/1.2 ms diff; existing 64 KiB
general / 16 KiB materialize coalescing gaps and 4 scan/write workers were
previously tuned on APFS. New `perf` fields make these sweepable per machine
(validate on Linux/NVMe and real latency before changing defaults; auto-tuner
follow-up can write measured values into `repo.json`).
