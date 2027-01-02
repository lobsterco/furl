# 15 — Sharded history index (implemented, FURLHIDX v5)

Status: **implemented** on `feat/sharded-history-index-v4` (codec, lazy store
reader, pack-footer migration via `furl reindex`, fuzz/test coverage; review
questions resolved in §6, as-built notes in §8). **v5 (accelerator wave slice
4):** the format version bumped to 5 with kind code **6 = `filecontent`**
(file-content records `files/<fileHash>.flc`; see `docs/03`/`docs/16` §3.5b).
v4 and older indexes are rejected clean-start; `furl reindex` (pack-footer
rebuild, now emitting v5) is the migration path and includes file-content
records automatically because they are history pack members/footer entries.
This is the cold-read follow-up to
[`13-perf-audit.md`](13-perf-audit.md) and the Hub cold-only policy (no
cross-request parsed-index cache). Goal: keep Hub servers small and lean by
removing the need to download/decode the *entire* cumulative history index on
every browse request, without introducing a cross-request cache.

## 1. Problem & target

`history/indexes/<hash>.idx` is one cumulative `FURLHIDX` v3 document covering
every active pack entry (ocean: **7.6 MB compressed, 163,510 entries**).
`history.Store.refreshLocked` decodes it into an in-memory `entries` map
(~**112 MB retained heap** measured for one cold Hub request). Hub creates a
fresh `history.Wrap` per request (cold-only), so a cold page pays:

- one `List(history/indexes/)` + R2 GET of the 7.6 MB document (+ any active
  small fragments),
- zstd decode + entry map build,
- then the actual metadata/chunk range reads (typically 1–3 sequential RTTs).

Live ocean cold traces after v0.8.3 (server-stage timings, fresh request):

| page | server wall | notable stages |
| --- | ---: | --- |
| repo root | ~1.8 s | meta 255 ms, commit hit 16 ms, dirs hit 38 ms, locs 448 ms, readme 551 ms |
| commits | ~1.1 s | `commits.log` hit 90 ms; remainder ≈ index load |
| pinned tree (warm objCache) | ~97 ms | commit/dirs hits |
| pinned blob | ~2.2 s | entry.ref 182 ms, manifest.load 1333 ms, entry.find 314 ms, locs hit 173 ms |

Most residual cold cost is the full-index fetch/decode (hidden inside prefetch
/ first history read) plus a handful of sequential R2 GETs. Target: most cold
Hub queries **< 1 s** while keeping:

- **no cross-request index/parsed cache** (tiny meta/object LRUs may stay),
- peak per-request decoded index state in the **low-MB** range instead of
  ~112 MB,
- no regressions to CLI/Git perf matrix, write paths, or compaction.

## 2. Core idea

Shard index entries by a deterministic function of the logical key hash and
store each shard as an independently compressed page inside **one** index
object, fronted by a small directory. A cold request reads:

1. one small prefix range (header + directory + supersedes metadata; a few KB),
2. only the shard page(s) for the keys it needs (typically 1–4 pages, tens of
   KB each), in parallel.

Everything else in the object is never fetched or decoded. No cross-request
state is needed: page reads are pure functions of `(index key, bucket)`.

## 3. Proposed layout (v4, clean-start)

Keep `history/indexes/` keys and pack objects unchanged. Bump index version
(magic `FURLHIDX`, version **4** in the original implementation; **current
version 5** adds entry kind code `6 = filecontent` while keeping the same
layout); v3 and v4 remain rejected (no shim), so this is a clean-start index
format change.

- **Bucket:** `bucket = first 2 hex chars of the logical key hash` → 256
  buckets. Uniform distribution; ocean ≈ 640 entries/page. For a lookup, the
  key's kind+hash is already parsed (`ParseLogicalKey`).
- **Object layout (unencrypted):**

