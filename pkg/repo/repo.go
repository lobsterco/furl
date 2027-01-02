package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
	"golang.org/x/sync/errgroup"
)

// Repo is an opened working checkout plus its shared object stores.
type Repo struct {
	RepoRoot string // directory holding .furl
	Dir      string // working directory (primary root or a worktree)
	Cfg      *workspace.RepoConfig
	Info     workspace.CheckoutInfo

	Local   store.Store
	Remote  store.Store
	Content *layered
	DB      *workspace.DB
	Cache   *workspace.Cache
	Cipher  *furlcrypto.Cipher // nil when unencrypted
	chunker chunk.Options      // from config.json; normalized on use

	remotesMu sync.Mutex
	remotes   map[string]store.Store
}

// InitOptions configures repository initialization.
type InitOptions struct {
	RemoteURI   string
	Endpoint    string
	PathStyle   bool
	Encrypt     bool
	Recipients  []string // age1... or ssh-ed25519/... public keys or .pub paths
	KeyFile     string   // optional explicit private key file
	NoGitignore bool     // disable honoring .gitignore alongside .furlignore
	Sign        bool     // require signed commits in this repository
}

// ErrNothingToDo signals a no-op command such as committing a clean tree.
var ErrNothingToDo = errors.New("repo: nothing to do")

// Init creates an unencrypted repository at dir, optionally bound to a remote
// URI with an explicit scheme (use file:// for local folders).
func Init(dir, remoteURI, endpoint string, pathStyle bool) (*Repo, error) {
	return InitWithOptions(dir, InitOptions{
		RemoteURI: remoteURI,
		Endpoint:  endpoint,
		PathStyle: pathStyle,
	})
}

// initSkeleton creates .furl/repo.json, .furl/checkout.json, and opens stores
// without writing config.json or an initial commit yet. Used by Init and Clone.
func initSkeleton(dir, remoteURI, endpoint string, pathStyle bool) (r *Repo, cleanup func(), err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}
	if _, err := os.Stat(workspace.RepoConfigPath(abs)); err == nil {
		return nil, nil, fmt.Errorf("repo: %s is already a furl repository", abs)
	}
	_, dirStatErr := os.Stat(abs)
	dirExisted := dirStatErr == nil
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, nil, err
	}

	furlDirExisted := false
	if fi, statErr := os.Stat(workspace.Dir(abs)); statErr == nil && fi.IsDir() {
		furlDirExisted = true
	}
	rollback := func() {
		if r != nil {
			_ = r.Close()
			r = nil
		}
		if !furlDirExisted {
			_ = os.RemoveAll(workspace.Dir(abs))
		}
		if !dirExisted {
			if entries, rerr := os.ReadDir(abs); rerr == nil && len(entries) == 0 {
				_ = os.Remove(abs)
			}
		}
	}

	cfg := workspace.RepoConfig{RepoID: workspace.NewID("rep")}
	if remoteURI != "" {
		rc := resolveRemoteConfig(workspace.RemoteConfig{URI: remoteURI, Endpoint: endpoint, PathStyle: pathStyle})
		cfg.Remote = rc
		cfg.DefaultRemote = workspace.DefaultRemoteName
		cfg.Remotes = map[string]workspace.RemoteConfig{workspace.DefaultRemoteName: rc}
	}
	if err = workspace.SaveRepoConfig(abs, cfg); err != nil {
		rollback()
		return nil, nil, err
	}

	info := workspace.CheckoutInfo{
		CheckoutID: workspace.NewID("chk"),
		RepoRoot:   abs,
		Branch:     "main",
		View:       view.FullSpec(),
	}
	if err = workspace.SaveCheckout(abs, info); err != nil {
		rollback()
		return nil, nil, err
	}

	r, err = openRepoRaw(abs, abs, info, false)
	if err != nil {
		rollback()
		return nil, nil, err
	}
	return r, rollback, nil
}

// InitWithOptions creates a repository at dir, optionally encrypted with age
// envelope encryption. RemoteURI must include a URI scheme (use file:// for
// local folders). Atomic: removes .furl on any error.
func InitWithOptions(dir string, opts InitOptions) (*Repo, error) {
	return InitWithOptionsContext(ctxTODO(), dir, opts)
}

// InitWithOptionsContext is InitWithOptions with a caller-supplied context so
// long remote probes/writes can be cancelled.
func InitWithOptionsContext(ctx context.Context, dir string, opts InitOptions) (r *Repo, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if remote := strings.TrimSpace(opts.RemoteURI); remote != "" && !strings.Contains(remote, "://") {
		return nil, fmt.Errorf("repo: init remote must be a URI with a scheme (use file:// for local folders; got %q)", opts.RemoteURI)
	}
	r, rollback, err := initSkeleton(dir, opts.RemoteURI, opts.Endpoint, opts.PathStyle)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			rollback()
			r = nil
		}
	}()

	if err = r.probeRemoteConditionalWrites(ctx); err != nil {
		return nil, err
	}
	if opts.NoGitignore {
		f := false
		r.Cfg.RespectGitignore = &f
	}
	if opts.Sign {
		r.Cfg.RequireSigned = true
	}
	if opts.NoGitignore || opts.Sign {
		if err = workspace.SaveRepoConfig(r.RepoRoot, *r.Cfg); err != nil {
			return nil, err
		}
	}
	if opts.Encrypt {
		recipients := opts.Recipients
		if len(recipients) == 0 {
			def, derr := furlcrypto.DiscoverDefaultRecipient(opts.KeyFile)
			if derr != nil {
				return nil, derr
			}
			recipients = []string{def}
		}
		master, merr := furlcrypto.GenerateMasterKey()
		if merr != nil {
			return nil, merr
		}
		cipher, cerr := furlcrypto.NewCipher(master)
		if cerr != nil {
			return nil, cerr
		}
		r.setCipher(cipher)
		for _, rec := range recipients {
			if _, kerr := r.KeyAdd(ctx, rec, "init"); kerr != nil {
				return nil, kerr
			}
		}
	}

	if err = r.writeRepoConfig(ctx); err != nil {
		return nil, err
	}

	if r.Info.Head, err = r.createInitialCommit(ctx); err != nil {
		return nil, err
	}
	if err = workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return nil, err
	}
	if err = r.register(); err != nil {
		return nil, err
	}
	return r, nil
}

// probeRemoteConditionalWrites fails init when a custom object-store endpoint
// does not reliably honor If-None-Match/If-Match. Providers with guaranteed
// semantics skip the probe.
func (r *Repo) probeRemoteConditionalWrites(ctx context.Context) error {
	if r.Remote == nil {
		return nil
	}
	if skipper, ok := r.Remote.(store.ConditionalProbeSkipper); ok && skipper.SkipConditionalWriteProbe() {
		return nil
	}
	prober, ok := r.Remote.(store.ConditionalProber)
	if !ok {
		return nil
	}
	if err := prober.ProbeConditionalWrites(ctx); err != nil {
		// Preserve actionable provider/credential errors without claiming the
		// endpoint failed the conditional-write checks.
		if errors.Is(err, store.ErrNoBucket) || errors.Is(err, store.ErrPermissionDenied) || errors.Is(err, store.ErrNotFound) {
			return err
		}
		return fmt.Errorf("repo: remote conditional-write probe failed: %w (endpoint must honor If-None-Match/If-Match; run `furl remote probe` for details)", err)
	}
	return nil
}

func ctxTODO() context.Context { return context.Background() }

