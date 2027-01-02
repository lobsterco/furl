// Package gitbridge implements bidirectional lossless Git <-> furl history
// migration (`Import`, `Export`) and Git coexistence hooks (`InstallHooks`,
// `EnsureGitExclude`).
package gitbridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/repo"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// ImportProgress describes live progress during `Import`.
type ImportProgress struct {
	Phase        string        // "commits" | "packs" | "commit-records"
	Done         int           // items processed in current phase
	Total        int           // total items in current phase
	Skipped      int           // commits skipped via --incremental
	BlobsChunked int           // unique blobs chunked so far
	BlobsReused  int           // blob hits from cache so far
	Elapsed      time.Duration // wall time since Import started
}

// ImportOptions configures `Import` (Git -> furl).
type ImportOptions struct {
	GitDir         string               // path to source Git repo (working tree or bare .git dir)
	Branches       []string             // optional branch filter; empty imports all refs/heads/*
	IncludeTags    bool                 // import refs/tags/* (true by default when using DefaultImportOptions)
	Incremental    bool                 // skip Git commits already imported (matched via Meta["git_sha"])
	ResolveLFS     bool                 // dereference Git LFS pointer files into native FastCDC chunks
	SkipSubmodules bool                 // skip gitlink (160000) submodule entries with warning instead of failing
	Materialize    bool                 // materialize default branch into r.Dir after import
	Progress       func(ImportProgress) // optional live progress callback
}

// ImportReport summarizes a completed Git -> furl import.
type ImportReport struct {
	DefaultBranch     string            `json:"default_branch"`
	CommitsImported   int               `json:"commits_imported"`
	CommitsSkipped    int               `json:"commits_skipped"`
	BlobsChunked      int               `json:"blobs_chunked"`
	BlobsReused       int               `json:"blobs_reused"`
	LFSResolved       int               `json:"lfs_resolved,omitempty"`
	SkippedSubmodules int               `json:"skipped_submodules,omitempty"`
	Branches          map[string]string `json:"branches"`
	Tags              map[string]string `json:"tags,omitempty"`
	Warnings          []string          `json:"warnings,omitempty"`
	Duration          time.Duration     `json:"duration"`
}

type gitIdent struct {
	Name  string
	Email string
	Time  time.Time
	TZ    string
}

type gitCommitObj struct {
	SHA       string
	Tree      string
	Parents   []string
	Author    gitIdent
	Committer gitIdent
	Message   string
}

type rawTreeEntry struct {
	Mode  string
	Name  string
	OID   string
	IsDir bool
}

type gitTreeItem struct {
	Mode string
	Kind string
	OID  string
	Path string
}

type cachedBlob struct {
	Size     int64
	FileHash string
	Chunks   []string
}

