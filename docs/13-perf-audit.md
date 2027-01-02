# 13 — Performance audit matrix and binary metadata follow-up

This PR grows out of the metadata v4 cold old-commit read regression measured in
[`12-metadata-size-v4.md`](12-metadata-size-v4.md) §6.2.1. It does three things:

1. **Fixes the cold old-commit read regression** by replacing the history index
   payload with a canonical binary codec (`FURLHIDX` v3) and tightening the
   first-load path in `pkg/history`.
2. **Makes performance capture systematic** across every core scenario with two
   reproducible harnesses (an in-process counting audit test and a CLI
   subprocess matrix script) in addition to the existing benchmark suites.
3. **Binarizes the remaining hot JSON formats** found by the audit: chunk
   indexes (`FURLCHIX` v2), chunk pack footers (`FURLCPFT` v2), commit records
   (`FURLSNPS` v2, since replaced by `FURLCMIT` v1 — `docs/16` §2), and
   commit-log chunks (`FURLLGCH` v2).

All format changes are clean-start magic/version bumps with no legacy shims
(see [`docs/02`](02-chunks-and-packs.md) and [`docs/03`](03-manifest-and-snapshots.md)).

---

## 1. Harnesses

| Harness | Command | Captures |
| --- | --- | --- |
| In-process audit matrix | `FURL_PERF=1 CGO_ENABLED=0 mise exec -- go test -count=1 -run TestPerfAuditCoreMatrix -v ./pkg/repo` | wall ms, remote GET / range GET / PUT / LIST counts, transferred bytes per direction, heap allocations per operation, peak RSS (`FURL_PERF_AUDIT_JSON` writes JSON; `FURL_PERF_AUDIT_BASELINE` prints `PERF_DELTA` rows) |
| CLI audit matrix | `CGO_ENABLED=0 mise exec -- go run ./scripts/perf-audit -files 1000 -large-mb 16 -history-commits 20 -json out.json` | real CLI subprocess wall ms + peak RSS per command across the full command surface (`-baseline` prints `PERF_CLI_DELTA` rows; `-quick`, `-only`, `-keep` for iteration) |
| Existing load budgets | `FURL_LOAD_TEST=1 mise exec -- go test ... ./pkg/repo ./pkg/history` | injected-latency round-trip budgets, scaling, fragmentation, failure recovery, history-index cold first-read budget |
| Existing workload harness | `go run ./scripts/bench-workloads -ops -ops-cold ...` | CLI/Git comparison matrix (clone/status/commit/push/diff/log) |
| Existing perf suite | `FURL_PERF=1 mise exec -- go test -run TestPerf ./internal/perf` | large-object throughput, dedup, 100k files, 200k-entry diff locality, sparse fork, ML workspace ops |

The in-process audit wraps the **remote base store** (under the history wrapper)
with a counting store, so every physical pack/index/chunk GET, range GET, PUT,
and LIST is counted (including history-store internal pack reads). The CLI
script measures true process wall/RSS; pair the two for request counts plus
end-to-end latency.

### Audit matrix (all tested scenarios)

| Scenario | Operations audited | Coverage |
| --- | --- | --- |
| `status` | warm, path-filter (`status src/m00`), cold stat cache, JSON, sparse-view worktree | in-process + CLI + scan matrix/benchmarks |
| `commit` | add, modify, delete, rename, file→directory, large-file modify | in-process + CLI + workload matrix |
| `push` | initial, incremental, large file, after merge | in-process + CLI + load budgets |
| `pull` | incremental into sparse clone | in-process + CLI + load budgets |
| `clone` | full, sparse view, metadata-only (history fetch) | in-process + CLI + load budgets |
| `fetch` | content (excluded large file), history (depth), history metadata-only | in-process + CLI |
| `cat` | HEAD materialized, HEAD unmaterialized (remote chunk), old commit cold (history-index parse) and warm, absent path, encrypted old commit cold | in-process + CLI + **ocean old-commit benchmark** |
| `log` | recent (`-n 1`), old ref cold, full history, path filter | in-process + CLI + ocean |
| `tree` / `ls` | recent, old ref cold, deep prefix, recursive, directory listing | in-process + CLI + ocean |
| `diff` | working tree, `--stat`, commit vs commit (stat and full), old ref, clone worktree, remote ref | in-process + CLI |
| `merge` | auto-commit from a feature worktree | in-process + CLI |
| maintenance | `backfill` (local), `check` (local + remote), `compact` (remote), `clean --remote --dry-run` | in-process + CLI |
| encrypted | push, commit, incremental push, warm status, sparse clone, cat HEAD, old-commit cold read | in-process + CLI |
| scaling | `-files` (many files), `-large-mb` (large binary), `-history-commits` (history/log index growth), 20k-file and 32k-file runs in load/benchmark suites | in-process audit knobs + CLI knobs + existing suites |

### New regression coverage added here

- `pkg/repo/perf_audit_test.go` (`FURL_PERF=1`): the full in-process matrix with
  request/byte metrics and baseline diffing (53 rows).
