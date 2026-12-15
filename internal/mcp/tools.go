package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/diff"
	"github.com/lobsterco/furl/internal/repo"
)

// Content is one MCP tool result content block.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolResult is the MCP tools/call result shape.
type ToolResult struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolsListResult struct {
	Tools []toolDef `json:"tools"`
}

func objectSchema(props map[string]any, required ...string) map[string]any {
	m := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func dirSchemaProp() map[string]any {
	return map[string]any{
		"type":        "string",
		"description": "Repository or working directory (defaults to the server working directory).",
	}
}

func toolDefinitions() []toolDef {
	return []toolDef{
		{
			Name:        "furl_status",
			Description: "Show uncommitted working-tree changes, active sparse view, and current branch/HEAD of a furl repository.",
			InputSchema: objectSchema(map[string]any{
				"dir": dirSchemaProp(),
			}),
		},
		{
			Name:        "furl_log",
			Description: "Return recent furl commits (newest first) with hash, subject/body, author, timestamp, metadata, and signing state.",
			InputSchema: objectSchema(map[string]any{
				"dir": dirSchemaProp(),
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     100,
					"default":     20,
					"description": "Maximum number of commits to return (default 20, max 100).",
				},
			}),
		},
		{
			Name:        "furl_ls",
			Description: "List Prolly manifest entries tracked at a ref without hydrating blob contents.",
			InputSchema: objectSchema(map[string]any{
				"dir": dirSchemaProp(),
				"prefix": map[string]any{
					"type":        "string",
					"description": "Optional repository-relative directory or path prefix.",
				},
				"ref": map[string]any{
					"type":        "string",
					"default":     "HEAD",
					"description": "Ref to inspect (branch, tag, snapshot hash, or HEAD).",
				},
				"recursive": map[string]any{
					"type":        "boolean",
					"default":     false,
					"description": "List all nested entries verbatim instead of collapsing directories.",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     1000,
					"default":     200,
					"description": "Maximum number of entries to return (default 200, max 1000).",
				},
			}),
		},
		{
			Name:        "furl_diff",
			Description: "Compute a structured DiffReport v1 between two refs, or between HEAD and the working tree, using furl's built-in semantic diff adapters (text, CSV, parquet, safetensors, SQLite, IPYNB, JSON, images, etc.). External/plugin adapters are never executed.",
			InputSchema: objectSchema(map[string]any{
				"dir": dirSchemaProp(),
				"from": map[string]any{
					"type":        "string",
					"default":     "HEAD",
					"description": "Base ref (default HEAD).",
				},
				"to": map[string]any{
					"type":        "string",
					"description": "Target ref (default: working tree).",
				},
				"paths": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional repository-relative path/glob filters.",
				},
			}),
		},
		{
			Name:        "furl_commit",
			Description: "Record a new snapshot of the working tree in a furl repository.",
			InputSchema: objectSchema(map[string]any{
				"dir": dirSchemaProp(),
				"message": map[string]any{
					"type":        "string",
					"description": "Commit message (required).",
				},
				"paths": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional repository-relative paths to commit; omit to commit all changes.",
				},
				"meta": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
					"description":          "Optional key/value metadata (like furl commit -k).",
				},
				"sign": map[string]any{
					"type":        "boolean",
					"description": "Explicitly sign (true) or do not sign (false) this commit; omit to use repository config.",
				},
			}, "message"),
		},
		{
			Name:        "furl_hub_pr_list",
			Description: "List pull requests on a furl Hub repository using its configured Hub remote (or an explicit remote/url) and saved credentials.",
			InputSchema: objectSchema(map[string]any{
				"dir":    dirSchemaProp(),
				"state":  map[string]any{"type": "string", "enum": []string{"open", "merged", "closed", "all"}, "default": "open", "description": "PR state filter (default open)."},
				"remote": map[string]any{"type": "string", "description": "Configured remote name (default: Hub remote)."},
				"url":    map[string]any{"type": "string", "description": "Explicit Hub repository URL (https://<host>/<owner>/<repo>)."},
			}),
		},
		{
			Name:        "furl_hub_pr_view",
			Description: "Show a single pull request (including comments and merge status) from a furl Hub repository.",
			InputSchema: objectSchema(map[string]any{
				"dir":    dirSchemaProp(),
				"number": map[string]any{"type": "integer", "minimum": 1, "description": "Pull request number."},
				"remote": map[string]any{"type": "string", "description": "Configured remote name (default: Hub remote)."},
				"url":    map[string]any{"type": "string", "description": "Explicit Hub repository URL (https://<host>/<owner>/<repo>)."},
			}, "number"),
		},
		{
			Name:        "furl_hub_pr_comment",
			Description: "Add a comment to a pull request on a furl Hub repository.",
			InputSchema: objectSchema(map[string]any{
				"dir":    dirSchemaProp(),
				"number": map[string]any{"type": "integer", "minimum": 1, "description": "Pull request number."},
				"body":   map[string]any{"type": "string", "description": "Comment body."},
				"remote": map[string]any{"type": "string", "description": "Configured remote name (default: Hub remote)."},
				"url":    map[string]any{"type": "string", "description": "Explicit Hub repository URL (https://<host>/<owner>/<repo>)."},
			}, "number", "body"),
		},
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (res ToolResult) {
	defer func() {
		if rec := recover(); rec != nil {
			s.logf("furl mcp: tool %s panicked: %v", name, rec)
			res = toolError("tool %s failed unexpectedly: %v", name, rec)
		}
	}()
	switch name {
	case "furl_status":
		return s.toolStatus(ctx, rawArgs)
	case "furl_log":
		return s.toolLog(ctx, rawArgs)
	case "furl_ls":
		return s.toolLS(ctx, rawArgs)
	case "furl_diff":
		return s.toolDiff(ctx, rawArgs)
	case "furl_commit":
		return s.toolCommit(ctx, rawArgs)
	case "furl_hub_pr_list":
		return s.toolPRList(ctx, rawArgs)
	case "furl_hub_pr_view":
		return s.toolPRView(ctx, rawArgs)
	case "furl_hub_pr_comment":
		return s.toolPRComment(ctx, rawArgs)
	default:
		return toolError("unknown tool %q (use tools/list to discover available tools)", name)
	}
}

