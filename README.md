# furl

**Zero-server, object-storage-native version control for code, datasets, and AI workspaces.**

`furl` is a single static Go binary (`CGO_ENABLED=0`) that stores versioned repositories directly in **S3, Cloudflare R2, Google Cloud Storage, or a local directory** — no Git server, no LFS sidecar, no DVC metadata glue, and no remote database.

**[furl.sh](https://furl.sh)** · **[hub.furl.sh](https://hub.furl.sh)** · **[Docs](https://furl.sh/docs)**

---

## Why furl

- **Direct to object storage:** Content-defined chunking (FastCDC), BLAKE3-256 digests, zstd compression, 8 MiB immutable packs, 2-level Prolly manifests, and atomic compare-and-swap refs (`If-None-Match` / `If-Match` on S3/R2, `ifGenerationMatch` on GCS).
- **Fast on massive repos & huge blobs:** Parallel multi-core scanning, CoW reflink worktrees (`clonefile` / `FICLONE`), and 99%+ deduplication on multi-GB binary appends.
- **First-class sparse views:** Versioned `.furl/views/*.view` files (with auto-applied `default.view`), directory-scoped `ls` / `tree` with `[local]` / `[remote]` / `[mixed]` tags, `fetch` / `evict` hydration, and zero-download remote `rm`.
- **Simple daily workflow:** No staging area, no `<<<<<<<` conflict markers (clean 3-way `merge` auto-commits; conflicts leave full-file base/theirs copies and resolve via `furl merge --resolve`), hierarchical `.gitignore` + `.furlignore` (where `!` in `.furlignore` can track large files Git ignores), and `restore` / `cat --out` for dropping edits or cherry-picking files.
- **Zero-knowledge encryption & SSH commit signing:** Opt-in `age` + SSH envelope encryption (`XChaCha20-Poly1305` with AAD + keyed chunk IDs that preserve dedup) and OpenSSH `SSHSIG` commit signing via `ssh-agent`.
- **14 built-in semantic diff adapters:** `text`, `json`, `csv`/`tsv`, `ipynb`, `parquet`, `sqlite`, `safetensors`, `npy`/`npz`, `image`, `svg`, `audio`, `archive`, `pdf`, and `binary`, plus external `furl-diff-<ext>` plugins and terminal, `--json`, `--web`, and `--share` viewers.
- **Optional furl Hub collaboration:** [`hub.furl.sh`](https://hub.furl.sh) adds managed zero-egress R2 or BYOBS hosting, semantic pull requests, and zero-signup `furl diff --share` links.

---

## Quick Install

```sh
curl -fsSL https://furl.sh/install.sh | sh
```

Or build from source with Go 1.27+ (or `mise`):

```sh
GOBIN="$HOME/.local/bin" CGO_ENABLED=0 go install github.com/lobsterco/furl/cmd/furl@latest
# or from a local checkout:
GOBIN="$HOME/.local/bin" CGO_ENABLED=0 mise exec -- go install ./cmd/furl
```

Keep an installed binary up to date with `furl update` (or `furl update --check`).

Optional shell integration for `furl cd <branch>` (add to `~/.zshrc`, `~/.bashrc`, or Fish config):

```sh
eval "$(furl shell-init zsh)"   # or: bash, fish
```

Website: [https://furl.sh](https://furl.sh) · Hub: [https://hub.furl.sh](https://hub.furl.sh)

---

## 5-Second Local Try

Zero cloud credentials required — try `furl` in a throwaway directory first:

```sh
mkdir furl-demo && cd furl-demo
echo 'hello furl' > notes.txt

furl init && furl commit "first snapshot"
echo 'second line' >> notes.txt

furl diff --web                       # instant visual semantic diff in your browser
furl branch new exp-1                 # Copy-on-Write branch directory from HEAD
```

---

## Quickstart

```sh
# Initialize in place (local-only, or backed by R2 / S3 / GCS)
furl init                                      # local only
furl init r2://my-bucket/project --encrypt     # Cloudflare R2 + age/SSH encryption
furl init gs://my-bucket/project               # Google Cloud Storage (native ADC)
furl init s3://my-bucket/project               # AWS S3

# Daily loop (no staging area; respects .gitignore + .furlignore)
furl status
furl diff                                      # semantic diff (--stat, --json, --web, --share)
furl commit "initial snapshot"                 # or: furl commit -S "signed" src/
furl restore path/to/file                      # discard local edit (or --from <ref>)
furl push && furl pull

# Parallel branches (CoW reflinks; 1 branch = at most 1 checkout directory)
furl branch new exp-1                          # create a CoW branch worktree from HEAD
furl cd --new exp-2                            # create & jump into it (-n shorthand)
furl branch create review && furl branch switch review   # root-only branch ref + switch
furl merge main                                # clean merges auto-commit; conflicts wait for --resolve
furl merge --resolve .                         # (only if conflicts) accept edited files, auto-commit

# Sparse workspaces & team security
furl ls                                        # immediate dir listing (-R for recursive)
furl tree --depth 2
furl fetch weights/model.safetensors           # materialize remote file locally
furl evict weights/model.safetensors           # drop local copy, keep in repo
furl key add ~/.ssh/id_ed25519.pub             # authorize a teammate (age or SSH key)
furl verify HEAD                               # verify SSHSIG commit signature
furl watch --json                              # poll watermarked push events
```

`furl` inherits your Git `user.name`, `user.email`, SSH `user.signingkey`, and global excludes automatically. Use `furl identity`, `furl ignore`, and `furl remote` for validated updates, and `furl settings` for a read-only dump of all effective settings.

---

## furl Hub (`hub.furl.sh`)

[`hub.furl.sh`](https://hub.furl.sh) is an optional collaboration control plane on top of raw buckets — `furl` stays fully standalone without it.

- **Managed R2, direct-to-blob:** Host on Hub-managed zero-egress Cloudflare R2. Large packs stream directly between the CLI and object storage via short-lived presigned URLs, so pack bytes never pass through Hub.
- **BYOBS:** Connect an existing S3, R2, or GCS bucket (read-only on Hub) and browse commits, manifests, and semantic diffs without moving data.
- **Semantic PRs:** Pull requests render all 14 built-in semantic diff adapters, with inline comments and manifest-only 3-way merges that copy zero pack bytes.
- **Zero-signup diff shares:** `furl diff --share` uploads a standalone visual diff and prints an expiring `https://hub.furl.sh/d/<id>` link — no account required (`--ttl` accepts 1h–30d, default 30d).
- **CLI auth & PR workflow:** `furl hub login|logout|whoami|pr|repo|key|ci|mirror`; top-level `furl login` and `furl pr` remain compatibility aliases.

```sh
furl hub login                                  # device-code flow (or --token / --username)
furl clone https://hub.furl.sh/org/project && cd project   # Hub remote; data plane goes direct to blob storage
furl branch create exp-1 && furl branch switch exp-1
# edit files...
furl commit "tune lr" && furl push
furl hub pr create --title "Tune LR" --head exp-1 --base main
furl hub pr view 1
furl hub pr merge 1 -y

furl hub whoami                                 # or: furl hub pr ls
furl hub ci setup --github owner/furl-ci --runner blacksmith-4vcpu-ubuntu-2404
furl hub mirror setup --github owner/repo
furl tag create v1.0                            # tag releases (tags push/pull automatically)
furl cat README.md --ref v1.0                   # print a file from any snapshot
furl diff main exp-1 --share --ttl 7d           # prints https://hub.furl.sh/d/<id>
```

---

## Storage providers

See the full **[Verified Provider Compatibility Matrix](https://furl.sh/docs/providers)** (or run `furl remote probe <uri>` to test any S3-compatible endpoint in 2 seconds):

| Provider | URI scheme | Conditional writes | Live Verification | Status |
|---|---|---|---|---|
| **Cloudflare R2** | `r2://` or `s3://` | `If-None-Match` / `If-Match` | 6/6 probe + full `-race` battery | **Verified** |
| **AWS S3** | `s3://` | `If-None-Match` / `If-Match` | 6/6 probe + 60/60 `-race` battery | **Verified** |
| **Google Cloud Storage** | `gs://` | `ifGenerationMatch` (native GCS API) | 6/6 probe + 60/60 `-race` battery | **Verified** |
| **DigitalOcean Spaces** | `s3://` + `--endpoint` | `If-None-Match` / `If-Match` | 6/6 probe + 60/60 `-race` battery | **Verified** |
| **Tigris** | `s3://` + `--endpoint` | `If-None-Match` / `If-Match` | 6/6 probe + 60/60 `-race` battery | **Verified** |
| **MinIO** (self-hosted) | `s3://` + `--path-style` | `If-None-Match` / `If-Match` | 6/6 probe + 60/60 `-race` battery | **Verified** |
| **RustFS** (self-hosted) | `s3://` + `--path-style` | `If-None-Match` / `If-Match` | CI default on every PR | **Verified** |
| **SeaweedFS** (self-hosted) | `s3://` + `--path-style` | `If-None-Match` / `If-Match` | 6/6 probe | **Probe Pass** |
| **Local filesystem** | `file://` | Atomic rename / lock | Every test run | **Verified** |
| **Backblaze B2** | `s3://` | Unsupported (`HTTP 501`) | Probe fails loudly | **Unsupported** |
| **Garage (`v2.0.0`)** | `s3://` + `--path-style` | Ignored (`HTTP 200` overwrite) | Probe fails loudly | **Unsupported** |
| **Azure Blob Storage** | `az://` (planned) | `If-Match` / `If-None-Match` | Requires native Azure backend | **Planned** |

---

## Benchmarks

Measured on Apple M4 Max (16 CPUs), Go 1.27.3. Scan/commit numbers use `scripts/bench-workloads` against a local `file://` remote; blob/dedup/diff/snapshot numbers use the opt-in `internal/perf` suite (RustFS where a store is needed). Reproduce with [`docs/09-benchmarks.md`](docs/09-benchmarks.md).

| Workload | Result |
|---|---|
| `furl status` on 32,381-file repo (warm stat cache) | **0.04 s** (Git 0.06 s on same harness fixture) |
| `furl ls` on 32,381-file monorepo (root / subdir) | **0.04 s / 0.02 s** |
| 512 MiB blob chunking throughput | **972 MiB/s (~1.0 GB/s)** |
| Append 1 MiB to 512 MiB blob, re-upload | **1.13 MiB** (**99.78% dedup**) |
| 100k distinct files, first snapshot | **3.2 s** (31k files/s) |
| Diff two 200k-entry manifests (1 change) | **2 GETs, 1.2 ms** |
| Sparse worktree of 512 MiB repo | **43 ms, 0 MiB extra** (CoW reflink) |

---

## Development & testing

All remote integration tests run against real object stores — never in-code mocks. By default they spin up a throwaway `rustfs/rustfs:1.0.3` Docker container; point `FURL_TEST_STORE_URI` at any bucket to validate against a live cloud provider.

```sh
CGO_ENABLED=0 mise exec -- go build ./cmd/furl
CGO_ENABLED=0 mise exec -- go vet ./...
CGO_ENABLED=0 mise exec -- go test -race -count=1 ./...
gofmt -l .

# Run the exact same suite against a real cloud bucket (prefix-isolated, cleaned up on teardown)
FURL_TEST_STORE_URI=r2://my-test-bucket R2_ACCOUNT_ID=... R2_ACCESS_KEY_ID=... R2_SECRET_ACCESS_KEY=... \
  mise exec -- go test -race -count=1 ./pkg/store/ ./pkg/repo/

FURL_TEST_STORE_URI=gs://my-test-bucket \
  mise exec -- go test -race -count=1 ./pkg/store/ ./pkg/repo/
```

---

## Architecture & specs

- [`DESIGN.md`](DESIGN.md) — system architecture, invariants, and CLI surface
- [`docs/01-store.md`](docs/01-store.md) — `Store` contract, conditional writes, S3/R2/GCS backends
- [`docs/02-chunks-and-packs.md`](docs/02-chunks-and-packs.md) — FastCDC, BLAKE3, `.pack` binary format, `.idx` codec
- [`docs/03-manifest-and-snapshots.md`](docs/03-manifest-and-snapshots.md) — Prolly manifests, ignores, snapshots & refs
- [`docs/04-workspace-and-state.md`](docs/04-workspace-and-state.md) — `.furl/` layout, SQLite state, LRU cache, CoW branches
- [`docs/05-views-and-sparse.md`](docs/05-views-and-sparse.md) — `.furl/views/*.view` syntax and sparse-snapshot invariants
- [`docs/06-diff-protocol.md`](docs/06-diff-protocol.md) — semantic diff `v1` plugin protocol and renderers
- [`docs/07-hub-and-store-boundary.md`](docs/07-hub-and-store-boundary.md) — Hub data-plane vs. ref control-plane boundary

---

## License

Licensed under the [Apache License 2.0](LICENSE). See [`SECURITY.md`](SECURITY.md) to report a security vulnerability.
