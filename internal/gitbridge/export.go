package gitbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
)

// ExportOptions configures `Export` (furl -> Git).
type ExportOptions struct {
	OutDir      string   // destination directory for exported Git repository
	Branches    []string // optional branch filter; empty exports all local branches
	IncludeTags bool     // export refs/tags/*
	Bare        bool     // create a bare Git repository (no working-tree checkout)
	MaxFileSize int64    // optional max regular file size in bytes (0 = unlimited); larger files skipped
}

// ExportReport summarizes a completed furl -> Git export.
type ExportReport struct {
	OutDir          string            `json:"out_dir"`
	DefaultBranch   string            `json:"default_branch"`
	CommitsExported int               `json:"commits_exported"`
	BlobsEmitted    int               `json:"blobs_emitted"`
	SkippedLarge    int               `json:"skipped_large,omitempty"`
	Branches        map[string]string `json:"branches"` // branch -> exported git commit SHA
	Tags            map[string]string `json:"tags,omitempty"`
	Duration        time.Duration     `json:"duration"`
}

// Export writes furl branch/tag history into a new Git repository via
// `git fast-import`, preserving exact commit DAG topology (including root/orphan
// commits, 2-parent and octopus merges), authors, timestamps, messages, file
// modes (`0644`/`0755`), symlinks, and exact file bytes.
func Export(ctx context.Context, r *repo.Repo, opts ExportOptions) (*ExportReport, error) {
	started := time.Now()
	if strings.TrimSpace(opts.OutDir) == "" {
		return nil, fmt.Errorf("gitbridge: output directory is required")
	}

	// 1. Collect branch & tag refs from the furl repository.
	allBranches, err := manifest.ListBranches(ctx, r.Local)
	if err != nil {
		return nil, err
	}
	selectedBranches := map[string]string{}
	if len(opts.Branches) > 0 {
		for _, b := range opts.Branches {
			ref, ok := allBranches[b]
			if !ok {
				return nil, fmt.Errorf("gitbridge: furl branch %q not found", b)
			}
			selectedBranches[b] = ref.Commit
		}
	} else {
		for b, ref := range allBranches {
			selectedBranches[b] = ref.Commit
		}
	}

	selectedTags := map[string]string{}
	if opts.IncludeTags {
		tags, err := manifest.ListTags(ctx, r.Local)
		if err != nil {
			return nil, err
		}
		for tg, ref := range tags {
			selectedTags[tg] = ref.Commit
		}
	}
	if len(selectedBranches) == 0 && len(selectedTags) == 0 {
		return nil, fmt.Errorf("gitbridge: no branches or tags to export")
	}

	// 2. Walk reachable commit DAG and topologically sort parents before children.
	commits := map[string]*manifest.Commit{}
	var order []string
	visiting := map[string]bool{}
	visited := map[string]bool{}
	var dfs func(hash string) error
	dfs = func(hash string) error {
		if hash == "" || visited[hash] {
			return nil
		}
		if visiting[hash] {
			return fmt.Errorf("gitbridge: cycle detected at commit %s", hash)
		}
		visiting[hash] = true
		s, err := manifest.ReadCommitSealed(ctx, r.Content, hash, r.Cipher)
		if err != nil {
			return fmt.Errorf("gitbridge: read commit %s: %w", hash, err)
		}
		commits[hash] = s
		for _, p := range s.Parents {
			if err := dfs(p); err != nil {
				return err
			}
		}
		visiting[hash] = false
		visited[hash] = true
		order = append(order, hash)
		return nil
	}

	branchNames := sortedKeys(selectedBranches)
	for _, b := range branchNames {
		if err := dfs(selectedBranches[b]); err != nil {
			return nil, err
		}
	}
	tagNames := sortedKeys(selectedTags)
	for _, tg := range tagNames {
		if err := dfs(selectedTags[tg]); err != nil {
			return nil, err
		}
	}

	// 3. Guard against clobbering a non-empty directory / existing Git repo, then initialize.
	if entries, err := os.ReadDir(opts.OutDir); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("gitbridge: output directory %q already exists and is not empty", opts.OutDir)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return nil, err
	}
	initArgs := []string{"init"}
	if opts.Bare {
		initArgs = append(initArgs, "--bare")
	}
	if _, err := runGit(ctx, opts.OutDir, initArgs...); err != nil {
		return nil, fmt.Errorf("gitbridge: git init: %w", err)
	}

	// 4. Stream blobs, commits, branches, and tags into `git fast-import`.
	cmd := exec.CommandContext(ctx, "git", "-C", opts.OutDir, "fast-import", "--quiet")
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return nil, err
	}

	w := bufio.NewWriterSize(stdinPipe, 256<<10)
	nextMark := 1
	allocMark := func() int {
		m := nextMark
		nextMark++
		return m
	}

	blobMarks := map[string]int{} // dedup key -> fast-import mark
	commitMarks := map[string]int{}
	rep := &ExportReport{
		OutDir:   opts.OutDir,
		Branches: map[string]string{},
		Tags:     map[string]string{},
	}

	const tmpRef = "refs/furl-export/tmp"

	for _, commitHash := range order {
		if ctx.Err() != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, ctx.Err()
		}
		commit := commits[commitHash]
		m, err := manifest.LoadSealed(ctx, r.Content, commit.Manifest, r.Cipher)
		if err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, fmt.Errorf("gitbridge: load manifest %s: %w", commit.Manifest, err)
		}
		entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
		if err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, fmt.Errorf("gitbridge: read manifest entries %s: %w", commit.Manifest, err)
		}

		// Emit any unseen blobs before emitting the commit referencing them.
		type fileOp struct {
			mode string
			mark int
			path string
		}
		ops := make([]fileOp, 0, len(entries))
		for _, e := range entries {
			if !e.IsSymlink() && opts.MaxFileSize > 0 && e.Size > opts.MaxFileSize {
				rep.SkippedLarge++
				continue
			}
			var (
				dedupKey string
				modeStr  string
			)
			if e.IsSymlink() {
				dedupKey = "sym:" + e.LinkTarget
				modeStr = "120000"
			} else {
				dedupKey = "file:" + e.FileHash
				if e.Mode&0o111 != 0 {
					modeStr = "100755"
				} else {
					modeStr = "100644"
				}
			}
			bm, ok := blobMarks[dedupKey]
			if !ok {
				data, err := r.ReadEntry(ctx, e)
				if err != nil {
					_ = stdinPipe.Close()
					_ = cmd.Wait()
					return nil, fmt.Errorf("gitbridge: read entry %s: %w", e.Path, err)
				}
				bm = allocMark()
				if _, err := fmt.Fprintf(w, "blob\nmark :%d\ndata %d\n", bm, len(data)); err != nil {
					_ = stdinPipe.Close()
					_ = cmd.Wait()
					return nil, err
				}
				if _, err := w.Write(data); err != nil {
					_ = stdinPipe.Close()
					_ = cmd.Wait()
					return nil, err
				}
				if err := w.WriteByte('\n'); err != nil {
					_ = stdinPipe.Close()
					_ = cmd.Wait()
					return nil, err
				}
				blobMarks[dedupKey] = bm
				rep.BlobsEmitted++
			}
			ops = append(ops, fileOp{mode: modeStr, mark: bm, path: e.Path})
		}

		// Clear tmpRef before any 0-parent root/orphan commit so fast-import does
		// not implicitly attach the previous tmpRef commit as a parent.
		if len(commit.Parents) == 0 {
			if _, err := fmt.Fprintf(w, "reset %s\n\n", tmpRef); err != nil {
				_ = stdinPipe.Close()
				_ = cmd.Wait()
				return nil, err
			}
		}

		cm := allocMark()
		commitMarks[commitHash] = cm

		authorName, authorEmail := resolveCommitAuthor(commit)
		authorTZ := "+0000"
		if tz := commit.Meta["git_author_tz"]; isValidGitTZ(tz) {
			authorTZ = tz
		}
		authorUnix := commit.CreatedAt.Unix()

		committerName, committerEmail := authorName, authorEmail
		committerUnix, committerTZ := authorUnix, authorTZ
		if rawC := commit.Meta["git_committer"]; rawC != "" {
			cn, ce := furlconfig.ParseAuthorString(rawC)
			committerName = sanitizeGitIdentField(cn)
			committerEmail = sanitizeGitIdentField(ce)
			if ct, err := strconv.ParseInt(commit.Meta["git_committer_time"], 10, 64); err == nil {
				committerUnix = ct
			}
			if ctz := commit.Meta["git_committer_tz"]; isValidGitTZ(ctz) {
				committerTZ = ctz
			}
		}

		if _, err := fmt.Fprintf(w, "commit %s\nmark :%d\n", tmpRef, cm); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
		if _, err := fmt.Fprintf(w, "author %s <%s> %d %s\n", authorName, authorEmail, authorUnix, authorTZ); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
		if _, err := fmt.Fprintf(w, "committer %s <%s> %d %s\n", committerName, committerEmail, committerUnix, committerTZ); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
		msgBytes := []byte(commit.Message)
		if _, err := fmt.Fprintf(w, "data %d\n", len(msgBytes)); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
		if _, err := w.Write(msgBytes); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
		if err := w.WriteByte('\n'); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}

		for idx, p := range commit.Parents {
			pm, ok := commitMarks[p]
			if !ok {
				_ = stdinPipe.Close()
				_ = cmd.Wait()
				return nil, fmt.Errorf("gitbridge: missing mark for parent %s", p)
			}
			if idx == 0 {
				if _, err := fmt.Fprintf(w, "from :%d\n", pm); err != nil {
					_ = stdinPipe.Close()
					_ = cmd.Wait()
					return nil, err
				}
			} else {
				if _, err := fmt.Fprintf(w, "merge :%d\n", pm); err != nil {
					_ = stdinPipe.Close()
					_ = cmd.Wait()
					return nil, err
				}
			}
		}

		if _, err := w.WriteString("deleteall\n"); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
		for _, op := range ops {
			if _, err := fmt.Fprintf(w, "M %s :%d %s\n", op.mode, op.mark, fastImportQuotePath(op.path)); err != nil {
				_ = stdinPipe.Close()
				_ = cmd.Wait()
				return nil, err
			}
		}
		if rawSubs := commit.Meta["git_submodules"]; rawSubs != "" {
			var subs map[string]string
			if err := json.Unmarshal([]byte(rawSubs), &subs); err == nil {
				for _, subPath := range sortedKeys(subs) {
					if _, err := fmt.Fprintf(w, "M 160000 %s %s\n", subs[subPath], fastImportQuotePath(subPath)); err != nil {
						_ = stdinPipe.Close()
						_ = cmd.Wait()
						return nil, err
					}
				}
			}
		}
		if err := w.WriteByte('\n'); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
		rep.CommitsExported++
	}

	// Emit branch & tag refs pointing at their exact exported commit marks.
	for _, b := range branchNames {
		cm := commitMarks[selectedBranches[b]]
		if _, err := fmt.Fprintf(w, "reset refs/heads/%s\nfrom :%d\n\n", b, cm); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
	}
	for _, tg := range tagNames {
		cm := commitMarks[selectedTags[tg]]
		if _, err := fmt.Fprintf(w, "reset refs/tags/%s\nfrom :%d\n\n", tg, cm); err != nil {
			_ = stdinPipe.Close()
			_ = cmd.Wait()
			return nil, err
		}
	}

	if err := w.Flush(); err != nil {
		_ = stdinPipe.Close()
		_ = cmd.Wait()
		return nil, err
	}
	if err := stdinPipe.Close(); err != nil {
		_ = cmd.Wait()
		return nil, err
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("gitbridge: git fast-import failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	// Remove temporary build ref.
	_, _ = runGit(ctx, opts.OutDir, "update-ref", "-d", tmpRef)

	// Record exported Git SHAs for branches & tags.
	exportedBranches, err := listGitBranches(ctx, opts.OutDir)
	if err != nil {
		return nil, err
	}
	for _, b := range branchNames {
		rep.Branches[b] = exportedBranches[b]
	}
	if opts.IncludeTags {
		exportedTags, err := listGitTags(ctx, opts.OutDir)
		if err != nil {
			return nil, err
		}
		for _, tg := range tagNames {
			rep.Tags[tg] = exportedTags[tg]
		}
	}

	// Point HEAD at active branch and check out working tree when not bare.
	defBranch := ""
	if _, ok := selectedBranches[r.Info.Branch]; ok {
		defBranch = r.Info.Branch
	} else if _, ok := selectedBranches["main"]; ok {
		defBranch = "main"
	} else if len(branchNames) > 0 {
		defBranch = branchNames[0]
	}
	rep.DefaultBranch = defBranch
	if defBranch != "" {
		if _, err := runGit(ctx, opts.OutDir, "symbolic-ref", "HEAD", "refs/heads/"+defBranch); err != nil {
			return nil, err
		}
		if !opts.Bare {
			if _, err := runGit(ctx, opts.OutDir, "checkout", "-f", "HEAD"); err != nil {
				return nil, fmt.Errorf("gitbridge: checkout HEAD: %w", err)
			}
		}
	}

	rep.Duration = time.Since(started)
	return rep, nil
}

func resolveCommitAuthor(s *manifest.Commit) (string, string) {
	name := s.AuthorName
	email := s.AuthorEmail
	if name == "" && email == "" && s.Author != "" {
		name, email = furlconfig.ParseAuthorString(s.Author)
	}
	name = sanitizeGitIdentField(name)
	email = sanitizeGitIdentField(email)
	if name == "" && email == "" {
		name = "furl"
	}
	return name, email
}

func sanitizeGitIdentField(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", "", "\n", " ", "<", "", ">", "").Replace(s))
}

func isValidGitTZ(tz string) bool {
	if len(tz) != 5 || (tz[0] != '+' && tz[0] != '-') {
		return false
	}
	for i := 1; i < 5; i++ {
		if tz[i] < '0' || tz[i] > '9' {
			return false
		}
	}
	return true
}

// fastImportQuotePath C-quotes a path for `git fast-import` whenever it starts
// with `"` or contains characters requiring C-style escaping (newlines, quotes,
// backslashes), while passing plain POSIX/UTF-8 paths cleanly.
func fastImportQuotePath(p string) string {
	needsQuote := strings.HasPrefix(p, "\"")
	if !needsQuote {
		for i := 0; i < len(p); i++ {
			c := p[i]
			if c < 0x20 || c == '"' || c == '\\' || c == 0x7f {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// VerifyRoundTrip compares two Git repositories branch-by-branch, tag-by-tag,
// and commit-by-commit, asserting identical DAG topology, author/timestamp/
// message metadata, and cryptographic `^{tree}` Merkle hash equality at EVERY
// single commit! Used by tests and `scripts/bench-git-migration.sh`.
func VerifyRoundTrip(ctx context.Context, srcGitDir, dstGitDir string) (int, error) {
	srcBranches, err := listGitBranches(ctx, srcGitDir)
	if err != nil {
		return 0, err
	}
	dstBranches, err := listGitBranches(ctx, dstGitDir)
	if err != nil {
		return 0, err
	}
	if len(srcBranches) != len(dstBranches) {
		return 0, fmt.Errorf("branch count mismatch: src=%d dst=%d", len(srcBranches), len(dstBranches))
	}

	srcTags, err := listGitTags(ctx, srcGitDir)
	if err != nil {
		return 0, err
	}
	dstTags, err := listGitTags(ctx, dstGitDir)
	if err != nil {
		return 0, err
	}
	if len(srcTags) != len(dstTags) {
		return 0, fmt.Errorf("tag count mismatch: src=%d dst=%d", len(srcTags), len(dstTags))
	}

	srcCat, err := startGitCatFileBatch(ctx, srcGitDir)
	if err != nil {
		return 0, err
	}
	defer srcCat.Close()
	dstCat, err := startGitCatFileBatch(ctx, dstGitDir)
	if err != nil {
		return 0, err
	}
	defer dstCat.Close()

	checked := map[string]string{} // srcSHA -> dstSHA
	var comparePair func(srcSHA, dstSHA string) error
	comparePair = func(srcSHA, dstSHA string) error {
		if prev, ok := checked[srcSHA]; ok {
			if prev != dstSHA {
				return fmt.Errorf("DAG topology mismatch: src commit %s mapped to both %s and %s", srcSHA, prev, dstSHA)
			}
			return nil
		}
		_, srcRaw, err := srcCat.Read(srcSHA)
		if err != nil {
			return err
		}
		_, dstRaw, err := dstCat.Read(dstSHA)
		if err != nil {
			return err
		}
		sc, err := parseGitCommit(srcSHA, srcRaw)
		if err != nil {
			return err
		}
		dc, err := parseGitCommit(dstSHA, dstRaw)
		if err != nil {
			return err
		}
		if sc.Tree != dc.Tree {
			return fmt.Errorf("TREE MISMATCH at src=%s dst=%s: src^{tree}=%s != dst^{tree}=%s", srcSHA, dstSHA, sc.Tree, dc.Tree)
		}
		if len(sc.Parents) != len(dc.Parents) {
			return fmt.Errorf("parent count mismatch at src=%s: %d != %d", srcSHA, len(sc.Parents), len(dc.Parents))
		}
		if sc.Author.Name != dc.Author.Name || sc.Author.Email != dc.Author.Email || sc.Author.Time.Unix() != dc.Author.Time.Unix() {
			return fmt.Errorf("author mismatch at src=%s: (%+v) != (%+v)", srcSHA, sc.Author, dc.Author)
		}
		if sc.Message != dc.Message {
			return fmt.Errorf("message mismatch at src=%s: %q != %q", srcSHA, sc.Message, dc.Message)
		}
		checked[srcSHA] = dstSHA
		for i := range sc.Parents {
			if err := comparePair(sc.Parents[i], dc.Parents[i]); err != nil {
				return err
			}
		}
		return nil
	}

	bnames := sortedKeys(srcBranches)
	sort.Strings(bnames)
	for _, b := range bnames {
		dstSHA, ok := dstBranches[b]
		if !ok {
			return 0, fmt.Errorf("exported repo missing branch %q", b)
		}
		if err := comparePair(srcBranches[b], dstSHA); err != nil {
			return 0, fmt.Errorf("branch %q: %w", b, err)
		}
	}
	for _, tg := range sortedKeys(srcTags) {
		dstSHA, ok := dstTags[tg]
		if !ok {
			return 0, fmt.Errorf("exported repo missing tag %q", tg)
		}
		if err := comparePair(srcTags[tg], dstSHA); err != nil {
			return 0, fmt.Errorf("tag %q: %w", tg, err)
		}
	}
	return len(checked), nil
}
