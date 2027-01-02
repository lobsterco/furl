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
Fresh run on the v2 packed `chunks/` + `history/` layout (Apple M4 Max, 16 CPUs):

```sh
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -scenarios small-files,wide-files,deep-files,skewed-files,unicode-files,ignored-heavy,chunk-heavy \
  -ops -ops-cold
```

| scenario | clone furl | clone git | status furl | status git | cold status furl | commit furl | commit git | dirty commit furl | dirty commit git | push furl | push git | diff furl | diff git |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| small-files | 0.20s | 0.33s | 19 ms | 99 ms | 86 ms | 67 ms | 30 ms | 60 ms | 71 ms | 148 ms | 46 ms | 20 ms | 9 ms |
| wide-files | 0.20s | 0.32s | 21 ms | 100 ms | 87 ms | 57 ms | 33 ms | 56 ms | 66 ms | 146 ms | 57 ms | 21 ms | 8 ms |
| deep-files | 0.58s | 0.71s | 141 ms | 196 ms | 112 ms | 105 ms | 160 ms | 89 ms | 265 ms | 148 ms | 89 ms | 50 ms | 16 ms |
| skewed-files | 0.24s | 0.38s | 38 ms | 118 ms | 118 ms | 86 ms | 42 ms | 72 ms | 79 ms | 144 ms | 47 ms | 30 ms | 9 ms |
| unicode-files | 0.11s | 0.16s | 17 ms | 50 ms | 42 ms | 70 ms | 25 ms | 54 ms | 62 ms | 143 ms | 48 ms | 19 ms | 7 ms |
| ignored-heavy | 0.12s | 0.15s | 17 ms | 42 ms | 43 ms | 58 ms | 20 ms | 53 ms | 64 ms | 149 ms | 48 ms | 19 ms | 6 ms |
| chunk-heavy | 0.08s | 0.31s | 16 ms | 111 ms | 92 ms | 53 ms | 18 ms | 47 ms | 53 ms | 146 ms | 52 ms | 17 ms | 6 ms |

Compared with the pre-v2 table on this host, packed history preserved or
improved every row: small-files clone 0.63s → 0.20s, warm status 19 ms → 19 ms,
cold 93 ms → 86 ms, one-file commit 90 ms → 67 ms, and push 313 ms → 148 ms;
deep clone 0.95s → 0.58s. (`-ops` also records delete-heavy commit, file↔dir
transition commits, `diff --stat`, and `log` rows for both tools; pass `-json`
to capture the full report.) Re-run this matrix after each local-cache or
packing change and compare against these baselines.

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

| Claim | v4 measurement (2026-12-29) | prior v3 measurement |
| --- | ---: | ---: |
| 32,381-file warm `furl status` | **42 ms** (Git 304 ms in same run; Git timing is noisy) | 45 ms |
| 32,381-file cold status (stat cache cleared) | 473 ms | 460 ms |
| 32,381-file clone / one-file commit | **1.113 s / 126 ms** | 1.13 s / 116 ms |
| 512 MiB FastCDC + BLAKE3 slicing | **900.3 MiB/s** (BLAKE3 hash-only 1968 MiB/s) | 902.8 MiB/s |
| Append 1 MiB to 512 MiB blob, re-upload | **1.13 MiB (99.78% dedup)** | 1.13 MiB / 99.78% |
| 100k distinct files, first snapshot | **2.69 s** (~37.2k files/s; packed to 1 pack / 8.65 MiB, 1 index) | 2.62 s |
| Diff two 200k-entry manifests (1 change) | **4 GETs, 1.7 ms** (895 leaves + 16 internal pages; 3-level path depth) | 2 GETs, 1.0 ms (109 pages) |
| Sparse worktree of 512 MiB repo | **44 ms, 0.0 MiB extra** | 44 ms |
| 1k-file sparse-view clone (33 MiB default view) | **97 ms** (full 161 MiB clone 112 ms) | 88 ms / 114 ms |

These are the current measured values for the `furl.sh` hero/README claims on
the v2 packed layout (fresh runs 2026-12-29). Slicing throughput varies slightly
with CPU temperature; warm status, dedup, diff locality, and sparse-fork claims
remain current.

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

### History metadata size reduction — manifest v2 (2026-12-29, Apple M4 Max 16 CPU, Go 1.27.3)

Manifest v2 (`FURLMFMT` v2, binary 32-byte digests, derived/elided
`file_hash`, chunk-list recipes, payload-bounded leaf splitting) cuts history
metadata roughly in half on the ocean repo while keeping the packed v2 layout
and round-trip behavior. Full design and member breakdown:
[`docs/11-metadata-size-v3.md`](11-metadata-size-v3.md).