```
offset  size   field
0       8      magic "FURLHIDX"
8       4      u32 version = 5 (v4 layouts with kind codes 0–5 are rejected)
12      4      u32 flags (bit0 = sealed-whole for encrypted repos)
16      4      u32 bucket_count = 256 (fixed)
20      4      u32 supersedes_count
24      4      u32 supersedes_packs_count
28      4      u32 page_count (non-empty buckets)
32      8      u64 directory_offset (absolute in object)
40      4      u32 directory_len
44      4      u32 reserved = 0
48      ...    supersedes strings, supersedes_packs strings (u32 len + UTF-8)
...            directory at directory_offset: page_count records sorted by
                 bucket ascending, 18 bytes each:
                   u16 bucket (0..255)
                   u64 page_offset (absolute in object)
                   u32 stored_len (zstd frame length)
                   u32 raw_len (decoded page length; 0 = invalid)
...            pages: one independent zstd frame per bucket at page_offset
```

  The **metadata prefix** is the contiguous byte range
  `[0, directory_offset+directory_len)` (header + supersedes strings +
  directory); supersedes strings live between the header and the directory so a
  single small range GET yields everything needed to decide whether a doc is
  superseded and where the bucket pages are. Typical prefix is ~1–5 KB
  (directory is sparse — only non-empty buckets are recorded). The object is
  not zstd-wrapped as a whole; only bucket pages are compressed so each page
  decodes independently. Exact field ordering/offsets are frozen with the
  implementation.
- **Shard page payload:** canonical binary group of `IndexPack`s (pack hash,
  pack size, entries) restricted to that bucket, reusing the existing v3
  pack/entry encoding and validators (magic/version/count bounds/UTF-8/
  duplicate-key-within-pack/overlap/delta-chain rules). Entries are sorted by
  key within pack and packs sorted by hash for determinism.
- **Canonicalization:** duplicate keys within one pack remain rejected (same
  as v3, enforced by `writeIndexObject` and page decoders). Cross-pack
  duplicates are kept in their packs' records and resolved at read time with the
  existing `ingestDocLocked` precedence (newest cumulative overrides, ordinary
  fragments fill gaps), exactly as a v3 eager load did. Physically dropping a
  duplicate copy from an older pack's record was rejected in implementation:
  compaction rewrites each active pack's members from its index entries (and
  delta bases are addressed by pack offset), so dropping an entry could lose a
  member or delta base during a later compaction. Compaction already dedupes
  logical keys across packs when it writes output packs.
- **Fragments:** `history.Store.Flush` writes one v4 index object in the same
  format for the new pack, with pages only for the buckets touched (empty
  buckets omitted from the sparse directory; a small pack with 100 keys touches
  ≤100 buckets, each page tiny, still **one** object PUT). A cold lookup checks
  the active cumulative doc + active fragments for that bucket; fragments are
  small and bounded by compaction threshold. One codec for both fragments and
  cumulative docs.
- **Compaction/cumulative index:** `maybeCompactLocked`/`Compact` write one v4
  cumulative index listing all active packs split across bucket pages, with the
  existing `Supersedes` / `SupersedesPacks` semantics (keys/packs metadata).
  Old indexes are reclaimed with the existing stale-listing retry behavior.
- **Encryption:** encrypted repos use the `sealed-whole` flag: the object is
  sealed as a single payload (no ranged reads, full-object decrypt like today).
  Per-page deterministic AAD was rejected as extra codec/fuzz surface for a
  case Hub does not browse anyway.
- **Decoders/fuzz:** new bounded page/header decoder + `FuzzDecodeShardedIndex`
  (magic/version/flags/reserved, bucket count = 256, sparse directory sorted /
  unique / in-range buckets, every page offset/length within object and
  non-overlapping, page raw/stored bounds, duplicate checks, trailing bytes,
  UTF-8). Directory is validated against object size before any range read, and
  the metadata prefix range is bounded (reject absurd `directory_offset`/len).

## 4. Reader/writer changes

- `history.Store`:
  - Replace `refreshLocked` full-map build with an index descriptor per active
    doc: metadata prefix only (header + supersedes + directory; range-read, not
    whole-object) and a **request-local** `map[bucket]page` cache on the
    `Store` instance (never shared across requests). Superseded docs are
    skipped from their prefix alone.
  - `Get`/`Resolve` derives bucket from `LogicalKey`, loads only needed pages
    from active docs (parallelizing across active docs/buckets), validates, and
    resolves entries. Missing page for a bucket is a normal miss.
  - `List` of virtual prefixes still needs all entries: it loads all bucket
    pages (rare: backfill, `clean`, `check`, CLI short-hash resolution). This is
    explicit and bounded by request; no cross-request cache. Page loads can be
    parallelized.
  - `PrefetchObjects` (currently calls `ensureLoadedLocked`, i.e. a full index
    load) resolves only the requested keys' buckets, grouping keys by bucket and
    issuing parallel page range GETs (coalesced across active docs). This is
    what makes Hub's prefetch pairing cheap instead of full-load.
  - Writes (`Flush`) build one v4 doc with pages for touched buckets;
    `Compact`/`maybeCompactLocked` build the full sharded cumulative doc.
  - `rebuildFromPacksLocked` builds descriptors/pages from pack footers.
  - Short-hash commit prefix resolution (`pkg/repo/branch.go`
    `resolveCommitPrefix`, CLI-only) stays a kind-prefix scan; under v4 it
    loads all pages, roughly the same order as today's full v3 decode. Local
    CLI reads from disk; not a Hub path.
