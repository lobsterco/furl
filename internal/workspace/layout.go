// Package workspace owns the local on-disk layout: the shared .furl cache,
// the local file-backed state cache, chunk caching, and copy-on-write checkouts.
package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/view"
)

// Sentinel errors.
var (
	ErrNotARepo     = errors.New("workspace: not a furl repository")
	ErrCheckoutLost = errors.New("workspace: checkout metadata missing")
)

// Defaults applied when a repo config leaves a field unset.
const (
	DefaultMaxCacheBytes = 20 << 30
	DefaultConcurrency   = 16
	DefaultRemoteName    = "origin"

	DefaultPackTargetBytes             = chunk.TargetPackBytes
	MinPackTargetBytes                 = chunk.MinPackTargetBytes
	DefaultCoalesceGapBytes            = 64 << 10
	DefaultMaterializeCoalesceGapBytes = 16 << 10
	MinCoalesceGapBytes                = 1 << 10
	DefaultCoalesceMaxRangeBytes       = 4 << 20
	MinCoalesceMaxRangeBytes           = 256 << 10
	MaxCoalesceMaxRangeBytes           = 64 << 20
	DefaultMaterializeBatchBytes       = 64 << 20
	MinMaterializeBatchBytes           = 1 << 20
	MaxMaterializeBatchBytes           = 1 << 30
	DefaultMaxPrefetchBytes            = 128 << 20
	MinMaxPrefetchBytes                = 1 << 20
	MaxMaxPrefetchBytes                = 2 << 30
	DefaultScanReadWorkers             = 4
	DefaultMaterializeWriteWorkers     = 4
	MaxPerfWorkers                     = 64
)

// PerfConfig holds local machine/network tuning knobs in .furl/repo.json.
// These never affect the remote repository format or dedup.
type PerfConfig struct {
	PackTargetBytes             int64 `json:"pack_target_bytes"`
	CoalesceGapBytes            int64 `json:"coalesce_gap_bytes"`
	CoalesceMaxRangeBytes       int64 `json:"coalesce_max_range_bytes"`
	MaterializeCoalesceGapBytes int64 `json:"materialize_coalesce_gap_bytes"`
	MaterializeBatchBytes       int64 `json:"materialize_batch_bytes"`
	MaxPrefetchBytes            int64 `json:"max_prefetch_bytes"`
	ScanReadWorkers             int   `json:"scan_read_workers"`
	MaterializeWriteWorkers     int   `json:"materialize_write_workers"`
}

// Normalize fills defaults and clamps unsupported values into safe bounds.
func (p *PerfConfig) Normalize() {
	if p.PackTargetBytes <= 0 {
		p.PackTargetBytes = DefaultPackTargetBytes
	} else if p.PackTargetBytes < MinPackTargetBytes {
		p.PackTargetBytes = MinPackTargetBytes
	} else if p.PackTargetBytes > chunk.MaxPackBytes {
		p.PackTargetBytes = chunk.MaxPackBytes
	}
	if p.CoalesceGapBytes <= 0 {
		p.CoalesceGapBytes = DefaultCoalesceGapBytes
	} else if p.CoalesceGapBytes < MinCoalesceGapBytes {
		p.CoalesceGapBytes = MinCoalesceGapBytes
	} else if p.CoalesceGapBytes > MaxCoalesceMaxRangeBytes {
		p.CoalesceGapBytes = MaxCoalesceMaxRangeBytes
	}
	if p.MaterializeCoalesceGapBytes <= 0 {
		p.MaterializeCoalesceGapBytes = DefaultMaterializeCoalesceGapBytes
	} else if p.MaterializeCoalesceGapBytes < MinCoalesceGapBytes {
		p.MaterializeCoalesceGapBytes = MinCoalesceGapBytes
	} else if p.MaterializeCoalesceGapBytes > MaxCoalesceMaxRangeBytes {
		p.MaterializeCoalesceGapBytes = MaxCoalesceMaxRangeBytes
	}
	if p.CoalesceMaxRangeBytes <= 0 {
		p.CoalesceMaxRangeBytes = DefaultCoalesceMaxRangeBytes
	} else if p.CoalesceMaxRangeBytes < MinCoalesceMaxRangeBytes {
		p.CoalesceMaxRangeBytes = MinCoalesceMaxRangeBytes
	} else if p.CoalesceMaxRangeBytes > MaxCoalesceMaxRangeBytes {
		p.CoalesceMaxRangeBytes = MaxCoalesceMaxRangeBytes
	}
	if p.MaterializeBatchBytes <= 0 {
		p.MaterializeBatchBytes = DefaultMaterializeBatchBytes
	} else if p.MaterializeBatchBytes < MinMaterializeBatchBytes {
		p.MaterializeBatchBytes = MinMaterializeBatchBytes
	} else if p.MaterializeBatchBytes > MaxMaterializeBatchBytes {
		p.MaterializeBatchBytes = MaxMaterializeBatchBytes
	}
	if p.MaxPrefetchBytes <= 0 {
		p.MaxPrefetchBytes = DefaultMaxPrefetchBytes
	} else if p.MaxPrefetchBytes < MinMaxPrefetchBytes {
		p.MaxPrefetchBytes = MinMaxPrefetchBytes
	} else if p.MaxPrefetchBytes > MaxMaxPrefetchBytes {
		p.MaxPrefetchBytes = MaxMaxPrefetchBytes
	}
	if p.ScanReadWorkers <= 0 {
		p.ScanReadWorkers = DefaultScanReadWorkers
	} else if p.ScanReadWorkers > MaxPerfWorkers {
		p.ScanReadWorkers = MaxPerfWorkers
	}
	if p.MaterializeWriteWorkers <= 0 {
		p.MaterializeWriteWorkers = DefaultMaterializeWriteWorkers
	} else if p.MaterializeWriteWorkers > MaxPerfWorkers {
		p.MaterializeWriteWorkers = MaxPerfWorkers
	}
}

