# UX audit & hardening checklist

This document tracks user-facing friction, data-safety issues, and Git-parity
gaps found during the clone/workload/UX audit. It is a working checklist, not a
finalized contract. Items marked **DONE** are on `main`/the current branch;
items marked **OPEN** still need a design decision or implementation.

## Already fixed (commit 0663de3)

- Clone refuses to overwrite a non-empty destination and cleans up a
  newly-created destination on failure.
- Clone defaults to the only remote branch when `main` is absent; explicit
  missing-branch errors list available branches.
- Pull refuses conflicting/ancestor-path local edits and updates the branch ref
  only after materialization succeeds; detached pull has a clear error.
- Fetch refuses to overwrite existing local files unless `--force` (a clean
  identical file is allowed), and help documents `--force`.
- `evict` and `rm` validate all matches before deleting anything.
- `commit --overwrite-unmaterialized` now records the local file bytes instead
  of silently carrying forward the old remote entry.
- Clean `status --json` emits `"changes": []`; documented
  `FURL_S3_ENDPOINT` / `FURL_S3_PATH_STYLE` / `FURL_GCS_ENDPOINT` env vars are
  honored; Git post-commit hook matches both no-op messages.

## Review follow-ups (from PR #101)

All three follow-ups are **DONE** on `fix/merge-cat-followups`:

- **Oracle fuzz merge coverage (#2)** — `TestMergeOracleFuzz` drives randomized
  branch commits and clean/conflicted three-way merges against an independent
  tree oracle, asserting manifest/disk equality and two-parent merge commits.
- **Pending-merge status hashing (#4)** — pending-merge conflict state records
  the conflict file's `mtime/ctime/size/inode/mode` stamp; untouched conflict
  files skip hashing in `status`, while changed files fall back to hashing.
- **`cat --out` symlink hardening (#6)** — symlink temp paths are created
  directly with a random O_EXCL-style retry (no create-then-remove window),
  regular temp files are fsynced before rename and the output directory after
  rename, and `cat --out` still preserves symlink targets and executable modes.

## Open items

### P0 / safety and wrong history

1. **Merge semantics** — **DONE** on `perf/clone-pipelined-materialization`
   (finalized design below): atomic clean auto-commit, persisted conflict-only
   pending state, clean-tree guard, `--resolve`/`--abort`, status reporting,
   checkout/branch mutation lock, nonzero conflict exit; removed `--incoming`,
   `--all`, `--clear`, and positional cherry-pick.
2. **Branch safety & worktree model** — **DONE** on `safety/branch-safety`:
   worktrees under `.furl/work/` are immutable-bound to one branch; only the
   primary checkout can `branch switch`. `branch create` makes a ref only;
   `branch new` refuses existing local, default-remote, or live-checkout
   names, claims the ref create-once before building a temp sibling checkout
   and atomically renaming it into place, and refuses non-empty/non-directory
   targets. `branch switch` requires a clean root and supports `--drop [--force]`
   to remove the target branch's worktree (pending merges still refused).
   `branch drop` removes a non-current worktree keeping the ref; `branch delete`
   deletes the ref and any non-current worktree; both refuse current checkouts
   and refs open elsewhere even with `--force` (legacy `branch rm`/`-D` aliases
   them). `EnsureCheckout` uses the same atomic/non-empty checks and prunes
   stale registry rows. Per-branch locks under `.furl/locks/` serialize
   create/new, EnsureCheckout, switch, drop, and delete across goroutines
   and processes. Removed `--here` and `--dir`.
3. **`furl init` UX** — **DONE**: bare paths are always directories
   (`furl init ./dir`), remotes require a URI scheme (`file://` for local
   folders; `InitWithOptions` rejects bare-path remotes), two positionals
   require the remote URI first, and more than two args error. Remote init
   runs the conditional-write probe for custom endpoints and rolls back `.furl`
   on failure.
4. **Ctrl-C cleanup** — **DONE** on `fix/ctrl-c-cleanup`: one root signal
   context drives all commands; first SIGINT/SIGTERM cancels work and exits
   130/143 with a prompt to press Ctrl-C again to force quit; a second signal
   exits immediately. Materialization checks context per chunk and removes
   partial fresh/temp files; init/clone/branch/merge/commit keep their existing
   atomic rollback/no-ref-advance behavior on cancellation. Individual
   `signal.NotifyContext` handlers in watch/MCP/login/integrations were removed.
5. **Shallow clone / fetch history** — clones still cache only the current
   snapshot; older history defaults to lazy remote read-through. **DONE (fetch
   side)**: `furl fetch` now takes optional positional paths/dirs/globs plus
   `--view`/`--all-paths` for working-tree materialization, or history selectors
   `--ref`/`--all-refs`/`--depth N`/`--metadata-only` to copy selected history
   metadata and (by default) content into the durable local store. Depth counts
   ancestry levels from the ref (tip=1; merge parents at the same level both
   count; 0 = all ancestors); paths default to the active checkout view;
   path-scoped metadata/content avoids other paths' chunks.
   Remote-only refs cache a local `refs/remotes/<remote>/<branch>` pointer
   without creating a local branch/worktree. `--full` was renamed to
   `--all-paths` across clone/branch/cd (`--full` remains a hidden alias), and
   `--all-paths` conflicts with `--view`/path selectors.
   **DONE (clone side)** on `feat/clone-history`: `clone --depth N` (0 = all
   reachable) fetches selected history into the durable local store after
   checkout using the clone's view/path selection; `--all-refs` widens history
   to all branches/tags and `--metadata-only` omits history content.
6. **`watch --exec` delivery** — **DONE** on `fix/watch-exec-delivery`:
   `PollEvents` supports deferred cursor commit, and watch advances the cursor
   only after every matched `--exec` hook succeeds. A failed hook leaves the
   cursor (and any explicit `--since`) unchanged so the next poll or restart
   retries the event at-least-once; `--once` returns nonzero and preserves the
   uncommitted cursor. Hooks are processed in event order and delivery stops
   at the first failure.

### P1 / scriptability and friction

7. **Exit codes / scriptability** — **DONE** on `fix/scriptability-exit-codes`:
   merge conflicts/partial resolve already exited nonzero; `commit` with nothing
   to do now exits nonzero (`nothing to commit`, with
   `{"nothing_to_commit":true}` under `--json`); `status --short`/`-s` and
   `--porcelain` emit sorted `<code> <path>` lines (`A`/`M`/`D`/`C`, unresolved
   merge conflicts as `U`; conflicts with `--json` error). Added `--json` output
   to remaining core commands: `init`, `clone`, `push`, `pull`, `commit`,
   `fetch`, `evict`, `rm`, `restore`, `tree`, branch create/new/switch/drop/
   delete/rm, tag create/rm, remote add/set/rename/rm/default, key gen/add/rm,
   identity set/unset, ignore set/unset, and git hooks install/rm. `cat` stays
   raw file output; `cd`/`shell-init` stay shell-oriented.
8. **No-match success** — **DONE** on `fix/cli-friction-bundle`: `ls`/`tree`
   on missing explicit paths error, `fetch` paths/history selections error,
   `evict` errors when no tracked path matches, and `commit <msg> <typo-path>`
   errors with a specific path-no-match message.
9. **`reset -f` semantics** — **DONE** on `fix/cli-friction-bundle`: forced
   reset now removes untracked files as the prompt states (in addition to
   restoring tracked modified/deleted files), and counts them in `discarded`.
10. **Tag force/push semantics** — **DONE** on `fix/cli-friction-bundle`:
    `push` adds missing remote tags but fails loudly when a remote tag points at
    a different snapshot than the local tag; `push --force-tags` overwrites
    those conflicts, and `furl tag rm <name> --remote [name]` deletes a remote
    tag explicitly (local tag remains).
11. **`merge --to` path resolution** — **DONE**: `--resolve` paths/globs with
    `--to` now resolve relative to the target checkout root.
12. **Docs stale command names** — **DONE** on `fix/cli-friction-bundle`:
    replaced legacy `snap`/`unfurl`/`shed`/fork wording with `commit`/`fetch`/
    `evict`/worktree terminology across docs, DESIGN, ROADMAP, and AGENTS, and
    aligned sparse-view docs with current fetch/evict semantics.
13. **Destructive confirmation / `--yes` audit** — **DONE** on
    `fix/destructive-confirmations`: `-f/--force` authorizes an otherwise-refused
    destructive action while `-y/--yes` bypasses confirmation and is required
    non-interactively when a command prompts. Added `-y/--yes` + confirmation to
    `branch switch --drop --force`, `hub branch rm`, `hub key rm`,
    `hub token revoke`, `tag rm` (local and `--remote`), and `merge --abort`
    (only when a merge is pending; legacy links included). File-level commands
    (`fetch --force`, `evict --force`, `rm --force`, `restore`) remain
    explicit-path/force operations without prompts.

### P2 / performance and platform

14. **`furl branch` performance** — **DONE** on `fix/perf-branch-status`:
    branch listing now reuses the shared local store/DB/config instead of
    reopening a full Repo (and remote/cipher) per checkout, runs dirty checks in
    bounded parallel (up to 4), and supports `furl branch --no-dirty` to skip
    working-tree scans entirely. A state-cache wipe still requires hashing when
    dirty state is requested, but the opt-out covers large-workspace listing.
15. **Path-scoped `status <subdir>`** — **DONE** on `fix/perf-branch-status`:
    status with path filters now prunes unrelated directories during the walk
    and filters the parent manifest to the requested paths (commit/diff scans
    that need the full tree are unchanged). Added a regression test with an
    unreadable sibling directory to prove it is not traversed.
16. **Platform caveats undocumented** — **DONE** on
    `fix/cli-friction-bundle`: added `docs/04` platform caveats covering
    darwin/linux-only self-update, `sh -c` watch hooks, zsh/bash/fish
    shell-init, non-Unix reflink fallbacks, and stat-cache inode limitations.
17. **Hub auth error hints** — **DONE** on `fix/hub-auth-hints`: Hub 401/403
    responses now append (run `furl hub login` to authenticate) across the CLI
    Hub API client (`hub repo/branch/key/token/status/ci/integrations`, `pr`),
    `hub diff share`, `hub whoami`, the Hub store backend used by clone/push/pull,
    and the MCP Hub client. Non-auth errors are unchanged, and
    `errors.Is(err, store.ErrPermissionDenied)` still matches.
18. **Packed tag refs** — **DONE** on `fix/ctrl-c-cleanup`: all tags live in
    one zstd-compressed `refs/tags.pack` CAS object; `ListTags`/`ReadTag` are a
    single `Get`, push/clone/pull merge tags with at most one pack write.
    (The temporary loose `refs/tags/<name>` fallback/migration was removed in
    the clean-start format pass, item #22.) Once the pack exists it is
    authoritative; old clients
    writing loose tags are not overlaid.
19. **Status/commit performance vs Git** — **DONE** on
    `perf/status-commit-profile`: reran `scripts/bench-workloads -ops -ops-cold`
    on 5,000 small files and profiled in-process `status`/`commit` with pprof.
    Findings: warm `status` was filesystem-walk dominated (CPU ~85% in
    lstat/readdir/open, <4% SQLite, ~1% manifest decode) with ~11ms CLI
    startup overhead; cold `status` spends ~92% in `os.Open`/reads re-hashing
    files after the stat cache is wiped; one-file `commit` was dominated by the
    parallel full-tree walk plus sequential accelerator rebuilding, where
    `writeManifestAccelerators` issued one SQLite `ChunkLocationWithSource`
    query per chunk for every leaf (~21% of commit CPU / ~24% cumulative) and
    local metadata writes paid one `File.Sync()`/`F_FULLFSYNC` (~4.4ms each on
    macOS) for every derived sidecar.
    Fixes: (a) resolve all entry chunk locations in batched SQLite queries
    (`batchedLookupChunk`, reusing `ChunkLocationsWithSource`) for commit and
    stack-sync manifests; (b) on Darwin, read directory metadata in bulk with
    `getattrlistbulk` (`readScanDirBulk`), replacing readdir_r plus one lstat
    per file with one syscall per directory batch (fallback to
    `os.ReadDir`/`DirEntry.Info`/`os.Lstat` on other platforms or unsupported
    filesystems); (c) write derived/additive sidecars (dirs, locs/accelerators,
    ancestors) through an unsynced local-store view, since readers fall back
    to canonical objects if they are lost/corrupt; (d) skip rebuilding leaf
    accelerators whose v1/v2 sidecars already exist; (e) avoid joining per-file
    absolute paths on the cached status path. Canonical pack/index/manifest/
    snapshot/ref/checkout writes keep full fsync.
    Measurements on the 5k small-files harness (warm repeated medians):
    warm `status` in-process ~11.8ms -> ~8.4ms (~29% faster), CLI ~26.2ms ->
    ~23.8ms (startup ~11ms remains); cold status ~95-100ms unchanged (file
    opens/reads are unavoidable without a stat cache); CLI one-file `commit`
    ~144ms -> ~94ms (~35% faster; Git ~17.6ms), with ~31ms remaining in
    canonical-object F_FULLFSYNCs on macOS plus metadata serialization and
    startup.

20. **Streaming sorted scan + view-aware manifest loading** — **DONE**
    (audited 2026-12-28; streaming scan foundation landed on
    `perf/streaming-view-scan`):
    `pkg/repo` now scans with a sorted 3-way streaming merge over (1) a
    recursive DFS filesystem walker that sorts each directory with Git-style
    `name/` ordering, (2) a path-ordered manifest `EntryStream` that loads one
    leaf page at a time and supports lazy `Lookup` for skipped leaves, and
    (3) a stat-cache stream in `(checkout_id, path)` primary-key order. No full
    parent slice/map or stat-cache map is materialized; `statusMergeInfo` only
    loads the full head map while a merge is pending. Status scans skip manifest
    leaves that cannot intersect the active view or path filter, while on-disk
    paths outside the view lazily resolve parent entries in skipped leaves so
    collision/unchanged semantics stay exact; pending overrides protect their
    leaves from skipping. Commit and diff also use the streaming merge
    (`needEntries` loads every leaf) and stage chunks sequentially in sorted
    path order.
    Benchmark harness: `pkg/repo/scan_view_bench_test.go` (20k total files,
    200-file `src/**` sparse view);
    `CGO_ENABLED=0 mise exec -- go test -run '^$' -bench '^BenchmarkScan$' -benchmem -benchtime=5x -count=3 ./pkg/repo`
    (sizes via `FURL_BENCH_TOTAL_FILES`/`FURL_BENCH_VIEW_FILES`).
    Before (`52dedfb`) -> after medians:
    - Full/Status: ~21.0ms / 50.9MB / 264k allocs ->
      ~42.7ms / 33.7MB / 264k allocs
    - SparseView/Status: ~7.2ms / 40.0MB / 83k allocs ->
      ~0.75ms / 0.67MB / 4.1k allocs
    - PathScoped/Status: ~17.3ms / 42.9MB / 222k allocs ->
      ~10.2ms / 7.1MB / 143k allocs
    - Full/Commit: ~128ms / 171.8MB / 673k allocs ->
      ~152.9ms / 146.6MB / 673k allocs
    - SparseView/Commit: ~92.1ms / 135.0MB / 412k allocs ->
      ~99.5ms / 127.1MB / 411k allocs
    Memory drops across all scenarios (full status ~34%, sparse status ~98%,
    path-scoped status ~84%, commits ~15%/6%), and sparse/path-scoped status is
    dramatically faster. Follow-up pipelining landed: the sorted walker,
    manifest `EntryStream`, and stat stream run as bounded batch producers
    feeding the merge, so their wall times overlap rather than sum (the stat
    producer remains the sole state-cache stream while open). Status/diff
    use a slim stat query without `chunks_json`/`checkout_id`, and producer
    batch slices are pooled/reused. Latest medians: Full/Status ~20.9ms / 33MB /
    224k allocs; SparseView/Status ~0.59ms / 0.85MB / 3.8k allocs;
    PathScoped/Status ~9.4ms / 5.0MB / 103k allocs; Full/Commit ~126ms / 150MB;
    SparseView/Commit ~97ms / 120-129MB.
    Audit (2026-12-28): parallel directory-frame prefetch was prototyped and
    regressed on APFS; deep directory-open cost is now handled by the advisory
    `.furl/state/dirwalk.bin` cache (#125). The manifest JSON decode allocation
    note is obsolete now that canonical manifests are binary (`FURLMFMT`, #121).
    Incremental leaf hash/plaintext reuse landed (#119/#123); what remains is
    optional future optimization, not an open correctness item: commit still
    loads every parent leaf and rebuilds the dir index from all entries
    (full parent page-ref reuse/view-aware commit leaf skipping/incremental
    dir-index patching), and staged-chunk validation still builds the
    `KnownChunks` map. The benchmark numbers above predate the binary-manifest,
    clone, local-cache, and accelerator work (#116–#125); rerun
    `BenchmarkScan` before pursuing further scan optimizations.
    Assessment (2026-12-29): after fresh Apple M4 Max measurements (32k-file
    warm status 42ms, cold status 456ms, 100k-file first snapshot 3.2s),
    the remaining full parent page-ref reuse / view-aware commit leaf skipping
    / incremental dir-index patching and narrower `KnownChunks` staged
    validation are **not worth prioritizing now**. Staged validation is
    sub-millisecond (10k keys ~0.39ms) and protects incomplete snapshot
    detection; commit leaf/index reuse adds canonical-format/correctness
    complexity for tens of ms. Re-profile real repos if commit latency becomes
    a visible pain; cold status and remote small-object latency are higher
    leverage.
21. **Drop SQLite / redesign local caches as local files** — **DONE** on
    `perf/binary-caches` (no users yet, so no migration path). `internal/workspace`
    no longer has a SQLite state database: `.furl/state/` now holds
    - `checkouts.json`, `meta.json`, `ingested.json`: small JSON documents
      rewritten atomically (temp+rename) under the state lock,
    - `stat/<checkout>.snap` + `.log`: per-checkout sorted binary stat snapshot
      (path-sorted records with stat tuple, 64-byte ASCII hex file hash, inline
      chunk hash list; offset table footer) plus CRC-framed append log with
      automatic compaction (`clamp(snapSize/8, 256 KiB, 32 MiB)`), zero-copy
      string views into one heap buffer, slim stream skips chunk parsing,
    - `pack/index.snap` + `.log`: sorted binary chunk-location index keyed by
      hash bytes with offset table, framed append log, streaming
      rewrite/compaction for deletes/source renames, cached per-process view
      keyed by file stamps,
    - `cache/`: chunk cache derived from directory metadata (mtime LRU, scanned
      only on eviction; no `chunk_cache` table).
    Every `DB` operation takes an in-process `RWMutex` and an advisory `flock`
    on `.furl/locks/state.lock` (shared reads, exclusive writes, 5s timeout);
    state writes skip fsync because they are advisory/rebuildable. Contracts
    updated in `docs/04`, `docs/05`, `docs/02`, and `AGENTS.md`.
    `modernc.org/sqlite` remains only for the `pkg/diff` SQLite diff adapter
    (it does not touch local state).
    Measured with `docs/09-benchmarks.md` (10k files, balanced shape, 3x):
    Full/Status 12.1ms/112k → **11.2ms/62k allocs**; PathScoped/Narrow
    5.64ms/57k → **2.05ms/7k**; Commit/OneFile 95.5ms/345k →
    **85.2ms/156k**; Commit/Batch64 122.5ms/356k → **112.8ms/166k**;
    Status/Cold 140.5ms/343k → 145.4ms/183k. In the 20k `BenchmarkScan`
    comparison against a `origin/main` worktree: Full/Status 22.5→22.1ms
    (224k→124k allocs), PathScoped/Status 9.5→1.65ms, Full/Commit
    128→102.7ms (673k→293k), SparseView/Commit 101→75ms.
22. **Cold-start in-bucket representation** — **DONE** on
    `perf/binary-manifests` (clean-slate binary manifest/dir/accelerator
    formats; fast JSON decoder retired). Binary
    in-bucket manifests for cold-start decode speed is separate from storage
    size/wire time. Profiling showed manifest zstd+JSON decode was 65–95% of
    remaining allocations across status/diff/commit, so `pkg/manifest` now has
    a zero-copy fast decoder for canonical manifest JSON (string views into the
    decompressed buffer, exact-size entries/chunk arenas, `encoding/json`
    fallback on escapes/unknown fields/duplicates/invalid UTF-8; fuzzed
    against encoding/json). That cut 20k status 84k → 1.4k allocs (224k → 1.4k
    since main), commit 233k → 70k (673k since main), and harness diff
    ~126ms → ~90ms without changing the wire format. Remaining: if cold clone/profile still shows decode/zstd
    overhead, define a fast-deserializing additive binary entry sidecar (e.g.
    `entries/v1-<leafHash>.zst` or v3 accelerator) with canonical JSON
    manifests kept for compatibility, or a versioned clean-slate binary leaf
    format given there are no users yet; `furl-hub` and docs/03 contracts move
    together. Clean-start binary codecs now live in `pkg/manifest/codec.go`
    (manifest `FURLMFMT`, dir index `FURLDIRM`, leaf accelerator `FURLLOCA`);
    snapshots/refs/tags/logs stay JSON. On `BenchmarkScan` 20k:
    Full/Status 19.8ms/20.8MB/1.1k -> **16.3ms/15.4MB/1.1k allocs**;
    Full/Commit 87ms/64MB/6.9k -> **74.7ms/60MB/6.2k**;
    SparseView/Commit 61ms -> **40.9ms**. Clean-start legacy removal also
    landed: v1 JSON `locs/` dual-write/fallback, `ancestors/` snapshot
    sidecars, and loose `refs/tags/<name>` readers are gone; backfill targets
    dirs/locs/logs only. Next: reset prod/dev buckets and local state.
23. **Cold working-tree hashing** — **DONE** on `perf/cold-parallel-scan`
    (stacked on #117). Cold `status` (cleared stat cache) was 85% raw syscalls
    with `open` ~59%, single-threaded. Cache-miss file reads/hashes now run in
    path-order batches (128) through a bounded worker pool (4 workers; higher
    concurrency regressed on APFS metadata locks: 16 workers ~3x slower than
    sequential). Warm status stays inline (cache hits never enter the worker
    batch). 20k cold status ~465ms → ~218ms harness; `BenchmarkScanMatrix`
    balanced/Status/Cold 145ms → 89ms, deep 188ms → 171ms. Next cold targets:
    clone/remote phase profile, then parallel commit staging, and cold file
    open/hash allocation trimming.
25. **Cold clone materialization** — **DONE** on `perf/clone-materialize`.
    Profiling a 20k tiny-file clone showed ~96% CPU in materialization
    (`writeEntriesWithSeed`/`os.OpenFile`); metadata decode was tiny (~3% of
    alloc objects), so binary in-bucket manifests (#22) would not help cold
    clone materially. Changes: fresh-target materialization now skips the
    pre-write `Lstat` for known-fresh clone destinations, reuses `f.Stat()`
    from the open file for the stat row instead of a post-write path
    `os.Lstat`, and skips the redundant `Fchmod` when the created mode already
    matches. Write concurrency is capped at 4 independently of network fetch
    concurrency: 16 concurrent file creators thrashed APFS directory metadata
    (20k-file clone 3.24s → **1.60s**; default 16 writers were ~2x slower in
    the clone harness). Note the 4-writer cap is tuned on APFS and applies to
    all materialization paths; validate on Linux/NVMe and remote clones.
    Next: remote object-store clone profile to
    separate network/range-fetch cost from local materialization.
24. **Commit path allocations/decode** — **DONE** on `perf/commit-path`.
    `LoadBuiltSealed` reuses decompressed canonical plaintext for root/leaves
    instead of re-marshaling every leaf; `BuildIncrementalWithCipher` avoids
    copying already-sorted entries; `BuildDirIndex` segments paths with
    substring views and one combined node map instead of `strings.Split`/
    `Join` plus nested maps; manifest compression uses one persistent zstd
    encoder (sync.Pool was GC-evicted, reallocating a ~16MB history nearly
    every commit); `readAll` reuses LocalFS's already-read bytes instead of
    double-copying with `io.ReadAll`; scan pre-sizes entries from
    `TotalFiles`. `BenchmarkScan` 20k Full/Commit 101ms / 70k allocs / 120MB
    -> **87ms / 6.9k allocs / 64MB**; SparseView/Commit 72ms / 68k -> 61ms /
    4.9k; matrix one-file commit 80 -> 76ms, batch64 126 -> 100ms, delete32
    119 -> 78ms, file<->dir 99 -> 67ms; harness one-file commit ~78 -> ~64ms.
26. **Working-tree diff** — **DONE** on `perf/diff-direct-entries`.
    Profiling a 5k one-change working-tree diff showed ~25ms in-process:
    scan 5.5ms, build working manifest 0.9ms, **persist 2 leaves + root to a
    temp `LocalFS` 15–21ms** (three canonical fsyncs), diff manifests 2ms.
    Diff now compares the scan entries directly against the left-side entries
    via `manifest.DiffEntries`, removing the throwaway manifest encode,
    compression, temp store, fsyncs, and temp-dir cleanup. In-process 5k
    `diff --stat` 25.2 -> **3.7ms**, `diff` 25.9 -> **4.7ms**; CLI 41.3 ->
    **18.3ms** (`--stat`) and 41.4 -> **19.7ms** (`diff`); deep-files (7k dirs)
    `--stat` 171.9 -> **103.1ms** (remaining cost is directory walk). A
    follow-up captures `FileChange`s during the scan when the left ref is HEAD
    (no second left-manifest decode) and replaces the cold-scan goroutine-per-
    file fan-out with a bounded per-batch worker pool: cold status 40.1 ->
    **32.9ms**, cold diff 40.0 -> **33.1ms**. Note:
    a naive clean-tree early return from scan changes is invalid when the left
    ref isn't HEAD (e.g. `furl diff remote/main`), so the direct compare still
    runs for those non-HEAD left refs. The direct merge also avoids per-unchanged-entry Entry copies
    (`DiffEntries` allocs ~1KB/run instead of ~1MB); small diff total allocs
    dropped ~8.6MB -> ~7.4MB/iter. Next diff targets: deep-tree directory walk
    and CLI startup/init.

27. **Commit micro-optimizations** — **DONE** on `perf/commit-small-wins`.
    One-file commit profiling (5k fixture, in-process) was 55ms with ~29MB
    allocated per commit. Changes without changing durability:
    (a) `writeManifestAccelerators` now resolves chunk locations only for
    leaves whose accelerator is actually being written (instead of all entries)
    and builds dir index + leaf accelerator concurrently; (b) `PackWriter` and
    index encoding reuse pooled zstd encoders (`Close()` returns the encoder);
    (c) manifest/dir-index/leaf-accelerator binary encoders pre-size buffers
    for real entry sizes instead of growing repeatedly; (d) commit overlaps
    pack flush/index/verify with previous-manifest load + incremental build,
    and overlaps canonical manifest persistence with derived accelerator
    builds. In-process one-file commit 54.9 -> **45.1ms** (~18%) and
    allocations ~29.4MB -> ~24.5MB/commit; the seven canonical fsyncs (pack, index, manifest leaf/root, snapshot, ref, checkout) remain unchanged.
    Next: deep-directory walk (#2) and checkout/fsync concurrency only if we
    accept a durability/locking design change.

28. **Leaf accelerator v2** — **DONE** on `perf/accel-v2`.
    Leaf accelerators duplicated the manifest leaf's entries and repeated chunk
    hashes in both entry chunk lists and location records; in the 5k fixture
    `locs/` totalled ~56MB vs ~47MB of manifests. v2 (`FURLLOCA`
    `acceleratorCodecVersion=2`) stores chunk locations only with varint
    pack_idx/offset/stored/raw fields; entries stay in canonical manifest leaves.
    `FindEntryAcceleratedSealed` fetches leaf manifest + locs in parallel (same
    RTT wave as before), while Hub/clone/cat paths either already had the leaf or
    fetch both together. Directory index v2 simultaneously drops redundant child
    paths, encodes child kind as a byte, and varint-encodes counts/size/files.
    Fresh 5k commit: `locs/` 460KB -> **212KB** (~54% smaller compressed, 2
    objects), `dirs/` 28KB -> **16KB** (~43%; large dir index 22KB -> 10.5KB);
    manifests unchanged (388KB) and small JSON `logs/` windows unchanged. This
    cuts Hub preview/read bytes and push/clone metadata bytes with no extra
    roundtrip wave; async best-effort Hub backfill remains the recovery path for
    missing sidecars.

29. **Push tip-only derived sidecars** — **DONE** on `perf/deep-walk-push`.
    Push previously uploaded every missing `dirs/`, `locs/`, and `logs/`
    sidecar across all pushed commits. It now uploads only the pushed ref tips'
    sidecars (branch + tag tip dir indexes, leaf accelerators, commit-log
    windows); historical sidecars are rebuilt lazily via Hub best-effort backfill
    or `furl backfill`. Local file-remote push for the 5k fixture: small
    243ms -> **181ms**, deep 248ms -> **199ms**; object/byte count drops on
    real remotes too while tip browse/preview stays fast.
30. **Deep-tree directory walk cache** — **DONE** on `perf/deep-walk-push`.
    Profiling deep-files showed ~8.2k directories and ~67ms just opening them
    (getattrlistbulk per dir). `.furl/state/dirwalk.bin` now caches directories
    that contain only subdirectories (mtime/ctime/size/inode + child names);
    `lstat` validates them and skips open/readdir, while leaf dirs with files
    are always re-read. Deep-files (warm cache): status 151 -> **135ms**, cold
    status 240 -> **105ms**, commit 157 -> **111ms**, dirty commit 151 ->
    **89ms**, diff/stat 110 -> **45ms**. First scan writes the cache (slightly
    more work once); stale/corrupt caches read as empty; changes to a cached
    dir's entries change its mtime/ctime and invalidate it (ctime also catches
    a restored mtime).
31. **ctime in file change detection** — **DONE** on `perf/deep-walk-push`.
    Stat-cache rows (`FSTAT002`), the Darwin bulk getattrlist reader
    (`ATTR_CMN_CHGTIME`), hydrate/materialize stat checks, and `dirwalk.bin`
    v2 now include ctime. A same-size rewrite with a restored mtime is detected
    instead of hitting the cache; `dev` was intentionally left out (only
    cross-filesystem inode collisions, and st_dev can churn across remounts).
32. **Public furl.sh website docs audit** — **DONE** (2026-12-29, `furl-hub`
    PR #15; follow-up to #130): audited `furl-hub/web/internal/docs/docs.go`,
    `web/templates/home.html`, docs templates, and Hub CLI-copy templates
    against v0.7.0 behavior. Replaced the removed `furl merge --incoming` /
    post-merge `furl commit` quickstart flow with auto-commit merge +
    `--resolve`/`--abort`; added worktree branch `create`/`new`/`switch`/
    `drop`/`delete`, `--all-paths`, `clone --depth` / `fetch` history selectors,
    and packed-tag docs (`/docs/branches-and-history`); documented read-only
    BYOBS and zero-knowledge encrypted-repo behavior on Hub; fixed stale Hub
    UI CLI hints (`furl branch new exp-lr --here`, broken branch push hint,
    conflict-resolution guidance); refreshed hero/README perf claims from fresh
    measurements (warm 32k status 42ms, 99.78% dedup, 972 MiB/s slicing,
    2 GETs/1.2ms diff, 43ms sparse fork). Also moved the private GTM/Hub
    planning docs from `~/Documents` into the private `furl-hub` repo `docs/`.

---

## Historical deep dive: old `furl merge` behavior (fixed)

The problems below were present through v0.6.8 and are superseded by the
finalized model above.

### Old model

Furl merges snapshots, not working trees. `furl merge <ref>`:

1. Resolves `<ref>` to a snapshot; `ours` is the current `HEAD`.
2. Finds the lowest common ancestor snapshot (`base`).
3. Computes `base -> ours` and `base -> theirs` manifest diffs.
4. Classifies every path:
   - **incoming**: changed only on `theirs` (or changed identically on both).
   - **conflict**: changed differently on both sides since `base`.
   - **ours-only**: changed only on `ours` (reported as a count).
5. For each conflict (unless `--dry-run`), writes two clean copies under
   `.furl/merge/<sanitized-ref>/`:
   - `base/<path>` — base bytes
   - `theirs/<path>` — incoming bytes
   The working-tree copy (`ours`) is left untouched; **no conflict markers
   (`<<<<<<<`) are ever written**.
6. Optionally applies files:
   - no flags: report only in intent, but currently still writes conflict
     copies and **links the merge parent** (see problems below);
   - `--incoming`: copies all non-conflicting incoming files into the working
     tree (or records `PendingOverrides` for paths outside the sparse view);
   - `--all`: makes the working tree match `theirs` exactly within the view;
   - `paths...`: copies named files/globs from `theirs` and removes files that
     exist only in ours under those paths (and expands the view if needed).
7. Unless `--dry-run`, adds `{ref, snapshot=theirs}` to `checkout.json`'s
   `merging` links. The **next commit** attaches every linked snapshot as an
   additional parent and clears the links. `checkout.json` is persisted, so
   pending merge links survive commands/restarts until committed or cleared.

`commit` allows a no-change commit when `Merging` is non-empty, specifically so
a merge whose files match `ours` can still record the second parent.

### Concrete problems in the old model

Suppose `main` and `exp` diverged: both changed `shared.py`; `exp` added
`new.py`.

- **Report-only merge links too early**:
  `furl merge exp` writes conflict copies for `shared.py`, links `exp`, but
  applies no files. A later `furl commit "reconcile"` succeeds with no changes
  (because a merge link exists), records `exp` as a parent, and marks the whole
  branch merged — even though `new.py` was never applied and `shared.py` was
  never reconciled.
- **Resolved conflict not enforced**:
  `furl merge exp --incoming` copies `new.py`, leaves `main`'s `shared.py` in
  place, and links `exp`. `furl commit "merge"` records `exp` as a parent even
  though the conflict was never explicitly resolved; the commit tree silently
  contains `ours` for `shared.py`, so `exp`'s edit is treated as merged and
  disappears from future merges.
- **Selective merge links whole ref**:
  `furl merge exp src/a.py` copies one file and links all of `exp`, so every
  later merge treats the rest of `exp` as already incorporated.
- **Dirty tree overwritten**:
  `--incoming`, `--all`, and path merges write/delete files without checking
  whether the target paths have uncommitted local edits or untracked files.
- **Conflicts exit 0**:
  `furl merge --incoming` with conflicts prints them but returns success, so
  scripts cannot tell the merge is incomplete.
- **No persisted conflict state**:
  Conflicts are only printed and copied under `.furl/merge/`; `status` shows
  only `merging: exp`, and `commit` does not refuse unresolved conflicts.

### Finalized merge model (implemented)

Furl merge is a single atomic operation with one lightweight pending state used
**only** while conflicts remain unresolved. There is no staging area, no
conflict markers, no `--continue`, and no `--ours`/`--theirs` flags.

1. **`furl merge <ref> [-m msg] [--dry-run]`**
   - Requires a clean working tree and no pending merge in this checkout (or
     on the same branch in another checkout). `--dry-run` is read-only and may
     run on a dirty tree.
   - Resolves `<ref>` to a snapshot, finds the LCA (`base`), and classifies
     paths into incoming (theirs-only or identical-both), conflicts
     (both-sides-different including delete/modify, add/add, kind changes), and
     ours-only.
   - **Clean (no conflicts):** applies all incoming changes (or manifest-level
     `PendingOverrides` for paths outside the sparse view), then auto-commits a
     merge commit with parents `[HEAD, <ref snapshot>]` and message
     `Merge <ref>` (or `-m`). Empty-tree merges (both sides made identical
     changes) still record the merge parent. No pending state remains.
   - **Already incorporated** (`base == theirs`, e.g. `<ref>` is an ancestor of
     HEAD): reports nothing to do and does not commit.
   - **Conflicted:** applies non-conflicting incoming changes, leaves conflict
     paths at ours on disk (no markers), writes clean `base/` and `theirs/`
     copies under `.furl/merge/<ref>/`, persists `PendingMerge` in
     `checkout.json` (ref, snapshot, base, message, conflict paths/statuses,
     applied paths), prints conflicts, and exits nonzero while conflicts remain.

2. **Resolve conflicts**
   - Edit the file(s), or grab either side wholesale:
     - `furl cat <path> --from <ref> --out <path>` (atomic, preserves
       executable bit / symlink)
     - `furl restore <paths...> --from <ref>` (copies incoming entries)
   - Mark paths resolved by accepting whatever is currently on disk:
     - `furl merge --resolve <path|glob|dir...>` (`-r` short flag)
     - `furl merge --resolve .` accepts all remaining conflicts.
   - Matching is against unresolved conflict paths only. A path/glob matching
     nothing errors instead of being reinterpreted as a ref or cherry-pick.
   - Accepting the last unresolved conflict immediately auto-commits the merge
     with the stored/default message and clears merge state. Exit status is
     nonzero whenever conflicts remain (including a partial `--resolve`).
   - Leaving a conflict untouched and running `--resolve <path>` keeps ours;
     that is the explicit "accept ours" action.
   - Because furl has no staging area, the final auto-commit snapshots the
     whole working tree, so unrelated edits made while resolving are included
     just like `furl commit`.

3. **Abort**
   - `furl merge --abort` restores all merge-touched paths to pre-merge HEAD
     (removing incoming additions and clearing merge-added overrides), deletes
     `.furl/merge/`, clears pending state, and leaves unrelated edits alone.
     Because commits are blocked while a merge is pending, HEAD never moved and
     abort is always a clean rollback.

4. **Status**
   - `furl status` shows a merge section while pending:
     ```
     merging main (2 conflicts remaining)
       conflict  src/shared.py   edited (unresolved)
                 base:   .furl/merge/main/base/src/shared.py
                 theirs: .furl/merge/main/theirs/src/shared.py
       conflict  weights.bin     untouched (unresolved)
     ```
   - `status --json` includes a `merge` object with ref, snapshot, base,
     message, remaining/resolved counts, and per-conflict resolved/edited flags
     plus base/theirs file paths. Conflict state stores a regular-file stat
     stamp (mtime/ctime/size/inode/mode) so an untouched conflict file is
     reported edited=false without hashing; changed files fall back to hashing,
     and ctime catches same-size edits that restore mtime. It also retains a legacy-shaped
     `merging[]` entry for compatibility, but for a new pending merge that
     entry is informational only: `commit` stays blocked until `--resolve`
     finalizes or `--abort` discards it.

5. **Locking**
   - While a merge is pending, mutations in that checkout/branch are refused:
     `commit`, `push`, `pull`, `reset`, `branch switch/create/new/drop/delete/rm`,
     `fetch`, `evict`, `rm`, another `merge`, and tag create/rm.
   - Allowed: read commands (`status`, `diff`, `log`, `ls`, `tree`, `cat`,
     `check`), `restore` (working-tree resolution aid), `merge --resolve`, and
     `merge --abort`. Other branch checkouts remain usable (branch-scoped lock
     also refuses advancing a branch that is mid-merge in another checkout).
   - Legacy `checkout.json` `merging[]` links from older releases remain
     readable for `commit` compatibility and can be discarded by
     `furl merge --abort`.

6. **Removed operations**
   - `--incoming`, `--all`, `--clear`, `merge <ref> <paths...>` cherry-pick
     mode, and `--ours`/`--theirs` flags are removed. Selective file copying is
     `furl restore <paths...> --from <ref>` / `furl cat ... --out`; exact
     branch replacement is `furl reset <ref> -f` or `restore --from`.
   - The existing `furl merge --to <branch>` flag remains for running any of
     the merge/resolve/abort operations inside another branch checkout; with
     `--to`, `--resolve` paths resolve relative to that checkout root.