- Push/replication: index objects remain under `history/indexes/`; no prefix
  allowlist/quota changes. Total compressed bytes should be within ~10–20% of
  v3 (hash bytes dominate; per-page zstd loses some cross-entry context).
- Cleanup/GC: existing `CleanupSupersededIndexes`/`ActiveIndexFragmentCount`
  work on doc-level `Supersedes`; they read headers (small) instead of whole
  docs. `furl clean` / Hub cleanup unchanged conceptually.
- Hub: no new cache. The existing `objCache` (32 MB, max item 4 MB) can remain
  as-is; sharded pages are below the item cap and small enough not to matter.
  Optionally add a `read_trace` stage `index.prefix` / `index.page` around
  header/page reads.

## 5. Expected impact (to validate with prototype)

- Cold index work per browse request: ~7.6 MB download + ~112 MB heap → a few
  KB prefix + 1–4 compressed pages (~30–100 KB total) + ~hundreds of KB heap.
- Cold page latency estimate: one index-prefix RTT + one page RTT wave +
  existing metadata/chunk RTTs → likely ~300–700 ms on cloud R2, vs 1–2 s now.
- Listing/backfill/compaction still load all pages (~same total bytes as v3);
  write latency similar (one object PUT per flush/compaction; slightly larger).
- Server memory stays small with no cross-request index caching.

## 6. Resolved decisions (review 2026-12-31)

1. **Bucket count: 256.** `bucket = first 2 hex chars of the logical key hash`;
   ~640 entries/page at ocean scale (~30 KB compressed/page). A typical cold
   request touches 3–5 keys → 3–5 *parallel* range GETs (one RTT wave), ~100–150
   KB total vs 7.6 MB. 512 saves ~15 KB/page but doubles directory/metadata;
   64/128 only enlarges pages without reducing RTTs (page reads are parallel).
   Directory is **sparse** (only non-empty buckets, 18 B each), so fragments do
   not pay a fixed 4 KiB.
2. **Canonical key dedupe: resolved at read time, not by dropping entries.**
   Logical keys are content-addressed (`kind` + hash), so duplicates across
   packs describe identical bytes; any copy resolves the same object and
   `base_offset` is pack-relative within the chosen entry. Pages keep each
   pack's records (v3 behaviour), and lookups apply the existing
   `ingestDocLocked` precedence across documents/pages. Compaction continues to
   dedupe across packs when writing output packs. (Implementation refinement of
   the original "writer picks one physical copy" idea; see §8.1.)
3. **Fragments: same v4 format** as cumulative docs, pages only for touched
   buckets, empty buckets omitted from the sparse directory. One PUT, one codec.
4. **Encryption: `sealed-whole` flag** (full-object decrypt, no ranged reads).
   Per-page deterministic AAD rejected as extra codec/fuzz surface for a case
   Hub does not browse.
5. **Migration: rebuild from history pack footers (not clean-start).**
   Implemented as `history.Store.RebuildIndex` and `furl reindex
   [--remote|--dry-run|--keep-old|--json]`: reads pack footers (format-stable),
   writes one v4 cumulative index superseding every existing index object, then
   deletes the old indexes (resumable; re-running converges to one index). The
   reader is v4-only (no v3 read shim, and the migration never reads old index
   documents either). Pack and index snapshots are verified stable across the
   footer reads and the rebuild retries when a concurrent push/compaction changes
   either listing (otherwise an index for a pack written after the pack listing
   could be superseded and deleted while its members were missing from the
   rebuilt index). For full safety against concurrent pack deletion, run
   `furl reindex` with writers quiescent. Ocean migrates in place so URLs/mirror
   survive; clean-start remains for test buckets / missing footers.
