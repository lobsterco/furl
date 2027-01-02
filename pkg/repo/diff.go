package repo

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/diff"
	"github.com/lobsterco/furl/pkg/manifest"
)

const (
	// DefaultMaxRemoteDiffBytes skips downloading unmaterialized remote blobs
	// larger than 50 MiB during `furl diff` unless --download is passed or a
	// header-only adapter (.safetensors / .npy) can diff without full download.
	DefaultMaxRemoteDiffBytes int64 = 50 << 20
	maxHeaderPrefixBytes      int64 = 16 << 20
)

// DiffOptions configures one diff invocation.
type DiffOptions struct {
	From           string
	To             string
	Paths          []string
	Stat           bool
	DownloadRemote bool  // bypass DefaultMaxRemoteDiffBytes and download large remote blobs
	MaxRemoteBytes int64 // override DefaultMaxRemoteDiffBytes (<= 0 uses default)
	Timeout        time.Duration
	ScratchDir     string // optional caller-owned dir for generated diff assets (kept alive for --web)
	// DisablePlugins forces all external diff plugins off regardless of
	// environment, config, or PATH: only compiled-in adapters may run.
	DisablePlugins bool
}

func envAllowsDiffPlugins() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FURL_ALLOW_DIFF_PLUGINS"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func parseDiffTomlAdapters(data []byte, emit func(pattern, value string)) {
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
		emit(strings.Trim(strings.Trim(key, " \t\r\n\v\f"), `"'`), strings.Trim(strings.Trim(value, " \t\r\n\v\f"), `"'`))
	}
}

