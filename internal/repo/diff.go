package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/manifest"
)

// DiffOptions configures one diff invocation.
type DiffOptions struct {
	From       string
	To         string
	Paths      []string
	Stat       bool
	Timeout    time.Duration
	ScratchDir string // optional caller-owned dir for generated diff assets (kept alive for --web)
}

// loadDiffConfig reads the optional [adapters] table from .furl/diff.toml.
func (r *Repo) loadDiffConfig() diff.Config {
	cfg := diff.Config{Commands: map[string]string{}, Timeout: 30 * time.Second}
	data, err := os.ReadFile(filepath.Join(r.RepoRoot, ".furl", "diff.toml"))
	if err != nil {
		return cfg
	}
	inAdapters := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.Trim(strings.TrimSuffix(raw, "\r"), " \t\r\n\v\f")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inAdapters = line == "[adapters]"
			continue
		}
		if !inAdapters {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		cfg.Commands[strings.Trim(strings.Trim(key, " \t\r\n\v\f"), `"'`)] = strings.Trim(strings.Trim(value, " \t\r\n\v\f"), `"'`)
	}
	return cfg
}

// Diff computes a semantic diff between two refs (or HEAD and the working tree).
func (r *Repo) Diff(ctx context.Context, opts DiffOptions) (*diff.Report, error) {
	toWorking := opts.To == "" || opts.To == "WORKTREE"

	fromSnap, err := r.resolveSnapshot(ctx, opts.From)
	if err != nil {
		return nil, err
	}
	fromManifest, fromHash, err := r.manifestAndHash(ctx, fromSnap)
	if err != nil {
		return nil, err
	}

	var (
		toManifest *manifest.Manifest
		toHash     string
	)
	if toWorking {
		res, err := r.scan(ctx, nil, nil, true)
		if err != nil {
			return nil, err
		}
		built, err := manifest.BuildWithCipher(res.entries, r.Cipher)
		if err != nil {
			return nil, err
		}
		toManifest = &built.Root
		toHash = built.RootHash
		if len(built.Leaves) > 0 {
			if _, err := manifest.PersistAllSealed(ctx, r.Content, built, r.Cipher); err != nil {
				return nil, err
			}
		}
	} else {
		toSnap, err := r.resolveSnapshot(ctx, opts.To)
		if err != nil {
			return nil, err
		}
		toManifest, toHash, err = r.manifestAndHash(ctx, toSnap)
		if err != nil {
			return nil, err
		}
	}

	changes, err := manifest.DiffManifestsSealed(ctx, r.Content, fromManifest, toManifest, fromHash, toHash, r.Cipher)
	if err != nil {
		return nil, err
	}
	changes = filterChanges(changes, opts.Paths)

	report := diff.Report{Version: 1, From: refLabel(opts.From, "HEAD"), To: refLabel(opts.To, "working-tree")}
	if opts.Stat {
		report.Files = statDiffs(changes)
		diff.SortFiles(&report)
		return &report, nil
	}

	scratch := opts.ScratchDir
	if scratch == "" {
		scratch, err = os.MkdirTemp("", "furl-diff-*")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(scratch) }()
	}

	cfg := r.loadDiffConfig()
	for _, change := range changes {
		fd, err := r.diffOne(ctx, change, toWorking, scratch, cfg)
		if err != nil {
			return nil, err
		}
		report.Files = append(report.Files, *fd)
	}
	diff.SortFiles(&report)
	return &report, nil
}

func (r *Repo) diffOne(ctx context.Context, change manifest.FileChange, toWorking bool, scratch string, cfg diff.Config) (*diff.FileDiff, error) {
	var oldPath, newPath string

	if change.Old != nil {
		p := filepath.Join(scratch, "old", filepath.FromSlash(change.Path))
		if err := r.writeBlob(ctx, p, *change.Old); err != nil {
			return nil, err
		}
		oldPath = p
	}
	if change.New != nil {
		if toWorking {
			candidate := joinRepo(r.Dir, change.Path)
			if fi, statErr := os.Lstat(candidate); statErr == nil && fi.Mode().IsRegular() {
				newPath = candidate
			}
		}
		if newPath == "" {
			p := filepath.Join(scratch, "new", filepath.FromSlash(change.Path))
			if err := r.writeBlob(ctx, p, *change.New); err != nil {
				return nil, err
			}
			newPath = p
		}
	}

	status := string(change.Kind)
	path := change.Path

	name, fn, plugin, builtin := diff.Resolve(pickPath(newPath, oldPath, change.Path), cfg)
	if !builtin {
		fd, err := diff.RunPlugin(ctx, plugin, oldPath, newPath, path, scratch, cfg.Timeout)
		if err == nil {
			fd.Path = path
			fd.Status = status
			return fd, nil
		}
		fd, ferr := diff.BinaryAdapter(ctx, oldPath, newPath, path, scratch)
		if ferr != nil {
			return nil, ferr
		}
		fd.Warning = err.Error()
		return fd, nil
	}
	fd, err := fn(ctx, oldPath, newPath, path, scratch)
	if err != nil {
		return nil, err
	}
	fd.Adapter = name
	return fd, nil
}

// pickPath chooses the path whose extension selects the adapter.
func pickPath(newPath, oldPath, fallback string) string {
	if newPath != "" {
		return newPath
	}
	if oldPath != "" {
		return oldPath
	}
	return fallback
}

func statDiffs(changes []manifest.FileChange) []diff.FileDiff {
	out := make([]diff.FileDiff, 0, len(changes))
	for _, c := range changes {
		var before, after int64
		if c.Old != nil {
			before = c.Old.Size
		}
		if c.New != nil {
			after = c.New.Size
		}
		fd := diff.NewFileDiff("stat", c.Path, string(c.Kind), fmt.Sprintf("%d → %d bytes", before, after))
		fd.Stats = map[string]any{"bytes_before": before, "bytes_after": after}
		out = append(out, *fd)
	}
	return out
}

func filterChanges(changes []manifest.FileChange, paths []string) []manifest.FileChange {
	if len(paths) == 0 {
		return changes
	}
	var out []manifest.FileChange
	for _, c := range changes {
		for _, p := range paths {
			if c.Path == p || strings.HasPrefix(c.Path, strings.TrimSuffix(p, "/")+"/") || matchGlob(p, c.Path) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func matchGlob(pattern, path string) bool {
	if !strings.ContainsAny(pattern, "*?") {
		return false
	}
	ok, err := filepath.Match(pattern, path)
	return err == nil && ok
}

// refLabel names a diff side in the report. The report describes what the user
// asked for, so an omitted left side reads "HEAD" and an omitted right side
// reads "working-tree" — never a resolved hash they did not type.
func refLabel(requested, def string) string {
	if trimmed := strings.Trim(requested, " \t\r\n\v\f"); trimmed != "" {
		return trimmed
	}
	return def
}

// sortEntries is used by callers building display tables.
func sortEntries(entries []manifest.Entry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
}
