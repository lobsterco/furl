# 10 — Blob Layout Audit and Pack-Everything-Immutable v2 (Proposed)

Status: **implemented** in the v2 clean-start layout (`pkg/history`). This file
started as the pre-v2 audit and now documents the implemented pack format and
profiling gates. It is a clean-start format change: no migration shims,
pre-release buckets are reset.

---

## 1. Goals and non-negotiables

- **Minimize round trips / object count.** Blob storage costs are dominated by
  object count and round trips, not by bytes. Every immutable artifact should
  be written as a member of a packed object, not as a loose object.
- **Do not regress existing wins.** The perf numbers in `docs/09` and the
  round-trip budgets in `pkg/repo/load_scenarios_test.go`,
  `pkg/repo/roundtrip_opt_test.go`, and `pkg/manifest/low_rtt_test.go` are hard
  gates. Reads stay lazy via range GETs and coalescing where they are today.
- **Keep the invariants in `AGENTS.md`:** canonical deterministic formats with
  bounded decoders and fuzz targets; no mutable remote state; state-cache
  locking/durability; no mutable hardlinks; sparse-snapshot safety; `pkg/repo`
  only speaks `store.Store`; Hub reuses `pkg/*` instead of forking VCS logic.
- **Canonical writes keep fsync; advisory state cache skips fsync.**
- **Clean-start format decision only.** Bump magic/version; no JSON↔binary or
  loose↔packed compatibility shims.

---

## 2. Pre-v2 blob layout audit (historical baseline)

All remote object keys today (non-test), plus local-only state:

| Prefix / key | Contents | Typical size | Written by | Read path | Mutable / control? | Packable? |
| --- | --- | --- | --- | --- | --- | --- |
| `config.json` | format/dedup/encryption params | <1 KiB | `init` (`PutIfAbsent`) | open/clone | Immutable after init; control | No (needs loose open) |
| `keys/` | age/SSH key wrapped metadata | ~KiB | key setup | clone/open | create/delete control | No |
| `refs/branches/<name>` | `Ref` JSON (`commit`, `manifest`, timestamps) | <1 KiB | push/merge/update via CAS | branch resolution, List | **Mutable CAS** | No |
| `refs/tags.pack` | all tag refs in one zstd JSON map | small–medium | tag ops via CAS | tag list/resolve | **Mutable CAS** (already packed) | No (stays CAS) |
| `commits/<hash>` | commit record (parents, manifest, author, message, signature) | ~0.5–2 KiB | commit / import / merge | log, ancestry, resolve, merge | Immutable | **Yes** |
| `manifests/<hash>.zst` | Prolly manifest root + leaf pages | ~2 KiB–hundreds KiB | commit/import/merge | tree, diff, checkout, Hub browse | Immutable | **Yes** |
| `dirs/<manifestHash>.zst` | dir index v2 accelerator | ~KiB | commit/backfill | ls/tree/Hub fast path | Immutable (derived) | **Yes** |
| `locs/<leafHash>.zst` | leaf accelerator v2 | ~KiB | commit/backfill | clone/materialize/diff | Immutable (derived) | **Yes** |
| `logs/<anchor>.zst` | commit-log window summaries | ~KiB | commit/backfill | `furl log` | Immutable (derived) | **Yes** |
| `packs/<hash>.pack` | zstd chunks, 8 MiB target | ~8 MiB (up to ~16) | commit/push | materialize/fetch/diff | Immutable | Already packed; cold merge candidate |
| `indexes/<hash>.idx` | chunk → pack location index fragment | small | push | sync indexes → local index | Immutable | Index domain; compacted today |
| `indexes/c-<hash>.idx` | compacted multi-pack index | small | push best-effort sync compaction | sync indexes (newest only) | Immutable, deterministic | Compaction target |
| `events/<id>.json` | append-only push event stream | <1 KiB | push | `furl watch` via `ListAfter` | Immutable but **cursor-listed** | No (ordering/cursor requires loose keys) |

