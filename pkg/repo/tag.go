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

// CreateTag creates (or with force moves) a tag locally to the snapshot
// resolved from targetRef (default "HEAD"). It returns the snapshot hash the
// tag now points to.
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

	if err := manifest.PutTag(ctx, r.Local, name, ref, force); err != nil {
		if !force && errors.Is(err, store.ErrAlreadyExists) {
			return "", fmt.Errorf("%w: %q (use --force to move it)", ErrTagExists, name)
		}
		return "", err
	}
	return snap, nil
}

// DeleteTag removes a tag from the local packed tag map.
func (r *Repo) DeleteTag(ctx context.Context, name string) error {
	if err := r.ensureNoPendingMerge("tag"); err != nil {
		return err
	}
	if err := store.ValidateRefName(name); err != nil {
		return fmt.Errorf("repo: invalid tag name %q: %w", name, err)
	}
	if err := manifest.DeleteTag(ctx, r.Local, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("repo: no such tag %q", name)
		}
		return err
	}
	return nil
}

// syncMissingTags copies every tag from src to dst without overwriting an
// existing tag on dst, packing all newly added tags into one CAS write.
func syncMissingTags(ctx context.Context, src, dst store.Store) error {
	return manifest.CopyMissingTags(ctx, src, dst)
}
