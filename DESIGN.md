# furl — Architecture & Design Overview

**`furl`** is a single-binary, zero-server, content-addressed version control and workspace snapshot engine written in Go (zero CGo). It runs directly on S3-compatible object storage (or a local directory), handles massive binary artifacts and small source files natively, unifies branches with parallel workspaces, supports first-class sparse views, and provides a pluggable semantic diff engine.

---

## 1. Motivation & Core Principles

Traditional Git works well for small text trees behind a stateful server, and breaks down on mixed workspaces containing code, notebooks, multi-GB Parquet/CSV datasets, SQLite/DuckDB databases, model weights, and generated plots. Existing workarounds bolt separate tools onto Git (LFS, DVC) or require running dedicated database-backed servers (lakeFS, Oxen server).

`furl` targets **ML/data scientists** and **AI agent harnesses** first:

1. **Zero servers, zero remote databases.** A remote repository is just an S3 prefix (or local directory). Concurrency safety comes from immutable content-addressed objects plus S3 conditional writes (`If-None-Match` / `If-Match`).
2. **Massive blobs and tiny files are both first-class.** FastCDC content-defined chunking deduplicates large files; 8 MiB immutable pack blobs avoid small-file S3 PUT/GET explosion.
3. **No staging area.** `furl commit` captures the working tree directly.
4. **Unified branches and parallel workspaces.** `furl branch new` materializes parallel branches in sibling worktree directories using OS copy-on-write reflinks and a shared local chunk cache.
5. **First-class sparse views.** Versioned `.furl/views/*.view` include files let laptops, CI jobs, GPU boxes, and agents hydrate only the slices they need (`fetch` / `evict`) without ever accidentally deleting unmaterialized files.
6. **One pluggable diff contract.** Built-in Go adapters and external `furl-diff-*` executables emit one structured `v1` JSON schema that drives terminal output, `--json` (for agents), and an embedded `--web` visual viewer.

---

## 2. Subsystem Specifications

Each subsystem has a focused specification document that serves as the single source of truth for wire formats, schemas, invariants, and acceptance tests:

| Doc | Package | Scope |
|---|---|---|
| [`docs/01-store.md`](docs/01-store.md) | `pkg/store` | Key namespace, `Store` interface, error sentinels, ETag normalization, `localfs` atomic CAS, `s3` conditional writes |
| [`docs/02-chunks-and-packs.md`](docs/02-chunks-and-packs.md) | `pkg/chunk` | FastCDC params, BLAKE3, zstd/raw selection, exact `.pack` binary format + footer, `.idx` codec, coalesced parallel range reads |
| [`docs/03-manifest-and-snapshots.md`](docs/03-manifest-and-snapshots.md) | `pkg/manifest` | Canonical binary encoding, path/mode/symlink/`.furlignore` rules, Prolly manifest tree split & fast diff, `Commit` & `Ref` schemas, `FURLCMIT` commit records |
| [`docs/04-workspace-and-state.md`](docs/04-workspace-and-state.md) | `internal/workspace` | Primary `.furl/` vs worktree `checkout.json`, strictly local SQLite DDL (WAL + `busy_timeout`), stat cache, LRU cache, CoW reflinks |
| [`docs/05-views-and-sparse.md`](docs/05-views-and-sparse.md) | `pkg/view` | `.furl/views/*.view` grammar, `@include` composition, glob matcher, `fetch`/`evict`, sparse-snapshot carry-forward & collision guard |
| [`docs/06-diff-protocol.md`](docs/06-diff-protocol.md) | `pkg/diff` | Adapter resolution, external `furl-diff-*` CLI contract, `v1` JSON schema, 5 section kinds, built-in Go adapters, term/`--json`/`--web` renderers |

For step-by-step implementation order and agent rules, see [`ROADMAP.md`](ROADMAP.md) and [`AGENTS.md`](AGENTS.md).

---

## 3. High-Level Data Flow

```text
Working Dir(s) ──(local stat cache + FastCDC + zstd)──► .pack + .idx ──(PutIfAbsent)──► S3 / LocalFS
     ▲                                                                                 │
     │ CoW reflinks + shared LRU cache                          Prolly manifest + Ref CAS
     └────────────────────(coalesced GetRange)─────────────────────────────────────────┘
```

### CLI Surface

```text
furl init [remote] [--encrypt] [--recipient <age|ssh|.pub>]
furl clone <remote> [dir] [--view <name>] [--only <glob,...>] [--all-paths] [--depth N] [--all-refs] [--metadata-only]
furl push
furl pull

furl status [--json]
furl commit <msg> [paths...] [-k key=val ...]
furl diff [a] [b] [paths...] [--stat] [--json] [--web]
furl log [-n 20] [--json]
furl merge <ref> [-m msg] [--dry-run] [--to <branch>] [--json]
furl merge --resolve <paths...> [-r] [--to <branch>] [--json]
furl merge --abort [-y] [--to <branch>] [--json]

furl ls [prefix] [--ref <ref>] [--json]
furl tree [prefix] [--ref <ref>] [--depth N]
furl fetch [paths...] [--view <name>] [--all-paths]
furl fetch [paths...] [--ref <ref>...] [--all-refs] [--depth N] [--metadata-only]
furl evict <path|glob> [--force]
furl rm <path|glob> [--force]

furl check [--deep] [--remote] [--json]
furl clean [--cache | --remote] [--older-than 24h] [--dry-run] [--json]
furl key [gen | add <pub|file> | ls | rm <id|label>]
furl watch [--since <id>] [--cursor <file>] [--interval 5s] [--once] [--json]

furl branch [--json] [--no-dirty]
furl branch create <name> [--from <ref>]
furl branch new <name> [--from <ref>] [--view <name>] [--only <glob,...>] [--all-paths]
furl branch cd [name] [-n <new>] [--view <name>] [--only <glob,...>] [--all-paths]
furl branch switch <ref> [--drop [--force]] [-y] [--view <name>] [--only <glob,...>] [--all-paths]
furl branch drop <name> [--force] [-y]
furl branch delete <name> [--force] [-y]
furl branch rm <name> [-D | --delete-branch] [--force]   # legacy alias for drop/delete
furl cd [name] [-n <new>] [--view <name>] [--only <glob,...>] [--all-paths]
furl shell-init <zsh|bash|fish>
```

