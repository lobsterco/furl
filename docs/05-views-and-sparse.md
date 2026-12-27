# 05 — Named Sparse Views & Progressive Hydration (`pkg/view`)

`pkg/view` parses versioned `.view` include files, evaluates whether a repo path belongs to a checkout's materialized scope, and enforces the sparse-snapshot invariant so unmaterialized remote files are never accidentally deleted.

---

## 1. View Files (`.furl/views/<name>.view`)

View files live inside the repository at `.furl/views/<name>.view` so they are versioned alongside code and data. (Exception to the `.furl/` ignore rule: **`.furl/views/**` and `.furl/diff.toml` ARE tracked in manifests**, while `.furl/state/`, `.furl/cache/`, `.furl/local-store/`, `.furl/work/`, `.furl/repo.json`, and `.furl/checkout.json` are NEVER tracked.)

> **Snapshot-tracked metadata:** view files are part of the snapshot manifest and are always synced into each checkout's own `.furl/views/` directory when cloning, creating worktrees, switching, pulling, or merging. Historical snapshots therefore evaluate the view definitions that existed at that commit, even when the active view does not explicitly include `.furl/views/**`. Legacy worktrees that predate per-checkout view hydration fall back to the shared repo root until their next checkout operation refreshes them.

### Grammar

Line-based UTF-8 text:
- Blank lines and lines starting with `#` (after trimming leading spaces) are ignored.
- `@include <other-name>` expands `.furl/views/<other-name>.view` inline at that position.
  - Detect and reject include cycles (`ErrViewCycle`) and missing views (`ErrViewNotFound`).
- `!<pattern>` excludes matching paths.
- `<pattern>` includes matching paths.
- **Last matching rule wins** (same precedence mental model as `.gitignore`).
- A path matches the view iff the last matching rule is an **include** rule.
- **View definitions are always materialized:** `.furl/views/**` files themselves are always in scope regardless of rules (and rules matching `.furl/views/**` are effectively ignored), so views never need to self-reference `.furl/views/**`.

### Glob Semantics

Supported pattern syntax (matched against normalized POSIX paths, e.g. `data/train/shard-01.parquet`):
- `*` matches any sequence of characters except `/`.
- `?` matches any single character except `/`.
- `**` matches zero or more path segments (`src/**` matches `src/a.go` and `src/x/y/z.go`; `**/*.parquet` matches `a.parquet` and `a/b/c.parquet`).
- A trailing `/` (e.g. `data/sample/`) is shorthand for `data/sample/**`.

### Example

```text
# .furl/views/dev.view
src/**
notebooks/**
configs/**
data/sample/**
!notebooks/**/.ipynb_checkpoints/**
```

```text
# .furl/views/train.view
@include dev
data/train/**
```

---

## 2. Checkout View Spec (`ViewSpec`)

Each checkout persists its active materialized scope in `checkout.json` (and `checkouts.view_json`):

```go
type ViewSpec struct {
    Full    bool     `json:"full"`              // true = entire repo materialized (default when no --view/--only)
    Views   []string `json:"views,omitempty"`   // named views from .furl/views/<name>.view
    Include []string `json:"include,omitempty"` // extra ad-hoc globs/paths (from --only or `furl fetch`)
    Exclude []string `json:"exclude,omitempty"` // paths explicitly evicted via `furl evict`
}
```

### Precedence When Evaluating `Match(path)`

1. If the path is `.furl/views` or under `.furl/views/`, return `true` (view definitions are always materialized; rules targeting them are ignored).
2. If `Full == true` and `len(Exclude) == 0`, return `true`.
3. Start with `included = Full`.
4. Evaluate all rules from `Views` (in order, expanding `@include`).
5. Evaluate all `Include` patterns (each sets `included = true`).
6. Evaluate all `Exclude` patterns (each sets `included = false`).
7. Special rule: `furl fetch <path>` removes any exact matching entry from `Exclude` and appends `<path>` to `Include`; `furl evict <path>` removes exact entries from `Include` and appends a chronological `!<path>` rule so later `fetch`/`evict` calls obey last-action-wins.

---

## 3. Progressive Hydration (`fetch`) & Eviction (`evict`)

