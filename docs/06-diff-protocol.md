# 06 — Pluggable Diff Engine & Wire Protocol (`internal/diff`)

`internal/diff` implements `furl diff` using one structured JSON protocol (`v1`) shared by all built-in Go adapters, external plugins, and all three renderers (terminal, `--json`, and `--web`).

---

## 1. Execution Pipeline

Given two refs/snapshots `A` and `B` (default: `HEAD` vs working tree) and optional path filters:

1. **Manifest diff first:** Compute `[]manifest.FileChange` between `A` and `B` (applying optional path filters).
2. **`--stat` fast path:** If `--stat` is set, print path, status (`A`/`M`/`D`), and byte size deltas directly from the manifests and exit—**zero chunk downloads**.
3. **Lazy materialization:** For each changed path:
   - Resolve the diff adapter (see §2).
   - If the chosen adapter is `binary`, skip downloading blobs (summary uses manifest size + BLAKE3 hashes directly).
   - Otherwise, lazily materialize `old` and/or `new` file bytes into a temp/cache file (or reuse directly from disk when diffing the working tree).
   - Run the adapter (concurrently across changed files, bounded worker pool) to produce a `FileDiff` struct.
4. **Render:** Pass the full `DiffReport` to the requested renderer:
   - Default: pretty ANSI terminal renderer.
   - `--json`: emit `DiffReport` JSON directly to `stdout`.
   - `--web`: start a local `net/http` server bound to `127.0.0.1` serving an embedded single-page viewer (`//go:embed`) plus `/api/diff` and `/assets/<id>` for generated diff images, and print the URL.

---

## 2. Adapter Resolution Order

For a file at repo-relative `path`:

1. **Explicit config mapping** in `.furl/diff.toml` (repo-level) or `~/.config/furl/diff.toml` (user-level; user overrides repo):
   ```toml
   [adapters]
   "*.safetensors" = "furl-diff-safetensors"
   "*.parquet" = "builtin:parquet"
   ```
2. **External executable on `PATH`:** For file extension `.ext` (lowercased, without dot), look up `furl-diff-<ext>` via `exec.LookPath`.
3. **Built-in pure-Go adapters** (by extension / MIME fallback):
   - `.ipynb` → `builtin:ipynb`
   - `.parquet` → `builtin:parquet`
   - `.sqlite`, `.sqlite3`, `.db` → `builtin:sqlite`
   - `.csv`, `.tsv` → `builtin:csv`
   - `.png`, `.jpg`, `.jpeg`, `.webp` → `builtin:image`
   - Valid UTF-8 text (no NUL bytes in first 8 KiB) → `builtin:text`
4. **Fallback:** `builtin:binary`.

---

## 3. External Plugin CLI Contract

External plugins are standalone executables (Python, Go, Zig, Rust, shell) invoked as:

```bash
<plugin-exe> \
  --old <abs-path-or-empty> \
  --new <abs-path-or-empty> \
  --path <repo-relative-path> \
  --scratch <abs-temp-dir>
```

Rules:
- `--old` is `""` for added files; `--new` is `""` for deleted files.
- `--scratch` is a dedicated temp directory owned by `furl` for the duration of the diff command; plugins may write generated visual assets (e.g., side-by-side/highlight diff PNGs) there and reference their paths in `image` sections.
- **Timeout:** Default 30s per file (configurable). Pass context cancellation to kill hung plugins.
- **Stdout:** Must contain one valid `FileDiff` JSON object (`version: 1`).
- **Stderr:** Captured and surfaced as a warning if the plugin fails.
- **Failure fallback:** If a plugin exits non-zero, times out, or emits invalid JSON, `furl` MUST NOT crash the whole diff—log a clear warning on `stderr` and fall back to `builtin:binary` for that file.

---

## 4. Structured Diff Schema (`v1`)

### Go Types

