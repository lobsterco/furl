package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// copyManifestTree copies a manifest root and every descendant page
// (internal pages and leaf pages) from src into dst, bringing chunk-list
// recipe dependencies along. Existing objects in dst are left untouched, so
// the operation is idempotent and resumable.
func (r *Repo) copyManifestTree(ctx context.Context, src, dst store.Store, rootHash string) error {
	if rootHash == "" {
		return nil
	}
	type pageTask struct {
		hash      string
		needLoad  bool
		copyBytes bool
	}
	copyOne := func(ctx context.Context, hash string) ([]byte, error) {
		key := "manifests/" + hash + ".zst"
		if h, ok := dst.(interface{ Has(string) bool }); ok {
			if h.Has(key) {
				return nil, nil
			}
		} else if ex, err := objectExists(ctx, dst, key); err == nil && ex {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		// Prefer canonical plaintext copies between packed history stores (no
		// wire recompression/re-sealing round trip).
		if so, ok := src.(store.PlainObjectSource); ok {
			if obj, ok, gerr := so.GetPlainObject(ctx, key); gerr == nil && ok {
				if pw, ok := dst.(store.PlainObjectWriter); ok {
					if _, perr := pw.PutPlainObject(ctx, obj); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
						return nil, perr
					}
					refs, rerr := manifest.ManifestPlainRecipeRefs(obj.Plain)
					if rerr != nil {
						return nil, rerr
					}
					if err := r.copyRecipeRefs(ctx, src, dst, refs); err != nil {
						return nil, err
					}
					fileRefs, ferr := manifest.ManifestPlainFileRefs(obj.Plain)
					if ferr != nil {
						return nil, ferr
					}
					if err := r.copyFileContentRefs(ctx, src, dst, fileRefs); err != nil {
						return nil, err
					}
					return obj.Plain, nil
				}
			}
		}
		rc, _, err := src.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return nil, rerr
		}
		if _, perr := dst.PutIfAbsent(ctx, key, bytes.NewReader(data)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
			return nil, perr
		}
		if err := r.copyManifestDeps(ctx, src, dst, hash, data); err != nil {
			return nil, err
		}
		return data, nil
	}

	seen := map[string]bool{}
	queue := []pageTask{{hash: rootHash, needLoad: true, copyBytes: true}}
	for len(queue) > 0 {
		batch := queue
		queue = nil
		// Prefetch the batch's manifest keys on the source (coalesced range
		// reads for packed history) before copying.
		if bp, ok := src.(store.BulkPrefetcher); ok && len(batch) > 1 {
			keys := make([]string, 0, len(batch))
			for _, t := range batch {
				if _, dup := seen[t.hash]; dup {
					continue
				}
				keys = append(keys, "manifests/"+t.hash+".zst")
			}
			if len(keys) > 0 {
				_ = bp.PrefetchObjects(ctx, keys)
			}
		}
		mus := map[string]bool{}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for _, t := range batch {
			t := t
			if seen[t.hash] {
				continue
			}
			seen[t.hash] = true
			g.Go(func() error {
				if _, cerr := copyOne(gctx, t.hash); cerr != nil {
					return cerr
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
		// Load only pages that need expansion (root/internal) from dst.
		for _, t := range batch {
			if !t.needLoad {
				continue
			}
			m, err := manifest.LoadSealed(ctx, dst, t.hash, r.Cipher)
			if err != nil {
				return err
			}
			for _, p := range m.Pages {
				if mus[p.Hash] {
					continue
				}
				mus[p.Hash] = true
				queue = append(queue, pageTask{
					hash:      p.Hash,
					needLoad:  p.Kind == manifest.KindInternal,
					copyBytes: true,
				})
			}
		}
	}
	return nil
}

// walkManifestTree loads every page in a manifest tree, returning entries in
// path order and marking every visited page hash in seen (when non-nil).
// Page read errors are passed to onErr; returning a non-nil error from onErr
// aborts the walk (used by fail-closed garbage collection).
func walkManifestTree(ctx context.Context, st store.Store, root *manifest.Manifest, cipher *furlcrypto.Cipher, seen map[string]struct{}, onErr func(page manifest.PageRef, err error) error) ([]manifest.Entry, error) {
	if root == nil {
		return nil, nil
	}
	if len(root.Pages) == 0 {
		return root.Entries, nil
	}
	var out []manifest.Entry
	queue := append([]manifest.PageRef(nil), root.Pages...)
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page := queue[0]
		queue = queue[1:]
		if seen != nil {
			seen[page.Hash] = struct{}{}
		}
		child, err := manifest.LoadSealed(ctx, st, page.Hash, cipher)
		if err != nil {
			if onErr != nil {
				if werr := onErr(page, err); werr != nil {
					return nil, werr
				}
				continue
			}
			return nil, fmt.Errorf("repo: read manifest page %s: %w", page.Hash, err)
		}
		if page.Kind == manifest.KindInternal || child.Kind == manifest.KindInternal || (len(child.Pages) > 0 && len(child.Entries) == 0) {
			queue = append(queue, child.Pages...)
			continue
		}
		out = append(out, child.Entries...)
	}
	return out, nil
}

// copyRecipeRefs copies chunk-list recipe objects referenced by a manifest from
// src into dst, preferring plaintext copies between history stores.
func (r *Repo) copyRecipeRefs(ctx context.Context, src, dst store.Store, refs []string) error {
	for _, ref := range refs {
		key := manifest.RecipeKey(ref)
		exists := false
		if h, ok := dst.(interface{ Has(string) bool }); ok {
			exists = h.Has(key)
		} else if ex, err := objectExists(ctx, dst, key); err == nil {
			exists = ex
		}
		if exists {
			continue
		}
		if so, ok := src.(store.PlainObjectSource); ok {
			if obj, ok, gerr := so.GetPlainObject(ctx, key); gerr == nil && ok {
				if pw, ok := dst.(store.PlainObjectWriter); ok {
					if _, perr := pw.PutPlainObject(ctx, obj); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
						return perr
					}
					continue
				}
			}
		}
		rc, _, err := src.Get(ctx, key)
		if err != nil {
			return fmt.Errorf("repo: copy recipe %s: %w", ref, err)
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return rerr
		}
		if _, perr := dst.PutIfAbsent(ctx, key, bytes.NewReader(data)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
			return perr
		}
	}
	return nil
}