func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func toolError(format string, args ...any) ToolResult {
	return ToolResult{
		Content: []Content{{Type: "text", Text: fmt.Sprintf(format, args...)}},
		IsError: true,
	}
}

func textResult(text string) ToolResult {
	return ToolResult{
		Content: []Content{{Type: "text", Text: text}},
		IsError: false,
	}
}

func jsonResult(v any) ToolResult {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolError("encode result: %v", err)
	}
	if len(data) > maxToolOutputBytes {
		return toolError("result exceeds %d bytes; narrow the request (e.g. paths or limit)", maxToolOutputBytes)
	}
	return textResult(string(data))
}

func prettyJSONResult(data []byte) ToolResult {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return textResult("{}")
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, trimmed, "", "  "); err != nil {
		text := string(trimmed)
		if len(text) > maxToolOutputBytes {
			return toolError("result exceeds %d bytes; narrow the request", maxToolOutputBytes)
		}
		return textResult(text)
	}
	text := strings.TrimSpace(buf.String())
	if len(text) > maxToolOutputBytes {
		return toolError("result exceeds %d bytes; narrow the request", maxToolOutputBytes)
	}
	return textResult(text)
}

func (s *Server) openRepo(dir string) (*repo.Repo, error) {
	target := strings.TrimSpace(dir)
	if target == "" {
		target = s.Dir
	}
	if target == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		target = wd
	}
	if !filepath.IsAbs(target) {
		base := s.Dir
		if base == "" {
			base, _ = os.Getwd()
		}
		target = filepath.Join(base, target)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return nil, err
	}
	r, err := repo.Open(abs)
	if err != nil {
		return nil, fmt.Errorf("open repository at %s: %w", abs, err)
	}
	return r, nil
}

func clampLimit(value, def, max int) (int, error) {
	if value < 0 {
		return 0, fmt.Errorf("limit must be positive")
	}
	if value == 0 {
		return def, nil
	}
	if value > max {
		return max, nil
	}
	return value, nil
}

