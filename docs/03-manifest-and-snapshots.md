# 03 — Manifests, Snapshots, Refs, and Ignore Rules (`pkg/manifest`)

`pkg/manifest` defines the immutable snapshot graph and the 2-level content-defined Prolly tree manifest.

---

## 1. Canonical Encoding

Bytes on the wire are **canonical little-endian binary** for the large/hot
content-addressed objects and **UTF-8 JSON** for small signed/metadata objects.
Exact byte layouts live in `pkg/manifest/codec.go` (the authoritative reference)
and are summarized here.

All logical metadata keys below live as members of immutable `history/packs/`
objects (resolved through `history/indexes/`, see
[`docs/10-blob-layout-v2.md`](10-blob-layout-v2.md)); the key names describe
the logical objects, not loose remote objects.

- **Manifests** (`manifests/<hash>.zst`): Binary manifest v1 (`magic "FURLMFMT"`,
  u32 version = 1, kind byte, fixed header counts, then sorted `PageRef` records
  and `Entry` records; strings are u32 length-prefixed UTF-8, hashes stay ASCII
  hex for zero-copy views). Compressed with zstd. The manifest hash is
  **BLAKE3-256 of the uncompressed canonical binary bytes**.
  - `Entry` record: path, mode, size, kind, link_target, file_hash, and
    `chunk_count` chunk hashes (see `codec.go` for field order/offsets).
  - `PageRef` record: first_path, last_path, hash, file_count, total_bytes.
  - Decoding validates magic/version/reserved bytes, every length against the
    remaining buffer, UTF-8, trailing bytes, and `ValidateEntryPath` on all
    paths. Decoded strings/chunk slices are zero-copy views into the caller's
    buffer (the public `Decode` clones its input; `LoadSealed` decodes its
    freshly decompressed buffer).
- **Directory sidecars** (`dirs/<manifestHash>.zst`): Binary dir index v2
  (`magic "FURLDIRM"`, version 2) with totals, view paths, optional readme
  entry, and sorted directory/child records. v2 drops redundant child `path`
  strings (reconstructed from parent dir + name), encodes child kind as a byte
  enum, and varint-encodes child counts/size/files. Same validation/zero-copy
  rules.
- **Leaf accelerators** (`locs/<leafHash>.zst`): Binary leaf accelerator v2
  (`magic "FURLLOCA"`, version 2) containing the leaf hash, sorted pack hashes,
  and sorted chunk-location records with varint-encoded pack index/offset/
  length fields. Entries are **not** duplicated: canonical manifest leaves own
  entries, and readers that need both fetch leaf manifest + accelerator in
  parallel. AAD is `locs:<hash>`.