---

## 4. Explicit Non-Goals for v0

- **Line-level/binary merging:** v0 supports fast-forward pulls, clean non-overlapping file merges, and full-file conflict resolution in the working tree (`furl merge --resolve <paths...>`); there is no conflict-marker or line-hunk merge engine.
- **FUSE / virtual filesystem mounts:** Named views + `fetch`/`evict` + fast parallel range downloads cover 90% of use cases without OS-specific kernel/macFUSE friction.
- **Bundled secret management / IAM:** Secrets have opposite lifecycles from immutable history (rotation/revocation vs. reproducibility) and compose better as a separate layer (e.g., SOPS/age). Optional restic-style repo-wide chunk encryption is reserved via `"encryption": null` in `config.json`.
- **Distributed lockless GC:** Deferred post-v0 using a 24-hour grace-window `prune` rule.

---

## 5. Implementation Notes (current prototype)

These are the deliberate choices the first implementation made where the spec left room. Each is a candidate for the post-spike follow-ups in `ROADMAP.md`.

- **Views are read from the shared repo root.** `.furl/views/<name>.view` and `.furl/diff.toml` live in the primary checkout and every worktree resolves them there, so a team shares one definition. Worktree checkouts therefore contain only `.furl/checkout.json`.
- **Tracked-but-ignored config.** `.furl/views/**` and `.furl/diff.toml` are tracked; every other path under `.furl/` (state database, cache, local object store, work directory, repo/checkout metadata) is always ignored.
- **Sparse snapshots rebuild rather than reuse leaves.** Carry-forward is correct because unmaterialized entries are re-encoded into the new manifest; leaf-hash reuse is an optimization still to do.
- **Staging is verified, not assumed.** `status` fills the stat cache without writing packs, so `commit` re-reads a file whose chunks are not yet resolvable and `verifyStaged` refuses to write a commit referencing an unstored chunk.
- **One store, two tiers.** All writes land in `.furl/local-store`; reads fall through to the remote; `push` copies immutable objects then CAS-updates the remote ref. Refs are kept per tier explicitly, never through the read-through layer.
- **Flags and positionals are order-independent** in every command (`furl branch new exp-1 --view dev` and `furl branch new --view dev exp-1` both work), because the stdlib `flag` package stops at the first positional.
- **`furl diff` positional form is `[from] [to] [paths…]`.** With no arguments it compares `HEAD` to the working tree.
- **Diff images are served over `/assets/<id>` in `--web`** (never blocked `file://` URLs), and the scratch directory stays alive until the viewer exits.
- **The file digest is a Merkle root over chunk digests**, not a second hash of the file bytes: chunk digests already cover every byte, and a second BLAKE3 pass measured at ~2 GiB/s was pure overhead.
- **Remotes are scheme-dispatched.** `s3://` covers AWS, R2, MinIO, and RustFS; `gs://` is a separate native backend because the GCS S3-interop API has no conditional PUT. Both are validated by the same store contract, which runs against every provider through one environment variable (`FURL_TEST_STORE_URI`).
- **Atomic merge with conflict-only pending state.** `furl merge <ref>` computes the LCA (`base`). A clean merge applies incoming changes (or records manifest-level `PendingOverrides` outside a sparse view) and auto-commits a two-parent merge commit. A conflicted merge leaves conflict paths at ours without markers, writes clean `base/` and `theirs/` copies under `.furl/merge/<ref>/`, and persists `PendingMerge` (conflict list, ref, commit, base, applied paths) in `checkout.json` (state version 2; v1 rejected). While pending, other mutations in that checkout/branch are refused; `furl merge --resolve <paths|globs>` accepts current disk bytes and auto-commits the last conflict, and `furl merge --abort` rolls merge-touched paths back to pre-merge HEAD. There is no staging area and no `--continue`; `furl cat --from <ref> --out <file>` and `furl restore --from <ref>` are the selective copy tools.
- **1 branch = at most 1 checkout directory; worktrees are immutable-bound.** `furl branch new` creates an immutable worktree tied to one branch. Only the primary checkout can `furl branch switch`; switching to a raw commit hash enters detached state (`push` refused until `furl branch create <name>` + `furl branch switch <name>`). A branch open in a worktree is refused unless `switch --drop` removes that clean worktree (keeping the ref); `--force` requires `--drop` and only discards the target worktree’s changes.
- **Maintainer default view.** When `.furl/views/default.view` exists, `clone`, `branch new`, and `cd` (for a newly checked-out branch) automatically select it unless `--view`, `--only`, or `--all-paths` is passed.
- **Shell-integrated `furl cd`.** `furl cd [branch]` (alias for `furl branch cd`) resolves or lazily materializes the branch checkout (fetching from remote if needed, or creating a new branch with `-n`) and prints its path; `eval "$(furl shell-init zsh)"` wraps both `furl cd` and `furl branch cd` so they change the parent shell's working directory directly.