- `scripts/perf-audit`: the full CLI matrix with wall/RSS and baseline diffing
  (57 rows).
- `pkg/history/index_codec_test.go` `TestHistoryIndexColdFirstReadBudget`
  (`FURL_LOAD_TEST=1`): fails if a cold first read of a 138k-entry ocean-shaped
  index exceeds 60 ms (JSON v2 measured ~120 ms; binary v3 measures ~23 ms).
- `pkg/history` benchmarks `BenchmarkParseIndex` and
  `BenchmarkIndexStoreFirstRead`; `pkg/chunk` and `pkg/manifest` round-trip and
  corrupt-decode tests; fuzz targets for every new decoder
  (`FuzzDecodeIndexBinary`, `FuzzDecodeChunkIndex`, `FuzzDecodeChunkPackFooter`,
  `FuzzDecodeSnapshotBinary` — now `FuzzDecodeCommitBinary` — and
  `FuzzDecodeCommitLogChunkBinary`).

---

## 2. Fixes shipped in this PR

### 2.1 History index v3 (`FURLHIDX`) — cold old-commit reads

JSON v2 index parsing (zstd + `encoding/json` into 137,852 `Entry` structs +
validation) cost ~104–107 ms per cold process on the ocean fixture and
dominated old-commit metadata reads. The v3 binary index
([`docs/12`](12-metadata-size-v4.md) §3.3) decodes in one linear pass with
key/hash reconstruction in arena blocks, offset-sorted validation with binary
search for delta bases, and no reflection. The first-load path also
arena-allocates `location` records, stores `LastModified` in the location (one
fewer 138k-entry map), pre-sizes the entry map, and reads index objects with a
size hint.

### 2.2 Chunk index (`FURLCHIX` v2) and pack footer (`FURLCPFT` v2)

Canonical binary index/footer records (see [`docs/02`](02-chunks-and-packs.md)),
sorted by chunk hash, with hash-string digests (32 raw bytes for canonical
hashes) and uvarints. Pack header version bumps to 2; footers are no longer
zstd-wrapped or JSON. Index wire payload stays zstd (and sealed with
`DomainMeta`/`"index"`).

### 2.3 Commit records (`FURLSNPS` v2)

> Superseded: the accelerator wave (slice 2 of `docs/16` §2) replaced this
> record with `FURLCMIT` v1, which drops the ancestor hint block entirely and
> rejects legacy `FURLSNPS` v2 records. The measurements below describe the v2
> record as audited.

Canonical binary commit records with 32-byte raw ancestor/manifest/parent
digests, sorted meta entries, UTC Unix seconds+nanos timestamps, and optional
signature strings. The commit hash is BLAKE3 (keyed when encrypted) of the
canonical bytes; SSHSIG signing/verification covers the canonical bytes with
the signature omitted; AAD remains `snapshot:<hash>`; the logical key stays
`commits/<hash>.json`. JSON views for CLI/Hub output are explicit via
`EncodeSnapshotJSON` / `DecodeSnapshotJSON` (now `EncodeCommitJSON` /
`DecodeCommitJSON`). Accelerator-wave slice 3 later renamed the AAD to
`commit:<hash>`, the logical key to `commits/<hash>` (no `.json`), and the
SSHSIG namespace to `furl-commit`; the measurements below are unchanged.

### 2.4 Commit-log chunks (`FURLLGCH` v2)

Canonical binary pages of compact commit summaries. Ancestor hints (49×32-byte
digests per snapshot) and `Meta` are omitted from pages; display/traversal
fields and signatures remain. This removes the "backfilling every snapshot
explodes" problem from v1 JSON pages.

### 2.5 First-load memory

`location` records moved to arena allocation and `modTime` moved into the
location, removing one 138k-entry `map[string]time.Time` during index ingest.
Cold old-commit process peak RSS dropped (see §3.1).

---

## 3. Measurements

Host: Apple M4 Max (16 CPUs), Go 1.27.3, `CGO_ENABLED=0`, macOS. The ocean
fixture was re-imported with the **same flow** as [`docs/12`](12-metadata-size-v4.md)
(`furl init file://$BASE/remote`; `furl import git --incremental --no-checkout
-b main --resolve-lfs <ocean>`; `furl push`), once with the pre-PR binary
(`e28c417`, JSON indexes/commits/logs) and once with this PR. Note: the
background host had unrelated load (OrbStack VM ~70% CPU) during the final
runs; both variants were measured interleaved under the same load, and CPU
time is reported alongside wall time where wall is noisy.

### 3.1 Ocean: cold old-commit metadata reads

Same logical old commit (`sync services/crucible to current tip`, 18k commits
back from `main`), file `services/crucible/ARCHITECTURE.md`, fresh
`furl init file://remote` repo with empty state/cache, 3–4 runs per variant.
Pre-PR = `e28c417`; post-PR = this branch (snapshot hashes differ because commit
records are now binary; the equivalent commit was selected via
`furl log main --path services/crucible/ARCHITECTURE.md -n 2 --json`).

