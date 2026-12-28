package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
	"golang.org/x/sync/errgroup"
)

// CloneOptions configures CloneWithOptions.
type CloneOptions struct {
	Branch            string
	View              view.ViewSpec
	Endpoint          string
	PathStyle         bool
	VerifyConditional bool
	// History, when non-nil, fetches selected history metadata/content into
	// the durable local store after materializing the checkout. With no
	// Refs/AllRefs it defaults to the cloned branch; with no path selectors it
	// defaults to the clone's active view. Depth 0 means all reachable
	// ancestors (matching FetchHistory).
	History *FetchHistoryOptions
}

// Clone initializes a repository from a remote and materializes a branch.
func Clone(ctx context.Context, remoteURI, dir, branch string, spec view.ViewSpec, endpoint string, pathStyle bool, verifyConditional bool) (*Repo, error) {
	r, _, err := CloneWithOptions(ctx, remoteURI, dir, CloneOptions{
		Branch:            branch,
		View:              spec,
		Endpoint:          endpoint,
		PathStyle:         pathStyle,
		VerifyConditional: verifyConditional,
	})
	return r, err
}

// CloneWithOptions is Clone with optional post-checkout history deepening.
func CloneWithOptions(ctx context.Context, remoteURI, dir string, opts CloneOptions) (*Repo, *FetchHistoryReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}
	targetExisted := false
	if entries, rerr := os.ReadDir(absDir); rerr == nil {
		targetExisted = true
		if len(entries) > 0 {
			return nil, nil, fmt.Errorf("repo: destination %q already exists and is not empty", absDir)
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return nil, nil, rerr
	}
	r, rollback, err := initSkeleton(dir, remoteURI, opts.Endpoint, opts.PathStyle)
	if err != nil {
		return nil, nil, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			rollback()
			// Clone was allowed only into a nonexistent or empty directory; on
			// failure clear anything it created so a retry is not blocked by a
			// half-materialized destination.
			if targetExisted {
				if entries, rerr := os.ReadDir(absDir); rerr == nil {
					for _, entry := range entries {
						_ = os.RemoveAll(filepath.Join(absDir, entry.Name()))
					}
				}
			} else {
				_ = os.RemoveAll(absDir)
			}
		}
	}()
	if err := cloneFromRemote(ctx, r, opts.Branch, opts.View, opts.VerifyConditional); err != nil {
		return nil, nil, err
	}
	var history *FetchHistoryReport
	if opts.History != nil {
		h := *opts.History
		if !h.AllRefs && len(h.Refs) == 0 {
			h.Refs = []string{r.Info.Branch}
		}
		rep, herr := r.FetchHistory(ctx, h)
		if herr != nil {
			return nil, nil, herr
		}
		history = rep
	}
	succeeded = true
	return r, history, nil
}

