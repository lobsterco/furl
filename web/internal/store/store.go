// Package store persists the furl.sh plugin catalog in PostgreSQL (with an
// in-memory fallback for zero-setup local previews and unit tests).
package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Sentinel errors.
var (
	ErrNotFound      = errors.New("store: plugin not found")
	ErrAlreadyExists = errors.New("store: plugin slug already exists")
	ErrInvalidPlugin = errors.New("store: invalid plugin metadata")
)

// Plugin describes one built-in or installable furl semantic diff adapter.
type Plugin struct {
	Slug         string    `json:"slug"`
	Name         string    `json:"name"`
	Summary      string    `json:"summary"`
	Description  string    `json:"description"`
	Author       string    `json:"author"`
	RepoURL      string    `json:"repo_url,omitempty"`
	HomepageURL  string    `json:"homepage_url,omitempty"`
	InstallCmd   string    `json:"install_cmd,omitempty"`
	DiffTOML     string    `json:"diff_toml,omitempty"`
	SampleOutput string    `json:"sample_output,omitempty"`
	Category     string    `json:"category"` // "ml", "data", "media", "code", "documents"
	Extensions   []string  `json:"extensions"`
	Tags         []string  `json:"tags,omitempty"`
	Version      string    `json:"version"`
	Builtin      bool      `json:"builtin"`
	Verified     bool      `json:"verified"`
	Featured     bool      `json:"featured"`
	Downloads    int64     `json:"downloads"`
	Stars        int       `json:"stars"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ListFilter scopes plugin catalog queries.
type ListFilter struct {
	Query     string // free-text search across name, summary, extensions, tags
	Category  string // "", "ml", "data", "media", "code", "documents"
	Origin    string // "", "builtin", "community"
	Extension string // e.g. ".parquet"
	Sort      string // "", "featured", "downloads", "newest"
}

// PluginStore is implemented by PostgresStore and MemoryStore.
type PluginStore interface {
	List(ctx context.Context, f ListFilter) ([]Plugin, error)
	Get(ctx context.Context, slug string) (*Plugin, error)
	Create(ctx context.Context, p Plugin) (*Plugin, error)
	Delete(ctx context.Context, slug string) error
	Ping(ctx context.Context) error
	Backend() string
	Close()
}

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

// NormalizeAndValidate cleans user-submitted plugin metadata before insert.
func NormalizeAndValidate(p Plugin) (Plugin, error) {
	p.Name = strings.TrimSpace(p.Name)
	p.Slug = strings.ToLower(strings.TrimSpace(p.Slug))
	if p.Slug == "" {
		p.Slug = strings.TrimPrefix(strings.ToLower(p.Name), "furl-diff-")
		p.Slug = regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(p.Slug, "-")
		p.Slug = strings.Trim(p.Slug, "-")
	}
	if !slugRE.MatchString(p.Slug) {
		return p, fmt.Errorf("%w: slug %q must be 2-63 lowercase letters, digits, or hyphens", ErrInvalidPlugin, p.Slug)
	}
	if p.Name == "" {
		p.Name = "furl-diff-" + p.Slug
	}
	p.Summary = strings.TrimSpace(p.Summary)
	if len(p.Summary) < 8 || len(p.Summary) > 200 {
		return p, fmt.Errorf("%w: summary must be between 8 and 200 characters", ErrInvalidPlugin)
	}
	p.Description = strings.TrimSpace(p.Description)
	if p.Description == "" {
		p.Description = p.Summary
	}
	p.Author = strings.TrimSpace(p.Author)
	if p.Author == "" {
		return p, fmt.Errorf("%w: author is required", ErrInvalidPlugin)
	}
	p.RepoURL = strings.TrimSpace(p.RepoURL)
	if !p.Builtin && p.RepoURL != "" && !strings.HasPrefix(p.RepoURL, "https://") {
		return p, fmt.Errorf("%w: repository URL must start with https://", ErrInvalidPlugin)
	}
	switch strings.ToLower(strings.TrimSpace(p.Category)) {
	case "ml", "data", "media", "code", "documents":
		p.Category = strings.ToLower(strings.TrimSpace(p.Category))
	case "":
		p.Category = "data"
	default:
		return p, fmt.Errorf("%w: unsupported category %q", ErrInvalidPlugin, p.Category)
	}
	var exts []string
	seen := map[string]bool{}
	for _, raw := range p.Extensions {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		if !seen[e] {
			seen[e] = true
			exts = append(exts, e)
		}
	}
	if len(exts) == 0 {
		return p, fmt.Errorf("%w: at least one file extension (e.g. .safetensors) is required", ErrInvalidPlugin)
	}
	p.Extensions = exts
	if p.Tags == nil {
		p.Tags = []string{}
	}
	if p.Version == "" {
		p.Version = "0.1.0"
	}
	if p.InstallCmd == "" && !p.Builtin && p.RepoURL != "" {
		trimmed := strings.TrimPrefix(p.RepoURL, "https://")
		trimmed = strings.TrimSuffix(trimmed, ".git")
		p.InstallCmd = fmt.Sprintf("go install %s@latest", trimmed)
	}
	if p.DiffTOML == "" && !p.Builtin {
		extList := make([]string, len(p.Extensions))
		for i, e := range p.Extensions {
			extList[i] = fmt.Sprintf("%q", e)
		}
		p.DiffTOML = fmt.Sprintf("[adapters.%s]\ncommand = [%q]\nextensions = [%s]\n", p.Slug, p.Name, strings.Join(extList, ", "))
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	return p, nil
}

// SeedPlugins returns the initial catalog of built-in adapters and curated
// ecosystem plugins shipped with furl.sh.
func SeedPlugins() []Plugin {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	return []Plugin{
		{
			Slug:        "parquet",
			Name:        "parquet",
			Summary:     "Schema, row-count, compression, and column-level min/max/null diffs for Apache Parquet datasets.",
			Description: "Inspects Parquet footers and row-group metadata without loading gigabytes into memory. Highlights added, removed, or retyped columns, row-count deltas, and null/min/max shifts right in your terminal or web viewer.",
			Author:      "lobsterco",
			RepoURL:     "https://github.com/lobsterco/furl",
			Category:    "data",
			Extensions:  []string{".parquet", ".pq"},
			Tags:        []string{"columnar", "ml", "analytics", "builtin"},
			Version:     "0.1.0",
			Builtin:     true,
			Verified:    true,
			Featured:    true,
			Downloads:   18400,
			Stars:       412,
			SampleOutput: `M data/eval.parquet [parquet] — 120,000 → 145,000 rows (+1 column)
  Schema
    + embedding_norm = FLOAT32 (optional)
    ~ label: INT32 → INT64
  Row Groups
    ~ rows: 120000 → 145000 (+20.8%)`,
			CreatedAt: base,
			UpdatedAt: base,
		},
		{
			Slug:        "ipynb",
			Name:        "ipynb",
			Summary:     "Cell-by-cell Jupyter notebook diffs that strip noisy execution counts and metadata churn.",
			Description: "Compares code and markdown cells semantically while suppressing transient execution_count increments and kernel-ID noise. Surfaces changed outputs concisely.",
			Author:      "lobsterco",
			RepoURL:     "https://github.com/lobsterco/furl",
			Category:    "ml",
			Extensions:  []string{".ipynb"},
			Tags:        []string{"jupyter", "notebooks", "python", "builtin"},
			Version:     "0.1.0",
			Builtin:     true,
			Verified:    true,
			Featured:    true,
			Downloads:   22100,
			Stars:       412,
			SampleOutput: `M notebooks/train.ipynb [ipynb] — 2 cell(s) changed (execution noise stripped)
  Cell #4 [code]
    @@ -1,3 +1,3 @@
    -lr = 1e-3
    +lr = 3e-4`,
			CreatedAt: base.Add(time.Hour),
			UpdatedAt: base.Add(time.Hour),
		},
		{
			Slug:        "sqlite",
			Name:        "sqlite",
			Summary:     "Table schema DDL and per-table row-count deltas for SQLite database snapshots.",
			Description: "Opens both snapshots read-only in pure Go (zero CGo), compares sqlite_master table/index DDL, and summarizes exact row-count changes across every table.",
			Author:      "lobsterco",
			RepoURL:     "https://github.com/lobsterco/furl",
			Category:    "data",
			Extensions:  []string{".sqlite", ".sqlite3", ".db"},
			Tags:        []string{"database", "sql", "builtin"},
			Version:     "0.1.0",
			Builtin:     true,
			Verified:    true,
			Featured:    true,
			Downloads:   11900,
			Stars:       412,
			SampleOutput: `M state/evals.sqlite [sqlite] — 3 table(s) changed
  Tables
    ~ runs: 412 → 488 rows (+76)
    + checkpoints: 14 rows`,
			CreatedAt: base.Add(2 * time.Hour),
			UpdatedAt: base.Add(2 * time.Hour),
		},
		{
			Slug:        "image",
			Name:        "image",
			Summary:     "Dimensions, pixel-delta metrics, and side-by-side / overlay visual diffs in `furl diff --web`.",
			Description: "Computes exact resolution changes, changed-pixel percentage, and mean absolute RGB delta for PNG/JPEG/GIF assets, and renders an interactive side-by-side + diff heatmap view in `furl diff --web`.",
			Author:      "lobsterco",
			RepoURL:     "https://github.com/lobsterco/furl",
			Category:    "media",
			Extensions:  []string{".png", ".jpg", ".jpeg", ".gif"},
			Tags:        []string{"visual", "web-viewer", "vision", "builtin"},
			Version:     "0.1.0",
			Builtin:     true,
			Verified:    true,
			Featured:    true,
			Downloads:   14300,
			Stars:       412,
			SampleOutput: `M figures/loss_curve.png [image] — 1600×900, 4.8% pixels changed (MAD 1.9%)
  (run 'furl diff --web' for interactive side-by-side & heatmap view)`,
			CreatedAt: base.Add(3 * time.Hour),
			UpdatedAt: base.Add(3 * time.Hour),
		},
		{
			Slug:        "csv",
			Name:        "csv",
			Summary:     "Column header changes and bounded row-level tabular diffs for CSV and TSV files.",
			Description: "Parses RFC-4180 CSV and TSV cleanly, highlights schema column additions/removals, and displays compact tabular diffs without flooding your terminal.",
			Author:      "lobsterco",
			RepoURL:     "https://github.com/lobsterco/furl",
			Category:    "data",
			Extensions:  []string{".csv", ".tsv"},
			Tags:        []string{"tabular", "metrics", "builtin"},
			Version:     "0.1.0",
			Builtin:     true,
			Verified:    true,
			Featured:    false,
			Downloads:   15600,
			Stars:       412,
			SampleOutput: `M metrics/bench.csv [csv] — 12 → 14 rows (+2 added)
  epoch  train_loss  val_loss
  + 13   0.214       0.241
  + 14   0.198       0.229`,
			CreatedAt: base.Add(4 * time.Hour),
			UpdatedAt: base.Add(4 * time.Hour),
		},
		{
			Slug:        "text",
			Name:        "text",
			Summary:     "Unified line-level source code and config diffs with TTY ANSI color and hunk headers.",
			Description: "Fast UTF-8 source diff for code, Markdown, YAML, JSON, TOML, and shell scripts with automatic binary detection fallback.",
			Author:      "lobsterco",
			RepoURL:     "https://github.com/lobsterco/furl",
			Category:    "code",
			Extensions:  []string{".go", ".ts", ".py", ".rs", ".md", ".json", ".toml", ".yaml"},
			Tags:        []string{"source", "unified", "builtin"},
			Version:     "0.1.0",
			Builtin:     true,
			Verified:    true,
			Featured:    false,
			Downloads:   31200,
			Stars:       412,
			SampleOutput: `M src/train.py [text] — +2 -1 lines
    @@ -14,4 +14,5 @@
    -lr = 1e-3
    +lr = 3e-4
    +warmup_steps = 500`,
			CreatedAt: base.Add(5 * time.Hour),
			UpdatedAt: base.Add(5 * time.Hour),
		},
		{
			Slug:        "safetensors",
			Name:        "furl-diff-safetensors",
			Summary:     "Tensor shape, dtype, parameter count, and L2 norm diffs for Safetensors model checkpoints.",
			Description: "Reads the 8-byte JSON header of `.safetensors` checkpoints in O(1) to report added/removed layers, shape or dtype changes (e.g. bf16 → fp8), and optional per-tensor L2 drift without downloading untouched shards.",
			Author:      "furl-community",
			RepoURL:     "https://github.com/furl-sh/furl-diff-safetensors",
			InstallCmd:  "go install github.com/furl-sh/furl-diff-safetensors@latest",
			DiffTOML:    "[adapters.safetensors]\ncommand = [\"furl-diff-safetensors\"]\nextensions = [\".safetensors\"]\n",
			Category:    "ml",
			Extensions:  []string{".safetensors"},
			Tags:        []string{"weights", "llm", "pytorch", "checkpoints"},
			Version:     "0.2.1",
			Builtin:     false,
			Verified:    true,
			Featured:    true,
			Downloads:   9420,
			Stars:       284,
			SampleOutput: `M weights/model.safetensors [safetensors] — 7.24B params, 32 tensors changed
  Tensors
    ~ model.layers.31.mlp.down_proj.weight: BF16 [4096, 14336] (ΔL2 = 0.0142)
    + model.norm.bias: BF16 [4096]`,
			CreatedAt: base.Add(24 * time.Hour),
			UpdatedAt: base.Add(48 * time.Hour),
		},
		{
			Slug:        "onnx",
			Name:        "furl-diff-onnx",
			Summary:     "Operator graph, opset version, and input/output tensor shape diffs for ONNX models.",
			Description: "Compares ONNX protobuf graphs structurally: opset changes, added/removed graph nodes, dynamic axis changes, and quantized weight counts.",
			Author:      "furl-community",
			RepoURL:     "https://github.com/furl-sh/furl-diff-onnx",
			InstallCmd:  "go install github.com/furl-sh/furl-diff-onnx@latest",
			DiffTOML:    "[adapters.onnx]\ncommand = [\"furl-diff-onnx\"]\nextensions = [\".onnx\"]\n",
			Category:    "ml",
			Extensions:  []string{".onnx"},
			Tags:        []string{"inference", "graph", "quantization"},
			Version:     "0.1.4",
			Builtin:     false,
			Verified:    true,
			Featured:    false,
			Downloads:   4180,
			Stars:       119,
			SampleOutput: `M models/embedder.onnx [onnx] — opset 17 → 19, 148 → 132 nodes (-16 fused)
  Inputs / Outputs
    ~ input_ids: INT64 [batch, 512] → [batch, 2048]`,
			CreatedAt: base.Add(36 * time.Hour),
			UpdatedAt: base.Add(40 * time.Hour),
		},
		{
			Slug:        "pdf",
			Name:        "furl-diff-pdf",
			Summary:     "Page-count, extracted text, and visual page-render diffs for PDF papers and reports.",
			Description: "Extracts page-level text deltas and renders changed PDF pages to PNGs so `furl diff --web` shows exact layout regressions side by side.",
			Author:      "furl-community",
			RepoURL:     "https://github.com/furl-sh/furl-diff-pdf",
			InstallCmd:  "go install github.com/furl-sh/furl-diff-pdf@latest",
			DiffTOML:    "[adapters.pdf]\ncommand = [\"furl-diff-pdf\"]\nextensions = [\".pdf\"]\n",
			Category:    "documents",
			Extensions:  []string{".pdf"},
			Tags:        []string{"papers", "reports", "visual"},
			Version:     "0.1.2",
			Builtin:     false,
			Verified:    true,
			Featured:    false,
			Downloads:   6310,
			Stars:       167,
			SampleOutput: `M paper/draft.pdf [pdf] — 12 → 13 pages, 3 pages changed (p.4, p.9, p.13)
  Page 4
    + Table 2: Ablation across 32k-file monorepo snapshots`,
			CreatedAt: base.Add(48 * time.Hour),
			UpdatedAt: base.Add(60 * time.Hour),
		},
		{
			Slug:         "audio",
			Name:         "furl-diff-audio",
			Summary:      "Sample rate, duration, LUFS loudness, and spectrogram diff images for WAV and FLAC datasets.",
			Description:  "Compares audio headers, channel count, integrated loudness, and generates side-by-side mel-spectrogram diffs rendered directly in `furl diff --web`.",
			Author:       "furl-community",
			RepoURL:      "https://github.com/furl-sh/furl-diff-audio",
			InstallCmd:   "go install github.com/furl-sh/furl-diff-audio@latest",
			DiffTOML:     "[adapters.audio]\ncommand = [\"furl-diff-audio\"]\nextensions = [\".wav\", \".flac\", \".mp3\"]\n",
			Category:     "media",
			Extensions:   []string{".wav", ".flac", ".mp3"},
			Tags:         []string{"speech", "tts", "spectrogram"},
			Version:      "0.1.0",
			Builtin:      false,
			Verified:     false,
			Featured:     false,
			Downloads:    2450,
			Stars:        83,
			SampleOutput: `M eval/sample_01.wav [audio] — 24kHz mono, 4.12s → 4.08s (-0.4 dB LUFS)`,
			CreatedAt:    base.Add(72 * time.Hour),
			UpdatedAt:    base.Add(72 * time.Hour),
		},
		{
			Slug:         "geojson",
			Name:         "furl-diff-geojson",
			Summary:      "Feature-count, bounding-box, and property schema diffs for GeoJSON and TopoJSON layers.",
			Description:  "Summarizes added, removed, and geometry-shifted features along with bounding-box drift for geospatial datasets.",
			Author:       "furl-community",
			RepoURL:      "https://github.com/furl-sh/furl-diff-geojson",
			InstallCmd:   "go install github.com/furl-sh/furl-diff-geojson@latest",
			DiffTOML:     "[adapters.geojson]\ncommand = [\"furl-diff-geojson\"]\nextensions = [\".geojson\", \".topojson\"]\n",
			Category:     "data",
			Extensions:   []string{".geojson", ".topojson"},
			Tags:         []string{"gis", "maps", "spatial"},
			Version:      "0.1.1",
			Builtin:      false,
			Verified:     false,
			Featured:     false,
			Downloads:    1890,
			Stars:        54,
			SampleOutput: `M maps/parcels.geojson [geojson] — 14,200 → 14,218 features (+18 added, 3 modified)`,
			CreatedAt:    base.Add(84 * time.Hour),
			UpdatedAt:    base.Add(84 * time.Hour),
		},
	}
}