func openRepoRaw(repoRoot, dir string, info workspace.CheckoutInfo, allowDeferredRemote bool) (*Repo, error) {
	cfg, err := workspace.LoadRepoConfig(repoRoot)
	if err != nil {
		return nil, err
	}
	localFS, err := store.NewLocalFS(workspace.LocalStoreDir(repoRoot))
	if err != nil {
		return nil, err
	}
	local := history.Wrap(localFS)
	remote, err := openRemote(ctxTODO(), cfg)
	if err != nil {
		if !allowDeferredRemote {
			return nil, err
		}
		remote = deferredErrorStore{err: err}
	}
	if remote != nil {
		if _, wrapped := history.AsStore(remote); !wrapped {
			remote = history.Wrap(remote)
		}
	}
	db, err := workspace.OpenState(repoRoot)
	if err != nil {
		return nil, err
	}
	cache, err := workspace.NewCache(repoRoot, cfg.MaxCacheBytes)
	if err != nil {
		return nil, err
	}
	r := &Repo{
		RepoRoot: repoRoot,
		Dir:      dir,
		Cfg:      cfg,
		Info:     info,
		Local:    local,
		Remote:   remote,
		Content:  &layered{local: local, remote: remote},
		DB:       db,
		Cache:    cache,
	}
	r.configureHistoryStore(local, false)
	if remote != nil {
		r.configureHistoryStore(remote, true)
	}
	return r, nil
}

// configureHistoryStore applies local perf knobs (range coalescing and the
// bounded metadata cache) to a history-pack store wrapper.
func (r *Repo) configureHistoryStore(st store.Store, diskCache bool) {
	hs, ok := history.AsStore(st)
	if !ok {
		return
	}
	pc := r.PerfConfig()
	hs.SetCoalesce(pc.CoalesceGapBytes, pc.CoalesceMaxRangeBytes)
	if diskCache && r.RepoRoot != "" {
		hs.SetCacheDir(filepath.Join(workspace.CacheDir(r.RepoRoot), "meta"), history.DefaultDiskCacheBytes)
	}
}

// deferredErrorStore allows pure-local commands (status, ls, tree, log, commit)
// to succeed offline even when remote credentials or endpoints are absent from
// the current shell environment, surfacing the original error on remote access.
type deferredErrorStore struct{ err error }

func (d deferredErrorStore) Get(context.Context, string) (io.ReadCloser, string, error) {
	return nil, "", d.err
}
func (d deferredErrorStore) GetRange(context.Context, string, int64, int64) (io.ReadCloser, error) {
	return nil, d.err
}
func (d deferredErrorStore) PutIfAbsent(context.Context, string, io.Reader) (string, error) {
	return "", d.err
}
func (d deferredErrorStore) CompareAndSwap(context.Context, string, string, io.Reader) (string, error) {
	return "", d.err
}
func (d deferredErrorStore) List(context.Context, string) ([]store.ObjectInfo, error) {
	return nil, d.err
}
func (d deferredErrorStore) ListAfter(context.Context, string, string) ([]store.ObjectInfo, error) {
	return nil, d.err
}
func (d deferredErrorStore) Delete(context.Context, string) error { return d.err }

// setCipher installs the repository cipher on all history-pack wrappers.
func (r *Repo) setCipher(cipher *furlcrypto.Cipher) {
	r.Cipher = cipher
	apply := func(st store.Store) {
		if hs, ok := st.(*history.Store); ok {
			hs.SetCipher(cipher)
		}
	}
	apply(r.Local)
	apply(r.Remote)
	if r.Content != nil {
		apply(r.Content.local)
		apply(r.Content.remote)
	}
	r.remotesMu.Lock()
	for _, st := range r.remotes {
		apply(st)
	}
	r.remotesMu.Unlock()
}

// FlushHistory durably writes buffered immutable history metadata packs/indexes
// to local storage. Call before advancing refs or reporting a mutating operation.
func (r *Repo) FlushHistory(ctx context.Context) error {
	return history.FlushStore(ctx, r.Local)
}

func openRepo(repoRoot, dir string, info workspace.CheckoutInfo) (*Repo, error) {
	r, err := openRepoRaw(repoRoot, dir, info, true)
	if err != nil {
		return nil, err
	}
	doc, err := loadRepoConfigDoc(ctxTODO(), r.Content)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	chunker, err := chunkerOptionsFromConfig(doc)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	r.chunker = chunker
	cipher, err := cipherFromConfigDoc(ctxTODO(), r.Content, doc, "")
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	r.setCipher(cipher)
	return r, nil
}

func openRemote(ctx context.Context, cfg *workspace.RepoConfig) (store.Store, error) {
	cfg.Normalize()
	rc, _, ok := cfg.LookupRemote("")
	if !ok {
		return nil, nil
	}
	return openRemoteConfig(ctx, rc)
}

// Open locates the nearest checkout from startDir and opens it.
func Open(startDir string) (*Repo, error) {
	co, err := workspace.FindCheckout(startDir)
	if err != nil {
		return nil, err
	}
	r, err := openRepo(co.RepoRoot, co.Dir, co.Info)
	if err != nil {
		return nil, err
	}
	if err := r.register(); err != nil {
		return nil, err
	}
	r.syncWorkCheckouts()
	// Only sync local indexes on Open so read-only commands (status, ls, tree,
	// log, diff) never pay a remote network round-trip. Remote indexes are
	// synced lazily on chunk miss and explicitly during clone/pull/merge/switch.
	if err := r.SyncLocalIndexes(ctxTODO()); err != nil {
		return nil, err
	}
	return r, nil
}

// syncWorkCheckouts re-discovers the primary checkout and any sibling worktrees
// under .furl/work/ so wiping .furl/state/ rebuilds the full checkout registry.
func (r *Repo) syncWorkCheckouts() {
	candidates := []string{r.RepoRoot}
	if entries, err := os.ReadDir(workspace.WorkDir(r.RepoRoot)); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				candidates = append(candidates, filepath.Join(workspace.WorkDir(r.RepoRoot), e.Name()))
			}
		}
	}
	for _, dir := range candidates {
		info, err := workspace.LoadCheckoutFile(dir)
		if err != nil {
			continue
		}
		vj, err := json.Marshal(info.View)
		if err != nil {
			continue
		}
		_ = r.DB.UpsertCheckout(workspace.CheckoutRow{
			CheckoutID: info.CheckoutID,
			DirPath:    dir,
			Branch:     info.Branch,
			Head:       info.Head,
			ViewJSON:   string(vj),
		})
	}
}

func closeStoreIfCloser(st store.Store) {
	if st == nil {
		return
	}
	if c, ok := st.(io.Closer); ok {
		_ = c.Close()
	}
}

// Close releases local resources and closes remote store clients.
func (r *Repo) Close() error {
	if r.Local != nil {
		_ = history.FlushStore(context.Background(), r.Local)
	}
	r.remotesMu.Lock()
	cached := make([]store.Store, 0, len(r.remotes))
	for _, st := range r.remotes {
		cached = append(cached, st)
	}
	r.remotes = nil
	r.remotesMu.Unlock()

	seen := map[any]struct{}{}
	closeOne := func(st store.Store) {
		for st != nil {
			if reflect.TypeOf(st).Comparable() {
				if _, dup := seen[st]; dup {
					return
				}
				seen[st] = struct{}{}
			}
			closeStoreIfCloser(st)
			u, ok := st.(interface{ Unwrap() store.Store })
			if !ok {
				return
			}
			st = u.Unwrap()
		}
	}
	closeOne(r.Remote)
	for _, st := range cached {
		closeOne(st)
	}
	if r.DB != nil {
		return r.DB.Close()
	}
	return nil
}

func (r *Repo) register() error {
	vj, err := json.Marshal(r.Info.View)
	if err != nil {
		return err
	}
	return r.DB.UpsertCheckout(workspace.CheckoutRow{
		CheckoutID: r.Info.CheckoutID,
		DirPath:    r.Dir,
		Branch:     r.Info.Branch,
		Head:       r.Info.Head,
		ViewJSON:   string(vj),
	})
}

