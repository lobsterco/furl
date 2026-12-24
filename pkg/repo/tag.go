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

type tagPushConflict struct {
	name   string
	remote string
	local  string
}

func tagPushConflicts(local, remote map[string]manifest.Ref) []tagPushConflict {
	var conflicts []tagPushConflict
	for name, ref := range local {
		remoteRef, exists := remote[name]
		if !exists || remoteRef.Snapshot == ref.Snapshot {
			continue
		}
		conflicts = append(conflicts, tagPushConflict{
			name:   name,
			remote: remoteRef.Snapshot,
			local:  ref.Snapshot,
		})
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].name < conflicts[j].name })
	return conflicts
}

func tagPushConflictError(conflicts []tagPushConflict) error {
	parts := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		parts = append(parts, fmt.Sprintf("%s (remote %s, local %s)", c.name, shortSnap(c.remote), shortSnap(c.local)))
	}
	return fmt.Errorf("repo: remote tag(s) differ from local: %s; use `furl push --force-tags` to overwrite or remove remote tags with `furl tag rm <name> --remote`", strings.Join(parts, ", "))
}

func checkTagPushConflicts(ctx context.Context, src, dst store.Store) error {
	if src == nil || dst == nil || src == dst {
		return nil
	}
	local, err := manifest.ListTags(ctx, src)
	if err != nil {
		return err
	}
	remote, err := manifest.ListTags(ctx, dst)
	if err != nil {
		return err
	}
	if conflicts := tagPushConflicts(local, remote); len(conflicts) > 0 {
		return tagPushConflictError(conflicts)
	}
	return nil
}

// syncTagsForPush adds missing remote tags and, when force is set, updates
// remote tags whose snapshot differs from local. Without force, a conflicting
// remote tag fails the push loudly instead of being silently skipped.
func syncTagsForPush(ctx context.Context, src, dst store.Store, force bool) error {
	if src == nil || dst == nil || src == dst {
		return nil
	}
	for attempt := 0; attempt < 8; attempt++ {
		local, err := manifest.ListTags(ctx, src)
		if err != nil {
			return err
		}
		remote, err := manifest.ListTags(ctx, dst)
		if err != nil {
			return err
		}
		conflicts := tagPushConflicts(local, remote)
		if len(conflicts) > 0 && !force {
			return tagPushConflictError(conflicts)
		}
		updates := make(map[string]manifest.Ref, len(local))
		for name, ref := range local {
			remoteRef, exists := remote[name]
			if !exists {
				updates[name] = ref
				continue
			}
			if force && remoteRef.Snapshot != ref.Snapshot {
				updates[name] = ref
			}
		}
		if len(updates) == 0 {
			return nil
		}
		err = manifest.PutTags(ctx, dst, updates, force)
		if err == nil {
			return nil
		}
		if errors.Is(err, store.ErrAlreadyExists) || errors.Is(err, store.ErrPreconditionFailed) {
			continue
		}
		return err
	}
	return fmt.Errorf("repo: remote tags kept changing; retry")
}

// DeleteRemoteTag removes a tag from the named remote ("" means the default remote).
func (r *Repo) DeleteRemoteTag(ctx context.Context, name, remoteName string) error {
	if err := store.ValidateRefName(name); err != nil {
		return fmt.Errorf("repo: invalid tag name %q: %w", name, err)
	}
	st, _, err := r.openRemoteByName(ctx, remoteName)
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("repo: no remote configured")
	}
	if err := manifest.DeleteTag(ctx, st, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("repo: no such remote tag %q", name)
		}
		return err
	}
	return nil
}
