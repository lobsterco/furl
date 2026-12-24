# 04 — Local Workspace, SQLite State, and Unified Branches (`internal/workspace`)

`internal/workspace` manages the on-disk `.furl/` layout, the strictly local SQLite cache (`state.db`), bounded chunk caching, and unified branches/parallel workspaces using OS copy-on-write reflinks.

---

## 1. Local On-Disk Layout

A `furl` repository has **one primary root** holding the shared cache and local store, plus **zero or more worktree checkout directories** pointing back to that primary root.

### Primary Checkout (`.furl/`)

```text
<primary-repo>/
├── .furl/
│   ├── repo.json          # repo identity, remote URI, default concurrency, cache budget
│   ├── checkout.json      # this directory's checkout_id, branch, head snapshot, materialized view
│   ├── state.db           # local SQLite cache (WAL mode) — NEVER uploaded to S3
│   ├── cache/             # bounded LRU cache of uncompressed chunks (by <hash[:2]>/<hash>)
│   ├── local-store/       # localfs Store for unpushed objects (and full store when no remote)
│   ├── locks/             # per-branch advisory lock files (runtime only)
│   └── work/              # immutable branch worktrees (`furl branch new <name>`)
└── <working files...>
```

### Worktree Checkout (`.furl/checkout.json` only)

When a user runs `furl branch new exp-2` (creating `<primary-repo>/.furl/work/exp-2`), the worktree contains **only** a tiny `.furl/checkout.json` linking back to the primary repo root:

```json
{
  "version": 1,
  "checkout_id": "chk_01J...",
  "repo_root": "/abs/path/to/primary-repo",
  "branch": "exp-2",
  "head": "<snapshot_hash>",
  "view": {
    "views": ["dev"],
    "include": [],
    "exclude": []
  }
}
```

### Discovering the Repo (`FindCheckout`)

Starting from `cwd`, walk upward looking for `.furl/checkout.json`:
1. Parse `checkout.json`.
2. Resolve `repo_root` (if empty, `repo_root` is the directory containing `.furl/`).
3. Open `<repo_root>/.furl/repo.json` and `<repo_root>/.furl/state.db`.

Every checkout—primary or worktree—shares the exact same `state.db`, `cache/`, `local-store/`, and remote config.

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
  "concurrency": 16
}
```

---

## 2. Local SQLite Schema (`state.db`)

Use pure-Go `modernc.org/sqlite`. On **every** connection open, run:

```sql
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA busy_timeout = 5000;
PRAGMA foreign_keys = ON;
```

`WAL` + `busy_timeout = 5000` is mandatory so parallel agent checkouts calling `furl status` / `furl commit` concurrently never fail with `SQLITE_BUSY`.

### Exact DDL

```sql
CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- Tracks all active local checkouts (primary + worktrees) for unified `furl branch`.
CREATE TABLE IF NOT EXISTS checkouts (
    checkout_id TEXT PRIMARY KEY,
    dir_path    TEXT NOT NULL UNIQUE,
    branch      TEXT NOT NULL,
    head_snap   TEXT NOT NULL,
    view_json   TEXT NOT NULL,
    updated_at  INTEGER NOT NULL
);

-- Working-tree stat cache per checkout to avoid re-hashing unchanged large files.
CREATE TABLE IF NOT EXISTS stat_cache (
    checkout_id TEXT NOT NULL,
    path        TEXT NOT NULL,
    mtime_ns    INTEGER NOT NULL,
    size        INTEGER NOT NULL,
    inode       INTEGER NOT NULL,
    mode        INTEGER NOT NULL,
    file_hash   TEXT NOT NULL,
    chunks_json TEXT NOT NULL, -- JSON array of chunk hashes
    PRIMARY KEY (checkout_id, path),
    FOREIGN KEY (checkout_id) REFERENCES checkouts(checkout_id) ON DELETE CASCADE
);

-- Merged remote + local pack index for O(1) chunk lookup.
CREATE TABLE IF NOT EXISTS pack_index (
    chunk_hash  TEXT PRIMARY KEY,
    pack_hash   TEXT NOT NULL,
    offset      INTEGER NOT NULL,
    stored_len  INTEGER NOT NULL,
    raw_len     INTEGER NOT NULL,
    compression INTEGER NOT NULL,
    source      TEXT NOT NULL -- 'local' or 'remote'
);

-- Tracks which remote indexes/<hash>.idx files have already been ingested.
CREATE TABLE IF NOT EXISTS ingested_indexes (
    idx_key     TEXT PRIMARY KEY,
    ingested_at INTEGER NOT NULL
);