// Import migrates Git commit history (branches, tags, multi-parent merges,
// orphan roots, modes, symlinks, and optionally Git LFS objects) into r.
func Import(ctx context.Context, r *repo.Repo, opts ImportOptions) (*ImportReport, error) {
	started := time.Now()
	if strings.TrimSpace(opts.GitDir) == "" {
		return nil, fmt.Errorf("gitbridge: git directory path is required")
	}
	gitDir, err := resolveGitDir(ctx, opts.GitDir)
	if err != nil {
		return nil, err
	}
	gitCommonDir, err := resolveGitCommonDir(ctx, opts.GitDir)
	if err != nil {
		gitCommonDir = gitDir
	}

	// 1. Discover branches & tags in the source Git repo.
	allBranches, err := listGitBranches(ctx, gitDir)
	if err != nil {
		return nil, err
	}
	selectedBranches := map[string]string{}
	if len(opts.Branches) > 0 {
		for _, b := range opts.Branches {
			sha, ok := allBranches[b]
			if !ok {
				return nil, fmt.Errorf("gitbridge: git branch %q not found", b)
			}
			selectedBranches[b] = sha
		}
	} else {
		selectedBranches = allBranches
	}

	selectedTags := map[string]string{}
	if opts.IncludeTags {
		tags, err := listGitTags(ctx, gitDir)
		if err != nil {
			return nil, err
		}
		selectedTags = tags
	}
	if len(selectedBranches) == 0 && len(selectedTags) == 0 {
		return nil, fmt.Errorf("gitbridge: source git repository has no branches or tags to import")
	}

	// Pick default branch (source HEAD branch if selected, else main/master/first sorted).
	defaultBranch := detectGitDefaultBranch(ctx, gitDir, selectedBranches)

	// 2. Build gitSHA -> furlCommitHash maps from existing commits when incremental.
	// Seed only from existing ref tips (one commit read per tip) and resolve
	// older parent/merge-base commits lazily instead of walking the entire
	// commit history on every mirror run.
	gitToFurl := map[string]string{}
	manifestByGit := map[string]string{} // gitSHA -> furl manifest hash
	var existing *existingGitIndex
	if opts.Incremental {
		existing, err = loadExistingGitIndex(ctx, r, gitDir, gitToFurl, manifestByGit)
		if err != nil {
			return nil, err
		}
	}

	// 3. Collect topologically ordered commit list across all selected tips.
	tips := make([]string, 0, len(selectedBranches)+len(selectedTags))
	seenTips := map[string]bool{}
	branchNames := sortedKeys(selectedBranches)
	for _, b := range branchNames {
		sha := selectedBranches[b]
		if !seenTips[sha] {
			seenTips[sha] = true
			tips = append(tips, sha)
		}
	}
	tagNames := sortedKeys(selectedTags)
	for _, tg := range tagNames {
		sha := selectedTags[tg]
		if !seenTips[sha] {
			seenTips[sha] = true
			tips = append(tips, sha)
		}
	}

	commitSHAs, err := revListTopoReverse(ctx, gitDir, tips)
	if err != nil {
		return nil, err
	}

	// Determine which selected commits are genuinely new using the local Git
	// graph. Commits reachable from already-imported ref tips are skipped
	// without reading or even listing their commits over the network.
	var newCommits map[string]struct{}
	if opts.Incremental && existing != nil && len(existing.seedGitSHAs) > 0 {
		excludes := filterExistingGitCommits(ctx, gitDir, existing.seedGitSHAs)
		if len(excludes) > 0 {
			newList, err := revListTopoReverse(ctx, gitDir, tips, excludes...)
			if err != nil {
				return nil, err
			}
			newCommits = make(map[string]struct{}, len(newList))
			for _, sha := range newList {
				newCommits[sha] = struct{}{}
			}
		}
	}

	// 4. Open a single streaming `git cat-file --batch` reader + PackWriter.
	cat, err := startGitCatFileBatch(ctx, gitDir)
	if err != nil {
		return nil, err
	}
	defer cat.Close()

	if opts.Incremental && r.Remote != nil {
		// Best-effort sync of remote pack indexes so incremental imports on
		// fresh/ephemeral runners reuse already-uploaded chunks instead of
		// repacking unchanged files on every push.
		_ = r.SyncIndexes(ctx)
	}
	knownChunks, err := r.DB.KnownChunks()
	if err != nil {
		return nil, err
	}
	pw, err := chunk.NewPackWriterWithCipher(r.Local, r.Cipher)
	if err != nil {
		return nil, err
	}
	pw.SetTargetBytes(r.PerfConfig().PackTargetBytes)
	defer pw.Close()

	// Avoid per-object fsync stalls across tens of thousands of immutable
	// manifests and commits; packs, pack indexes, and refs remain fsynced.
	bulkLocal := r.Local
	if lfs, ok := r.Local.(*store.LocalFS); ok {
		bulkLocal = lfs.WithoutSync()
	}

	blobCache := map[string]cachedBlob{}
	fileContentSeen := map[string]struct{}{} // unique FileHashes written this import
	linkCache := map[string]string{}
	treeCache := map[string]string{}                 // gitTreeOID -> furl manifestHash
	treeSubmodules := map[string]map[string]string{} // gitTreeOID -> submodule path -> commit OID
	rawTreeCache := map[string][]rawTreeEntry{}      // gitTreeOID -> direct (unflattened) child entries only
	writtenManifests := map[string]struct{}{}        // manifest hashes already persisted in r.Local

	// Incremental tree & Prolly manifest state carried across commits in
	// topological order: diffing prevTreeOID -> gc.Tree skips unchanged Git
	// subtrees in O(1), and BuildIncrementalWithCipher reuses unchanged Prolly
	// leaf pages without re-encoding, re-hashing, re-compressing, or rewriting.
	var (
		prevTreeOID string
		prevEntries []manifest.Entry
		prevSubs    map[string]string
		prevBuilt   *manifest.Built
	)

	rep := &ImportReport{
		DefaultBranch: defaultBranch,
		Branches:      map[string]string{},
		Tags:          map[string]string{},
	}
	warnedSubmodules := map[string]bool{}
	lastProgress := time.Time{}
	emitProgress := func(phase string, done, total int, force bool) {
		if opts.Progress == nil {
			return
		}
		now := time.Now()
		if !force && done < total && !lastProgress.IsZero() && now.Sub(lastProgress) < 100*time.Millisecond {
			return
		}
		lastProgress = now
		opts.Progress(ImportProgress{
			Phase:        phase,
			Done:         done,
			Total:        total,
			Skipped:      rep.CommitsSkipped,
			BlobsChunked: rep.BlobsChunked,
			BlobsReused:  rep.BlobsReused,
			Elapsed:      now.Sub(started),
		})
	}

	// writeFileContent persists the canonical file-content record for one
	// unique file content. Records are written before the manifest that
	// references them; repeated blobs/trees/branches share the first write.
	writeFileContent := func(cb cachedBlob) error {
		if cb.FileHash == "" || len(cb.Chunks) == 0 {
			return nil
		}
		if _, ok := fileContentSeen[cb.FileHash]; ok {
			return nil
		}
		fileContentSeen[cb.FileHash] = struct{}{}
		return manifest.WriteFileContentSealed(ctx, bulkLocal, manifest.FileContent{FileHash: cb.FileHash, Chunks: cb.Chunks}, r.Cipher)
	}

	// stageGitItem converts one Git leaf entry (file, symlink, or submodule)
	// into a manifest.Entry (or records it in subs). Returns ok=false for
	// skipped reserved paths and submodules.
	stageGitItem := func(sha string, it gitTreeItem, subs map[string]string) (manifest.Entry, bool, error) {
		if isReservedImportPath(it.Path) {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped reserved metadata path %q", it.Path))
			return manifest.Entry{}, false, nil
		}
		if it.Mode == "160000" {
			if !opts.SkipSubmodules {
				return manifest.Entry{}, false, fmt.Errorf("gitbridge: submodule %q at commit %s (re-run with submodule skipping enabled)", it.Path, sha)
			}
			subs[it.Path] = it.OID
			rep.SkippedSubmodules++
			if !warnedSubmodules[it.Path] {
				warnedSubmodules[it.Path] = true
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("recorded git submodule %q as metadata (not materialized)", it.Path))
			}
			return manifest.Entry{}, false, nil
		}
		if it.Mode == "120000" {
			target, ok := linkCache[it.OID]
			if !ok {
				_, data, err := cat.Read(it.OID)
				if err != nil {
					return manifest.Entry{}, false, fmt.Errorf("gitbridge: read symlink %s (%s): %w", it.Path, it.OID, err)
				}
				target = string(data)
				linkCache[it.OID] = target
			}
			return manifest.Entry{
				Path:       it.Path,
				Kind:       "symlink",
				Mode:       0,
				Size:       0,
				FileHash:   chunk.Hex(chunk.HashBytes([]byte(target))),
				LinkTarget: target,
			}, true, nil
		}
		mode := uint32(0o644)
		if it.Mode == "100755" {
			mode = 0o755
		}
		cb, ok := blobCache[it.OID]
		if ok {
			rep.BlobsReused++
		} else {
			_, data, err := cat.Read(it.OID)
			if err != nil {
				return manifest.Entry{}, false, fmt.Errorf("gitbridge: read blob %s (%s): %w", it.Path, it.OID, err)
			}
			if opts.ResolveLFS {
				if lfsOID, lfsSize, isPtr := parseLFSPointer(data); isPtr {
					resolved, lerr := resolveLFSObject(ctx, gitDir, gitCommonDir, lfsOID, lfsSize, data)
					if lerr != nil {
						return manifest.Entry{}, false, fmt.Errorf("gitbridge: resolve LFS object for %s (%s): %w", it.Path, lfsOID, lerr)
					}
					data = resolved
					rep.LFSResolved++
				}
			}
			cb, err = stageBlobBytes(ctx, pw, knownChunks, r.ChunkOptions(), data)
			if err != nil {
				return manifest.Entry{}, false, fmt.Errorf("gitbridge: stage %s: %w", it.Path, err)
			}
			blobCache[it.OID] = cb
			rep.BlobsChunked++
		}
		if err := writeFileContent(cb); err != nil {
			return manifest.Entry{}, false, fmt.Errorf("gitbridge: write file content for %s: %w", it.Path, err)
		}
		return manifest.Entry{
			Path:     it.Path,
			Kind:     "file",
			Mode:     mode,
			Size:     cb.Size,
			FileHash: cb.FileHash,
			Chunks:   cb.Chunks,
		}, true, nil
	}

	// Buffer commit metadata in memory until ALL packs & pack indexes are
	// flushed (strict bottom-up persistence: packs -> indexes -> manifests ->
	// commits -> refs) so a mid-import failure never leaves dangling commits
	// pointing at unflushed chunks!
	type pendingCommit struct {
		gitSHA       string
		parentGitSHA []string
		commit       manifest.Commit
	}
	var pending []pendingCommit
	totalCommits := len(commitSHAs)
	emitProgress("commits", 0, totalCommits, true)

	for idx, sha := range commitSHAs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if newCommits != nil {
			if _, isNew := newCommits[sha]; !isNew {
				rep.CommitsSkipped++
				emitProgress("commits", idx+1, totalCommits, false)
				continue
			}
		} else if _, already := gitToFurl[sha]; already {
			rep.CommitsSkipped++
			emitProgress("commits", idx+1, totalCommits, false)
			continue
		}

		kind, rawCommit, err := cat.Read(sha)
		if err != nil {
			return nil, fmt.Errorf("gitbridge: read commit %s: %w", sha, err)
		}
		if kind != "commit" {
			return nil, fmt.Errorf("gitbridge: expected commit for %s, got %s", sha, kind)
		}
		gc, err := parseGitCommit(sha, rawCommit)
		if err != nil {
			return nil, err
		}

		manifestHash, cachedTree := treeCache[gc.Tree]
		if !cachedTree {
			var (
				entries []manifest.Entry
				subs    map[string]string
			)
			if prevTreeOID == "" {
				items, err := readGitTreeRecursive(cat, gc.Tree, rawTreeCache)
				if err != nil {
					return nil, fmt.Errorf("gitbridge: read tree %s (commit %s): %w", gc.Tree, sha, err)
				}
				entries = make([]manifest.Entry, 0, len(items))
				subs = map[string]string{}
				for _, it := range items {
					ent, ok, serr := stageGitItem(sha, it, subs)
					if serr != nil {
						return nil, serr
					}
					if ok {
						entries = append(entries, ent)
					}
				}
				sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
			} else {
				removedPaths := make(map[string]struct{})
				var upserted []manifest.Entry
				subs = make(map[string]string, len(prevSubs))
				for k, v := range prevSubs {
					subs[k] = v
				}
				derr := diffGitTrees(cat, prevTreeOID, gc.Tree, "", rawTreeCache,
					func(removedPath string) {
						removedPaths[removedPath] = struct{}{}
						delete(subs, removedPath)
					},
					func(it gitTreeItem) error {
						delete(subs, it.Path)
						ent, ok, serr := stageGitItem(sha, it, subs)
						if serr != nil {
							return serr
						}
						if ok {
							upserted = append(upserted, ent)
						} else {
							removedPaths[it.Path] = struct{}{}
						}
						return nil
					},
				)
				if derr != nil {
					return nil, fmt.Errorf("gitbridge: diff tree %s..%s (commit %s): %w", prevTreeOID, gc.Tree, sha, derr)
				}
				entries = mergeSortedManifestEntries(prevEntries, removedPaths, upserted)
			}

			built, err := manifest.BuildIncrementalWithCipher(entries, prevBuilt, r.Cipher)
			if err != nil {
				return nil, fmt.Errorf("gitbridge: build manifest for %s: %w", sha, err)
			}
			manifestHash, err = manifest.PersistAllSealedKnown(ctx, bulkLocal, built, r.Cipher, writtenManifests)
			if err != nil {
				return nil, fmt.Errorf("gitbridge: persist manifest for %s: %w", sha, err)
			}
			treeCache[gc.Tree] = manifestHash
			if len(subs) > 0 {
				treeSubmodules[gc.Tree] = subs
			}
			prevTreeOID = gc.Tree
			prevEntries = entries
			prevSubs = subs
			prevBuilt = built
		}

		meta := map[string]string{
			"git_sha": sha,
		}
		if subs := treeSubmodules[gc.Tree]; len(subs) > 0 {
			if rawSubs, merr := json.Marshal(subs); merr == nil {
				meta["git_submodules"] = string(rawSubs)
			}
		}
		if gc.Author.TZ != "" {
			meta["git_author_tz"] = gc.Author.TZ
		}
		if gc.Committer.Name != "" || gc.Committer.Email != "" {
			meta["git_committer"] = formatGitPerson(gc.Committer.Name, gc.Committer.Email)
			meta["git_committer_time"] = strconv.FormatInt(gc.Committer.Time.Unix(), 10)
			if gc.Committer.TZ != "" {
				meta["git_committer_tz"] = gc.Committer.TZ
			}
		}

		authorDisp := formatGitPerson(gc.Author.Name, gc.Author.Email)
		pending = append(pending, pendingCommit{
			gitSHA:       sha,
			parentGitSHA: gc.Parents,
			commit: manifest.Commit{
				Version:     1,
				Manifest:    manifestHash,
				CreatedAt:   gc.Author.Time.UTC(),
				Author:      authorDisp,
				AuthorName:  gc.Author.Name,
				AuthorEmail: gc.Author.Email,
				Message:     gc.Message,
				Meta:        meta,
			},
		})
		emitProgress("commits", idx+1, totalCommits, false)
	}
	emitProgress("commits", totalCommits, totalCommits, true)

	// 5. Flush ALL packs & pack indexes into local-store and SQLite BEFORE
	// writing any commit objects (bottom-up persistence invariant).
	emitProgress("packs", 0, 1, true)
	if err := pw.Flush(ctx); err != nil {
		return nil, fmt.Errorf("gitbridge: flush packs: %w", err)
	}
	if packs := pw.Packs(); len(packs) > 0 {
		if _, err := chunk.WriteIndexWithCipher(ctx, r.Local, packs, r.Cipher); err != nil {
			return nil, fmt.Errorf("gitbridge: write pack index: %w", err)
		}
	}
	if err := r.SyncLocalIndexes(ctx); err != nil {
		return nil, fmt.Errorf("gitbridge: sync local indexes: %w", err)
	}
	emitProgress("packs", 1, 1, true)

	// 5b. Persist commits in topological order now that every chunk & manifest is durable.
	totalPending := len(pending)
	if totalPending > 0 {
		emitProgress("commit-records", 0, totalPending, true)
	}
	for i, ps := range pending {
		var parents []string
		for _, pSHA := range ps.parentGitSHA {
			pFurl, ok := gitToFurl[pSHA]
			if !ok && existing != nil {
				var rerr error
				pFurl, ok, rerr = existing.resolveGitSHA(pSHA)
				if rerr != nil {
					return nil, rerr
				}
			}
			if !ok {
				return nil, fmt.Errorf("gitbridge: internal error: parent %s of %s not imported yet", pSHA, ps.gitSHA)
			}
			parents = append(parents, pFurl)
		}
		ps.commit.Parents = parents
		furlHash, err := manifest.WriteCommitSealed(ctx, bulkLocal, ps.commit, r.Cipher)
		if err != nil {
			return nil, fmt.Errorf("gitbridge: write commit for %s: %w", ps.gitSHA, err)
		}
		gitToFurl[ps.gitSHA] = furlHash
		manifestByGit[ps.gitSHA] = ps.commit.Manifest
		rep.CommitsImported++
		emitProgress("commit-records", i+1, totalPending, false)
	}
	if totalPending > 0 {
		emitProgress("commit-records", totalPending, totalPending, true)
	}

	// Check whether r is a freshly initialized empty repo with only the default
	// placeholder "main" branch so importing a repo whose default branch is
	// "master" (e.g. jq, ripgrep) does not leave behind a stray empty "main".
	pruneEmptyMain := false
	if _, importingMain := selectedBranches["main"]; !importingMain && len(selectedBranches) > 0 {
		if mainRef, _, err := manifest.ReadRef(ctx, r.Local, "main"); err == nil && mainRef.Commit != "" {
			if commit, serr := manifest.ReadCommitSealed(ctx, r.Local, mainRef.Commit, r.Cipher); serr == nil && len(commit.Parents) == 0 && commit.Message == "initial commit" {
				if m, merr := manifest.LoadSealed(ctx, r.Local, commit.Manifest, r.Cipher); merr == nil {
					if ents, eerr := manifest.EntriesSealed(ctx, r.Local, m, r.Cipher); eerr == nil && len(ents) == 0 {
						pruneEmptyMain = true
					}
				}
			}
		}
	}

	// 5c. Write dirs/ and locs/ sidecars for imported branch and
	// tag tip manifests so fresh clones avoid a full tree walk on browse/cat.
	lookup := func(hash string) (chunk.Location, bool) {
		loc, _, ok, err := r.DB.ChunkLocationWithSource(hash)
		if err != nil {
			return chunk.Location{}, false
		}
		return loc, ok
	}
	ensureTipMapping := func(kind, name, gitSHA string) error {
		if gitToFurl[gitSHA] != "" {
			return nil
		}
		if existing != nil {
			if _, ok, rerr := existing.resolveGitSHA(gitSHA); rerr != nil {
				return rerr
			} else if ok {
				return nil
			}
		}
		return fmt.Errorf("gitbridge: %s %q tip %s not found in existing commits", kind, name, gitSHA)
	}
	for _, b := range branchNames {
		if err := ensureTipMapping("branch", b, selectedBranches[b]); err != nil {
			return nil, err
		}
	}
	for _, tg := range tagNames {
		if err := ensureTipMapping("tag", tg, selectedTags[tg]); err != nil {
			return nil, err
		}
	}
	tipManifest := func(gitSHA string) string {
		return manifestByGit[gitSHA]
	}
	// Sidecars (dirs/locs and commit-log chunks) only need rebuilding
	// for refs whose tip is new or changed. Rebuilding them for every unchanged
	// tag on incremental mirror runs caused hundreds of serial remote commit
	// sign-get round trips per import.
	needTipSidecars := func(kind, name, gitSHA string) bool {
		commitHash := gitToFurl[gitSHA]
		if commitHash == "" {
			return false
		}
		return !existing.refTipAlreadyPresent(kind, name, commitHash)
	}
	uniqueTipManifests := map[string]struct{}{}
	for _, b := range branchNames {
		if !needTipSidecars("branch", b, selectedBranches[b]) {
			continue
		}
		sha := selectedBranches[b]
		if mh := tipManifest(sha); mh != "" {
			uniqueTipManifests[mh] = struct{}{}
		}
	}
	for _, tg := range tagNames {
		if !needTipSidecars("tag", tg, selectedTags[tg]) {
			continue
		}
		sha := selectedTags[tg]
		if mh := tipManifest(sha); mh != "" {
			uniqueTipManifests[mh] = struct{}{}
		}
	}
	for mh := range uniqueTipManifests {
		if err := repo.WriteAcceleratorsForManifest(ctx, r.Content, bulkLocal, mh, r.Cipher, lookup); err != nil {
			return nil, fmt.Errorf("gitbridge: write accelerators for %s: %w", mh, err)
		}
	}

	// 5d. Write compact commit-log window chunks for branch and newly-local
	// tag tips so Hub can render commit history pages from one sidecar read.
	var logTipHashes []string
	logTipSeen := map[string]bool{}
	addLogTip := func(commitHash string) {
		if commitHash != "" && !logTipSeen[commitHash] {
			logTipSeen[commitHash] = true
			logTipHashes = append(logTipHashes, commitHash)
		}
	}
	for _, b := range branchNames {
		if needTipSidecars("branch", b, selectedBranches[b]) {
			addLogTip(gitToFurl[selectedBranches[b]])
		}
	}
	for _, tg := range tagNames {
		if needTipSidecars("tag", tg, selectedTags[tg]) {
			addLogTip(gitToFurl[selectedTags[tg]])
		}
	}
	for _, commitHash := range logTipHashes {
		if err := repo.WriteCommitLogChunkForTip(ctx, r.Content, bulkLocal, commitHash, r.Cipher); err != nil {
			return nil, fmt.Errorf("gitbridge: write log chunk for %s: %w", commitHash, err)
		}
	}

	if err := r.FlushHistory(ctx); err != nil {
		return nil, fmt.Errorf("gitbridge: flush history packs: %w", err)
	}

	// 6. Write imported branch and tag refs.
	now := time.Now().UTC()
	by := r.Config().AuthorDisplay()
	for _, b := range branchNames {
		sha := selectedBranches[b]
		furlHash := gitToFurl[sha]
		if err := upsertLocalBranchRef(ctx, r.Local, b, furlHash, tipManifest(sha), now, by); err != nil {
			return nil, fmt.Errorf("gitbridge: write branch %q: %w", b, err)
		}
		rep.Branches[b] = furlHash
	}
	if pruneEmptyMain {
		_ = r.Local.Delete(ctx, "refs/branches/main")
	}
	if len(tagNames) > 0 {
		tagRefs := make(map[string]manifest.Ref, len(tagNames))
		for _, tg := range tagNames {
			sha := selectedTags[tg]
			furlHash := gitToFurl[sha]
			tagRefs[tg] = manifest.Ref{
				Commit:    furlHash,
				Manifest:  tipManifest(sha),
				UpdatedAt: now,
				UpdatedBy: by,
			}
			rep.Tags[tg] = furlHash
		}
		if err := manifest.PutTags(ctx, r.Local, tagRefs, true); err != nil {
			return nil, fmt.Errorf("gitbridge: write tags: %w", err)
		}
	}

	// 7. Point checkout at default branch (and optionally materialize working tree).
	// When Materialize is false (--no-checkout), keep r.Info.Head at the actually
	// materialized commit so `furl status` never reports false deletions and a
	// subsequent Materialize: true import writes the full tree cleanly (while
	// `furl push`, `furl check`, and `furl export` read refs/branches/<branch>).
	if defaultBranch != "" {
		defCommit := rep.Branches[defaultBranch]
		if opts.Materialize {
			if err := r.MaterializeHead(ctx, defaultBranch, defCommit); err != nil {
				return nil, fmt.Errorf("gitbridge: materialize %s: %w", defaultBranch, err)
			}
		} else {
			r.Info.Branch = defaultBranch
			if err := saveCheckoutMeta(r); err != nil {
				return nil, err
			}
		}
	}

	rep.Duration = time.Since(started)
	return rep, nil
}

