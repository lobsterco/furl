# 02 — Chunking, Packs, and Pack Indexes (`pkg/chunk`)

`pkg/chunk` splits files into content-addressed chunks, compresses them with zstd, bundles chunks into immutable `.pack` files, and maintains `.idx` files for O(1) chunk lookup and range-read extraction.

---

## 1. Hashing & Compression

- **Hash algorithm:** `BLAKE3-256` (`github.com/zeebo/blake3`), represented as 64-character lowercase hex strings in JSON/keys and raw `[32]byte` internally.
- **Chunk ID:** BLAKE3-256 of the **uncompressed** chunk bytes.
- **File digest:** BLAKE3-256 over the ordered chunk digests (a one-level Merkle root). Chunk digests already cover every byte, so a second pass over the file would double the CPU cost for no extra integrity.
  - Because the chunk ID hashes raw plaintext, deduplication is independent of compression level or encoder version.
- **Compression:** `zstd` (`github.com/klauspost/compress/zstd`, default level `SpeedDefault`).
  - If compressed size >= uncompressed size (e.g., already-compressed PNG/MP4/Parquet pages), store the chunk **uncompressed** (`CompressionNone = 0`) rather than wasting CPU and bytes; otherwise store `CompressionZstd = 1`.
  - Reuse a pooled `zstd.Encoder` / `zstd.Decoder` (`sync.Pool`) to avoid per-chunk allocations.

---

## 2. FastCDC Parameters

Default parameters (recorded in remote `config.json`):

| Parameter | Value |
|---|---|
| `algorithm` | `fastcdc` |
| `min_bytes` | `16384` (16 KiB) |
| `avg_bytes` | `262144` (256 KiB) |
| `max_bytes` | `1048576` (1 MiB) |

`config.json` is authoritative: clients read `chunker.algorithm`,
`min_bytes`, `avg_bytes`, and `max_bytes` on open and use them for every local
scan (including `furl import git`). Unknown algorithms and clearly invalid
bounds fail closed; a missing `chunker` block or zero fields fall back to these
defaults. Keep a repository's chunker parameters fixed — changing FastCDC
boundaries later reduces cross-history dedup against existing chunks.
`config.json` is created once at init via `PutIfAbsent`.

Use `github.com/jotfs/fastcdc-go` (or an internal ~80-line FastCDC implementation with unit tests verifying boundary stability after prefix insertion).

### File Chunking API

```go
type ChunkRef struct {
    Hash [32]byte // BLAKE3 of uncompressed bytes
    Size uint32   // uncompressed byte length
}

// ChunkReader streams r through FastCDC, invokes fn for each chunk,
// and returns the full-file BLAKE3 hash and total uncompressed size.
// Note: empty files (0 bytes) produce 0 chunks and the BLAKE3 hash of "".
func ChunkReader(r io.Reader, opts Options, fn func(hash [32]byte, raw []byte) error) (fileHash [32]byte, totalSize int64, err error)
```

---

## 3. `.pack` Binary Format (`chunks/packs/<pack_hash>.pack`)

A `.pack` file bundles one or more chunks into a single immutable object targeting **8 MiB** (flush once buffered pack bytes ≥ 8 MiB; single chunks are always accepted even if they push a pack slightly over 8 MiB, up to ~16 MiB). The target is a local client setting (`repo.json` `perf.pack_target_bytes`, 256 KiB–16 MiB); it never changes the pack format or existing packs.

The pack's filename `<pack_hash>` is the lowercase hex **BLAKE3-256 of the entire `.pack` file** (header + payloads + footer + trailer).

### Exact Byte Layout (all integers little-endian)

```text
+-------------------------------------------------------+
| Header (12 bytes)                                     |
|   Magic:   "FURLPACK" (8 bytes)                       |
|   Version: uint16 = 2 (2 bytes)                       |
|   Flags:   uint16 = 0 (2 bytes)                       |
+-------------------------------------------------------+
| Chunk 0 payload (stored_len_0 bytes, raw or zstd)     |
| Chunk 1 payload (stored_len_1 bytes, raw or zstd)     |
| ...                                                   |
| Chunk N-1 payload                                     |
+-------------------------------------------------------+
| Footer (footer_len bytes, canonical binary FURLCPFT)  |
|   PackEntry records sorted by chunk hash (see below)  |
+-------------------------------------------------------+
| Trailer (12 bytes)                                    |
|   footer_len: uint32 (4 bytes)                        |
|   Magic:      "KCAPLRUF" (8 bytes, reversed header)   |
+-------------------------------------------------------+
```

### Footer Binary Layout (v2, `FURLCPFT`)

Pack footers are canonical little-endian binary (no zstd framing; sealed with
`DomainChunk`/`"pack-footer"` when the repository has a cipher). Exact decoder:
`pkg/chunk/codec.go`.

```text
offset size  field
0      8     magic "FURLCPFT"
8      4     format version (u32 = PackFooterVersion = 2)
12     4     reserved (must be zero)
16     4     entry_count (u32, must be > 0 in a valid pack)
20     ...   entry_count records sorted by chunk hash ascending
             (strictly increasing; duplicates rejected):
               hash-string hash   (u8 tag: 0 empty, 1 = 32 raw digest
                                   bytes, 2 = u32 len + UTF-8 string)
               uvarint offset
               uvarint stored_len
               uvarint raw_len
               u8 compression (0 raw, 1 zstd)
```