func (r *Repo) checkoutID() string { return r.Info.CheckoutID }

// Matcher compiles the checkout's sparse scope against its own view definitions
// (falling back to the shared repo root only for legacy worktrees without views).
func (r *Repo) Matcher() (*view.Matcher, error) {
	return matcherFor(r.viewRoot(), r.Info.View)
}

func (r *Repo) ensureLocalRepoConfig(ctx context.Context) ([]byte, error) {
	if rc, _, err := r.Local.Get(ctx, "config.json"); err == nil {
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr == nil {
			return data, nil
		}
	}
	var enc any
	if r.Cipher != nil {
		enc = defaultEncryptionConfig()
	}
	cfg := map[string]any{
		"format_version": 1,
		"hash":           "blake3",
		"chunker": map[string]any{
			"algorithm": "fastcdc",
			"min_bytes": chunk.DefaultMinBytes,
			"avg_bytes": chunk.DefaultAvgBytes,
			"max_bytes": chunk.DefaultMaxBytes,
		},
		"compression": "zstd",
		"encryption":  enc,
	}
	if r.Cfg != nil && r.Cfg.RequireSigned {
		cfg["require_signed"] = true
	}
	body, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	body = append(body, '\n')
	if _, err := r.Local.PutIfAbsent(ctx, "config.json", bytes.NewReader(body)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return nil, err
	}
	return body, nil
}

func (r *Repo) writeRepoConfig(ctx context.Context) error {
	body, err := r.ensureLocalRepoConfig(ctx)
	if err != nil {
		return err
	}
	if r.Remote != nil {
		if _, err := r.Remote.PutIfAbsent(ctx, "config.json", bytes.NewReader(body)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			return err
		}
	}
	return nil
}

// Config returns the resolved two-tier configuration (env -> .furl/local.toml
// -> ~/.config/furl/config.toml -> .git/config -> ~/.gitconfig -> defaults).
func (r *Repo) Config() furlconfig.Resolved {
	return furlconfig.Resolve(r.RepoRoot, r.RepoRoot)
}

func (r *Repo) createInitialCommit(ctx context.Context) (string, error) {
	built, err := manifest.BuildWithCipher(nil, r.Cipher)
	if err != nil {
		return "", err
	}
	manifestHash, err := manifest.PersistAllSealed(ctx, r.Content, built, r.Cipher)
	if err != nil {
		return "", err
	}
	if err := writeManifestAccelerators(ctx, r.Content, built, nil, r.Cipher, staticAccelLookup(r.lookupChunk)); err != nil {
		return "", err
	}
	cfg := r.Config()
	commit := manifest.Commit{
		Version:     1,
		Parents:     nil,
		Manifest:    manifestHash,
		CreatedAt:   time.Now().UTC(),
		Author:      cfg.AuthorDisplay(),
		AuthorName:  cfg.UserName,
		AuthorEmail: cfg.UserEmail,
		Message:     "initial commit",
	}
	if r.Cfg.RequireSigned || cfg.CommitSign {
		if err := commit.Sign(cfg.SigningKey); err != nil {
			return "", fmt.Errorf("repo: sign initial commit: %w", err)
		}
	}
	commitHash, err := manifest.WriteCommitSealed(ctx, r.Content, commit, r.Cipher)
	if err != nil {
		return "", err
	}
	if err := r.FlushHistory(ctx); err != nil {
		return "", err
	}
	ref := manifest.RefForCommit(commitHash, &commit, time.Now().UTC(), cfg.AuthorDisplay())
	if _, err := manifest.WriteRef(ctx, r.Local, r.Info.Branch, ref, ""); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return "", err
	}
	return commitHash, nil
}

// HeadCommit loads the commit the checkout currently points at.
func (r *Repo) HeadCommit(ctx context.Context) (*manifest.Commit, error) {
	commit, err := manifest.ReadCommitSealed(ctx, r.Content, r.Info.Head, r.Cipher)
	if err != nil {
		return nil, fmt.Errorf("repo: read head commit %s: %w", r.Info.Head, err)
	}
	return commit, nil
}

// HeadManifest loads the manifest for the current head.
func (r *Repo) HeadManifest(ctx context.Context) (*manifest.Manifest, error) {
	commit, err := r.HeadCommit(ctx)
	if err != nil {
		return nil, err
	}
	return manifest.LoadSealed(ctx, r.Content, commit.Manifest, r.Cipher)
}

// SyncLocalIndexes merges any uningested pack indexes from local-store into
// .furl/state/ without touching the remote store.
func (r *Repo) SyncLocalIndexes(ctx context.Context) error {
	return r.syncIndexesFrom(ctx, r.Local, "local")
}

// SyncIndexes merges new local and default-remote pack indexes into .furl/state/
// so chunk lookups stay O(1). Default-remote chunks are tagged with the
// remote's canonical name so switching default remotes never re-points them.
func (r *Repo) SyncIndexes(ctx context.Context) error {
	if err := r.SyncLocalIndexes(ctx); err != nil {
		return err
	}
	if r.Remote == nil {
		return nil
	}
	return r.syncIndexesFromRemote(ctx, r.Remote, r.Cfg.DefaultRemote)
}

func isCompactedIndexKey(key string) bool {
	return strings.HasPrefix(strings.TrimPrefix(key, "chunks/indexes/"), "c-")
}

func newerIndexInfo(a, b store.ObjectInfo) bool {
	if !a.LastModified.Equal(b.LastModified) {
		return a.LastModified.After(b.LastModified)
	}
	if a.Size != b.Size {
		return a.Size > b.Size
	}
	return a.Key < b.Key
}

func (r *Repo) syncIndexesFrom(ctx context.Context, st store.Store, source string) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		err = r.syncIndexesFromOnce(ctx, st, source)
		if err == nil || !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return err
}