func shortHash(hash string) string {
	if len(hash) <= 12 {
		return hash
	}
	return hash[:12]
}

func (s *Server) toolStatus(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir string `json:"dir"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	r, err := s.openRepo(args.Dir)
	if err != nil {
		return toolError("%v", err)
	}
	defer func() { _ = r.Close() }()

	res, err := r.Status(ctx)
	if err != nil {
		return toolError("status: %v", err)
	}
	out := struct {
		Branch   string   `json:"branch"`
		Head     string   `json:"head"`
		View     string   `json:"view"`
		Added    []string `json:"added"`
		Modified []string `json:"modified"`
		Deleted  []string `json:"deleted"`
		Clean    bool     `json:"clean"`
	}{
		Branch:   res.Branch,
		Head:     res.Head,
		View:     res.View,
		Added:    []string{},
		Modified: []string{},
		Deleted:  []string{},
		Clean:    len(res.Changes) == 0 && len(res.Collisions) == 0,
	}
	for _, c := range res.Changes {
		switch c.Status {
		case repo.StatusAdded:
			out.Added = append(out.Added, c.Path)
		case repo.StatusDeleted:
			out.Deleted = append(out.Deleted, c.Path)
		default:
			out.Modified = append(out.Modified, c.Path)
		}
	}
	return jsonResult(out)
}

func (s *Server) toolLog(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir   string `json:"dir"`
		Limit int    `json:"limit"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	limit, err := clampLimit(args.Limit, 20, 100)
	if err != nil {
		return toolError("%v", err)
	}
	r, err := s.openRepo(args.Dir)
	if err != nil {
		return toolError("%v", err)
	}
	defer func() { _ = r.Close() }()

	entries, err := r.Log(ctx, limit)
	if err != nil {
		return toolError("log: %v", err)
	}
	type logEntryOut struct {
		Hash      string            `json:"hash"`
		ShortHash string            `json:"short_hash"`
		Subject   string            `json:"subject"`
		Body      string            `json:"body"`
		Author    string            `json:"author"`
		CreatedAt string            `json:"created_at"`
		Meta      map[string]string `json:"meta"`
		Signed    bool              `json:"signed"`
	}
	out := struct {
		Commits []logEntryOut `json:"commits"`
		Count   int           `json:"count"`
	}{
		Commits: make([]logEntryOut, 0, len(entries)),
	}
	for _, e := range entries {
		subject, body, _ := strings.Cut(e.Message, "\n")
		meta := e.Meta
		if meta == nil {
			meta = map[string]string{}
		}
		out.Commits = append(out.Commits, logEntryOut{
			Hash:      e.Hash,
			ShortHash: shortHash(e.Hash),
			Subject:   subject,
			Body:      strings.TrimSpace(body),
			Author:    e.Author,
			CreatedAt: e.CreatedAt.UTC().Format(time.RFC3339),
			Meta:      meta,
			Signed:    e.Signed,
		})
	}
	out.Count = len(out.Commits)
	return jsonResult(out)
}

type lsEntry struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	FileHash   string `json:"file_hash,omitempty"`
	Mode       uint32 `json:"mode,omitempty"`
	LinkTarget string `json:"link_target,omitempty"`
	Files      int    `json:"files,omitempty"`
}

