# Agent Instructions for `furl`

Single-binary, zero-CGo Go version control and workspace snapshot engine backed directly by object storage (`s3://`, `r2://`, `gs://`, `file://`). Read [`DESIGN.md`](DESIGN.md) for the overall architecture and [`docs/`](docs/) for wire/storage contracts.

## How to Work Through This Repo

1. **Follow [`ROADMAP.md`](ROADMAP.md) sequentially.** Do not jump ahead to later steps before the current step's acceptance tests pass.
2. **Read the linked spec doc in `docs/` before writing any package.** Treat the exact byte layouts, JSON field names, cache file formats, and error sentinels in `docs/` as binding contracts—do not invent alternative formats or field names.
3. **Keep packages decoupled:**
   - `pkg/store` has zero imports from other `internal/` packages.
   - `pkg/chunk`, `pkg/manifest`, `pkg/view`, and `internal/workspace` do not import `pkg/repo` or `cmd/furl`.
   - `pkg/diff` talks only to materialized file paths, `pkg/manifest`, and a minimal chunk/file fetcher interface.

## Go Toolchain & Dependency Rules

- **Go version:** `1.27.3` (via `mise.toml`; run via `mise exec -- go ...`).
- **Zero CGo:** Every build and test MUST succeed with `CGO_ENABLED=0`. Never add CGo dependencies (e.g., never use `mattn/go-sqlite3`).
- **Approved external dependencies only:**
  - `github.com/aws/aws-sdk-go-v2` (+ `config`, `service/s3`, `aws`) — **never AWS SDK v1**
  - `github.com/klauspost/compress` (zstd)
  - `github.com/zeebo/blake3`
  - `github.com/jotfs/fastcdc-go` (or internal FastCDC implementation)
  - `modernc.org/sqlite` (SQLite diff adapter only — never for local state caches)
  - `github.com/parquet-go/parquet-go`
  - `golang.org/x/sys` (for APFS `Clonefile` / Linux `FICLONE` reflinks)
  - `golang.org/x/sync` (`errgroup` for bounded concurrency)
  - Small pure-Go TOML parser (e.g., `github.com/BurntSushi/toml`) when implementing Step 9 `.furl/diff.toml`
- Do not pull in heavy CLI frameworks if stdlib `flag` + a clean subcommand router keeps `cmd/furl` small and dependency-light.

## Invariants Never to Violate