func cloneFromRemote(ctx context.Context, r *Repo, branch string, spec view.ViewSpec, verifyConditional bool) error {
	if r.Remote == nil {
		return fmt.Errorf("repo: clone requires a remote")
	}
	reportStage(ctx, "clone", "resolving repository metadata")
	// The conditional-write probe is independent of metadata reads; run it
	// concurrently and wait before materialization so its round trips overlap
	// with snapshot/manifest/locs resolution instead of extending startup.
	probeCtx, cancelProbe := context.WithCancel(ctx)
	probeDone := make(chan struct{})
	var probeErr error
	skipProbe := false
	if skipper, ok := r.Remote.(store.ConditionalProbeSkipper); ok {
		skipProbe = skipper.SkipConditionalWriteProbe()
	}
	if verifyConditional && !skipProbe {
		if prober, ok := r.Remote.(store.ConditionalProber); ok {
			go func() {
				defer close(probeDone)
				probeErr = prober.ProbeConditionalWrites(probeCtx)
			}()
		} else {
			close(probeDone)
		}
	} else {
		close(probeDone)
	}
	defer func() {
		cancelProbe()
		<-probeDone
	}()
	waitProbe := func() error {
		<-probeDone
		return probeErr
	}

	// Copy config.json and keys/ from remote into local-store so encrypted
	// repos unlock cleanly and remain openable offline. The branch ref is
	// independent of both, so resolve all three in one round-trip wave.
	defaultBranch := strings.TrimSpace(branch) == ""
	if defaultBranch {
		branch = "main"
	}
	var (
		keysErr   error
		cfgErr    error
		remoteCfg remoteConfigDoc
		ref       *manifest.Ref
		refErr    error
	)
	var metaWG sync.WaitGroup
	metaWG.Add(3)
	go func() {
		defer metaWG.Done()
		if _, err := copyPrefix(ctx, r.Remote, r.Local, "keys/"); err != nil {
			keysErr = fmt.Errorf("repo: fetch keys: %w", err)
		}
	}()
	go func() {
		defer metaWG.Done()
		rc, _, cerr := r.Remote.Get(ctx, "config.json")
		if cerr != nil {
			if !errors.Is(cerr, store.ErrNotFound) {
				cfgErr = cerr
			}
			return
		}
		cfgBytes, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			cfgErr = readErr
			return
		}
		if _, putErr := r.Local.PutIfAbsent(ctx, "config.json", bytes.NewReader(cfgBytes)); putErr != nil && !errors.Is(putErr, store.ErrAlreadyExists) {
			cfgErr = putErr
			return
		}
		var decoded remoteConfigDoc
		if err := json.Unmarshal(cfgBytes, &decoded); err != nil {
			cfgErr = fmt.Errorf("repo: decode config.json: %w", err)
			return
		}
		remoteCfg = decoded
	}()
	go func() {
		defer metaWG.Done()
		ref, _, refErr = manifest.ReadRef(ctx, r.Remote, branch)
	}()
	metaWG.Wait()
	if keysErr != nil {
		return keysErr
	}
	if cfgErr != nil {
		return cfgErr
	}
	if remoteCfg.RequireSigned {
		r.Cfg.RequireSigned = true
		if err := workspace.SaveRepoConfig(r.RepoRoot, *r.Cfg); err != nil {
			return err
		}
	}
	if refErr != nil {
		if errors.Is(refErr, store.ErrNotFound) {
			if names, lerr := manifest.ListBranchNames(ctx, r.Remote); lerr == nil && len(names) > 0 {
				if defaultBranch && len(names) == 1 {
					branch = names[0]
					ref, _, refErr = manifest.ReadRef(ctx, r.Remote, branch)
				} else {
					return fmt.Errorf("repo: remote has no branch %q (available: %s)", branch, strings.Join(names, ", "))
				}
			}
			if refErr != nil {
				if errors.Is(refErr, store.ErrNotFound) {
					return fmt.Errorf("repo: remote has no branch %q", branch)
				}
				return refErr
			}
		} else {
			return refErr
		}
	}
	chunker, err := chunkerOptionsFromConfig(remoteCfg)
	if err != nil {
		return err
	}
	r.chunker = chunker
	cipher, err := cipherFromConfigDoc(ctx, r.Content, remoteCfg, "")
	if err != nil {
		return err
	}
	r.Cipher = cipher

	// Tag refs are independent of the snapshot/manifest reads and of the
	// working-tree checkout; start syncing them now so their round trips
	// overlap metadata resolution and the conditional-write probe.
	tagsCtx, cancelTags := context.WithCancel(ctx)
	tagsDone := make(chan struct{})
	var tagsErr error
	// Tag refs are copied from the remote and are not the source of truth for
	// an in-progress clone; skip per-tag fsync for bulk copies (atomic temp
	// rename visibility is preserved, and mutable branch refs still fsync).
	tagsDst := r.Local
	if lf, ok := tagsDst.(*store.LocalFS); ok {
		tagsDst = lf.WithoutSync()
	}
	go func() {
		defer close(tagsDone)
		tagsErr = syncMissingTags(tagsCtx, r.Remote, tagsDst)
	}()
	defer func() {
		cancelTags()
		<-tagsDone
	}()
	waitTags := func() error {
		<-tagsDone
		return tagsErr
	}

	reportStage(ctx, "clone", "loading snapshot manifest")
	// Prefer leaf chunk-location sidecars (a handful of small objects) over
	// listing/downloading every historical indexes/* object just to locate the
	// current snapshot's chunks. Missing locations still fall back to
	// SyncIndexes lazily inside prefetchChunks/fetchChunk.
	entries, locs, err := r.loadCloneMetadata(ctx, r.Remote, ref.Snapshot, ref.Manifest)
	if err != nil {
		return err
	}
	if err := r.hydrateViewDefsAt(ctx, r.Dir, entries, nil); err != nil {
		return err
	}
	spec = r.resolveCheckoutView(spec, view.FullSpec(), entries)

	reportStage(ctx, "clone", "preparing checkout")
	r.Info.Branch = branch
	r.Info.Head = ref.Snapshot
	r.Info.View = spec
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return err
	}
	if err := r.register(); err != nil {
		return err
	}
	if err := r.setLocalRef(ctx, branch, ref.Snapshot); err != nil {
		return err
	}
	if err := waitProbe(); err != nil {
		return err
	}

	source := r.Cfg.DefaultRemote
	if source == "" {
		source = workspace.DefaultRemoteName
	}
	// Chunk locations are not needed before bytes can start flowing: the
	// materializer uses the in-memory map directly and the pack index entries are
	// inserted asynchronously while files/chunks transfer.
	var bgWG sync.WaitGroup
	var locErr error
	if len(locs) > 0 {
		rows := make([]workspace.ChunkLocationRow, 0, len(locs))
		for h, loc := range locs {
			rows = append(rows, workspace.ChunkLocationRow{
				Hash:     h,
				Location: loc,
				Source:   source,
			})
		}
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			locErr = r.DB.PutChunkLocations(rows)
		}()
	}

	matcher, err := matcherFor(r.Dir, spec)
	if err != nil {
		bgWG.Wait()
		return err
	}
	// Full clone materializes a working copy of every file; avoid duplicating
	// thousands of chunks into the optional .furl/cache inode tree during the
	// initial checkout. Later fetch/restore/cat operations cache as needed.
	matErr := r.writeEntriesWithSeed(ctx, r.Dir, matcher, entries, "", false, true, locs, source, true)
	bgWG.Wait()
	tagsErr = waitTags()
	if matErr != nil {
		return matErr
	}
	if locErr != nil {
		return fmt.Errorf("repo: cache clone chunk locations: %w", locErr)
	}
	if tagsErr != nil {
		return fmt.Errorf("repo: fetch tags: %w", tagsErr)
	}
	return nil
}