Local-only (never uploaded): `.furl/local-store/` mirrors remote object keys
for local commits; `.furl/state/` (JSON metadata, binary stat/pack snapshots,
framed logs, `dirwalk.bin`), `.furl/cache/` (chunk cache), `.furl/work/`,
`.furl/locks/`. Local layout must learn packs and the metadata index, but the
"never upload `.furl/state` or `.furl/cache`" invariant is unchanged.

### Findings

1. **Metadata object count is the bottleneck.** A typical commit creates
   `commits/<hash>` + root `manifests/<root>` (+ one changed leaf manifest
   per changed page in multi-leaf trees) + derived `dirs/`, `locs/`, `logs/`
   for tips. Import of a ~20k-commit Git history multiplies that per commit.
   The ocean mirror first push was **106,904 objects / 13.4 GiB** (~125 KiB
   average) taking **17m24s** object-rate-bound (~13–18 MiB/s), while the Git
   import itself took ~7m14s.
2. **Push round trips scale with object count.** `pkg/repo/sync.go` uploads
   each metadata prefix as individual immutable `PutIfAbsent` objects (with
   higher concurrency for small objects), and Hub's data plane costs two HTTP
   round trips per small object (presign + GET/PUT) unless batch-prefetched.
   Many small objects also amplify `List`, `backfill`, `clean`, and Hub admin.
3. **Compaction already works, but only for chunk indexes.**
   `maybeCompactRemoteIndexes` in `pkg/repo/sync.go` is the proven pattern:
   when ≥8 uncompacted `indexes/*.idx` are newer than the latest compacted
   index, it merges into a deterministic `PutIfAbsent` `indexes/c-<hash>.idx`
   synchronously after push, bounded by a 10s timeout, best-effort, and skips
   superseded indexes on sync. There is no equivalent for metadata, and no
   deletion/GC of superseded objects.
4. **`snapshots` vs `commit` vocabulary drift.** CLI and user-facing commands
   said `commit`/`log`; storage, refs, Hub API, and the `Snapshot` Go type said
   `snapshot`. Since v2 breaks the on-storage layout, align on **commit**
   everywhere (type, prefix, ref fields, Hub API, docs) — done in the
   accelerator-wave slices 1–3; Hub follow-up pending.
5. **Chunk packs are fine for writes but cold history inflates object count.**
   13.4 GiB at 8 MiB target is ~1,600–1,700 chunk pack objects; acceptable,
   but cold-pack merging via the same supersede machinery is a later lever
   only if measured as worthwhile.

**Audit action still required before implementation:** capture the live
object-prefix breakdown (count + bytes per prefix) for the ocean repository
and one representative large local repo, so pack thresholds are sized from
real counts rather than guesses.

### Implemented v2 directory layout

```text
config.json
keys/<id>.age
refs/branches/<name>
refs/tags.pack
events/<id>.json

chunks/
  packs/<hash>.pack          # chunk (file-byte) packs, 8 MiB target
  indexes/<hash>.idx         # chunk index fragments
  indexes/c-<hash>.idx       # compacted chunk index

history/
  packs/<hash>.pack          # immutable history packs (FURLHIST header/footer)
  indexes/<hash>.idx         # history index fragments
  indexes/c-<hash>.idx       # cumulative compacted history index
  tombstones/<logical-key>   # logical GC tombstones (clean deletes)
```

A commit is one logical record (`commits/<hash>`) plus new manifest and
sidecar members, written together as one small history pack on an online
commit or batched into large history packs during Git import. A member's bytes
are exactly the existing on-object bytes (existing compression/sealing/AAD).
As superseded by [`12-metadata-size-v4.md`](12-metadata-size-v4.md) and
[`13-perf-audit.md`](13-perf-audit.md), history indexes are now canonical
binary (`FURLHIDX` v3), commit records are canonical binary (`FURLSNPS` v2,
since replaced by `FURLCMIT` v1 without ancestor hints — [`docs/16`](16-commit-graph-and-accelerators.md) §2),
commit-log chunks are canonical binary (`FURLLGCH` v2), and chunk indexes/pack
footers are canonical binary (`FURLCHIX` v2 / `FURLCPFT` v2); the history pack
footer remains zstd JSON (`FURLHIST` v2) and carries the `(key, kind, hash,
offset, stored_len, raw_len)` lookup table. Manifest v2 adds a `recipe` member kind for
chunk-list recipes stored as logical `manifests/<hash>.rcp` (uncompressed
canonical `FURLRCPE`, sealed with AAD `recipe:<hash>` on encrypted repos);
recipes stay in the same manifest metadata namespace, so history packing,
Hub key/cache prefix handling, and push/clone replication require no new
top-level prefix. See [`11-metadata-size-v3.md`](11-metadata-size-v3.md) for the
measured manifest v2 design and results.

