# 12 — History Metadata v4 (3-level Prolly tree, delta packs, range coalescing, compaction)

Status: **implemented**. Clean-start format change: manifest tree bumps
`FURLMFMT` to v3, history packs to `FURLHIST` v2. The follow-up performance
audit PR ([`13-perf-audit.md`](13-perf-audit.md)) bumps the cumulative history
index to canonical binary `FURLHIDX` v3 (fixing the cold old-commit read
regression documented in §6.2.1) and binarizes chunk indexes (`FURLCHIX` v2),
chunk pack footers (`FURLCPFT` v2), commit records (`FURLSNPS` v2; later
replaced by `FURLCMIT` v1 without ancestor hints — [`docs/16`](16-commit-graph-and-accelerators.md) §2),
and commit-log chunks (`FURLLGCH` v2). There are no legacy shims; pre-release
buckets are reset. Built on top of [`11-metadata-size-v3.md`](11-metadata-size-v3.md)
and [`10-blob-layout-v2.md`](10-blob-layout-v2.md).

---

## 1. Goals

Baseline at `c9018fc` (manifest v2 + packed history v2), ocean local
`file://` remote (`--resolve-lfs`, ~25k commits):

| Stage / object group | Baseline |
| --- | ---: |
| Git import wall time | 382.0 s |
| Local `file://` push wall time | 7 s |
| Remote total | 427 objects / 7,523,998,324 B (7.007 GiB) |
| `history/packs/` | 80 packs / **5,300,064,730 B (4.936 GiB)** |
| `history/indexes/` | 81 objects / 9,447,349 B |

Target: history metadata comfortably under 1 GB, without regressing
clone/pull/status/commit/diff latency or breaking existing `FURL_LOAD_TEST`
round-trip budgets.

The v4 overhaul has four parts:

1. **3-level content-defined Prolly manifest tree with small pages** — ~256
   entry leaves, ~64-child internal pages, small root; fast small commits,
   small roots, much less repeated entry data per changed leaf.
2. **Pack-level delta/dictionary compression on canonical plaintext** — pack
   v2 stores canonical plaintext member bytes (+ codec/sealing metadata),
   compresses full members, and optionally delta-encodes members against an
   earlier base in the same pack using zstd raw-dictionary mode with bounded
   chain depth. Delta never runs on commit critical-path writes; it is used by
   cold-history compaction.
3. **Metadata range coalescing + bounded caches** — tree walks/sidecar loads
   prefetch logical key sets, resolve them to pack locations, include delta
   bases, coalesce nearby ranges (tunable gap/max-range), and warm bounded
   memory+disk caches for ranges, decoded members, bases, and dictionaries.
4. **Geometric cold-pack compaction** — small live packs stay full; cold packs
   are merged with delta/dictionary encoding in bounded batches (geometric
   pack-size progression, not all-in-one), published via a cumulative compacted
   index with `Supersedes`/`SupersedesPacks`, then old packs/indexes are
   deleted; the process is safe/resumable/idempotent.

---

## 2. Manifest tree v3 (`FURLMFMT` v3)

### 2.1 Shape and tuning

- **Leaf pages**: entries split at a deterministic path-hash boundary
  (`splitMask = 255`, average ~256 entries), hard cap `MaxLeafEntries = 512`,
  payload cap `MaxLeafEncodedBytes = 256 KiB` (isolates pathological long
  chunk lists).
- **Internal pages**: child `PageRef`s split at a deterministic boundary on the
  first child path (`internalSplitMask = 63`, average ~64 children), cap
  `MaxInternalChildren = 128`, payload cap `MaxInternalEncodedBytes = 64 KiB`.
- **Root**: an inline entry list for small repos (`InlineMaxEntries = 2048`),
  otherwise `<= MaxRootChildren = 32` direct children; taller trees insert
  internal levels. Trees are balanced and content-defined, so one changed file
  rewrites one small leaf (plus internal path pages and a tiny root), and
  unchanged internal pages are reused exactly like leaves.
