# 03 — Manifests, Commits, Refs, and Ignore Rules (`pkg/manifest`)

`pkg/manifest` defines the immutable commit graph and the 4-level-capable content-defined Prolly tree manifest (root → internal pages → leaf pages; small repos inline in the root or root → leaves).

---

## 1. Canonical Encoding

Bytes on the wire are **canonical little-endian binary** for every
content-addressed object — manifests, directory sidecars, leaf accelerators,
recipes, file-content records, commit records, commit-log chunks, history
indexes, chunk indexes, and chunk pack footers — and **UTF-8 JSON** for
mutable/small metadata (branch refs,
tag maps, events) plus CLI/Hub JSON views. Exact byte layouts live in
`pkg/manifest/codec.go`, `pkg/manifest/commit_codec.go`,
`pkg/manifest/logchunks.go`, `pkg/history/index_codec.go`, and
`pkg/chunk/codec.go` (the authoritative references) and are summarized here.

All logical metadata keys below live as members of immutable `history/packs/`
objects (resolved through `history/indexes/`, see
[`docs/10-blob-layout-v2.md`](10-blob-layout-v2.md)); the key names describe
the logical objects, not loose remote objects.

- **Manifests** (`manifests/<hash>.zst`): Binary manifest v3 (`magic "FURLMFMT"`,
  u32 wire version = 3, kind byte (`0` root, `1` leaf, `2` internal), fixed header counts, then sorted `PageRef`
  records and `Entry` records; strings are u32 length-prefixed UTF-8). Compressed
  with zstd. The manifest hash is **BLAKE3-256 of the uncompressed canonical
  binary bytes** (keyed BLAKE3 on encrypted repositories).
  - **Binary digests:** every digest field (page hash, entry `file_hash`,
    entry chunk hashes, recipe reference, dir-index hashes, leaf-accelerator
    hashes/keys) uses the hash-string codec: one tag byte (`0` empty, `1` =
    32 raw digest bytes, decoded as lowercase 64-char hex, `2` = u32 length +
    UTF-8 string for non-canonical synthetic values). Tag 2 is rejected if it
    would encode as tag 1, so every value has one canonical encoding. Decoder
    hex strings are bump-allocated in per-decode arena blocks (zero-copy
    string views, no per-hash allocation).
  - **Chunk hash lists:** `u8 mode` (`0` = `count*32` raw digest bytes, `1` =
    per-chunk hash-strings for non-canonical lists), encoded only when
    `count > 0`.
  - `Entry` record: path, mode, size, kind, link_target, flags, chunk_count,
    optional `file_hash`, then either a recipe reference or the chunk list
    (see `codec.go` for exact field order/offsets). `flags` bit 0 means the
    chunk list lives in a recipe object (chunk_count must be 0); bit 1 means
    `file_hash` is elided and derived on decode from the inline chunk digests
    (`BLAKE3` over concatenated 32-byte digests) or `BLAKE3(link_target)` when
    there are no chunks. Recipe entries and non-canonical/fake file hashes keep
    an explicit `file_hash`. Bits 2–7 must be zero.
  - **Chunk-list recipes** (`manifests/<hash>.rcp`, history kind `recipe`):
    binary `FURLRCPE` version 1, stored uncompressed as canonical binary
    (digest payloads are incompressible); header has magic, u32 version, zero
    reserved word, u32 chunk_count (> 0), then the chunk hash list. Entries
    with more than `RecipeChunkThreshold` (16) chunk hashes reference a recipe
    by digest instead of repeating the list in every rewritten leaf page.
    Recipes are content-addressed by BLAKE3 of their uncompressed canonical
    bytes (keyed when encrypted) and sealed with AAD `recipe:<hash>` on
    encrypted repos. `LoadSealed` resolves recipes into `Entry.Chunks` and keeps
    `Entry.RecipeHash()`; `Decode` returns the raw unresolved wire form.
    (Slice 4 keeps recipes and inline chunk lists in `FURLMFMT` v3; slice 5
    removes both in favor of file-content records.)
  - **File-content records** (`files/<fileHash>.flc`, history kind
    `filecontent`): required core metadata mapping a file Merkle root to its
    ordered chunk hash list. Canonical binary `FURLFLST` version 1: `magic(8)
    "FURLFLST" | u32 version=1 | u32 reserved(0) | u32 chunk_count (>0) | chunk
    hash list` (same mode+data encoding as recipes/entry chunk lists). Stored
    uncompressed (`store.CodecRaw`, chunk digests are incompressible); the key
    is `BLAKE3` over the concatenated raw 32-byte chunk digests (the existing
    derived file-hash definition), not a hash of the record bytes. On read the
    decoded chunk list is verified against the requested `fileHash`; repeated
    identical chunks are valid; empty files and symlinks have no record.
    Encrypted repos seal records with AAD `file:<fileHash>`. The history index
    (`FURLHIDX` v5) uses kind code 6 for `filecontent`; `files/` records are
    packed/replicated/GC-preserved like manifests/commits (not accelerators,
    not rebuildable from packs alone). Writers (commit, stack merge, gitbridge
    import) persist records before the referencing manifest/commit and skip
    hashes already present in parent manifests; `ResolveEntryChunksSealed`
    populates nil `Entry.Chunks` from records (slice 4 is additive—manifest v3
    entries still embed chunks, so `LoadSealed` does not resolve records
    automatically). Decoders validate magic/version/reserved/counts, canonical
    chunk digests, zero chunks, and trailing bytes; public `DecodeFileContent`
    clones its input.
  - `PageRef` record: first_path, last_path, binary hash, kind byte
    (`0` leaf, `1` internal), file_count, total_bytes. Pages in one manifest
    must all share the same child kind; page ranges must be strictly sorted and
    non-overlapping. Root cannot mix inline entries with pages; leaf pages hold
    entries only; internal pages hold child pages only.
  - Decoding validates magic/version/reserved bytes/flags, every length and
    count against the remaining buffer, UTF-8, trailing bytes, canonical tag-2
    rules, and `ValidateEntryPath` on all paths. Decoded path/string views alias
    the caller's buffer (public `Decode` clones its input; `LoadSealed` decodes
    its freshly decompressed buffer); hex digest strings live in arena blocks.