func saveCheckoutMeta(r *repo.Repo) error {
	// SaveCheckout via MaterializeHead is avoided when Materialize=false; write
	// checkout.json directly using workspace helper.
	return r.SaveCheckoutInfo()
}

func stageBlobBytes(ctx context.Context, pw *chunk.PackWriter, known map[string]struct{}, opts chunk.Options, data []byte) (cachedBlob, error) {
	var hashes []string
	fileHash, _, err := chunk.ChunkReader(bytes.NewReader(data), opts, func(sum [32]byte, raw []byte) error {
		h := chunk.Hex(sum)
		hashes = append(hashes, h)
		if _, ok := known[h]; ok || pw.Has(h) {
			return nil
		}
		if err := pw.Add(sum, raw); err != nil {
			return err
		}
		known[h] = struct{}{}
		return nil
	})
	if err != nil {
		return cachedBlob{}, err
	}
	return cachedBlob{
		Size:     int64(len(data)),
		FileHash: chunk.Hex(fileHash),
		Chunks:   hashes,
	}, nil
}

func upsertLocalBranchRef(ctx context.Context, st store.Store, branch, commit, manifestHash string, now time.Time, by string) error {
	ref := manifest.Ref{Commit: commit, Manifest: manifestHash, UpdatedAt: now, UpdatedBy: by}
	_, etag, err := manifest.ReadRef(ctx, st, branch)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, err = manifest.WriteRef(ctx, st, branch, ref, etag)
	return err
}