func (r *Repo) syncIndexesFromOnce(ctx context.Context, st store.Store, source string) error {
	infos, err := st.List(ctx, "chunks/indexes/")
	if err != nil {
		return err
	}
	// Compacted indexes are incremental supersets: each new c-* merges the
	// previous newest compacted index plus recent uncompacted indexes. Older
	// compacted objects are therefore redundant for locating chunks; ingesting
	// only the newest one avoids downloading hundreds of MiB of historical
	// index snapshots on clone/open.
	var newestCompacted *store.ObjectInfo
	for i := range infos {
		if !isCompactedIndexKey(infos[i].Key) {
			continue
		}
		if newestCompacted == nil || newerIndexInfo(infos[i], *newestCompacted) {
			cp := infos[i]
			newestCompacted = &cp
		}
	}
	pending := make([]store.ObjectInfo, 0, len(infos))
	for _, info := range infos {
		if isCompactedIndexKey(info.Key) {
			if newestCompacted == nil || info.Key != newestCompacted.Key {
				continue
			}
		} else if newestCompacted != nil && !newestCompacted.LastModified.IsZero() && !info.LastModified.IsZero() {
			// Uncompacted indexes older than the newest compacted index's
			// overlap window are already folded into it.
			cutoff := newestCompacted.LastModified.Add(-compactOverlapWindow)
			if info.LastModified.Before(cutoff) {
				continue
			}
		}
		done, err := r.DB.IndexIngested(info.Key)
		if err != nil {
			return err
		}
		if done {
			continue
		}
		pending = append(pending, info)
	}
	if len(pending) == 0 {
		return nil
	}
	// Ingest the compacted multi-pack index first, then remaining keys
	// lexicographically, so deterministic first-wins chunk locations match
	// scanIndexesForChunk's preference for c-* indexes.
	sort.SliceStable(pending, func(i, j int) bool {
		ci := isCompactedIndexKey(pending[i].Key)
		cj := isCompactedIndexKey(pending[j].Key)
		if ci != cj {
			return ci
		}
		return pending[i].Key < pending[j].Key
	})
	keys := make([]string, len(pending))
	var totalBytes int64
	for i, info := range pending {
		keys[i] = info.Key
		totalBytes += info.Size
	}
	if pf := store.AsGetPrefetcher(st); pf != nil {
		_ = pf.PrefetchGetURLs(ctx, keys)
	}
	if len(pending) > 1 || totalBytes >= 256<<10 {
		reportProgress(ctx, ProgressEvent{
			Phase:      "fetch",
			Label:      "indexes",
			TotalItems: int64(len(pending)),
			TotalBytes: totalBytes,
		})
	}
	var doneItems, doneBytes atomic.Int64
	parsed := make([]*chunk.Index, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for i, info := range pending {
		i, info := i, info
		key := info.Key
		g.Go(func() error {
			body, _, err := st.Get(gctx, key)
			if err != nil {
				return err
			}
			data, readErr := io.ReadAll(body)
			_ = body.Close()
			if readErr != nil {
				return readErr
			}
			idx, perr := chunk.ParseIndexWithCipher(data, r.Cipher)
			if perr != nil {
				return fmt.Errorf("repo: parse %s: %w", key, perr)
			}
			parsed[i] = idx
			reportProgress(ctx, ProgressEvent{
				Phase:      "fetch",
				Label:      "indexes",
				DoneItems:  doneItems.Add(1),
				TotalItems: int64(len(pending)),
				DoneBytes:  doneBytes.Add(info.Size),
				TotalBytes: totalBytes,
			})
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	reportProgress(ctx, ProgressEvent{
		Phase:      "fetch",
		Label:      "indexes",
		DoneItems:  int64(len(pending)),
		TotalItems: int64(len(pending)),
		DoneBytes:  totalBytes,
		TotalBytes: totalBytes,
		Done:       true,
	})
	for i, info := range pending {
		idx := parsed[i]
		var rows []workspace.ChunkLocationRow
		for _, p := range idx.Packs {
			for _, c := range p.Chunks {
				rows = append(rows, workspace.ChunkLocationRow{
					Hash: c.Hash,
					Location: chunk.Location{
						PackHash:    p.PackHash,
						Offset:      c.Offset,
						StoredLen:   c.StoredLen,
						RawLen:      c.RawLen,
						Compression: c.Compression,
					},
					Source: source,
				})
			}
		}
		if err := r.DB.PutChunkLocations(rows); err != nil {
			return err
		}
		if err := r.DB.MarkIndexIngested(info.Key); err != nil {
			return err
		}
	}
	return nil
}

// getVerifiedCachedChunk reads a cached chunk and verifies its BLAKE3 (or
// keyed BLAKE3 when encrypted) digest. On mismatch (bit-rot or truncated disk
// write), it evicts the corrupt entry so callers transparently re-fetch clean
// bytes from the pack or remote store.
func (r *Repo) getVerifiedCachedChunk(hash string) ([]byte, bool) {
	data, ok := r.Cache.Get(hash)
	if !ok {
		return nil, false
	}
	var sum [32]byte
	if r.Cipher != nil {
		sum = r.Cipher.ChunkID(data)
	} else {
		sum = chunk.HashBytes(data)
	}
	if chunk.Hex(sum) != hash {
		r.Cache.Delete(hash)
		return nil, false
	}
	return data, true
}

// ReadEntry returns the raw content bytes of a tracked regular file entry
// (or LinkTarget bytes for a symlink), fetching chunks through the cache and
// stores. Used by exporters and bridge tools.
func (r *Repo) ReadEntry(ctx context.Context, e manifest.Entry) ([]byte, error) {
	if e.IsSymlink() {
		return []byte(e.LinkTarget), nil
	}
	var buf bytes.Buffer
	buf.Grow(int(e.Size))
	for _, h := range e.Chunks {
		data, err := r.fetchChunk(ctx, h)
		if err != nil {
			return nil, fmt.Errorf("repo: read entry %s: %w", e.Path, err)
		}
		buf.Write(data)
	}
	return buf.Bytes(), nil
}

// SaveCheckoutInfo persists r.Info to <r.Dir>/.furl/checkout.json and updates
// the shared checkout registry.
func (r *Repo) SaveCheckoutInfo() error {
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return err
	}
	return r.register()
}

// MaterializeHead updates checkout metadata to branch/commitHash and writes the
// working tree to match commitHash under the checkout's active view.
func (r *Repo) MaterializeHead(ctx context.Context, branch, commitHash string) error {
	if err := r.setLocalRef(ctx, branch, commitHash); err != nil {
		return err
	}
	r.Info.Branch = branch
	return r.applyCommit(ctx, commitHash, r.Info.View, r.Dir)
}

// fetchChunk resolves one chunk through the local cache, then the stores,
// healing stale pack index entries that point at pruned packs.
func (r *Repo) fetchChunk(ctx context.Context, hash string) ([]byte, error) {
	if data, ok := r.getVerifiedCachedChunk(hash); ok {
		return data, nil
	}
	deadPacks := map[string]struct{}{}
	readResolved := func() ([]byte, bool, error) {
		loc, source, ok, err := r.DB.ChunkLocationWithSource(hash)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return nil, false, nil
		}
		if _, dead := deadPacks[loc.PackHash]; dead {
			return nil, false, nil
		}
		data, rerr := chunk.ReadChunkWithCipher(ctx, r.storeForSource(ctx, source), loc.PackHash, chunk.PackEntry{
			Hash:        hash,
			Offset:      loc.Offset,
			StoredLen:   loc.StoredLen,
			RawLen:      loc.RawLen,
			Compression: loc.Compression,
		}, r.Cipher)
		if rerr == nil {
			return data, true, nil
		}
		if errors.Is(rerr, store.ErrNotFound) {
			deadPacks[loc.PackHash] = struct{}{}
			if derr := r.DB.DeleteChunkLocation(hash); derr != nil {
				return nil, false, derr
			}
			return nil, false, nil
		}
		return nil, false, rerr
	}
	save := func(data []byte) ([]byte, error) {
		if err := r.Cache.Put(hash, data); err != nil {
			return nil, err
		}
		return data, nil
	}
	if data, hit, err := readResolved(); err != nil {
		return nil, err
	} else if hit {
		return save(data)
	}
	if r.Remote != nil {
		if syncErr := r.SyncIndexes(ctx); syncErr == nil {
			if data, hit, err := readResolved(); err != nil {
				return nil, err
			} else if hit {
				return save(data)
			}
		}
	}
	if data, ok, err := r.scanIndexesForChunk(ctx, hash, deadPacks); err != nil {
		return nil, err
	} else if ok {
		return save(data)
	}
	return nil, fmt.Errorf("repo: chunk %s is unknown; run `furl pull`", hash)
}

// StatusMergeConflict describes one conflict path in a pending merge.
type StatusMergeConflict struct {
	Path         string `json:"path"`
	OursStatus   string `json:"ours_status,omitempty"`
	TheirsStatus string `json:"theirs_status,omitempty"`
	Resolved     bool   `json:"resolved,omitempty"`
	Edited       bool   `json:"edited,omitempty"`
	BaseFile     string `json:"base_file,omitempty"`
	TheirsFile   string `json:"theirs_file,omitempty"`
}

// StatusMerge describes an in-progress conflicted merge for status output.
type StatusMerge struct {
	Ref       string                `json:"ref"`
	Commit    string                `json:"snapshot"`
	Base      string                `json:"base,omitempty"`
	Message   string                `json:"message,omitempty"`
	Remaining int                   `json:"remaining"`
	Resolved  int                   `json:"resolved"`
	Conflicts []StatusMergeConflict `json:"conflicts"`
}

// StatusResult is the exported view of a working-tree check.
type StatusResult struct {
	Branch     string               `json:"branch"`
	Head       string               `json:"head"`
	Detached   bool                 `json:"detached,omitempty"`
	View       string               `json:"view,omitempty"`
	Merging    []workspace.MergeRef `json:"merging,omitempty"`
	Merge      *StatusMerge         `json:"merge,omitempty"`
	Changes    []StatusEntry        `json:"changes"`
	Collisions []string             `json:"collisions,omitempty"`
}

// Status returns the working-tree reconciliation against head.
func (r *Repo) Status(ctx context.Context) (*StatusResult, error) {
	return r.StatusPaths(ctx, nil)
}

// StatusPaths returns working-tree status filtered to paths (when non-empty).
func (r *Repo) StatusPaths(ctx context.Context, paths []string) (*StatusResult, error) {
	res, err := r.scan(ctx, nil, paths, false, false, false)
	if err != nil {
		return nil, err
	}
	changes := res.changes
	if changes == nil {
		changes = []StatusEntry{}
	}
	merging := append([]workspace.MergeRef(nil), r.Info.Merging...)
	if pm := r.Info.PendingMerge; pm != nil {
		merging = append(merging, workspace.MergeRef{Ref: pm.Ref, Commit: pm.Commit})
	}
	mergeInfo, err := r.statusMergeInfo(ctx)
	if err != nil {
		return nil, err
	}
	return &StatusResult{
		Branch:     r.Info.Branch,
		Head:       r.Info.Head,
		Detached:   r.Info.Branch == "",
		View:       r.Info.View.Describe(),
		Merging:    merging,
		Merge:      mergeInfo,
		Changes:    changes,
		Collisions: res.collisions,
	}, nil
}

func (r *Repo) statusMergeInfo(ctx context.Context) (*StatusMerge, error) {
	pm := r.Info.PendingMerge
	if pm == nil {
		return nil, nil
	}
	sm := &StatusMerge{
		Ref:       pm.Ref,
		Commit:    pm.Commit,
		Base:      pm.Base,
		Message:   pm.Message,
		Conflicts: make([]StatusMergeConflict, 0, len(pm.Conflicts)),
	}
	// Pending merges need the full head map to inspect conflict paths. Normal
	// status scans stream the manifest and skip unrelated leaves instead.
	headEntries, err := r.headEntryMap(ctx)
	if err != nil {
		return nil, err
	}
	cachedStats, err := r.DB.LoadStats(r.checkoutID())
	if err != nil {
		return nil, err
	}
	matcher, err := r.Matcher()
	if err != nil {
		return nil, err
	}
	for i := range pm.Conflicts {
		c := &pm.Conflicts[i]
		sc := StatusMergeConflict{
			Path:         c.Path,
			OursStatus:   c.OursStatus,
			TheirsStatus: c.TheirsStatus,
			Resolved:     c.Resolved,
		}
		if basePath, theirsPath, perr := mergeConflictArtifactPaths(r.Dir, pm.Ref, c.Path); perr == nil {
			if _, serr := os.Stat(basePath); serr == nil {
				sc.BaseFile = basePath
			}
			if _, serr := os.Stat(theirsPath); serr == nil {
				sc.TheirsFile = theirsPath
			}
		}
		edited, eerr := r.mergeConflictEdited(ctx, c, headEntries, cachedStats, matcher.Match(c.Path))
		if eerr != nil {
			return nil, eerr
		}
		sc.Edited = edited
		if c.Resolved {
			sm.Resolved++
		} else {
			sm.Remaining++
		}
		sm.Conflicts = append(sm.Conflicts, sc)
	}
	return sm, nil
}

// CommitOptions configures a commit operation.
type CommitOptions struct {
	Message                 string
	Meta                    map[string]string
	OverwriteUnmaterialized bool
	Paths                   []string
	Sign                    *bool  // nil = use config/repo default; true/false = explicit override
	SigningKey              string // optional explicit SSH signing key override

	// finalizeMerge is set only by merge auto-commit finalization.
	finalizeMerge bool
}

// Commit captures the full working tree, writes new packs, codifies any
// pending merge parent links and remote-only removals, and advances the branch.
func (r *Repo) Commit(ctx context.Context, message string, meta map[string]string, overwriteUnmaterialized bool) (string, error) {
	return r.CommitWithOptions(ctx, CommitOptions{
		Message:                 message,
		Meta:                    meta,
		OverwriteUnmaterialized: overwriteUnmaterialized,
	})
}

// CommitPaths behaves like Commit, but when paths is non-empty only changes
// matching paths are recorded in the new commit; all other working-tree edits
// remain uncommitted on disk.
func (r *Repo) CommitPaths(ctx context.Context, message string, meta map[string]string, overwriteUnmaterialized bool, paths []string) (string, error) {
	return r.CommitWithOptions(ctx, CommitOptions{
		Message:                 message,
		Meta:                    meta,
		OverwriteUnmaterialized: overwriteUnmaterialized,
		Paths:                   paths,
	})
}

// CommitWithOptions creates a commit with full control over path scoping and
// SSH commit signing.
func (r *Repo) CommitWithOptions(ctx context.Context, opts CommitOptions) (string, error) {
	message := opts.Message
	paths := opts.Paths
	if strings.Trim(message, " \t\r\n\v\f") == "" {
		return "", fmt.Errorf("repo: commit message is required")
	}
	if opts.finalizeMerge {
		if r.Info.PendingMerge == nil {
			return "", fmt.Errorf("repo: no merge in progress")
		}
		if len(paths) > 0 {
			return "", fmt.Errorf("repo: cannot path-scope a merge commit")
		}
		if unresolved := r.Info.PendingMerge.UnresolvedPaths(); len(unresolved) > 0 {
			sort.Strings(unresolved)
			return "", fmt.Errorf("repo: cannot commit merge: %d unresolved conflict(s): %s (resolve with `furl merge --resolve <paths...>` or `furl merge --abort`)", len(unresolved), strings.Join(unresolved, ", "))
		}
	} else if err := r.ensureNoPendingMergeForCommit(); err != nil {
		return "", err
	}
	headCommit, err := r.HeadCommit(ctx)
	if err != nil {
		return "", err
	}

	w, err := chunk.NewPackWriterWithCipher(r.Content, r.Cipher)
	if err != nil {
		return "", err
	}
	w.SetTargetBytes(r.PerfConfig().PackTargetBytes)
	defer w.Close()

	res, err := r.scan(ctx, w, paths, true, opts.OverwriteUnmaterialized, false)
	if err != nil {
		return "", err
	}
	if len(paths) > 0 {
		for _, fp := range paths {
			matched := false
			for _, e := range res.entries {
				if pathMatchesArg(fp, e.Path) {
					matched = true
					break
				}
			}
			if !matched {
				for _, ch := range res.changes {
					if pathMatchesArg(fp, ch.Path) {
						matched = true
						break
					}
				}
			}
			if !matched {
				return "", fmt.Errorf("repo: path %q did not match any tracked or working-tree file", fp)
			}
		}
	}
	if len(res.collisions) > 0 && !opts.OverwriteUnmaterialized {
		return "", fmt.Errorf("repo: %d path(s) exist remotely outside the active view and differ locally: %s (run `furl fetch` or pass --overwrite-unmaterialized)",
			len(res.collisions), strings.Join(res.collisions, ", "))
	}
	parents := []string{r.Info.Head}
	seenParent := map[string]struct{}{r.Info.Head: {}}
	addParent := func(commit string) {
		if commit == "" {
			return
		}
		if _, dup := seenParent[commit]; dup {
			return
		}
		seenParent[commit] = struct{}{}
		parents = append(parents, commit)
	}
	if len(paths) == 0 {
		for _, m := range r.Info.Merging {
			addParent(m.Commit)
		}
		if r.Info.PendingMerge != nil {
			addParent(r.Info.PendingMerge.Commit)
		}
	}
	if len(res.changes) == 0 {
		if len(paths) > 0 || len(parents) <= 1 {
			return "", ErrNothingToDo
		}
	}

	// Pack/index writes and manifest loading/build are independent; overlap
	// them, then wait for both before writing canonical manifest state.
	var (
		prevBuilt *manifest.Built
		built     *manifest.Built
		packErr   error
		buildErr  error
	)
	var prepWG sync.WaitGroup
	prepWG.Add(2)
	go func() {
		defer prepWG.Done()
		if err := w.Flush(ctx); err != nil {
			packErr = err
			return
		}
		if err := r.indexLocalPacks(ctx, w.Packs()); err != nil {
			packErr = err
			return
		}
		packErr = r.verifyStaged(ctx, w, res.knownChunks, res.entries)
	}()
	go func() {
		defer prepWG.Done()
		if headCommit != nil && headCommit.Manifest != "" {
			prevBuilt, _ = manifest.LoadBuiltSealed(ctx, r.Content, headCommit.Manifest, r.Cipher)
		}
		built, buildErr = manifest.BuildIncrementalWithCipher(res.entries, prevBuilt, r.Cipher)
	}()
	prepWG.Wait()
	if packErr != nil {
		return "", packErr
	}
	if buildErr != nil {
		return "", buildErr
	}
	writtenManifests := make(map[string]struct{})
	if prevBuilt != nil {
		for _, leaf := range prevBuilt.Leaves {
			if leaf.Hash != "" {
				writtenManifests[leaf.Hash] = struct{}{}
			}
		}
		for _, page := range prevBuilt.Internal {
			if page.Hash != "" {
				writtenManifests[page.Hash] = struct{}{}
			}
		}
		if prevBuilt.RootHash != "" {
			writtenManifests[prevBuilt.RootHash] = struct{}{}
		}
	}
	// Manifest persistence is canonical; derived accelerators are unsynced and
	// independent, so overlap their CPU/encoding with the manifest write.
	var (
		manifestHash string
		persistErr   error
		accelErr     error
	)
	var persistWG sync.WaitGroup
	persistWG.Add(2)
	go func() {
		defer persistWG.Done()
		manifestHash, persistErr = manifest.PersistAllSealedKnown(ctx, r.Content, built, r.Cipher, writtenManifests)
	}()
	go func() {
		defer persistWG.Done()
		accelErr = writeManifestAccelerators(ctx, r.Content, built, res.entries, r.Cipher, r.batchedLookupChunk)
	}()
	persistWG.Wait()
	if persistErr != nil {
		return "", persistErr
	}
	if accelErr != nil {
		return "", accelErr
	}

	cfg := r.Config()
	commit := manifest.Commit{
		Version:     1,
		Parents:     parents,
		Manifest:    manifestHash,
		CreatedAt:   time.Now().UTC(),
		Author:      cfg.AuthorDisplay(),
		AuthorName:  cfg.UserName,
		AuthorEmail: cfg.UserEmail,
		Message:     message,
		Meta:        opts.Meta,
		Ancestors:   manifest.BuildAncestors(r.Info.Head, headCommit),
	}

	shouldSign := r.Cfg.RequireSigned || cfg.CommitSign
	if opts.Sign != nil {
		if !*opts.Sign && r.Cfg.RequireSigned {
			return "", fmt.Errorf("repo: this repository requires signed commits")
		}
		shouldSign = *opts.Sign
	}
	if shouldSign {
		keySpec := opts.SigningKey
		if keySpec == "" {
			keySpec = cfg.SigningKey
		}
		if err := commit.Sign(keySpec); err != nil {
			return "", fmt.Errorf("repo: sign commit: %w", err)
		}
	}

	commitHash, err := manifest.WriteCommitSealed(ctx, r.Content, commit, r.Cipher)
	if err != nil {
		return "", err
	}

	if err := r.advanceBranch(ctx, commitHash, manifestHash); err != nil {
		return "", err
	}

	r.Info.Head = commitHash
	if len(paths) == 0 {
		r.Info.Merging = nil
		r.Info.PendingMerge = nil
		r.Info.PendingOverrides = nil
		_ = os.RemoveAll(workspace.MergeDir(r.Dir))
	} else if len(r.Info.PendingOverrides) > 0 {
		var kept []workspace.ManifestOverride
		for _, ov := range r.Info.PendingOverrides {
			matched := false
			for _, fp := range paths {
				if pathMatchesArg(fp, ov.Path) {
					matched = true
					break
				}
			}
			if !matched {
				kept = append(kept, ov)
			}
		}
		r.Info.PendingOverrides = kept
	}
	for _, p := range res.addedOutsideView {
		r.Info.View.ExpandInclude(p)
	}
	if opts.finalizeMerge {
		// Conflict resolution may have materialized an outside-view path on
		// disk (e.g. via `furl cat --from --out`); bring it into the view so
		// the recorded entry matches the working tree.
		for _, p := range res.collisions {
			r.Info.View.ExpandInclude(p)
		}
	}
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return "", err
	}
	if err := r.register(); err != nil {
		return "", err
	}
	return commitHash, nil
}

func (r *Repo) indexLocalPacks(ctx context.Context, packs []chunk.PackInfo) error {
	if len(packs) == 0 {
		return nil
	}
	var rows []workspace.ChunkLocationRow
	for _, p := range packs {
		for _, e := range p.Entries {
			rows = append(rows, workspace.ChunkLocationRow{
				Hash: e.Hash,
				Location: chunk.Location{
					PackHash:    p.PackHash,
					Offset:      e.Offset,
					StoredLen:   e.StoredLen,
					RawLen:      e.RawLen,
					Compression: e.Compression,
				},
				Source: "local",
			})
		}
	}
	if err := r.DB.PutChunkLocations(rows); err != nil {
		return err
	}
	_, err := chunk.WriteIndexWithCipher(ctx, r.Content, packs, r.Cipher)
	return err
}

func (r *Repo) advanceBranch(ctx context.Context, commitHash, manifestHash string) error {
	if err := r.FlushHistory(ctx); err != nil {
		return err
	}
	if r.Info.Branch == "" {
		// Detached checkout: update HEAD only, never write a branch ref.
		return nil
	}
	ref := manifest.Ref{Commit: commitHash, Manifest: manifestHash, UpdatedAt: time.Now().UTC(), UpdatedBy: r.Config().AuthorDisplay()}
	if _, _, err := manifest.ReadRef(ctx, r.Local, r.Info.Branch); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		_, err := manifest.WriteRef(ctx, r.Local, r.Info.Branch, ref, "")
		return err
	}
	_, etag, err := manifest.ReadRef(ctx, r.Local, r.Info.Branch)
	if err != nil {
		return err
	}
	_, err = manifest.WriteRef(ctx, r.Local, r.Info.Branch, ref, etag)
	return err
}