- **Directory sidecars** (`dirs/<manifestHash>.zst`): Binary dir index v3
  (`magic "FURLDIRM"`, wire version 3) with totals, view paths, optional readme
  entry (inline chunks), and sorted directory/child records using hash-string
  hashes and the v2 entry record. v3 also drops redundant child `path` strings
  (reconstructed from parent dir + name), encodes child kind as a byte enum, and
  varint-encodes child counts/size/files. Same validation/zero-copy rules.
- **Leaf accelerators** (`locs/<leafHash>.zst`): Binary leaf accelerator v3
  (`magic "FURLLOCA"`, wire version 3) containing the leaf hash, sorted pack
  hashes, and sorted chunk-location records with hash-string chunk keys and
  varint-encoded pack index/offset/length fields. Entries are **not**
  duplicated: canonical manifest leaves own entries, and readers that need both
  fetch leaf manifest + accelerator in parallel. AAD is `locs:<hash>`.
- **Commit records** (`commits/<hash>`, kind `commit` in history packs):
  Uncompressed canonical binary (`magic "FURLCMIT"`, format version 1). The
  logical key is the bare commit hash — there is no `.json` suffix, and legacy
  `commits/<hash>.json` objects are not recognized (`manifest.CommitKey` /
  `ParseCommitKey`, `history.LogicalKey` / `ParseLogicalKey` reject them).
  Layout (`pkg/manifest/commit_codec.go`):
  `magic | u32 version=1 | u32 flags (bit0 = signature present) | u32 schema
  version (CommitVersion = 1; any other value is rejected) | u32 reserved |
  hash-string manifest | u32 parent_count + parent hash-strings | u32
  meta_count + sorted (key,value) strings (duplicate/unsorted keys rejected) |
  i64 created_unix_seconds + u32 created_nanos (UTC) | string author | string
  author_name | string author_email | string message | optional signature
  `format`/`public_key`/`signature` strings`. Strings are u32 length-prefixed
  UTF-8; hash strings use the manifest codec tags (tag 1 = 32 raw digest
  bytes). `CommitVersion` is validated by both encoder and decoder; unsupported
  schema versions fail with `ErrUnsupportedCommitVersion` (commit records and
  commit-log summaries alike). A commit is exactly its content: `FURLCMIT` v1
  drops the embedded first-parent ancestor hint block that `FURLSNPS` v2
  carried, so ancestry comes from `Parents` (and later the derived commit-graph
  accelerator in `docs/16`); legacy `FURLSNPS` v2 records are rejected
  (clean-start, no read shim). The commit hash is **BLAKE3-256 (keyed when
  encrypted) of those exact canonical bytes**. SSHSIG signatures cover the same
  canonical bytes with the signature fields omitted (`SigningPayload`) under
  namespace `furl-commit` (the legacy `furl-snapshot` namespace no longer
  verifies); AAD is `commit:<hash>`. `EncodeCommitJSON` / `DecodeCommitJSON`
  provide the explicit JSON view for CLI/Hub JSON output (Go struct JSON tags
  are retained for that purpose; `CommitLogEntry` embeds the commit under
  `"commit"`).