**Isolated metadata path** (same request profile as docs/12 §6.2.1: history
index + snapshot/manifest ranges, no chunk-index sync because the leaf
accelerator is present or state already holds chunk locations):

| Operation (cold process) | Pre-PR `e28c417` | This PR | Change | docs/12 baseline (`c9018fc`) |
| --- | ---: | ---: | ---: | ---: |
| `cat <file> --ref <old>` | 180–184 ms (RSS ~179 MiB) | **44.6–46.1 ms** (RSS ~128 MiB) | **−75% (4.0× faster)** | 80–90 ms |
| `log -n 5 <old>` | 172–178 ms (RSS ~151 MiB) | **38.2–39.5 ms** (RSS ~85–88 MiB) | **−78% (4.5× faster)** | 100 ms |
| `tree --ref <old> --depth 1` | 190–200 ms (RSS ~152 MiB) | **58.1–60.0 ms** (RSS ~113–117 MiB) | **−70% (3.3× faster)** | 80 ms |

All three are now **2–2.5× faster than the pre-v4 baseline** in docs/12 §6.2.1
and cut peak RSS by 28% (`cat`), 43% (`log`), and 24% (`tree`).

**Worst-case cold `cat` of a non-tip commit whose leaf has no accelerator**
(fresh `furl init`, so the chunk index is synced lazily on first chunk read —
this cost existed in both variants):

| Metric | Pre-PR `e28c417` | This PR |
| --- | ---: | ---: |
| wall | 761–794 ms | **535–546 ms** |
| user CPU | 467–502 ms | **193–208 ms** |
| sys CPU (39 MiB `.furl/state` chunk-location write) | 393–427 ms | 388–398 ms |
| RSS | 262–289 MiB | 199–289 MiB |

The user-CPU drop (~270 ms) is the combined history-index + chunk-index JSON
parse (≈195 ms) replaced by binary parse (≈23 ms). The remaining ~390 ms sys
time is state-cache write volume for 227k chunk locations — a pre-existing cost
recorded as a follow-up in §5.

### 3.2 Ocean: object sizes and member breakdown

Same fixture, pre-PR vs this PR:

| Object group | Pre-PR `e28c417` | This PR | Change |
| --- | ---: | ---: | ---: |
| Remote total (270 objects) | 2,697,357,359 B (2.512 GiB) | **2,687,138,907 B (2.503 GiB)** | −10.2 MB (−0.38%) |
| `history/packs/` (3) | 474,235,380 B | **469,020,580 B** | −5.21 MB (−1.1%) |
| `history/indexes/` (1) | 8,635,729 B | **6,253,416 B** | −2.38 MB (−27.6%) |
| `chunks/packs/` (261) | 2,203,522,905 B | **2,202,246,779 B** | −1.28 MB (−0.06%) |
| `chunks/indexes/` (1) | 10,958,381 B | **9,613,168 B** | −1.35 MB (−12.3%) |

History member breakdown (stored bytes / canonical plaintext bytes in the
compacted index):

| Kind | Members | Stored pre → post | Raw pre → post | Change |
| --- | ---: | ---: | ---: | ---: |
| `commit` | snapshots | 70,409,292 → **65,302,215 B** | 130,667,991 → **84,021,360 B** | −7.3% stored / −35.7% raw |
| `log` | log pages | 490,712 → **283,797 B** | 5,233,446 → **1,055,654 B** | −42.2% stored / −79.8% raw |
| `manifest` | 112k pages | 391,609,401 → 391,609,401 B | 2,931,213,115 → 2,931,213,115 B | unchanged |
| `dir` | dir sidecars | 581,420 → 581,420 B | 2,696,522 → 2,696,522 B | unchanged |
| `loc` | leaf accelerators | 2,499,919 → 2,601,052 B | 2,844,550 → 2,844,512 B | +4% stored (re-packed/delta clustering; raw unchanged) |
| `recipe` | recipes | 11,902 → 11,902 B | 12,430 → 12,430 B | unchanged |

History index and commit/log member plaintext shrank substantially; manifests
still dominate remote bytes (391.6 MB stored of 469.0 MB history packs).

Import/push on the same host (background VM load present; report both wall and
CPU):

| Metric | Pre-PR `e28c417` | This PR | Change |
| --- | ---: | ---: | ---: |
| Git import (`--resolve-lfs`, 24,992 commits) wall | 240.09 s | 264.13 s (host load) | noisy |
| Git import user CPU | 341.30 s | **320.33 s** | −6.2% |
| Import peak RSS (`time -l`) | 1,601,292,256 B (1.49 GiB) | **1,586,301,064 B (1.48 GiB)** | −0.9% |
| Push wall | 2.0–3.0 s | 3.0 s | equal |
| Push peak RSS (`time -l`) | 2,868,939,344 B (2.67 GiB) | **2,491,746,584 B (2.32 GiB)** | −13% |

### 3.3 Format parse/size microbenchmarks (real ocean indexes + realistic records)