6. **Consumer coordination:** only CLI and Hub read history indexes; Hub pins a
   furl release. Sequence: furl release with v4 → run rebuild on ocean → bump
   `furl-hub` pin → deploy. Old CLI binaries reject v4 metadata reads; document
   as a clean-start/breaking index change in release notes.
7. **Listing semantics:** `List`/`Walk`/clean/backfill/check may load all pages
   (rare, bounded per request). A **request-local** page cache inside
   `history.Store` avoids refetching the same page within one request; nothing
   is shared across requests. `PrefetchObjects` resolves only the requested
   keys' buckets instead of forcing a full load (it currently calls
   `ensureLoadedLocked`).

### 6.1 Key-access audit (no hot kind-wide scans)

Audited all `history.Store` consumers before fixing the bucket function:

- **Wrappers:** `pkg/repo/repo.go:259,269`, `pkg/repo/remote.go:147,242,424`,
  Hub `internal/hub/history_store.go:34,50,91`,
  `internal/hub/compaction.go:184`.
- **Hot Hub browse/read paths are exact logical-key lookups only.** Prefetch
  and read keys are `commits/<commit>`, `manifests/<hash>.zst`,
  `dirs/<hash>.zst` (`manifest.DirIndexKey`), `locs/<hash>.zst`
  (`FindEntryAcceleratedSealed`/`ReadLeafChunkLocs`), `logs/<hash>.zst`
  (`CommitLogChunkKey`) — see `internal/hub/browse.go:618,967,1000,1220` and
  `internal/hub/server.go:1601`. All hashes come from refs, commits,
  or parent manifests, i.e. known before the index lookup.
- **No kind/prefix metadata `List` in Hub:** `internal/hub` listing calls are
  `chunks/indexes/` (physical) or raw managed-store substores for cleanup/usage
  (`repo_lifecycle.go:58`, `server.go:2261`, `quota.go:70`), none
  history-wrapped.
- **CLI kind/prefix scans are maintenance/convenience only:** backfill
  (`pkg/repo/backfill.go:100,126,135,144`), push sanity check
  (`pkg/repo/sync.go:507`), and short-hex commit prefix resolution
  (`pkg/repo/branch.go:288 resolveCommitPrefix`, called only there at
  `branch.go:248,257`; CLI-only). `gitbridge` lists refs/tags JSON, not
  metadata index entries.
- **Conclusion:** bucket function stays **hash-only** (no kind bits); the only
  kind-wide path is the documented short-hash CLI resolver, which loads all
  pages like today's full v3 decode.

## 7. Validation plan (before coding)

- Prototype `FURLHIDX` v4 codec + decoder fuzz target in isolation; round-trip,
  corrupt/truncated/offset-bounds tests.
- Benchmark on an ocean-shaped index (163k entries, 256 buckets): cold lookup
  of 1/2/4 keys vs v3 full load (bytes read, allocs, heap, wall); full-list
  cost; compaction/write cost vs v3.
- Hub cold trace A/B on an ocean fixture with `read_trace` stages (index
  prefix/page vs metadata/chunk); goal most pages < 1 s, heap per request low
  MB, no regression in fixture RTT budgets (update exact counts only where
  behavior intentionally changes).
- CLI/Git perf matrix (`scripts/bench-workloads -ops -ops-cold`,
  `scripts/perf-audit`, `pkg/repo` suite) to confirm local paths unchanged;
  local CLI reads from disk, pages add slight overhead and should be measured.
- Behavioral tests for the resolved decisions: `PrefetchObjects` fetches only
  requested buckets (instrumented store asserts no unrelated page GETs);
  request-local page cache does not refetch a page within one `Store`;
  superseded docs are skipped from the metadata prefix alone; encrypted repos
  use `sealed-whole` and still round-trip; rebuild-from-footers migration
  produces a v4 cumulative index, supersedes/deletes v3 docs, and is idempotent;
  `List`/short-hash resolution still returns all entries across all pages.
- A guard test (or review checklist) that Hub browse handlers keep using exact
  logical keys; if a kind-wide hot scan is ever added, revisit the bucket
  function (kind-major buckets).