- **Branch refs** (`refs/branches/<name>`): Uncompressed JSON (small, CAS) with
  field `"commit"` (`Ref.Commit`, no legacy `"snapshot"` field; decoding a ref
  JSON document with `"snapshot"` or without `"commit"` fails loudly). Cached
  `refs/remotes/<remote>/<branch>` documents use the same schema.
- **Tag refs** (`refs/tags.pack`): One zstd-compressed JSON map (`version: 1`,
  compact `s/m/t/u` fields) covering every tag, written with CAS.
- **Commit-log chunks** (`logs/<anchor>.zst`): zstd-compressed canonical binary
  pages (`magic "FURLLGCH"`, version 2) of up to `CommitLogPageSize` (50)
  first-parent commit **summaries** (`hash`, schema version, manifest, parents,
  timestamp, author fields, message, optional signature). Commit `meta` is
  deliberately omitted from pages (v2); readers needing it fetch the commit
  record. Commits carry no ancestor hints (`FURLCMIT` v1), so pages are built
  by walking `Parents[0]` sequentially until the commit-graph accelerator
  lands; page size is an explicit constant rather than an ancestor-window
  coupling. AAD remains `logs:v1:<anchor>`. Decoders validate magic/version/
  flags/reserved, bounded counts, UTF-8, embedded commit schema version
  (`CommitVersion`), duplicate entry hashes, anchor == first entry hash, and
  trailing bytes.

### Clean-start format policy

There is no JSON↔binary compatibility shim for manifests, dir sidecars, leaf
accelerators, recipes, file-content records, commit records, commit-log chunks,
history indexes, chunk indexes, or chunk pack footers: format changes bump
magic/version (`FURLMFMT` v3, `FURLDIRM` v3, `FURLLOCA` v3, `FURLRCPE` v1,
`FURLFLST` v1, `FURLCMIT` v1, `FURLLGCH` v2, `FURLHIDX` v5, `FURLCHIX` v2,
`FURLCPFT` v2, pack header v2), and pre-release repos are reset rather than
migrated. `FURLHIDX` v4 indexes (and older) are rejected; rebuild a bucket's
index from pack footers with `furl reindex` (see `docs/15`). Legacy `FURLSNPS`
v2 commit records (with embedded ancestor hints) are no longer readable. The
wire/naming cleanup is also a hard break: commit records live at
`commits/<hash>` (legacy `commits/<hash>.json` keys are rejected by key
parsing, pack footers, and history index validation), refs JSON uses `"commit"`
(decoding legacy `"snapshot"` refs fails), commit sealing AAD is `commit:<hash>`
(old `snapshot:<hash>` ciphertext fails), SSHSIG uses namespace `furl-commit`
(old `furl-snapshot` signatures fail), the CLI flag is
`backfill --all-commits`, and generated CI workflows use `FURL_COMMIT` /
`client_payload.commit`. Local `.furl/checkout.json` state is version 2;
version 1 state with merge `"snapshot"` fields is rejected loudly. Refs, tag
maps, and event records remain JSON; Go struct JSON views for CLI/Hub output
are explicit (`EncodeCommitJSON`).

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

