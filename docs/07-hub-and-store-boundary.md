# 07 — Hub Control Plane vs. Blob Store Boundary

`furl` supports both raw object-storage remotes (`s3://`, `r2://`, `gs://`, `file://`) and `furl` Hub remotes (`https://hub.furl.sh/<owner>/<repo>`). Keeping the boundary between the CLI VCS engine, the `store.Store` abstraction, and the Hub server crisp is essential so Hub never forks into a second VCS protocol or drifts in merge/manifest semantics.

---

## 1. Binding Boundary Invariants

1. **`pkg/repo` speaks `store.Store`, not Hub HTTP.**
   - Every VCS command (`clone`, `push`, `pull`, `fetch`, `diff`, `log`, `merge`, `reset`, `check`, `clean`, `watch`) operates exclusively against the `store.Store` interface (`Get`, `GetRange`, `PutIfAbsent`, `CompareAndSwap`, `List`, `ListAfter`, `Delete`).
   - Do **not** invent a separate Hub-specific push/pull/clone protocol inside `pkg/repo`. Optional optimizations (like `store.PreflightPush`) MUST be small opt-in interfaces on `pkg/store` that degrade to a no-op on raw buckets.

2. **`pkg/store/hub.go` owns the Data-Plane / Control-Plane Split.**
   - **Data plane (immutable objects: packs, indexes, manifests, commits):** `store.Hub` requests short-lived presigned URLs from Hub and streams bytes directly to/from object storage (R2/S3/GCS). Hub never mints presigned PUT URLs for `refs/` and never allows overwriting existing immutable objects.
   - **Control plane (refs: `refs/*`):** `store.Hub` routes ref operations through Hub (`PUT /api/v1/repos/{owner}/{repo}/refs/...`), where Hub enforces auth, branch protection on `refs/branches/*` (`require_pr`, fast-forward ancestry, `require_signed`), and fail-closed `CompareAndSwap` against storage.

3. **Zero VCS Logic Duplication in `furl-hub`.**
   - `furl-hub` lives in a separate private Go module (`github.com/lobsterco/furl-hub`) and imports this repository's exported `pkg/*` packages directly.
   - Whenever Hub performs server-side VCS operations (branch protection `IsAncestor` / signature verification, web file & commit browsing, pull request semantic diffs, manifest-only 3-way web merge), it **MUST** import and reuse the exact same core packages as the CLI:
     - `pkg/manifest` (Prolly manifests, commits, refs, ancestry, ignore/entries)
     - `pkg/chunk` (pack/index framing, chunk range reads)
     - `pkg/diff` (semantic diff adapters and comparison semantics)
     - `pkg/view` (versioned `.furl/views/*.view` parsing and matcher semantics)
   - Never re-implement commit-record parsing (binary `FURLCMIT`; JSON views via `EncodeCommitJSON`) or commit-log page parsing (`FURLLGCH`), Prolly manifest traversal/merging, ancestry walks, diff algorithms, or sparse-view rule evaluation separately inside `furl-hub`. If Hub needs a new VCS capability, add or expose the clean primitive in `pkg/manifest`, `pkg/chunk`, `pkg/diff`, or `pkg/view` so both CLI and Hub stay 100% identical.
   - **Wire contract adopted by `furl-hub` for the accelerator wave (slice 3, hard break):**
     commit logical keys are `commits/<hash>` (no `.json`; reject legacy keys),
     commit sealing AAD is `commit:<hash>` (old `snapshot:<hash>` fails),
     SSHSIG commit signatures use namespace `furl-commit` (old `furl-snapshot`
     signatures fail verification), branch refs JSON uses the `commit` field
     (legacy `"snapshot"` refs are rejected), and Hub JSON views use `commit`
     naming (`head_commit`/`base_commit`/`merged_commit`/`commit_hash` on PRs,
     `commit` on branches, `commit` on commit-log entries; status payload
     `commit`/`commit_hash`). Commit records carry schema `CommitVersion = 1`
     (`manifest.ErrUnsupportedCommitVersion` otherwise).

---

## 2. Encrypted Repositories on Hub

Client-side encrypted repositories (`config.json` `"encryption"` enabled via `age` or SSH keys) are opaque to multi-tenant cloud object storage and to a zero-knowledge Hub server.

- **Required UX & API flagging — DONE in `furl-hub`:**
  - Detect encrypted repositories on Hub (by inspecting `config.json` `"encryption"` metadata) and **clearly flag them** in the Hub UI (repo header, file browser, PR diff/merge views) and API responses (`encrypted` on the finder and repo APIs).
  - Explicitly explain *why* server-side operations (web tree/file browsing, PR semantic diffs, 3-way web merge, and server-side `IsAncestor`/signature inspection on encrypted commits) are unavailable when Hub does not hold decryption keys—while confirming that zero-knowledge CLI `clone` / `push` / `pull` continue to work normally.
  - Gracefully disable or guard server-side merge/diff/browse actions on encrypted repos instead of showing opaque parse/decryption errors; raw blob downloads return 403, PR merge is blocked, and branch-protection ancestry/signature checks fail closed with explicit zero-knowledge explanations.
- **Future On-Prem / Trusted-Key-Holder Hub mode (OPEN):**
  - Offer an opt-in **on-prem / self-hosted Hub** configuration where the organization's Hub instance acts as an explicit **trusted recipient / key holder** (e.g., via an org-managed age/SSH identity or KMS/HSM-backed key added to the repo's recipients).
  - In that mode, `furl-hub` passes a `*crypto.Cipher` into the exact same `manifest.*Sealed` / `chunk.*WithCipher` helpers already used by the CLI, unlocking full web browsing, PR semantic diffs, and server-side 3-way merges for encrypted repos without exposing plaintext on a shared multi-tenant cloud control plane.

---

## 3. Future Research — Small-Object Presign Latency Optimization

- **Problem:** Under `store.Hub`, every immutable object read or write currently performs 2 HTTP round-trips: (1) ask Hub for a presigned URL (`POST /objects/sign-get` or `/objects/sign-put`), then (2) `GET`/`PUT` directly against R2/S3. For large `.pack` files this is ideal (zero data through Hub), but for workflows touching many small metadata objects the extra round-trip adds latency on `clone`/`push`/`pull`. **v2 mitigation:** history metadata is packed into `history/packs/` and resolved through `history/indexes/`, reducing the small-object traffic to pack/index objects plus range GETs of the containing pack.
- **Research options (strictly encapsulated inside `pkg/store/hub.go` + `furl-hub` remote API, zero `pkg/repo` changes):**
  1. **Batch presigning (`POST /api/v1/repos/{owner}/{repo}/objects/sign-batch`):** sign a batch of up to N object keys in one control-plane call before parallel direct-to-blob transfers.
  2. **Small-object inline fast path (`< 64 KiB`):** allow tiny immutable objects (history index fragments, small pack ranges) to be fetched/uploaded in a single Hub round-trip while keeping large packs direct-to-blob via presigned URLs.
  3. **Benchmark & compare** wall-clock latency, Hub Cloud Run egress/CPU cost, and R2/S3 concurrency across small-commit histories and large ML checkpoint repos before choosing a default.
