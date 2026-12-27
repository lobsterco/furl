package manifest

import (
	"context"
	"fmt"
	"io"
	"sort"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// ChangeKind classifies one path between two manifests.
type ChangeKind string

// Change kinds.
const (
	ChangeAdded    ChangeKind = "added"
	ChangeDeleted  ChangeKind = "deleted"
	ChangeModified ChangeKind = "modified"
)

// FileChange is one difference between two manifests.
type FileChange struct {
	Path string
	Kind ChangeKind
	Old  *Entry
	New  *Entry
}

func readAll(r io.Reader) ([]byte, error) {
	if bp, ok := r.(interface{ Bytes() []byte }); ok {
		if b := bp.Bytes(); b != nil {
			return b, nil
		}
	}
	return io.ReadAll(r)
}

// pageView normalizes a manifest into an ordered list of leaves, treating an
// inlined manifest as a single leaf.
type pageView struct {
	ref     PageRef
	inlined []Entry
	loaded  bool
	entries []Entry
}

func viewOf(m *Manifest, hash string) []pageView {
	if len(m.Pages) == 0 {
		first, last := "", "\xff"
		if len(m.Entries) > 0 {
			first = m.Entries[0].Path
			last = m.Entries[len(m.Entries)-1].Path
		}
		return []pageView{{ref: PageRef{FirstPath: first, LastPath: last, Hash: hash, FileCount: len(m.Entries)}, inlined: m.Entries, loaded: true, entries: m.Entries}}
	}
	views := make([]pageView, 0, len(m.Pages))
	for _, p := range m.Pages {
		views = append(views, pageView{ref: p})
	}
	return views
}

func (v *pageView) load(ctx context.Context, st store.Store, cipher *furlcrypto.Cipher) ([]Entry, error) {
	if v.loaded {
		return v.entries, nil
	}
	m, err := LoadSealed(ctx, st, v.ref.Hash, cipher)
	if err != nil {
		return nil, err
	}
	v.entries = m.Entries
	v.loaded = true
	return v.entries, nil
}

type span struct{ first, last string }

func within(spans []span, path string) bool {
	i := sort.Search(len(spans), func(i int) bool { return spans[i].last >= path })
	return i < len(spans) && spans[i].first <= path
}

func sortSpans(spans []span) []span {
	out := make([]span, len(spans))
	copy(out, spans)
	sort.Slice(out, func(i, j int) bool { return out[i].first < out[j].first })
	return out
}

// DiffManifests compares two unencrypted manifest roots.
func DiffManifests(ctx context.Context, st store.Store, a, b *Manifest, aHash, bHash string) ([]FileChange, error) {
	return DiffManifestsSealed(ctx, st, a, b, aHash, bHash, nil)
}

// DiffManifestsSealed compares two manifest roots, decrypting leaves with
// cipher when non-nil. Leaves whose hashes match are never fetched.
func DiffManifestsSealed(ctx context.Context, st store.Store, a, b *Manifest, aHash, bHash string, cipher *furlcrypto.Cipher) ([]FileChange, error) {
	if aHash != "" && aHash == bHash {
		return nil, nil
	}

	av := viewOf(a, aHash)
	bv := viewOf(b, bHash)

	bHashes := make(map[string]struct{}, len(bv))
	for _, p := range bv {
		bHashes[p.ref.Hash] = struct{}{}
	}
	aHashes := make(map[string]struct{}, len(av))
	for _, p := range av {
		aHashes[p.ref.Hash] = struct{}{}
	}

	var identicalA, identicalB []span
	for i := range av {
		if _, ok := bHashes[av[i].ref.Hash]; ok {
			identicalA = append(identicalA, span{av[i].ref.FirstPath, av[i].ref.LastPath})
		}
	}
	for i := range bv {
		if _, ok := aHashes[bv[i].ref.Hash]; ok {
			identicalB = append(identicalB, span{bv[i].ref.FirstPath, bv[i].ref.LastPath})
		}
	}
	identicalA = sortSpans(identicalA)
	identicalB = sortSpans(identicalB)

	// Prefetch + parallel-load every changed leaf once instead of walking them
	// sequentially (one object-storage round trip per leaf for large diffs).
	changed := map[string]struct{}{}
	for i := range av {
		if _, ok := bHashes[av[i].ref.Hash]; !ok && !av[i].loaded {
			changed[av[i].ref.Hash] = struct{}{}
		}
	}
	for i := range bv {
		if _, ok := aHashes[bv[i].ref.Hash]; !ok && !bv[i].loaded {
			changed[bv[i].ref.Hash] = struct{}{}
		}
	}
	preloaded := make(map[string][]Entry, len(changed))
	if len(changed) > 0 {
		hashes := make([]string, 0, len(changed))
		for h := range changed {
			hashes = append(hashes, h)
		}
		sort.Strings(hashes)
		if pf := store.AsGetPrefetcher(st); pf != nil && len(hashes) > 1 {
			keys := make([]string, len(hashes))
			for i, h := range hashes {
				keys[i] = "manifests/" + h + ".zst"
			}
			_ = pf.PrefetchGetURLs(ctx, keys)
		}
		loaded := make([][]Entry, len(hashes))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for i, h := range hashes {
			i, h := i, h
			g.Go(func() error {
				leaf, err := LoadSealed(gctx, st, h, cipher)
				if err != nil {
					return err
				}
				loaded[i] = leaf.Entries
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		for i, h := range hashes {
			preloaded[h] = loaded[i]
		}
	}

	oldByPath := make(map[string]Entry)
	for i := range av {
		if _, ok := bHashes[av[i].ref.Hash]; ok {
			continue
		}
		entries, ok := preloaded[av[i].ref.Hash]
		if !ok {
			var err error
			entries, err = av[i].load(ctx, st, cipher)
			if err != nil {
				return nil, err
			}
		}
		for _, e := range entries {
			if within(identicalB, e.Path) {
				continue
			}
			oldByPath[e.Path] = e
		}
	}

	newByPath := make(map[string]Entry)
	for i := range bv {
		if _, ok := aHashes[bv[i].ref.Hash]; ok {
			continue
		}
		entries, ok := preloaded[bv[i].ref.Hash]
		if !ok {
			var err error
			entries, err = bv[i].load(ctx, st, cipher)
			if err != nil {
				return nil, err
			}
		}
		for _, e := range entries {
			if within(identicalA, e.Path) {
				continue
			}
			newByPath[e.Path] = e
		}
	}

	var out []FileChange
	for path, oldE := range oldByPath {
		newE, ok := newByPath[path]
		if !ok {
			e := oldE
			out = append(out, FileChange{Path: path, Kind: ChangeDeleted, Old: &e})
			continue
		}
		delete(newByPath, path)
		if EntriesDiffer(oldE, newE) {
			o, n := oldE, newE
			out = append(out, FileChange{Path: path, Kind: ChangeModified, Old: &o, New: &n})
		}
	}
	for path, newE := range newByPath {
		e := newE
		out = append(out, FileChange{Path: path, Kind: ChangeAdded, New: &e})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// EntriesDiffer reports whether two entries differ for diff purposes: kind,
// mode, content hash, symlink target, or size.
func EntriesDiffer(a, b Entry) bool {
	return a.NormalizedKind() != b.NormalizedKind() ||
		a.Mode != b.Mode ||
		a.FileHash != b.FileHash ||
		a.LinkTarget != b.LinkTarget ||
		a.Size != b.Size
}

// DiffEntries compares two path-sorted entry slices directly, mirroring
// DiffManifestsSealed without requiring either side to be encoded/persisted as
// a manifest object. Both slices must be strictly sorted by path.
func DiffEntries(a, b []Entry) ([]FileChange, error) {
	if err := validateSortedUnique("old", a); err != nil {
		return nil, err
	}
	if err := validateSortedUnique("new", b); err != nil {
		return nil, err
	}
	var out []FileChange
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j >= len(b) || (i < len(a) && a[i].Path < b[j].Path):
			e := a[i]
			out = append(out, FileChange{Path: e.Path, Kind: ChangeDeleted, Old: &e})
			i++
		case i >= len(a) || b[j].Path < a[i].Path:
			e := b[j]
			out = append(out, FileChange{Path: e.Path, Kind: ChangeAdded, New: &e})
			j++
		default:
			if EntriesDiffer(a[i], b[j]) {
				o, n := a[i], b[j]
				out = append(out, FileChange{Path: o.Path, Kind: ChangeModified, Old: &o, New: &n})
			}
			i++
			j++
		}
	}
	return out, nil
}

func validateSortedUnique(label string, entries []Entry) error {
	for i := 1; i < len(entries); i++ {
		switch {
		case entries[i].Path == entries[i-1].Path:
			return fmt.Errorf("manifest: duplicate path %q in %s entries", entries[i].Path, label)
		case entries[i].Path < entries[i-1].Path:
			return fmt.Errorf("manifest: %s entries not sorted by path (%q after %q)", label, entries[i].Path, entries[i-1].Path)
		}
	}
	return nil
}

// ValidateUnique is a convenience used by callers assembling entries.
func ValidateUnique(entries []Entry) error {
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if _, ok := seen[e.Path]; ok {
			return fmt.Errorf("manifest: duplicate path %q", e.Path)
		}
		seen[e.Path] = struct{}{}
	}
	return nil
}