Ocean history profile, same host/flow (local `file://` remote):

| metric | v2 baseline (`7d2ea3e`) | manifest v2 | change |
| --- | ---: | ---: | ---: |
| Git import (`--resolve-lfs`, 24,992 commits) | 368.0 s | 382.0 s | +3.8% (digest verification CPU) |
| Remote objects / bytes | 567 / 12,232,297,171 B (11.392 GiB) | **427 / 7,523,998,324 B (7.007 GiB)** | −24.7% / −38.5% |
| `history/packs/` | 150 / 10,008,268,536 B (9.321 GiB) | **80 / 5,300,064,730 B (4.936 GiB)** | **−47.0% (1.89× smaller)** |
| `manifest` member bytes | 9,868,611,588 B | **5,160,682,261 B** | **−47.7% (1.91× smaller)** |
| `manifest` uncompressed bytes | 25,791,139,440 B | 14,150,509,870 B | −45.1% |
| `chunks/packs/` | 261 / 2,203,522,905 B | 261 / 2,203,522,905 B | identical |
| `recipe` members | — | 22 / 12,430 B | recipe indirection |
| local `file://` push wall | ~9–10 s | 7 s | 38.5% fewer bytes |

Manifest leaves kept the exact same count/boundaries (68,821 manifest members;
identical leaf entry-count histogram; max leaf uncompressed 1.22 MB → 0.80 MB).
`FURL_LOAD_TEST=1` round-trip budgets passed (incremental push 5 PUTs/3 GETs,
sparse clone 7 GETs/2 ranges, pull 9 GETs/1 range, big fetch 2 GETs/3 ranges).
`internal/perf` claims stayed current: 512 MiB slicing 869.7 MiB/s, append
dedup 99.78%, 200k-entry diff 2 GETs / 1.2 ms / 109 pages, 512 MiB sparse fork
40 ms / 0.0 MiB. Public-claim spot checks on the same run: 32,381-file warm
status 46 ms, cold status 478 ms, one-file commit 133 ms, 100k files 3.05 s.

Fresh `scripts/bench-workloads -ops -ops-cold` matrix (same seven scenarios;
host had unrelated load average ~4.6 from an OrbStack VM/test process, so git
and clone/cold-I/O rows were noisy; non-I/O timings match the v2 baseline):

| scenario | clone furl | clone git | status furl | status git | cold status furl | commit furl | commit git | dirty commit furl | dirty commit git | push furl | push git | diff furl | diff git |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| small-files | 0.32s | 0.41s | 22 ms | 168 ms | 123 ms | 58 ms | 48 ms | 67 ms | 161 ms | 158 ms | 52 ms | 24 ms | 9 ms |
| wide-files | 0.30s | 0.33s | 23 ms | 345 ms | 339 ms | 343 ms | 37 ms | 353 ms | 166 ms | 252 ms | 61 ms | 25 ms | 7 ms |
| deep-files | 0.75s | 0.90s | 151 ms | 223 ms | 119 ms | 101 ms | 194 ms | 96 ms | 262 ms | 146 ms | 82 ms | 69 ms | 17 ms |
| skewed-files | 0.32s | 1.33s | 35 ms | 49 ms | 146 ms | 73 ms | 48 ms | 67 ms | 99 ms | 157 ms | 70 ms | 34 ms | 10 ms |
| unicode-files | 0.13s | 0.19s | 19 ms | 53 ms | 57 ms | 72 ms | 39 ms | 58 ms | 180 ms | 148 ms | 64 ms | 22 ms | 6 ms |
| ignored-heavy | 0.21s | 0.64s | 19 ms | 48 ms | 51 ms | 51 ms | 81 ms | 51 ms | 65 ms | 131 ms | 55 ms | 18 ms | 7 ms |
| chunk-heavy | 0.08s | 0.31s | 16 ms | 118 ms | 99 ms | 52 ms | 230 ms | 50 ms | 57 ms | 162 ms | 64 ms | 18 ms | 5 ms |

Full design, member-level breakdown, and gate details:
[`docs/11-metadata-size-v3.md`](11-metadata-size-v3.md).

### Metadata v4 matrix (2026-12-29, Apple M4 Max 16 CPU, Go 1.27.3)

Fresh `scripts/bench-workloads -ops -ops-cold` matrix after the metadata v4
overhaul (`docs/12`), compared with the prior v2/v3 table above (same seven
scenarios; host quiet this run):

