# furl — Implementation Roadmap

Status of the spike. All nine steps are implemented and covered by tests; the S3 conformance suite is present but only runs when an endpoint is supplied.

| Step | Scope | Status |
|---|---|---|
| 1 | Go module, `mise.toml`, CLI skeleton, `.gitignore` | ✅ |
| 2 | `Store` interface + `localfs` CAS backend + contract tests | ✅ |
| 3 | FastCDC, `.pack` format, `.idx` codec | ✅ |
| 4 | 2-level Prolly manifest, snapshots, refs, `.furlignore` | ✅ |
| 5 | Local SQLite state, LRU chunk cache, CoW reflinks | ✅ |
| 6 | Named views and sparse-snapshot engine | ✅ |
| 7 | Local orchestration + all local CLI commands | ✅ |
| 8 | S3 backend, `clone` / `push` / `pull` | ✅ (S3 contract gated on `FURL_TEST_S3_URI`) |
| 9 | Pluggable diff engine, built-in adapters, renderers | ✅ |

## Step detail

1. **Module** — `go.mod`, `mise.toml` (Go 1.27.3), `cmd/furl`, zero CGo.
2. **Store** — `pkg/store`: `Store`, sentinel errors, key/ref validation, atomic `localfs` writes with a global lock, `RunStoreContractTests` (including a 16-goroutine CAS race), and an S3 backend with `If-None-Match` / `If-Match` plus `ProbeConditionalWrites`.
3. **Chunks** — `pkg/chunk`: gear-hash FastCDC, BLAKE3, zstd-or-raw selection, `"FURLPACK"`/`"KCAPLRUF"` pack framing with a self-describing footer, corruption detection on read, and `.idx` encoding with range coalescing.
4. **Manifest** — `pkg/manifest`: canonical binary, inline fast path (≤ 2048 entries), content-defined leaf splitting, leaf-skipping diff, prefix pruning, snapshot/ref/ancestry helpers, and ignore rules.
5. **Workspace** — `internal/workspace`: primary vs worktree `.furl/` layout, SQLite DDL with WAL and `busy_timeout`, stat cache, bounded LRU cache, and platform reflink implementations.
6. **Views** — `pkg/view` + `internal/glob`: `.view` parsing, `@include` with cycle detection, last-match-wins matching, and spec expansion/shrinking.
7. **Local repo** — `pkg/repo`: scan/status/commit, sparse carry-forward, collision guard, branch/worktree/switch/drop, fetch/evict, log/tree.
8. **Remote** — `pkg/repo/sync.go`: clone, push (object copy + CAS ref), pull (fast-forward only).
9. **Diff** — `pkg/diff`: adapter resolution, plugin execution with binary fallback, `v1` schema, six built-in adapters, and terminal/JSON/web renderers.

## Post-spike follow-ups

- **Sparse carry-forward efficiency:** correctness is guaranteed by rebuilding the manifest from carried-forward entries; add Prolly leaf reuse so unmaterialized pages are carried by hash instead of re-encoded.
- **Garbage collection:** implement `furl prune` with the 24-hour grace window described in `DESIGN.md`.
- **Row-level SQLite sampling:** current diff compares schemas and row counts; add bounded keyed row deltas.
- **Web viewer assets:** `--web` currently links generated diff images via `file://`; serve them from the local server instead.
- **Plugin configuration:** surface per-adapter timeouts and a `furl-diff-*` allowlist in `.furl/diff.toml`.
- **3-way text merge** and explicit conflict resolution.
- **Optional restic-style repo encryption** slotted into `config.json`'s `"encryption"` field.
- **S3 CI lane:** the suite already starts RustFS in Docker; add it to CI with the image pre-pulled.

## Hub & Store Follow-ups (see [`docs/07-hub-and-store-boundary.md`](docs/07-hub-and-store-boundary.md))

- **DONE — Encrypted repo UX & guards on Hub:** detect client-side encrypted repos (`config.json` `"encryption"`), flag them in Hub UI/API (`encrypted` on repo/finder APIs, notices in repo/blob/PR views), and explain why server-side operations (web browsing, PR diffs, 3-way web merge, ancestry/signature inspection) are disabled on a zero-knowledge Hub while CLI `push`/`pull`/`clone` still work; raw downloads return 403, PR merges are blocked, and protected-branch ancestry/signature checks fail closed with explicit messages. Future follow-on: an **on-prem Hub trusted-key-holder mode** (org-managed recipient/KMS key) so encrypted repos can opt into full server-side PR diffs and merges.
- **DONE — furl.sh website docs & marketing audit:** reviewed/updated the curated site docs and marketing page in private `furl-hub` against v0.7.0 CLI behavior (auto-commit merge + `--resolve`/`--abort`, worktree branch create/new/switch/drop/delete, `--all-paths`, clone/fetch history flags, packed tags, read-only BYOBS, zero-knowledge encrypted repos on Hub), fixed stale Hub UI CLI hints, and refreshed hero/README perf claims from fresh Apple M4 Max measurements (warm 32k status ~0.04s). Private GTM/Hub planning docs moved into `furl-hub/docs/` (audit in `furl-hub` PR #15).
- **Research — Small-object presign round-trip latency:** evaluate batch presigning (`POST /objects/sign-batch`) vs. inlining small immutable metadata objects (`< 64 KiB` snapshots/manifests/indexes) inside `pkg/store/hub.go` + `furl-hub` (keeping large packs direct-to-blob and `pkg/repo` unchanged).