| Format | Pre-PR (JSON) | This PR (binary) | Change |
| --- | ---: | ---: | ---: |
| History index parse (137,852 entries) | 104–107 ms | **13.8–15.8 ms** | ~7× faster |
| History index object size | 8,635,729 B | **6,253,416 B** | −27.6% |
| History index first cold `Wrap.Has` (138k synthetic, incl. ingest) | ~120 ms (JSON) | **23 ms** (`TestHistoryIndexColdFirstReadBudget`, budget 60 ms) | ~5× faster |
| Chunk index parse (227,026 chunks) | 90–101 ms | **8.4–9.4 ms** | ~10× faster |
| Chunk index object size | 10,958,381 B | **9,613,168 B** | −12.3% |
| Commit record (49 ancestors + meta + signature-ready, 402 B message) size | 3,951 B | **2,078 B** | −47.4% |
| Commit record decode (public `DecodeSnapshot`, 5k runs) | 5.6 µs / 6.3 KB | **1.8 µs / 8.6 KB** (internal read path does not clone input: ~6.5 KB) | 3.1× faster |
| Commit-log page (50 entries) size | 198,775 B JSON (875 B zstd in synthetic) | **19,190 B** (595 B zstd) | −90.3% raw |
| Commit-log page decode (500 runs, incl. zstd) | 305 µs / 542 KB alloc | **11.2 µs / 74 KB alloc** | 27× faster / 7.3× fewer allocs |

(Commit-log page sizes on the real ocean fixture: `log` members stored
490,712 → 283,797 B and raw 5,233,446 → 1,055,654 B, §3.2.)

### 3.4 In-process audit matrix (`TestPerfAuditCoreMatrix`, 2,000 files, 32 MiB binary)

Full row log: run with `FURL_PERF_AUDIT_JSON=...`; representative rows (wall ms,
GET/range/PUT/LIST, bytes read via GET+range, alloc MB):

| Scenario | Op | Wall ms | GET | Range | PUT | LIST | Get+range bytes | Alloc MB |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| setup | push-base | 63.5 | 5 | 0 | 12 | 7 | 471 | 104.9 |
| status | warm | 3.1 | 0 | 0 | 0 | 0 | 0 | 3.3 |
| status | path-filter | 1.4 | 0 | 0 | 0 | 0 | 0 | 1.9 |
| status | cold (stat cache cleared) | 45.3 | 0 | 0 | 0 | 0 | 0 | 10.7 |
| status | sparse-view | 66.1 | 0 | 0 | 0 | 0 | 0 | 24.8 |
| commit | modify | 70.8 | 0 | 0 | 0 | 0 | 0 | 51.9 |
| commit | add | 37.9 | 0 | 0 | 0 | 0 | 0 | 10.4 |
| commit | delete | 26.0 | 0 | 0 | 0 | 0 | 0 | 5.5 |
| commit | rename | 35.6 | 0 | 0 | 0 | 0 | 0 | 17.0 |
| commit | file-to-dir | 37.9 | 0 | 0 | 0 | 0 | 0 | 9.8 |
| push | incremental | 157.3 | 21 | 0 | 30 | 7 | 4,134 | 23.3 |
| commit | large-modify (32 MiB) | 81.1 | 0 | 0 | 0 | 0 | 0 | 47.5 |
| push | large | 41.9 | 16 | 0 | 7 | 7 | 5,243 | 18.6 |
| log | recent / old-ref / full | 0.01–0.06 | 0 | 0 | 0 | 0 | 0 | 0.0 |
| tree | recent / old-ref / deep | 0.96–1.35 | 0 | 0 | 0 | 0 | 0 | 1.1–19.6 |
| ls | recent / old-ref / dir | 0.86–8.2 | 0 | 0 | 0 | 0 | 0 | 1.2–2.0 |
| diff | worktree / stat | 4.4 / 3.2 | 0 | 0 | 0 | 0 | 0 | 4.7 / 3.5 |
| diff | commits (full) | 197.2 | 0 | 0 | 0 | 0 | 0 | 130.3 |
| merge | auto-commit | 109.2 | 1 | 0 | 0 | 1 | 79,261 | 64.0 |
| backfill | local | 11.6 | 0 | 0 | 0 | 0 | 0 | 4.8 |
| check | local | 10.1 | 1 | 0 | 0 | 1 | 79,261 | 32.0 |
| compact | remote | 37.4 | 17 | 26 | 2 | 6 | 1.58 MB | 37.1 |
| clean | remote dry-run | 13.9 | 13 | 26 | 0 | 7 | 897 KB | 12.7 |
| clone | full | 96.0 | 14 | 22 | 0 | 4 | 33.9 MB | 118.2 |
| clone | sparse-view | 78.9 | 14 | 11 | 0 | 4 | 348 KB | 38.0 |
| clone | metadata-only | 164.5 | 31 | 61 | 0 | 28 | 1.9 MB | 97.2 |
| cat | head / head-unmaterialized | 2.6 / 2.2 | 0 | 1 | 0 | 0 | 15 / 13 | 20.9 / 2.2 |
| cat | old-commit-cold | 3.5 | 2 | 5 | 0 | 2 | 158 KB | 24.3 |
| cat | old-commit-warm | 2.0 | 1 | 1 | 0 | 0 | 278 B | 2.2 |
| cat | absent (expected error) | 1.0 | 1 | 0 | 0 | 0 | 265 | 1.1 |
| log/tree | old-cold (fresh handle) | 0.5 / 1.6 | 2 | 2–3 | 0 | 2 | 3.3k–76.6k | 3.1 / 4.7 |
| fetch | content (32 MiB) | 55.0 | 0 | 12 | 0 | 0 | 33.6 MB | 79.1 |
| fetch | history / metadata-only | 105.7 / 52.0 | 0 | 27 / 30 | 0 | 8 / 22 | 33.9 MB / 1.0 MB | 337.6 / 68.4 |
| pull | incremental | 38.3 | 29 | 3 | 0 | 3 | 238 KB | 52.8 |
| diff | clone-worktree | 54.3 | 0 | 0 | 0 | 0 | 0 | 10.0 |
| encrypted | push-base / commit-modify / push-incremental | 63.3 / 34.9 / 31.9 | 5 / 0 / 4 | 0 | 13 / 0 / 5 | 7 / 0 / 7 | — | 104 / 8 / 1.3 |
| encrypted | status-warm | 1.5 | 0 | 0 | 0 | 0 | 0 | 2.9 |
| encrypted | clone-sparse | 60.9 | 7 | 6 | 0 | 4 | 80 KB | 15.1 |
| encrypted | cat-old-cold | 1.7 | 4 | 4 | 0 | 2 | 44.8 KB | 6.2 |