- **No mutable remote state:** `.furl/state/` (JSON metadata documents, binary stat/pack snapshots + framed logs, and the advisory `dirwalk.bin` directory-listing cache) and `.furl/cache/` are strictly local and rebuildable; never upload them to `Store`.
- **Canonical binary object formats:** manifests (`FURLMFMT`), directory sidecars (`FURLDIRM`), leaf accelerators (`FURLLOCA`), chunk-list recipes (`FURLRCPE`), file-content records (`FURLFLST`), commit records (`FURLCMIT`), commit-log chunks (`FURLLGCH`), history indexes (`FURLHIDX`), chunk indexes (`FURLCHIX`), and chunk pack footers (`FURLCPFT`) are deterministic little-endian binary with explicit magic + u32 version, u32-length-prefixed UTF-8 strings / hash-string tags, and bounded decoders (`pkg/manifest/codec.go` + `commit_codec.go` + `filecontent.go`, `pkg/history/index_codec.go`, `pkg/chunk/codec.go` are the layout references; `docs/02`, `docs/03`, `docs/11`, `docs/12`, `docs/13`, `docs/15`, `docs/16` are the contracts). File-content records (`FURLFLST` v1, logical key `files/<fileHash>.flc`, history kind `filecontent`, index kind code 6 in `FURLHIDX` v5, AAD `file:<fileHash>`, stored uncompressed) are required core metadata (not rebuildable accelerators): the key is the derived file Merkle root (`BLAKE3(concat 32-byte chunk digests)`), the decoded chunk list is verified against it on read, repeated chunks are valid, and writers persist records before the referencing manifest/commit while skipping unchanged parent hashes; resolution stays explicit (`ResolveEntryChunksSealed`) until slice 5 drops inline chunks. Commit records (`FURLCMIT` v1) are pure content with no embedded ancestor hints and hash/sign their canonical binary bytes (AAD `commit:<hash>`, SSHSIG namespace `furl-commit`, schema `CommitVersion = 1` validated by encoder/decoder, logical key `commits/<hash>` with no `.json` suffix); commit-log pages store compact summaries (no `meta`, JSON view embeds `commit`) and build pages by walking first-parent `Parents` until the commit-graph accelerator in `docs/16` exists. Refs stay JSON with `commit` field (`Ref.Commit`; legacy `"snapshot"` refs rejected), tag maps and events stay JSON, and CLI/Hub JSON views for commits use explicit `EncodeCommitJSON`. No legacy JSON↔binary shims—format changes bump magic/version; clean-start buckets only (legacy `FURLSNPS` v2 commit records, legacy `commits/<hash>.json` keys, old `snapshot:<hash>` AAD, old `furl-snapshot` SSHSIG namespace, `FURLHIDX` v4 and older indexes, and `.furl/checkout.json` v1 state are rejected).
- **Binary decoder hygiene:** validate magic/version/reserved bytes, every count against remaining bytes before allocating, UTF-8, trailing bytes, and entry paths; return zero-copy string/slice views only when the caller owns an immutable buffer (public `Decode`/`DecodeCommit`/`DecodeCommitLogChunk` clone input), and add a fuzz target for every new decoder (`FuzzDecodeIndexBinary`, `FuzzDecodeChunkIndex`, `FuzzDecodeChunkPackFooter`, `FuzzDecodeCommitBinary`, `FuzzDecodeCommitLogChunkBinary`, `FuzzDecodeFileContentBinary`, `FuzzDecodeRecipeBinary`). Keep chunk string slices cap-limited (`[:n:n]`).
- **State-cache locking:** Every `internal/workspace.DB` operation takes an in-process `RWMutex` plus an advisory `flock` on `.furl/locks/state.lock` (shared for reads, exclusive for writes, 5s timeout). Writers use temp+rename snapshots or CRC-framed append logs; readers tolerate partial log tails, and missing/corrupt/legacy snapshots read as empty (a snapshot magic/version mismatch also discards its adjacent unversioned log). State-cache writes skip fsync (advisory); canonical pack/index/manifest/snapshot/ref/checkout writes keep fsync.
- **No mutable hardlinks:** Use OS CoW reflinks (`clonefile` / `FICLONE`) with buffered copy fallback—never `os.Link` for writable checkout files.
- **Sparse-snapshot safety:** Files absent on disk outside a checkout's materialized view are carried forward untouched from the parent manifest—never treated as deletions.
- **Hub / Store / CLI boundary:** `pkg/repo` talks only to `store.Store` (never a second Hub-only VCS protocol), `pkg/store/hub.go` owns the presigned data-plane vs. ref control-plane split, and `furl-hub` (hosted separately in `github.com/lobsterco/furl-hub`) imports `pkg/manifest`, `pkg/chunk`, `pkg/diff`, `pkg/store`, and `pkg/crypto` instead of re-implementing VCS logic. See [`docs/07-hub-and-store-boundary.md`](docs/07-hub-and-store-boundary.md).
- **Zero secrets committed:** Never commit AWS credentials, bucket names with private data, or API keys.

## Required Checks

From the repository root:

```sh
CGO_ENABLED=0 mise exec -- go build ./cmd/furl
CGO_ENABLED=0 mise exec -- go vet ./...
CGO_ENABLED=0 mise exec -- go test -race -count=1 ./...
gofmt -l .                                  # must print nothing
```

## Traps discovered while building this

- **Object-store calls are RTTs, not local reads.** Treat every `Get`/`GetRange`/`List`/`ListAfter` as ~50–100 ms on R2/S3/GCS when designing or reviewing cold paths; count dependent round-trip **waves**, not just bytes/allocations. Parallelize independent storage calls (e.g. `history.Store` index-prefix discovery and tombstone/index listings) and avoid per-document/per-key serial discovery. Local `LocalFS`/in-memory benchmarks and tests hide serialization: cover new cold storage calls with latency/barrier tests (see `pkg/history` barrier tests and Hub `storageLatencyStore`).

