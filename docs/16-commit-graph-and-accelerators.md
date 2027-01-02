# 16 — Commit graph accelerator & metadata accelerator model

Status: **design decisions locked (Jan 2027); implementation in reviewable
slices on the accelerator-wave branch, partially landed**. This is a clean-start
format wave: minimal core commits (`FURLCMIT` v1; ancestor hints dropped in slice
2, wire/CLI naming cleanup and commit schema-version validation landed in slice
3), required file-content records (slice 4: `FURLFLST` v1 + history index v5
kind plumbing; inline chunk lists/recipes still to come in slice 5), depth/hash
commit graph, directory page tree, chunk-location page tree, epoch-aware
`locs`, `logs/` retired, uniform binary page-tree codecs, and local caches that
mirror remote accelerators. Old formats are rejected (no read shims); ocean and
local repos are reloaded/rebuilt. `docs/03` §5 and `docs/10`–`docs/15` describe
the formats deployed so far; slice 2 replaced the `FURLSNPS` v2 commit record
with `FURLCMIT` v1 and made `docs/03` authoritative again for commit records;
slice 3 completed the commit naming cleanup (logical key, JSON fields, AAD,
SSHSIG namespace, CLI flag/env) without changing byte layouts; slice 4 added
the required file-content records and bumped the history index to `FURLHIDX`
v5 (kind `filecontent`, code 6; v4 indexes are rejected clean-start).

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

`FURLSNPS` v2 stored up to 49 first-parent ancestor hashes in every commit
(`max 49 × 32 B ≈ 1.5 KB`), duplicating the same chain in each commit. That was
a latency shortcut (one commit read answers short `IsAncestor` and feeds
50-commit log windows in parallel); it froze an arbitrary window and repeated
~49× per linear history.

- **Decision (implemented, slice 2):** commits stop writing ancestor hints
  entirely; `Parents` remains the ground truth and ancestry/log navigation
  comes from the commit-graph accelerator once implemented. The new record is
  `FURLCMIT` v1 (`pkg/manifest/commit_codec.go`), and `Ancestors` is gone from
  the `Commit` struct, encoder/decoder, validation, and hash/signature payload;
  `BuildAncestors` / `MaxCommitAncestors` were deleted.
- **Versioning (resolved):** clean start with a new magic (`FURLCMIT` v1)
  rather than keeping `FURLSNPS` v2 with an empty ancestor list. Legacy
  `FURLSNPS` v2 records are rejected (no read shim); ocean commit hashes/
  signatures all change and its history is re-imported while manifests/chunks
  stay unchanged.