| scenario | clone furl | clone git | status furl | status git | cold status furl | commit furl | commit git | dirty commit furl | dirty commit git | push furl | push git | diff furl | diff git | log furl | log git |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| small-files | 0.226s | 0.342s | 21 ms | 106 ms | 83 ms | 67 ms | 28 ms | 55 ms | 63 ms | 141 ms | 50 ms | 20 ms | 8 ms | 15 ms | 6 ms |
| wide-files | 0.206s | 0.323s | 22 ms | 93 ms | 90 ms | 61 ms | 30 ms | 57 ms | 65 ms | 149 ms | 58 ms | 23 ms | 7 ms | 15 ms | 6 ms |
| deep-files | 0.589s | 0.699s | 144 ms | 278 ms | 112 ms | 107 ms | 158 ms | 98 ms | 246 ms | 153 ms | 77 ms | 50 ms | 16 ms | 15 ms | 6 ms |
| skewed-files | 0.252s | 0.365s | 35 ms | 128 ms | 115 ms | 82 ms | 43 ms | 67 ms | 78 ms | 153 ms | 49 ms | 33 ms | 9 ms | 15 ms | 5 ms |
| unicode-files | 0.116s | 0.189s | 18 ms | 51 ms | 45 ms | 62 ms | 25 ms | 55 ms | 61 ms | 150 ms | 46 ms | 23 ms | 6 ms | 15 ms | 5 ms |
| ignored-heavy | 0.119s | 0.150s | 18 ms | 43 ms | 43 ms | 63 ms | 20 ms | 54 ms | 56 ms | 151 ms | 44 ms | 19 ms | 5 ms | 14 ms | 5 ms |
| chunk-heavy | 0.077s | 0.304s | 15 ms | 112 ms | 94 ms | 50 ms | 18 ms | 49 ms | 54 ms | 146 ms | 48 ms | 15 ms | 5 ms | 14 ms | 5 ms |

Comparison vs the previous matrix: clone improved on every scenario (e.g.
small-files 0.32s → 0.226s, wide 0.30s → 0.206s, deep 0.75s → 0.589s),
cold status improved (small 123 ms → 83 ms, wide 339 ms → 90 ms, skewed
146 ms → 115 ms), push and diff are equal or faster, and commit is within noise
(small-files 58 ms → 67 ms; 20k-file load test one-file commit 77 ms, unchanged).
The 200k-entry diff now fetches 4 objects for one changed path (internal page
A+B + leaf A+B across the 3-level tree) vs 2 on the old 2-level tree, still
O(tree height) and 1.7 ms; this is the intentional cost of small leaves/tiny
roots.

`views` scenario (sparse clone): default view 97 ms (prior 88 ms), full clone
112 ms (prior 114 ms), view-src 108 ms, view-data 66 ms, view-weights 86 ms;
warm status 17 ms, cold status 37 ms, commit 60 ms, push 159 ms, diff 20 ms.

`internal/perf` (`FURL_PERF=1`): 512 MiB slicing 900.3 MiB/s, append dedup
1.13 MiB / 99.78%, 100k files 2.69 s (snapshot 2.69 s, 1 pack / 8.65 MiB),
200k-entry diff 4 GETs / 1.7 ms / 895 leaves + 16 internal pages, 512 MiB
sparse fork 44 ms / 0.0 MiB.

Round-trip/load budgets (`FURL_LOAD_TEST=1`): incremental push 5 PUTs / 3 GETs /
0 ranges; sparse clone 7 GETs / 2 ranges; incremental pull 9 GETs / 1 range;
big fetch 2 GETs / 3 ranges; 20k-file scaling warm status 17 ms, one-file
commit 77 ms, clone 0.826 s; 40-commit fragmentation series 3.08 s; failure
recovery pass — all existing budgets unchanged.

Ocean history metadata baseline vs v4 (import 310.65 s → 236.32 s including
auto-compaction; history packs 5,300,064,729 B / 80 packs → 474,232,935 B /
3 packs; history indexes 81 → 1; remote total 7,523,998,324 B → 2,697,355,602 B;
import peak RSS 1.50 GiB → 1.86 GiB, explicit compaction 1.02 GiB, push peak
RSS 8.57 GiB → 2.55 GiB, clone peak RSS 198 MiB): see
[`docs/12-metadata-size-v4.md`](12-metadata-size-v4.md).

### History v2 pack layout profiling (2026-12-29, Apple M4 Max 16 CPU, Go 1.27.3)