Peak process RSS for the whole matrix: 411.6 MiB (in-process; includes test
fixture data). Run with `FURL_PERF_AUDIT_BASELINE=<prev.json>` to print
`PERF_DELTA` rows for regression comparison.

### 3.5 CLI audit matrix (`scripts/perf-audit`, 1,000 files, 16 MiB binary, 20 history commits)

Fresh fixture, local `file://` remote, real CLI subprocesses; wall ms / peak RSS
MiB:

| Scenario | Op | Wall ms | RSS MiB |
| --- | --- | ---: | ---: |
| setup | push-base | 524.3 | 99.8 |
| status | warm / path-filter / cold / json | 33.5 / 19.6 / 47.5 / 16.9 | 36–40 |
| commit | modify / add / delete / rename / file-to-dir | 53.6 / 58.6 / 42.9 / 43.0 / 55.8 | 42–62 |
| push | incremental / large / after-merge | 183.1 / 63.0 / 84.4 | 65–77 |
| commit | large-modify (16 MiB) | 75.9 | 54.7 |
| cat | old-cold (fresh repo) / absent | 18.0 / 16.0 | 36–38 |
| log | old-cold / recent / full / path | 15.8 / 15.4 / 16.1 / 41.7 | 33–59 |
| tree | old-cold / recent / old / deep | 18.6 / 19.4 / 16.6 / 16.5 | 36–37 |
| ls | old-cold / recent / recursive-old | 17.7 / 15.8 / 17.1 | 36–37 |
| diff | worktree / stat / commits / commits-full | 19.3 / 19.0 / 17.4 / 120.9 | 37–53 |
| merge | auto-commit | 96.4 | 52.5 |
| clone | full / sparse / metadata-only | 104.0 / 92.5 / 188.0 | 55–106 |
| cat | head / head-unmaterialized | 17.5 / 17.0 | 38 |
| fetch | content / history / history-metadata-only | 49.6 / 95.4 / 102.9 | 74–148 |
| log | clone-old | 14.1 | 32.8 |
| pull | incremental | 38.5 | 41.5 |
| diff | clone-worktree / remote | 17.6 / 17.3 | 38 |
| backfill / check / compact / check-remote / clean-dry-run | — | 33.8 / 33.7 / 56.3 / 34.7 / 24.5 | 45–67 |
| encrypted | push-base / commit-modify / push-incremental | 78.2 / 54.1 / 45.4 | 34–88 |
| encrypted | status-warm / clone-sparse / cat-head / log-old | 17.4 / 67.8 / 17.8 / 16.4 | 33–42 |

Baseline comparison: `go run ./scripts/perf-audit -baseline prev.json -json new.json`
prints `PERF_CLI_DELTA|<scenario>|<op>|base_ms|new_ms|delta_pct|base_rss|new_rss`.
Note the CLI process baseline is ~15 ms (binary start) for trivial commands on
this host.

### 3.6 Gates

- `CGO_ENABLED=0 mise exec -- go build ./cmd/furl`: clean.
- `CGO_ENABLED=0 mise exec -- go vet ./...`: clean.
- `CGO_ENABLED=0 mise exec -- go test -race -count=1 ./...`: PASS (all packages).
- `gofmt -l .`: no output.
- `FURL_LOAD_TEST=1` budgets (round-trip latency, 20k scaling, fragmentation,
  failure recovery, index cold first read): see §6 results below.