const (
	existingCommitFetchConcurrency = 32
	existingCommitWalkBatch        = 64
)

// existingGitIndex seeds incremental import state from existing ref tips and
// lazily resolves older Git commits (for example a merge base) by walking only
// the relevant commit ancestry instead of fetching every historical commit.
type gitIndexSources struct {
	local   store.Store
	remote  store.Store
	content store.Store
	head    string
	cipher  *furlcrypto.Cipher
}

type existingGitIndex struct {
	ctx           context.Context
	content       store.Store
	cipher        *furlcrypto.Cipher
	gitDir        string
	gitToFurl     map[string]string
	manifestByGit map[string]string
	commits       map[string]*manifest.Commit
	rootHashes    []string
	seedGitSHAs   []string
	// existingRefTips maps "<kind>\x00<name>" to all commit hashes already
	// observed for that local/remote ref. It lets incremental imports avoid
	// rebuilding sidecars/log chunks for unchanged branch and tag tips.
	existingRefTips map[string]map[string]struct{}
}

// loadExistingGitIndex reads one commit per existing local/remote ref tip
// (plus HEAD) and records its Git SHA metadata. Ephemeral mirror runners have
// no local refs, so this is O(number of refs) object reads instead of
// O(full commit history).
func loadExistingGitIndex(ctx context.Context, r *repo.Repo, gitDir string, gitToFurl map[string]string, manifestByGit map[string]string) (*existingGitIndex, error) {
	return newExistingGitIndex(ctx, gitIndexSources{
		local:   r.Local,
		remote:  r.Remote,
		content: r.Content,
		head:    r.Info.Head,
		cipher:  r.Cipher,
	}, gitDir, gitToFurl, manifestByGit)
}