// LogEntry is one commit in history.
type LogEntry struct {
	Hash        string                   `json:"hash"`
	Parents     []string                 `json:"parents"`
	Message     string                   `json:"message"`
	Author      string                   `json:"author"`
	AuthorName  string                   `json:"author_name,omitempty"`
	AuthorEmail string                   `json:"author_email,omitempty"`
	CreatedAt   time.Time                `json:"created_at"`
	Meta        map[string]string        `json:"meta,omitempty"`
	Signed      bool                     `json:"signed,omitempty"`
	Verify      *furlcrypto.VerifyResult `json:"verify,omitempty"`
}

// Log walks ancestors of head, newest first.
func (r *Repo) Log(ctx context.Context, limit int) ([]LogEntry, error) {
	return r.LogWithOptions(ctx, limit, false)
}

// LogOptions configures a history walk.
type LogOptions struct {
	Limit  int
	Verify bool
	Ref    string // starting ref (default HEAD)
	Path   string // only emit commits that changed this path or directory prefix
}

// LogWithOptions walks ancestors of head, optionally verifying SSH signatures
// against .furl/allowed_signers and configured allowed signers.
func (r *Repo) LogWithOptions(ctx context.Context, limit int, verify bool) ([]LogEntry, error) {
	return r.LogWithFilter(ctx, LogOptions{Limit: limit, Verify: verify})
}