- `offset` is the byte offset from byte 0 of the `.pack` file (the first chunk always starts at offset `12`).
- `compression`: `0` = raw (uncompressed), `1` = zstd.
- Decoders validate magic/version/reserved bytes, counts against remaining input, UTF-8, canonical hash-string tags, strictly increasing hashes, and trailing bytes; `ReadPackFooter` additionally rejects entries outside the pack payload (`offset < 12` or `offset+stored_len > payloadEnd`).
- **Deduplication within a pack:** `PackWriter` tracks hashes already written into the current open pack so duplicate chunks within the same push are written only once.
- **Integrity verification on read:** `ReadChunk` MUST verify that `blake3(decompressed_bytes) == expected_hash` and `len(decompressed_bytes) == raw_len`, returning `ErrCorruptChunk` on any mismatch.
- **Index rebuildability:** Because the footer is self-describing and fixed-size trailer sits at the last 12 bytes, `ReadPackFooter(store, packKey, packSize)` can reconstruct any pack's entries via 2 small `GetRange` calls even if `chunks/indexes/` is lost.

---

## 4. `.idx` Format (`chunks/indexes/<idx_hash>.idx`)

When a push finishes uploading one or more `.pack` files, it writes **one** immutable index object `chunks/indexes/<idx_hash>.idx`: **zstd-compressed canonical binary** (`FURLCHIX` v2; `<idx_hash>` is BLAKE3-256 of the compressed `.idx` bytes). Compacted multi-pack indexes (`c-<hash>.idx`) use the same format with multiple pack records. The wire payload is sealed with `DomainMeta`/`"index"` when the repository has a cipher.

```text
offset size  field
0      8     magic "FURLCHIX"
8      4     format version (u32 = IndexVersion = 2)
12     4     flags (must be zero)
16     4     pack_count (u32)
20     4     reserved (must be zero)
24     ...   pack_count pack records:
               hash-string pack_hash
               u64 pack_size (int64)
               u32 chunk_count
               chunk_count records sorted by chunk hash ascending
               (same entry record layout as the pack footer above)
```

Decoding validates magic/version/flags/reserved, bounded counts, UTF-8, canonical
hash-string tags, strictly increasing chunk hashes per pack, compression ids,
pack bounds (when `pack_size > 0`), and trailing bytes. Encoding is
deterministic: entries are sorted by hash per pack without mutating the caller's
slice, so compacted index keys are stable. v1 zstd-JSON indexes are rejected
(clean-start format bump; no legacy shim).

### Lookup & Download Flow

1. Client lists `chunks/indexes/`, downloads any `.idx` key not yet recorded in local `ingested.json`, and inserts all chunk locations into the local binary pack index (`pack/index.snap` + `.log`).
2. To fetch a set of needed chunks (e.g., for `pull`, `fetch`, or `diff`):
   - Resolve each `chunk_hash` → `(pack_hash, offset, stored_len, raw_len, compression)` from the local binary pack index.
   - **Coalesce adjacent ranges** within the same pack if gap ≤ 64 KiB and merged range ≤ 4 MiB (turns 16 small range GETs into 1 S3 GET). The materialization path uses a tighter 16 KiB gap (`materializeCoalesceGap`) for large sparse clone workloads, trading a few more range requests for roughly half the wasted bytes; `chunk.Coalesce` retains the 64 KiB default for other callers. Both gaps and the max range are local `repo.json` `perf` knobs.
   - Fetch ranges concurrently via bounded worker pool (`defaultConcurrency = 16`).
   - Decompress, verify BLAKE3 against `chunk_hash`, and write into the local chunk cache.

---

## 5. Acceptance Tests

1. **FastCDC shift resilience:** Generate 4 MiB pseudo-random bytes, chunk it, prepend 137 bytes, chunk again; assert ≥ 80% of chunk hashes are identical.
2. **Incompressible data fallback:** Pack random (incompressible) bytes; assert `compression == 0` and round-trip bytes match.
3. **Pack round-trip & corruption detection:** Write 50 mixed chunks into a pack, read each via `GetRange`, flip 1 byte in stored payload, assert `ErrCorruptChunk`.
4. **Footer recovery:** Read footer directly from the trailing bytes of a `.pack` and verify it matches all written `PackEntry` records.
5. **Empty file handling:** Chunking `bytes.NewReader(nil)` yields 0 chunks and `blake3("")`.
6. **Binary index/footer v2:** `TestChunkIndexBinaryRoundTrip`, `TestChunkIndexBinaryCanonicalDeterministic`, `TestChunkPackFooterBinaryRoundTrip`, `TestDecodeChunkIndexBinaryRejectsCorrupt`, `TestDecodeChunkIndexBinaryRejectsSemanticCorruption`, and `TestChunkPackFooterBinaryRejectsCorrupt` cover canonical ordering, bounded decoding, corrupt magic/version/flags/counts/UTF-8/trailing bytes, pack-bound rejection, and legacy JSON rejection. `FuzzDecodeChunkIndex` and `FuzzDecodeChunkPackFooter` fuzz both decoders.
