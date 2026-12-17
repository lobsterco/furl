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

	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/store"
)

// ImportProgress describes live progress during `Import`.
type ImportProgress struct {
	Phase        string        // "commits" | "packs" | "snapshots"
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

	// 2. Build gitSHA -> furlSnapshotHash map from existing snapshots when incremental.
	gitToFurl := map[string]string{}
	if opts.Incremental {
		if err := loadExistingGitMap(ctx, r, gitToFurl); err != nil {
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

	// Avoid per-object fsync stalls across tens of thousands of immutable
	// manifests and snapshots; packs, pack indexes, and refs remain fsynced.
	bulkLocal := r.Local
	if lfs, ok := r.Local.(*store.LocalFS); ok {
		bulkLocal = lfs.WithoutSync()
	}

	blobCache := map[string]cachedBlob{}
	linkCache := map[string]string{}
	treeCache := map[string]string{}                 // gitTreeOID -> furl manifestHash
	treeSubmodules := map[string]map[string]string{} // gitTreeOID -> submodule path -> commit OID
	rawTreeCache := map[string][]rawTreeEntry{}      // gitTreeOID -> direct (unflattened) child entries only
	writtenManifests := map[string]struct{}{}        // manifest hashes already persisted in r.Local
	furlAncestors := map[string][]string{}           // gitSHA -> furl ancestor hint chain
	manifestByGit := map[string]string{}             // gitSHA -> furl manifest hash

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
			cb, err = stageBlobBytes(ctx, pw, knownChunks, r.Cipher, data)
			if err != nil {
				return manifest.Entry{}, false, fmt.Errorf("gitbridge: stage %s: %w", it.Path, err)
			}
			blobCache[it.OID] = cb
			rep.BlobsChunked++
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

	// Buffer snapshot metadata in memory until ALL packs & pack indexes are
	// flushed (strict bottom-up persistence: packs -> indexes -> manifests ->
	// snapshots -> refs) so a mid-import failure never leaves dangling snapshots
	// pointing at unflushed chunks!
	type pendingSnapshot struct {
		gitSHA       string
		parentGitSHA []string
		snap         manifest.Snapshot
	}
	var pending []pendingSnapshot
	totalCommits := len(commitSHAs)
	emitProgress("commits", 0, totalCommits, true)

	for idx, sha := range commitSHAs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, already := gitToFurl[sha]; already {
			if _, ok := furlAncestors[sha]; !ok {
				if snap, serr := manifest.ReadSnapshotSealed(ctx, r.Content, gitToFurl[sha], r.Cipher); serr == nil {
					furlAncestors[sha] = snap.Ancestors
					manifestByGit[sha] = snap.Manifest
				}
			}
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
		pending = append(pending, pendingSnapshot{
			gitSHA:       sha,
			parentGitSHA: gc.Parents,
			snap: manifest.Snapshot{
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
	// writing any snapshot objects (bottom-up persistence invariant).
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

	// 5b. Persist snapshots in topological order now that every chunk & manifest is durable.
	totalPending := len(pending)
	if totalPending > 0 {
		emitProgress("snapshots", 0, totalPending, true)
	}
	for i, ps := range pending {
		var parents []string
		for _, pSHA := range ps.parentGitSHA {
			pFurl, ok := gitToFurl[pSHA]
			if !ok {
				return nil, fmt.Errorf("gitbridge: internal error: parent %s of %s not imported yet", pSHA, ps.gitSHA)
			}
			parents = append(parents, pFurl)
		}
		ps.snap.Parents = parents
		if len(parents) > 0 {
			parentAnc, ok := furlAncestors[ps.parentGitSHA[0]]
			if !ok {
				ps.snap.Ancestors = manifest.BuildAncestors(parents[0], nil)
			} else {
				ps.snap.Ancestors = manifest.BuildAncestors(parents[0], &manifest.Snapshot{Ancestors: parentAnc})
			}
		}
		furlHash, err := manifest.WriteSnapshotSealed(ctx, bulkLocal, ps.snap, r.Cipher)
		if err != nil {
			return nil, fmt.Errorf("gitbridge: write snapshot for %s: %w", ps.gitSHA, err)
		}
		gitToFurl[ps.gitSHA] = furlHash
		furlAncestors[ps.gitSHA] = ps.snap.Ancestors
		manifestByGit[ps.gitSHA] = ps.snap.Manifest
		rep.CommitsImported++
		emitProgress("snapshots", i+1, totalPending, false)
	}
	if totalPending > 0 {
		emitProgress("snapshots", totalPending, totalPending, true)
	}

	// Check whether r is a freshly initialized empty repo with only the default
	// placeholder "main" branch so importing a repo whose default branch is
	// "master" (e.g. jq, ripgrep) does not leave behind a stray empty "main".
	pruneEmptyMain := false
	if _, importingMain := selectedBranches["main"]; !importingMain && len(selectedBranches) > 0 {
		if mainRef, _, err := manifest.ReadRef(ctx, r.Local, "main"); err == nil && mainRef.Snapshot != "" {
			if snap, serr := manifest.ReadSnapshotSealed(ctx, r.Local, mainRef.Snapshot, r.Cipher); serr == nil && len(snap.Parents) == 0 && snap.Message == "initial commit" {
				if m, merr := manifest.LoadSealed(ctx, r.Local, snap.Manifest, r.Cipher); merr == nil {
					if ents, eerr := manifest.EntriesSealed(ctx, r.Local, m, r.Cipher); eerr == nil && len(ents) == 0 {
						pruneEmptyMain = true
					}
				}
			}
		}
	}

	// 5c. Write dirs/, locs/, and ancestors/ sidecars for imported branch and
	// tag tip manifests so fresh clones avoid a full tree walk on browse/cat.
	lookup := func(hash string) (chunk.Location, bool) {
		loc, _, ok, err := r.DB.ChunkLocationWithSource(hash)
		if err != nil {
			return chunk.Location{}, false
		}
		return loc, ok
	}
	tipManifest := func(gitSHA string) string {
		if mh := manifestByGit[gitSHA]; mh != "" {
			return mh
		}
		furlHash, ok := gitToFurl[gitSHA]
		if !ok || furlHash == "" {
			return ""
		}
		snap, serr := manifest.ReadSnapshotSealed(ctx, r.Content, furlHash, r.Cipher)
		if serr != nil {
			return ""
		}
		manifestByGit[gitSHA] = snap.Manifest
		furlAncestors[gitSHA] = snap.Ancestors
		return snap.Manifest
	}
	uniqueTipManifests := map[string]struct{}{}
	uniqueTipAncestors := map[string][]string{}
	for _, b := range branchNames {
		sha := selectedBranches[b]
		if mh := tipManifest(sha); mh != "" {
			uniqueTipManifests[mh] = struct{}{}
		}
		if len(furlAncestors[sha]) > 0 {
			uniqueTipAncestors[gitToFurl[sha]] = furlAncestors[sha]
		}
	}
	for _, tg := range tagNames {
		sha := selectedTags[tg]
		if mh := tipManifest(sha); mh != "" {
			uniqueTipManifests[mh] = struct{}{}
		}
		if len(furlAncestors[sha]) > 0 {
			uniqueTipAncestors[gitToFurl[sha]] = furlAncestors[sha]
		}
	}
	for mh := range uniqueTipManifests {
		if err := repo.WriteAcceleratorsForManifest(ctx, r.Content, bulkLocal, mh, r.Cipher, lookup); err != nil {
			return nil, fmt.Errorf("gitbridge: write accelerators for %s: %w", mh, err)
		}
	}
	for furlHash, anc := range uniqueTipAncestors {
		if err := manifest.WriteAncestorsSealed(ctx, bulkLocal, &manifest.AncestorList{
			Version:   manifest.AncestorListVersion,
			Snapshot:  furlHash,
			Ancestors: anc,
		}, r.Cipher); err != nil {
			return nil, fmt.Errorf("gitbridge: write ancestors for %s: %w", furlHash, err)
		}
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
	for _, tg := range tagNames {
		sha := selectedTags[tg]
		furlHash := gitToFurl[sha]
		if err := upsertLocalTagRef(ctx, r.Local, tg, furlHash, tipManifest(sha), now, by); err != nil {
			return nil, fmt.Errorf("gitbridge: write tag %q: %w", tg, err)
		}
		rep.Tags[tg] = furlHash
	}

	// 7. Point checkout at default branch (and optionally materialize working tree).
	// When Materialize is false (--no-checkout), keep r.Info.Head at the actually
	// materialized snapshot so `furl status` never reports false deletions and a
	// subsequent Materialize: true import writes the full tree cleanly (while
	// `furl push`, `furl check`, and `furl export` read refs/branches/<branch>).
	if defaultBranch != "" {
		defSnap := rep.Branches[defaultBranch]
		if opts.Materialize {
			if err := r.MaterializeHead(ctx, defaultBranch, defSnap); err != nil {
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

func stageBlobBytes(ctx context.Context, pw *chunk.PackWriter, known map[string]struct{}, cipher *furlcrypto.Cipher, data []byte) (cachedBlob, error) {
	var opts chunk.Options
	if cipher != nil {
		opts.HashFunc = cipher.ChunkID
	}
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

func upsertLocalBranchRef(ctx context.Context, st store.Store, branch, snap, manifestHash string, now time.Time, by string) error {
	ref := manifest.Ref{Snapshot: snap, Manifest: manifestHash, UpdatedAt: now, UpdatedBy: by}
	_, etag, err := manifest.ReadRef(ctx, st, branch)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, err = manifest.WriteRef(ctx, st, branch, ref, etag)
	return err
}

func upsertLocalTagRef(ctx context.Context, st store.Store, tag, snap, manifestHash string, now time.Time, by string) error {
	ref := manifest.Ref{Snapshot: snap, Manifest: manifestHash, UpdatedAt: now, UpdatedBy: by}
	_, etag, err := manifest.ReadTag(ctx, st, tag)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	_, err = manifest.WriteTag(ctx, st, tag, ref, etag)
	return err
}

// loadExistingGitMap walks snapshots reachable from existing local refs,
// remote refs (when a remote is configured), and HEAD via r.Content (local +
// remote read-through), mapping Meta["git_sha"] -> furlSnapshotHash so
// --incremental works on cloned repos AND freshly-initialized ephemeral CI
// mirror runners while ignoring any unreachable/dangling snapshots.
func loadExistingGitMap(ctx context.Context, r *repo.Repo, out map[string]string) error {
	var queue []string
	if branches, err := manifest.ListBranches(ctx, r.Local); err == nil {
		for _, ref := range branches {
			if ref.Snapshot != "" {
				queue = append(queue, ref.Snapshot)
			}
		}
	} else {
		return err
	}
	if tags, err := manifest.ListTags(ctx, r.Local); err == nil {
		for _, ref := range tags {
			if ref.Snapshot != "" {
				queue = append(queue, ref.Snapshot)
			}
		}
	} else {
		return err
	}
	if r.Remote != nil {
		// Best-effort remote ref discovery so fresh `furl init <remote>` +
		// `furl import git --incremental` (e.g. GitHub Actions mirror runners)
		// sees previously pushed commits without re-importing full history.
		if branches, err := manifest.ListBranches(ctx, r.Remote); err == nil {
			for _, ref := range branches {
				if ref.Snapshot != "" {
					queue = append(queue, ref.Snapshot)
				}
			}
		}
		if tags, err := manifest.ListTags(ctx, r.Remote); err == nil {
			for _, ref := range tags {
				if ref.Snapshot != "" {
					queue = append(queue, ref.Snapshot)
				}
			}
		}
	}
	if r.Info.Head != "" {
		queue = append(queue, r.Info.Head)
	}

	seen := map[string]bool{}
	for len(queue) > 0 {
		hash := queue[0]
		queue = queue[1:]
		if hash == "" || seen[hash] {
			continue
		}
		seen[hash] = true
		snap, err := manifest.ReadSnapshotSealed(ctx, r.Content, hash, r.Cipher)
		if err != nil {
			continue
		}
		if sha := snap.Meta["git_sha"]; sha != "" {
			out[sha] = hash
		}
		for _, p := range snap.Parents {
			if !seen[p] {
				queue = append(queue, p)
			}
		}
	}
	return nil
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

func revListTopoReverse(ctx context.Context, gitDir string, tips []string) ([]string, error) {
	args := append([]string{"rev-list", "--topo-order", "--reverse"}, tips...)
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