func newExistingGitIndex(ctx context.Context, src gitIndexSources, gitDir string, gitToFurl map[string]string, manifestByGit map[string]string) (*existingGitIndex, error) {
	var rootHashes []string
	seenHash := map[string]bool{}
	addHash := func(hash string) {
		if hash == "" || seenHash[hash] {
			return
		}
		seenHash[hash] = true
		rootHashes = append(rootHashes, hash)
	}
	existingRefTips := map[string]map[string]struct{}{}
	addRefTip := func(kind, name, commit string) {
		if name == "" || commit == "" {
			return
		}
		key := kind + "\x00" + name
		if existingRefTips[key] == nil {
			existingRefTips[key] = map[string]struct{}{}
		}
		existingRefTips[key][commit] = struct{}{}
		addHash(commit)
	}
	branches, err := manifest.ListBranches(ctx, src.local)
	if err != nil {
		return nil, err
	}
	for name, ref := range branches {
		addRefTip("branch", name, ref.Commit)
	}
	tags, err := manifest.ListTags(ctx, src.local)
	if err != nil {
		return nil, err
	}
	for name, ref := range tags {
		addRefTip("tag", name, ref.Commit)
	}
	if src.remote != nil {
		// Best-effort remote ref discovery so fresh `furl init <remote>` +
		// `furl import git --incremental` (e.g. GitHub Actions mirror runners)
		// sees previously pushed commits without re-importing full history.
		if rb, err := manifest.ListBranches(ctx, src.remote); err == nil {
			for name, ref := range rb {
				addRefTip("branch", name, ref.Commit)
			}
		}
		if rt, err := manifest.ListTags(ctx, src.remote); err == nil {
			for name, ref := range rt {
				addRefTip("tag", name, ref.Commit)
			}
		}
	}
	addHash(src.head)

	ix := &existingGitIndex{
		ctx:             ctx,
		content:         src.content,
		cipher:          src.cipher,
		gitDir:          gitDir,
		gitToFurl:       gitToFurl,
		manifestByGit:   manifestByGit,
		commits:         make(map[string]*manifest.Commit, len(rootHashes)),
		rootHashes:      rootHashes,
		existingRefTips: existingRefTips,
	}
	if err := ix.fetchCommits(rootHashes); err != nil {
		return nil, err
	}

	seedSet := map[string]struct{}{}
	for _, h := range rootHashes {
		commit := ix.commits[h]
		if commit == nil {
			continue
		}
		if sha := commit.Meta["git_sha"]; sha != "" {
			seedSet[sha] = struct{}{}
		}
	}
	ix.seedGitSHAs = make([]string, 0, len(seedSet))
	for sha := range seedSet {
		ix.seedGitSHAs = append(ix.seedGitSHAs, sha)
	}
	sort.Strings(ix.seedGitSHAs)
	return ix, nil
}

func (ix *existingGitIndex) refTipAlreadyPresent(kind, name, commit string) bool {
	if ix == nil || commit == "" {
		return false
	}
	_, ok := ix.existingRefTips[kind+"\x00"+name][commit]
	return ok
}

func (ix *existingGitIndex) recordCommit(hash string, commit *manifest.Commit) {
	if commit == nil {
		return
	}
	if _, ok := ix.commits[hash]; !ok {
		ix.commits[hash] = commit
	}
	if sha := commit.Meta["git_sha"]; sha != "" {
		ix.gitToFurl[sha] = hash
		ix.manifestByGit[sha] = commit.Manifest
	}
}