func (s *Server) toolLS(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir       string `json:"dir"`
		Prefix    string `json:"prefix"`
		Ref       string `json:"ref"`
		Recursive bool   `json:"recursive"`
		Limit     int    `json:"limit"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	limit, err := clampLimit(args.Limit, 200, 1000)
	if err != nil {
		return toolError("%v", err)
	}
	ref := strings.TrimSpace(args.Ref)
	if ref == "" {
		ref = "HEAD"
	}
	prefix := filepath.ToSlash(strings.TrimSpace(args.Prefix))
	prefix = strings.TrimPrefix(prefix, "./")
	prefix = strings.Trim(prefix, "/")
	if prefix == "." {
		prefix = ""
	}

	r, err := s.openRepo(args.Dir)
	if err != nil {
		return toolError("%v", err)
	}
	defer func() { _ = r.Close() }()

	entries, err := r.Tree(ctx, ref, prefix)
	if err != nil {
		return toolError("ls: %v", err)
	}
	base := prefix
	if base != "" {
		base += "/"
	}
	kept := make([]lsEntry, 0, len(entries))
	if args.Recursive {
		for _, e := range entries {
			if prefix != "" && e.Path != prefix && !strings.HasPrefix(e.Path, base) {
				continue
			}
			kept = append(kept, lsEntry{
				Path:       e.Path,
				Kind:       e.NormalizedKind(),
				Size:       e.Size,
				FileHash:   e.FileHash,
				Mode:       e.Mode,
				LinkTarget: e.LinkTarget,
			})
		}
	} else {
		dirs := map[string]*lsEntry{}
		var files []lsEntry
		for _, e := range entries {
			if prefix != "" && e.Path != prefix && !strings.HasPrefix(e.Path, base) {
				continue
			}
			if prefix != "" && e.Path == prefix {
				files = append(files, lsEntry{
					Path:       e.Path,
					Kind:       e.NormalizedKind(),
					Size:       e.Size,
					FileHash:   e.FileHash,
					Mode:       e.Mode,
					LinkTarget: e.LinkTarget,
				})
				continue
			}
			rel := strings.TrimPrefix(e.Path, base)
			if idx := strings.IndexByte(rel, '/'); idx >= 0 {
				name := rel[:idx]
				agg, ok := dirs[name]
				if !ok {
					dirPath := name
					if prefix != "" {
						dirPath = base + name
					}
					agg = &lsEntry{Path: dirPath, Kind: "dir"}
					dirs[name] = agg
				}
				agg.Size += e.Size
				agg.Files++
				continue
			}
			files = append(files, lsEntry{
				Path:       e.Path,
				Kind:       e.NormalizedKind(),
				Size:       e.Size,
				FileHash:   e.FileHash,
				Mode:       e.Mode,
				LinkTarget: e.LinkTarget,
			})
		}
		for _, d := range dirs {
			kept = append(kept, *d)
		}
		kept = append(kept, files...)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Path < kept[j].Path })
	total := len(kept)
	truncated := false
	if len(kept) > limit {
		kept = kept[:limit]
		truncated = true
	}
	if kept == nil {
		kept = []lsEntry{}
	}
	out := struct {
		Ref       string    `json:"ref"`
		Prefix    string    `json:"prefix"`
		Recursive bool      `json:"recursive"`
		Total     int       `json:"total"`
		Truncated bool      `json:"truncated"`
		Entries   []lsEntry `json:"entries"`
	}{
		Ref:       ref,
		Prefix:    prefix,
		Recursive: args.Recursive,
		Total:     total,
		Truncated: truncated,
		Entries:   kept,
	}
	return jsonResult(out)
}

func parseDiffAdapterConfig(data []byte) map[string]string {
	out := map[string]string{}
	inAdapters := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.Trim(strings.TrimSuffix(rawLine, "\r"), " \t\r\n\v\f")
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
		key = strings.Trim(strings.Trim(key, " \t\r\n\v\f"), `"'`)
		value = strings.Trim(strings.Trim(value, " \t\r\n\v\f"), `"'`)
		if key != "" && value != "" {
			out[key] = value
		}
	}
	return out
}

// guardNoPlugins refuses to run furl_diff when repository-local diff adapter
// configuration points at an external executable. Personal CLI configs
// (~/.config/furl/diff.toml) are ignored rather than rejected: toolDiff also
// sets DiffOptions.DisablePlugins so no plugin can execute regardless.
func guardNoPlugins(r *repo.Repo) error {
	paths := []string{
		filepath.Join(r.RepoRoot, ".furl", "diff.toml"),
		filepath.Join(r.RepoRoot, ".furl", "local-diff.toml"),
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for pattern, value := range parseDiffAdapterConfig(data) {
			if !diff.IsBuiltinAdapter(value) {
				return fmt.Errorf("refuses to execute external diff adapter (pattern %q -> %q in %s); only built-in adapters are supported over MCP", pattern, value, p)
			}
		}
	}
	return nil
}

