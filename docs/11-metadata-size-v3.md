# 11 — History Metadata Size Reduction (Manifest v2 + Chunk-List Recipes)

Status: **implemented** on top of the v2 packed history layout (`docs/10`), and subsequently extended by the v4 metadata overhaul ([`12-metadata-size-v4.md`](12-metadata-size-v4.md): 3-level small-page manifest tree, plaintext/delta history packs, range coalescing, geometric compaction).
Clean-start format change: manifests bump `FURLMFMT` wire version to 2, dirs to
`FURLDIRM` v3, leaf accelerators to `FURLLOCA` v3, and add `FURLRCPE` recipe
objects (history kind `recipe`). There are no legacy shims; pre-release buckets
are reset.

---

## 1. Baseline profile (ocean, local `file://` remote)

Measured on the local `ocean` checkout (`main` + 23 tags: 24,992 commits,
`--resolve-lfs`, 222,329 blobs chunked, 72,057 reused), Apple M4 Max/16 CPU,
Go 1.27.3, `CGO_ENABLED=0`, using the exact v2 baseline binary
(`7d2ea3e`, PR #133):

```sh
furl init file://$BASE/remote
furl import git --incremental --no-checkout -b main --resolve-lfs /Users/taylorsather/src/ocean
furl push
```

| Stage / object group | Baseline |
| --- | ---: |
| Git import wall time | **368.0 s** (~6m08s; previous run on a quieter host was 5m20s) |
| Remote total | 567 objects / **12,232,297,171 B (11.392 GiB)** |
| `chunks/packs/` | 261 packs / 2,203,522,905 B (2.052 GiB) |
| `chunks/indexes/` | 1 object / 10,958,381 B |
| `history/packs/` | 150 packs / **10,008,268,536 B (9.321 GiB)**, avg 66.7 MB |
| `history/indexes/` | 151 objects / 9,542,383 B |

### History pack member breakdown (baseline)

Parsing every history pack footer and decompressing/decoding every manifest
member:

| Member kind | Count | Stored bytes | Share of history packs |
| --- | ---: | ---: | ---: |
| `manifest` | 68,821 | 9,868,611,588 B (9.190 GiB) | **98.6%** |
| `commit` | 24,993 | 130,667,991 B (0.122 GiB) | 1.3% |
| `loc` | 42 | 2,913,778 B | <0.1% |
| `log` | 24 | 602,085 B | <0.1% |
| `dir` | 25 | 751,251 B | <0.1% |

Manifest members: 24,902 roots + 43,919 leaves/inline pages, holding
**113,552,476 entries** and **114,925,084 chunk hashes**. Manifest bytes were
24.02 GiB uncompressed → 9.19 GiB stored (zstd ratio 2.613).

Entry chunk-count distribution was overwhelmingly single-chunk:

| chunks per entry | entries | old hex chunk-hash bytes |
| ---: | ---: | ---: |
| 1 | 112,408,881 | 7,194,168,384 |
| 2 | 893,103 | 114,317,184 |
| 0 | 100,606 | 0 |
| 3 | 82,162 | 15,775,104 |
| 5 | 18,730 | 5,993,600 |
| 4 | 16,878 | 4,320,768 |
| 10 | 12,779 | 8,178,560 |
| 8 | 3,502 | 1,793,024 |
| 14 | 3,087 | 2,765,952 |
| 13 | 3,087 | 2,568,384 |
| >16 | 411 | <0.5 MB |

Blob-size buckets: 96.5M entries ≤16 KiB, 14.6M ≤64 KiB, 2.14M ≤256 KiB,
292k ≤1 MiB, 57k ≤4 MiB, 168 ≤16 MiB, none >64 MiB. Only 411 manifest entries
had more than 16 chunks, so per-file recipe indirection is a small win on this
particular repo (461 KB of inline chunk lists) but isolates pathological large
chunk lists for general workloads; the dominant win is the manifest v2 wire
encoding: binary 32-byte digests and **elided (re-derived) file hashes**.

Manifest leaf shape: leaves held 1,558–4,096 entries, max 4,096 entries /
4,211 chunks / 1.22 MB uncompressed baseline; encoded leaves were ~161 KB
compressed at 2,048 entries. Normal leaf counts must not change.

---

## 2. Design

### 2.1 Binary 32-byte digests (`FURLMFMT` v2, `FURLDIRM` v3, `FURLLOCA` v3)

All digest fields use a tagged hash-string encoding (`codec.go`):

- `tag 0`: empty string.
- `tag 1`: 32 raw digest bytes; decoded to canonical lowercase 64-char hex.
- `tag 2`: u32 length + UTF-8 string for non-canonical/synthetic values; tag 2
  is rejected if it would have encoded as tag 1 (unique canonical encoding).

Chunk hash lists use a mode byte (`0` = `count*32` raw digest bytes; `1` =
per-chunk hash-strings, only when at least one value is non-canonical).

This halves uncompressed digest bytes and removes the zstd literal overhead of
ASCII hex; hash-heavy manifests compress ~15–20% smaller from binary digests
alone.

### 2.2 Elided `file_hash` (derived on decode)

`file_hash` is already defined as `BLAKE3` over the concatenated 32-byte chunk
digests (and `BLAKE3(link_target)` for symlinks/empty files). In v2, the entry
record sets flag bit 1 and omits `file_hash` whenever the encoder can verify
that the stored `file_hash` equals the derived digest (all real single- and
multi-chunk entries). The decoder derives it from the inline raw chunk digests
or link target. Non-canonical/synthetic `file_hash` values stay explicit so
existing APIs and test fixtures round-trip exactly. Recipe-backed entries keep
`file_hash` explicit. This removes the second 32-byte random digest per entry,
the single largest remaining metadata field.

### 2.3 Chunk-list recipes (`FURLRCPE`, history kind `recipe`)

Entries with more than `RecipeChunkThreshold` (16) chunk hashes store the list
once in an immutable content-addressed recipe at logical key
`manifests/<recipeHash>.rcp` (the manifest metadata namespace, so history
packs, Hub key/cache prefixes, push/clone replication, and clean/backfill
prefix handling stay coherent without a new top-level prefix). Recipe bytes are
uncompressed canonical binary:

```text
8B magic "FURLRCPE" | u32 version=1 | u32 reserved=0 | u32 chunk_count |
u8 chunk_list_mode | chunk list data
```

Digest = BLAKE3 of uncompressed bytes (keyed BLAKE3 when encrypted), AAD
`recipe:<hash>` on encrypted repos. `LoadSealed` resolves recipes into
`Entry.Chunks` (keeping `Entry.RecipeHash()`), `Decode` returns the unresolved
wire form, `PersistAll*` writes recipes before the manifests that reference
them, and copy paths (clone metadata copy, fetch-history, secondary-remote
cache) copy referenced recipes alongside manifests. `Clean` marks recipes live
from loaded entries and only tombstones unreachable recipes; `Check` verifies
them because `LoadSealed` resolves and validates the recipe digest.

### 2.4 Payload-bounded leaf splitting

`MaxLeafEncodedBytes` (1 MiB) is a pathological cap in addition to the existing
path-hash boundary (`SplitMask`), `MaxLeafEntries` (4,096), and
`InlineMaxEntries` (2,048). Normal 2,048–4,096 entry leaves are ~100–550 KiB
encoded, so their boundaries and leaf count are unchanged; only when adding an
entry would exceed the budget does a leaf split early (and a single oversized
entry is isolated into its own leaf). `pkg/manifest/recipe_test.go` asserts
normal manifests keep the exact reference leaf count and that pathological
16-chunk-entry leaves split under the budget.

---

## 3. Measured after (same host, same ocean repo)

Re-running the exact baseline flow with the v2 manifest codec (same ocean
checkout, same host, local `file://` remote; the `main` ref hash differs only
because commit records point at the new manifest hashes):

| Stage / object group | Baseline | After (manifest v2) | Change |
| --- | ---: | ---: | ---: |
| Git import wall time | 368.0 s | **382.0 s** | +14.0 s (+3.8%; encode-time digest/derivation verification) |
| Local `file://` push wall time | ~9–10 s | **7 s** | −2–3 s (38.5% fewer bytes) |
| Remote total | 567 objects / 12,232,297,171 B (11.392 GiB) | **427 objects / 7,523,998,324 B (7.007 GiB)** | **−24.7% objects, −38.5% bytes** |
| `chunks/packs/` | 261 / 2,203,522,905 B (2.052 GiB) | 261 / 2,203,522,905 B (2.052 GiB) | identical |
| `chunks/indexes/` | 1 / 10,958,381 B | 1 / 10,958,381 B | identical |
| `history/packs/` | 150 / **10,008,268,536 B (9.321 GiB)** | **80 / 5,300,064,730 B (4.936 GiB)** | **−47.0% bytes (1.89× smaller), 47% fewer packs** |
| `history/indexes/` | 151 / 9,542,383 B | 81 / 9,447,349 B | 81 objects / 9.45 MB |

History pack member breakdown after:

| Member kind | Count | Stored bytes | Share |
| --- | ---: | ---: | ---: |
| `manifest` | 68,821 | 5,160,682,261 B (4.807 GiB) | **97.4%** |
| `commit` | 24,993 | 130,667,991 B (0.122 GiB) | 2.5% |
| `loc` | 42 | 2,660,827 B | 0.1% |
| `log` | 24 | 601,819 B | <0.1% |
| `dir` | 25 | 750,438 B | <0.1% |
| `recipe` | 22 | 12,430 B | <0.1% |

Manifest members: 24,902 roots + 43,919 leaves/inline pages (same counts),
113,552,476 entries. Manifest stored bytes fell **9,868,611,588 → 5,160,682,261
B (−47.7%, 1.91× smaller)**; uncompressed bytes fell 25,791,139,440 →
14,150,509,870 B (−45.1%). Average manifest member 140.0 KiB → 73.2 KiB. The
leaf entry-count histogram is unchanged (24,864 / 1,558 / 6,765 / 9,299 /
26,335 leaves in the same buckets), confirming normal leaf boundaries/round
trips did not shrink or split; max leaf uncompressed fell 1,221,779 →
803,447 B. Chunk packs are byte-identical because chunking/staging is
unchanged. 22 unique chunk-list recipes were created (12 KB total) for the 411
ocean entries over the 16-chunk threshold.

The ~4% import-time increase is the CPU cost of verifying each entry's derived
`file_hash` before eliding it (plus the tiny recipe bookkeeping); it bought a
47% metadata reduction and did not regress the local scan/commit/round-trip
budgets below.

---

## 4. Gates and verification

Re-run after the format change:

```sh
CGO_ENABLED=0 mise exec -- go build ./cmd/furl
CGO_ENABLED=0 mise exec -- go vet ./...
CGO_ENABLED=0 mise exec -- go test -race -count=1 ./...
gofmt -l .

# round-trip / load budgets
FURL_LOAD_TEST=1 CGO_ENABLED=0 mise exec -- go test -v -count=1 \
  -run 'TestRepoLatencyRoundTripBudgets|TestRepoPackFragmentationLoad' ./pkg/repo

# CLI/Git matrix
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -scenarios small-files,wide-files,deep-files,skewed-files,unicode-files,ignored-heavy,chunk-heavy \
  -ops -ops-cold

# docs/09 public-claim commands
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -scenarios small-files -small-files 32381 -ops -ops-cold
FURL_PERF=1 CGO_ENABLED=0 mise exec -- go test -v -count=1 \
  -run 'TestPerf(ChunkThroughput|BigBlobPushAndDedup|DiffLocality|SparseFork|ManyFiles)$' \
  ./internal/perf
CGO_ENABLED=0 mise exec -- go run ./scripts/bench-workloads \
  -scenarios views -ops -ops-cold -skip-git
```

### Gate results (same host, Go 1.27.3, `CGO_ENABLED=0`)

- `go build ./cmd/furl`, `go vet ./...`, `gofmt -l .`: clean.
- `go test -race -count=1 ./...`: **PASS** (all packages).
- `FURL_LOAD_TEST=1 go test -run 'TestRepoLatencyRoundTripBudgets|TestRepoPackFragmentationLoad' ./pkg/repo`: **PASS**.
  Incremental push: 5 PUTs, 3 GETs. Sparse clone: 7 GETs / 2 ranges.
  Incremental pull: 9 GETs / 1 range. Fetch big: 2 GETs / 3 ranges — all far
  under budgets (`Puts ≤ 16`, `Gets ≤ 10`, `Gets+Ranges ≤ 20`; clone
  `Puts=0`, `Gets ≤ 50`, `Ranges ≤ 12`; pull `Puts=0`, `Gets ≤ 40`,
  `Ranges ≤ 8`; fetch `Gets ≤ 40`, `Ranges ≤ 12`).
- `TestRepoSmallFileScalingAndCachedStatus` + `TestRepoFailureRecoveryAtScale`
  (opt-in load): **PASS**; 20k warm status 19 ms, one-file commit 78 ms, clone
  1.57 s.
- `internal/perf` public-claim run (`FURL_PERF=1`): 512 MiB slicing 869.7
  MiB/s, append dedup 1.13 MiB / 99.78%, 100k files 3.05 s, 200k-entry diff
  **2 GETs / 1.2 ms / 109 pages** (unchanged), 512 MiB sparse fork **40 ms /
  0.0 MiB**.
- `scripts/bench-workloads -scenarios ... -ops -ops-cold` re-run: status
  ~16–35 ms, commit ~50–100 ms, push ~130–160 ms, diff ~18–30 ms, log
  ~15–17 ms; clone and some cold-status/commit rows were noisy because an
  unrelated OrbStack VM and test process were consuming CPU during the run
  (load average ~4.6; Git rows were noisy too). Key non-IO timings match the
  v2 baseline in `docs/09`.
- Public-claim commands in `docs/09`: 32,381-file warm status 46 ms, cold
  status 478 ms, one-file commit 133 ms; 512 MiB slicing 869.7 MiB/s; 200k
  diff 2 GETs / 1.2 ms; sparse fork 40 ms / 0.0 MiB. (Clone wall times were
  noisy under the same host load; see `docs/09` for the fresh table.)
