package diff

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// AdapterFunc renders one file diff. oldPath or newPath is empty for added and
// deleted files respectively. scratch is a directory adapters may use for
// generated assets.
type AdapterFunc func(ctx context.Context, oldPath, newPath, path, scratch string) (*FileDiff, error)

func builtinAdapters() map[string]AdapterFunc {
	return map[string]AdapterFunc{
		"text":        TextAdapter,
		"binary":      BinaryAdapter,
		"csv":         CSVAdapter,
		"ipynb":       IPYNBAdapter,
		"parquet":     ParquetAdapter,
		"sqlite":      SQLiteAdapter,
		"image":       ImageAdapter,
		"safetensors": SafetensorsAdapter,
		"json":        JSONAdapter,
		"svg":         SVGAdapter,
		"audio":       AudioAdapter,
		"archive":     ArchiveAdapter,
		"pdf":         PDFAdapter,
		"npy":         NPYAdapter,
	}
}

// Extract maps a path to a built-in adapter name.
func Extract(path string) string {
	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, ".tar.gz") {
		return "archive"
	}
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".ipynb":
		return "ipynb"
	case ".parquet", ".pq":
		return "parquet"
	case ".sqlite", ".sqlite3", ".db":
		return "sqlite"
	case ".csv", ".tsv":
		return "csv"
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp":
		return "image"
	case ".svg":
		return "svg"
	case ".safetensors":
		return "safetensors"
	case ".json":
		return "json"
	case ".wav", ".flac", ".mp3", ".ogg", ".m4a":
		return "audio"
	case ".zip", ".whl", ".jar", ".tar", ".tgz":
		return "archive"
	case ".pdf":
		return "pdf"
	case ".npy", ".npz":
		return "npy"
	}
	return "text"
}

// Config controls adapter selection.
type Config struct {
	// Commands maps a glob to an explicit plugin executable or builtin:<name>.
	Commands map[string]string
	// Timeout bounds one plugin invocation.
	Timeout time.Duration
	// AllowPlugins permits executing external adapter executables named
	// explicitly in Commands. Repo-tracked configuration must only enable this
	// when explicitly trusted by the user.
	AllowPlugins bool
	// AllowPathPlugins permits auto-discovering furl-diff-<ext> executables on
	// PATH. Repo-tracked configuration must only enable this when explicitly
	// trusted by the user; user-local config alone never enables it.
	AllowPathPlugins bool
}

// IsBuiltinAdapter reports whether name is one of furl's compiled-in adapters.
func IsBuiltinAdapter(name string) bool {
	_, ok := builtinAdapters()[strings.TrimPrefix(name, "builtin:")]
	return ok
}

// builtinCommand resolves cmd when it names a built-in adapter either as
// "builtin:<name>" or as a bare built-in adapter name.
func builtinCommand(cmd string) (name string, fn AdapterFunc, ok bool) {
	if strings.HasPrefix(cmd, "builtin:") {
		name = strings.TrimPrefix(cmd, "builtin:")
		fn, ok = builtinAdapters()[name]
		return name, fn, ok
	}
	if fn, found := builtinAdapters()[cmd]; found {
		return cmd, fn, true
	}
	return "", nil, false
}

// Resolve chooses the adapter for path. It returns either a built-in function
// or the plugin executable path. Commands are evaluated in sorted pattern order
// so resolution is deterministic regardless of Go map iteration order.
func Resolve(path string, cfg Config) (name string, fn AdapterFunc, plugin string, builtin bool) {
	patterns := make([]string, 0, len(cfg.Commands))
	for pattern := range cfg.Commands {
		patterns = append(patterns, pattern)
	}
	sort.Strings(patterns)
	for _, pattern := range patterns {
		cmd := cfg.Commands[pattern]
		match, _ := filepath.Match(pattern, filepath.Base(path))
		if strings.HasPrefix(cmd, "builtin:") {
			if match {
				if bname, f, ok := builtinCommand(cmd); ok {
					return bname, f, "", true
				}
			}
			continue
		}
		if !match {
			continue
		}
		if bname, f, ok := builtinCommand(cmd); ok {
			return bname, f, "", true
		}
		if !cfg.AllowPlugins {
			continue
		}
		return filepath.Base(cmd), nil, cmd, false
	}

	if cfg.AllowPathPlugins {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		if ext != "" {
			if exe, err := exec.LookPath("furl-diff-" + ext); err == nil {
				return "furl-diff-" + ext, nil, exe, false
			}
		}
	}

	name = Extract(path)
	if name == "text" && !looksTextual(path) {
		name = "binary"
	}
	return name, builtinAdapters()[name], "", true
}

func looksTextual(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, _ := f.Read(buf)
	for _, b := range buf[:n] {
		if b == 0 {
			return false
		}
	}
	return true
}

// RunPlugin invokes an external adapter and decodes its JSON reply.
func RunPlugin(ctx context.Context, exe, oldPath, newPath, path, scratch string, timeout time.Duration) (*FileDiff, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, exe,
		"--old", oldPath,
		"--new", newPath,
		"--path", path,
		"--scratch", scratch,
	)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("plugin %s failed: %v (%s)", filepath.Base(exe), err, strings.Trim(stderr.String(), " \t\r\n\v\f"))
	}
	var fd FileDiff
	if err := decodeJSON([]byte(stdout.String()), &fd); err != nil {
		return nil, fmt.Errorf("plugin %s produced invalid JSON: %w", filepath.Base(exe), err)
	}
	if fd.Version == 0 {
		fd.Version = 1
	}
	return &fd, nil
}