- **Log/log-page coupling (resolved in slice 2):** `FURLLGCH` v2 page size is
  the explicit constant `CommitLogPageSize = 50`, decoupled from the retired
  hint window. `BuildCommitLogChunk` and the core log fallback walk first-parent
  `Parents` sequentially until the commit-graph accelerator (depth-tree leaves,
  §3.5) replaces them; no hint path remains.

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
- Used only to enter the graph from an arbitrary commit hash (old commit, PR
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

## 3.4 Directory listing accelerator (replaces flat `dirs/` sidecar)

The flat path-sorted manifest stays the core (merge-join diff, prefix pruning).
Browsing a folder should not download the whole directory summary: replace the
single flat `dirs/<manifestHash>.zst` v3 map with an ordered page tree keyed so
one folder's immediate children are a contiguous range.

- **Records:** child key `dirPath + sep + childName` (root `dirPath = ""`,
  separator byte not present in paths; e.g. `\x00` for children and `\x01` for
  directory metadata), value `{name, kind (file/dir/symlink), size, files}`.
  Directory metadata record `dirPath + dirSep` carries totals/child counts.
  No manifest/commit hash inside keys — the per-manifest root descriptor scopes
  the tree; identical records/pages hash identically and are shared across
  commits/manifests.
- **Pages:** Prolly-style content-defined ordered page tree (same generic
  ordered-page machinery as the commit graph): leaf target ~16–24 KB of sorted
  records; internal `{first_key, last_key, child_hash}`; adaptive 2–3 levels;
  no sibling pointers; binary search inside pages. Pages content-addressed,
  zstd/canonical binary, stored as history-pack metadata members under a new
  logical kind/version (cannot overwrite existing v3 `dirs/<manifestHash>.zst`
  objects in place).
- **Root descriptor:** small binary object keyed by manifest hash:
  `{magic/version, manifest_hash, root_page_hash, total_files, total_bytes,
  views[], readme_path, readme_leaf_hash, readme_entry?}`. It is the only
  manifest-scoped object; tree pages are shared across manifests.
- **Lookup:** manifest hash → root descriptor → internal page(s) → leaf
  page(s) overlapping `dirPath + sep`; return immediate children only. Root
  directory `""` is an ordinary prefix. Typical cold query is descriptor +
  1–2 pages; optional small-root inline in descriptor (size-capped) can keep it
  to two reads.
- **Sharing / updates:** unchanged records produce identical leaf bytes →
  identical page hashes reused in history packs; a changed directory rewrites
  only its leaf page(s) + the internal path + new root descriptor; existing
  commits keep their descriptor/root and remain accurate. Sharing is per page
  (Prolly content-defined boundaries keep unchanged regions stable), not delta
  compression.
- **Fallback/backfill:** missing/corrupt descriptor/page → flat-manifest
  prefix walk (`WalkPrefix`/full walk) and background backfill; build from
  manifest entries on commit/import (entries already in memory) or via
  `furl backfill --only dirs` (new capability); binary-only codecs with fuzz
  targets and bounded validation.

## 3.5 `logs/` retirement (depth tree carries summaries)

Decision: **drop `logs/` as a separate accelerator** and include display
summaries in depth-tree leaf records (`{commit_hash, depth, parent_hashes,
manifest, author/time/message, optional signature}`); core commits remain
minimal and full records are fetched by hash for detail views. Legacy
`logs/<anchor>` objects are ignored/retired by a clean-start version; log
chunk builder/lazy-log backfill paths move to the graph builder/lazy graph
backfill. The `FURLLGCH` page-size coupling to the old ancestor hint window
already disappeared in slice 2 (`CommitLogPageSize = 50` is explicit).

Depth-range/page semantics for browse: the depth tree is a range index, not a
`(depth, hash)` cursor. Query depth band `[lo, hi]` returns every commit at
those depths (hashes only order records inside a leaf); pagination cursor is
`before_depth` (plus an explicit intra-depth continuation only if a single huge
depth is capped). Branch commits are selected by following parent hashes from
the branch tip within returned records; depth gaps after merges simply yield
fewer branch commits in a band but each band is complete for its depths.
Refs may carry a derived tip-depth table in the graph root descriptor (plus
reader-local cache keyed by commit hash) so tip → first depth band skips the
hash→depth lookup; arbitrary hashes use the hash→depth tree.

## 3.5b File-content records (required core metadata: file hash → chunk list)

Remove chunk lists and the 16-chunk recipe threshold from manifest entries and
make file composition a standalone required record (not an accelerator):

- **Locked design (slice 4 landed): direct immutable content-addressed record
  keyed by the file Merkle root, not a global page tree.** Logical key
  `files/<fileHash>.flc`, history kind `filecontent` (`FURLHIDX` v5 index kind
  code 6), new canonical binary magic `FURLFLST` v1 (`magic(8) "FURLFLST" |
  u32 version=1 | u32 reserved=0 | u32 chunk_count (>0) | chunk hash list`,
  same mode+data encoding as recipes/manifest entries), stored uncompressed
  (`store.CodecRaw`) and sealed with AAD `file:<fileHash>` when encrypted.
  Direct addressing avoids root discovery/mutable pointers, resolves one GET
  per unique file, dedupes content globally across paths/commits/branches, and
  is verified against the key on read:
  `BLAKE3(concat raw 32-byte chunk digests) == fileHash` using the existing
  derived file-hash definition. Repeated identical chunks in a file are valid.
  Empty files and symlinks store no record. `FuzzDecodeFileContentBinary`
  covers the codec, which validates magic/version/reserved/count bounds/
  non-canonical hash strings/trailing bytes/zero chunks.
- **Why required core metadata (not an accelerator):** it cannot be rebuilt
  from chunk pack footers or chunk bytes alone; manifests/commits and records
  replicate/back up/index/GC together (`pkg/manifest.FileContent`,
  `WriteFileContentsSealed`, `ResolveEntryChunksSealed`). Slice 4 is additive:
  manifest entries (`FURLMFMT` v3) still carry inline chunk lists/recipes so
  existing readers and `LoadSealed` (no automatic N-record resolution) are
  unchanged; every writer (commit, stack merge, gitbridge import, empty-manifest
  paths) writes records before the manifest/commit, skipping hashes already in
  the parent manifest(s) so unchanged files are not re-encoded or rewritten.
  Copy/fetch/clone dependency logic carries records; GC liveness walks commits →
  manifests → file-content records → chunks, preserving live `files/` objects
  and deleting unreachable ones; `furl check` verifies records loudly.
- **Manifest entry (slice 5, `FURLMFMT` v4):** path, mode, kind, size, link
  target, `file_hash` (Merkle root over ordered chunk digests) only — no inline
  chunk hashes, no chunk_count/recipe ref; symlinks/empty files need no record.
- **Read paths:** with `locs`: manifest leaf + locs gives file/chunk locations
  directly (one metadata read for the leaf). Without locs: manifest leaf →
  file-content record (`fileHash → ordered chunk hashes`) → chunk-location tree
  (`chunkHash → pack location`) → pack range; Hub asynchronously rebuilds locs
  after serving. File equality/diff still compares `file_hash`; manifests get
  much smaller for every browse/diff/commit walk.

## 3.6 Chunk-location page tree (hash → pack location fallback)

Replace the cold fallback of listing and parsing monolithic `FURLCHIX` chunk
indexes for an arbitrary chunk hash with a hash-ordered content-addressed page
tree (same generic ordered-page machinery as commits/dirs):

- Leaf (~16–24 KB, 256–512 entries sorted by raw 32-byte chunk hash):
  `{chunkHash → packHash, offset, storedLen, rawLen, compression}`; internal
  `{firstHash, lastHash, childHash}`; adaptive 2–3 levels; binary search in
  leaves; root descriptor; zstd/canonical binary; history-pack metadata pages
  under a new logical kind/version. No file paths.
- Lookup: chunk hash → descriptor → [internal] → leaf = 2–3 small reads, then
  one pack range GET. No `List(chunks/indexes/)` or multi-MB index download.
- Writes/updates: new packs/chunks insert/rewrite affected leaves + path (COW,
  splits); unchanged pages shared. Pack compaction/repair changes location
  values, so those pages are rewritten/compacted (same relocation reality as
  `FURLCHIX`, but bounded to affected hash ranges). Pack footers (`FURLCPFT`)
  remain the ultimate rebuild source; index/tree are derived.
- **Decided:** the chunk-hash page tree replaces `FURLCHIX` as the chunk
  location source of truth; chunk pack footers (`FURLCPFT`) remain the
  rebuild source. Local CLI/tool caches mirror/derive from the tree pages;
  bulk sync fetches/rebuilds the local view from the tree (root descriptor can
  expose the leaf list); no second chunk-index format unless a measured bulk
  import needs a derived export.
- `locs/<leafHash>` remains the per-leaf **batch** cache (all chunks of a
  manifest leaf in one read); the chunk-hash tree serves arbitrary single-chunk
  lookups and the locs-miss/stale fallback. File chunk hashes are random in
  hash space, so a file's chunks would touch many hash-tree leaves — locs still
  earns its place.
- Root/versioning/GC/fallback: immutable superseding root descriptor(s), same
  discovery rules as other page trees; pages content-addressed and shared;
  missing/corrupt tree falls back to `FURLCHIX` then pack footers; background
  backfill capability (e.g. `chunkloc`).

## 3.7 `locs/` stale-location healing

Chunk-location values are storage layout and go stale when chunk packs are
compacted, repaired, or garbage-collected (old packs deleted). `locs/<leafHash>`
is keyed by leaf hash and cannot be overwritten in place, so today a stale
sidecar triggers per-chunk fallback (`locateChunksExcluding`) on every request
without self-healing the sidecar.

- Current fallback correctness is required: on a dead/missing pack range,
  resolve via the file-content tree + chunk-hash page tree excluding the dead
  pack (then pack footers), serve, and enqueue new-epoch locs rebuild. CLI
  repairs its local cached location (mirrored accelerator cache).
- **Invalidation triggers:** chunk **pack** rewrite/relocation (pack
  compaction, repair/recovery creating a replacement pack, GC deleting/rewriting
  packs). Chunk-index compaction alone does not move bytes and does not
  invalidate locs.
- **Layout epoch/versioning (recommended):** chunk-layout generation `G`
  increments when chunk packs are rewritten/repaired/compacted. `locs` records
  or keys carry `G` (e.g. `locs/<G>/<leafHash>` or a layout field); readers
  ignore stale-epoch sidecars and lazily rebuild/backfill the new epoch after a
  miss. Old sidecars become garbage and are reclaimed with history-pack GC.
- **Why not rebuild all locs during compaction:** compaction/repair rewrites
  packs by chunk; there is no chunk→manifest-leaf reverse map, so finding every
  affected `locs/<leafHash>` would require scanning all manifests. Epoch bump +
  lazy/backfill rebuild (plus optional tips-first backfill) avoids that.
- On locs-miss/stale fallback, Hub/lazy backfill should write the new-epoch
  sidecar (and be observable in `read_trace`/metrics as locs miss/stale vs
  chunk-tree fallback).

## 4. Accelerator inventory & consistency review

| Accelerator | Keyed by | Derived from | Fallback | Notes |
| --- | --- | --- | --- | --- |
| `dirs/` `FURLDIRM` v3 | manifest hash | manifest tree walk | walk manifest | directory listing/README pointers |
| `locs/` `FURLLOCA` v3 | leaf manifest hash (+ layout epoch/version) | chunk location source + leaf entries | chunk-hash page tree / chunk index / pack footers | per-leaf batch chunk-location cache; stale healing via epoch + lazy rebuild |
| `logs/` `FURLLGCH` v2 | anchor commit hash | first-parent commit walk | sequential `Parents` walk (hints removed in `FURLCMIT` v1) | **retired by depth-tree leaves carrying summaries** (legacy objects ignored) |
| `graph/` (new) | page hashes; root descriptors | core commits | core `Parents` BFS | depth tree + hash→depth tree; replaces the removed embedded ancestors |
| recipes `FURLRCPE` v1 | recipe hash | manifest entry chunk lists (>16) | none (referenced by manifest) | **core object, not optional accelerator** (slice 5 removes manifest use) |
| file-content records `FURLFLST` v1 | file Merkle root | manifest entry chunk lists (v3, transitionally) | none (required; verified on read) | **core metadata, not an accelerator**; `files/<fileHash>.flc`, kind `filecontent`; slice 4 additive, slice 5 drops inline chunks |
| chunk indexes `FURLCHIX` v2 | content | chunk pack footers | footer scan (slow) | bulk-sync/transition index; cold point lookup moves to chunk-hash page tree |
| chunk-location page tree (new) | chunk hash + root descriptors | chunk indexes / pack footers | `FURLCHIX` → pack footers | 2–3-read hash→location fallback; locs still per-leaf batch cache |
| history indexes `FURLHIDX` v5 | content | history pack footers | `furl reindex` rebuild | durable metadata location index; sharded lazy pages; kind code 6 = filecontent |
| local caches (`stat/`, `dirwalk`, `pack/index`, Hub objCache) | local | local state | rebuild/scan | never remote state; bounded |

Review questions to settle together:
- Does the new commit graph **overrule `locs/`?** No: `locs/` accelerates file/chunk
  lookup for a leaf manifest; commit graph accelerates commit DAG/log access.
  They are orthogonal. However the unified review should decide whether all
  accelerators share page conventions (magic/version/hash-string/page codec),
  metadata kind namespace, backfill capability names, compaction/GC, and
  verification/fallback rules.
- **Resolved:** `logs/` is retired; depth-tree leaves carry summaries (see
  §3.5).
- **Resolved for `dirs/`:** replace the flat whole-tree sidecar with an ordered
  directory page tree (see §3.4); `locs/` review still open (next).
- Accelerator discovery/versioning: keep independent magic versions; all
  derived from core; `furl backfill --only dirs,locs,logs,graph`; readers
  tolerate missing/corrupt; local/Hub caches remain bounded LRUs only.

## 4.1 Local caches vs remote accelerators

Preference: **mirror the remote accelerators locally** (same content-addressed
page/object formats keyed by hash; bounded disk/Object LRU caches) rather than
inventing parallel local index structures. Local-only structures kept minimal
and clearly rebuildable/mutable-state only:

- working-tree stat cache and directory-walk cache (dirty detection);
- checkout/workspace DB, views/merge state;
- local content/chunk byte cache and downloaded-pack state;
- small bounded in-memory/LRU caches of remote immutable pages/objects (Hub
  `objCache`, CLI disk meta cache);
- any local chunk-location acceleration is derived from cached chunk-location
  tree pages (or mirrored pages) and treated as a disposable cache.

No duplicate semantic formats for dirs/graph/file-content/chunk-location
metadata remotely vs locally. “Cache remote accelerator pages locally” is the
preferred speedup; genuine local-only state stays mutable-state/cache only.

## 4.2 Naming: commits, not snapshots (landed in slices 1–3)

Rename the remaining “snapshot” naming to **commit** consistently in Go
types/functions/comments and CLI/Hub views (e.g. `Snapshot` → `Commit`,
`ReadSnapshot`/`WriteSnapshot` → `ReadCommit`/`WriteCommit`, `snapHash` →
`commitHash`). Slice 1 did the mechanical Go/symbol rename; slice 2 landed the
clean-start magic break `FURLSNPS` → `FURLCMIT` v1; slice 3 completed the
wire/CLI cleanup (all hard break, no compatibility shims):

- Commit logical keys are `commits/<hash>` with no `.json` suffix;
  `manifest.CommitKey`/`ParseCommitKey` and `history.LogicalKey`/
  `ParseLogicalKey` reject legacy `commits/<hash>.json` keys, and history pack
  footers/index validation reject them too.
- Branch refs JSON field is `commit` (`Ref.Commit`); decoding a legacy
  `"snapshot"` ref fails loudly. `CommitLogEntry` JSON embeds `commit`.
  Repo/CLI JSON views use `commit`/`commits`/`parent_commit` and Hub PR views
  use `head_commit`/`base_commit`/`merged_commit`/`commit_hash`; Hub branch
  records use `commit`.
- Commit sealing AAD is `commit:<hash>`; SSHSIG namespace is `furl-commit`.
- Commit schema versions other than `CommitVersion = 1` are rejected by the
  encoder and decoder (`ErrUnsupportedCommitVersion`), including commit-log
  summaries.
- CLI flag `backfill --all-commits` (no alias); generated CI workflow uses
  `FURL_COMMIT` and `client_payload.commit`. Local `.furl/checkout.json` state
  is version 2 (version 1 rejected); merge fields are `"commit"`.
- `furl-hub` must adopt the same key/JSON/AAD/SSHSIG contract (see `docs/03`).

## 5. Access-pattern walkthroughs

- **`furl log` / Hub commits page:** ref → commit hash (tip) → (derived depth
  hint or hash→depth lookup) → depth leaf pages downward, collect branch
  commits (overfetch other branches accepted) → optionally render summaries
  inline or fetch core commits. Missing graph ⇒ fallback to core `Parents`
  walking (embedded ancestor hints were removed in `FURLCMIT` v1).
- **`IsAncestor` / merge-base / PR fast-forward:** hash→depth for both ends;
  prune by depth; walk parent edges via depth pages (or use page skip pointers)
  → fallback core BFS. No embedded 49-window.
- **Commit-log chunk build/backfill:** read depth leaf pages (or chain pages)
  for summaries instead of walking first-parent `Parents` sequentially (slice
  2 removed the former `anchor.Ancestors` source); backfill graph from core in
  one pass; lazily build on gap.

## 6. Resolved decisions & remaining open questions

Resolved in Jan 2027 review:

- `logs/` retired; depth tree carries summaries; depth-range bands are complete
  per depth (cursor is depth, not `(depth,hash)`).
- `locs/` stays a per-leaf batch cache; chunk-layout epoch + lazy rebuild heals
  stale locations; invalidation only on chunk pack rewrite/repair/GC.
- `dirs/` becomes a directory page tree (flat manifest stays core for diff).
- New accelerator kinds are binary-only content-addressed ordered page trees,
  adaptive 2–3 levels, COW rewrite/split, binary search leaves, no sibling
  links, immutable superseding root descriptors (no mutable remote pointers).
- Chunk-hash page tree replaces `FURLCHIX` as chunk-location source of truth;
  pack footers remain rebuild source.
- File-content tree (`fileHash → ordered chunk hashes`) is required core
  metadata; manifests drop inline chunk lists/recipes and the 16 threshold.
  Locked implementation (slice 4): direct content-addressed record
  `files/<fileHash>.flc` (`FURLFLST` v1, kind `filecontent`) rather than a
  global page tree; `FURLHIDX` v5 adds kind code 6 and rejects v4.
- `FURLCMIT` v1 hard break: drop `Ancestors`; rename snapshot→commit (slice 2
  landed the record change and the `Parents`-only ancestry/log fallback; slice
  3 landed the wire/CLI naming cleanup and commit schema-version guard).
- Local caches mirror remote accelerator pages; minimal local-only state.
- One clean-start format wave + ocean reload/reimport/backfill, benchmarked
  against v0.9.2 before release.

Remaining open implementation questions:

1. **Resolved (slice 2):** clean-start `FURLCMIT` v1 with `Ancestors` dropped
   and ocean reload/re-import accepted; signature/hashes change,
   manifests/chunks unchanged.
2. Depth-tree leaf record contents: summaries inline vs core-commit fetch
   hints; relationship to existing `logs/` chunks.
3. Page sizes/leaf capacity, tree height thresholds, exact binary layouts,
   hash-string/varint conventions, root descriptor encoding/discovery.
4. Update strategy: COW tree on every push vs delta-map fragments + periodic
   cumulative compaction; who builds (CLI on push, Hub post-push/lazy, mirror
   import) and backfill ordering/GC.
5. Optional-depth hint in refs/control cache; skip pointers for ancestry; hash
   leaf direct depth-page hint.
6. **Resolved:** `logs/` retired into depth-tree leaves; `dirs/` becomes a
   directory page tree; `locs/` stays a per-leaf cache over the chunk-location
   page tree with layout-epoch stale healing. Open: whether the chunk-hash page
   tree replaces `FURLCHIX` as source of truth or is derived alongside it.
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
  (commit GET count, bytes, RTT waves, memory).
- Ocean-shaped fixture/backfill benchmark (28k+ commits; deep history, merges,
  tags); ensure log pagination overfetch bounded and hash lookup 2–3 reads.
- No regressions: full `pkg/history`/`pkg/repo`/Hub tests, `-race`,
  `scripts/bench-workloads`, CLI/Git perf matrix; encrypted-repo sealing tests.

## 8. Implementation & benchmark plan (big-bang clean-start wave)

Land as **one format wave/release** (e.g. v0.10.0), but implement in reviewable
slices on an integration branch (slice 1 mechanical `Snapshot`→`Commit` rename;
slice 2 `FURLCMIT` v1 commit record; slice 3 wire/CLI naming cleanup + commit
version guard; slice 4 required `FURLFLST` file-content records + `FURLHIDX` v5
kind plumbing (additive; manifests still v3); generic page-tree
codec/builder/fuzz; file-content consumption + manifest v4; directory tree;
commit graph + drop logs; chunk-location tree + locs epoch; history index
root descriptors; migration/backfill tooling; Hub pin/bump; ocean reload). Old
v0.9.2 stays installed for A/B benchmarks.

Benchmark gates vs current (v0.9.2):
- `scripts/bench-workloads -ops -ops-cold` full matrix (no regressions vs Git).
- Index/accelerator microbenchmarks: cold commit log/ancestry, cold dir
  listing, cold file read with/without locs, chunk lookup; bytes + GET counts +
  RTT waves under injected 50–100 ms latency; page sharing across similar
  commits; pack/index sizes (compressed objects vs current dirs/locs/logs/
  chunks indexes).
- Ocean-shaped fixture (28k+ commits, deep dirs, merges, large files): cold
  Hub page traces on staging/reloaded ocean; memory/RSS; backfill duration;
  stale-locs fallback/rebuild.
- Integrity: codec fuzz targets, corrupt/missing page fallbacks, encryption
  sealing/AAD, `go test -race ./...` both repos, Hub e2e.