// PushOptions configures remote tag handling during a push.
type PushOptions struct {
	// ForceTags overwrites remote tags whose snapshot differs from the local
	// tag. Without it, such conflicts fail the push instead of being ignored.
	ForceTags bool
}

// Push copies local objects to the default remote and fast-forwards the remote branch.
func (r *Repo) Push(ctx context.Context) error {
	return r.PushTo(ctx, "")
}

// PushTo copies objects to the named remote ("" means the default remote) and
// fast-forwards the remote branch. When pushing to a secondary remote, objects
// are sourced from local + default remote so cross-cloud mirroring and bucket
// migrations (`clone s3://... && remote add r2 r2://... && push r2`) work in
// one command.
func (r *Repo) PushTo(ctx context.Context, remoteName string) error {
	return r.PushToOptions(ctx, remoteName, PushOptions{})
}

// PushToOptions is PushTo with explicit push behavior options.
func (r *Repo) PushToOptions(ctx context.Context, remoteName string, opts PushOptions) error {
	if r.Info.Branch == "" {
		return fmt.Errorf("repo: cannot push a detached checkout; run `furl branch create <name>` then `furl branch switch <name>` first")
	}
	if err := r.ensureNoPendingMerge("push"); err != nil {
		return err
	}
	return r.pushBranchTo(ctx, r.Info.Branch, remoteName, opts)
}

// PushBranchTo pushes the named local branch to the named remote ("" means the
// default remote), fast-forwarding only (CAS, never force-push).
func (r *Repo) PushBranchTo(ctx context.Context, branch, remoteName string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return fmt.Errorf("repo: branch name is required")
	}
	if err := r.ensureBranchNotMerging(branch, "push"); err != nil {
		return err
	}
	return r.pushBranchTo(ctx, branch, remoteName, PushOptions{})
}

func pushStateMetaKey(remoteName string, rc workspace.RemoteConfig) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%t", rc.URI, rc.Endpoint, rc.PathStyle)))
	return fmt.Sprintf("push-state:%s:%x", remoteName, sum[:12])
}

func (r *Repo) lastPushTime(remoteName string, rc workspace.RemoteConfig) time.Time {
	if r.DB == nil || rc.URI == "" {
		return time.Time{}
	}
	raw, ok, err := r.DB.GetMeta(pushStateMetaKey(remoteName, rc))
	if err != nil || !ok {
		return time.Time{}
	}
	ns, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || ns <= 0 {
		return time.Time{}
	}
	// Tolerate coarse filesystem mtime resolution by re-checking a short
	// overlap window; redundant puts of those few objects are harmless.
	return time.Unix(0, ns)
}

func (r *Repo) recordPushSuccess(remoteName string, rc workspace.RemoteConfig) {
	if r.DB == nil || rc.URI == "" {
		return
	}
	_ = r.DB.PutMeta(pushStateMetaKey(remoteName, rc), strconv.FormatInt(time.Now().UTC().UnixNano(), 10))
}

