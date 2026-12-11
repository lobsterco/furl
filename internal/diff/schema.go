// Package diff implements furl's pluggable semantic diff engine: one
// structured JSON schema shared by built-in Go adapters, external plugins, and
// every renderer.
package diff

// Section kinds. Every renderer understands these six primitives.
const (
	KindText     = "text"
	KindKV       = "kv"
	KindTable    = "table"
	KindImage    = "image"
	KindAudio    = "audio"
	KindMarkdown = "markdown"
)

// File statuses.
const (
	StatusAdded    = "added"
	StatusDeleted  = "deleted"
	StatusModified = "modified"
)

// Report is the top-level diff result.
type Report struct {
	Version int        `json:"version"`
	From    string     `json:"from"`
	To      string     `json:"to"`
	Files   []FileDiff `json:"files"`
}

// FileDiff is the diff of one path.
type FileDiff struct {
	Version  int            `json:"version"`
	Adapter  string         `json:"adapter"`
	Path     string         `json:"path"`
	Status   string         `json:"status"`
	Summary  string         `json:"summary"`
	Stats    map[string]any `json:"stats,omitempty"`
	Sections []Section      `json:"sections,omitempty"`
	Warning  string         `json:"warning,omitempty"`
}

// Section is one rich block inside a file diff.
type Section struct {
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`

	Hunks []TextHunk `json:"hunks,omitempty"`
	Items []KVItem   `json:"items,omitempty"`

	Columns   []string   `json:"columns,omitempty"`
	Rows      [][]string `json:"rows,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`

	OldFile  string   `json:"old_file,omitempty"`
	NewFile  string   `json:"new_file,omitempty"`
	DiffFile string   `json:"diff_file,omitempty"`
	Width    int      `json:"width,omitempty"`
	Height   int      `json:"height,omitempty"`
	DiffPct  *float64 `json:"diff_pct,omitempty"`

	Body string `json:"body,omitempty"`
}

// TextHunk is one unified diff hunk; Lines carry a leading " ", "+", or "-".
type TextHunk struct {
	OldStart int      `json:"old_start"`
	OldLines int      `json:"old_lines"`
	NewStart int      `json:"new_start"`
	NewLines int      `json:"new_lines"`
	Lines    []string `json:"lines"`
}

// KVItem is one key-level change.
type KVItem struct {
	Op       string `json:"op"`
	Key      string `json:"key"`
	OldValue string `json:"old_value,omitempty"`
	Value    string `json:"value,omitempty"`
}

// NewFileDiff starts a well-formed diff for one path.
func NewFileDiff(adapter, path, status, summary string) *FileDiff {
	return &FileDiff{
		Version: 1,
		Adapter: adapter,
		Path:    path,
		Status:  status,
		Summary: summary,
	}
}

// AddSection appends a section.
func (f *FileDiff) AddSection(s Section) { f.Sections = append(f.Sections, s) }
