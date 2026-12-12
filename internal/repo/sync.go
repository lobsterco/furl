package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/view"
	"github.com/lobsterco/furl/internal/workspace"
)

// Clone initializes a repository from a remote and materializes a branch.
func Clone(ctx context.Context, remoteURI, dir, branch string, spec view.ViewSpec, endpoint string, pathStyle bool, verifyConditional bool) (*Repo, error) {
	if branch == "" {
		branch = "main"
	}
	r, rollback, err := initSkeleton(dir, remoteURI, endpoint, pathStyle)
	if err != nil {
		return nil, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			rollback()
		}
	}()
	if r.Remote == nil {
		return nil, fmt.Errorf("repo: clone requires a remote")
	}
	if verifyConditional {
		if prober, ok := r.Remote.(store.ConditionalProber); ok {
			if err := prober.ProbeConditionalWrites(ctx); err != nil {
				return nil, err
			}
		}
	}

	// Copy config.json and keys/ from remote into local-store so encrypted
	// repos unlock cleanly and remain openable offline.
	if _, err := copyPrefix(ctx, r.Remote, r.Local, "keys/"); err != nil {
		return nil, fmt.Errorf("repo: fetch keys: %w", err)
	}
	if rc, _, cerr := r.Remote.Get(ctx, "config.json"); cerr == nil {
		_, putErr := r.Local.PutIfAbsent(ctx, "config.json", rc)
		_ = rc.Close()
		if putErr != nil && !errors.Is(putErr, store.ErrAlreadyExists) {
			return nil, putErr
		}
	} else if !errors.Is(cerr, store.ErrNotFound) {
		return nil, cerr
	}
	cipher, err := loadRepoCipher(ctx, r.Content, "")
	if err != nil {
		return nil, err
	}
	r.Cipher = cipher

	ref, _, err := manifest.ReadRef(ctx, r.Remote, branch)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("repo: remote has no branch %q", branch)
		}
		return nil, err
	}
	if err := r.SyncIndexes(ctx); err != nil {
		return nil, err
	}

	m, _, err := r.manifestAndHash(ctx, ref.Snapshot)
	if err != nil {
		return nil, err
	}
	entries, err := manifest.EntriesSealed(ctx, r.Content, m, r.Cipher)
	if err != nil {
		return nil, err
	}
	if err := r.hydrateViewDefs(ctx, entries); err != nil {
		return nil, err
	}
	spec = r.resolveCheckoutView(spec, view.FullSpec())

	r.Info.Branch = branch
	r.Info.Head = ref.Snapshot
	r.Info.View = spec
	if err := workspace.SaveCheckout(r.Dir, r.Info); err != nil {
		return nil, err
	}
	if err := r.register(); err != nil {
		return nil, err
	}
	if err := r.setLocalRef(ctx, branch, ref.Snapshot); err != nil {
		return nil, err
	}

	matcher, err := matcherFor(r.RepoRoot, spec)
	if err != nil {
		return nil, err
	}
	if err := r.writeEntries(ctx, r.Dir, matcher, entries, ""); err != nil {
		return nil, err
	}
	succeeded = true
	return r, nil
}

// Push copies local objects to the remote and fast-forwards the remote branch.
func (r *Repo) Push(ctx context.Context) error {
	if r.Remote == nil {
		return fmt.Errorf("repo: no remote configured")
	}
	if r.Info.Branch == "" {
		return fmt.Errorf("repo: cannot push a detached checkout; run `furl branch fork <name> --here` first")
	}
	if err := r.writeRepoConfig(ctx); err != nil {
		return err
	}

	branch := r.Info.Branch
	localRef, _, err := manifest.ReadRef(ctx, r.Local, branch)
	if err != nil {
		return fmt.Errorf("repo: read local branch %q: %w", branch, err)
	}

	var (
		remoteETag string
		beforeSnap string
	)
	if remoteRef, etag, err := manifest.ReadRef(ctx, r.Remote, branch); err == nil {
		remoteETag = etag
		beforeSnap = remoteRef.Snapshot
		if remoteRef.Snapshot != localRef.Snapshot {
			ancestor, ancErr := manifest.IsAncestorSealed(ctx, r.Content, remoteRef.Snapshot, localRef.Snapshot, r.Cipher)
			if ancErr != nil {
				return ancErr
			}
			if !ancestor {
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
	for _, prefix := range []string{"keys/", "packs/", "indexes/", "manifests/", "snapshots/"} {
		if _, err := copyPrefixConcurrent(ctx, r.Local, r.Remote, prefix, conc, "push"); err != nil {
			return fmt.Errorf("repo: upload %s: %w", strings.TrimSuffix(prefix, "/"), err)
		}
	}

	ref := manifest.Ref{Snapshot: localRef.Snapshot, UpdatedAt: time.Now().UTC(), UpdatedBy: r.Config().AuthorDisplay()}
	for attempt := 0; attempt < 3; attempt++ {
		_, err = manifest.WriteRef(ctx, r.Remote, branch, ref, remoteETag)
		if err == nil {
			if beforeSnap != localRef.Snapshot {
				if evErr := r.emitPushEvent(ctx, branch, beforeSnap, localRef.Snapshot); evErr != nil {
					return evErr
				}
			}
			return nil
		}
		if !errors.Is(err, store.ErrPreconditionFailed) {
			return err
		}
		if remoteRef, etag, readErr := manifest.ReadRef(ctx, r.Remote, branch); readErr == nil {
			if remoteRef.Snapshot == localRef.Snapshot {
				return nil
			}
			ancestor, ancErr := manifest.IsAncestorSealed(ctx, r.Content, remoteRef.Snapshot, localRef.Snapshot, r.Cipher)
			if ancErr != nil {
				return ancErr
			}
			if !ancestor {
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

// Pull fast-forwards the checkout onto the remote branch.
func (r *Repo) Pull(ctx context.Context) (string, error) {
	if r.Remote == nil {
		return "", fmt.Errorf("repo: no remote configured")
	}
	branch := r.Info.Branch
	ref, _, err := manifest.ReadRef(ctx, r.Remote, branch)
	if err != nil {
		return "", err
	}
	if err := r.SyncIndexes(ctx); err != nil {
		return "", err
	}
	if ref.Snapshot == r.Info.Head {
		if err := r.setLocalRef(ctx, branch, ref.Snapshot); err != nil {
			return "", err
		}
		return "already up to date", nil
	}
	ok, err := manifest.IsAncestorSealed(ctx, r.Content, r.Info.Head, ref.Snapshot, r.Cipher)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("repo: local branch and remote %q have diverged; run `furl merge remote/%s` to reconcile", branch, branch)
	}
	if err := r.setLocalRef(ctx, branch, ref.Snapshot); err != nil {
		return "", err
	}
	if err := r.applySnapshot(ctx, ref.Snapshot, r.Info.View, r.Dir); err != nil {
		return "", err
	}
	return "fast-forwarded to " + ref.Snapshot, nil
}
