# furl workload benchmark harness

`bench-workloads` generates deterministic repository shapes and measures
end-to-end clone/checkout performance against Git and a direct raw-object
download. It is intentionally separate from the normal test suite; scale the
workloads with flags and run it against a real object store when validating the
network story.

## Workloads

| scenario | shape | what it stresses |
| --- | --- | --- |
| `small-files` | thousands of tiny source-like files | per-file materialization, manifest pages, stat cache |
| `big-single` | one incompressible binary file (256 MiB default) | large-file streaming above prefetch caps, range coalescing |
| `big-multi` | several large binary files | multi-file large-object transfer + parallel writes |
| `mixed` | small source + medium data + one large model | realistic ML workspace |
| `tags` | mixed tree + hundreds of tag refs | tag ref listing/fetching |
| `views` | mixed tree with default + named sparse views | view resolution + sparse materialization |
| `fragmented` | many commits each changing one source file | fragmented packs / scattered chunk locations |
| `duplicates` | groups of identical large files | cross-batch shared-chunk carry and dedup |
| `large-fetch` | default view excludes one huge file; then `furl fetch` it | unmaterialized large-file fetch path |
| `million-files` | huge count of tiny files (`-million-files 1000000` for true 1M) | metadata pages, per-file materialization, cache/stat scaling |
| `many-tags` | base tree + thousands of tag refs (`-many-tags`) | large ref listings/fetches and local ref writes |
| `view-huge` | huge small-file tree + excluded weights, default/weights views | sparse-view metadata overhead on very large trees |
| `encrypted` | encrypted small tree + large binary | cipher/decryption and encrypted streaming overhead |
| `duplicate-overflow` | shared unique large content above the carry cap | cross-batch carry overflow and fallback behavior |
| `wide-files` | thousands of files in one flat directory | readdir/bulk metadata, single-leaf manifest skew |
| `deep-files` | thousands of files under 16-level directory chains | deep walk, long paths, manifest ancestor pages |
| `skewed-files` | 80% of files in one giant directory + one-file modules | skewed leaf splitting and small-directory overhead |
| `unicode-files` | long Unicode file and directory names | UTF-8 path handling, sorting, metadata pages |
| `ignored-heavy` | tracked tree plus many `.gitignore`-ignored files | ignore-rule pruning and status cleanliness |
| `chunk-heavy` | small tree plus one large multi-chunk binary file | chunking, stat cache for many-chunk files |

## Fair comparisons

* **Git baseline** is `git clone --depth=1 --single-branch --tags` from a packed
  bare repo. That is the closest analogue to a snapshot clone; use `-git-full`
  to also measure a full clone with history.
* **Views** compare furl's `--all-paths`, `default.view`, and `--view <name>` clones
  against Git's full depth-1 clone and `--filter=blob:none --sparse` cone-mode
  checkout of the equivalent directories.
* **Direct blob** (for `big-single`) uploads the same raw bytes under a
  `packs/` key on the same remote store and measures a single `Get` stream.
  This is the line-rate/disk-rate ceiling for that remote.
* Both tools run as real subprocesses; timings include process startup, remote
  access, and working-tree writes. Peak RSS comes from child `rusage`.
* `-ops` reuses the existing clone destination to time, for furl and Git:
  warm `status`, one-file `commit`, dirty-heavy `status` and batch `commit`
  (`-ops-dirty-files`), delete-heavy `commit` (`-ops-delete-files`),
  file↔directory transition commits, incremental `push`, working-tree `diff`
  (`diff` and `diff --stat`), and `log`. `-ops-cold` additionally clears furl's
  stat cache before a second status measurement. View scenarios pair
  `furl-default` with `git-sparse-default` for ops.

## Usage

```sh
# fast smoke pass
mise exec -- go run ./scripts/bench-workloads -quick

# pathological 10 GiB single file
mise exec -- go run ./scripts/bench-workloads -scenarios big-single -big-single-mb 10240

# real object storage (per-scenario prefix via {scenario}; cleans up each prefix)
mise exec -- go run ./scripts/bench-workloads \
  -remote 's3://my-bucket/furl-bench/{scenario}' -cleanup-remote \
  -scenarios all -json /tmp/furl-bench.json

# full clone toggle and larger small-file tree
mise exec -- go run ./scripts/bench-workloads -scenarios small-files -small-files 20000 -git-full

# post-clone operations: warm/cold status, dirty/delete/transition commits, diff, log, push
mise exec -- go run ./scripts/bench-workloads -scenarios million-files -million-files 100000 -ops -ops-cold

# pathological tree shapes and git comparisons
mise exec -- go run ./scripts/bench-workloads -quick -scenarios wide-files,deep-files,skewed-files,unicode-files,ignored-heavy,chunk-heavy -ops -ops-cold
```

Run `go run ./scripts/bench-workloads -h` for all size/count knobs. Local
`file://` remotes measure client + disk efficiency; pass `-remote` (and
`-endpoint` / `-path-style` for S3-compatible stores) to include real
object-store RTT and bandwidth effects. `-max-total-mb` (default 2048) guards
against accidentally generating a huge fixture; pass `0` to disable. Note that
when furl runs against a remote bucket, the Git comparison still clones from a
local packed bare repo, so it measures client/Git overhead rather than remote
object-store access.
