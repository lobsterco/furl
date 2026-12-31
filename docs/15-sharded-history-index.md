# 15 — Sharded history index (design proposal, draft for review)

Status: **proposal only / not implemented**. This is the cold-read follow-up to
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
| repo root | ~1.8 s | meta 255 ms, snapshot hit 16 ms, dirs hit 38 ms, locs 448 ms, readme 551 ms |
| commits | ~1.1 s | `commits.log` hit 90 ms; remainder ≈ index load |
| pinned tree (warm objCache) | ~97 ms | snapshot/dirs hits |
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
(magic `FURLHIDX`, version **4**); v3 remains rejected (no shim), so this is a
clean-start index format change.

- **Bucket:** `bucket = first 2 hex chars of the logical key hash` → 256
  buckets. Uniform distribution; ocean ≈ 640 entries/page. For a lookup, the
  key's kind+hash is already parsed (`ParseLogicalKey`).
- **Object layout (unencrypted):**

```
offset  size   field
0       8      magic "FURLHIDX"
8       4      u32 version = 4
12      4      u32 flags (bit0 = sealed-whole for encrypted repos)
16      4      u32 bucket_count = 256
20      4      u32 supersedes_count
24      4      u32 supersedes_packs_count
28      4      u32 reserved = 0
32      4      u32 page_count? (or derivable)
36      ...    header metadata / supersedes strings / supersedes packs
???     256*16 directory: per-bucket (u64 page_offset, u32 stored_len,
                 u32 raw_len); stored_len=0 means empty bucket
payload       pages: zstd-compressed canonical shard records, one per
                 non-empty bucket, each offset/length addressed by directory
```

  Exact field ordering/offsets to be frozen with the implementation (the
  directory placement should let a reader fetch header+directory in one small
  range read; expected < 8 KiB typical).
- **Shard page payload:** canonical binary group of `IndexPack`s (pack hash,
  pack size, entries) restricted to that bucket, reusing the existing v3
  pack/entry encoding and validators (magic/version/count bounds/UTF-8/
  duplicate-key-within-pack/overlap/delta-chain rules). Entries are sorted by
  key within pack and packs sorted by hash for determinism.
- **Canonicalization:** because a bucket can contain the same logical key from
  multiple packs, the writer chooses one canonical entry per logical key
  (deterministic preference: newest pack/offset order matching current
  `ingestDocLocked` cumulative precedence), so a single page lookup resolves a
  key directly.
- **Fragments:** `history.Store.Flush` writes one v4 index object for the new
  pack, with pages only for the buckets touched (empty buckets omitted; a
  small pack with 100 keys touches ≤100 buckets, each page tiny, still **one**
  object PUT). A cold lookup checks the active cumulative doc + active
  fragments for that bucket; fragments are small and bounded by compaction
  threshold.
- **Compaction/cumulative index:** `maybeCompactLocked`/`Compact` write one v4
  cumulative index listing all active packs split across bucket pages, with the
  existing `Supersedes` / `SupersedesPacks` semantics (keys/packs metadata).
  Old indexes are reclaimed with the existing stale-listing retry behavior.
- **Encryption:** encrypted repos keep end-to-end sealing. Simplest: flag
  `sealed-whole` (no ranged reads; decrypt full object like today) — encrypted
  Hub browsing is unsupported anyway; or seal each page/header separately with
  deterministic AAD by index key + bucket. Decide in review; default proposal:
  seal whole object for encrypted repos, ranged pages only for unencrypted.
- **Decoders/fuzz:** new bounded page/header decoder + `FuzzDecodeShardedIndex`
  (magic/version/flags/reserved, bucket count = 256, every offset/length within
  object, page raw/stored bounds, duplicate checks, trailing bytes, UTF-8).
  Directory is validated against object size before any range read.

## 4. Reader/writer changes

- `history.Store`:
  - Replace `refreshLocked` full-map build with an index descriptor per active
    doc: header + directory (small) and a per-request `map[bucket]page` cache.
  - `Get`/`Resolve` derives bucket from `LogicalKey`, loads only needed pages
    from active docs (parallelizing across active docs/buckets), validates, and
    resolves entries. Missing page for a bucket is a normal miss.
  - `List` of virtual prefixes still needs all entries: it loads all bucket
    pages (rare: backfill, `clean`, `check`, Hub object listing of logical
    prefixes). This is explicit and bounded by request; no cross-request cache.
  - `PrefetchObjects` groups requested keys by bucket and coalesces/parallelizes
    page range reads.
  - Writes (`Flush`) build one v4 doc with pages for touched buckets;
    `Compact`/`maybeCompactLocked` build the full sharded cumulative doc.
  - `rebuildFromPacksLocked` builds descriptors/pages from pack footers.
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

## 6. Open questions for review

1. **Bucket count:** 256 (≈640 entries/page at ocean scale) vs 64/128 (fewer
   objects/pages, larger pages). 256 gives small pages; page count in a doc is
   up to 256 but empty pages omitted; directory fixed 4 KiB.
2. **Canonical key dedupe across packs:** confirm choosing a single canonical
   entry per key (newest cumulative precedence) matches reader semantics and
   delta-base requirements (pack offsets still address bases directly).
3. **Fragments:** keep unsharded small fragments or shard every flushed index
   object as v4 pages (proposal: v4 pages for all index docs, pages only for
   touched buckets). Need confirm object overhead/PUT behavior for small pushes.
4. **Encryption:** seal-whole fallback vs per-page sealing.
5. **Migration/clean-start:** v4 rejects v3. Options:
   a. clean-start buckets (re-import/rebuild ocean mirror), or
   b. one-time offline/online rebuild from history pack footers (no logical
      data rewrite; write v4 cumulative doc, delete old v3 docs) — needs a
      migration command, but reader remains v4-only (no v3 read shim).
   Need product call; clean-start is simplest and matches policy, rebuild is
   nicer for existing public URLs/repos.
6. **External consumer impact:** Hub `pkg/history` wrapper and CLI are the only
   readers; `furl-hub` pins a releases version; coordinate versions.
7. **Uncompacted listing semantics:** Confirm virtual `List`/`Walk` operations
   (clean/backfill/check) may load all pages; acceptable for maintenance.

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