- `PageRef` now carries a `Kind` (`leaf`/`internal`) and path bounds
  (`FirstPath`/`LastPath`, `FileCount`, `TotalBytes`), so traversal can descend
  without loading leaf pages and prune subtrees outside prefix/range queries.

### 2.2 Codec + validation

`FURLMFMT` v3 adds kind byte `2 = internal` and a kind byte per PageRef
(`0 = leaf, 1 = internal`). Decoders validate magic/version/reserved bytes,
page kind consistency per level, strictly increasing non-overlapping page path
ranges, structural rules (leaf has no pages; internal has pages and no entries;
root cannot mix inline entries with pages), entry paths/UTF-8, counts against
remaining input, and trailing bytes. `Encode` validates structural shape too
(but keeps accepting paths the decoder is explicitly tested to reject).
Recipe/file-hash elision and binary 32-byte digests from v3 metadata
([`11`](11-metadata-size-v3.md)) are unchanged. Existing fuzz targets cover the
decoder; `TestBinaryInternalPageRoundTripAndValidation` adds internal-page and
mixed-level cases.

### 2.3 Tree consumers updated

`EntriesSealed`, `EntriesAndChunkLocsSealed`, `FindEntrySealed`,
`FindEntryAcceleratedSealed`, `WalkPrefixSealed`, `HasPathPrefix*`,
`EntryStream` (lazy leaf flattening + `Lookup`/`CouldBeSkipped`),
`DiffManifestsSealed` (hash-prunes identical internal subtrees without loading
them, emits identical spans for path filtering), `LoadBuiltSealed` /
incremental builder (reuses leaf and internal pages), `PersistAll*`
(leaves → internal → root), plus repo consumers: clone metadata copy
(`copyManifestTree`), secondary-remote metadata caching, `fetch history`
recursive page selection, `backfill`, `WriteAcceleratorsForManifest`,
`check`, `clean`, and accelerator/readme leaf selection.

Per-file recipes for *all* files were measured and rejected: ocean entries are
overwhelmingly single-chunk (112.4M of 113.6M), and their chunk digest is
already 32 raw bytes; a recipe would add an indirection and object per file
with no byte win. Recipes remain for `> RecipeChunkThreshold` (16) chunks.

---

## 3. History pack v2: canonical plaintext + delta/dictionary

### 3.1 Plaintext abstraction

Writers previously compressed+sealed wire bytes before handing them to
`history.Store.PutIfAbsent`, so the pack layer could only see opaque frames.
v4 adds optional store interfaces (`pkg/store`):

- `PlainObjectWriter.PutPlainObject(ctx, PlainObject{Key, Plain, Codec, AAD})`
  — manifest/snapshot/dir/loc/log/recipe writers supply canonical plaintext
  plus the logical codec/sealing metadata. Raw stores still receive existing
  compressed/sealed wire bytes unchanged (unit tests and loose behavior).
- `PlainObjectReader.GetPlain(ctx, key, cipher)` — returns canonical plaintext
  only when the caller's repository cipher matches the store cipher (preserving
  cipher separation; an unencrypted reader cannot bypass encryption).
- `PlainObjectSource.GetPlainObject` (implemented by `history.Store`) enables
  metadata-preserving copies between packed stores.
- `BulkPrefetcher.PrefetchObjects(ctx, keys)` — coalesced pack range prefetch.

`history.Store.PutIfAbsent` still accepts wire bytes for generic copy paths and
normalizes known kinds back to canonical plaintext (decrypt/decompress); bytes
that do not normalize are stored as an explicit opaque member (never deltaed,
never silently reshaped). `Get` reconstructs the original loose wire form
(compression by kind + AEAD seal) so all existing readers/tests behave
identically.

### 3.2 Pack v2 member encoding

`FURLHIST` v2 entries carry:

- `codec`: `0 raw plaintext`, `1 zstd(plaintext)`, `2 zstd(dict=base plaintext)`,
  `3 opaque wire`.