// RemoteConfig describes one configured remote object store.
type RemoteConfig struct {
	URI       string `json:"uri"`
	Endpoint  string `json:"endpoint,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
}

// RepoConfig is .furl/repo.json.
type RepoConfig struct {
	Version          int                     `json:"version"`
	RepoID           string                  `json:"repo_id"`
	Remote           RemoteConfig            `json:"remote"`
	DefaultRemote    string                  `json:"default_remote,omitempty"`
	Remotes          map[string]RemoteConfig `json:"remotes,omitempty"`
	MaxCacheBytes    int64                   `json:"max_cache_bytes"`
	Concurrency      int                     `json:"concurrency"`
	Perf             PerfConfig              `json:"perf"`
	RespectGitignore *bool                   `json:"respect_gitignore,omitempty"`
	RequireSigned    bool                    `json:"require_signed,omitempty"`
}

// ValidateRemoteName checks whether name is a valid remote identifier.
// "remote", "local", and "HEAD" are reserved keywords/source identifiers.
func ValidateRemoteName(name string) error {
	trimmed := strings.Trim(name, " \t\r\n\v\f")
	if trimmed == "" || trimmed != name {
		return fmt.Errorf("workspace: invalid remote name %q", name)
	}
	if name == "remote" || name == "local" || name == "HEAD" {
		return fmt.Errorf("workspace: remote name %q is reserved", name)
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") {
		return fmt.Errorf("workspace: remote name %q cannot start with %q", name, name[:1])
	}
	for _, r := range name {
		ok := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.'
		if !ok {
			return fmt.Errorf("workspace: remote name %q contains invalid character %q", name, r)
		}
	}
	return nil
}

// LookupRemote resolves a remote name ("" or "remote" means the default remote)
// to its config and canonical name.
func (c *RepoConfig) LookupRemote(name string) (RemoteConfig, string, bool) {
	if c == nil {
		return RemoteConfig{}, "", false
	}
	trimmed := strings.Trim(name, " \t\r\n\v\f")
	if trimmed == "" || trimmed == "remote" {
		if c.DefaultRemote != "" {
			if rc, ok := c.Remotes[c.DefaultRemote]; ok && strings.TrimSpace(rc.URI) != "" {
				return rc, c.DefaultRemote, true
			}
		}
		if strings.TrimSpace(c.Remote.URI) != "" {
			def := c.DefaultRemote
			if def == "" {
				def = DefaultRemoteName
			}
			return c.Remote, def, true
		}
		return RemoteConfig{}, "", false
	}
	if rc, ok := c.Remotes[trimmed]; ok && strings.TrimSpace(rc.URI) != "" {
		return rc, trimmed, true
	}
	return RemoteConfig{}, "", false
}

// ShouldRespectGitignore reports whether .gitignore files should be honored
// alongside .furlignore (defaults to true when unset).
func (c *RepoConfig) ShouldRespectGitignore() bool {
	if c == nil || c.RespectGitignore == nil {
		return true
	}
	return *c.RespectGitignore
}

// Normalize fills defaults and keeps the legacy `Remote` field synchronized
// with `Remotes[DefaultRemote]`.
func (c *RepoConfig) Normalize() {
	if c.Version == 0 {
		c.Version = 1
	}
	if c.MaxCacheBytes <= 0 {
		c.MaxCacheBytes = DefaultMaxCacheBytes
	}
	if c.Concurrency <= 0 {
		c.Concurrency = DefaultConcurrency
	}
	c.Perf.Normalize()
	// Strip any blank entries from Remotes.
	for k, v := range c.Remotes {
		if strings.TrimSpace(v.URI) == "" {
			delete(c.Remotes, k)
		}
	}
	if len(c.Remotes) == 0 {
		if strings.TrimSpace(c.Remote.URI) != "" {
			name := c.DefaultRemote
			if name == "" {
				name = DefaultRemoteName
			}
			c.Remotes = map[string]RemoteConfig{name: c.Remote}
			c.DefaultRemote = name
		} else {
			c.Remotes = nil
			c.DefaultRemote = ""
			c.Remote = RemoteConfig{}
		}
		return
	}
	// Ensure DefaultRemote points to an existing remote.
	if _, ok := c.Remotes[c.DefaultRemote]; !ok {
		if _, hasOrigin := c.Remotes[DefaultRemoteName]; hasOrigin {
			c.DefaultRemote = DefaultRemoteName
		} else {
			first := ""
			for k := range c.Remotes {
				if first == "" || k < first {
					first = k
				}
			}
			c.DefaultRemote = first
		}
	}
	c.Remote = c.Remotes[c.DefaultRemote]
}

// MergeRef records a legacy (pre-0.7) pending merge link that will be linked
// as a secondary parent on the next `furl commit`. New merges use PendingMerge.
type MergeRef struct {
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
}

// MergeConflictState records one conflict path in a pending merge.
type MergeConflictState struct {
	Path         string `json:"path"`
	OursStatus   string `json:"ours_status,omitempty"`
	TheirsStatus string `json:"theirs_status,omitempty"`
	Resolved     bool   `json:"resolved,omitempty"`

	// Stamp captures the on-disk regular-file metadata when the conflict was
	// created so status can detect an untouched conflict file without hashing
	// its contents. Zero values (legacy state) fall back to hashing.
	MtimeNS int64  `json:"mtime_ns,omitempty"`
	CtimeNS int64  `json:"ctime_ns,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Inode   int64  `json:"inode,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
}