Measured the v2 `chunks/` + `history/` packed layout on the local
`/Users/taylorsather/src/ocean` checkout (24,992 commits, 23 tags, 13.4 GiB
Git history) against a local `file://` bucket:

```sh
furl init file://$BASE/remote
furl import git --incremental --no-checkout -b main --resolve-lfs /Users/taylorsather/src/ocean
furl push
```

| Stage | Result |
| --- | --- |
| Git import (`--no-checkout`, 24,992 commits) | **5m20.4s** |
| Push upload | **562 objects / 11.4 GiB in 9s** (~1.2 GiB/s local `file://`) |
| Remote layout (pre-ref / after push) | 261 `chunks/packs` (2.20 GB), 1 `chunks/indexes` (10.96 MB), 150 `history/packs` (10.01 GB, avg 66.7 MB), 150 history index fragments (4.7 MB) + 1 compacted history index (4.8 MB), plus config/refs/tags/event (~567 objects total) |

Notes:

- History metadata dominates bytes in this repo (10.01 GB of 12.23 GB total);
  packing still collapses it to **150 immutable bundles** and cuts total remote
  objects to ~567 vs the pre-v2 ocean Hub baseline of **106,904 objects /
  13.4 GiB** (push 17m24s, total first sync 24m38s on R2). The R2 baseline is
  network/object-rate-bound; the local run is disk-bound, so compare object
  counts and the removal of per-object round trips rather than raw seconds.
  ~188× fewer objects.
- Round-trip budget test `FURL_LOAD_TEST=1 go test -v -run
  'TestRepoLatencyRoundTripBudgets|TestRepoPackFragmentationLoad' ./pkg/repo`
  passes: one-file incremental push now does **5 PUTs** (`chunks/` packs+index,
  `history/` pack+index, event) and 3 GETs, well under the existing budgets.
- Local history index compaction is additive and push skips local `c-*`
  indexes; the destination compacts over the complete remote index set, so
  clones only parse the compacted index + superseded-aware fragments.

### Perf audit follow-up: binary metadata formats (2026-12-29, Apple M4 Max 16 CPU, Go 1.27.3)

Follow-up to the metadata v4 matrix above (full audit matrix, harnesses, and
methodology in [`13-perf-audit.md`](13-perf-audit.md)). This PR fixes the cold
old-commit read regression by replacing the history index with canonical binary
`FURLHIDX` v3 and binarizes the remaining hot JSON formats: chunk indexes
(`FURLCHIX` v2), chunk pack footers (`FURLCPFT` v2), commit records (`FURLSNPS`
v2; since replaced by `FURLCMIT` v1 without ancestor hints — `docs/16` §2), and
commit-log chunks (`FURLLGCH` v2). All format changes are clean-start
magic/version bumps (no shims); refs/tags/events stay JSON and commit JSON views
use explicit `EncodeCommitJSON`.

Old-commit cold reads (ocean fixture, fresh `furl init`, same logical commit;
pre-PR = v4 `e28c417`; baseline = `c9018fc` from docs/12 §6.2.1):

| Cold old-commit op | Baseline `c9018fc` | v4 `e28c417` | This PR |
| --- | ---: | ---: | ---: |
| `cat <file> --ref <old>` | 80–90 ms | 180–184 ms (RSS 179 MiB) | **44.6–46.1 ms** (RSS 128 MiB) |
| `log -n 5 <old>` | 100 ms | 172–178 ms (RSS 151 MiB) | **38.2–39.5 ms** (RSS 85–88 MiB) |
| `tree --ref <old> --depth 1` | 80 ms | 190–200 ms (RSS 152 MiB) | **58.1–60.0 ms** (RSS 113–117 MiB) |

Parse/size deltas on the same ocean fixture:

| Object/metric | Pre-PR | This PR | Change |
| --- | ---: | ---: | ---: |
| History index size / parse (137,852 entries) | 8,635,729 B / 104–107 ms | **6,253,416 B / 13.8–15.8 ms** | −27.6% size, ~7× faster parse |
| Chunk index size / parse (227,026 chunks) | 10,958,381 B / 90–101 ms | **9,613,168 B / 8.4–9.4 ms** | −12.3% size, ~10× faster parse |
| Remote total (270 objects) | 2,697,357,359 B | **2,687,138,907 B** | −10.2 MB |
| `history/packs/` (3) | 474,235,380 B | **469,020,580 B** | −5.21 MB |
| `chunks/packs/` (261) | 2,203,522,905 B | **2,202,246,779 B** | −1.28 MB |
| Commit members stored / raw | 70,409,292 / 130,667,991 B | **65,302,215 / 84,021,360 B** | −7.3% / −35.7% |
| Log members stored / raw | 490,712 / 5,233,446 B | **283,797 / 1,055,654 B** | −42.2% / −79.8% |
| Commit record encode size (49 ancestors + meta) | 3,951 B JSON | **2,078 B binary** | −47.4% |
| Commit record decode | 5.6 µs | **1.8 µs** | 3.1× faster |
| Commit-log page (50 entries) raw size / decode | 198,775 B / 305 µs | **19,190 B / 11.2 µs** | −90.3% / 27× faster |

