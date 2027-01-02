# 16 — Commit graph accelerator & metadata accelerator model

Status: **design record / proposal, not implemented**. Captures the Jan 2027
design discussion: make commits minimal and move ancestry/log navigation into
derived, rebuildable accelerators; unify the accelerator story across
`dirs/`, `locs/`, `logs/`, and the new commit graph. Supersedes nothing yet;
`docs/03` §5, `docs/10`–`docs/15` remain the implemented contracts.

## 1. Principles

1. **Core objects are minimal and pure.** A commit is its content: manifest,
   parents, timestamps, author fields, message, meta, optional signature. No
   navigation windows or caches embedded in hashed bytes.
2. **Accelerators are derived, additive, optional, rebuildable.** They never
   participate in core object hashes; a missing, corrupt, or stale accelerator
   always falls back to core traversal.
3. **Accelerators may evolve independently.** Changing page size, lookup tree,
   or hint depth does not change commit hashes or require re-signing.
4. **Object-store budget:** each accelerator page is sized for one RTT/read
   (~10–24 KB typical); access paths count dependent RTT waves, not just bytes
   (`docs/15` / `furl-hub` AGENTS).
5. **No mutable remote state.** Accelerator roots/versions are immutable
   content-addressed descriptors discovered/compacted like existing history
   indexes (or superseded explicitly), not CAS-updated pointers. Local-only
   caches stay local.
6. **Verify by rebuild.** Every accelerator can be rebuilt deterministically
   from core objects (`commits/`, `manifests/`, chunk indexes/pack footers) and
   backfilled with `furl backfill`-style resumable jobs.

## 2. Core commit change: drop embedded `Ancestors`

`FURLSNPS` v2 currently stores up to 49 first-parent ancestor hashes in every
commit (`max 49 × 32 B ≈ 1.5 KB`), duplicating the same chain in each commit.
That was a latency shortcut (one snapshot read answers short `IsAncestor` and
feeds 50-commit log windows in parallel); it freezes an arbitrary window and
repeats ~49× per linear history.

- **Decision:** new commits stop writing `Ancestors`; ancestry/log navigation
  comes from the commit-graph accelerator. `Parents` remains the ground truth.
- **Compatibility:** existing commits already have hints baked into their
  hashes, so old history cannot be stripped without changing commit hashes.
  The v2 field stays optional/deprecated: readers prefer the graph accelerator,
  fall back to legacy embedded hints for old commits, then sequential `Parents`.
- **Versioning options (open):**
  - *Keep `FURLSNPS` v2 with `Ancestor_count = 0` for new commits* — no commit
    rewrite, mixed old/new history remains valid.
  - *Bump `FURLSNPS` v3 dropping the field* — cleaner spec, clean-start repos
    only or full re-import/reload of ocean (commit hashes/signatures all change;
    manifests/chunks unchanged). User has said a reload of ocean is acceptable
    if this is worth it; decide before coding.
- `BuildCommitLogChunk` / log fallback currently consume `Ancestors`; they must
  switch to graph pages (or keep a legacy hint path for old commits).

## 3. Commit graph accelerator (new derived `graph/` kind)

Derived from core commits; content-addressed immutable pages packed into
`history/packs/` like other metadata; logical keys (`graph/...`) resolved via
the history index. Two page trees share one page layout/root descriptor:

### 3.1 Depth tree (graph traversal / log scanning)

- `depth(commit) = 1 + max(depth(parents))`; roots = 0. Parents always have
  strictly lower depth. Depth is immutable once assigned.
- **Leaf page:** sorted by `(depth, hash)`, multiple commits may share a depth
  (branches/merges); target ~256–512 records or ≤ ~24 KB encoded.
  Record: `commit_hash`, `depth`, `parent_hashes` (0–2), optional display
  summary (author/time/message) or core-commit fetch hint. No branch membership.
- **Internal pages:** `{first_depth, last_depth, child_page_hash}` sorted by
  depth; height **adaptive**: 2 levels (root→leaf) for typical repos (ocean
  ~28k commits → ~55–110 leaves, root ~4–10 KB), 3 levels above ~0.5–1M
  leaves; root kept small. Same page split rules as a COW B-tree.
- **Scanning:** root/internal pages kept in request memory; next leaf comes
  from the parent directory — no sibling pointers in leaves, so no hash
  cascade on insertion. `prev` links are only acceptable in append-only chain
  pages, not in a tree that accepts inserts at old depths.