- **Commit records / snapshots** (`commits/<hash>.json`, kind `commit` in history
  packs): Uncompressed canonical JSON (`encoding/json.Marshal` of `Snapshot`;
  `meta` keys sorted by Go's map marshaling). Signatures are over this JSON
  payload, so commit records stay JSON. The commit/snapshot hash is
  **BLAKE3-256 of those exact JSON bytes**. The CLI calls these commits; the
  storage key is `commits/` (the `Snapshot` Go type and some Hub wire fields
  retain the older name).
- **Branch refs** (`refs/branches/<name>`): Uncompressed JSON (small, CAS).
- **Tag refs** (`refs/tags.pack`): One zstd-compressed JSON map (`version: 1`,
  compact `s/m/t/u` fields) covering every tag, written with CAS.
- **Commit-log chunks** (`logs/<anchor>.zst`): zstd-compressed JSON summaries
  (kept JSON; snapshots are signed JSON).

### Clean-start format policy

There is no JSON↔binary compatibility shim for manifests/dir sidecars/leaf
accelerators: format changes are bump-on-magic/version, and pre-release repos
are reset rather than migrated. Snapshots/refs/tags/logs remain JSON for
simplicity and signature stability.

---

## 2. Paths, Modes, Symlinks, and `.furlignore`

### Path Normalization
- Relative to checkout root, `/` separators, no leading `/` or `./`, no `..` segments, valid UTF-8.
- Never track `.furl/` itself (always ignored implicitly, even without `.furlignore`).
- Empty directories are **not** tracked (same as Git).

### File Modes & Symlinks
- Regular files store normalized POSIX permission bits: `0644` (`420`) or `0755` (`493`, if owner-executable bit `0100` is set). Do not store platform-specific umask noise.
- Symlinks store `"kind": "symlink"` and `"link_target": "<raw target>"` (with `size: 0`, `chunks: nil`, `file_hash: blake3(link_target)`). Regular files have `"kind": "file"` (or omitted, defaulting to `"file"`).
- **`file_hash` is a file digest, not a second hash of the bytes.** It is BLAKE3 over the concatenated 32-byte chunk digests in order (a one-level Merkle root). The chunk digests already cover every byte, so hashing the file again would double the CPU for no extra integrity — measured at ~2 GiB/s per BLAKE3 pass. An empty file has no chunks and its digest is BLAKE3 over no chunk digests, i.e. `blake3("")`.

### Ignore Rules (`.furlignore`)
- Optional `.furlignore` file at repo root using standard gitignore-style patterns (lines starting with `#` are comments, blank lines ignored, `!` negates, trailing `/` matches directories, `**` matches across path segments).
- Always ignore `.furl/` and `.git/` by default (unless a user explicitly un-ignores `.git/`—never un-ignore `.furl/`).

---

## 3. 2-Level Prolly Manifest Algorithm

### Go Types (logical schema; encoded by `codec.go`)

```go
type Entry struct {
    Path       string   `json:"path"`
    Kind       string   `json:"kind,omitempty"`        // "" or "file", "symlink"
    Mode       uint32   `json:"mode"`                  // 0644 or 0755 (0 for symlink)
    Size       int64    `json:"size"`
    FileHash   string   `json:"file_hash"`             // file digest: Merkle root over chunk digests
    Chunks     []string `json:"chunks,omitempty"`      // ordered chunk hashes (empty for 0-byte or symlink)
    LinkTarget string   `json:"link_target,omitempty"` // populated when Kind == "symlink"
}

type PageRef struct {
    FirstPath  string `json:"first_path"`
    LastPath   string `json:"last_path"`
    Hash       string `json:"hash"`        // manifest hash of leaf object
    FileCount  int    `json:"file_count"`
    TotalBytes int64  `json:"total_bytes"`
}

type Manifest struct {
    Version    int       `json:"version"`               // always 1
    Kind       string    `json:"kind"`                  // "root" or "leaf"
    TotalFiles int       `json:"total_files,omitempty"` // set on root
    TotalBytes int64     `json:"total_bytes,omitempty"` // set on root
    Entries    []Entry   `json:"entries,omitempty"`     // set on leaf, OR on root when inlined
    Pages      []PageRef `json:"pages,omitempty"`       // set on multi-leaf root
}
```

### Exact Splitting Algorithm (`Build`)

Constants:
```go
const (
    InlineMaxEntries = 2048 // <= 2048 files -> inline directly in root (0 leaf objects)
    SplitMask        = 2047 // split boundary when uint16(blake3(path)[0..2]) & 2047 == 0 (avg ~2048)
    MaxLeafEntries   = 4096 // hard cap per leaf page
)
```

Given `entries []Entry`:
1. Sort `entries` strictly ascending by `Entry.Path` (byte-wise UTF-8). Reject duplicate paths.
2. Compute `totalFiles = len(entries)` and `totalBytes = sum(e.Size)`.
3. **Inline fast path:** If `len(entries) <= InlineMaxEntries`:
   - Return single `Manifest{Version: 1, Kind: "root", TotalFiles: totalFiles, TotalBytes: totalBytes, Entries: entries}` and 0 leaf objects.
4. **Multi-leaf path:** Partition `entries` sequentially into leaves:
   - Append `entries[i]` to current leaf `cur`.
   - End `cur` after `entries[i]` if **any** of:
     - `i == len(entries)-1` (last entry), OR
     - `len(cur) >= MaxLeafEntries`, OR
     - `isSplitBoundary(entries[i].Path)` where `h := blake3.Sum256([]byte(path)); (uint16(h[0]) | uint16(h[1])<<8) & SplitMask == 0`.
   - Serialize each leaf `Manifest{Version: 1, Kind: "leaf", Entries: cur}` with `Encode` (canonical binary), compute `leafHash = blake3(binary)`, and record `PageRef{FirstPath: cur[0].Path, LastPath: cur[len(cur)-1].Path, Hash: leafHash, FileCount: len(cur), TotalBytes: sum(cur)}`.
5. Build root `Manifest{Version: 1, Kind: "root", TotalFiles: totalFiles, TotalBytes: totalBytes, Pages: pageRefs}` and compute `rootHash = blake3(binary)`.

### Fast Manifest-vs-Manifest Diff (`DiffManifests`)

```go
type ChangeKind string

const (
    ChangeAdded    ChangeKind = "added"
    ChangeDeleted  ChangeKind = "deleted"
    ChangeModified ChangeKind = "modified"
)

type FileChange struct {
    Path string
    Kind ChangeKind
    Old  *Entry // nil when added
    New  *Entry // nil when deleted
}
```

Optimization rules:
1. If `rootAHash == rootBHash`, return empty slice immediately (0 leaf fetches).
2. If both roots use `Pages`: build a set of identical `(FirstPath, LastPath, Hash)` page tuples and **skip fetching those leaves completely**.
3. Stream-merge the remaining changed/overlapping leaves in sorted path order:
   - Path only in B → `ChangeAdded`
   - Path only in A → `ChangeDeleted`
   - Path in both, any of `(Kind, Mode, FileHash, LinkTarget)` differs → `ChangeModified`

### Prefix Range Pruning (`WalkPrefix`)

For `furl tree <prefix>` or sparse view expansion: skip any `PageRef` where `page.LastPath < prefix` or (for non-empty prefix) `page.FirstPath > prefix + "\xff"`.

---

## 4. Snapshot & Ref Schemas

```go
type Snapshot struct {
    Version   int               `json:"version"` // always 1
    Parents   []string          `json:"parents"` // [] for root commit, [p] for normal, [p1, p2] for merge
    Manifest  string            `json:"manifest"`
    CreatedAt time.Time         `json:"created_at"` // UTC RFC3339
    Author    string            `json:"author"`
    Message   string            `json:"message"`
    Meta      map[string]string `json:"meta,omitempty"`
}

type Ref struct {
    Snapshot  string    `json:"snapshot"`
    UpdatedAt time.Time `json:"updated_at"` // UTC RFC3339
    UpdatedBy string    `json:"updated_by,omitempty"`
}
```

### Ancestry Check (`IsAncestor`)

Walk `Parents` breadth-first from `descendant` to verify whether `ancestor` is reachable (used by `push` and `pull` to enforce fast-forward updates).

---

## 5. Accelerator Sidecars (Derived, Additive)

Accelerators are immutable, content-addressed sidecars that never participate in
manifest/snapshot hashes. Readers fall back to canonical manifest/index
traversal when a sidecar is absent or corrupt.

- **`dirs/<manifestHash>.zst`:** binary `DirIndex` v1 for zero-manifest-walk
  tree browsing (directory tree metadata + README entry/leaf pointers, never
  file bytes).
- **`locs/<leafHash>.zst`:** binary leaf accelerator v2: chunk locations only
  (compact varint fields) for range resolution and Hub lookups; canonical
  manifest leaves hold entries. AAD is `locs:<hash>`. Accelerator v1 (combined
  entries+locs) and legacy JSON locs are intentionally unreadable (clean-start
  format).
- **`logs/<anchorSnapshot>.zst`:** compact JSON commit-log window of up to 50
  first-parent commit summaries starting at `anchorSnapshot` (newest first),
  plus `next`. AAD is `logs:v1:<anchor>`. Missing chunks fall back to snapshot
  reads.

Encrypted repos seal each sidecar under the repository cipher with the AAD
above. Manifests, dirs, and leaf accelerators are binary-only (no JSON
fallback). Legacy transition code is gone: no v1 JSON locs dual-write/fallback,
no `ancestors/` snapshot sidecars (hints stay embedded in snapshots), and no
loose `refs/tags/<name>` reads — tags live only in `refs/tags.pack`.

In v1 `furl push` uploaded derived sidecars only for pushed ref tips; in v2
immutable history packs are the replication unit, so sidecars already packed
alongside metadata replicate with their pack (including historical sidecars
when backfilled). Missing derived sidecars are still rebuilt lazily (Hub
best-effort backfill or `furl backfill`).

`furl backfill [remote] [--remote [name]] [--all-snapshots] [--only dirs,locs,logs] [--dry-run] [--jobs N] [--json]`
batch-adds or upgrades these sidecars (dirs, binary leaf accelerators, logs) for an existing repo/bucket. It is
idempotent/resumable, writes only missing keys via `PutIfAbsent` with batch PUT
presigning, never rewrites canonical VCS objects, and skips existing tags/keys.
By default it targets branch/tag tip snapshots; `--all-snapshots` walks every
`commits/` object. In v2 these sidecars are members of `history/packs/` (all
history packs are replicated by push; logical sidecar keys are resolved via
`history/indexes/`).

## 6. Acceptance Tests

1. **Inline fast path:** Repo with 500 files produces 1 root object and 0 leaf objects.
2. **Prolly stability:** Build manifest for 10,000 files; insert 1 file near the start (`a_new_file.txt`); rebuild; assert at most 2 leaf hashes changed and all other leaf hashes are identical.
3. **Zero-fetch skip in diff:** Diff the two 10,000-file manifests using a counting stub `Store`; assert `Get` is called only for the 2 roots + the changed leaf(s), NOT all leaves.
4. **Prefix pruning:** `WalkPrefix("models/")` fetches only leaves overlapping `"models/"`.
5. **Canonical determinism:** Building the same entries in shuffled input order yields byte-identical binary manifests and identical `rootHash`.
