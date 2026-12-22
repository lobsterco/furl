package repo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// ErrTagExists signals that a tag ref already exists locally.
var ErrTagExists = errors.New("repo: tag already exists")

// TagInfo describes one tag ref and the snapshot it points to.
type TagInfo struct {
	Name      string    `json:"name"`
	Snapshot  string    `json:"snapshot"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

// Tags lists local tags sorted by name.
func (r *Repo) Tags(ctx context.Context) ([]TagInfo, error) {
	return listTagInfos(ctx, r.Local)
}

// RemoteTags lists tags on the named remote ("" means the default remote).
func (r *Repo) RemoteTags(ctx context.Context, remoteName string) ([]TagInfo, error) {
	st, _, err := r.openRemoteByName(ctx, remoteName)
	if err != nil {
		return nil, err
	}
	return listTagInfos(ctx, st)
}

func listTagInfos(ctx context.Context, st store.Store) ([]TagInfo, error) {
	refs, err := manifest.ListTags(ctx, st)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(refs))
	for name := range refs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]TagInfo, 0, len(names))
	for _, name := range names {
		ref := refs[name]
		out = append(out, TagInfo{
			Name:      name,
			Snapshot:  ref.Snapshot,
			UpdatedAt: ref.UpdatedAt,
			UpdatedBy: ref.UpdatedBy,
		})
	}
	return out, nil
}

// CreateTag creates (or with force moves) refs/tags/<name> locally to the
// snapshot resolved from targetRef (default "HEAD"). It returns the snapshot
// hash the tag now points to.
func (r *Repo) CreateTag(ctx context.Context, name, targetRef string, force bool) (string, error) {
	if err := r.ensureNoPendingMerge("tag"); err != nil {
		return "", err
	}
	if err := store.ValidateRefName(name); err != nil {
		return "", fmt.Errorf("repo: invalid tag name %q: %w", name, err)
	}
	targetRef = strings.Trim(targetRef, " \t\r\n\v\f")
	if targetRef == "" {
		targetRef = "HEAD"
	}
	snap, err := r.ResolveRef(ctx, targetRef)
	if err != nil {
		return "", err
	}
	if snap == "" {
		return "", fmt.Errorf("repo: ref %q has no snapshots yet", targetRef)
	}
	now := time.Now().UTC()
	by := r.Config().AuthorDisplay()
	ref := manifest.Ref{Snapshot: snap, UpdatedAt: now, UpdatedBy: by}
	if snapObj, serr := manifest.ReadSnapshotSealed(ctx, r.Content, snap, r.Cipher); serr == nil {
		ref = manifest.RefForSnapshot(snap, snapObj, now, by)
	}

	if !force {
		if _, _, rerr := manifest.ReadTag(ctx, r.Local, name); rerr == nil {
			return "", fmt.Errorf("%w: %q (use --force to move it)", ErrTagExists, name)
		} else if !errors.Is(rerr, store.ErrNotFound) {
			return "", rerr
		}
		if _, werr := manifest.WriteTag(ctx, r.Local, name, ref, ""); werr != nil {
			if errors.Is(werr, store.ErrAlreadyExists) || errors.Is(werr, store.ErrPreconditionFailed) {
				return "", fmt.Errorf("%w: %q (use --force to move it)", ErrTagExists, name)
			}
			return "", werr
		}
		return snap, nil
	}

	for attempt := 0; attempt < 3; attempt++ {
		_, etag, rerr := manifest.ReadTag(ctx, r.Local, name)
		if rerr != nil {
			if !errors.Is(rerr, store.ErrNotFound) {
				return "", rerr
			}
			_, werr := manifest.WriteTag(ctx, r.Local, name, ref, "")
			if werr == nil {
				return snap, nil
			}
			if errors.Is(werr, store.ErrAlreadyExists) || errors.Is(werr, store.ErrPreconditionFailed) {
				continue
			}
			return "", werr
		}
		_, werr := manifest.WriteTag(ctx, r.Local, name, ref, etag)
		if werr == nil {
			return snap, nil
		}
		if !errors.Is(werr, store.ErrPreconditionFailed) && !errors.Is(werr, store.ErrAlreadyExists) {
			return "", werr
		}
	}
	return "", fmt.Errorf("repo: tag %q kept changing; retry", name)
}

// DeleteTag removes refs/tags/<name> from the local store.
func (r *Repo) DeleteTag(ctx context.Context, name string) error {
	if err := r.ensureNoPendingMerge("tag"); err != nil {
		return err
	}
	if err := store.ValidateRefName(name); err != nil {
		return fmt.Errorf("repo: invalid tag name %q: %w", name, err)
	}
	if _, _, err := manifest.ReadTag(ctx, r.Local, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("repo: no such tag %q", name)
		}
		return err
	}
	return r.Local.Delete(ctx, "refs/tags/"+name)
}

// syncMissingTags copies every tag from src to dst using PutIfAbsent semantics
// so an existing tag on dst is never overwritten.
func syncMissingTags(ctx context.Context, src, dst store.Store) error {
	if src == nil || dst == nil || src == dst {
		return nil
	}
	refs, err := manifest.ListTags(ctx, src)
	if err != nil {
		return err
	}
	dstNames, err := manifest.ListTagNames(ctx, dst)
	if err != nil {
		return err
	}
	have := make(map[string]struct{}, len(dstNames))
	for _, name := range dstNames {
		have[name] = struct{}{}
	}
	names := make([]string, 0, len(refs))
	for name := range refs {
		if _, exists := have[name]; !exists {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(64)
	for _, name := range names {
		name := name
		ref := refs[name]
		g.Go(func() error {
			if _, err := manifest.WriteTag(gctx, dst, name, ref, ""); err != nil {
				if errors.Is(err, store.ErrAlreadyExists) || errors.Is(err, store.ErrPreconditionFailed) {
					return nil
				}
				return err
			}
			return nil
		})
	}
	return g.Wait()
}
