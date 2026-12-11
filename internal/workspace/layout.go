// Package workspace owns the local on-disk layout: the shared .furl cache,
// the SQLite state database, chunk caching, and copy-on-write checkouts.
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

	"github.com/lobsterco/furl/internal/view"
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
)

// RemoteConfig describes the bound remote, if any.
type RemoteConfig struct {
	URI       string `json:"uri"`
	Endpoint  string `json:"endpoint,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
}

// RepoConfig is .furl/repo.json.
type RepoConfig struct {
	Version          int          `json:"version"`
	RepoID           string       `json:"repo_id"`
	Remote           RemoteConfig `json:"remote"`
	MaxCacheBytes    int64        `json:"max_cache_bytes"`
	Concurrency      int          `json:"concurrency"`
	RespectGitignore *bool        `json:"respect_gitignore,omitempty"`
	RequireSigned    bool         `json:"require_signed,omitempty"`
}

// ShouldRespectGitignore reports whether .gitignore files should be honored
// alongside .furlignore (defaults to true when unset).
func (c *RepoConfig) ShouldRespectGitignore() bool {
	if c == nil || c.RespectGitignore == nil {
		return true
	}
	return *c.RespectGitignore
}

// Normalize fills defaults.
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
}

// MergeRef records a branch or snapshot merged into this checkout that will
// be linked as a secondary parent on the next `furl commit`.
type MergeRef struct {
	Ref      string `json:"ref"`
	Snapshot string `json:"snapshot"`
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

// CheckoutInfo is .furl/checkout.json for one working directory.
type CheckoutInfo struct {
	Version          int                `json:"version"`
	CheckoutID       string             `json:"checkout_id"`
	RepoRoot         string             `json:"repo_root"`
	Branch           string             `json:"branch"`
	Head             string             `json:"head"`
	View             view.ViewSpec      `json:"view"`
	Merging          []MergeRef         `json:"merging,omitempty"`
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

// StatePath is the shared SQLite database.
func StatePath(repoRoot string) string { return filepath.Join(Dir(repoRoot), "state.db") }

// CacheDir is the shared chunk cache.
func CacheDir(repoRoot string) string { return filepath.Join(Dir(repoRoot), "cache") }

// LocalStoreDir holds unpushed content-addressed objects.
func LocalStoreDir(repoRoot string) string { return filepath.Join(Dir(repoRoot), "local-store") }

// WorkDir is the default parent for forked checkouts.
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
	if info.Version == 0 {
		info.Version = 1
	}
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
	defer func() { _ = os.Remove(name) }()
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
	return nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