// fetchCommits loads missing commits concurrently with batch GET presign
// (when the store supports it). Missing commits (dangling ancestors) are
// tolerated, but other read/parse errors (e.g. a corrupt history index) are
// surfaced: silently treating them as absent makes an incremental mirror fall
// back to a full import and upload the entire repository history again.
func (ix *existingGitIndex) fetchCommits(hashes []string) error {
	var missing []string
	seen := map[string]bool{}
	for _, hash := range hashes {
		if hash == "" || seen[hash] {
			continue
		}
		seen[hash] = true
		if _, ok := ix.commits[hash]; !ok {
			missing = append(missing, hash)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if pf := store.AsGetPrefetcher(ix.content); pf != nil {
		keys := make([]string, len(missing))
		for i, hash := range missing {
			keys[i] = manifest.CommitKey(hash)
		}
		_ = pf.PrefetchGetURLs(ix.ctx, keys)
	}
	loaded := make([]*manifest.Commit, len(missing))
	errs := make([]error, len(missing))
	g, gctx := errgroup.WithContext(ix.ctx)
	g.SetLimit(existingCommitFetchConcurrency)
	for i, hash := range missing {
		i, hash := i, hash
		g.Go(func() error {
			commit, err := manifest.ReadCommitSealed(gctx, ix.content, hash, ix.cipher)
			if err == nil {
				loaded[i] = commit
				return nil
			}
			if !errors.Is(err, store.ErrNotFound) {
				errs[i] = fmt.Errorf("gitbridge: read existing commit %s: %w", hash, err)
			}
			return nil
		})
	}
	_ = g.Wait()
	for i, hash := range missing {
		if errs[i] != nil {
			return errs[i]
		}
		if loaded[i] != nil {
			ix.recordCommit(hash, loaded[i])
		}
	}
	return nil
}

// resolveGitSHA maps an older Git commit SHA to an existing furl commit,
// walking commit ancestry from the closest known ref tip only when needed.
func (ix *existingGitIndex) resolveGitSHA(sha string) (string, bool, error) {
	if sha == "" {
		return "", false, nil
	}
	if hash := ix.gitToFurl[sha]; hash != "" {
		return hash, true, nil
	}
	if err := ix.ctx.Err(); err != nil {
		return "", false, err
	}
	roots := ix.candidateRootHashes(sha)
	if len(roots) == 0 {
		return "", false, nil
	}
	found, werr := ix.walkForGitSHA(sha, roots)
	if werr != nil {
		return "", false, werr
	}
	if err := ix.ctx.Err(); err != nil {
		return "", false, err
	}
	if found == "" {
		return "", false, nil
	}
	return found, true, nil
}

func gitIsAncestor(ctx context.Context, gitDir, ancestor, descendant string) bool {
	cmd := exec.CommandContext(ctx, "git", "-C", gitDir, "merge-base", "--is-ancestor", ancestor, descendant)
	return cmd.Run() == nil
}

func gitCommitDistance(ctx context.Context, gitDir, ancestor, descendant string) int {
	out, err := runGit(ctx, gitDir, "rev-list", "--count", ancestor+".."+descendant)
	if err != nil {
		return -1
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

// candidateRootHashes picks the closest seeded tip whose Git history contains
// target. If Git cannot prove ancestry (e.g. missing object), it falls back to
// walking from every seeded root.
func (ix *existingGitIndex) candidateRootHashes(target string) []string {
	type candidate struct {
		hash string
		dist int
	}
	var cands []candidate
	seen := map[string]bool{}
	for _, tipSHA := range ix.seedGitSHAs {
		hash := ix.gitToFurl[tipSHA]
		if hash == "" || seen[hash] {
			continue
		}
		if !gitIsAncestor(ix.ctx, ix.gitDir, target, tipSHA) {
			continue
		}
		seen[hash] = true
		cands = append(cands, candidate{hash: hash, dist: gitCommitDistance(ix.ctx, ix.gitDir, target, tipSHA)})
	}
	if len(cands) > 0 {
		sort.SliceStable(cands, func(i, j int) bool { return cands[i].dist < cands[j].dist })
		out := make([]string, len(cands))
		for i, c := range cands {
			out[i] = c.hash
		}
		return out
	}
	for _, tipSHA := range ix.seedGitSHAs {
		hash := ix.gitToFurl[tipSHA]
		if hash != "" && !seen[hash] {
			seen[hash] = true
			cands = append(cands, candidate{hash: hash})
		}
	}
	for _, hash := range ix.rootHashes {
		if !seen[hash] {
			seen[hash] = true
			cands = append(cands, candidate{hash: hash})
		}
	}
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.hash
	}
	return out
}

// walkForGitSHA breadth-first searches commit ancestry from roots in bounded
// prefetch batches. Commits are minimal core objects (FURLCMIT v1 has no
// embedded ancestor hints), so traversal enqueues each commit's Parents only.
func (ix *existingGitIndex) walkForGitSHA(target string, roots []string) (string, error) {
	queue := make([]string, 0, len(roots))
	queued := map[string]bool{}
	add := func(hash string) {
		if hash == "" || queued[hash] {
			return
		}
		queued[hash] = true
		queue = append(queue, hash)
	}
	for _, hash := range roots {
		if commit := ix.commits[hash]; commit != nil && commit.Meta["git_sha"] == target {
			return hash, nil
		}
		add(hash)
	}
	for len(queue) > 0 {
		if ix.ctx.Err() != nil {
			return "", ix.ctx.Err()
		}
		n := existingCommitWalkBatch
		if len(queue) < n {
			n = len(queue)
		}
		batch := append([]string(nil), queue[:n]...)
		queue = queue[n:]
		if err := ix.fetchCommits(batch); err != nil {
			return "", err
		}
		for _, hash := range batch {
			commit := ix.commits[hash]
			if commit != nil && commit.Meta["git_sha"] == target {
				return hash, nil
			}
		}
		for _, hash := range batch {
			commit := ix.commits[hash]
			if commit == nil {
				continue
			}
			for _, parent := range commit.Parents {
				add(parent)
			}
		}
	}
	return "", nil
}

// filterExistingGitCommits keeps only SHAs present as commit objects in gitDir
// so `git rev-list --not` never fails on remote refs absent from the mirror's
// local Git object database.
func filterExistingGitCommits(ctx context.Context, gitDir string, shas []string) []string {
	if len(shas) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "-C", gitDir, "cat-file", "--batch-check")
	cmd.Stdin = strings.NewReader(strings.Join(shas, "\n") + "\n")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		var valid []string
		for _, sha := range shas {
			if _, rerr := runGit(ctx, gitDir, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); rerr == nil {
				valid = append(valid, sha)
			}
		}
		return valid
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	valid := make([]string, 0, len(shas))
	for i, line := range lines {
		if i >= len(shas) {
			break
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "commit" {
			valid = append(valid, shas[i])
		}
	}
	return valid
}

// --- git plumbing helpers ---

func runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func resolveGitDir(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", fmt.Errorf("gitbridge: %q is not a git repository: %w", dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func resolveGitCommonDir(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(filepath.Join(dir, p))
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	return filepath.Clean(p), nil
}

func listGitBranches(ctx context.Context, gitDir string) (map[string]string, error) {
	out, err := runGit(ctx, gitDir, "for-each-ref", "--format=%(refname:lstrip=2)\t%(objectname)", "refs/heads")
	if err != nil {
		return nil, err
	}
	res := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		name, sha, ok := strings.Cut(line, "\t")
		if ok && name != "" && sha != "" {
			res[name] = sha
		}
	}
	return res, nil
}

func listGitTags(ctx context.Context, gitDir string) (map[string]string, error) {
	// Resolve annotated tags via %(*objectname); lightweight tags use %(objectname).
	out, err := runGit(ctx, gitDir, "for-each-ref", "--format=%(refname:lstrip=2)\t%(objecttype)\t%(objectname)\t%(*objecttype)\t%(*objectname)", "refs/tags")
	if err != nil {
		return nil, err
	}
	res := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 5 {
			continue
		}
		name, otype, oid, derefType, derefOID := parts[0], parts[1], parts[2], parts[3], parts[4]
		switch {
		case otype == "commit":
			res[name] = oid
		case otype == "tag" && derefType == "commit" && derefOID != "":
			res[name] = derefOID
		}
	}
	return res, nil
}

func detectGitDefaultBranch(ctx context.Context, gitDir string, branches map[string]string) string {
	if out, err := runGit(ctx, gitDir, "symbolic-ref", "--short", "HEAD"); err == nil {
		b := strings.TrimSpace(string(out))
		if _, ok := branches[b]; ok {
			return b
		}
	}
	if _, ok := branches["main"]; ok {
		return "main"
	}
	if _, ok := branches["master"]; ok {
		return "master"
	}
	names := sortedKeys(branches)
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

func revListTopoReverse(ctx context.Context, gitDir string, tips []string, excludes ...string) ([]string, error) {
	args := append([]string{"rev-list", "--topo-order", "--reverse"}, tips...)
	if len(excludes) > 0 {
		args = append(args, "--not")
		args = append(args, excludes...)
	}
	out, err := runGit(ctx, gitDir, args...)
	if err != nil {
		return nil, err
	}
	var shas []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			shas = append(shas, line)
		}
	}
	return shas, nil
}

const maxCachedRawTrees = 16384

// readGitTreeRecursive reads and flattens a Git tree object directly from the
// persistent `git cat-file --batch` stream. Only direct (single-level,
// unflattened) tree entries are memoized in cache (bounded to maxCachedRawTrees
// trees), avoiding O(C*N*D) flattened slice retention on massive Git histories
// while eliminating per-commit `git ls-tree` subprocess forks.
func readGitTreeRecursive(cat *gitCatFileBatch, rootTreeOID string, cache map[string][]rawTreeEntry) ([]gitTreeItem, error) {
	var out []gitTreeItem
	var walk func(treeOID, prefix string) error
	walk = func(treeOID, prefix string) error {
		entries, ok := cache[treeOID]
		if !ok {
			var err error
			entries, err = parseGitTreeObject(cat, treeOID)
			if err != nil {
				return err
			}
			// Never waste cache slots on the commit's root tree (already cached
			// by treeCache[gc.Tree]), and cap cache size for huge histories.
			if prefix != "" {
				if len(cache) >= maxCachedRawTrees {
					clear(cache)
				}
				cache[treeOID] = entries
			}
		}
		for _, e := range entries {
			path := e.Name
			if prefix != "" {
				path = prefix + "/" + e.Name
			}
			if e.IsDir {
				if err := walk(e.OID, path); err != nil {
					return err
				}
				continue
			}
			kind := "blob"
			if e.Mode == "160000" {
				kind = "commit"
			}
			out = append(out, gitTreeItem{
				Mode: e.Mode,
				Kind: kind,
				OID:  e.OID,
				Path: path,
			})
		}
		return nil
	}
	if err := walk(rootTreeOID, ""); err != nil {
		return nil, err
	}
	return out, nil
}