---

## 3. Uniform v2 model: pack everything immutable

**Rule:** every immutable content-addressed VCS object is stored only as a
member of an immutable content-addressed pack (deterministic bytes for
unencrypted repos; randomized AEAD sealing for encrypted repos). Only mutable/cursor/control objects
stay loose (`config.json`, `keys/`, `refs/` including `refs/tags.pack`,
`events/`).

### 3.1 Domains

- **History domain (`history/`):** commits, manifests (roots + leaves), dir
  indexes, leaf accelerators, commit-log chunks. One container format, one
  history index, one compaction/GC path.
- **Chunk domain (`chunks/`):** chunk packs and index format are unchanged
  (moved under `chunks/packs/` and `chunks/indexes/`). Cold-pack merging, if
  adopted, reuses the same supersede/GC pattern and chunk indexes, not a new
  design.
- **Loose control domain:** unchanged.
- **Loose immutable stream exception:** `events/` remains loose because
  `furl watch` depends on lexicographic `ListAfter("events/", cursor)`
  ordering of individual objects. Packing it would require a different cursor
  protocol; not worth it for one tiny object per push.

### 3.2 History pack container (`history/packs/<pack_hash>.pack`)

- **Magic/version:** `FURLHIST` header + u16 version/flags (12 bytes), zstd JSON
  footer with reversed-magic trailer (`TSIHLRUF`, same framing shape as chunk
  packs; the chunk pack body/footer themselves are now binary v2, see
  [`12-metadata-size-v4.md`](12-metadata-size-v4.md) §3 and
  [`13-perf-audit.md`](13-perf-audit.md)).
- **Pack key:** `history/packs/<blake3-of-entire-pack-bytes-hex>.pack` (content-addressed,
  immutable, `PutIfAbsent`). Builds that cover the exact same member set in
  canonical order produce the same key; otherwise key is still content-addressed
  and duplicates are benign.
- **Member bytes (v4 `FURLHIST` v2):** members store **canonical uncompressed
  plaintext** bytes (binary manifests/sidecars/recipes/commits/log chunks)
  plus per-member codec/sealing metadata instead of already
  compressed/sealed wire frames. Entry fields: `codec` (`0` raw plaintext,
  `1` zstd(plaintext), `2` zstd with raw dictionary = earlier base member's
  plaintext, `3` opaque wire fallback), `flags` bit 0 = payload sealed with
  the repo cipher (AAD derived from kind/hash: `manifest:`, `commit:` for
  commits, `recipe:`, `dirs:`, `locs:`, `logs:v1:`), `raw_len` = plaintext
  length, `base_offset` = earlier delta base member offset in the same pack
  (bounded chain depth 4, base ≤512 KiB), `hint` = content-similarity hint for
  compaction clustering. Delta operates on canonical plaintext (never ciphertext
  or existing zstd frames); payloads are sealed after encoding; readers verify
  decoded length and BLAKE3 object hashes for content-addressed kinds. Generic
  copy-path `PutIfAbsent` wire bytes are normalized back to plaintext (or stored
  opaquely if non-canonical). `Get` reconstructs loose wire bytes for existing
  readers, and `GetPlain` exposes canonical plaintext only to a matching repo
  cipher. See [`12-metadata-size-v4.md`](12-metadata-size-v4.md).