- **S3 answers `If-Match` on a missing key with 404, not 412.** RustFS and AWS both do. The S3 backend normalizes that to `ErrPreconditionFailed` so it matches the local backend; without it, two backends disagree about the same operation. `ErrNoBucket` is split out from `ErrNotFound` for the same reason — a 404 alone cannot tell you which one happened.
- **GCS cannot be reached through its S3-interop API.** That endpoint does not honour `If-Match`/`If-None-Match` on `PUT`; GCS uses `ifGenerationMatch`. Forcing GCS through the S3 backend would silently break ref updates, so `gs://` is a native backend that maps create-once to `DoesNotExist`, CAS to `GenerationMatch`, and uses the object **generation** as the ETag. Never "simplify" it onto the S3 client.
- **Put cleanup on test teardown, not inline.** `storetest.Cleanup` registers a `t.Cleanup`; calling it inline at the start of a test deletes nothing and leaks objects into a real bucket.
- **A listening port is not readiness.** RustFS opens its port while still initialising and answers 503 for a short window. Tests poll a signed `ListBuckets`, not a TCP connect.
- **`init` must be atomic.** A failure after `.furl/` is created (a missing bucket, an unreachable endpoint) used to leave a half-initialised repo that blocked every retry with "already a furl repository". `Init` now removes the directory it created on any error.
- **furl never creates buckets.** A typo in a bucket name should fail loudly, not silently provision a bucket. Use `scripts/s3mkbucket` or the emulator script.
- **Always re-verify `IsAncestor` on every `Push` CAS retry.** Re-reading the new remote ETag after `ErrPreconditionFailed` without re-checking ancestry lets a losing racer silently overwrite the winner's commit.
- **`ViewSpec.Shrink` must preserve `Full=true` and record chronological `Rules`.** Clearing `Full` on `evict data/**` unmaterializes the rest of the repo; ordered `Rules` (`pattern` / `!pattern`) ensure `evict` followed by `fetch` (and vice versa) follow last-action-wins.
- **Unmaterialized incoming changes need `PendingOverrides`.** When a sparse checkout runs `furl merge <ref>`, paths outside the active view are recorded in `checkout.json`'s `pending_overrides` so the merge/commit preserves the incoming update with zero downloads instead of reverting it to local `HEAD`. Conflict merges hold `PendingMerge` in `checkout.json`; other mutations are locked until `furl merge --resolve <paths...>` (which auto-commits the last conflict) or `furl merge --abort`.
- **Materialization must handle file↔directory transitions and coalesce range reads.** Process deletions (and prune empty parents) before writes, clear colliding ancestors/dirs before creating files, and prefetch chunks via `chunk.Coalesce` + `errgroup` (skipping per-file `fsync` on working-tree files).
- **Clean merges must apply incoming deletions before incoming writes too.** `furl merge` applies plain incoming changes into the working tree; if an added file `a` is written before `a/b.txt` is deleted, `removeFileAndEmptyParents` prunes the just-written `a` as an empty parent and the auto-commit silently loses it. Mirror `applyCommit`'s deletions-first ordering.
- **CLI cancellation flows through `commandContext()`.** `main` owns one SIGINT/SIGTERM root context (first signal graceful exit 130/143 with “press Ctrl-C again”; second signal immediate); command handlers must use `commandContext()` rather than `context.Background()`, and materialization loops must check `ctx` per chunk so partial fresh/temp files are removed on cancellation.
- **Worktrees are immutable-bound and created atomically.** `branch new`/`EnsureCheckout` must claim the branch ref (create-once) before building in a temp sibling directory and renaming into `.furl/work/<name>`; never `RemoveAll` a shared target on failure. Only the primary checkout may `branch switch`, and `drop`/`delete` must never remove the current checkout or delete a ref still open in another checkout. Per-branch locks under `.furl/locks/` serialize create/new, EnsureCheckout, switch, drop, and delete across processes.
- **Never prune `.furl` during directory walks.** `.furl/views/**` and `.furl/diff.toml` are tracked inside `.furl/` while runtime subdirectories (`cache`, `local-store`, `state`, `work`, `bring`, `merge`, `locks`) are pruned explicitly. `Ignore.MayPrune(".furl")` must always return `false`.
- **Never mutate the local ref before checking ancestry in `Pull`.** Check `IsAncestor` first so a diverged `pull` leaves the local ref intact and directs the user to `furl merge remote/<branch>`.
- **A stat cache is not a store.** `furl status` records chunk hashes without writing pack bytes. If `commit` trusts that cache blindly it produces a manifest pointing at chunks that do not exist. `commit` re-reads such files and `verifyStaged` refuses to write an incomplete snapshot. Keep both. Stat-cache and dirwalk validation include ctime (not dev) so a same-size rewrite with a restored mtime still misses.
- **`flag` stops at the first positional.** Every command uses `parseArgs` so `furl branch new exp-1 --view dev` and `furl branch new --view dev exp-1` behave the same. Do not reintroduce a bare `fs.Parse(args)` in a command that takes positionals.
- **Never hardlink workspace files.** Reflinks (`clonefile`, `FICLONE`) are copy-on-write and safe to mutate; hardlinks share an inode and would let one worktree corrupt another.
- **Unmaterialized is not deleted.** Outside a checkout's view, a missing file is carried forward from the parent manifest. Only paths inside the view participate in delete detection.
- **Refs are per tier.** Local refs live in `.furl/local-store`; remote refs live in the remote. `push` copies objects first, then CAS-updates the remote ref. Do not route refs through the read-through layer.
- **Anchor enclosing Git ignores on `RepoRoot`, not `CheckoutDir`.** Worktree checkouts live at `<repoRoot>/.furl/work/<branch>`; computing `relToGit` from `CheckoutDir` makes `.furl/` in `.git/info/exclude` ignore every file in the worktree.
- **Verify source stat + `FileHash` before CoW-reflinking into a new worktree.** Blindly reflinking from the parent checkout leaks uncommitted dirty files into a fresh branch.
- **Keep `repo.Open()` zero-network.** Sync only local indexes on open (`SyncLocalIndexes`) and lazily sync remote indexes on chunk miss so `status`/`ls`/`tree`/`log` stay fast and work offline.