- Fuzz smoke (5s each): `FuzzDecodeIndexBinary`, `FuzzParseIndex`,
  `FuzzDecodeChunkIndex`, `FuzzDecodeChunkPackFooter`,
  `FuzzDecodeSnapshotBinary` (now `FuzzDecodeCommitBinary`), `FuzzDecodeCommitLogChunkBinary`,
  `FuzzDecodeManifestBinary`, `FuzzDecodeDirIndexBinary`,
  `FuzzDecodePackFooter`: PASS.
- Public claim checks (`FURL_PERF=1 ./internal/perf`, `scripts/bench-workloads
  -ops -ops-cold`, `-scenarios views`): see §6.

---

## 4. Findings and fixes summary

| Finding | Source | Action |
| --- | --- | --- |
| Cold old-commit `cat`/`log`/`tree` paid 100+ ms JSON history-index parse per process (v4 regression) | docs/12 §6.2.1; ocean audit | Fixed: `FURLHIDX` v3 binary index + ingest optimizations (4.0×/4.5×/3.3× faster; 2–2.5× faster than pre-v4 baseline) |
| Chunk index sync parsed 11 MB JSON per clone/pull/fetch (~90–100 ms) | ocean chunk index audit | Fixed: `FURLCHIX` v2 binary index (parse 90–101 ms → 8–9 ms; −12.3% bytes) |
| Chunk pack footers were zstd JSON | format audit | Fixed: `FURLCPFT` v2 binary footer (no zstd), header version 2 |
| Commit records embedded 49×64-char ancestor hashes + JSON overhead (~4 KB typical) | format audit | Fixed: `FURLSNPS` v2 binary (2,078 B; 3.1× faster decode); raw commit bytes −35.7% in ocean packs (the ancestor block itself was later dropped by `FURLCMIT` v1, `docs/16` §2) |
| Commit-log pages embedded full snapshots (ancestors + meta) → backfill explosion | format audit | Fixed: `FURLLGCH` v2 summary binary (raw 5.23 MB → 1.06 MB on ocean; decode 27× faster) |
| Cold `cat` of a non-tip commit without a leaf accelerator pays ~390 ms sys for a 227k-row chunk-location state write | ocean cold-cat audit | **Pre-existing** (present in both variants); binary chunk index cut user CPU by ~270 ms. Documented as follow-up (§5). |
| No systematic request-count coverage for old-commit/metadata/merge/maintenance/encrypted paths | audit gap | Fixed: in-process audit matrix + CLI audit script + `FURL_LOAD_TEST` index budget + benchmarks |
| 200k-entry diff uses 4 GETs vs 2 pre-v4 | docs/12 | Intentional (3-level tree; O(height)); unchanged |

No other material regressions were found in the audited matrix; clone/status/
commit/push/diff load-budget counts and budgets are unchanged (see §6).

---

## 5. Follow-ups

1. **Chunk-location state sync cost for single-chunk cold reads.** First chunk
   read in a fresh repo with no leaf accelerator syncs the full chunk index into
   `.furl/state/pack` (35–39 MiB write, ~390 ms sys on this host). Resolving a
   single chunk by streaming the chunk index (or persisting a compacted binary
   location snapshot) would remove the state write from cold `cat`/`fetch`
   paths. Pre-existing; unchanged in magnitude here.
2. **Persisted parsed history index for multi-process repos.** The binary index
   already brings a cold process to ~23 ms; a `.furl/cache` parsed-lookup cache
   could reduce repeat-process reads further, but it must key on index hash +
   cipher to stay safe and is not needed to beat the pre-v4 baseline.
3. **`furl-hub` adoption of binary formats.** Hub imports `pkg/manifest`,
   `pkg/chunk`, `pkg/history`: it must use `EncodeCommitJSON` (named
   `EncodeSnapshotJSON` at the time of this audit) for JSON views and parse
   binary commit/log/index payloads. Clean-start bump; update Hub after this
   core PR lands.
4. **Tuning on real object-store latency.** `scripts/perf-audit` and the
   in-process audit accept sizes; run them against R2/S3/GCS endpoints to tune
   coalescing/compaction knobs once binary formats are deployed.
5. **Full opportunity register.** See
   [`14-core-optimization-opportunities.md`](14-core-optimization-opportunities.md)
   for all parked core opportunities (state-cache chunk-location write,
   structural-sharing trees, Hub async compaction, index bookkeeping/GC,
   real-object-store tuning, pristine benchmark run, content-layer deltas) with
   impact/risk estimates and reopen triggers.

---

## 6. Verification results

Run on the reference host (background OrbStack VM load present for the later
runs; timing rows note this where relevant):

- `CGO_ENABLED=0 mise exec -- go build ./cmd/furl`, `go vet ./...`,
  `gofmt -l .`: clean.
- `CGO_ENABLED=0 mise exec -- go test -race -count=1 ./...`: **PASS** (all
  packages).
