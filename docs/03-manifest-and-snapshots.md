# 03 — Manifests, Snapshots, Refs, and Ignore Rules (`pkg/manifest`)

`pkg/manifest` defines the immutable snapshot graph and the 2-level content-defined Prolly tree manifest.

---

## 1. Canonical Encoding

All manifests, snapshots, and refs use **UTF-8 JSON** (no CBOR).
- **Manifests** (`manifests/<hash>.zst`): `encoding/json.Marshal` of deterministic structs (fields ordered by struct definition, slices sorted by `Path`), then compressed with zstd. The manifest hash is **BLAKE3-256 of the uncompressed canonical JSON bytes** (so the hash is stable regardless of zstd encoder settings).
- **Snapshots** (`snapshots/<hash>.json`): Uncompressed `encoding/json.Marshal` of `Snapshot` (with `meta` keys sorted by Go's `encoding/json` map marshaling). The snapshot hash is **BLAKE3-256 of those exact JSON bytes**.
- **Branch refs** (`refs/branches/<name>`): Uncompressed JSON.
- **Tag refs** (`refs/tags.pack`): One zstd-compressed JSON map (`version: 1`, compact `s/m/t/u` fields) covering every tag, written with CAS. Legacy loose `refs/tags/<name>` JSON objects remain readable when the pack is absent and are merged into the pack on the next write; they are left in place but ignored once the pack exists.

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

### Go Types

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
   - Serialize each leaf `Manifest{Version: 1, Kind: "leaf", Entries: cur}`, compute `leafHash = blake3(json)`, and record `PageRef{FirstPath: cur[0].Path, LastPath: cur[len(cur)-1].Path, Hash: leafHash, FileCount: len(cur), TotalBytes: sum(cur)}`.
5. Build root `Manifest{Version: 1, Kind: "root", TotalFiles: totalFiles, TotalBytes: totalBytes, Pages: pageRefs}` and compute `rootHash = blake3(json)`.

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
manifest/snapshot hashes. Readers prefer new formats where applicable and fall
back to legacy sidecars or canonical manifest/index traversal when absent or
corrupt.

- **`dirs/<manifestHash>.zst`:** directory summary (`DirIndex`) for
  zero-manifest-walk tree browsing. Contains only directory tree metadata and
  README entry/leaf pointers (never file bytes).
- **`locs/<leafHash>.zst` (v1) / `locs/v2-<leafHash>.zst` (v2 leaf accelerator):**
  chunk locations for a manifest leaf (or inline root). v2 additionally embeds
  the leaf `entries`, allowing entry lookup + chunk locations in one GET.
  AAD is `locs:<hash>` for v1 and `locs:v2:<hash>` for v2.
- **`ancestors/<snapHash>.zst`:** legacy first-parent ancestor hint list for
  snapshots that predate embedded `Snapshot.Ancestors`.
- **`logs/<anchorSnapshot>.zst`:** compact commit-log window chunk of up to 50
  first-parent commit summaries starting at `anchorSnapshot` (newest first),
  plus `next` (anchor of the next older chunk). AAD is `logs:v1:<anchor>`.
  Generated for branch tips by git import and full branch/tag tip chains by
  `furl backfill --only logs`; missing chunks fall back to snapshot reads.

Compatibility: writers dual-write v1 and v2 leaf-locs sidecars so older
clients/Hub deployments can still read newly committed manifests. New readers
prefer v2 (fewer round trips) and fall back to v1. Encrypted repos seal each
sidecar under the repository cipher with the AAD above.

`furl backfill [remote] [--remote [name]] [--all-snapshots] [--only dirs,locs,ancestors] [--dry-run] [--jobs N] [--json]`
batch-adds or upgrades these sidecars for an existing repo/bucket. It is
idempotent/resumable, writes only missing keys via `PutIfAbsent` with batch PUT
presigning, never rewrites canonical VCS objects, and skips existing tags/keys.
By default it targets branch/tag tip snapshots; `--all-snapshots` walks every
`snapshots/` object.

## 6. Acceptance Tests

1. **Inline fast path:** Repo with 500 files produces 1 root object and 0 leaf objects.
2. **Prolly stability:** Build manifest for 10,000 files; insert 1 file near the start (`a_new_file.txt`); rebuild; assert at most 2 leaf hashes changed and all other leaf hashes are identical.
3. **Zero-fetch skip in diff:** Diff the two 10,000-file manifests using a counting stub `Store`; assert `Get` is called only for the 2 roots + the changed leaf(s), NOT all leaves.
4. **Prefix pruning:** `WalkPrefix("models/")` fetches only leaves overlapping `"models/"`.
5. **Canonical determinism:** Building the same entries in shuffled input order yields byte-identical JSON and identical `rootHash`.