- **Log/commit pages:** start from a depth (tip via ref depth hint or
  hash→depth lookup), read leaf pages downward, follow parent hashes/depths.
  Commits from other branches at the same depths appear in pages (overfetch
  accepted; single-branch repos are near-contiguous). Option A: leaf records
  carry display summaries so a log page renders from one leaf read. Option B:
  records carry core commit locations/hashes and the viewer batch-fetches core
  commits (only cheap if commits are packed adjacent). Decide during
  implementation; summaries mirror existing `logs/` semantics.
- **Ancestry (`IsAncestor`/LCA):** depth/generation pruning (`depth(A) >=
  depth(B)` ⇒ not ancestor) plus parent edges; page-level skip pointers to
  ancestor pages (e.g. 2^k pages) are an optional later add-on. Fallback:
  core `Parents` BFS.
- **Inserts/splits:** COW rewrite of the touched leaf + ancestors; split into
  two leaves when over capacity, propagate split upward, publish new root
  descriptor. Appends at new depths touch the tail leaf; commits branching off
  old depths touch that depth's leaf. Batch inserts group by leaf and rewrite
  each once. Deletions/merge-underflow are left to compaction/rebuild.

### 3.2 Hash → depth tree (arbitrary-hash entry)

- Own hash-sorted page tree: leaf records `{hash[32], depth}` sorted by raw
  hash; internal separator pages `{first_hash, child_page_hash}`; adaptive 2–3
  levels. **Binary search** sorted leaf arrays (`slices.BinarySearchFunc`); do
  not build in-memory maps for a leaf.
- Used only to enter the graph from an arbitrary commit hash (old snapshot, PR
  head, ancestry start); parent walking stays in depth space. Ref tips may
  carry a derived depth hint in an optional control/cache layer so common tip
  entry skips this lookup.
- Insert-only keys/values (depth never changes); supports the same COW
  rewrite/split, or delta-map fragments compacted into a base tree
  (history-index-style) to reduce write amplification on small pushes.
- Optional shortcut: leaf stores `(depth, depth_leaf_hint, slot)` to skip the
  depth-tree directory GET; costs rebuilding hash leaves when depth pages are
  rewritten. Start without; add only if measured.

### 3.3 Root descriptor, updates, GC, fallback

- Immutable versioned root descriptor(s) list the top-level page(s) for both
  trees plus any delta fragments; discovered/compacted with a supersedes-style
  listing (like `history/indexes/`) rather than a mutable CAS pointer.
  Evaluate one extra `List`/GET RTT vs storing a descriptor in the history
  index/control plane.
- Rebuild/backfill from core commits in one pass (sort by depth then hash;
  page directly, no runtime splits); incremental updates on push/import
  (Hub/mirror/CLI) with periodic compaction merging deltas and repacking
  underfull pages. GC drops pages unreachable from current root descriptors.
- Every reader treats pages as untrusted accelerators: validate magic/version/
  bounds/hashes/ordering; corrupt/missing page ⇒ log a warning and fall back to
  core walking (or rebuild).

## 4. Accelerator inventory & consistency review

| Accelerator | Keyed by | Derived from | Fallback | Notes |
| --- | --- | --- | --- | --- |
| `dirs/` `FURLDIRM` v3 | manifest hash | manifest tree walk | walk manifest | directory listing/README pointers |
| `locs/` `FURLLOCA` v3 | leaf manifest hash | chunk indexes + leaf entries | chunk index lookup | chunk locations for file reads |
| `logs/` `FURLLGCH` v2 | anchor snapshot hash | first-parent commit walk | snapshot parents / legacy hints | 50-commit summaries + `next`; candidate to be unified with / replaced by depth-tree leaves |
| `graph/` (new) | page hashes; root descriptors | core commits | parents BFS / legacy `Ancestors` | depth tree + hash→depth tree; replaces embedded ancestors |
| recipes `FURLRCPE` v1 | recipe hash | manifest entry chunk lists (>16) | none (referenced by manifest) | **core object, not optional accelerator** |
| chunk indexes `FURLCHIX` v2 | content | chunk pack footers | footer scan (slow) | durable derived index, rebuildable; not optional per-request sidecar |
| history indexes `FURLHIDX` v4 | content | history pack footers | `furl reindex` rebuild | durable metadata location index; sharded lazy pages |
| local caches (`stat/`, `dirwalk`, `pack/index`, Hub objCache) | local | local state | rebuild/scan | never remote state; bounded |