```go
type DiffReport struct {
    Version int        `json:"version"` // always 1
    From    string     `json:"from"`    // ref or snapshot hash
    To      string     `json:"to"`      // ref, snapshot hash, or "working-tree"
    Files   []FileDiff `json:"files"`
}

type FileDiff struct {
    Version  int            `json:"version"`            // always 1
    Adapter  string         `json:"adapter"`            // e.g. "text", "ipynb", "parquet", "furl-diff-foo"
    Path     string         `json:"path"`
    Status   string         `json:"status"`             // "added", "deleted", "modified"
    Summary  string         `json:"summary"`            // 1-line human & agent summary
    Stats    map[string]any `json:"stats,omitempty"`    // numeric/string summary metrics
    Sections []Section      `json:"sections,omitempty"` // ordered rich diff blocks
    Warning  string         `json:"warning,omitempty"`  // populated on plugin fallback
}

type Section struct {
    Kind  string `json:"kind"`            // "text" | "kv" | "table" | "image" | "markdown"
    Title string `json:"title,omitempty"`

    // Kind == "text"
    Hunks []TextHunk `json:"hunks,omitempty"`

    // Kind == "kv"
    Items []KVItem `json:"items,omitempty"`

    // Kind == "table"
    Columns   []string   `json:"columns,omitempty"`
    Rows      [][]string `json:"rows,omitempty"`
    Truncated bool       `json:"truncated,omitempty"`

    // Kind == "image"
    OldFile  string   `json:"old_file,omitempty"`
    NewFile  string   `json:"new_file,omitempty"`
    DiffFile string   `json:"diff_file,omitempty"`
    Width    int      `json:"width,omitempty"`
    Height   int      `json:"height,omitempty"`
    DiffPct  *float64 `json:"diff_pct,omitempty"`

    // Kind == "markdown"
    Body string `json:"body,omitempty"`
}

type TextHunk struct {
    OldStart int      `json:"old_start"`
    OldLines int      `json:"old_lines"`
    NewStart int      `json:"new_start"`
    NewLines int      `json:"new_lines"`
    Lines    []string `json:"lines"` // each prefixed with " ", "+", or "-"
}

type KVItem struct {
    Op       string `json:"op"` // "add" | "del" | "mod"
    Key      string `json:"key"`
    OldValue string `json:"old_value,omitempty"`
    Value    string `json:"value,omitempty"`
}
```

---

## 5. Built-In Pure-Go Adapter Specs

| Adapter | Behavior |
|---|---|
| `text` | Myers/patience unified line diff (`3` context lines), `stats: {lines_added, lines_removed}`. |
| `ipynb` | Parse notebook JSON; ignore `execution_count` and transient metadata noise; emit one `text` section per changed code/markdown cell (`Cell #N [code]`), plus `kv` for kernel/metadata changes and `image` sections if `image/png` cell outputs changed (decoded to `--scratch`). |
| `csv` | Parse header + rows (auto-detect `,` vs `\t` for `.tsv`); emit `kv` for added/removed columns, `stats: {rows_before, rows_after}`, and a bounded `table` section (max 100 changed rows, `truncated: true` if capped). |
| `parquet` | Open with `github.com/parquet-go/parquet-go`; emit `kv` for column schema adds/removes/type changes, `stats: {rows_before, rows_after, row_groups_before, row_groups_after}`, and a `table` comparing column null counts / min-max stats when present in row-group metadata (fast—reads footer metadata without scanning 10 GB of rows!). |
| `sqlite` | Open both files read-only (`?mode=ro&immutable=1`) with `modernc.org/sqlite`; emit `kv` for added/dropped/altered tables & indexes from `sqlite_master`, plus a `table` showing per-table row count deltas and up to 50 changed rows for small tables (≤ 10,000 rows). |
| `image` | Decode with Go stdlib (`image/png`, `image/jpeg`); report dimensions, byte delta, and exact pixel-change percentage (when dimensions match); write a highlighted pixel-diff PNG into `--scratch` and emit an `image` section. |
| `binary` | Zero-download fallback: emit `summary` with size delta and `kv` with old/new `file_hash` and `size`. |

---

## 6. Renderers

- **Terminal renderer:** Prints file header (`M data/train.parquet [parquet] — +1,420 rows`), colored unified hunks for `text`, aligned `+`/`-`/`~` rows for `kv`, clean ASCII tables for `table`, dimension/diff% summary for `image` (with hint `run with --web to inspect images`), and plain text for `markdown`.
- **`--json` renderer:** Writes indented `DiffReport` JSON to `stdout` (machine-readable for AI agents).
- **`--web` renderer:** Embeds minimal static HTML/CSS/JS via `//go:embed` (zero Node build step required). Displays collapsible file list, syntax-colored text hunks, tables, and side-by-side / overlay image comparisons served from `/assets/<id>`.

---

## 7. Acceptance Tests

1. **External plugin round-trip:** Drop an executable shell/Go test plugin `furl-diff-custom` into a temp dir on `PATH`, diff two `.custom` files, assert its JSON populates `DiffReport` cleanly.
2. **Plugin failure fallback:** Plugin exits with status 1 or prints garbage JSON; assert `furl diff` still succeeds, sets `FileDiff.Warning`, and falls back to `binary`.
3. **Built-in `ipynb` noise suppression:** Change only `execution_count` in a `.ipynb` file; assert `ipynb` adapter reports 0 changed cell sections. Change 1 code line; assert clean cell hunk.
4. **Built-in `sqlite` diff:** Create two SQLite files with a schema change + inserted/updated rows; assert `kv` schema diff and `table` row count delta are emitted.
5. **Built-in `png` diff:** Generate two 64×64 PNGs differing in 10 pixels; assert `diff_pct` ≈ `0.244%` and `diff_file` exists as a valid PNG in scratch dir.
6. **`--stat` zero-blob fetch:** Diff two snapshots with a counting `Store`; assert `--stat` performs zero `packs/` GETs.