func loadRawGitTree(cat *gitCatFileBatch, treeOID, prefix string, cache map[string][]rawTreeEntry) ([]rawTreeEntry, error) {
	if entries, ok := cache[treeOID]; ok {
		return entries, nil
	}
	entries, err := parseGitTreeObject(cat, treeOID)
	if err != nil {
		return nil, err
	}
	if prefix != "" {
		if len(cache) >= maxCachedRawTrees {
			clear(cache)
		}
		cache[treeOID] = entries
	}
	return entries, nil
}

func emitTreeSubtreeRemovals(cat *gitCatFileBatch, treeOID, prefix string, cache map[string][]rawTreeEntry, onRemove func(string)) error {
	entries, err := loadRawGitTree(cat, treeOID, prefix, cache)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := e.Name
		if prefix != "" {
			p = prefix + "/" + e.Name
		}
		if e.IsDir {
			if err := emitTreeSubtreeRemovals(cat, e.OID, p, cache, onRemove); err != nil {
				return err
			}
			continue
		}
		onRemove(p)
	}
	return nil
}

func emitTreeSubtreeAdds(cat *gitCatFileBatch, treeOID, prefix string, cache map[string][]rawTreeEntry, onUpsert func(gitTreeItem) error) error {
	entries, err := loadRawGitTree(cat, treeOID, prefix, cache)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := e.Name
		if prefix != "" {
			p = prefix + "/" + e.Name
		}
		if e.IsDir {
			if err := emitTreeSubtreeAdds(cat, e.OID, p, cache, onUpsert); err != nil {
				return err
			}
			continue
		}
		kind := "blob"
		if e.Mode == "160000" {
			kind = "commit"
		}
		if err := onUpsert(gitTreeItem{Mode: e.Mode, Kind: kind, OID: e.OID, Path: p}); err != nil {
			return err
		}
	}
	return nil
}

// diffGitTrees computes the exact leaf-level delta between oldTreeOID and
// newTreeOID, skipping any identical subtree OIDs in O(1). Works for any pair
// of Git trees (linear parents, merge commits, branch hops, file<->dir swaps).
func diffGitTrees(
	cat *gitCatFileBatch,
	oldTreeOID, newTreeOID, prefix string,
	cache map[string][]rawTreeEntry,
	onRemove func(path string),
	onUpsert func(item gitTreeItem) error,
) error {
	if oldTreeOID == newTreeOID {
		return nil
	}
	oldEntries, err := loadRawGitTree(cat, oldTreeOID, prefix, cache)
	if err != nil {
		return err
	}
	newEntries, err := loadRawGitTree(cat, newTreeOID, prefix, cache)
	if err != nil {
		return err
	}
	oldByName := make(map[string]rawTreeEntry, len(oldEntries))
	for _, oe := range oldEntries {
		oldByName[oe.Name] = oe
	}
	newByName := make(map[string]struct{}, len(newEntries))
	for _, ne := range newEntries {
		newByName[ne.Name] = struct{}{}
	}

	// Removals for names present only in old.
	for _, oe := range oldEntries {
		if _, exists := newByName[oe.Name]; exists {
			continue
		}
		p := oe.Name
		if prefix != "" {
			p = prefix + "/" + oe.Name
		}
		if oe.IsDir {
			if err := emitTreeSubtreeRemovals(cat, oe.OID, p, cache, onRemove); err != nil {
				return err
			}
		} else {
			onRemove(p)
		}
	}

	// Additions, modifications, and directory recursions for names in new.
	for _, ne := range newEntries {
		p := ne.Name
		if prefix != "" {
			p = prefix + "/" + ne.Name
		}
		oe, existed := oldByName[ne.Name]
		if existed && oe.IsDir == ne.IsDir && oe.Mode == ne.Mode && oe.OID == ne.OID {
			continue
		}
		if existed && oe.IsDir && ne.IsDir {
			if err := diffGitTrees(cat, oe.OID, ne.OID, p, cache, onRemove, onUpsert); err != nil {
				return err
			}
			continue
		}
		// Kind changed (file<->dir) or new/modified entry.
		if existed && oe.IsDir {
			if err := emitTreeSubtreeRemovals(cat, oe.OID, p, cache, onRemove); err != nil {
				return err
			}
		} else if existed && ne.IsDir {
			onRemove(p)
		}
		if ne.IsDir {
			if err := emitTreeSubtreeAdds(cat, ne.OID, p, cache, onUpsert); err != nil {
				return err
			}
			continue
		}
		kind := "blob"
		if ne.Mode == "160000" {
			kind = "commit"
		}
		if err := onUpsert(gitTreeItem{Mode: ne.Mode, Kind: kind, OID: ne.OID, Path: p}); err != nil {
			return err
		}
	}
	return nil
}

// mergeSortedManifestEntries applies removedPaths and upserted onto a sorted
// prevEntries slice in a single linear merge pass, returning a strictly sorted
// slice without re-sorting all unchanged entries.
func mergeSortedManifestEntries(prevEntries []manifest.Entry, removedPaths map[string]struct{}, upserted []manifest.Entry) []manifest.Entry {
	if len(removedPaths) == 0 && len(upserted) == 0 {
		return prevEntries
	}
	if len(upserted) > 1 {
		sort.Slice(upserted, func(i, j int) bool { return upserted[i].Path < upserted[j].Path })
	}
	out := make([]manifest.Entry, 0, len(prevEntries)+len(upserted))
	i, j := 0, 0
	for i < len(prevEntries) && j < len(upserted) {
		pe := prevEntries[i]
		if _, rem := removedPaths[pe.Path]; rem {
			i++
			continue
		}
		ue := upserted[j]
		switch {
		case pe.Path < ue.Path:
			out = append(out, pe)
			i++
		case pe.Path > ue.Path:
			out = append(out, ue)
			j++
		default:
			// Replacement at identical path.
			out = append(out, ue)
			i++
			j++
		}
	}
	for ; i < len(prevEntries); i++ {
		if _, rem := removedPaths[prevEntries[i].Path]; !rem {
			out = append(out, prevEntries[i])
		}
	}
	for ; j < len(upserted); j++ {
		out = append(out, upserted[j])
	}
	return out
}

func parseGitTreeObject(cat *gitCatFileBatch, treeOID string) ([]rawTreeEntry, error) {
	kind, raw, err := cat.Read(treeOID)
	if err != nil {
		return nil, err
	}
	if kind != "tree" {
		return nil, fmt.Errorf("expected tree for %s, got %s", treeOID, kind)
	}
	oidByteLen := len(treeOID) / 2
	if oidByteLen != 20 && oidByteLen != 32 {
		oidByteLen = 20
	}

	var entries []rawTreeEntry
	i := 0
	for i < len(raw) {
		sp := bytes.IndexByte(raw[i:], ' ')
		if sp <= 0 {
			return nil, fmt.Errorf("malformed git tree %s: invalid mode", treeOID)
		}
		mode := string(raw[i : i+sp])
		i += sp + 1

		nul := bytes.IndexByte(raw[i:], 0)
		if nul <= 0 {
			return nil, fmt.Errorf("malformed git tree %s: invalid filename", treeOID)
		}
		name := string(raw[i : i+nul])
		if name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
			return nil, fmt.Errorf("malformed git tree %s: unsafe path segment %q", treeOID, name)
		}
		i += nul + 1

		if i+oidByteLen > len(raw) {
			return nil, fmt.Errorf("malformed git tree %s: truncated OID", treeOID)
		}
		oid := hex.EncodeToString(raw[i : i+oidByteLen])
		i += oidByteLen

		entries = append(entries, rawTreeEntry{
			Mode:  mode,
			Name:  name,
			OID:   oid,
			IsDir: mode == "40000" || mode == "040000",
		})
	}
	return entries, nil
}