- **Footer:** self-describing sorted member table `(kind, hash, offset,
  stored_len, raw_len, compression, flags)` encoded canonically (bounded
  decoder + fuzz target), with `footer_len` + reversed-magic trailer at the end
  of the pack so the footer is recoverable with 2 range GETs and the metadata
  index is rebuildable from pack footers if lost. Index/offset validation rejects
  overlapping/out-of-bounds/trailing data.
- **Index rebuildability:** like chunk packs, a missing/corrupt history index
  is recoverable by listing `history/packs/` and reading footers.
- **Integrity trust model:** on unencrypted repos a history index/pack is trusted
  storage (like loose objects); on encrypted repos index, footer, and members
  are sealed with AAD, so tampering or member/key swapping fails decryption.
- **Determinism:** pack writer sorts members by `(kind, hash)` and uses
  deterministic compressors; unencrypted pack bytes are reproducible for tests.
  Encrypted footers/indexes are sealed with a fresh AEAD nonce, so identical
  logical content may produce distinct pack/index keys (content-addressed by
  their own sealed bytes; duplicates are benign and `Supersedes` keeps readers
  correct).

### 3.3 Commit bundle semantics

- A commit remains identified by its canonical commit-record hash (currently
  `Snapshot` hash; rename to `Commit`), and refs still point at that hash.
- New metadata created by a commit is written together as one **commit pack**
  (or entries appended to an import batch pack): commit record + new leaf
  manifests + root manifest + tip `dirs/`/`locs/`/`logs/` sidecars. This turns
  ~4–7 tiny objects into one pack object and makes "a commit is one file"
  practical without losing subtree dedup (unchanged leaves are still referenced
  by hash and not re-written).
- `furl import git` / bulk pushes fill large multi-commit packs directly
  (target-size batches) so a history import writes tens of packs, not tens of
  thousands of per-commit packs. Online single commits emit a small pack; later
  compaction merges many small packs into cold history packs.

### 3.4 History index (`history/indexes/`)

- Maps `(kind, hash) → (pack_hash, offset, stored_len, raw_len, compression,
  flags)`.
- Same model as chunk indexes: immutable fragments written per pack batch and
  a compacted index (`c-<hash>.idx`) that merges all compacted indexes plus
  non-superseded fragments it can see. Unencrypted compaction is deterministic;
  encrypted compaction uses randomized sealing and records `Supersedes` index
  keys so readers skip covered fragments.
- Implemented as a separate `history/indexes/` prefix/schema, never overloading
  chunk `chunks/indexes/`. A compacted `c-*` index is cumulative over all
  compacted indexes + recent fragments it can see, so independently compacting
  clients cannot drop each other's entries.
- Sync/ingest loads all compacted indexes plus every non-superseded fragment,
  with tombstones consulted from the same listing; index loss rebuilds the
  in-memory map from `history/packs/` footers. There is no loose-object fallback
  (clean-start format).
- Read path: local index lookup → one range GET of the member's bytes inside its
  pack (lock released during I/O so parallel metadata reads stay parallel). On a
  canonical commit/manifest miss the wrapper refreshes indexes and retries; a
  pack range failure refreshes once and retries if the location changed.
- `List` logically enumerates commits/manifests/sidecars from the in-memory
  index map (no pack listing required).

### 3.5 Compaction, GC, and deletion

- **Trigger:** local `Flush` compacts every 8 index fragments (index-only,
  keeping commit critical path free of delta CPU); bulk `import git` runs a
  best-effort local cold-pack compaction (`furl compact` for explicit
  local/remote runs); push calls a best-effort `MaybeCompact` on the destination
  history store, modelled on `maybeCompactRemoteIndexes`. Cold-pack compaction is
  geometric (smallest size class, 4× factor, bounded output packs, hot/tip packs
  kept full), publishes a cumulative compacted index with `Supersedes` and
  `SupersedesPacks`, then deletes replaced packs/indexes; it is idempotent and
  resumable after crashes (`docs/12`).
- **Async:** Hub runs compaction/GC jobs out-of-band (queue/worker or Cloud Run
  job) and exposes/records job status; clients can poll or ignore it.