## 8. Implementation notes (as built)

- **Codec (`pkg/history/index_codec.go`):** `FURLHIDX` v4 object with a 48-byte
  header, supersedes strings, sparse 18-byte directory records, and
  independently zstd-framed bucket pages (`FURLIDXP` page magic/version/bucket).
  `ParseIndex` decodes a whole object (unsealed or `sealed-whole` opened with the
  cipher) and runs `validateIndexDoc` (delta chains etc.); page decode validates
  entry fields/ranges, per-pack ordering/overlap, duplicate keys in a page, and
  that every entry belongs to the page's bucket. Bucket mapping is the first two
  hex nibbles of the hash (canonical digests) with a blake3-byte fallback for
  synthetic non-hex test hashes.
- **Lazy Store reader (`pkg/history/index_load.go`):** `refreshLocked` loads only
  descriptor metadata (unencrypted: speculative 8 KiB range read covering
  header + supersedes + directory in one RTT, extended once if longer; encrypted
  repos stay whole-object `sealed-whole`). Lookups (`resolveMetaLocked`,
  `PrefetchObjects`, `PrefetchGetURLs`, put/delete existence checks) resolve a
  key's bucket through active descriptors, fetching missing pages in parallel
  and ingesting them in canonical descriptor order so precedence matches a full
  load. A request-local `loadedBuckets`/entries cache avoids refetching a page
  within one `Store`; nothing is shared across requests.
- **Parallel index discovery (v0.9.1):** unencrypted cold refresh reads the
  newest timestamp batch's prefixes first (so a fresh cumulative index's
  `Supersedes` can skip older documents without fetching their prefixes), then
  fetches all remaining active candidates' prefixes concurrently (bounded 8),
  instead of one serial R2 round-trip per active fragment. The independent
  tombstone `List` runs concurrently with the index listing/prefix reads. This
  targets R2 round-trip latency observed in Hub `store.range.history.indexes`
  traces with multiple active fragments; single-document cold loads are
  unchanged. Fetching the remaining candidates eagerly can read small (≤8 KiB)
  prefixes for a document that a mid-wave cumulative later supersedes; its
  result is ignored and a corrupt/legacy superseded object never fails the
  load (errors only surface for documents that end up active), preserving the
  skip-without-failing invariant.
- **Short-circuit bucket-page loading (v0.9.2):** `ensureKeyPagesLocked` loads
  cumulative descriptor pages plus the newest ordinary timestamp batch together
  in wave 1; only keys still unresolved trigger wave 2 over older ordinary
  fragments (and only for their buckets). Older fragment pages are never read
  for keys already resolved by the cumulative index or newest fragment, cutting
  the `store.range.history.indexes` page-read multiplication that appeared once
  ocean had 1 cumulative + several mirror fragments. Precedence is preserved
  (cumulative overrides; ordinary newest wins) because ingestion stays in
  canonical descriptor order.
- **Adaptive fallback:** if a lookup wave needs >8 bucket pages for a descriptor
  or a descriptor has already served >16 pages, the store reads that whole
  index object once (`Get`) instead of issuing up to 256 page range GETs. Wide
  walks (manifest tree walks, maintenance) and `List`/backfill stay at one index
  object read; `List`/short-hash resolution fully materialize all active pages.