// LogWithFilter walks ancestors of opts.Ref (default HEAD), optionally
// verifying SSH signatures and filtering to commits that changed opts.Path.
func (r *Repo) LogWithFilter(ctx context.Context, opts LogOptions) ([]LogEntry, error) {
	var allowed []furlcrypto.AllowedSigner
	if opts.Verify {
		var err error
		allowed, err = r.loadAllowedSigners()
		if err != nil {
			return nil, err
		}
	}
	startRef := strings.TrimSpace(opts.Ref)
	if startRef == "" {
		startRef = "HEAD"
	}
	cur, err := r.ResolveRef(ctx, startRef)
	if err != nil {
		return nil, err
	}
	filterPath := normalizeLogFilterPath(opts.Path)

	var out []LogEntry
	seen := map[string]struct{}{}
	includeCommit := func(hash string, commit *manifest.Commit) error {
		include := true
		var err error
		if filterPath != "" {
			include, err = r.commitTouchesPath(ctx, commit, filterPath)
			if err != nil {
				return err
			}
		}
		if include {
			entry := LogEntry{
				Hash:        hash,
				Parents:     commit.Parents,
				Message:     commit.Message,
				Author:      commit.DisplayAuthor(),
				AuthorName:  commit.AuthorName,
				AuthorEmail: commit.AuthorEmail,
				CreatedAt:   commit.CreatedAt,
				Meta:        commit.Meta,
				Signed:      commit.Signature != nil,
			}
			if opts.Verify {
				vr := commit.Verify(allowed)
				entry.Verify = &vr
			}
			out = append(out, entry)
		}
		return nil
	}
	limitReached := func() bool { return opts.Limit > 0 && len(out) >= opts.Limit }
	if cur == "" {
		return out, nil
	}
	tipCommit, err := manifest.ReadCommitSealed(ctx, r.Content, cur, r.Cipher)
	if err != nil {
		return nil, err
	}
	seen[cur] = struct{}{}
	if err := includeCommit(cur, tipCommit); err != nil {
		return nil, err
	}
	if limitReached() || len(tipCommit.Parents) == 0 {
		return out, nil
	}
	curCommit := tipCommit
	next := tipCommit.Parents[0]

	// Walk first-parent history in repeated Ancestor-hint windows. Each fetched
	// window's last commit carries the next ~49 first-parent hints, so
	// arbitrary -n / full-history logs proceed in parallel waves instead of
	// falling back to one sequential commit GET per commit after the first 49.
	for next != "" && !limitReached() {
		if _, ok := seen[next]; ok {
			break
		}
		chain := curCommit.Ancestors
		if len(chain) > 0 {
			n := len(chain)
			if opts.Limit > 0 {
				if remaining := opts.Limit - len(out); remaining < n {
					n = remaining
				}
			}
			if n > 0 {
				hashes := make([]string, n)
				copy(hashes, chain[:n])
				if pf := store.AsGetPrefetcher(r.Content); pf != nil {
					commitKeys := make([]string, n)
					for i := range hashes {
						commitKeys[i] = "commits/" + hashes[i] + ".json"
					}
					_ = pf.PrefetchGetURLs(ctx, commitKeys)
				}
				commits := make([]*manifest.Commit, n)
				g, gctx := errgroup.WithContext(ctx)
				g.SetLimit(16)
				for i := range hashes {
					i := i
					g.Go(func() error {
						s, serr := manifest.ReadCommitSealed(gctx, r.Content, hashes[i], r.Cipher)
						if serr == nil {
							commits[i] = s
						}
						return nil
					})
				}
				if err := g.Wait(); err != nil {
					return nil, err
				}
				progressed := false
				for i := 0; i < n; i++ {
					h := hashes[i]
					if _, dup := seen[h]; dup {
						break
					}
					if commits[i] == nil || h != next {
						break
					}
					seen[h] = struct{}{}
					if err := includeCommit(h, commits[i]); err != nil {
						return nil, err
					}
					progressed = true
					curCommit = commits[i]
					if len(commits[i].Parents) == 0 {
						next = ""
						break
					}
					next = commits[i].Parents[0]
					if limitReached() {
						return out, nil
					}
				}
				if progressed {
					continue
				}
			}
		}
		// Fallback for commits without embedded ancestor hints.
		commit, err := manifest.ReadCommitSealed(ctx, r.Content, next, r.Cipher)
		if err != nil {
			return nil, err
		}
		h := next
		seen[h] = struct{}{}
		if err := includeCommit(h, commit); err != nil {
			return nil, err
		}
		curCommit = commit
		if len(commit.Parents) == 0 {
			break
		}
		next = commit.Parents[0]
	}
	return out, nil
}

func normalizeLogFilterPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimRight(p, "/")
	if p == "." {
		return ""
	}
	return p
}

func (r *Repo) commitTouchesPath(ctx context.Context, commit *manifest.Commit, path string) (bool, error) {
	curEntries, err := r.entriesAtPath(ctx, commit.Manifest, path)
	if err != nil {
		return false, err
	}
	if len(commit.Parents) == 0 {
		return len(curEntries) > 0, nil
	}
	parent, err := manifest.ReadCommitSealed(ctx, r.Content, commit.Parents[0], r.Cipher)
	if err != nil {
		return false, err
	}
	parentEntries, err := r.entriesAtPath(ctx, parent.Manifest, path)
	if err != nil {
		return false, err
	}
	return !entriesEqual(curEntries, parentEntries), nil
}

func (r *Repo) entriesAtPath(ctx context.Context, manifestHash, path string) ([]manifest.Entry, error) {
	m, err := manifest.LoadSealed(ctx, r.Content, manifestHash, r.Cipher)
	if err != nil {
		return nil, err
	}
	entries, err := manifest.WalkPrefixSealed(ctx, r.Content, m, path, r.Cipher)
	if err != nil {
		return nil, err
	}
	var out []manifest.Entry
	for _, e := range entries {
		if e.Path == path || strings.HasPrefix(e.Path, path+"/") {
			out = append(out, e)
		}
	}
	return out, nil
}

func entriesEqual(a, b []manifest.Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Path != y.Path ||
			x.NormalizedKind() != y.NormalizedKind() ||
			x.Mode != y.Mode ||
			x.FileHash != y.FileHash ||
			x.LinkTarget != y.LinkTarget ||
			x.Size != y.Size {
			return false
		}
	}
	return true
}

// VerifyReport describes the signature verification outcome for one commit.
type VerifyReport struct {
	Commit                   string `json:"snapshot"`
	Author                   string `json:"author"`
	AuthorName               string `json:"author_name,omitempty"`
	AuthorEmail              string `json:"author_email,omitempty"`
	Message                  string `json:"message"`
	AllowedSigners           int    `json:"allowed_signers,omitempty"`
	AllowedSignersConfigured bool   `json:"-"`
	furlcrypto.VerifyResult
}

// ResolveRef resolves a branch name, tag name, "HEAD", "remote/<branch>", or
// commit hash prefix to its full commit hash.
func (r *Repo) ResolveRef(ctx context.Context, ref string) (string, error) {
	commit, err := r.resolveCommit(ctx, ref)
	if err == nil {
		return commit, nil
	}
	name := strings.TrimSpace(ref)
	if name != "" && name != "HEAD" {
		if obj, _, terr := manifest.ReadTag(ctx, r.Local, name); terr == nil {
			return obj.Commit, nil
		}
		if r.Remote != nil {
			if obj, _, terr := manifest.ReadTag(ctx, r.Remote, name); terr == nil {
				return obj.Commit, nil
			}
		}
	}
	return "", err
}