- **GC:** physical pack deletion/compaction jobs (Hub async + explicit CLI) are
  still follow-up work; `furl clean` currently tombstones unreferenced logical
  history objects under `history/tombstones/` while chunk pack GC continues to
  delete chunk packs as before.
- **Safety order:** write new pack (`PutIfAbsent`, verify bytes/hash) →
  publish/update durable index (CAS/`PutIfAbsent`) → mark old packs/entries
  superseded → delete old packs only after a grace window, batched, idempotent.
  Never delete before every reader can discover the replacement via the index.
  Readers with a stale index that miss must resync and retry.
- **Reachability:** `furl clean` still verifies refs/commits/manifests/indexes
  before deleting. Logical history deletes are tombstoned; whole-pack physical
  GC (delete packs whose members are all unreferenced, or rewrite partially
  reachable packs during compaction) is the remaining follow-up for explicit
  pack reclamation.
- **Hub boundary:** Hub owns presigned data-plane access. Because clients must
  not delete immutable objects via arbitrary presigned DELETE, GC/deletion runs
  server-side in Hub (or via explicit admin API/job) with the same shared
  `pkg/manifest`/`pkg/chunk` primitives. Hub key allowlist and max put size must
  include `chunks/` and `history/`; batch presign and range coalescing continue
  to work for pack range reads.
- **Encryption:** preserve per-object AAD (`locs:<hash>`, `commit:<hash>`, manifest/dir/log AAD
  as today) and sealed bytes inside packs. Pack framing itself is not signed or
  encrypted beyond member sealing; no plaintext leak into pack keys/footers
  beyond hashes/kinds/sizes (sizes are already visible in object listings).

### 3.6 CLI / API consistency

- Storage logical key is `commits/<hash>` (no `.json` suffix); hidden
  `pkg/history` KindCommit tags commit members. The CLI, refs JSON (`commit`),
  commit AAD (`commit:<hash>`), SSHSIG namespace (`furl-commit`), and the Go
  type rename (`Snapshot`/`snapshot` → `Commit`/`commit`) landed in the
  accelerator wave's slices 1–3; the matching `furl-hub` PR adopts the same
  key/JSON/AAD/namespace contract (see `docs/03`).
- New/updated commands: `furl check`/`furl clean` understand packs; `furl
  backfill` writes derived sidecars into packs; `furl compact`/`gc` (naming
  TBD) for explicit maintenance; Hub admin ops endpoints/jobs for async work.

---

## 4. Regression gates and profiling plan

### 4.1 Existing gates to keep green (do not weaken)

Required repo checks from `AGENTS.md`:
`CGO_ENABLED=0 mise exec -- go build ./cmd/furl`,
`go vet ./...`, `go test -race -count=1 ./...`, `gofmt -l .` empty.

Round-trip budgets already encoded (run with `FURL_LOAD_TEST=1`):
- `TestRepoLatencyRoundTripBudgets`: one-file incremental push `Puts ≤ 16`,
  `Gets ≤ 10`, `Gets+Ranges ≤ 20`; sparse clone `Puts = 0`, `Gets ≤ 50`,
  `Ranges ≤ 12`; incremental pull `Puts = 0`, `Gets ≤ 40`, `Ranges ≤ 8`;
  large fetch `Gets ≤ 40`, `Ranges ≤ 12`.
- `TestRepoSmallFileScalingAndCachedStatus`, `TestRepoPackFragmentationLoad`,
  `TestRepoFailureRecoveryAtScale`.
- `pkg/manifest/low_rtt_test.go` single-leaf lookups/dir indexes; `furl diff`
  200k-entry claim remains 2 GETs / ~1.2 ms.
- `pkg/repo/sync_compact_test.go` compaction behavior (threshold,
  best-effort, incremental/parallel under latency, backdated offline indexes,
  superseded index sync skip).
- All benchmark claims in `docs/09` re-run with the commands listed there; add
  explicit v2 object-count expectations to tests (e.g., commit metadata pack
  count, import pack count, incremental push puts).

### 4.2 Profiling matrix (before vs after, same host/remote)