- `flags`: bit 0 sealed (payload sealed with the repository cipher,
  `DomainMeta`, AAD derived from kind/hash: `manifest:<hash>`,
  `commits` → `snapshot:<hash>`, `recipe:<hash>`, `dirs:<hash>`, `locs:<hash>`,
  `logs:v1:<anchor>`).
- `raw_len` = canonical plaintext length; `stored_len` = encoded payload
  length; optional `base_offset` for delta members in the same pack; `hint` =
  deterministic content-similarity hint (sampled fixed windows) used only to
  cluster delta candidates during compaction.

Delta operates on **canonical uncompressed plaintext**: the encoder compresses
the plaintext with a raw zstd dictionary equal to the base member's plaintext
(`WithEncoderDictRaw`, dict id 1), picking delta only when smaller than the best
full encoding. Delta bases are always earlier members in the same pack, chain
depth is bounded (`MaxDeltaChainDepth = 4`), and bases are capped
(`MaxDeltaBaseBytes = 512 KiB`, enforced by writers and rejected by footer/index
validation). Footer and index validation reject missing/out-of-order bases,
cycles, opaque bases, oversized bases, invalid pack hashes, and over-depth
chains. Decoding
returns canonical plaintext, checks `len == raw_len`, and verifies keyed/unkeyed
BLAKE3 `hash == entry.hash` for content-addressed kinds (commits, manifests,
recipes). Sidecar kinds (`dir`/`loc`/`log`) key by target hash rather than
payload hash; on unencrypted repos they follow the existing trust-storage model
(encrypted repos authenticate them via AEAD), and readers still validate their
embedded target hashes/downstream chunk digests. Sealing happens **after** encoding (never seal-then-delta); encrypted
packs seal each encoded member payload and the footer/index, so no plaintext
leaks.

Live commit/import pack writes (`Delta=false`) compress full members only — no
delta CPU on the commit critical path. Compaction enables delta.

### 3.3 History index v3: canonical binary index (`FURLHIDX`)

The v2 history index was zstd-compressed JSON (`IndexDoc`). A cumulative
compacted index for a large repo lists every history member (~138k entries for
ocean; 8.6 MB compressed, ~45 MB JSON), and every cold process parses it before
resolving the first metadata read. JSON decode + validation measured ~75–90 ms
per process, which dominated cold old-commit `cat`/`log`/`tree` wall time
(§6.2.1).

v3 replaces the JSON payload with a deterministic little-endian binary record
format (`pkg/history/index_codec.go`):

```text
offset size  field
0      8     magic "FURLHIDX"
8      4     format version (u32 = IndexVersion = 3)
12     4     flags (must be zero)
16     4     supersedes_count (u32)
20     4     supersedes_packs_count (u32)
24     4     pack_count (u32)
28     4     reserved (must be zero)
32     ...   supersedes strings, supersedes_packs strings (u32 len + UTF-8)
...          pack records:
               hash-string pack_hash   (tag 1 = 32 raw digest bytes)
               u64 pack_size
               u32 entry_count
               entry records sorted by offset ascending:
                 u8 kind (0 commit, 1 manifest, 2 recipe, 3 dir, 4 loc, 5 log)
                 u8 codec | u8 flags | u8 reserved (must be zero)
                 hash-string hash (tag 1 = 32 raw digest bytes)
                 uvarint offset | uvarint stored_len | uvarint raw_len |
                 uvarint base_offset
                 u64 hint
```

Entry keys are not stored: they are a pure function of `(kind, hash)` via
`LogicalKey` and are reconstructed on decode (hex-encoded directly into a
per-decode arena block; `Entry.Hash` is a substring of the reconstructed key, so
no per-entry key/hash allocations). The wire object stays zstd of the payload
(optionally sealed with DomainMeta/`history-index`), so objects also shrink
(§6.2.1). Decoding validates magic/version/flags/reserved bytes, every count
against remaining input, UTF-8, canonical hash-string tags, strictly increasing
pack offsets (duplicate/overlapping offsets rejected), and trailing bytes.
`ParseIndex` then validates entry kinds/paths, duplicate keys, pack hashes,
non-overlapping ranges, and bounded delta chains (binary search over the
offset-sorted records instead of offset/depth maps).