// Verify checks the SSH signature on a ref or commit hash.
func (r *Repo) Verify(ctx context.Context, ref string) (*VerifyReport, error) {
	if ref == "" {
		ref = "HEAD"
	}
	commitHash, err := r.ResolveRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	commit, err := manifest.ReadCommitSealed(ctx, r.Content, commitHash, r.Cipher)
	if err != nil {
		return nil, err
	}
	allowed, err := r.loadAllowedSigners()
	if err != nil {
		return nil, err
	}
	vr := commit.Verify(allowed)
	return &VerifyReport{
		Commit:                   commitHash,
		Author:                   commit.DisplayAuthor(),
		AuthorName:               commit.AuthorName,
		AuthorEmail:              commit.AuthorEmail,
		Message:                  commit.Message,
		AllowedSigners:           len(allowed),
		AllowedSignersConfigured: r.hasAllowedSignersFile(),
		VerifyResult:             vr,
	}, nil
}

func (r *Repo) hasAllowedSignersFile() bool {
	cfg := r.Config()
	for _, p := range []string{filepath.Join(r.Dir, ".furl", "allowed_signers"), cfg.AllowedSignersFile} {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func (r *Repo) loadAllowedSigners() ([]furlcrypto.AllowedSigner, error) {
	cfg := r.Config()
	return furlcrypto.LoadAllowedSigners(
		filepath.Join(r.Dir, ".furl", "allowed_signers"),
		cfg.AllowedSignersFile,
	)
}

// DirEntryListing is one immediate child returned by ListDir (either a
// directory summary or a direct file/symlink in that directory).
type DirEntryListing struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Kind   string `json:"kind"` // "dir", "file", "symlink"
	Size   int64  `json:"size"`
	Files  int    `json:"files,omitempty"` // populated for Kind == "dir"
	Status string `json:"status"`          // "local", "remote", or "mixed"
}

// ListDir returns immediate children of dirPrefix (non-recursive), summarizing
// subdirectories with total size, file count, and local/remote/mixed status.
// If dirPrefix matches a single tracked file exactly, that file is returned.
func (r *Repo) ListDir(ctx context.Context, ref, dirPrefix string) ([]DirEntryListing, error) {
	dirPrefix = strings.Trim(dirPrefix, "/")
	entries, err := r.Tree(ctx, ref, dirPrefix)
	if err != nil {
		return nil, err
	}
	checkDisk := ref == "" || ref == "HEAD" || ref == r.Info.Branch || ref == r.Info.Head
	matcher, err := r.Matcher()
	if err != nil {
		return nil, err
	}

	prefixSlash := ""
	if dirPrefix != "" {
		prefixSlash = dirPrefix + "/"
	}

	type dirAgg struct {
		name      string
		path      string
		size      int64
		files     int
		hasLocal  bool
		hasRemote bool
	}
	dirs := map[string]*dirAgg{}
	var files []DirEntryListing

	for _, e := range entries {
		// Exact single-file match (e.g. `furl ls AGENTS.md`).
		if dirPrefix != "" && e.Path == dirPrefix {
			kind := "file"
			if e.IsSymlink() {
				kind = "symlink"
			}
			status := "remote"
			if checkDisk && matcher.Match(e.Path) {
				if abs, jerr := safeJoinRepo(r.Dir, e.Path); jerr == nil {
					if _, statErr := os.Lstat(abs); statErr == nil {
						status = "local"
					}
				}
			}
			return []DirEntryListing{{
				Name:   filepath.Base(e.Path),
				Path:   e.Path,
				Kind:   kind,
				Size:   e.Size,
				Status: status,
			}}, nil
		}
		if prefixSlash != "" && !strings.HasPrefix(e.Path, prefixSlash) {
			continue
		}
		rest := strings.TrimPrefix(e.Path, prefixSlash)
		if rest == "" {
			continue
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			dirName := rest[:slash]
			agg, ok := dirs[dirName]
			if !ok {
				agg = &dirAgg{
					name: dirName + "/",
					path: prefixSlash + dirName,
				}
				dirs[dirName] = agg
			}
			agg.size += e.Size
			agg.files++
			if checkDisk && matcher.Match(e.Path) {
				agg.hasLocal = true
			} else {
				agg.hasRemote = true
			}
			continue
		}
		kind := "file"
		if e.IsSymlink() {
			kind = "symlink"
		}
		status := "remote"
		if checkDisk && matcher.Match(e.Path) {
			if abs, jerr := safeJoinRepo(r.Dir, e.Path); jerr == nil {
				if _, statErr := os.Lstat(abs); statErr == nil {
					status = "local"
				}
			}
		}
		files = append(files, DirEntryListing{
			Name:   rest,
			Path:   e.Path,
			Kind:   kind,
			Size:   e.Size,
			Status: status,
		})
	}

	out := make([]DirEntryListing, 0, len(dirs)+len(files))
	for _, agg := range dirs {
		st := "remote"
		switch {
		case agg.hasLocal && agg.hasRemote:
			st = "mixed"
		case agg.hasLocal:
			st = "local"
		}
		out = append(out, DirEntryListing{
			Name:   agg.name,
			Path:   agg.path,
			Kind:   "dir",
			Size:   agg.size,
			Files:  agg.files,
			Status: st,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	out = append(out, files...)
	return out, nil
}

// FileListing is one entry returned by ListFiles with local-vs-remote status.
type FileListing struct {
	Path  string `json:"path"`
	Kind  string `json:"kind"`
	Size  int64  `json:"size"`
	Local bool   `json:"local"`
}

// ListFiles returns tracked entries (optionally under prefix) annotated with
// whether each file is currently materialized in this checkout.
func (r *Repo) ListFiles(ctx context.Context, ref, prefix string) ([]FileListing, error) {
	entries, err := r.Tree(ctx, ref, prefix)
	if err != nil {
		return nil, err
	}
	checkDisk := ref == "" || ref == "HEAD" || ref == r.Info.Branch || ref == r.Info.Head
	matcher, err := r.Matcher()
	if err != nil {
		return nil, err
	}
	out := make([]FileListing, 0, len(entries))
	for _, e := range entries {
		kind := "file"
		if e.IsSymlink() {
			kind = "symlink"
		}
		isLocal := false
		if checkDisk && matcher.Match(e.Path) {
			if abs, jerr := safeJoinRepo(r.Dir, e.Path); jerr == nil {
				if _, statErr := os.Lstat(abs); statErr == nil {
					isLocal = true
				}
			}
		}
		out = append(out, FileListing{
			Path:  e.Path,
			Kind:  kind,
			Size:  e.Size,
			Local: isLocal,
		})
	}
	return out, nil
}

// Tree lists tracked entries (optionally under prefix) without writing files.
func (r *Repo) Tree(ctx context.Context, ref, prefix string) ([]manifest.Entry, error) {
	m, err := r.manifestForRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	if prefix == "" {
		return manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	}
	return manifest.WalkPrefixSealed(ctx, r.Content, m, prefix, r.Cipher)
}

func (r *Repo) manifestForRef(ctx context.Context, ref string) (*manifest.Manifest, error) {
	if ref == "" || ref == "HEAD" {
		return r.HeadManifest(ctx)
	}
	commitHash, err := r.resolveCommit(ctx, ref)
	if err != nil {
		return nil, err
	}
	commit, err := manifest.ReadCommitSealed(ctx, r.Content, commitHash, r.Cipher)
	if err != nil {
		return nil, err
	}
	return manifest.LoadSealed(ctx, r.Content, commit.Manifest, r.Cipher)
}