-- Bounded LRU cache for uncompressed chunks on local disk.
CREATE TABLE IF NOT EXISTS chunk_cache (
    chunk_hash  TEXT PRIMARY KEY,
    size        INTEGER NOT NULL,
    last_used   INTEGER NOT NULL
);
```

### Rebuild Guarantee

`state.db` is strictly a cache. If deleted or corrupt, `RebuildState(ctx)` recreates all tables, re-registers known checkouts from `.furl/checkout.json`, and re-ingests `indexes/` from local and remote stores on demand.

---

## 3. Stat Cache Validation Rule

When scanning a file in checkout `C` at relative path `P`:
1. `lstat` the path to obtain `(mtime_ns, size, inode, mode)`.
2. Look up `(C, P)` in `stat_cache`.
3. **Cache hit** if and only if `mtime_ns`, `size`, `inode`, and normalized `mode` all match. Reuse cached `(file_hash, chunks)` with zero file reads.
4. **Cache miss:** stream file through FastCDC + BLAKE3, update `stat_cache`, and return fresh `(file_hash, chunks)`.

---

## 4. Local Chunk Cache & Eviction

- Chunks are stored uncompressed at `<repo_root>/.furl/cache/<hash[:2]>/<hash>`.
- Writes are atomic (write temp file → rename).
- On cache hit: update `chunk_cache.last_used = now`.
- After writes: if `SUM(size) > max_cache_bytes`, evict oldest `last_used` entries until total ≤ 85% of `max_cache_bytes`.
- **Important:** Unpushed chunks live in `<repo_root>/.furl/local-store/` (never evicted by LRU until pushed). Only the read-through `cache/` is evicted by LRU.
- `furl fetch` history mode copies selected snapshots/manifests/sidecars and content packs/indexes into `local-store/` so they remain available offline after cache eviction. Remote-only branch pointers fetched as history context are cached locally under `refs/remotes/<remote>/<branch>` (not as local branches/worktrees); local `clean` preserves objects reachable from them, while `check`/`backfill` treat them as a read-only cache rather than local branch/tag refs.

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
| `furl branch [--json] [--no-dirty]` | Lists all local + known remote branches alongside head snapshot, dirty flag (if checked out), and active checkout directory path. Dirty checks for checked-out worktrees run in bounded parallel; `--no-dirty` skips them for fast listing. |
| `furl branch create <name> [--from <ref>]` | Creates local branch `<name>` pointing to `<ref>` (default current HEAD) without creating a worktree. Refuses names that exist locally, on the default remote, or in a live checkout. |
| `furl branch new <name> [--from <ref>] [--view <name>] [--only <glob,...>]` | Creates branch `<name>` and an immutable worktree at `<repo_root>/.furl/work/<name>`, registers it in `checkouts`, materializes files matching the view (CoW reflinks where `file_hash` matches), and prints the directory path. Refuses existing local/remote names, live checkouts, and non-empty target directories. |
| `furl branch switch <branch\|snap> [--drop [--force]] [-y] [--view <name>]` | Primary checkout only. Refuses dirty trees; updates files in-place (only paths whose `file_hash` changed within view scope). Refuses a branch open in a worktree unless `--drop` removes that clean worktree (keeping the ref); `--force` requires `--drop`, discards only that target worktree’s changes, and prompts unless `-y/--yes` is passed. |
| `furl branch drop <name> [--force]` | Removes a non-current worktree directory and its `checkouts` row, keeping the local branch ref. Refuses the current checkout and the primary checkout; `--force` discards uncommitted worktree changes. |
| `furl branch delete <name> [--force]` | Deletes the local branch ref and removes its non-current worktree if present. Refuses if the branch is the current checkout or open in the primary/another worktree; `--force` only discards changes in the removed worktree. Legacy `branch rm`/`-D` aliases these two operations. |

---

## 7. Platform Caveats

- **Self-update:** `furl update` and release assets support `darwin` and `linux` (`amd64`/`arm64`) only; other OS/arch combinations are rejected.
- **Copy-on-write reflinks:** macOS uses `clonefile` (APFS) and Linux uses `FICLONE` (Btrfs/XFS); unsupported platforms/filesystems fall back to buffered copy.
- **Stat cache:** inode validation is implemented on macOS/Linux; other platforms report inode `0` (`stat_other.go`), so a rewrite with unchanged size/mtime is less distinguishable on cache hits.
- **`furl watch --exec`:** hooks execute through `sh -c` (PATH-resolved shell) on Unix-like systems; they inherit environment variables but not interactive shell state.
- **Shell integration:** `furl shell-init` supports `zsh`, `bash`, and `fish` only. Other shells can still run `furl cd` and change to its printed path manually.

---

## 8. Acceptance Tests

1. **Concurrent SQLite access:** Spawn 8 goroutines simultaneously updating `stat_cache` and `chunk_cache` in the same `state.db` under `-race`; assert zero `SQLITE_BUSY` errors.
2. **Stat cache fast path:** Snapshot a 10 MiB file, run `status` again, verify the file is not re-read (can assert via cached entry match or file read counter).
3. **Reflink mutation isolation:** `furl branch new exp-2` from a checkout containing a 5 MiB file; modify the file in `exp-2`; assert the original checkout's file bytes and BLAKE3 hash are completely unchanged.
4. **Worktree discovery from nested dir:** Run `furl status` from `<worktree-dir>/sub/dir`; assert it resolves `checkout.json` → `repo_root` → shared `state.db` cleanly.
5. **LRU eviction:** Set `max_cache_bytes = 1 MiB`, insert 2 MiB of chunks, assert cache shrinks below 1 MiB while preserving most-recently-used entries.