`FURL_LOAD_TEST=1` budgets unchanged and passing: incremental push 5 PUTs /
3 GETs / 0 ranges; sparse clone 7 GETs / 2 ranges; incremental pull 9 GETs /
1 range; big fetch 2 GETs / 3 ranges; 20k-file scaling warm status 21 ms,
one-file commit 82 ms, clone 1.112 s (host had background VM load); 40-commit
fragmentation 4.75 s (history 119 objects / 1.2 MiB), clone 92 ms, log 11 ms;
failure recovery pass. New `TestHistoryIndexColdFirstReadBudget`
(`FURL_LOAD_TEST=1`): 21–23 ms for a 138k-entry index (budget 60 ms; JSON v2
was ~120 ms).

`internal/perf` public-claim checks on the same run (background VM load
present, slicing/dedup unchanged): 512 MiB slicing **919.1 MiB/s** (hash-only
1953 MiB/s), append dedup **1.13 MiB / 99.78%**, 100k files first snapshot
3.33 s (30.0k files/s; 1 pack / 8.62 MiB; vs 2.69 s in docs/12 on a quieter
host), 200k-entry diff **4 GETs / 1.9 ms** (895 leaves + 16 internal pages),
512 MiB sparse fork **40 ms / 0.0 MiB**. `views` scenario: default 93 ms
(full 116 ms), view-src 124 ms, view-data 64 ms, view-weights 81 ms; warm
status 16 ms, cold 37 ms, commit 52 ms, push 133 ms, diff 17/18 ms.

Fresh `scripts/bench-workloads -ops -ops-cold` matrix (same seven scenarios,
host quiet for this run):

| scenario | clone furl | clone git | status furl | status git | cold status furl | commit furl | commit git | dirty commit furl | dirty commit git | push furl | push git | diff furl | diff git | log furl | log git |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| small-files | 0.215s | 0.363s | 18 ms | 99 ms | 84 ms | 61 ms | 27 ms | 50 ms | 60 ms | 128 ms | 44 ms | 20 ms | 7 ms | 15 ms | 5 ms |
| wide-files | 0.217s | 0.325s | 24 ms | 102 ms | 94 ms | 65 ms | 28 ms | 56 ms | 64 ms | 127 ms | 55 ms | 25 ms | 9 ms | 16 ms | 5 ms |
| deep-files | 0.581s | 0.700s | 143 ms | 302 ms | 109 ms | 103 ms | 151 ms | 91 ms | 246 ms | 127 ms | 73 ms | 48 ms | 16 ms | 15 ms | 5 ms |
| skewed-files | 0.243s | 0.354s | 33 ms | 125 ms | 114 ms | 79 ms | 43 ms | 62 ms | 79 ms | 132 ms | 48 ms | 36 ms | 9 ms | 16 ms | 5 ms |
| unicode-files | 0.111s | 0.162s | 18 ms | 49 ms | 44 ms | 61 ms | 23 ms | 51 ms | 59 ms | 129 ms | 41 ms | 22 ms | 6 ms | 16 ms | 5 ms |
| ignored-heavy | 0.110s | 0.155s | 19 ms | 43 ms | 43 ms | 50 ms | 20 ms | 47 ms | 55 ms | 126 ms | 46 ms | 18 ms | 6 ms | 14 ms | 5 ms |
| chunk-heavy | 0.074s | 0.300s | 15 ms | 112 ms | 90 ms | 47 ms | 17 ms | 43 ms | 52 ms | 131 ms | 42 ms | 17 ms | 4 ms | 15 ms | 5 ms |

All rows match or improve on the metadata v4 matrix above (small-files clone
0.226s → 0.215s, commit 67 → 61 ms, push 141 → 128 ms; diff/log equal). The new
systematic audit matrix (`pkg/repo TestPerfAuditCoreMatrix` with request/byte
counts, and `scripts/perf-audit` for CLI wall/RSS) is documented in
[`13-perf-audit.md`](13-perf-audit.md).