// PendingMerge records a conflicted merge waiting for conflict resolution.
// While present, mutating commands in the checkout are blocked; resolving the
// last conflict auto-commits the merge, and --abort rolls it back.
type PendingMerge struct {
	Ref       string               `json:"ref"`
	Commit    string               `json:"commit"`
	Base      string               `json:"base,omitempty"`
	Message   string               `json:"message,omitempty"`
	Conflicts []MergeConflictState `json:"conflicts,omitempty"`
	Applied   []string             `json:"applied,omitempty"`
}

// UnresolvedPaths returns conflict paths that have not been accepted yet.
func (m *PendingMerge) UnresolvedPaths() []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, c := range m.Conflicts {
		if !c.Resolved {
			out = append(out, c.Path)
		}
	}
	return out
}

// TouchedPaths returns paths that merge applied or left conflicted.
func (m *PendingMerge) TouchedPaths() []string {
	if m == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(m.Applied)+len(m.Conflicts))
	out := make([]string, 0, len(m.Applied)+len(m.Conflicts))
	for _, p := range m.Applied {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, c := range m.Conflicts {
		if _, ok := seen[c.Path]; ok {
			continue
		}
		seen[c.Path] = struct{}{}
		out = append(out, c.Path)
	}
	return out
}

// ManifestOverride records a manifest-level change for an unmaterialized path
// outside the checkout's sparse view (from `furl merge` or `furl rm`) so the
// next `furl commit` applies it with zero blob downloads.
type ManifestOverride struct {
	Path       string   `json:"path"`
	Deleted    bool     `json:"deleted,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Mode       uint32   `json:"mode,omitempty"`
	Size       int64    `json:"size,omitempty"`
	FileHash   string   `json:"file_hash,omitempty"`
	Chunks     []string `json:"chunks,omitempty"`
	LinkTarget string   `json:"link_target,omitempty"`
}

// CheckoutVersion is the on-disk .furl/checkout.json schema version. Version 2
// renamed the merge "snapshot" fields to "commit"; older state is rejected
// loudly instead of decoding an empty commit hash.
const CheckoutVersion = 2

// CheckoutInfo is .furl/checkout.json for one working directory.
type CheckoutInfo struct {
	Version          int                `json:"version"`
	CheckoutID       string             `json:"checkout_id"`
	RepoRoot         string             `json:"repo_root"`
	Branch           string             `json:"branch"`
	Head             string             `json:"head"`
	ParentBranch     string             `json:"parent_branch,omitempty"`
	View             view.ViewSpec      `json:"view"`
	Merging          []MergeRef         `json:"merging,omitempty"`
	PendingMerge     *PendingMerge      `json:"merge,omitempty"`
	PendingOverrides []ManifestOverride `json:"pending_overrides,omitempty"`
}

// Checkout is a located working directory plus its repo root.
type Checkout struct {
	Dir      string
	RepoRoot string
	Info     CheckoutInfo
}

// Dir returns the .furl directory under repoRoot.
func Dir(repoRoot string) string { return filepath.Join(repoRoot, ".furl") }

// RepoConfigPath is .furl/repo.json.
func RepoConfigPath(repoRoot string) string { return filepath.Join(Dir(repoRoot), "repo.json") }

// CheckoutPath is <dir>/.furl/checkout.json.
func CheckoutPath(dir string) string { return filepath.Join(dir, ".furl", "checkout.json") }

// StatePath is the shared local state cache directory.
func StatePath(repoRoot string) string { return filepath.Join(Dir(repoRoot), "state") }

// StackPath is .furl/stack.json: strictly local branch parent metadata, never
// tracked in commits or uploaded to a remote store.
func StackPath(repoRoot string) string { return filepath.Join(Dir(repoRoot), "stack.json") }

// CacheDir is the shared chunk cache.
func CacheDir(repoRoot string) string { return filepath.Join(Dir(repoRoot), "cache") }

// LocalStoreDir holds unpushed content-addressed objects.
func LocalStoreDir(repoRoot string) string { return filepath.Join(Dir(repoRoot), "local-store") }

// WorkDir is the default parent for branch worktrees.
func WorkDir(repoRoot string) string { return filepath.Join(Dir(repoRoot), "work") }

// MergeDir holds clean base/theirs reference copies inside a checkout while
// reviewing or resolving a `furl merge`. It is never tracked.
func MergeDir(checkoutDir string) string { return filepath.Join(checkoutDir, ".furl", "merge") }

// NewID returns a random identifier with the given prefix.
func NewID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + "_fallback"
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// SaveRepoConfig writes repo.json atomically.
func SaveRepoConfig(repoRoot string, cfg RepoConfig) error {
	cfg.Normalize()
	if err := os.MkdirAll(Dir(repoRoot), 0o755); err != nil {
		return err
	}
	return writeJSON(RepoConfigPath(repoRoot), cfg)
}

// LoadRepoConfig reads repo.json.
func LoadRepoConfig(repoRoot string) (*RepoConfig, error) {
	var cfg RepoConfig
	if err := readJSON(RepoConfigPath(repoRoot), &cfg); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotARepo
		}
		return nil, err
	}
	cfg.Normalize()
	return &cfg, nil
}

// SaveCheckout writes a checkout's metadata.
func SaveCheckout(dir string, info CheckoutInfo) error {
	info.Version = CheckoutVersion
	if err := os.MkdirAll(filepath.Join(dir, ".furl"), 0o755); err != nil {
		return err
	}
	return writeJSON(CheckoutPath(dir), info)
}

// LoadCheckoutFile reads one directory's checkout metadata.
func LoadCheckoutFile(dir string) (*CheckoutInfo, error) {
	var info CheckoutInfo
	if err := readJSON(CheckoutPath(dir), &info); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotARepo
		}
		return nil, err
	}
	if info.Version != CheckoutVersion {
		return nil, fmt.Errorf("workspace: unsupported checkout state version %d in %s (want %d); re-initialize the checkout", info.Version, CheckoutPath(dir), CheckoutVersion)
	}
	if info.RepoRoot == "" {
		info.RepoRoot = dir
	}
	return &info, nil
}

// FindCheckout walks upward from start to the nearest checkout.
func FindCheckout(start string) (*Checkout, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return nil, err
	}
	for {
		if _, statErr := os.Stat(CheckoutPath(dir)); statErr == nil {
			info, err := LoadCheckoutFile(dir)
			if err != nil {
				return nil, err
			}
			return &Checkout{Dir: dir, RepoRoot: info.RepoRoot, Info: *info}, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, ErrNotARepo
		}
		dir = parent
	}
}

// HasRemote reports whether a repo config binds an object store.
func (c *RepoConfig) HasRemote() bool {
	return strings.Trim(c.Remote.URI, " \t\r\n\v\f") != ""
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("workspace: write %s: %w", path, err)
	}
	renamed = true
	return nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
