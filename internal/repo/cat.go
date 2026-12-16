package repo

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/store"
)

// Cat streams the contents of relPath at ref (default "HEAD") to w without
// touching the working tree. Chunks are fetched lazily through fetchChunk so
// sparse/evicted files can be read straight from remote packs.
func (r *Repo) Cat(ctx context.Context, ref, relPath string, w io.Writer) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = "HEAD"
	}
	p := normalizeCatPath(relPath)
	if p == "" {
		return fmt.Errorf("repo: cat requires a file path")
	}
	if err := manifest.ValidateEntryPath(p); err != nil {
		return fmt.Errorf("repo: cat %q: %w", relPath, err)
	}
	snapHash, err := r.ResolveRef(ctx, ref)
	if err != nil {
		return err
	}
	if snapHash == "" {
		return fmt.Errorf("repo: ref %q has no snapshots yet", ref)
	}
	snap, err := manifest.ReadSnapshotSealed(ctx, r.Content, snapHash, r.Cipher)
	if err != nil {
		return err
	}
	m, err := manifest.LoadSealed(ctx, r.Content, snap.Manifest, r.Cipher)
	if err != nil {
		return err
	}
	entries, err := manifest.WalkPrefixSealed(ctx, r.Content, m, p, r.Cipher)
	if err != nil {
		return err
	}
	var entry *manifest.Entry
	isDir := false
	for i := range entries {
		e := entries[i]
		if e.Path == p {
			entry = &e
			break
		}
		if strings.HasPrefix(e.Path, p+"/") {
			isDir = true
		}
	}
	if entry == nil {
		if isDir {
			return fmt.Errorf("repo: path %q is a directory at %s", p, ref)
		}
		return fmt.Errorf("repo: path %q not found at %s: %w", p, ref, store.ErrNotFound)
	}
	if entry.IsSymlink() {
		return fmt.Errorf("repo: path %q is a symlink -> %s", p, entry.LinkTarget)
	}
	if w == nil {
		return nil
	}
	for _, h := range entry.Chunks {
		data, err := r.fetchChunk(ctx, h)
		if err != nil {
			return fmt.Errorf("repo: cat %s: %w", p, err)
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	return nil
}

func normalizeCatPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimRight(p, "/")
	return p
}