func (s *Server) toolDiff(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir   string   `json:"dir"`
		From  string   `json:"from"`
		To    string   `json:"to"`
		Paths []string `json:"paths"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	r, err := s.openRepo(args.Dir)
	if err != nil {
		return toolError("%v", err)
	}
	defer func() { _ = r.Close() }()

	paths, err := resolveRepoPaths(r, args.Paths)
	if err != nil {
		return toolError("%v", err)
	}
	if err := guardNoPlugins(r); err != nil {
		return toolError("%v", err)
	}
	report, err := r.Diff(ctx, repo.DiffOptions{
		From:           strings.TrimSpace(args.From),
		To:             strings.TrimSpace(args.To),
		Paths:          paths,
		DisablePlugins: true,
	})
	if err != nil {
		return toolError("diff: %v", err)
	}
	return jsonResult(report)
}

func (s *Server) toolCommit(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir     string            `json:"dir"`
		Message string            `json:"message"`
		Paths   []string          `json:"paths"`
		Meta    map[string]string `json:"meta"`
		Sign    *bool             `json:"sign"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	if strings.TrimSpace(args.Message) == "" {
		return toolError(`parameter "message" is required`)
	}
	r, err := s.openRepo(args.Dir)
	if err != nil {
		return toolError("%v", err)
	}
	defer func() { _ = r.Close() }()

	paths, err := resolveRepoPaths(r, args.Paths)
	if err != nil {
		return toolError("%v", err)
	}
	hash, err := r.CommitWithOptions(ctx, repo.CommitOptions{
		Message: args.Message,
		Meta:    args.Meta,
		Paths:   paths,
		Sign:    args.Sign,
	})
	if errors.Is(err, repo.ErrNothingToDo) {
		branch := r.Info.Branch
		out := struct {
			Hash      string `json:"hash"`
			ShortHash string `json:"short_hash"`
			Branch    string `json:"branch"`
			Message   string `json:"message"`
			Summary   string `json:"summary"`
			Committed bool   `json:"committed"`
		}{
			Branch:    branch,
			Message:   args.Message,
			Summary:   "nothing to commit",
			Committed: false,
		}
		return jsonResult(out)
	}
	if err != nil {
		return toolError("commit: %v", err)
	}
	branch := r.Info.Branch
	label := branch
	if label == "" {
		label = "detached"
	}
	out := struct {
		Hash      string `json:"hash"`
		ShortHash string `json:"short_hash"`
		Branch    string `json:"branch"`
		Message   string `json:"message"`
		Summary   string `json:"summary"`
		Committed bool   `json:"committed"`
	}{
		Hash:      hash,
		ShortHash: shortHash(hash),
		Branch:    branch,
		Message:   args.Message,
		Summary:   fmt.Sprintf("[%s] %s", label, shortHash(hash)),
		Committed: true,
	}
	return jsonResult(out)
}

// resolveRepoPaths converts tool-supplied paths into repository-relative slash
// paths. An empty result means the entire repository.
func resolveRepoPaths(r *repo.Repo, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	checkoutAbs := r.Dir
	if resolved, err := filepath.EvalSymlinks(checkoutAbs); err == nil {
		checkoutAbs = resolved
	}
	var out []string
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if filepath.IsAbs(p) {
			target := p
			if resolved, err := filepath.EvalSymlinks(target); err == nil {
				target = resolved
			}
			rel, err := filepath.Rel(checkoutAbs, target)
			if err != nil {
				return nil, err
			}
			p = filepath.ToSlash(rel)
		} else {
			p = filepath.ToSlash(p)
		}
		p = strings.TrimPrefix(p, "./")
		p = strings.Trim(p, "/")
		p = path.Clean(p)
		if p == "" || p == "." {
			return nil, nil
		}
		if p == ".." || strings.HasPrefix(p, "../") {
			return nil, fmt.Errorf("path %q is outside repository root %s", p, r.Dir)
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
