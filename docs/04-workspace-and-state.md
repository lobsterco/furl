# 04 — Local Workspace, Local State Caches, and Unified Branches (`internal/workspace`)

`internal/workspace` manages the on-disk `.furl/` layout, the strictly local file-backed state caches (`.furl/state/`), bounded chunk caching, and unified branches/parallel workspaces using OS copy-on-write reflinks.

---

## 1. Local On-Disk Layout

A `furl` repository has **one primary root** holding the shared cache and local store, plus **zero or more worktree checkout directories** pointing back to that primary root.

### Primary Checkout (`.furl/`)

```text
<primary-repo>/
├── .furl/
│   ├── repo.json          # repo identity, remote URI, default concurrency, cache budget
│   ├── checkout.json      # this directory's checkout_id, branch, head commit, materialized view
│   ├── state/             # local state caches (never uploaded to S3)
│   │   ├── checkouts.json # tiny checkout registry document
│   │   ├── meta.json      # tiny key/value document (push cursors, watch cursors, …)
│   │   ├── ingested.json  # ingested remote index keys
│   │   ├── dirwalk.bin    # advisory cache of fileless directory listings
│   │   ├── stat/          # per-checkout binary stat snapshot + append log
│   │   └── pack/          # binary pack index snapshot + append log
│   ├── cache/             # bounded LRU cache of uncompressed chunks (by <hash[:2]>/<hash>)
│   ├── local-store/       # localfs Store for unpushed objects (and full store when no remote)
│   ├── locks/             # per-branch locks and state.lock (runtime only)
│   └── work/              # immutable branch worktrees (`furl branch new <name>`)
└── <working files...>
```

### Worktree Checkout (`.furl/checkout.json` only)

When a user runs `furl branch new exp-2` (creating `<primary-repo>/.furl/work/exp-2`), the worktree contains **only** a tiny `.furl/checkout.json` linking back to the primary repo root:

```json
{
  "version": 2,
  "checkout_id": "chk_01J...",
  "repo_root": "/abs/path/to/primary-repo",
  "branch": "exp-2",
  "head": "<commit_hash>",
  "view": {
    "views": ["dev"],
    "include": [],
    "exclude": []
  }
}
```

`checkout.json` is versioned (`workspace.CheckoutVersion = 2`): merge state
(`merging[]`, `merge`) uses the `"commit"` field, and version 1 files (which
carried `"snapshot"`) are rejected loudly by `LoadCheckoutFile` rather than
decoding an empty hash.

### Discovering the Repo (`FindCheckout`)

Starting from `cwd`, walk upward looking for `.furl/checkout.json`:
1. Parse `checkout.json`.
2. Resolve `repo_root` (if empty, `repo_root` is the directory containing `.furl/`).
3. Open `<repo_root>/.furl/repo.json` and the shared state cache directory `<repo_root>/.furl/state/`.

Every checkout—primary or worktree—shares the exact same `state/` caches, `cache/`, `local-store/`, and remote config.

### `repo.json` Schema

```json
{
  "version": 1,
  "repo_id": "rep_01J...",
  "remote": {
    "uri": "s3://my-bucket/ml-proj",
    "endpoint": "",
    "path_style": false
  },
  "max_cache_bytes": 21474836480,
  "concurrency": 16,
  "perf": {
    "pack_target_bytes": 8388608,
    "coalesce_gap_bytes": 65536,
    "coalesce_max_range_bytes": 4194304,
    "materialize_coalesce_gap_bytes": 16384,
    "materialize_batch_bytes": 67108864,
    "max_prefetch_bytes": 134217728,
    "scan_read_workers": 4,
    "materialize_write_workers": 4
  }
}
```

`perf` is strictly local machine/network tuning and is never uploaded. It
does not change repository format, hashes, or dedup — those live in the
immutable remote `config.json` (`chunker`, `hash`, `compression`, `encryption`).
`RepoConfig.Normalize()` fills defaults and clamps values into safe bounds:
`pack_target_bytes` [256 KiB, 16 MiB], coalescing gaps [1 KiB, 64 MiB],
`coalesce_max_range_bytes` [256 KiB, 64 MiB], `materialize_batch_bytes`
[1 MiB, 1 GiB], `max_prefetch_bytes` [1 MiB, 2 GiB], and worker counts
[1, 64]. Effective `scan_read_workers` is also bounded by `GOMAXPROCS`, and
`materialize_write_workers` by the checkout's network `concurrency` cap (≤16).
Missing legacy `perf` blocks receive these defaults on load; deleting or
replacing the block is always safe.