func (r *Repo) pushBranchTo(ctx context.Context, branch, remoteName string, opts PushOptions) error {
	dst, dstName, err := r.openRemoteByName(ctx, remoteName)
	if err != nil {
		return err
	}
	localRef, _, err := manifest.ReadRef(ctx, r.Local, branch)
	if err != nil {
		return fmt.Errorf("repo: read local branch %q: %w", branch, err)
	}

	// Fast preflight on Hub remotes: fail in one round-trip on protected
	// branches, read-only repos, or missing signatures before uploading any packs.
	localSigned := false
	var localSnap *manifest.Snapshot
	if snap, serr := manifest.ReadSnapshotSealed(ctx, r.Content, localRef.Snapshot, r.Cipher); serr == nil {
		localSnap = snap
		localSigned = snap.Signature != nil
	}
	if err := store.PreflightPush(ctx, dst, branch, localSigned); err != nil {
		return err
	}
	// Reuse the last successful push timestamp for this exact remote identity:
	// direct metadata uploads only send objects created since then, and config
	// is only uploaded on the first push rather than idempotently re-PUT every
	// time. A wiped .furl/state/ or changed remote URI simply falls back to full
	// idempotent uploads.
	rc, _, _ := r.Cfg.LookupRemote(dstName)
	lastPush := r.lastPushTime(dstName, rc)
	if lastPush.IsZero() {
		if err := r.writeRepoConfigToStore(ctx, dst); err != nil {
			return err
		}
	}

	var checkStore store.Store = r.Content
	if dst != r.Remote {
		checkStore = &layered{local: &layered{local: r.Local, remote: dst}, remote: r.Remote}
	}
	if !opts.ForceTags {
		if tagErr := checkTagPushConflicts(ctx, r.Local, dst); tagErr != nil {
			return tagErr
		}
	}

	var (
		remoteETag string
		beforeSnap string
	)
	if remoteRef, etag, err := manifest.ReadRef(ctx, dst, branch); err == nil {
		remoteETag = etag
		beforeSnap = remoteRef.Snapshot
		if remoteRef.Snapshot != localRef.Snapshot {
			ancestor, ancErr := manifest.IsAncestorSealed(ctx, checkStore, remoteRef.Snapshot, localRef.Snapshot, r.Cipher)
			if ancErr != nil {
				return ancErr
			}
			if !ancestor {
				if remoteName != "" {
					return fmt.Errorf("repo: remote %s branch %q has commits you do not have; run `furl pull %s` first", dstName, branch, dstName)
				}
				return fmt.Errorf("repo: remote %q has commits you do not have; run `furl pull` first", branch)
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	conc := r.Cfg.Concurrency
	if conc <= 0 {
		conc = workspace.DefaultConcurrency
	}
	var src store.Store = r.Local
	if dst != r.Remote && r.Remote != nil {
		// Mirror from local + default remote when pushing to a secondary remote,
		// unless default remote is unreachable/offline (in which case local-only
		// uploads still proceed cleanly).
		if _, listErr := r.Remote.List(ctx, "snapshots/"); listErr == nil {
			src = r.Content
		}
	}
	prefixes := []string{"packs/", "indexes/", "manifests/", "snapshots/"}
	for _, sidecarPrefix := range []string{"dirs/", "locs/", "logs/"} {
		if infos, lerr := src.List(ctx, sidecarPrefix); lerr == nil && len(infos) > 0 {
			prefixes = append(prefixes, sidecarPrefix)
		}
	}
	// Derived sidecars are best-effort accelerators: upload sidecars for the
	// pushed ref tips (branch + tags) so Hub/browse/clone fast paths work
	// immediately, but don't upload every ancestor's historical accelerators.
	// Missing historical sidecars are rebuilt lazily (Hub best-effort backfill
	// or `furl backfill`).
	var allowedSidecars map[string]struct{}
	if localSnap != nil && localSnap.Manifest != "" {
		allowedSidecars = make(map[string]struct{})
		addTip := func(snapHash string, snap *manifest.Snapshot) bool {
			if snap == nil || snap.Manifest == "" {
				return false
			}
			root, lerr := manifest.LoadSealed(ctx, r.Content, snap.Manifest, r.Cipher)
			if lerr != nil {
				return false
			}
			allowedSidecars[manifest.DirIndexKey(snap.Manifest)] = struct{}{}
			allowedSidecars[manifest.CommitLogChunkKey(snapHash)] = struct{}{}
			if len(root.Pages) == 0 {
				allowedSidecars[manifest.LeafAcceleratorKey(snap.Manifest)] = struct{}{}
			} else {
				for _, page := range root.Pages {
					allowedSidecars[manifest.LeafAcceleratorKey(page.Hash)] = struct{}{}
				}
			}
			return true
		}
		if !addTip(localRef.Snapshot, localSnap) {
			allowedSidecars = nil
		} else if tags, terr := manifest.ListTags(ctx, r.Local); terr != nil {
			allowedSidecars = nil
		} else {
			for _, tr := range tags {
				if tr.Snapshot == "" || tr.Snapshot == localRef.Snapshot {
					continue
				}
				snap, serr := manifest.ReadSnapshotSealed(ctx, r.Content, tr.Snapshot, r.Cipher)
				if serr != nil || !addTip(tr.Snapshot, snap) {
					allowedSidecars = nil
					break
				}
			}
		}
	}
	includeKeys := r.Cipher != nil
	if !includeKeys {
		if keyInfos, lerr := r.Local.List(ctx, "keys/"); lerr != nil || len(keyInfos) > 0 {
			includeKeys = true
		}
	}
	if includeKeys {
		prefixes = append([]string{"keys/"}, prefixes...)
	}
	remoteInfosByPrefix := make([][]store.ObjectInfo, len(prefixes))
	uploadGroup, uploadCtx := errgroup.WithContext(ctx)
	for i, prefix := range prefixes {
		i, prefix := i, prefix
		prefixConc := conc
		// Tiny immutable metadata objects (manifests ~2KB, snapshots ~500B,
		// sidecars) are latency-bound rather than bandwidth-bound; scale
		// concurrency higher than large 32 MiB pack uploads so initial monorepo
		// pushes fly.
		if (prefix == "manifests/" || prefix == "snapshots/" || prefix == "dirs/" || prefix == "locs/" || prefix == "logs/") && prefixConc < 64 {
			prefixConc = 64
		}
		uploadGroup.Go(func() error {
			var allow func(string) bool
			sidecar := prefix == "dirs/" || prefix == "locs/" || prefix == "logs/"
			if allowedSidecars != nil && sidecar {
				allow = func(key string) bool {
					_, ok := allowedSidecars[key]
					return ok
				}
			}
			since := lastPush
			if sidecar {
				// Sidecars are uploaded selectively (tip + tag tips) and historical
				// ones may never have been pushed, so don't time-skip old keys as if
				// a prior push had uploaded every sidecar.
				since = time.Time{}
			}
			_, listing, err := copyPrefixConcurrentListingSinceFiltered(uploadCtx, src, dst, prefix, prefixConc, "push", since, allow)
			if err != nil {
				return fmt.Errorf("repo: upload %s: %w", strings.TrimSuffix(prefix, "/"), err)
			}
			remoteInfosByPrefix[i] = listing
			return nil
		})
	}
	// All packs, indexes, manifests, and snapshots must finish uploading before
	// the remote branch ref is CAS-updated below.
	if err := uploadGroup.Wait(); err != nil {
		return err
	}
	var remoteIndexInfos []store.ObjectInfo
	for i, prefix := range prefixes {
		if prefix == "indexes/" {
			remoteIndexInfos = remoteInfosByPrefix[i]
			break
		}
	}
	// If localRef or any newly pushed ancestor commit references chunks pulled
	// from another remote (e.g. `furl pull gcs && furl push origin`), ensure
	// their packs & indexes are copied to dst too.
	if err := r.copyReferencedSecondaryPacks(ctx, dst, dstName, localRef.Snapshot, beforeSnap, conc); err != nil {
		return err
	}
	// Best-effort additive compaction of remote indexes (never fails a push).
	r.maybeCompactRemoteIndexes(ctx, dst, remoteIndexInfos)

	refManifest := localRef.Manifest
	if localSnap != nil {
		refManifest = localSnap.Manifest
	}
	ref := manifest.Ref{Snapshot: localRef.Snapshot, Manifest: refManifest, UpdatedAt: time.Now().UTC(), UpdatedBy: r.Config().AuthorDisplay()}
	for attempt := 0; attempt < 3; attempt++ {
		_, err = manifest.WriteRef(ctx, dst, branch, ref, remoteETag)
		if err == nil {
			if beforeSnap != localRef.Snapshot {
				if evErr := r.emitPushEventTo(ctx, dst, branch, beforeSnap, localRef.Snapshot); evErr != nil {
					return evErr
				}
			}
			if tagErr := syncTagsForPush(ctx, r.Local, dst, opts.ForceTags); tagErr != nil {
				return fmt.Errorf("repo: push tags: %w", tagErr)
			}
			r.recordPushSuccess(dstName, rc)
			return nil
		}
		if !errors.Is(err, store.ErrPreconditionFailed) {
			return err
		}
		if remoteRef, etag, readErr := manifest.ReadRef(ctx, dst, branch); readErr == nil {
			if remoteRef.Snapshot == localRef.Snapshot {
				if tagErr := syncTagsForPush(ctx, r.Local, dst, opts.ForceTags); tagErr != nil {
					return fmt.Errorf("repo: push tags: %w", tagErr)
				}
				r.recordPushSuccess(dstName, rc)
				return nil
			}
			ancestor, ancErr := manifest.IsAncestorSealed(ctx, checkStore, remoteRef.Snapshot, localRef.Snapshot, r.Cipher)
			if ancErr != nil {
				return ancErr
			}
			if !ancestor {
				if remoteName != "" {
					return fmt.Errorf("repo: remote %s branch %q has commits you do not have; run `furl pull %s` first", dstName, branch, dstName)
				}
				return fmt.Errorf("repo: remote %q has commits you do not have; run `furl pull` first", branch)
			}
			remoteETag = etag
			beforeSnap = remoteRef.Snapshot
		} else if errors.Is(readErr, store.ErrNotFound) {
			remoteETag = ""
			beforeSnap = ""
		} else {
			return readErr
		}
	}
	return fmt.Errorf("repo: remote branch %q kept changing; retry", branch)
}

// compactIndexThreshold is the number of uncompacted remote .idx objects newer
// than the latest compacted index that triggers a best-effort compacted
// multi-pack index write during push.
const (
	compactIndexThreshold = 8
	compactOverlapWindow  = 5 * time.Minute
	compactIndexTimeout   = 10 * time.Second
	compactConcurrency    = 8
)

// maybeCompactRemoteIndexes incrementally merges the latest compacted index
// (if any) plus recently added uncompacted indexes into a single deterministic
// indexes/c-<hash>.idx once at least compactIndexThreshold uncompacted indexes
// are newer than the latest compacted index.
//
// Reads check r.Local before dst and run concurrently via errgroup inside a
// bounded timeout so compaction stays O(compactIndexThreshold) and ~1-2 RTTs
// regardless of repository history depth. Compaction is strictly best-effort
// and additive (never deleting existing .idx files).
func (r *Repo) maybeCompactRemoteIndexes(ctx context.Context, dst store.Store, infos []store.ObjectInfo) {
	if dst == nil || len(infos) == 0 {
		return
	}
	var (
		hasCompacted    bool
		newestCompacted store.ObjectInfo
		uncompacted     []store.ObjectInfo
	)
	for _, info := range infos {
		if !strings.HasPrefix(info.Key, "indexes/") || !strings.HasSuffix(info.Key, ".idx") {
			continue
		}
		if strings.HasPrefix(strings.TrimPrefix(info.Key, "indexes/"), "c-") {
			if !hasCompacted ||
				info.LastModified.After(newestCompacted.LastModified) ||
				(info.LastModified.Equal(newestCompacted.LastModified) && info.Size > newestCompacted.Size) ||
				(info.LastModified.Equal(newestCompacted.LastModified) && info.Size == newestCompacted.Size && info.Key < newestCompacted.Key) {
				newestCompacted = info
				hasCompacted = true
			}
			continue
		}
		uncompacted = append(uncompacted, info)
	}

	newUncompacted := 0
	for _, info := range uncompacted {
		if !hasCompacted || newestCompacted.LastModified.IsZero() || info.LastModified.After(newestCompacted.LastModified) {
			newUncompacted++
		}
	}
	if newUncompacted < compactIndexThreshold {
		return
	}

	// Build minimal incremental read set: latest compacted index + uncompacted
	// indexes within the overlap window (or all uncompacted when no timestamped
	// compacted index exists yet).
	toRead := make([]string, 0, newUncompacted+2)
	if hasCompacted {
		toRead = append(toRead, newestCompacted.Key)
	}
	cutoff := newestCompacted.LastModified.Add(-compactOverlapWindow)
	for _, info := range uncompacted {
		if !hasCompacted || newestCompacted.LastModified.IsZero() || info.LastModified.IsZero() || info.LastModified.After(cutoff) {
			toRead = append(toRead, info.Key)
		}
	}
	if len(toRead) == 0 {
		return
	}

	compactCtx, cancel := context.WithTimeout(ctx, compactIndexTimeout)
	defer cancel()

	perFile := make([][]chunk.IndexEntry, len(toRead))
	g, gctx := errgroup.WithContext(compactCtx)
	g.SetLimit(compactConcurrency)
	for i, key := range toRead {
		g.Go(func() error {
			var (
				rc  io.ReadCloser
				err error
			)
			if r.Local != nil {
				rc, _, err = r.Local.Get(gctx, key)
				if err != nil && rc != nil {
					_ = rc.Close()
					rc = nil
				}
			}
			if rc == nil || err != nil {
				rc, _, err = dst.Get(gctx, key)
				if err != nil {
					return err
				}
			}
			data, rerr := io.ReadAll(rc)
			_ = rc.Close()
			if rerr != nil {
				return rerr
			}
			idx, perr := chunk.ParseIndexWithCipher(data, r.Cipher)
			if perr != nil {
				return perr
			}
			local := make([]chunk.IndexEntry, 0, 64)
			for _, p := range idx.Packs {
				for _, c := range p.Chunks {
					local = append(local, chunk.IndexEntry{
						ChunkHash:   c.Hash,
						PackHash:    p.PackHash,
						Offset:      c.Offset,
						StoredLen:   c.StoredLen,
						RawLen:      c.RawLen,
						Compression: c.Compression,
					})
				}
			}
			perFile[i] = local
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return
	}

	total := 0
	for _, s := range perFile {
		total += len(s)
	}
	if total == 0 {
		return
	}
	entries := make([]chunk.IndexEntry, 0, total)
	for _, s := range perFile {
		entries = append(entries, s...)
	}
	_, _ = chunk.WriteCompactedIndexWithCipher(compactCtx, dst, entries, r.Cipher)
}

// copyReferencedSecondaryPacks walks snapHash and its ancestor snapshots (until
// reaching beforeSnap), checks which referenced packs are NOT yet present on
// dst, and copies indexes & packs only from source remotes that actually hold
// missing packs (so offline remotes whose packs dst already has are never
// contacted).
func (r *Repo) copyReferencedSecondaryPacks(ctx context.Context, dst store.Store, dstName, snapHash, beforeSnap string, conc int) error {
	if snapHash == "" || len(r.Cfg.Remotes) < 2 {
		return nil
	}
	readStore := &layered{local: r.Local, remote: dst}
	if r.Remote != nil && r.Remote != dst {
		readStore = &layered{local: readStore, remote: r.Remote}
	}

	visited := map[string]bool{}
	queue := []string{snapHash}
	neededBySource := map[string]map[string]struct{}{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == "" || cur == beforeSnap || visited[cur] {
			continue
		}
		visited[cur] = true
		snap, err := manifest.ReadSnapshotSealed(ctx, readStore, cur, r.Cipher)
		if err != nil {
			return fmt.Errorf("repo: inspect pushed snapshot %s: %w", cur, err)
		}
		m, err := manifest.LoadSealed(ctx, readStore, snap.Manifest, r.Cipher)
		if err != nil {
			return fmt.Errorf("repo: load manifest for snapshot %s: %w", cur, err)
		}
		entries, err := manifest.EntriesSealed(ctx, readStore, m, r.Cipher)
		if err != nil {
			return fmt.Errorf("repo: read entries for snapshot %s: %w", cur, err)
		}
		for _, e := range entries {
			for _, h := range e.Chunks {
				loc, srcName, ok, err := r.DB.ChunkLocationWithSource(h)
				if err != nil {
					return err
				}
				if !ok || srcName == "" || srcName == "local" || srcName == "remote" || srcName == dstName {
					continue
				}
				if neededBySource[srcName] == nil {
					neededBySource[srcName] = map[string]struct{}{}
				}
				neededBySource[srcName][loc.PackHash] = struct{}{}
			}
		}
		for _, parent := range snap.Parents {
			if parent != "" && parent != beforeSnap && !visited[parent] {
				queue = append(queue, parent)
			}
		}
	}
	if len(neededBySource) == 0 {
		return nil
	}

	// Check which packs dst already has so we skip any source remote whose
	// referenced packs are already mirrored (and never fail when it is offline).
	dstPackObjs, err := dst.List(ctx, "packs/")
	if err != nil {
		return fmt.Errorf("repo: list destination packs: %w", err)
	}
	dstPacks := make(map[string]struct{}, len(dstPackObjs))
	for _, info := range dstPackObjs {
		dstPacks[info.Key] = struct{}{}
	}

	for srcName, packHashes := range neededBySource {
		needsCopy := false
		for ph := range packHashes {
			if _, present := dstPacks["packs/"+ph+".pack"]; !present {
				needsCopy = true
				break
			}
		}
		if !needsCopy {
			continue
		}
		srcStore, _, err := r.openRemoteByName(ctx, srcName)
		if err != nil {
			return fmt.Errorf("repo: open source remote %q for cross-remote push: %w", srcName, err)
		}
		if srcStore == nil || srcStore == dst {
			continue
		}
		// Copy indexes before packs so an interrupted pack copy leaves dst
		// missing a pack and ensures retry re-copies both cleanly.
		for _, prefix := range []string{"indexes/", "packs/"} {
			if _, err := copyPrefixConcurrent(ctx, srcStore, dst, prefix, conc, "push"); err != nil {
				return fmt.Errorf("repo: mirror %s from %s: %w", strings.TrimSuffix(prefix, "/"), srcName, err)
			}
		}
	}
	return nil
}

// Pull fast-forwards the checkout onto the default remote branch.
func (r *Repo) Pull(ctx context.Context) (string, error) {
	return r.PullFrom(ctx, "")
}

// PullFrom fast-forwards the checkout onto the named remote's branch ("" means
// the default remote).
func (r *Repo) PullFrom(ctx context.Context, remoteName string) (string, error) {
	branch := r.Info.Branch
	if branch == "" {
		return "", fmt.Errorf("repo: cannot pull a detached checkout; switch to a branch first")
	}
	if err := r.ensureNoPendingMerge("pull"); err != nil {
		return "", err
	}
	src, srcName, err := r.openRemoteByName(ctx, remoteName)
	if err != nil {
		return "", err
	}
	ref, _, err := manifest.ReadRef(ctx, src, branch)
	if err != nil {
		return "", err
	}
	if ref.Snapshot == r.Info.Head {
		if err := r.setLocalRef(ctx, branch, ref.Snapshot); err != nil {
			return "", err
		}
		if err := syncMissingTags(ctx, src, r.Local); err != nil {
			return "", fmt.Errorf("repo: fetch tags: %w", err)
		}
		return "already up to date", nil
	}
	if src != r.Remote {
		if err := r.cacheRemoteMetadata(ctx, src, ref.Snapshot); err != nil {
			return "", err
		}
		if err := r.syncIndexesFromRemote(ctx, src, srcName); err != nil {
			return "", err
		}
	}
	ok, err := manifest.IsAncestorSealed(ctx, r.Content, r.Info.Head, ref.Snapshot, r.Cipher)
	if err != nil {
		return "", err
	}
	if !ok {
		mergeTarget := "remote/" + branch
		if remoteName != "" {
			mergeTarget = srcName + "/" + branch
		}
		return "", fmt.Errorf("repo: local branch and remote %q have diverged; run `furl merge %s` to reconcile", branch, mergeTarget)
	}
	// Refuse to overwrite uncommitted edits that conflict with incoming files
	// (matching git's fast-forward safety), while allowing unrelated dirty files.
	st, serr := r.Status(ctx)
	if serr != nil {
		return "", serr
	}
	if len(st.Changes) > 0 {
		oldManifest, oldHash, merr := r.manifestAndHash(ctx, r.Info.Head)
		if merr != nil {
			return "", merr
		}
		newManifest, newHash, merr := r.manifestAndHash(ctx, ref.Snapshot)
		if merr != nil {
			return "", merr
		}
		remoteChanges, derr := manifest.DiffManifestsSealed(ctx, r.Content, oldManifest, newManifest, oldHash, newHash, r.Cipher)
		if derr != nil {
			return "", derr
		}
		localDirty := make(map[string]struct{}, len(st.Changes))
		localPaths := make([]string, 0, len(st.Changes))
		for _, c := range st.Changes {
			localDirty[c.Path] = struct{}{}
			localPaths = append(localPaths, c.Path)
		}
		sort.Strings(localPaths)
		conflicts := map[string]string{}
		for _, c := range remoteChanges {
			if _, dirty := localDirty[c.Path]; dirty {
				conflicts[c.Path] = c.Path
				continue
			}
			// Local file at an ancestor path (e.g. local "foo" collides with incoming "foo/bar").
			for p := c.Path; ; {
				i := strings.LastIndexByte(p, '/')
				if i < 0 {
					break
				}
				p = p[:i]
				if _, dirty := localDirty[p]; dirty {
					conflicts[c.Path] = p
					break
				}
			}
			// Local path below an incoming file/directory path.
			prefix := c.Path + "/"
			if i := sort.SearchStrings(localPaths, prefix); i < len(localPaths) && strings.HasPrefix(localPaths[i], prefix) {
				conflicts[c.Path] = localPaths[i]
			}
		}
		if len(conflicts) > 0 {
			keys := make([]string, 0, len(conflicts))
			for k := range conflicts {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				if conflicts[k] == k {
					parts = append(parts, k)
				} else {
					parts = append(parts, fmt.Sprintf("%s (local %s)", k, conflicts[k]))
				}
			}
			return "", fmt.Errorf("repo: uncommitted changes would be overwritten by pull: %s (commit or discard them first)", strings.Join(parts, ", "))
		}
	}
	if err := r.applySnapshot(ctx, ref.Snapshot, r.Info.View, r.Dir); err != nil {
		return "", err
	}
	if err := r.setLocalRef(ctx, branch, ref.Snapshot); err != nil {
		return "", err
	}
	if err := syncMissingTags(ctx, src, r.Local); err != nil {
		return "", fmt.Errorf("repo: fetch tags: %w", err)
	}
	return "fast-forwarded to " + ref.Snapshot, nil
}