The store's first-load path was also tightened: `location` records are
arena-allocated instead of one heap allocation per member; per-entry
`LastModified` moved into the location (removing a third `map[string]time.Time`
of 138k entries); the `entries` map is pre-sized from the parsed index; and
index objects are read with a size hint instead of `io.ReadAll` growth copies.

Fuzz target `FuzzDecodeIndexBinary` fuzzes the binary decoder + validation and
checks decode → encode → decode round-trip consistency; `FuzzParseIndex` keeps
covering the zstd/sealed framing. Tests cover round-trip (all kinds, delta
chains, non-canonical hashes, sealed indexes), deterministic encoding, and
corrupt/malformed payload rejection (`pkg/history/index_codec_test.go`).

---

## 4. Range coalescing + bounded caches

- `history.Store.PrefetchObjects` resolves logical keys to pack locations under
  the index lock, expands delta bases recursively within a pack, groups by
  pack, sorts by offset, and coalesces spans with tunable gap/max-range
  (`SetCoalesce`, defaults 64 KiB gap / 4 MiB range; wired from workspace perf
  config for repo remote stores). Coalesced reads warm:
  - a memory LRU of raw pack ranges (default 32 MiB),
  - a memory LRU of decoded members / delta bases / dictionaries (default
    64 MiB),
  - an optional bounded disk cache of decoded members (default 256 MiB,
    `<repoRoot>/.furl/cache/meta` for remote stores).
- All cache lookups/bounds are separate locks from the index mutex; pack I/O
  and decoding happen without holding the index lock.
- Manifest tree walks prefetch internal pages per level then leaves (plus
  leaf accelerators/recipes), and `EntriesSealed`/`WalkPrefix`/diff/prefix
  helpers use `BulkPrefetcher` when available (falling back to batch presign).
- Tests: `TestManifestTreeWalkCoalescesRangesAndCaches` (3-level tree, 2 ms
  injected range latency: ≤4 range reads for ~80 leaves, 0 ranges on the cached
  second walk), `TestPrefetchObjectsCoalescesDeltaBasesAndWarmsCache` (deep
  delta chain fetched in 1 range), `TestCacheBoundsForMembersRangesAndDisk`
  (tiny limits; memory/disk stay bounded).

---

## 5. Compaction policy

`history.Compact(ctx, CompactOptions)` (CLI: `furl compact [remote] [--all]
[--hot-packs N] [--no-delta] [--no-delete] [--target-mb N] [--json]`):

- **Selection (geometric):** active packs from non-superseded indexes are
  sorted by size; the newest `HotPacks` (default 1) are skipped as hot/tip
  packs. Starting at the smallest eligible pack class, packs within a 4× size
  factor are selected while total compressed input fits one output target
  (`DefaultCompactTargetBytes`/`MaxInputBytes` 160 MiB, fanout ≤32), and merging
  stops once the smallest eligible pack reaches `MinPackBytes` (target/2).
  This is Git-style geometric pack-size progression, not all-in-one.
- **Rewrite:** each selected old pack body is read with two range reads
  (header+payload, trailer), members are sorted by `(kind, hint, hash)` so
  similar members are adjacent (single-pass, no full-plaintext buffering), and
  fed to a streaming pack writer with delta enabled. Memory is bounded by
  ~input pack bytes + output pack buffer.