## 3. Content-Defined Prolly Manifest Tree (v3)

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
    Hash       string `json:"hash"`        // manifest hash of child page
    Kind       string `json:"kind,omitempty"` // "leaf" or "internal"
    FileCount  int    `json:"file_count"`
    TotalBytes int64  `json:"total_bytes"`
}

type Manifest struct {
    Version    int       `json:"version"`               // always 1
    Kind       string    `json:"kind"`                  // "root", "internal", or "leaf"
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
    InlineMaxEntries     = 2048    // <= 2048 files -> inline directly in root
    splitMask            = 255     // leaf boundary when path hash & 255 == 0 (avg ~256 entries)
    MaxLeafEntries       = 512     // hard cap per leaf page
    internalSplitMask    = 63      // internal child boundary (avg ~64 children)
    MaxInternalChildren  = 128     // hard cap per internal page
    MaxRootChildren      = 32      // root directly references at most 32 children
    RecipeChunkThreshold = 16      // > 16 chunks -> chunk list stored in a recipe object
    MaxLeafEncodedBytes  = 256 << 10 // pathological encoded-payload cap
    MaxInternalEncodedBytes = 64 << 10 // pathological internal page payload cap
)
```

Given `entries []Entry`:
1. Sort `entries` strictly ascending by `Entry.Path` (byte-wise UTF-8). Reject duplicate paths.
2. Compute `totalFiles = len(entries)` and `totalBytes = sum(e.Size)`.
   Any entry with more than `RecipeChunkThreshold` chunks gets a canonical
   chunk-list recipe (`manifests/<recipeHash>.rcp`) referenced from the encoded
   leaf/root entry; the public `Entry.Chunks` stays populated in memory.
3. **Inline fast path:** If `len(entries) <= InlineMaxEntries`:
   - Return single `Manifest{Version: 1, Kind: "root", TotalFiles: totalFiles, TotalBytes: totalBytes, Entries: entries}` and 0 leaf objects.
4. **Multi-leaf path:** Partition `entries` sequentially into leaves (~256
   entries average), tracking encoded entry payload size:
   - If adding `entries[i]` to a non-empty current leaf would exceed
     `MaxLeafEncodedBytes`, end the current leaf before `entries[i]`. A single
     oversized entry becomes its own leaf.
   - End the current leaf after `entries[i]` if **any** of:
     - `i == len(entries)-1` (last entry), OR
     - `len(cur) >= MaxLeafEntries`, OR
     - `isSplitBoundary(entries[i].Path)` where `h := chunk.HashBytes([]byte(path)); (uint16(h[0]) | uint16(h[1])<<8) & splitMask == 0`, OR
     - the leaf's encoded payload budget was reached.
   - Serialize each leaf `Manifest{Version: 1, Kind: "leaf", Entries: cur}` with
     the v3 encoder, compute `leafHash = blake3(binary)`, and record `PageRef{FirstPath, LastPath, Hash, Kind: "leaf", FileCount, TotalBytes}`.
5. **Internal levels:** While there are more than `MaxRootChildren` page refs,
   group consecutive refs into internal pages: split after a ref when
   `isInternalBoundary(ref.FirstPath)` (`blake3("internal\x00"+path) & 63 == 0`),
   `MaxInternalChildren`, or the internal page payload cap is reached.
   Serialize `Manifest{Kind: "internal", Pages: childRefs}` and record a
   `Kind: "internal"` parent ref with subtree totals. Repeat until the root has
   ≤`MaxRootChildren` direct children (3 levels for typical large repos; more
   for very large ones).
6. Build root `Manifest{Version: 1, Kind: "root", TotalFiles, TotalBytes, Pages}` and compute `rootHash = blake3(binary)`.
   Incremental builds reuse identical leaf and internal pages by `(kind, FirstPath)`
   exact match; single-path lookups descend one page per level plus one leaf;
   diffs hash-prune identical subtrees at every level without loading them.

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

## 4. Commit & Ref Schemas

```go
// Stored as canonical binary FURLCMIT v1; JSON tags are for CLI/Hub JSON views.
type Commit struct {
    Version     int               `json:"version"` // schema version, always 1
    Parents     []string          `json:"parents"` // nil for root commit, [p] for normal, [p1, p2] for merge
    Manifest    string            `json:"manifest"`
    CreatedAt   time.Time         `json:"created_at"` // encoded as Unix seconds/nanos, decoded UTC
    Author      string            `json:"author"`
    AuthorName  string            `json:"author_name,omitempty"`
    AuthorEmail string            `json:"author_email,omitempty"`
    Message     string            `json:"message"`
    Meta        map[string]string `json:"meta,omitempty"`
    Signature   *Signature        `json:"signature,omitempty"`
}