- **Stale-index handling:** a missing index object on a bucket-page read
  (`ErrNotFound`, e.g. another client's compaction deleted it) triggers
  refresh-and-retry; when a refresh discovers a new cumulative index while
  entries are already populated, that cumulative doc is materialized eagerly
  (whole-object, `prefer=true`) so stale pack locations are overwritten, matching
  v3 refresh semantics. Initial cold loads stay lazy.
- **Implementation refinement (§8.1):** cross-pack duplicate keys are kept (see
  §3 canonicalization) rather than physically dropped by the writer; lookups
  resolve the canonical latest location via existing ingest precedence.
- **Cold-read benchmarks (`pkg/history`, darwin/arm64, ocean-shaped 138k-entry
  index, `-benchmem`):**
  - `BenchmarkColdIndexLoad/ActiveOnly`: v3 eager full load ~3.30 ms / 12.0 MB
    allocated → v4 lazy lookup ~0.18 ms / 1.7 MB (~18× faster, ~7× less alloc).
  - `BenchmarkColdIndexLoad/With32Superseded`: v3 ~3.4 ms → v4 ~0.29 ms.
  - `BenchmarkIndexStoreFirstRead` (fresh process first metadata lookup, 138k
    entries): v3 ~22 ms / 81 MB → v4 ~0.25 ms / 1.9 MB (~90× faster, ~43× less
    alloc).
  - `BenchmarkParseIndex` (full whole-object decode): v3 ~11.5 ms / 33 MB → v4
    ~26 ms / 48 MB. Full decode now decodes per-bucket zstd frames and merges
    sorted runs; it is only used by maintenance paths (compaction, cleanup,
    `List`/short-hash resolution materialization) and sealed-whole encrypted
    repositories, never by unencrypted cold point lookups.
- **Workload matrix (`scripts/bench-workloads -ops -ops-cold`, full run,
  `EXIT:0`):** all scenarios ok with no regressions vs the previous full run /
  docs/09 within host noise — small-files 0.228 s vs git 0.343 s, big-single
  0.231 vs 4.927, mixed 0.105 vs 0.408, views 0.096 vs 0.510, fragmented 0.093
  vs 0.093, large-fetch 0.095 vs 1.134, million-files 7.520 vs 12.223,
  view-huge 2.003 vs 3.548, chunk-heavy 0.087 vs 0.303; ops rows (status,
  status-cold, commit, push, diff, log) completed for every workload.
- **Tests/fuzz:** `pkg/history/index_sharded_test.go` covers lazy page reads and
  request-local caching, bucket-only prefetch, adaptive whole-index fallback,
  `sealed-whole` whole-object reads, stale-page refresh/retry, stale-entry
  override by a new cumulative index, pack-footer rebuild/dry-run/idempotence
  and concurrent-flush stability retry, page-decoder corruption, and
  multi-bucket round-trip/determinism. Short-circuit tests use same-bucket
  collision fragments to assert cumulative/newest-fragment keys read only wave-1
  pages (2 page reads, not all fragments) while a key in the oldest fragment
  still resolves via wave 2. Concurrency tests use barrier stores to
  prove tombstone/index listing overlap and parallel remaining-prefix reads, and
  that a newest cumulative index skips superseded prefix reads. New fuzz
  targets: `FuzzDecodeShardedIndex` (prefix + full decoder) and
  `FuzzDecodeShardedIndexPage` (page decoder); `FuzzDecodeIndexBinary` and
  `FuzzParseIndex` now seed v4 objects.

## 9. v5 (file-content kind, accelerator wave slice 4)

- **Version bump:** `FURLHIDX` header version is **5**. v4 (and older) indexes
  are rejected clean-start (`ParseIndex`, `parseIndexPrefix`, and the lazy
  prefix reader all check `IndexVersion`); run `furl reindex` (or
  `furl reindex --remote`) to rebuild a bucket from pack footers. The wire
  layout is unchanged from §3; only an entry kind code was added.
- **Kind code 6 = `filecontent`:** logical keys `files/<fileHash>.flc`,
  canonical binary `FURLFLST` v1, stored uncompressed and sealed with AAD
  `file:<fileHash>`. `indexKindCode`/`indexKindString`/`indexKeyLayout` and
  `LogicalKey`/`ParseLogicalKey` map it; pack footers validate it via the same
  logical-key round-trip check. It is treated as canonical for miss-refresh
  (`resolveMetaLocked`) like commit/manifest/recipe, and `files/` joins the
  virtual metadata prefixes for `List`/`ListAfter`. Pack member plaintext-hash
  verification does not apply (the key is the file Merkle root over chunk
  digests, verified by `manifest.ReadFileContentSealed`), so it is not in
  `isContentAddressed`.
- **Rebuild/backfill:** `RebuildIndex` reads pack footers and re-encodes them
  with the current kind table, so file-content records are included
  automatically; no separate reindex flag or migration step. Old v4 indexes
  are not read during migration (delete old indexes is the default).
- **Tests/fuzz:** codec round-trip includes kind 6; corrupt-version matrix
  rejects v4 and future versions; `FuzzDecodeShardedIndex`/
  `FuzzDecodeShardedIndexPage` seeds include file-content entries; history pack
  round-trip covers unsealed + sealed file-content members and repo
  clean/check/reindex/clone/fetch paths.