- **Publish + GC:** new packs are written `PutIfAbsent`; then a cumulative
  index fragment (non-`c-` prefix, carrying `Supersedes` all active index docs
  and `SupersedesPacks` for replaced packs) lists all active packs plus the new
  packs. It is written as a normal fragment rather than `c-` so incremental push
  (which skips local `c-*` indexes) ships an index covering compacted packs to
  remotes; readers treat any doc with `Supersedes` as authoritative and ingest
  it newest-first, overriding stale locations. Only after the index is durable
  are old packs/index objects deleted. `Compact` first runs a resumable GC
  of `SupersedesPacks`/superseded index keys from the active index, so a crash
  between publish and delete completes on re-run; recomputation is
  deterministic/idempotent unencrypted (encrypted packs use fresh AEAD nonces).
- **Concurrency/races documented:** normal commits/pushes are additive (new
  pack + fragment). Readers that resolved an old location and hit a deleted
  pack refresh indexes once and retry if the location changed; compacted
  indexes override stale locations (preferred newest-first). Compaction assumes
  a single active compactor per store; two concurrent compactors are still
  additive/corruption-free (both write new packs/indexes), though one may
  supersede the other's index and leave the loser's new packs unreferenced
  orphans for later GC. Hub-side async jobs can reuse `pkg/history.Compact`.
- **Opportunistic hook:** `furl import git` runs a best-effort local compaction
  after import (disable with `--no-compact`); push uploads the already-compacted
  local packs; remote compaction is explicit (`furl compact --remote`) or a
  future Hub job hook.
- **Tests:** `TestCompactDeltaPacksRoundTripAndChainBounds` (delta ratio, chain
  bounds, round-trip, idempotent rerun), `TestCompactEncryptedDeltaSealsMembers`
  (no plaintext leak, cipher separation, keyed hash verify),
  `TestCompactCorruptionIsDetected` (corrupt delta payload / truncated pack),
  `TestParseIndexRejectsInvalidDeltaChains` (missing base / over-depth chain),
  `TestCompactResumesAfterCrashBeforeDelete`.

---

## 6. Measurements

Same host (Apple M4 Max, 16 CPU), Go 1.27.3, `CGO_ENABLED=0`, same ocean Git
checkout imported into a fresh local `file://` remote:

```sh
furl init file://$BASE/remote
furl import git --incremental --no-checkout -b main --resolve-lfs <ocean>
furl push
```

### 6.1 Ocean baseline (`c9018fc`, manifest v2 + packed history v2) vs v4

v4 ran the default flow (post-import local geometric compaction is automatic;
`furl compact --all --json` afterwards is a no-op, 0 batches).

| Metric | Baseline `c9018fc` | v4 final | Change |
| --- | ---: | ---: | ---: |
| Git import wall (`--resolve-lfs`, 24,992 commits) | 310.65 s | **236.32 s** (incl. auto-compact) | **−24%** |
| Import peak RSS | 1,611,628,544 B (1.50 GiB) | 1,996,029,952 B (1.86 GiB) | +20% (in-process compaction) |
| Local `file://` push wall | 6.76 s | **2.0 s** | **−70%** |
| Push peak RSS | 9,207,414,784 B (8.57 GiB) | 2,734,391,296 B (2.55 GiB) | **−70%** |
| Remote total | 7,523,998,324 B (7.007 GiB) | **2,697,355,602 B (2.512 GiB)** | **−64.2%** |
| `history/packs/` | 80 / **5,300,064,729 B** (4.936 GiB) | **3 / 474,232,935 B** (452 MiB) | **−91.1% (11.2× smaller), 96% fewer packs** |
| `history/indexes/` | 81 / 9,447,369 B | **1 / 8,636,417 B** | 1 cumulative index, 80 fewer objects |
| `chunks/packs/` | 261 / 2,203,522,905 B | 261 / 2,203,522,905 B | identical |
| `chunks/indexes/` | 1 / 10,958,381 B | 1 / 10,958,381 B | identical |
| Local-store vs remote history bytes | same | local history 482,869,352 B (3 packs + 1 index); remote identical | — |

Additional v4 measurements:

- Independent `furl compact --all --target-mb 160 --json` on the uncompacted v4
  local store (47 packs / 1,264,850,495 B input payload, 137,852 members):
  **25.66 s wall, peak RSS 1,090,748,416 B (1.02 GiB)**, output 3 packs /
  469.7 MB (delta/dictionary ratio 2.69× on the rewritten members).