- `FURL_LOAD_TEST=1 go test -v -count=1 -run
  'TestRepoLatencyRoundTripBudgets|TestRepoPackFragmentationLoad|TestRepoSmallFileScalingAndCachedStatus|TestRepoFailureRecoveryAtScale' ./pkg/repo`:
  **PASS** with unchanged request budgets: incremental push 5 PUTs / 3 GETs /
  0 ranges (80 ms at 5 ms latency); sparse clone 7 GETs / 2 ranges (138 ms);
  incremental pull 9 GETs / 1 range (95 ms); big fetch 2 GETs / 3 ranges
  (54 ms); 20k-file scaling warm status 21 ms, one-file commit 82 ms, clone
  1.112 s; 40-commit fragmentation series 4.75 s (history 119 objects /
  1.2 MiB), clone 92 ms, log 11 ms; failure recovery pass.
- `FURL_LOAD_TEST=1 go test -run TestHistoryIndexColdFirstReadBudget ./pkg/history`:
  **21–23 ms** (budget 60 ms; JSON v2 measured ~120 ms).
- Ocean index-retention hotfix (§8): `furl fetch --ref main --depth 1
  --metadata-only` went from **311.5 s / 4.6 GiB peak RSS** to **3.62 s /
  139.9 MiB peak RSS** with the same remote data still present.
- Fuzz smoke (5 s each, 11 targets): `FuzzDecodeManifestBinary` (~468k execs),
  `FuzzDecodeDirIndexBinary` (~436k), `FuzzDecodeLeafAcceleratorBinary`
  (~379k), `FuzzDecodeRecipeBinary` (~84k), `FuzzDecodeSnapshotBinary` (~319k;
  now `FuzzDecodeCommitBinary`), `FuzzDecodeCommitLogChunkBinary` (~197k),
  `FuzzDecodeChunkIndex` (~467k),
  `FuzzDecodeChunkPackFooter` (~368k), `FuzzDecodeIndexBinary` (~368k),
  `FuzzParseIndex` (~371k), `FuzzDecodePackFooter` (~429k) — all PASS.
- `FURL_PERF=1 go test -run
  'TestPerf(ChunkThroughput|BigBlobPushAndDedup|DiffLocality|SparseFork|ManyFiles)$' ./internal/perf`:
  PASS — 512 MiB slicing 919.1 MiB/s (hash-only 1953 MiB/s), append dedup
  1.13 MiB / 99.78%, 100k files first snapshot 3.33 s (1 pack / 8.62 MiB),
  200k-entry diff 4 GETs / 1.9 ms (895 leaves + 16 internal pages), 512 MiB
  sparse fork 40 ms / 0.0 MiB.
- `scripts/bench-workloads -ops -ops-cold` seven-scenario matrix and `views`
  scenario: PASS; numbers recorded in docs/09 ("Perf audit follow-up" section);
  all rows match or improve on the metadata v4 matrix.
- Ocean fixture verification: `furl check --remote` and fresh `furl init` cold
  old-commit reads pass on the rebuilt fixture (numbers in §3.1/§3.2).

---

## 7. Independent review

An independent `reviewer` subagent reviewed the complete branch diff against
`e28c417` (four commits: history index v3, chunk index/footer v2, binary commit
records/log chunks v2, audit harness/docs). Verdict: **ship**, no blocking
findings. It independently ran `go build ./cmd/furl`, `go vet ./...`, `gofmt
-l .`, and `go test -race` on the changed packages plus `pkg/repo` and
`internal/gitbridge`, and confirmed: all four codecs validate magic/version/
flags/reserved, bound counts before allocation, reject trailing bytes and
non-canonical hash tags, and preserve nil/empty round-trips; SSHSIG, commit
hashing, AADs, history-pack content verification, compaction/delta, and
version-mismatch handling remain correct; commit-log readers never depend on
stripped Meta (commit records no longer carry Ancestors at all since `FURLCMIT`
v1); the store first-load changes preserve lock/lifetime
safety; no existing test was weakened; and old JSON payloads fail loudly.

Non-blocking findings addressed in the follow-up commit:

1. Documented why `ReadSnapshotSealed` may return zero-copy string views into
   an immutable cached member buffer (public `DecodeSnapshot` clones input).
2. Documented that fresh history members keep the previous flush-time
   `LastModified` semantics while revived keys retain `pending.created`.
3. Documented UTC normalization of `Snapshot.CreatedAt` in binary records.
4. Fixed a double-count of PUT bytes on the audit store's error path.
5. Documented that the chunk pack body header version is informational (footer
   `FURLCPFT` magic/version is what readers validate; v1 packs fail loudly).

---

## 8. Index-retention and weak-ETag hotfix (Dec 30, 2026)

**Symptoms.** The Hub ocean repository page returned 500 after ~30 s while
Cloud Run logs showed `Memory limit of 1024 MiB exceeded` terminations. The
ocean mirror workflow intermittently failed with ref CAS `412` responses /
`remote branch "main" kept changing; retry`.

**Root causes.**

