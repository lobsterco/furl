# 14 — Core Optimization Opportunities (Post-v4 / Binary Formats)

Status: **parked for now** — core optimization is considered complete for this
wave. This file records the remaining known opportunities, their estimated
impact, risks, and the conditions that should reopen core work. It complements
[`13-perf-audit.md`](13-perf-audit.md) §5 and
[`12-metadata-size-v4.md`](12-metadata-size-v4.md).

**Reopen triggers:** a real user/workload profile or benchmark regression, a
missed concrete byte/memory/round-trip target, or evidence one of the paths
below hurts real usage.

---

## 1. Opportunity matrix

| Opportunity | Estimated impact | Cost / risk | Trigger / notes |
| --- | --- | --- | --- |
| **State-cache chunk-location write on first cold chunk read** | Worst-case cold old-commit `cat` without leaf accelerator: ~535–546 ms wall, of which **~390 ms is sys time writing ~39 MB / 227k chunk rows** to `.furl/state/pack`. Deferring/streaming the sync, memory-mapping a binary location snapshot, or resolving just the requested chunk could bring that read toward **~150–200 ms** (~2.5–3.5× faster on this path). | State-cache correctness: source tagging across remotes, local/remote precedence, compaction/recovery, concurrent readers, clean/stat invariants, offline behavior. Needs interruption/failure tests. | Pre-existing, present in baseline and v4; typical cloned repos with `locs/` sidecars do not pay it. Fix if huge-repo cold reads without accelerators are common. |
| **Persisted parsed history index (multi-process cache)** | Binary history index already decodes 138k entries in ~14–23 ms cold; a persisted parsed lookup cache could reduce repeat-process reads further. | Cache keying on index hash + cipher; cache invalidation/GC; memory/disk bounds. | Low urgency; only worth it if repeated CLI process startups on huge repos dominate. |
| **Hierarchical directory / structural-sharing tree** | Large further metadata reduction: directory-based subtrees (like Git trees) or sub-page structural sharing cut repeated entries/paths/chunk lists; could push ocean metadata below 469 MB toward Git-scale density. Also faster small commit writes. | Read tradeoff: deeper traversal and more smaller pages mean more range GETs/decodes for full-tree walks (clone, full status, tree) unless coalescing/cache/locality masks it; big codec/tree/diff/merge/Hub change. | Not needed at current 469 MB ocean history; revisit only if million-commit/large-tree metadata becomes a real bottleneck. Measure with cold old/new commit/tree/status on real object storage. |
| **Hub async compaction jobs** | Moves `history.Compact` off request/push paths; keeps remote packs geometrically compacted and delta/dictionary packed without clients doing maintenance. | Needs Hub job runner/queue, per-repo single-compactor serialization (already additive/corruption-free if concurrent but may orphan packs), job status/admin visibility, crash/resume. | Planned in Hub integration; CLI already has `furl compact` and import auto-compaction. Hub should enqueue after push/import or periodic/admin, not inline per web request. |
| **Long-lived index bookkeeping pruning / orphan pack GC** | Bounds `loadedIndexKeys`/`supersededIndexKey` maps across many compaction cycles; removes unreferenced packs from a crash between pack write and index publish. | Background/GC policy; careful not to delete packs referenced by stale readers (existing refresh/retry handles index changes). | Maintenance hardening; important for long-lived Hub processes or repos with many compactions. |
| **Accelerator cross-history compression — pack-level delta clustering** | Bulk-backfilled `dirs/` sidecars duplicate essentially the full directory map per commit. History packs already delta/dictionary-compress members, but `compactBatch` clusters by `(kind, contentHint, hash)`; grouping `dirs/` sidecars by manifest ancestry/adjacent commits could let zstd delta compress them across history. | Needs measurement on a small backfill window; index entries still one per key (so history-index growth remains). | Deferred TODO (Dec 31, 2026) — option 2 from accelerator compression discussion; try via a measured backfill experiment before changing compaction ordering. See also option 3 below. |
| **Accelerator cross-history sharing — directory-content-addressed dir sidecars** | Store `dirs/` sidecars per directory-content hash (plus a small root map) so unchanged directories reuse one sidecar across commits; cuts historical accelerator duplication to changed directories only. `locs/` already shares per leaf hash; `logs/` pages are linear. | Needs hierarchical directory hashing / manifest tree change (clean-start format) and reader updates; overlaps “Hierarchical directory / structural-sharing tree”. | Deferred TODO (Dec 31, 2026) — option 3 from accelerator compression discussion; only revisit if bulk historical browsing/backfill becomes a requirement. Lazy Hub backfill (dirs/locs/logs on demand) is the current strategy. |
| **Core batch metadata read/prefetch helpers** | Could expose reusable core helpers (e.g. `manifest.ReadSnapshotsParallel(ctx, st, hashes)`) that prefetch internally, so callers don’t have to know which logical keys to batch. Today Hub pairs keys itself via `history.Store.PrefetchObjects` (snapshot+dirs, commits log+tip, ancestor snapshot batches), which already cut cold commits from 30 to 2 range reads in the low-RTT fixture. | Small API surface + tests; only worth it when multiple callers need the same pairing or pairing logic drifts. | Deferred TODO from Hub cold-read work (Dec 31, 2026): “If we wanted this to be reusable across callers later, we could add core batch helpers like `manifest.ReadSnapshotsParallel(ctx, st, hashes)` that prefetch internally, but for now the pairing logic belongs where the access pattern is known — Hub.” |
| **Real object-store tuning** | Run `scripts/perf-audit` and `bench-workloads` against R2/S3/GCS with real RTT/bandwidth to tune coalescing gaps/max range, cache sizes, compaction targets, and delta-chain depth. | Measurement/time and provider cost; local `file://` hides RTT effects. | Do once binary formats are deployed; existing `repo.json` perf knobs are the tuning surface. |
| **Pristine published benchmark run** | Re-run CLI/Git matrix + public-claim commands on an idle host for clean marketing numbers. | Measurement only; previous runs had background VM load, so wall times are noisy while CPU/RSS/bytes/cold-read deltas are reliable. | Before publishing updated hero/README figures. |
| **Content-layer delta/dictionary** | Could close remaining gap to Git blobs for similar large files (chunk packs are 2.2 GB ocean vs Git's ~0.56 GB delta-compressed blobs). | Fights lazy random range reads and sparse checkout; chunk packs are performance-critical; high complexity. | Not planned; our chunk-level dedup + zstd is winning for large-file random access. Revisit only if real workloads show content-pack bloat dominates. |

---

## 2. What is already shipped in this wave (for context)

- Packed history layout v2 (`history/packs` + indexes, range reads, footer
  recovery, tombstones, supersedes compaction).
- Metadata encoding v3 (binary digests, elided file hashes, recipes,
  payload-bounded leaves): history packs 9.32 GiB → 4.94 GiB.
- Metadata v4: 3-level Prolly small pages, history pack v2 plaintext
  delta/dictionary members, range coalescing + bounded memory/disk caches,
  geometric cold-pack compaction, cumulative index publishing:
  ocean history packs → **469 MB**, remote total → **~2.69 GB**.
- Binary history index v3, chunk index/footer v2, binary commit records v2
  (later `FURLCMIT` v1 without ancestor hints, `docs/16` §2), commit-log chunks
  v2, and systematic perf audit harnesses (`docs/13`).
- Cold old-commit metadata reads are now 2–2.5× faster than the pre-v4
  baseline.

---

## 3. Non-goals for now

- Don’t chase Git-scale metadata without a workload trigger; v4 already
  delivers ~11× metadata reduction with no CLI/Git matrix regression.
- Don’t introduce content-layer block delta compression unless a real large-file
  workload demands it.
- Don’t make commits pay delta/compaction CPU on the critical path.