// loadDiffConfig reads adapter mappings from the repo-tracked .furl/diff.toml
// plus user-local overrides (~/.config/furl/diff.toml and untracked
// .furl/local-diff.toml). Repo-tracked configuration is untrusted: it may only
// select built-in adapters unless FURL_ALLOW_DIFF_PLUGINS=1 is set, and commands
// containing path separators are rejected unconditionally. User-local configs
// are trusted and may override repo entries, but the mere presence of a
// user-local config never unlocks non-builtin entries declared by the
// repo-tracked .furl/diff.toml.
func (r *Repo) loadDiffConfig() diff.Config {
	cfg := diff.Config{Commands: map[string]string{}, Timeout: 30 * time.Second}
	allowTracked := envAllowsDiffPlugins()

	tracked := map[string]string{}
	if data, err := os.ReadFile(filepath.Join(r.RepoRoot, ".furl", "diff.toml")); err == nil {
		parseDiffTomlAdapters(data, func(pattern, value string) {
			if pattern == "" || value == "" {
				return
			}
			// Tracked config never gets to name a path-relative executable.
			if strings.ContainsAny(value, `/\`) {
				return
			}
			tracked[pattern] = value
		})
	}

	user := map[string]string{}
	userHasNonBuiltin := false
	var userPaths []string
	if dir := furlconfig.GlobalDir(); dir != "" {
		userPaths = append(userPaths, filepath.Join(dir, "diff.toml"))
	}
	userPaths = append(userPaths, filepath.Join(r.RepoRoot, ".furl", "local-diff.toml"))
	for _, p := range userPaths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		parseDiffTomlAdapters(data, func(pattern, value string) {
			if pattern == "" || value == "" {
				return
			}
			user[pattern] = value
			if !diff.IsBuiltinAdapter(value) {
				userHasNonBuiltin = true
			}
		})
	}

	for pattern, value := range tracked {
		if !diff.IsBuiltinAdapter(value) && !allowTracked {
			continue
		}
		cfg.Commands[pattern] = value
	}
	for pattern, value := range user {
		cfg.Commands[pattern] = value
	}
	cfg.AllowPlugins = allowTracked || userHasNonBuiltin
	cfg.AllowPathPlugins = allowTracked
	return cfg
}

// Diff computes a semantic diff between two refs (or HEAD and the working tree).
func (r *Repo) Diff(ctx context.Context, opts DiffOptions) (*diff.Report, error) {
	toWorking := opts.To == "" || opts.To == "WORKTREE"

	fromCommit, err := r.resolveCommit(ctx, opts.From)
	if err != nil {
		return nil, err
	}
	fromManifest, fromHash, err := r.manifestAndHash(ctx, fromCommit)
	if err != nil {
		return nil, err
	}

	var changes []manifest.FileChange
	if toWorking {
		// When diffing against HEAD, scan already reconciles the working tree
		// against those exact parent entries, so capture each FileChange during
		// the scan instead of re-decoding the whole left manifest afterward.
		// Other left refs (e.g. remote/main) need a separate entry comparison.
		capture := fromCommit == r.Info.Head
		res, err := r.scan(ctx, nil, nil, true, false, capture)
		if err != nil {
			return nil, err
		}
		if capture {
			changes = res.fileChanges
		} else {
			// Compare the scan result directly against the left-side entries. This
			// avoids encoding/persisting a throwaway working-tree manifest (and its
			// per-object fsyncs) just to diff it: uncommitted manifests must never
			// land in r.Content/.furl/local-store, and no temp store is needed.
			fromEntries, err := manifest.EntriesSealed(ctx, r.Content, fromManifest, r.Cipher)
			if err != nil {
				return nil, err
			}
			changes, err = manifest.DiffEntries(fromEntries, res.entries)
			if err != nil {
				return nil, err
			}
		}
	} else {
		toCommit, err := r.resolveCommit(ctx, opts.To)
		if err != nil {
			return nil, err
		}
		toManifest, toHash, err := r.manifestAndHash(ctx, toCommit)
		if err != nil {
			return nil, err
		}
		changes, err = manifest.DiffManifestsSealed(ctx, r.Content, fromManifest, toManifest, fromHash, toHash, r.Cipher)
		if err != nil {
			return nil, err
		}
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
	if opts.DisablePlugins {
		cfg = disableDiffPlugins(cfg)
	}
	maxRemote := opts.MaxRemoteBytes
	if maxRemote <= 0 {
		maxRemote = DefaultMaxRemoteDiffBytes
	}
	for _, change := range changes {
		fd, err := r.diffOne(ctx, change, toWorking, scratch, cfg, opts.DownloadRemote, maxRemote, opts.DisablePlugins)
		if err != nil {
			return nil, err
		}
		report.Files = append(report.Files, *fd)
	}
	diff.SortFiles(&report)
	return &report, nil
}

// disableDiffPlugins strips every non-builtin adapter and clears both plugin
// flags so only furl's compiled-in adapters can be selected.
func disableDiffPlugins(cfg diff.Config) diff.Config {
	cfg.AllowPlugins = false
	cfg.AllowPathPlugins = false
	clean := make(map[string]string, len(cfg.Commands))
	for pattern, cmd := range cfg.Commands {
		if diff.IsBuiltinAdapter(cmd) {
			clean[pattern] = cmd
		}
	}
	cfg.Commands = clean
	return cfg
}

func (r *Repo) diffOne(ctx context.Context, change manifest.FileChange, toWorking bool, scratch string, cfg diff.Config, downloadRemote bool, maxRemote int64, disablePlugins bool) (*diff.FileDiff, error) {
	var oldPath, newPath string

	if toWorking && change.New != nil {
		candidate, err := safeJoinRepo(r.Dir, change.Path)
		if err != nil {
			return nil, err
		}
		if fi, statErr := os.Lstat(candidate); statErr == nil && fi.Mode().IsRegular() {
			newPath = candidate
		}
	}

	// Fast path 1: header-only semantic diff for multi-chunk .safetensors and
	// .npy files when no custom/external adapter overrides them and neither side
	// is a symlink. Fetches only the leading header chunks instead of
	// downloading multi-GB tensor weights.
	headerKind := headerOnlyAdapterKind(change.Path, cfg, disablePlugins)
	usedHeaderPrefix := false
	eitherSymlink := (change.Old != nil && change.Old.IsSymlink()) || (change.New != nil && change.New.IsSymlink())
	if headerKind != "" && !downloadRemote && !eitherSymlink {
		okHeader := true
		var wroteOldPrefix string
		if change.Old != nil && len(change.Old.Chunks) > 1 {
			p, err := safeJoinRepo(filepath.Join(scratch, "old"), change.Path)
			if err != nil {
				return nil, err
			}
			ok, err := r.writeHeaderPrefix(ctx, p, *change.Old, headerKind)
			if err != nil {
				return nil, err
			}
			if ok {
				oldPath = p
				wroteOldPrefix = p
				usedHeaderPrefix = true
			} else {
				okHeader = false
			}
		}
		if okHeader && change.New != nil && newPath == "" && len(change.New.Chunks) > 1 {
			p, err := safeJoinRepo(filepath.Join(scratch, "new"), change.Path)
			if err != nil {
				return nil, err
			}
			ok, err := r.writeHeaderPrefix(ctx, p, *change.New, headerKind)
			if err != nil {
				if wroteOldPrefix != "" {
					_ = os.Remove(wroteOldPrefix)
				}
				return nil, err
			}
			if ok {
				newPath = p
				usedHeaderPrefix = true
			} else {
				okHeader = false
			}
		}
		if !okHeader {
			if wroteOldPrefix != "" {
				_ = os.Remove(wroteOldPrefix)
			}
			oldPath = ""
			usedHeaderPrefix = false
			if !toWorking {
				newPath = ""
			}
		}
	}

	// Fast path 2: avoid surprise multi-GB downloads for unmaterialized remote
	// blobs unless --download was explicitly passed.
	if !downloadRemote && maxRemote > 0 {
		var remoteBytes int64
		if change.Old != nil && oldPath == "" && r.entryNeedsRemoteFetch(*change.Old) {
			remoteBytes += change.Old.Size
		}
		if change.New != nil && newPath == "" && r.entryNeedsRemoteFetch(*change.New) {
			remoteBytes += change.New.Size
		}
		if remoteBytes > maxRemote {
			return remoteStatDiff(change, maxRemote), nil
		}
	}

	if change.Old != nil && oldPath == "" {
		p, err := safeJoinRepo(filepath.Join(scratch, "old"), change.Path)
		if err != nil {
			return nil, err
		}
		if err := r.writeBlob(ctx, p, *change.Old); err != nil {
			return nil, err
		}
		oldPath = p
	}
	if change.New != nil && newPath == "" {
		p, err := safeJoinRepo(filepath.Join(scratch, "new"), change.Path)
		if err != nil {
			return nil, err
		}
		if err := r.writeBlob(ctx, p, *change.New); err != nil {
			return nil, err
		}
		newPath = p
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
	if usedHeaderPrefix && fd.Adapter == "binary" {
		// Adapter rejected a truncated prefix file and fell back to BinaryAdapter:
		// report true manifest byte sizes everywhere instead of the truncated prefix size.
		var before, after int64
		if change.Old != nil {
			before = change.Old.Size
		}
		if change.New != nil {
			after = change.New.Size
		}
		fd.Summary = fmt.Sprintf("binary %d → %d bytes", before, after)
		fd.Stats = map[string]any{"bytes_before": before, "bytes_after": after}
		fd.Sections = []diff.Section{{
			Kind:  diff.KindKV,
			Title: "Binary",
			Items: []diff.KVItem{
				{Op: "mod", Key: "bytes", OldValue: fmt.Sprint(before), Value: fmt.Sprint(after)},
			},
		}}
		return fd, nil
	}
	if fd.Adapter == "" {
		fd.Adapter = name
	}
	return fd, nil
}

// headerOnlyAdapterKind returns "safetensors" or "npy" when path uses one of
// furl's built-in header-only adapters (and no custom plugin overrides it).
func headerOnlyAdapterKind(path string, cfg diff.Config, disablePlugins bool) string {
	lower := strings.ToLower(path)
	var kind string
	switch {
	case strings.HasSuffix(lower, ".safetensors"):
		kind = "safetensors"
	case strings.HasSuffix(lower, ".npy"):
		kind = "npy"
	default:
		return ""
	}
	base := filepath.Base(path)
	patterns := make([]string, 0, len(cfg.Commands))
	for pattern := range cfg.Commands {
		patterns = append(patterns, pattern)
	}
	sort.Strings(patterns)
	for _, pattern := range patterns {
		cmd := cfg.Commands[pattern]
		match, _ := filepath.Match(pattern, base)
		if !match {
			continue
		}
		if strings.HasPrefix(cmd, "builtin:") {
			if diff.IsBuiltinAdapter(cmd) {
				return ""
			}
			continue
		}
		if diff.IsBuiltinAdapter(cmd) {
			return ""
		}
		if !disablePlugins && cfg.AllowPlugins {
			return ""
		}
	}
	if !disablePlugins && cfg.AllowPathPlugins {
		if _, err := exec.LookPath("furl-diff-" + kind); err == nil {
			return ""
		}
	}
	return kind
}

// writeHeaderPrefix fetches only the leading chunks required to cover the file
// header of a .safetensors or .npy blob (never downloading multi-GB weights).
// Returns (false, nil) when the file is not eligible for a header-only prefix,
// and (false, err) on real fetch/context/filesystem errors.
func (r *Repo) writeHeaderPrefix(ctx context.Context, abs string, e manifest.Entry, kind string) (bool, error) {
	if len(e.Chunks) == 0 || e.IsSymlink() {
		return false, nil
	}
	first, err := r.fetchChunk(ctx, e.Chunks[0])
	if err != nil {
		return false, err
	}
	var need int64
	switch kind {
	case "safetensors":
		if len(first) < 8 {
			return false, nil
		}
		hdrLen := binary.LittleEndian.Uint64(first[:8])
		if hdrLen == 0 || hdrLen > uint64(maxHeaderPrefixBytes-8) {
			return false, nil
		}
		need = 8 + int64(hdrLen)
	case "npy":
		if len(first) < 12 || string(first[:6]) != "\x93NUMPY" {
			return false, nil
		}
		major := first[6]
		var hdrLen uint64
		var baseOff int64
		if major == 1 {
			hdrLen = uint64(binary.LittleEndian.Uint16(first[8:10]))
			baseOff = 10
		} else {
			hdrLen = uint64(binary.LittleEndian.Uint32(first[8:12]))
			baseOff = 12
		}
		// Match NPYAdapter's 1 MiB header cap cleanly.
		if hdrLen == 0 || hdrLen > 1<<20 {
			return false, nil
		}
		need = baseOff + int64(hdrLen)
	default:
		return false, nil
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return false, err
	}
	f, err := os.Create(abs)
	if err != nil {
		return false, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(abs)
		}
	}()

	written, err := f.Write(first)
	if err != nil {
		return false, err
	}
	total := int64(written)
	for i := 1; i < len(e.Chunks) && total < need; i++ {
		data, ferr := r.fetchChunk(ctx, e.Chunks[i])
		if ferr != nil {
			return false, ferr
		}
		n, werr := f.Write(data)
		if werr != nil {
			return false, werr
		}
		total += int64(n)
	}
	if total < need {
		return false, nil
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	cleanup = false
	return true, nil
}

// entryNeedsRemoteFetch reports whether materializing e would require fetching
// chunks from r.Remote (fast O(1) check against local-store packs & chunk cache).
func (r *Repo) entryNeedsRemoteFetch(e manifest.Entry) bool {
	if r.Remote == nil || e.IsSymlink() || len(e.Chunks) == 0 {
		return false
	}
	seenPacks := map[string]bool{}
	localPacksDir := filepath.Join(workspace.LocalStoreDir(r.RepoRoot), "chunks", "packs")
	for _, h := range e.Chunks {
		if _, err := os.Stat(r.Cache.Path(h)); err == nil {
			continue
		}
		loc, ok, err := r.DB.ChunkLocation(h)
		if err != nil || !ok {
			return true
		}
		isLocal, checked := seenPacks[loc.PackHash]
		if !checked {
			_, statErr := os.Stat(filepath.Join(localPacksDir, loc.PackHash+".pack"))
			isLocal = statErr == nil
			seenPacks[loc.PackHash] = isLocal
		}
		if !isLocal {
			return true
		}
	}
	return false
}

func remoteStatDiff(c manifest.FileChange, maxRemote int64) *diff.FileDiff {
	var before, after int64
	if c.Old != nil {
		before = c.Old.Size
	}
	if c.New != nil {
		after = c.New.Size
	}
	summary := fmt.Sprintf("%s → %s (remote blob > %s; pass --download to fetch full diff)",
		formatDiffBytes(before), formatDiffBytes(after), formatDiffBytes(maxRemote))
	fd := diff.NewFileDiff("stat", c.Path, string(c.Kind), summary)
	fd.Stats = map[string]any{
		"bytes_before":            before,
		"bytes_after":             after,
		"skipped_remote_download": true,
	}
	return fd
}

func formatDiffBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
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