type Ref struct {
    Commit    string    `json:"commit"`
    Manifest  string    `json:"manifest,omitempty"`
    UpdatedAt time.Time `json:"updated_at"` // UTC RFC3339
    UpdatedBy string    `json:"updated_by,omitempty"`
}
```

### Ancestry Check (`IsAncestor`)

Walk `Parents` breadth-first from `descendant` to verify whether `ancestor` is reachable (used by `push` and `pull` to enforce fast-forward updates). `FURLCMIT` v1 commits embed no ancestor hints, so `Parents` is the only ancestry source; the derived commit-graph accelerator (`docs/16`) is designed to accelerate this walk and is not implemented yet.

---

## 5. Accelerator Sidecars (Derived, Additive)

Accelerators are immutable, content-addressed sidecars that never participate in
manifest/commit hashes. Readers fall back to canonical manifest/index
traversal when a sidecar is absent or corrupt.

- **`dirs/<manifestHash>.zst`:** binary `DirIndex` v3 for zero-manifest-walk
  tree browsing (directory tree metadata + README entry/leaf pointers, never
  file bytes).
- **`locs/<leafHash>.zst`:** binary leaf accelerator v3: chunk locations only
  (compact varint fields) for range resolution and Hub lookups; canonical
  manifest leaves hold entries. AAD is `locs:<hash>`. Accelerator v1 (combined
  entries+locs) and legacy JSON locs are intentionally unreadable (clean-start
  format).
- **`logs/<anchorCommit>.zst`:** canonical binary (`FURLLGCH` v2) commit-log
  window of up to `CommitLogPageSize` (50) first-parent commit summaries
  starting at `anchorCommit` (newest first), plus `next`. Summaries omit Meta;
  commits carry no ancestor hints (`FURLCMIT` v1). AAD is `logs:v1:<anchor>`.
  Missing chunks fall back to sequential commit reads along `Parents`.

Encrypted repos seal each sidecar under the repository cipher with the AAD
above. Manifests, dirs, leaf accelerators, commit records, and log chunks are
binary-only (no JSON fallback). Legacy transition code is gone: no v1 JSON
locs dual-write/fallback, no `ancestors/` sidecars and no embedded ancestor
hints (the retired `FURLSNPS` v2 hint window is replaced by `Parents` walking
until the `docs/16` commit-graph accelerator exists), and no loose
`refs/tags/<name>` reads — tags live only in `refs/tags.pack`.

In v1 `furl push` uploaded derived sidecars only for pushed ref tips; in v2
immutable history packs are the replication unit, so sidecars already packed
alongside metadata replicate with their pack (including historical sidecars
when backfilled). Missing derived sidecars are still rebuilt lazily (Hub
best-effort backfill or `furl backfill`).

`furl backfill [remote] [--remote [name]] [--all-commits] [--only dirs,locs,logs] [--dry-run] [--jobs N] [--json]`
batch-adds or upgrades these sidecars (dirs, binary leaf accelerators, logs) for an existing repo/bucket. It is
idempotent/resumable, writes only missing keys via `PutIfAbsent` with batch PUT
presigning, never rewrites canonical VCS objects, and skips existing tags/keys.
By default it targets branch/tag tip commits; `--all-commits` walks every
`commits/<hash>` object (legacy `commits/<hash>.json` keys are skipped and
never recognized). In v2 these sidecars are members of `history/packs/` (all
history packs are replicated by push; logical sidecar keys are resolved via
`history/indexes/`).

## 6. Acceptance Tests

1. **Inline fast path:** Repo with 500 files produces 1 root object and 0 leaf objects.
2. **Prolly stability:** Build manifest for 10,000 files; insert 1 file near the start (`a_new_file.txt`); rebuild; assert at most 2 leaf hashes changed and all other leaf hashes are identical.
3. **Zero-fetch skip in diff:** Diff the two 10,000-file manifests using a counting stub `Store`; assert `Get` is called only for the 2 roots + the changed leaf(s), NOT all leaves.
4. **Prefix pruning:** `WalkPrefix("models/")` fetches only leaves overlapping `"models/"`.
5. **Canonical determinism:** Building the same entries in shuffled input order yields byte-identical binary manifests and identical `rootHash`.
6. **Binary hashes / elided file hashes (v2):** canonical 64-char hex digests encode as 32-byte binary tags and derived `file_hash` values are omitted/re-derived on decode; synthetic/non-canonical values round-trip explicitly; encode/decode/encode is byte-stable.
7. **Recipe indirection:** entries with >`RecipeChunkThreshold` chunks reference a canonical `FURLRCPE` object under `manifests/<hash>.rcp`; `LoadSealed` resolves chunks and `RecipeHash()`, `Decode` exposes the unresolved reference, missing/tampered recipes fail, encrypted recipes use AAD `recipe:<hash>`, and clone/fetch/clean/check copy and preserve live recipes.
8. **Payload-bounded splitting:** normal manifests keep the reference leaf count/boundaries; pathological 16-chunk-entry leaves split under `MaxLeafEncodedBytes` without losing entries.
9. **Binary commit records (`FURLCMIT` v1):** encode/decode round-trips every field (parents, manifest, UTC timestamp, structured author, message, sorted meta, signature); no ancestor block is emitted or read; encoding is deterministic across map iteration order; SSHSIG signing/verification covers the canonical bytes without the signature under namespace `furl-commit` (legacy namespace rejected); corrupt magic/version/flags/reserved/overflow counts/meta ordering/UTF-8/trailing bytes are rejected; `Commit.Version` must equal `CommitVersion` (encoder and decoder reject 0/2/huge with `ErrUnsupportedCommitVersion`); `FuzzDecodeCommitBinary` fuzzes the decoder. Legacy `FURLSNPS` v2 records and JSON snapshots are rejected. Commit records are stored at `commits/<hash>` (no `.json`; legacy keys rejected by loose read, history index/pack footer validation, and repo key parsing), sealed AAD is `commit:<hash>` (old AAD fails), branch refs JSON uses `"commit"` (legacy `"snapshot"` refs rejected), and `FURL_COMMIT`/`client_payload.commit` replace the removed workflow env/payload names.
10. **Commit-log chunks (`FURLLGCH` v2):** binary pages round-trip display/traversal fields and signatures, omit `Meta`, reject corrupt magic/version/flags/counts/duplicate hashes/anchor mismatch/trailing bytes, and stay sealed under `logs:v1:<anchor>`; pages build across the 50-entry boundary from `Parents` alone with correct anchor/`next`/summaries; `FuzzDecodeCommitLogChunkBinary` fuzzes the decoder.
11. **File-content records (`FURLFLST` v1, slice 4):** `files/<fileHash>.flc` round-trips canonical chunk lists (repeated chunks valid), rejects magic/version/reserved/zero-count/overflow/truncation/non-canonical digests/trailing bytes and wrong-fileHash reads, derives the key from `BLAKE3(concat chunk digests)`, stores uncompressed canonical bytes, seals under AAD `file:<fileHash>`, and is packed as history kind `filecontent` (index kind code 6, `FURLHIDX` v5; v4 rejected); writers skip unchanged parent content, copy/fetch/clone/clean/reindex/check preserve or verify records, and `FuzzDecodeFileContentBinary` fuzzes the decoder.