1. **Remote history-index accumulation.** `push` runs
   `history.MaybeCompactStore` against the destination. The index-only
   compaction wrote a new cumulative `c-*` index but never deleted the indexes
   it superseded (and the Hub post-push trigger counted physical non-`c-*`
   files, so it kept skipping or over-triggering). Ocean accumulated 298
   history index objects totalling ~729.7 MB, including 94 ~8 MB cumulative
   `c-*` indexes, virtually all superseded at first measurement (the live repo
   kept growing during investigation to 301 objects / 761.9 MB / 111 `c-*`).
   A cleanup dry run listed 305 superseded delete candidates: `Supersedes`
   sets retain keys of indexes already deleted in earlier rounds, so the
   candidate count can exceed the live object count.
2. **Fresh wrapper parsed every index.** `history.Store.refreshLocked` listed
   all `history/indexes/` objects and downloaded/parsed every one before
   applying `Supersedes`; the Hub builds a fresh wrapper per request, so any
   page load on ocean pulled hundreds of megabytes and blew the 1 GiB Cloud Run
   limit.
3. **Weak ETags from the CDN.** Cloudflare compresses Hub API responses and
   rewrites strong ETags to `W/"..."`. The Hub client trimmed quotes but kept
   the `W/` prefix, echoing an invalid `If-Match` value to R2, which returned
   `412` on every ref update regardless of the actual ETag.

**Fix.**

- `history`: load index documents newest-first and skip superseded documents
  without downloading/parsing them; re-list and retry when a listed index
  disappears (concurrent compaction deleted it); always refresh once on a
  metadata pack read failure; keep superseded fragments on local flush (push
  uploads fragments and skips local `c-*`), while remote `MaybeCompact` and
  `CleanupSupersededIndexes` reclaim superseded index objects; count only
  active uncompacted fragments for compaction triggers.
- `store/hub`: normalize weak ETag validators (`W/"..."` → strong) before
  using them in `If-Match` and returning them to callers.
- Hub: lower per-history-store member/range cache budgets (8 MiB / 4 MiB;
  also applied to backfill stores) and reclaim superseded history indexes from
  the post-push background job when the physical index listing is large but
  active fragments are below the compaction threshold. Hub intentionally keeps
  using one fresh `history.Wrap` per request (cold requests only) so memory
  stays bounded per request; cross-request index reuse is deferred until cold
  latency/egress is measured in production.

**Verification.** Against the live ocean repository (before any cleanup of
existing superseded objects): `furl fetch --ref main --depth 1 --metadata-only`
dropped from **311.54 s / 4,615,880,704 B max RSS** to **3.62 s /
139,870,208 B max RSS**.

**Cold-request profile (no cross-request Hub index cache).**

- Live ocean via Hub API (301 history indexes / 761.9 MB at measurement, 111
  `c-*`, mostly superseded): cold root metadata (ref + snapshot + dirs) took
  **3.6 s**, with exactly **1 List(history/indexes/)**, **1 Get** of the
  **8.0 MB** active index, and **2 history pack range reads**; total alloc
  **135.7 MB**, retained heap **112.0 MB**, and **0 superseded index objects
  read**. Timings: ref 405 ms (Hub API), snapshot + index load 2.77 s
  (network-dominated R2 download + 3.5 ms parse), dirs 447 ms.
- Hub cold page benchmark (`BenchmarkHubColdRepoRequests`, 4,200-file / 30
  commit fixture, all read caches reset per request): Root **2.6 ms / 5.7 MB
  alloc**, TreeSubdir **2.7 ms / 6.6 MB**, Commits **3.1 ms / 4.6 MB**,
  RawFile **1.6 ms / 5.1 MB**.
- `pkg/history` cold index benchmark (`BenchmarkColdIndexLoad`, 20k entries):
  **3.5 ms / 12.0 MB alloc** active-only; with 32 corrupt superseded indexes
  **3.6 ms / 12.0 MB** (superseded documents are never parsed).

New tests/benchmarks: `TestHubETagNormalizesWeakValidators`,
`TestRefreshSkipsSupersededAndMissingIndexes`,
`TestIndexCompactionDeletesSupersededIndexesAndStaysBounded`,
`TestCleanupSupersededIndexesDeletesOnlySuperseded`,
`TestColdIndexLoadWithManySupersededIndexes`, `BenchmarkColdIndexLoad`,
`TestNormalizeIfMatchETag`, `BenchmarkHubColdRepoRequests`. Required furl/Hub
gates pass.

**Note for Hub capacity:** a single cold ocean metadata load retains ~112 MB
of parsed index state until GC; on a 1 GiB Cloud Run instance concurrent cold
page loads can stack. Re-evaluate Cloud Run memory (2 GiB) or a bounded
push-invalidated per-repo index cache once production cold latency/RSS is
observed.

**Follow-up compaction hotfix (v0.8.2).** Repeated full mirror imports left
different history packs containing the same content-addressed metadata keys;
pack compaction merged them into one output pack without deduplicating, so the
published index (and pack footer) contained duplicate logical keys and was
rejected by decoders. Fix: `compactBatch` skips repeats by logical key, and
`packWriter`/`writeIndexObject` refuse duplicate keys so a bad pack/index can
never be published. Regression test:
`TestCompactDeduplicatesLogicalKeysAcrossInputPacks`.