// gitCatFileBatch keeps one `git cat-file --batch` process open for fast
// streaming reads of commits and blobs.
type gitCatFileBatch struct {
	cmd    *exec.Cmd
	stdin  *bufio.Writer
	stdout *bufio.Reader
	inPipe io.WriteCloser
}

func startGitCatFileBatch(ctx context.Context, gitDir string) (*gitCatFileBatch, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", gitDir, "cat-file", "--batch")
	inPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = inPipe.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = inPipe.Close()
		return nil, err
	}
	return &gitCatFileBatch{
		cmd:    cmd,
		inPipe: inPipe,
		stdin:  bufio.NewWriter(inPipe),
		stdout: bufio.NewReaderSize(outPipe, 256<<10),
	}, nil
}

func (c *gitCatFileBatch) Read(oid string) (string, []byte, error) {
	if _, err := c.stdin.WriteString(oid + "\n"); err != nil {
		return "", nil, err
	}
	if err := c.stdin.Flush(); err != nil {
		return "", nil, err
	}
	hdr, err := c.stdout.ReadString('\n')
	if err != nil {
		return "", nil, err
	}
	hdr = strings.TrimSuffix(hdr, "\n")
	parts := strings.Split(hdr, " ")
	if len(parts) < 3 || parts[1] == "missing" {
		return "", nil, fmt.Errorf("git cat-file missing object %s (%q)", oid, hdr)
	}
	size, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return "", nil, fmt.Errorf("git cat-file invalid size %q: %w", hdr, err)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(c.stdout, buf); err != nil {
		return "", nil, err
	}
	// Consume trailing LF after object payload.
	if _, err := c.stdout.ReadByte(); err != nil {
		return "", nil, err
	}
	return parts[1], buf, nil
}

func (c *gitCatFileBatch) Close() {
	if c == nil {
		return
	}
	_ = c.inPipe.Close()
	_ = c.cmd.Wait()
}

func parseGitCommit(sha string, raw []byte) (*gitCommitObj, error) {
	hdrBytes, msgBytes, hasSep := bytes.Cut(raw, []byte("\n\n"))
	gc := &gitCommitObj{SHA: sha}
	if hasSep {
		gc.Message = string(msgBytes)
	}
	lines := strings.Split(string(hdrBytes), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, " ") {
			// Continuation of multi-line header (e.g. gpgsig).
			continue
		}
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch k {
		case "tree":
			gc.Tree = strings.TrimSpace(v)
		case "parent":
			gc.Parents = append(gc.Parents, strings.TrimSpace(v))
		case "author":
			gc.Author = parseGitIdent(v)
		case "committer":
			gc.Committer = parseGitIdent(v)
		}
	}
	if gc.Tree == "" {
		return nil, fmt.Errorf("gitbridge: commit %s missing tree header", sha)
	}
	if gc.Author.Time.IsZero() {
		gc.Author.Time = gc.Committer.Time
	}
	return gc, nil
}

// parseGitIdent parses "Name <email> 1700000000 -0800" from right to left.
func parseGitIdent(s string) gitIdent {
	s = strings.TrimSpace(s)
	var id gitIdent
	sp2 := strings.LastIndexByte(s, ' ')
	if sp2 < 0 {
		id.Name = s
		return id
	}
	id.TZ = s[sp2+1:]
	rest := strings.TrimSpace(s[:sp2])
	sp1 := strings.LastIndexByte(rest, ' ')
	if sp1 < 0 {
		id.Name = rest
		return id
	}
	if unixSec, err := strconv.ParseInt(rest[sp1+1:], 10, 64); err == nil {
		id.Time = time.Unix(unixSec, 0).UTC()
	}
	person := strings.TrimSpace(rest[:sp1])
	lt := strings.LastIndexByte(person, '<')
	gt := strings.LastIndexByte(person, '>')
	if lt >= 0 && gt > lt {
		id.Name = strings.TrimSpace(person[:lt])
		id.Email = strings.TrimSpace(person[lt+1 : gt])
	} else {
		id.Name = person
	}
	return id
}

func formatGitPerson(name, email string) string {
	switch {
	case name != "" && email != "":
		return fmt.Sprintf("%s <%s>", name, email)
	case name != "":
		return name
	case email != "":
		return fmt.Sprintf("<%s>", email)
	default:
		return "unknown <unknown@local>"
	}
}

// parseLFSPointer detects a Git LFS v1 pointer file and returns (sha256Hex, size, true).
func parseLFSPointer(data []byte) (string, int64, bool) {
	if len(data) == 0 || len(data) > 1024 {
		return "", 0, false
	}
	text := string(data)
	if !strings.HasPrefix(text, "version https://git-lfs.github.com/spec/v1\n") {
		return "", 0, false
	}
	var oid string
	var size int64 = -1
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "oid sha256:") {
			cand := strings.TrimSpace(strings.TrimPrefix(line, "oid sha256:"))
			if len(cand) == 64 {
				if _, err := hex.DecodeString(cand); err == nil {
					oid = strings.ToLower(cand)
				}
			}
		} else if strings.HasPrefix(line, "size ") {
			if n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "size ")), 10, 64); err == nil && n >= 0 {
				size = n
			}
		}
	}
	if oid == "" || size < 0 {
		return "", 0, false
	}
	return oid, size, true
}

func resolveLFSObject(ctx context.Context, gitDir, gitCommonDir, oid string, wantSize int64, pointerBytes []byte) ([]byte, error) {
	verifyLFS := func(data []byte) ([]byte, error) {
		if int64(len(data)) != wantSize {
			return nil, fmt.Errorf("LFS object %s size mismatch (%d != %d)", oid, len(data), wantSize)
		}
		sum := sha256.Sum256(data)
		gotOID := hex.EncodeToString(sum[:])
		if gotOID != oid {
			return nil, fmt.Errorf("LFS object %s SHA-256 mismatch (got %s)", oid, gotOID)
		}
		return data, nil
	}
	// Fast path: direct read from .git/lfs/objects/<aa>/<bb>/<oid> (no git-lfs binary required).
	objPath := filepath.Join(gitCommonDir, "lfs", "objects", oid[:2], oid[2:4], oid)
	if data, err := os.ReadFile(objPath); err == nil {
		return verifyLFS(data)
	}
	// Fallback: invoke `git lfs smudge` if installed.
	if _, err := exec.LookPath("git-lfs"); err == nil {
		cmd := exec.CommandContext(ctx, "git", "-C", gitDir, "lfs", "smudge")
		cmd.Stdin = bytes.NewReader(pointerBytes)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil {
			return verifyLFS(out.Bytes())
		}
	}
	return nil, fmt.Errorf("LFS object %s not found in %s (run `git lfs fetch --all` in source repo first)", oid, objPath)
}

// isReservedImportPath rejects Git metadata (`.git/...`) and untracked `.furl/`
// runtime files (while allowing tracked `.furl/views/...`, `.furl/diff.toml`,
// and `.furl/allowed_signers`).
func isReservedImportPath(p string) bool {
	if p == ".git" || strings.HasPrefix(p, ".git/") {
		return true
	}
	if p == ".furl" {
		return true
	}
	if strings.HasPrefix(p, ".furl/") {
		if strings.HasPrefix(p, ".furl/views/") || p == ".furl/diff.toml" || p == ".furl/allowed_signers" {
			return false
		}
		return true
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
