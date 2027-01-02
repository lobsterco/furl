package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/chunk"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// RemoteInfo describes one configured remote for display / JSON output.
type RemoteInfo struct {
	Name      string `json:"name"`
	URI       string `json:"uri"`
	Endpoint  string `json:"endpoint,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
	Default   bool   `json:"default"`
}

func resolveRemoteConfig(rc workspace.RemoteConfig) workspace.RemoteConfig {
	rc.URI = strings.Trim(rc.URI, " \t\r\n\v\f")
	rc.Endpoint = strings.Trim(rc.Endpoint, " \t\r\n\v\f")
	if strings.HasPrefix(rc.URI, "s3://") {
		if rc.Endpoint == "" {
			rc.Endpoint = strings.Trim(os.Getenv("FURL_S3_ENDPOINT"), " \t\r\n\v\f")
		}
		if !rc.PathStyle && os.Getenv("FURL_S3_PATH_STYLE") == "1" {
			rc.PathStyle = true
		}
	}
	if strings.HasPrefix(rc.URI, "gs://") && rc.Endpoint == "" {
		rc.Endpoint = strings.Trim(os.Getenv("FURL_GCS_ENDPOINT"), " \t\r\n\v\f")
	}
	if strings.HasPrefix(rc.URI, "r2://") && rc.Endpoint == "" {
		if ep := strings.Trim(os.Getenv("R2_ENDPOINT"), " \t\r\n\v\f"); ep != "" {
			rc.Endpoint = ep
		} else if acct := strings.Trim(os.Getenv("R2_ACCOUNT_ID"), " \t\r\n\v\f"); acct != "" {
			rc.Endpoint = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", acct)
		} else if acct := strings.Trim(os.Getenv("CLOUDFLARE_ACCOUNT_ID"), " \t\r\n\v\f"); acct != "" {
			rc.Endpoint = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", acct)
		}
	}
	return rc
}

// openRemoteConfig constructs the store.Store for any remote URI.
// Boundary contract (docs/07-hub-and-store-boundary.md): Hub remotes plug in
// here as a standard store.Store so pkg/repo stays blind to Hub HTTP.
func openRemoteConfig(ctx context.Context, rc workspace.RemoteConfig) (store.Store, error) {
	rc = resolveRemoteConfig(rc)
	uri := strings.Trim(rc.URI, " \t\r\n\v\f")
	if uri == "" {
		return nil, nil
	}
	switch {
	case strings.HasPrefix(uri, "s3://"):
		st, err := store.NewS3(ctx, uri, rc.Endpoint, rc.PathStyle)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "r2://"):
		st, err := store.NewR2(ctx, uri, rc.Endpoint)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "gs://"):
		st, err := store.NewGCS(ctx, uri, rc.Endpoint)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case store.IsHubURI(uri):
		ref, err := store.ParseHubURI(uri)
		if err != nil {
			return nil, err
		}
		tok := config.LookupHubToken(ref.BaseURL)
		st, err := store.NewHub(uri, tok, nil)
		if err != nil {
			return nil, err
		}
		return store.WithRetry(st, store.DefaultRetryPolicy()), nil
	case strings.HasPrefix(uri, "file://"):
		return store.NewLocalFS(strings.TrimPrefix(uri, "file://"))
	case strings.Contains(uri, "://"):
		return nil, fmt.Errorf("repo: unsupported remote URI scheme %q (supported: s3://, r2://, gs://, https://, file://)", uri)
	default:
		return store.NewLocalFS(uri)
	}
}

// ListRemotes returns all configured remotes sorted by name.
func (r *Repo) ListRemotes() []RemoteInfo {
	r.Cfg.Normalize()
	names := make([]string, 0, len(r.Cfg.Remotes))
	for name := range r.Cfg.Remotes {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]RemoteInfo, 0, len(names))
	for _, name := range names {
		rc := r.Cfg.Remotes[name]
		out = append(out, RemoteInfo{
			Name:      name,
			URI:       rc.URI,
			Endpoint:  rc.Endpoint,
			PathStyle: rc.PathStyle,
			Default:   name == r.Cfg.DefaultRemote,
		})
	}
	return out
}

// AddRemote registers a new named remote in .furl/repo.json. If it is the
// first remote or setDefault is true, it becomes the default remote.
func (r *Repo) AddRemote(ctx context.Context, name string, rc workspace.RemoteConfig, setDefault bool) error {
	if err := workspace.ValidateRemoteName(name); err != nil {
		return err
	}
	rc = resolveRemoteConfig(rc)
	if rc.URI == "" {
		return fmt.Errorf("repo: remote URI cannot be empty")
	}
	r.Cfg.Normalize()
	if _, exists := r.Cfg.Remotes[name]; exists {
		return fmt.Errorf("repo: remote %q already exists (use `furl remote set %s <uri>` to update it)", name, name)
	}
	// Validate that the remote configuration opens cleanly before saving.
	st, err := openRemoteConfig(ctx, rc)
	if err != nil {
		return err
	}
	st = history.Wrap(st)
	if hs, ok := st.(*history.Store); ok {
		hs.SetCipher(r.Cipher)
	}
	r.configureHistoryStore(st, true)
	oldDefault := r.Cfg.DefaultRemote
	if r.Cfg.Remotes == nil {
		r.Cfg.Remotes = map[string]workspace.RemoteConfig{}
	}
	r.Cfg.Remotes[name] = rc
	if setDefault || r.Cfg.DefaultRemote == "" {
		if r.DB != nil && oldDefault != "" && oldDefault != name {
			_ = r.DB.RenamePackSource("remote", oldDefault)
			if _, hasScoped, _ := r.DB.GetMeta(watchMetaKey + ":" + oldDefault); !hasScoped {
				_ = r.DB.RenameMeta(watchMetaKey, watchMetaKey+":"+oldDefault)
			}
		}
		r.Cfg.DefaultRemote = name
	}
	r.Cfg.Normalize()
	if err := workspace.SaveRepoConfig(r.RepoRoot, *r.Cfg); err != nil {
		return err
	}
	r.cacheRemoteStore(name, st)
	if r.Cfg.DefaultRemote == name {
		r.Remote = st
		r.Content.remote = st
	}
	return nil
}

// RemoteUpdate specifies partial updates for `UpdateRemote`. Only non-nil
// fields are modified.
type RemoteUpdate struct {
	URI        *string
	Endpoint   *string
	PathStyle  *bool
	SetDefault bool
}

// UpdateRemote modifies one or more properties of an existing remote.
func (r *Repo) UpdateRemote(ctx context.Context, name string, upd RemoteUpdate) error {
	r.Cfg.Normalize()
	cur, exists := r.Cfg.Remotes[name]
	if !exists {
		return fmt.Errorf("repo: unknown remote %q (run `furl remote` to list remotes)", name)
	}
	next := cur
	changedConn := false
	if upd.URI != nil {
		next.URI = *upd.URI
		changedConn = true
	}
	if upd.Endpoint != nil {
		next.Endpoint = *upd.Endpoint
		changedConn = true
	}
	if upd.PathStyle != nil {
		next.PathStyle = *upd.PathStyle
		changedConn = true
	}
	if !changedConn && !upd.SetDefault {
		return fmt.Errorf("repo: remote set requires a URI or at least one flag (--endpoint, --path-style, --default)")
	}
	if changedConn {
		next = resolveRemoteConfig(next)
		if next.URI == "" {
			return fmt.Errorf("repo: remote URI cannot be empty")
		}
		if err := r.SetRemoteURL(ctx, name, next); err != nil {
			return err
		}
	}
	if upd.SetDefault {
		if err := r.SetDefaultRemote(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// SetRemoteURL updates an existing remote's URI, endpoint, and path-style settings.
func (r *Repo) SetRemoteURL(ctx context.Context, name string, rc workspace.RemoteConfig) error {
	r.Cfg.Normalize()
	if _, exists := r.Cfg.Remotes[name]; !exists {
		return fmt.Errorf("repo: unknown remote %q (run `furl remote` to list remotes)", name)
	}
	rc = resolveRemoteConfig(rc)
	if rc.URI == "" {
		return fmt.Errorf("repo: remote URI cannot be empty")
	}
	st, err := openRemoteConfig(ctx, rc)
	if err != nil {
		return err
	}
	st = history.Wrap(st)
	if hs, ok := st.(*history.Store); ok {
		hs.SetCipher(r.Cipher)
	}
	r.configureHistoryStore(st, true)
	r.Cfg.Remotes[name] = rc
	r.Cfg.Normalize()
	if err := workspace.SaveRepoConfig(r.RepoRoot, *r.Cfg); err != nil {
		return err
	}
	r.cacheRemoteStore(name, st)
	if r.Cfg.DefaultRemote == name {
		r.Remote = st
		r.Content.remote = st
	}
	if r.DB != nil {
		_ = r.DB.DeletePackSource(name)
		if r.Cfg.DefaultRemote == name {
			_ = r.DB.DeletePackSource("remote")
		}
		_ = r.SyncLocalIndexes(ctx)
	}
	return nil
}

// RenameRemote renames an existing remote in .furl/repo.json and updates
// local state cache pack source and watch cursor references.
func (r *Repo) RenameRemote(oldName, newName string) error {
	if err := workspace.ValidateRemoteName(newName); err != nil {
		return err
	}
	r.Cfg.Normalize()
	rc, exists := r.Cfg.Remotes[oldName]
	if !exists {
		return fmt.Errorf("repo: unknown remote %q (run `furl remote` to list remotes)", oldName)
	}
	if _, taken := r.Cfg.Remotes[newName]; taken {
		return fmt.Errorf("repo: remote %q already exists", newName)
	}
	delete(r.Cfg.Remotes, oldName)
	r.Cfg.Remotes[newName] = rc
	if r.Cfg.DefaultRemote == oldName {
		r.Cfg.DefaultRemote = newName
	}
	r.Cfg.Normalize()
	if err := workspace.SaveRepoConfig(r.RepoRoot, *r.Cfg); err != nil {
		return err
	}
	r.remotesMu.Lock()
	if r.remotes != nil {
		if st, ok := r.remotes[oldName]; ok {
			r.remotes[newName] = st
			delete(r.remotes, oldName)
		}
	}
	r.remotesMu.Unlock()
	if r.DB != nil {
		_ = r.DB.RenamePackSource(oldName, newName)
		_ = r.DB.RenameMeta(watchMetaKey+":"+oldName, watchMetaKey+":"+newName)
	}
	return nil
}

// RemoveRemote removes a named remote from .furl/repo.json. If it was the
// default remote, another remaining remote (preferring "origin") is promoted.
func (r *Repo) RemoveRemote(name string) error {
	r.Cfg.Normalize()
	if _, exists := r.Cfg.Remotes[name]; !exists {
		return fmt.Errorf("repo: unknown remote %q (run `furl remote` to list remotes)", name)
	}
	wasDefault := r.Cfg.DefaultRemote == name
	delete(r.Cfg.Remotes, name)
	if wasDefault || len(r.Cfg.Remotes) == 0 {
		r.Cfg.DefaultRemote = ""
		r.Cfg.Remote = workspace.RemoteConfig{}
	}
	r.Cfg.Normalize()
	if err := workspace.SaveRepoConfig(r.RepoRoot, *r.Cfg); err != nil {
		return err
	}
	r.remotesMu.Lock()
	delete(r.remotes, name)
	r.remotesMu.Unlock()
	if r.DB != nil {
		_ = r.DB.DeletePackSource(name)
		if wasDefault {
			_ = r.DB.DeletePackSource("remote")
			_ = r.DB.DeleteMeta(watchMetaKey)
		}
		_ = r.DB.DeleteMeta(watchMetaKey + ":" + name)
		_ = r.SyncLocalIndexes(ctxTODO())
	}
	if wasDefault {
		// Always clear r.Remote BEFORE calling openRemoteByName for the newly
		// promoted default so we never return the deleted remote's store!
		r.Remote = nil
		r.Content.remote = nil
		if r.Cfg.DefaultRemote != "" {
			st, _, err := r.openRemoteByName(ctxTODO(), r.Cfg.DefaultRemote)
			if err != nil {
				st = &deferredErrorStore{err: err}
			}
			r.Remote = st
			r.Content.remote = st
		}
	}
	return nil
}

// SetDefaultRemote sets which configured remote is used when no remote name
// is passed to push, pull, watch, check --remote, clean --remote, or remote/<branch>.
func (r *Repo) SetDefaultRemote(ctx context.Context, name string) error {
	r.Cfg.Normalize()
	if _, exists := r.Cfg.Remotes[name]; !exists {
		return fmt.Errorf("repo: unknown remote %q (run `furl remote` to list remotes)", name)
	}
	oldDefault := r.Cfg.DefaultRemote
	st, _, err := r.openRemoteByName(ctx, name)
	if err != nil {
		return err
	}
	// Migrate any legacy `"remote"` pack_index rows and legacy `"watch_cursor"`
	// meta key to oldDefault's canonical name before switching DefaultRemote so
	// switching defaults never re-points existing chunk/watch state.
	if r.DB != nil && oldDefault != "" && oldDefault != name {
		_ = r.DB.RenamePackSource("remote", oldDefault)
		if _, hasScoped, _ := r.DB.GetMeta(watchMetaKey + ":" + oldDefault); !hasScoped {
			_ = r.DB.RenameMeta(watchMetaKey, watchMetaKey+":"+oldDefault)
		}
	}
	r.Cfg.DefaultRemote = name
	r.Cfg.Normalize()
	if err := workspace.SaveRepoConfig(r.RepoRoot, *r.Cfg); err != nil {
		return err
	}
	r.Remote = st
	r.Content.remote = st
	return nil
}

func (r *Repo) cacheRemoteStore(name string, st store.Store) {
	r.remotesMu.Lock()
	defer r.remotesMu.Unlock()
	if r.remotes == nil {
		r.remotes = map[string]store.Store{}
	}
	r.remotes[name] = st
}

// openRemoteByName resolves a remote name ("" or "remote" means default remote)
// to its Store and canonical remote name. Secondary remotes are opened lazily
// and cached so Repo.Open stays zero-network. Safe for concurrent calls.
func (r *Repo) openRemoteByName(ctx context.Context, name string) (store.Store, string, error) {
	trimmed := strings.Trim(name, " \t\r\n\v\f")
	if trimmed == "" || trimmed == "remote" {
		if r.Remote == nil {
			return nil, "", fmt.Errorf("repo: no remote configured")
		}
		def := r.Cfg.DefaultRemote
		if def == "" {
			def = workspace.DefaultRemoteName
		}
		return r.Remote, def, nil
	}
	if trimmed == r.Cfg.DefaultRemote && r.Remote != nil {
		return r.Remote, trimmed, nil
	}
	rc, ok := r.Cfg.Remotes[trimmed]
	if !ok {
		return nil, "", fmt.Errorf("repo: unknown remote %q (run `furl remote` to list remotes)", trimmed)
	}
	r.remotesMu.Lock()
	if st, cached := r.remotes[trimmed]; cached && st != nil {
		r.remotesMu.Unlock()
		return st, trimmed, nil
	}
	r.remotesMu.Unlock()

	st, err := openRemoteConfig(ctx, rc)
	if err != nil {
		return nil, "", err
	}
	st = history.Wrap(st)
	if hs, ok := st.(*history.Store); ok {
		hs.SetCipher(r.Cipher)
	}
	r.configureHistoryStore(st, true)
	r.cacheRemoteStore(trimmed, st)
	return st, trimmed, nil
}

// storeForSource returns the layered store able to read packs indexed under source.
func (r *Repo) storeForSource(ctx context.Context, source string) store.Store {
	if source == "" || source == "local" || source == "remote" || source == r.Cfg.DefaultRemote {
		return r.Content
	}
	if st, _, err := r.openRemoteByName(ctx, source); err == nil && st != nil {
		return &layered{local: r.Local, remote: st}
	}
	return r.Content
}

// syncIndexesFromRemote ingests pack indexes from a named remote into .furl/state/
// tagged with its canonical remote name (e.g. "origin", "r2", "backup").
func (r *Repo) syncIndexesFromRemote(ctx context.Context, st store.Store, remoteName string) error {
	if st == nil {
		return nil
	}
	source := remoteName
	if source == "" {
		source = r.Cfg.DefaultRemote
	}
	if source == "" {
		source = workspace.DefaultRemoteName
	}
	return r.syncIndexesFrom(ctx, st, source)
}

// objectExists reports whether key is readable from st without consuming the
// body; ErrNotFound means absent and other errors propagate.
func objectExists(ctx context.Context, st store.Store, key string) (bool, error) {
	rc, _, err := st.Get(ctx, key)
	if err == nil {
		_ = rc.Close()
		return true, nil
	}
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return false, err
}

// copyManifestDeps copies chunk-list recipe objects and file-content records
// referenced by the encoded manifest bytes for hash from src into dst. Manifest
// bytes are passed in so callers that just fetched/wrote the object avoid a
// second read.
func (r *Repo) copyManifestDeps(ctx context.Context, src, dst store.Store, hash string, blob []byte) error {
	refs, err := manifest.ManifestObjectRecipeRefs(hash, blob, r.Cipher)
	if err != nil {
		return err
	}
	if err := r.copyRecipeRefs(ctx, src, dst, refs); err != nil {
		return err
	}
	fileRefs, err := manifest.ManifestObjectFileRefs(hash, blob, r.Cipher)
	if err != nil {
		return err
	}
	return r.copyFileContentRefs(ctx, src, dst, fileRefs)
}

// copyFileContentRefs copies file-content records for refs from src into dst,
// skipping records dst already has. Reads are prefetched and parallelized
// because a manifest tree can reference one record per unique file content.
func (r *Repo) copyFileContentRefs(ctx context.Context, src, dst store.Store, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	missing := make([]string, 0, len(refs))
	for _, h := range refs {
		key := manifest.FileContentKey(h)
		exists := false
		if hser, ok := dst.(interface{ Has(string) bool }); ok {
			exists = hser.Has(key)
		} else if ex, err := objectExists(ctx, dst, key); err == nil {
			exists = ex
		} else {
			return err
		}
		if !exists {
			missing = append(missing, h)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	keys := make([]string, len(missing))
	for i, h := range missing {
		keys[i] = manifest.FileContentKey(h)
	}
	if len(keys) > 1 {
		if bp, ok := src.(store.BulkPrefetcher); ok {
			_ = bp.PrefetchObjects(ctx, keys)
		} else if pf := store.AsGetPrefetcher(src); pf != nil {
			_ = pf.PrefetchGetURLs(ctx, keys)
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(32)
	for _, h := range missing {
		h := h
		g.Go(func() error {
			key := manifest.FileContentKey(h)
			if so, ok := src.(store.PlainObjectSource); ok {
				if obj, ok, gerr := so.GetPlainObject(gctx, key); gerr == nil && ok {
					if pw, ok := dst.(store.PlainObjectWriter); ok {
						if _, perr := pw.PutPlainObject(gctx, obj); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
							return perr
						}
						return nil
					}
				}
			}
			rc, _, err := src.Get(gctx, key)
			if err != nil {
				return fmt.Errorf("repo: copy file content %s: %w", h, err)
			}
			data, rerr := io.ReadAll(rc)
			_ = rc.Close()
			if rerr != nil {
				return rerr
			}
			if _, perr := dst.PutIfAbsent(gctx, key, bytes.NewReader(data)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
				return perr
			}
			return nil
		})
	}
	return g.Wait()
}

// loadCloneMetadata imports the commit JSON and manifest root+leaf pages
// into r.Local so cloned checkouts remain commit- and status-capable offline,
// and returns the flattened entries plus leaf chunk-location sidecars.
//
// Modern refs cache the commit's manifest hash (ref.Manifest), letting us
// fetch commit, root manifest, and (for inline manifests) the locs sidecar in
// one parallel wave. Multi-page manifests fetch leaves and locs concurrently
// after a single batched presign.
func (r *Repo) loadCloneMetadata(ctx context.Context, st store.Store, commitHash, manifestHint string) ([]manifest.Entry, map[string]chunk.Location, error) {
	if st == nil || commitHash == "" {
		return nil, nil, nil
	}
	copyObj := func(key string) error {
		manifestHash, isManifest := manifestObjectHash(key)
		if rc, _, err := r.Local.Get(ctx, key); err == nil {
			if !isManifest {
				_ = rc.Close()
				return nil
			}
			data, rerr := io.ReadAll(rc)
			_ = rc.Close()
			if rerr != nil {
				return rerr
			}
			return r.copyManifestDeps(ctx, st, r.Local, manifestHash, data)
		}
		rc, _, err := st.Get(ctx, key)
		if err != nil {
			return err
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return rerr
		}
		if _, perr := r.Local.PutIfAbsent(ctx, key, bytes.NewReader(data)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
			return perr
		}
		if isManifest {
			return r.copyManifestDeps(ctx, st, r.Local, manifestHash, data)
		}
		return nil
	}
	readLocsBestEffort := func(ctx context.Context, hash string) (map[string]chunk.Location, error) {
		locs, lerr := manifest.ReadLeafChunkLocsSealed(ctx, st, hash, r.Cipher)
		if lerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, nil
		}
		return locs, nil
	}
	var (
		commit     *manifest.Commit
		m          *manifest.Manifest
		err        error
		loadedHash string
	)
	if manifestHint != "" {
		specCtx, cancelSpec := context.WithCancel(ctx)
		defer cancelSpec()
		type locResult struct {
			locs map[string]chunk.Location
			err  error
		}
		specCh := make(chan locResult, 1)
		go func() {
			locs, lerr := readLocsBestEffort(specCtx, manifestHint)
			specCh <- locResult{locs: locs, err: lerr}
		}()
		var commitCopyErr, rootCopyErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			commitCopyErr = copyObj(manifest.CommitKey(commitHash))
		}()
		go func() {
			defer wg.Done()
			rootCopyErr = copyObj("manifests/" + manifestHint + ".zst")
		}()
		wg.Wait()
		if commitCopyErr != nil {
			cancelSpec()
			<-specCh
			return nil, nil, commitCopyErr
		}
		commit, err = manifest.ReadCommitSealed(ctx, r.Local, commitHash, r.Cipher)
		if err != nil {
			cancelSpec()
			<-specCh
			return nil, nil, err
		}
		if rootCopyErr != nil || commit.Manifest != manifestHint {
			cancelSpec()
			<-specCh
			if err := copyObj("manifests/" + commit.Manifest + ".zst"); err != nil {
				return nil, nil, err
			}
			m, err = manifest.LoadSealed(ctx, r.Local, commit.Manifest, r.Cipher)
			if err != nil {
				return nil, nil, err
			}
			loadedHash = commit.Manifest
		} else {
			m, err = manifest.LoadSealed(ctx, r.Local, manifestHint, r.Cipher)
			if err != nil {
				cancelSpec()
				<-specCh
				return nil, nil, err
			}
			loadedHash = manifestHint
			if len(m.Pages) == 0 {
				res := <-specCh
				if res.err != nil {
					return nil, nil, res.err
				}
				return m.Entries, res.locs, nil
			}
			cancelSpec()
			<-specCh
		}
	} else {
		if err := copyObj(manifest.CommitKey(commitHash)); err != nil {
			return nil, nil, err
		}
		commit, err = manifest.ReadCommitSealed(ctx, r.Local, commitHash, r.Cipher)
		if err != nil {
			return nil, nil, err
		}
		if err := copyObj("manifests/" + commit.Manifest + ".zst"); err != nil {
			return nil, nil, err
		}
		m, err = manifest.LoadSealed(ctx, r.Local, commit.Manifest, r.Cipher)
		if err != nil {
			return nil, nil, err
		}
		loadedHash = commit.Manifest
	}
	if len(m.Pages) == 0 {
		locs, lerr := readLocsBestEffort(ctx, commit.Manifest)
		if lerr != nil {
			return nil, nil, lerr
		}
		return m.Entries, locs, nil
	}
	if loadedHash != commit.Manifest {
		if err := copyObj("manifests/" + commit.Manifest + ".zst"); err != nil {
			return nil, nil, err
		}
		m, err = manifest.LoadSealed(ctx, r.Local, commit.Manifest, r.Cipher)
		if err != nil {
			return nil, nil, err
		}
	}
	// Ensure every internal/leaf page in the manifest tree is local; prefetch
	// + coalesced range reads keep this bounded for packed history.
	if err := r.copyManifestTree(ctx, st, r.Local, commit.Manifest); err != nil {
		return nil, nil, err
	}
	leafRefs, err := manifest.LeafRefsSealed(ctx, r.Local, m, r.Cipher)
	if err != nil {
		return nil, nil, err
	}
	if pf := store.AsGetPrefetcher(st); pf != nil && len(leafRefs) > 0 {
		keys := make([]string, 0, len(leafRefs))
		for _, page := range leafRefs {
			keys = append(keys, manifest.LeafAcceleratorKey(page.Hash))
		}
		if len(keys) > 0 {
			_ = pf.PrefetchGetURLs(ctx, keys)
		}
	}
	pageEntries := make([][]manifest.Entry, len(leafRefs))
	pageLocs := make([]map[string]chunk.Location, len(leafRefs))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(32)
	for i, page := range leafRefs {
		i, page := i, page
		g.Go(func() error {
			leaf, err := manifest.LoadSealed(gctx, r.Local, page.Hash, r.Cipher)
			if err != nil {
				return err
			}
			pageEntries[i] = leaf.Entries
			return nil
		})
		g.Go(func() error {
			locs, lerr := manifest.ReadLeafChunkLocsSealed(gctx, st, page.Hash, r.Cipher)
			if lerr != nil {
				if gctx.Err() != nil {
					return gctx.Err()
				}
				return nil
			}
			pageLocs[i] = locs
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	total := 0
	for _, pe := range pageEntries {
		total += len(pe)
	}
	var entries []manifest.Entry
	if total > 0 {
		entries = make([]manifest.Entry, 0, total)
		for _, pe := range pageEntries {
			entries = append(entries, pe...)
		}
	}
	var locs map[string]chunk.Location
	for _, pl := range pageLocs {
		if len(pl) == 0 {
			continue
		}
		if locs == nil {
			locs = make(map[string]chunk.Location, len(pl))
		}
		for h, loc := range pl {
			if _, exists := locs[h]; !exists {
				locs[h] = loc
			}
		}
	}
	return entries, locs, nil
}

// cacheRemoteMetadata copies a commit's parent chain (stopping at commits
// already cached locally) and target manifest tree from a secondary remote into
// r.Local so downstream manifest/diff/merge/log operations work uniformly.
func (r *Repo) cacheRemoteMetadata(ctx context.Context, st store.Store, commitHash string) error {
	if st == nil || commitHash == "" || st == r.Remote {
		return nil
	}
	copyObj := func(key string) (bool, error) {
		manifestHash, isManifest := manifestObjectHash(key)
		if rc, _, err := r.Local.Get(ctx, key); err == nil {
			if !isManifest {
				_ = rc.Close()
				return false, nil
			}
			data, rerr := io.ReadAll(rc)
			_ = rc.Close()
			if rerr != nil {
				return false, rerr
			}
			return false, r.copyManifestDeps(ctx, st, r.Local, manifestHash, data)
		}
		rc, _, err := st.Get(ctx, key)
		if err != nil {
			return false, err
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return false, rerr
		}
		if _, perr := r.Local.PutIfAbsent(ctx, key, bytes.NewReader(data)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
			return false, perr
		}
		if isManifest {
			return true, r.copyManifestDeps(ctx, st, r.Local, manifestHash, data)
		}
		return true, nil
	}

	// Copy target commit + its manifest root & leaf pages.
	visited := map[string]bool{}
	queue := []string{commitHash}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == "" || visited[cur] {
			continue
		}
		visited[cur] = true
		commitKey := manifest.CommitKey(cur)
		copied, err := copyObj(commitKey)
		if err != nil {
			return err
		}
		commit, err := manifest.ReadCommitSealed(ctx, r.Local, cur, r.Cipher)
		if err != nil {
			return err
		}
		// Copy manifest root + all descendant pages for the target commit (and
		// any newly copied commit).
		if (cur == commitHash || copied) && commit.Manifest != "" {
			if err := r.copyManifestTree(ctx, st, r.Local, commit.Manifest); err != nil {
				return err
			}
		}
		if copied {
			for _, parent := range commit.Parents {
				if !visited[parent] {
					queue = append(queue, parent)
				}
			}
		}
	}
	return r.FlushHistory(ctx)
}

// writeRepoConfigToStore ensures config.json exists in r.Local and writes it
// to st (without touching r.Remote when st != r.Remote).
func (r *Repo) writeRepoConfigToStore(ctx context.Context, st store.Store) error {
	if st == nil {
		return nil
	}
	body, err := r.ensureLocalRepoConfig(ctx)
	if err != nil {
		return err
	}
	if _, perr := st.PutIfAbsent(ctx, "config.json", bytes.NewReader(body)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
		return perr
	}
	return nil
}

// splitRemoteRef splits `<remote>/<branch>` when `<remote>` is either the
// reserved alias `"remote"` or a configured remote name in r.Cfg.Remotes.
func (r *Repo) splitRemoteRef(ref string) (remoteName, branch string, ok bool) {
	prefix, rest, hasSlash := strings.Cut(ref, "/")
	if !hasSlash || rest == "" {
		return "", "", false
	}
	if prefix == "remote" {
		return "", rest, true
	}
	if _, exists := r.Cfg.Remotes[prefix]; exists {
		return prefix, rest, true
	}
	return "", "", false
}