Review questions to settle together:
- Does the new commit graph **overrule `locs/`?** No: `locs/` accelerates file/chunk
  lookup for a leaf manifest; commit graph accelerates commit DAG/log access.
  They are orthogonal. However the unified review should decide whether all
  accelerators share page conventions (magic/version/hash-string/page codec),
  metadata kind namespace, backfill capability names, compaction/GC, and
  verification/fallback rules.
- Should `logs/` remain or be subsumed by depth-tree leaves? Depth-tree leaves
  can carry summaries + parent edges and cover arbitrary depths; `logs/` is
  anchor-keyed append-only chain pages with `next` (cheap tip pagination, no
  hash lookup) and already deployed/backfilled. Options: keep both (depth tree
  graph + logs display cache), or make depth leaves include summaries and
  retire `logs/` after migration. Decide with RTT/bytes measurements.
- Whether `dirs/`/`locs/` should move from per-hash single-object sidecars to
  page-tree/indexed structures (they are point-lookup per manifest/leaf, so
  single objects remain simple; only worth changing if page counts/RTTs demand).
- Accelerator discovery/versioning: keep independent magic versions; all
  derived from core; `furl backfill --only dirs,locs,logs,graph`; readers
  tolerate missing/corrupt; local/Hub caches remain bounded LRUs only.

## 5. Access-pattern walkthroughs

- **`furl log` / Hub commits page:** ref → snapshot hash (tip) → (derived depth
  hint or hash→depth lookup) → depth leaf pages downward, collect branch
  commits (overfetch other branches accepted) → optionally render summaries
  inline or fetch core commits. Missing graph ⇒ fallback to legacy
  `Ancestors`/parents walking.
- **`IsAncestor` / merge-base / PR fast-forward:** hash→depth for both ends;
  prune by depth; walk parent edges via depth pages (or use page skip pointers)
  → fallback core BFS. No embedded 49-window.
- **Commit-log chunk build/backfill:** read depth leaf pages (or chain pages)
  for summaries instead of `anchor.Ancestors`; backfill graph from core in one
  pass; lazily build on gap.

## 6. Open questions (decide before implementation)

1. `FURLSNPS` v2 optional-deprecated `Ancestors` vs clean-start v3 + ocean
   reload (signatures/hashes change; manifests/chunks unchanged).
2. Depth-tree leaf record contents: summaries inline vs core-commit fetch
   hints; relationship to existing `logs/` chunks.
3. Page sizes/leaf capacity, tree height thresholds, exact binary layouts,
   hash-string/varint conventions, root descriptor encoding/discovery.
4. Update strategy: COW tree on every push vs delta-map fragments + periodic
   cumulative compaction; who builds (CLI on push, Hub post-push/lazy, mirror
   import) and backfill ordering/GC.
5. Optional-depth hint in refs/control cache; skip pointers for ancestry; hash
   leaf direct depth-page hint.
6. Does `logs/` get retired or remain as a fast display cache; do `dirs/` and
   `locs/` remain standalone sidecars under the unified accelerator rules?
7. Migration/rollout: format versions, `furl reindex`/new `furl graph` backfill,
   ocean reload plan, Hub pin bump, benchmark/regression gates.

## 7. Validation plan (when implemented)

- Codec/decoder fuzz for every new page/descriptor (magic/version/reserved,
  counts bounded, sorted keys, hash/UTF-8, trailing bytes).
- Page-tree tests: build from sorted commits, binary-search lookup, insert at
  new/existing depth, leaf split + parent split + height growth, COW old-root
  reads, missing/corrupt page fallback, concurrent root publishing.
- Latency model: inject 50–100 ms per object-store read; cold log/ancestry must
  stay within wave budgets; compare against embedded-`Ancestors` baseline
  (snapshot GET count, bytes, RTT waves, memory).
- Ocean-shaped fixture/backfill benchmark (28k+ commits; deep history, merges,
  tags); ensure log pagination overfetch bounded and hash lookup 2–3 reads.
- No regressions: full `pkg/history`/`pkg/repo`/Hub tests, `-race`,
  `scripts/bench-workloads`, CLI/Git perf matrix; encrypted-repo sealing tests.