### `furl fetch <path|glob|--view <name>>`

1. Resolve target paths against the checkout's current HEAD manifest (using Prolly `WalkPrefix` when possible so unchanged/unrelated leaves are skipped).
2. Update checkout `ViewSpec` (add `--view` to `Views`, or add `<path|glob>` to `Include` and prune conflicting `Exclude` entries).
3. Download missing chunks for newly included files concurrently (using local cache first, then remote pack range reads).
4. Materialize files onto disk (refuse to overwrite an existing untracked local file with different content unless `--force`).
5. Update the stat cache and persist updated `checkout.json` + `checkouts` row.

### `furl evict <path|glob> [--force]`

1. Match currently materialized files against `<path|glob>`.
2. **Safety check:** For every matched file, verify it matches HEAD (unmodified) using the stat cache / hash check. If any matched file has uncommitted local modifications and `--force` is not set, abort cleanly listing the dirty paths.
3. Delete the local files from the working directory (and prune empty parent directories if desired).
4. Update `ViewSpec` (remove exact duplicates from `Include`, append a chronological `!<path|glob>` rule so the eviction survives future fetches, and remove dropped entries from the stat cache).
5. **History untouched:** Evicted files remain in the HEAD snapshot and will be carried forward untouched by future `furl commit` calls.

---

## 4. The Sparse-Snapshot Invariant (Critical)

When running `furl status` or `furl commit` inside a checkout with parent manifest `M_parent` and materialized scope `V`:

1. **Walk disk** (respecting `.furlignore` and internal `.furl/` ignore rules) to collect present local files `Disk`.
2. **Compare against `M_parent`:**
   - For every entry `E` in `M_parent`:
     - If `V.Match(E.Path)` is **true** (materialized):
       - If `E.Path` is missing from `Disk` → **Deleted**.
       - If `E.Path` is in `Disk` with different `(Kind, Mode, FileHash, LinkTarget)` → **Modified**.
       - Otherwise → **Unchanged**.
     - If `V.Match(E.Path)` is **false** (unmaterialized):
       - If `E.Path` is missing from `Disk` → **Carry forward untouched from `M_parent`**. (NOT deleted!)
       - If `E.Path` IS present in `Disk` → **Collision (`UnmaterializedCollision`)**.
         - `furl status` reports it clearly under a `COLLISION (exists remotely outside active view)` section.
         - `furl commit` refuses with non-zero exit code unless `--overwrite-unmaterialized` is explicitly passed (or the user runs `furl fetch` first).
   - For every path `P` in `Disk` not in `M_parent`:
     - **Added**. On `furl commit`, record `P` in the new manifest AND ensure `V` covers `P` (if `!V.Match(P)`, append `P` to `V.Include`) so future edits/deletions to `P` are tracked normally.
3. **Prolly leaf reuse:** When building the new manifest in a sparse checkout, untouched leaves wholly outside `V` are carried forward by hash without fetching their chunks.

---

## 5. Acceptance Tests

1. **View composition & cycle detection:** `@include dev` inherits rules cleanly; `!` exclusion overrides an earlier include; cyclic `@include` returns `ErrViewCycle`.
2. **Sparse snapshot carry-forward:** Create repo with `src/a.py` + `data/big.bin` (2 MiB). Create a worktree with `--only "src/**"`. Verify `data/big.bin` is absent on disk. Edit `src/a.py`, commit. Switch a full checkout to the new snapshot and assert **both** the edited `src/a.py` AND the original `data/big.bin` are intact.
3. **Deleted materialized file IS deleted:** In the same sparse checkout, delete `src/a.py`, run `furl commit`; assert `src/a.py` is removed from the new manifest while `data/big.bin` remains intact.
4. **Collision guard:** In the same sparse checkout, create a local file at `data/big.bin` with different content. Assert `furl commit` fails with a collision error; assert `furl commit --overwrite-unmaterialized` succeeds and updates `data/big.bin`.
5. **Fetch + evict round-trip:** `furl fetch data/big.bin` materializes exact bytes; modifying `data/big.bin` causes `furl evict data/big.bin` to refuse; reverting/committing allows `furl evict data/big.bin` to remove the local file while preserving it in the next snapshot.