---

## 2. Local State Cache Files (`.furl/state/`)

The local state cache is file-backed (no database engine): tiny metadata lives
in JSON documents, and the hot read paths use hand-rolled sorted binary
snapshots with framed append logs. Everything under `.furl/state/` is strictly
advisory and rebuildable; deleting it is always safe and expected to recover.

### JSON metadata documents

- `checkouts.json` — `{"version":1,"checkouts":{"<checkout_id>":{"dir_path","branch","head","view_json","updated_at"}}}`.
  `dir_path` is unique across rows (duplicates are rejected).
- `meta.json` — `{"version":1,"values":{"<key>":"<value>"}}` (push/watch cursors, remote bookkeeping).
- `ingested.json` — `{"version":1,"indexes":{"<idx_key>":<ingested_at_ns>}}`.

Each document is rewritten atomically (`temp` in the same directory →
`rename`) while holding the exclusive state lock below. Empty/missing documents
read as empty maps; malformed JSON is treated as empty so the next write heals
it. `DeletePackSource` also clears `ingested.json` so surviving remotes
re-ingest shared index objects.

### Binary stat cache (`stat/<checkout_id>.snap` + `.log`)

One cache per checkout, ordered by repository-relative path.

Snapshot header (32 bytes): magic `FSTAT002` (8), `recordCount` u64,
`indexOffset` u64, reserved u64. Records follow immediately and are sorted by
path; the record offset table (`recordCount` × u64 absolute offsets) lives at
`indexOffset` so point lookups can binary-search and streaming reads can skip
directly to record `i`.

Record layout (all integers little-endian):

```text
u32 pathLen | u32 mode | i64 mtimeNS | i64 ctimeNS | i64 size | i64 inode |
u32 chunkCount | u32 fileHashLen | fileHash bytes |
chunkCount * (u32 len | chunkHash bytes) | path bytes
```

Hashes are stored as their 64-byte ASCII hex form so streams can hand out
zero-copy `unsafe.String` views into the snapshot buffer (the Go heap buffer is
kept alive by the returned strings, so rows and manifest entries remain valid
after the stream closes). The slim stream used by status/diff skips parsing the
chunk list entirely; full streams expose `Chunks []string` without JSON decode.

Writes:

- Small updates (`PutStat`, `DeleteStat(s)`, small `FlushStats`) append frames
  to `<checkout>.log`: `u32 payloadLen | u32 crc32(IEEE) | payload`, where the
  payload is `op u8` (`1=put`, `2=delete`) followed by a record or
  `u32 pathLen | path`.
- A large `FlushStats` (estimated appended bytes above the compaction
  threshold), or an empty cache, rewrites the sorted snapshot directly.
- Compaction merges the snapshot and log (later entries win, tombstones
  suppress snapshot rows) into a new temp snapshot, renames it into place, and
  removes the log. The threshold is `clamp(snapshotSize/8, 256 KiB, 32 MiB)`.
- Readers merge snapshot + log on the fly; each log is parsed once per
  open/load into a sorted, deduplicated op list. Incomplete or CRC-mismatched
  log tails are ignored; a malformed/missing snapshot reads as empty. Because
  log records carry no version header, a snapshot whose magic does not match
  (including a previous-format cache) invalidates its adjacent log too, and
  the next write rebuilds a clean snapshot.

### Advisory directory-walk cache (`dirwalk.bin`)

A compact binary snapshot (`magic FURLDW01`, version 2) of directories that
contain only subdirectories (no files/symlinks), keyed by absolute directory
path. Each entry records the directory's `mtimeNS`, `size`, `inode`,
`ctimeNS`, and sorted child directory names. The scanner `lstat`s a directory
and reuses the cached child names without opening/reading the directory when
those four fields still match; leaf directories containing files are never
cached and are always read with bulk metadata so file changes are observed.
Adding/removing/renaming a directory entry changes the parent directory
mtime/ctime and invalidates the entry; ctime also catches a restored mtime.
Missing/corrupt/old-version files read as empty; entries for directories that
no longer exist are pruned after a complete unfiltered walk (filtered scans
leave unrelated entries alone); writes use the same atomic temp+rename under
the state lock with no fsync.

### Binary pack index (`pack/index.snap` + `.log`)

Global sorted snapshot keyed by chunk hash bytes (ASCII hex), with the same
header/offset-table framing (`FPACK001`). Record layout:

```text
u32 keyLen | i64 offset | i64 storedLen | i64 rawLen | u32 compression |
u32 packHashLen | u32 sourceLen | key bytes | packHash bytes | source bytes
```

Log frames use `op u8` (`1=put record`, `2=delete key`). `PutChunkLocations`
keeps the first row per hash and ignores keys already present (`INSERT OR
IGNORE` semantics); `UpsertChunkLocation` appends a replacement; deletes append
tombstones. Bulk inserts above the threshold write a merged snapshot directly.
`DeletePackIndex`, `DeletePackSource`, and `RenamePackSource` rewrite the
snapshot in a streaming merge over snapshot + log (updating or dropping records
as needed). Point/batch lookups binary-search the snapshot with an in-memory
overlay for log ops; `KnownChunks` merges snapshot keys with the overlay.
`internal/workspace.DB` caches one immutable mapped view of snapshot+log per
process, keyed by file stamps (`size`, `mtime`, `inode`), so point lookups do
not re-read the file; writes invalidate the cache.

### Locking, atomicity, and rebuild guarantee

- Every `DB` method takes an in-process `RWMutex` plus an advisory `flock` on
  `.furl/locks/state.lock`: `LOCK_SH` for readers, `LOCK_EX` for writers, with
  a 5-second busy timeout and 1ms→10ms polling (mirrors the old
  `busy_timeout=5000`). Multiple agent processes can scan/commit concurrently
  without `SQLITE_BUSY`-style failures.
- State-cache writes intentionally skip `fsync` (they are advisory and
  rebuildable); canonical pack/index/manifest/snapshot/ref/checkout writes keep
  full fsync.
- If `.furl/state/` is deleted or corrupted: stat caches rebuild by scanning
  and hashing the working tree; pack indexes rebuild from local store/index sync
  and remote `chunks/indexes/` (and history index files) on demand; checkouts re-register from `checkout.json`
  files under `.furl/work/`; chunk cache is just `.furl/cache/`.

---

## 3. Stat Cache Validation Rule

When scanning a file in checkout `C` at relative path `P`:
1. `lstat` the path to obtain `(mtime_ns, ctime_ns, size, inode, mode)`.
2. Look up `(C, P)` in the checkout's stat snapshot + log.
3. **Cache hit** if and only if `mtime_ns`, `ctime_ns`, `size`, `inode`, and normalized `mode` all match. Reuse cached `(file_hash, chunks)` with zero file reads.
4. **Cache miss:** stream file through FastCDC + BLAKE3, append the new record, and return fresh `(file_hash, chunks)`.

`ctime_ns` is kernel-maintained and advances on content writes and metadata
changes (including `utimensat`), so restoring an old `mtime` after modifying a
file still forces a cache miss. A `chmod`/xattr-only change causes a harmless
one-time rehash.

---

## 4. Local Chunk Cache & Eviction

- Chunks are stored uncompressed at `<repo_root>/.furl/cache/<hash[:2]>/<hash>`.
- There is no chunk index table: membership/size/LRU order are derived from the
  shard directories themselves.
- Writes are atomic (write temp file → rename).
- On cache hit: refresh the chunk file's mtime (`os.Chtimes`) as its last-used time.
- After writes: scan shard directory metadata for total size; if it exceeds
  `max_cache_bytes`, evict oldest-mtime files until total ≤ 85% of the budget.
- **Important:** Unpushed chunks live in `<repo_root>/.furl/local-store/` (never evicted by LRU until pushed). Only the read-through `cache/` is evicted by LRU.
- `furl fetch` history mode copies selected commits/manifests/sidecars and content packs/indexes into `local-store/` so they remain available offline after cache eviction. Remote-only branch pointers fetched as history context are cached locally under `refs/remotes/<remote>/<branch>` (not as local branches/worktrees); local `clean` preserves objects reachable from them, while `check`/`backfill` treat them as a read-only cache rather than local branch/tag refs.

---

## 5. Copy-on-Write Reflink Checkout (`internal/workspace/reflink_*.go`)

When `furl branch new <name>` materializes files that already exist with identical `file_hash` in the source checkout (or when switching branches):