- Fresh ocean clone (tip metadata + `--only README.md`): **1.37 s wall, peak RSS
  207,175,680 B (198 MiB)**; `furl log -n 1` and `furl status` clean.
- `furl check --remote` after compaction: **ok** — 24 branches, 24,992 commits,
  112,581 manifests (internal + leaf pages), 227,026 chunks.
- **History index publishing note:** an earlier v4 run (before `5e231dc`)
  compacted to 3 packs / 469.7 MB but wrote only a `c-*` compacted index, which
  incremental push intentionally skips, leaving **0** `history/indexes/` objects
  in the remote bucket. The final run above includes `5e231dc`: compaction now
  publishes one cumulative non-`c-` index fragment carrying `Supersedes` and
  `SupersedesPacks`, so push ships it and the final remote/fresh-clone state has
  1 `history/indexes/` object (8,636,417 B) plus 3 `history/packs/` objects
  (474,232,935 B), and `furl check --remote`/fresh clone resolve everything from
  the published index without footer rebuilds.

### 6.2 Gates and verification

Same host, Go 1.27.3, `CGO_ENABLED=0`:

- `go build ./cmd/furl`, `go vet ./...`, `gofmt -l .`: clean.
- `go test -race -count=1 ./...`: **PASS** (all packages; cmd/furl,
  internal/*, pkg/chunk/crypto/diff/history/manifest/repo/store/view,
  scripts/bench-workloads).
- `FURL_LOAD_TEST=1 go test -v -count=1 -run
  'TestRepoLatencyRoundTripBudgets|TestRepoPackFragmentationLoad|TestRepoSmallFileScalingAndCachedStatus|TestRepoFailureRecoveryAtScale'
  ./pkg/repo`: **PASS** — incremental push 5 PUTs / 3 GETs / 0 ranges, sparse
  clone 7 GETs / 2 ranges, incremental pull 9 GETs / 1 range, big fetch 2 GETs
  / 3 ranges (all far under existing budgets, unchanged); 20k files warm status
  17 ms, one-file commit 77 ms, clone 0.826 s; 40-commit fragmentation series
  3.08 s (history 119 objects / 1.2 MiB), clone 57 ms, log 6 ms; failure
  recovery pass.
- Fuzz smoke (5s each): `FuzzDecodeManifestBinary` (~457k execs),
  `FuzzDecodeDirIndexBinary` (~409k), `FuzzDecodePackFooter` (~438k),
  `FuzzParseIndex` (~420k) — PASS; seeds include internal-page manifests,
  delta-chain index/footer entries.
- `scripts/bench-workloads -ops -ops-cold` matrix and public-claim commands
  (`small-files -small-files 32381`, `views`, `FURL_PERF=1 ./internal/perf`)
  match or improve the prior `docs/09` numbers except the intentional 200k
  diff 4 GETs (was 2; 3-level tree path) — full comparison tables in
  [`docs/09-benchmarks.md`](09-benchmarks.md) §Metadata v4 matrix: clone
  small-files 0.32s → 0.226s, cold status 123 ms → 83 ms, 32,381-file warm
  status 42 ms, clone 1.113 s, one-file commit 126 ms, views sparse clone 97 ms,
  100k files 2.69 s, 512 MiB slicing 900.3 MiB/s, dedup 99.78%, sparse fork
  44 ms / 0.0 MiB.
- Ocean verification after compaction: `furl check --remote` **ok** (24
  branches, 24,992 commits, 112,581 manifests, 227,026 chunks); fresh clone +
  `log`/`status` clean; local-store history bytes equal remote history bytes
  (3 packs + 1 cumulative index).

### 6.2.1 Old-commit metadata reads (baseline vs v4)

Cold fresh repo (`furl init file://remote`, empty state/cache) reading an old
commit (`archive/crucible-preimport` snapshot, file
`services/crucible/ARCHITECTURE.md`) from the local `file://` remote; same
logical commit/file in both formats:

| Operation | Baseline `c9018fc` | v4 | Notes |
| --- | ---: | ---: | --- |
| `cat <file> --ref <old snapshot>` cold wall (3 runs) | 80–90 ms | 170–180 ms | +~90 ms one-time cold index parse (8.6 MB v4 index vs 4.75 MB baseline compacted index); warm second cat 0 ms both (v4 uses 1 pack range vs baseline 6 thanks to member cache) |
| `log -n 5 <old snapshot>` cold | 100 ms | 170 ms | same cold-open index parse |
| `tree --ref <old snapshot> --depth 1` cold | 80 ms | 170 ms | same cold-open index parse |
| `cat` with 20 ms injected per-request latency (counting store) | 247 ms, **1 GET + 6 range GETs + 2 lists** (5 history ranges + 1 chunk range) | 339 ms, **1 GET + 6 range GETs + 2 lists** (identical prefix split) | request counts and prefix split are identical; latency cost is identical (~180 ms) |
| `cat` warm (same process, member cache) | 0 ms, 6 further ranges | 0 ms, 1 further range | v4 caches decoded members/delta bases |

The v4 delta/3-level traversal does **not** add remote round trips for an
old-commit file view; both formats issue the same physical requests. The
remaining cold-wall delta is CPU spent parsing the larger cumulative index
(more manifest pages + codec/hint fields) once per process; it is amortized for
the life of a repo handle and improves subsequent reads.

**Follow-up fix (this PR):** the cold parse cost was `encoding/json` decoding
~45 MB of index JSON into 137k entries. The history index is now canonical
binary `FURLHIDX` v3 ([§3.3](#33-history-index-v3-canonical-binary-index-furlhidx))
and first-load ingest was tightened; measured on the same ocean fixture with
interleaved runs (Apple M4 Max, Go 1.27.3, pre-PR `e28c417` vs post-PR binary):

| Operation (fresh repo, cold process) | Pre-PR `e28c417` | This PR | docs/12 baseline `c9018fc` |
| --- | ---: | ---: | ---: |
| `cat <file> --ref <old commit>` | 180–184 ms (RSS 179 MiB) | **44.6–46.1 ms** (RSS 128 MiB) | 80–90 ms |
| `log -n 5 <old commit>` | 172–178 ms (RSS 151 MiB) | **38.2–39.5 ms** (RSS 85–88 MiB) | 100 ms |
| `tree --ref <old commit> --depth 1` | 190–200 ms (RSS 152 MiB) | **58.1–60.0 ms** (RSS 113–117 MiB) | 80 ms |
| History index object size | 8,635,729 B | **6,253,416 B** | 4.75 MB |
| History index parse | 104–107 ms | **13.8–15.8 ms** | — |

The cold old-commit reads now beat the pre-v4 baseline by 2–2.5×. The same PR
also binarizes chunk indexes (`FURLCHIX` v2: parse 90–101 ms → 8.4–9.4 ms),
chunk pack footers (`FURLCPFT` v2), commit records (`FURLSNPS` v2: raw bytes
−35.7%; since replaced by `FURLCMIT` v1), and commit-log chunks (`FURLLGCH` v2:
raw bytes −79.8%); full numbers,
the systematic perf audit matrix, and follow-ups (including the pre-existing
chunk-location state sync cost for non-tip cold `cat`) are in
[`13-perf-audit.md`](13-perf-audit.md).

### 6.3 Reviewer (v4 PR)

Independent `reviewer` subagent reviewed the complete branch diff against
`c9018fc`: verdict **ship**, no blocking findings. Non-blocking follow-ups
noted: disk-cache pack-hash path validation and oversized delta-base
validation (both added with tests in the final commit), long-lived
`loadedIndexKeys`/`supersededIndexKey` map pruning across many compaction
cycles (left as follow-up), and explicit documentation of the unencrypted
sidecar trust model (added in §3.2).