1. **Unit/round-trip:** `FURL_LOAD_TEST=1 CGO_ENABLED=0 mise exec -- go test -v
   -count=1 ./pkg/repo ./pkg/manifest ./pkg/chunk` plus latency/load scenarios
   and `scripts/bench-workloads -quick` + full `-ops -ops-cold` scenarios.
2. **Per-workflow object/round-trip accounting:** record GETs/ranges/PUTs by
   prefix, object count by prefix, bytes, wall time for: init, first commit,
   one-file commit, incremental push, sparse clone, full clone, incremental
   pull, large fetch, log, tree, diff, backfill, clean, compaction/GC,
   encrypted variants.
3. **Big Git import + push to a bucket (the fruit):** import `lobsterco/ocean`
   (or an equivalent ~20k-commit repo) with `furl import git --incremental
   --no-checkout`, then push to a real object-store bucket (e.g. R2/S3 test
   bucket) on the same runner/latency profile as the original mirror run.
   Compare: objects written, PUT count, wall time, bytes/s, and total
   import+push versus the baseline **106,904 objects / 13.4 GiB / 17m24s push /
   24m38s total**. Also measure a second incremental push and fresh clone.
   Capture the per-prefix breakdown before implementation as the baseline.
4. **Hub end-to-end:** repeat the ocean mirror against Hub with v2 (requires
   matching `furl-hub` changes + reset repo) and verify presigned data plane,
   metadata index sync, async compaction, and admin ops.
5. **Guardrail:** no regression beyond noise in `docs/09` public claims or
   existing round-trip budgets; expected improvements: metadata object count
   orders of magnitude lower, import+push bounded by pack count not commit count.

---

## 5. Implementation plan (one PR, structured in commits)

One big v2 PR in `furl` plus a matching `furl-hub` PR (Hub imports `pkg/*`;
it cannot be changed from the `furl` repo). Land clean-start only.

1. Audit/profiling harness additions + baseline capture (prefix counts,
   object/PUT/range metrics, ocean import+push script/repro instructions).
   The follow-up manifest v2 metadata-size reduction is documented and measured
   in [`11-metadata-size-v3.md`](11-metadata-size-v3.md).
2. Metadata pack codec + bounded decoders/fuzz tests; deterministic writer;
   footer recovery; encryption semantics tests.
3. Metadata index format + sync/merge/compaction + local binary cache; reuse
   chunk index patterns.
4. Commit/manifest/dir/loc/log read+write switch to packs; commit→bundle pack;
   import batch packs; snapshot→commit rename across packages/CLI/Hub API
   (landed in slices 1–3; Hub follow-up pending).
5. Compaction + GC engine (sync opportunistic writer path, CLI explicit
   dry-run/sync/async, Hub async job + server-side delete + allowlist updates);
   clean/check/backfill/load-scenario updates.
6. Chunk cold-pack merge only if audit/measurement shows a real win; otherwise
   keep 8 MiB target and note the decision.
7. Docs (`02`, `03`, `04`, `07`, `09`, this file), round-trip budget updates,
   full benchmark/profile pass including ocean import+push and Hub mirror;
   reset local test buckets and ocean mirror repo for clean start.

---

## 6. Open questions to settle during implementation

- Exact pack size targets: metadata pack target (e.g. 64 MiB default?),
  per-commit small-pack threshold, cold chunk-pack merge target and range-read
  waste tradeoff.
- Physical history-pack GC/deletion jobs (Hub async worker + CLI command) and
  tombstone compaction; currently tombstones hide logical deletes while old
  packs remain immutable.
- How many metadata entries a single commit pack carries for multi-leaf trees
  vs derived sidecars (always include tip sidecars? backfill writes them into
  packs?).
- Hub async job infrastructure (existing queue/worker vs cron/Cloud Run job)
  and how job status is surfaced in admin ops JSON.
- Compaction grace window and deletion batching constraints on S3/R2/GCS/Hub;
  local `.furl/local-store` GC behavior.
- Whether any pre-release compatibility shim is wanted (current decision: none,
  clean start).