- **macOS (`reflink_darwin.go`):** Call `unix.Clonefile(src, dst, 0)` (APFS copy-on-write).
- **Linux (`reflink_linux.go`):** Open `src` (RD) and `dst` (WR|CREATE|TRUNC), call `unix.IoctlFileClone(int(dst.Fd()), int(src.Fd()))` (`FICLONE`, supported on Btrfs and XFS).
- **Fallback (`reflink_other.go` or `ENOTSUP`/`EXDEV`/`EOPNOTSUPP`):** Fall back cleanly to regular buffered `io.Copy`.
- **Safety invariant:** **NEVER use hardlinks (`os.Link`) for writable workspace files.** Hardlinks share an inode, so mutating a file in one branch would silently corrupt the sibling branch. Reflinks are kernel copy-on-write and completely isolated on write.

---

## 6. Unified Branch & Worktree Semantics

| Command | Behavior |
|---|---|
| `furl branch [--json] [--no-dirty]` | Lists all local + known remote branches alongside head commit, dirty flag (if checked out), and active checkout directory path. Dirty checks for checked-out worktrees run in bounded parallel; `--no-dirty` skips them for fast listing. |
| `furl branch create <name> [--from <ref>]` | Creates local branch `<name>` pointing to `<ref>` (default current HEAD) without creating a worktree. Refuses names that exist locally, on the default remote, or in a live checkout. |
| `furl branch new <name> [--from <ref>] [--view <name>] [--only <glob,...>]` | Creates branch `<name>` and an immutable worktree at `<repo_root>/.furl/work/<name>`, registers it in `checkouts`, materializes files matching the view (CoW reflinks where `file_hash` matches), and prints the directory path. Refuses existing local/remote names, live checkouts, and non-empty target directories. |
| `furl branch switch <branch\|snap> [--drop [--force]] [-y] [--view <name>]` | Primary checkout only. Refuses dirty trees; updates files in-place (only paths whose `file_hash` changed within view scope). Refuses a branch open in a worktree unless `--drop` removes that clean worktree (keeping the ref); `--force` requires `--drop`, discards only that target worktree’s changes, and prompts unless `-y/--yes` is passed. |
| `furl branch drop <name> [--force]` | Removes a non-current worktree directory and its `checkouts` row, keeping the local branch ref. Refuses the current checkout and the primary checkout; `--force` discards uncommitted worktree changes. |
| `furl branch delete <name> [--force]` | Deletes the local branch ref and removes its non-current worktree if present. Refuses if the branch is the current checkout or open in the primary/another worktree; `--force` only discards changes in the removed worktree. Legacy `branch rm`/`-D` aliases these two operations. |

---

## 7. Platform Caveats

- **Self-update:** `furl update` and release assets support `darwin` and `linux` (`amd64`/`arm64`) only; other OS/arch combinations are rejected.
- **Copy-on-write reflinks:** macOS uses `clonefile` (APFS) and Linux uses `FICLONE` (Btrfs/XFS); unsupported platforms/filesystems fall back to buffered copy.
- **Stat cache:** inode and ctime validation are implemented on macOS/Linux; other platforms report `0` (`stat_other.go`), so a rewrite with unchanged size/mtime is less distinguishable on cache hits.
- **`furl watch --exec`:** hooks execute through `sh -c` (PATH-resolved shell) on Unix-like systems; they inherit environment variables but not interactive shell state.
- **Shell integration:** `furl shell-init` supports `zsh`, `bash`, and `fish` only. Other shells can still run `furl cd` and change to its printed path manually.

---

## 8. Acceptance Tests

1. **Concurrent state access:** Spawn 8 goroutines (and two independent `DB` handles, and 6 real `furl` processes in the black-box test) updating stat/pack caches under `-race`; assert zero errors/timeouts and no lost updates.
2. **Stat cache fast path:** Snapshot a 10 MiB file, run `status` again, verify the file is not re-read (can assert via cached entry match or file read counter).
3. **Reflink mutation isolation:** `furl branch new exp-2` from a checkout containing a 5 MiB file; modify the file in `exp-2`; assert the original checkout's file bytes and BLAKE3 hash are completely unchanged.
4. **Worktree discovery from nested dir:** Run `furl status` from `<worktree-dir>/sub/dir`; assert it resolves `checkout.json` → `repo_root` → shared `.furl/state/` cleanly.
5. **LRU eviction:** Set `max_cache_bytes = 1 MiB`, insert 2 MiB of chunks, assert cache shrinks below 1 MiB while preserving most-recently-used entries.
6. **Append-log merge + compaction:** Overwrite/delete/re-add paths through the stat log, compact, and assert snapshot order, tombstones, chunk lists, and self-healing from a corrupt snapshot/truncated log tail.
