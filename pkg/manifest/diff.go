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

func inlineView(m *Manifest, hash string) pageView {
	first, last := "", "\xff"
	if len(m.Entries) > 0 {
		first = m.Entries[0].Path
		last = m.Entries[len(m.Entries)-1].Path
	}
	return pageView{ref: PageRef{FirstPath: first, LastPath: last, Hash: hash, Kind: KindLeaf, FileCount: len(m.Entries)}, inlined: m.Entries, loaded: true, entries: m.Entries}
}

func viewOf(m *Manifest, hash string) []pageView {
	if len(m.Pages) == 0 {
		return []pageView{inlineView(m, hash)}
	}
	views := make([]pageView, 0, len(m.Pages))
	for _, p := range m.Pages {
		views = append(views, pageView{ref: p})
	}
	return views
}

// collectDiffViews flattens two manifest trees into leaf views, loading only
// the internal pages whose subtree changed between the two trees and recording
// identical-subtree spans for path pruning. Unchanged internal subtrees are
// skipped without loading their pages or leaves.
func collectDiffViews(ctx context.Context, st store.Store, cipher *furlcrypto.Cipher, a, b *Manifest, aHash, bHash string) (av, bv []pageView, identicalA, identicalB []span, err error) {
	aLevel := a.Pages
	bLevel := b.Pages
	if len(aLevel) == 0 {
		av = append(av, inlineView(a, aHash))
	}
	if len(bLevel) == 0 {
		bv = append(bv, inlineView(b, bHash))
	}
	loadInternal := func(pages []PageRef) ([]*Manifest, error) {
		keys := make([]string, len(pages))
		for i, p := range pages {
			keys[i] = "manifests/" + p.Hash + ".zst"
		}
		prefetchKeys(ctx, st, keys)
		out := make([]*Manifest, len(pages))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for i, p := range pages {
			i, p := i, p
			g.Go(func() error {
				m, lerr := LoadSealed(gctx, st, p.Hash, cipher)
				if lerr != nil {
					return lerr
				}
				out[i] = m
				return nil
			})
		}
		if werr := g.Wait(); werr != nil {
			return nil, werr
		}
		return out, nil
	}
	for len(aLevel) > 0 || len(bLevel) > 0 {
		bSet := make(map[string]struct{}, len(bLevel))
		for _, p := range bLevel {
			bSet[p.Hash] = struct{}{}
		}
		aSet := make(map[string]struct{}, len(aLevel))
		for _, p := range aLevel {
			aSet[p.Hash] = struct{}{}
		}
		matched := func(set map[string]struct{}, h string) bool {
			_, ok := set[h]
			return ok
		}
		var (
			nextA, nextB     []PageRef
			aLoLeaf, bLoLeaf []bool
			aToLoad, bToLoad []PageRef
			aLoadPos         = map[int]int{}
			bLoadPos         = map[int]int{}
		)
		aLoLeaf = make([]bool, len(aLevel))
		bLoLeaf = make([]bool, len(bLevel))
		for i, p := range aLevel {
			if matched(bSet, p.Hash) {
				identicalA = append(identicalA, span{p.FirstPath, p.LastPath})
				identicalB = append(identicalB, span{p.FirstPath, p.LastPath})
				continue
			}
			if p.Kind == KindInternal {
				aLoadPos[i] = len(aToLoad)
				aToLoad = append(aToLoad, p)
				continue
			}
			aLoLeaf[i] = true
		}
		for i, p := range bLevel {
			if matched(aSet, p.Hash) {
				continue
			}
			if p.Kind == KindInternal {
				bLoadPos[i] = len(bToLoad)
				bToLoad = append(bToLoad, p)
				continue
			}
			bLoLeaf[i] = true
		}
		var aLoaded, bLoaded []*Manifest
		if len(aToLoad) > 0 {
			var lerr error
			aLoaded, lerr = loadInternal(aToLoad)
			if lerr != nil {
				return nil, nil, nil, nil, lerr
			}
		}
		if len(bToLoad) > 0 {
			var lerr error
			bLoaded, lerr = loadInternal(bToLoad)
			if lerr != nil {
				return nil, nil, nil, nil, lerr
			}
		}
		for i, p := range aLevel {
			if matched(bSet, p.Hash) {
				continue
			}
			if p.Kind == KindInternal {
				child := aLoaded[aLoadPos[i]]
				nextA = append(nextA, child.Pages...)
				continue
			}
			if aLoLeaf[i] {
				av = append(av, pageView{ref: p})
			}
		}
		for i, p := range bLevel {
			if matched(aSet, p.Hash) {
				continue
			}
			if p.Kind == KindInternal {
				child := bLoaded[bLoadPos[i]]
				nextB = append(nextB, child.Pages...)
				continue
			}
			if bLoLeaf[i] {
				bv = append(bv, pageView{ref: p})
			}
		}
		aLevel, bLevel = nextA, nextB
	}
	return av, bv, identicalA, identicalB, nil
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

	av, bv, identicalA, identicalB, err := collectDiffViews(ctx, st, cipher, a, b, aHash, bHash)
	if err != nil {
		return nil, err
	}
	identicalA = sortSpans(identicalA)
	identicalB = sortSpans(identicalB)

	// Prefetch + parallel-load every changed leaf once instead of walking them
	// sequentially (one object-storage round trip per leaf for large diffs).
	changed := map[string]struct{}{}
	for i := range av {
		if !av[i].loaded {
			changed[av[i].ref.Hash] = struct{}{}
		}
	}
	for i := range bv {
		if !bv[i].loaded {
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
		keys := make([]string, len(hashes))
		for i, h := range hashes {
			keys[i] = "manifests/" + h + ".zst"
		}
		prefetchKeys(ctx, st, keys)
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
