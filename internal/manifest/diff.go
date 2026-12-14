package manifest

import (
	"context"
	"fmt"
	"io"
	"sort"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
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

func readAll(r io.Reader) ([]byte, error) { return io.ReadAll(r) }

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

	oldByPath := make(map[string]Entry)
	for i := range av {
		if _, ok := bHashes[av[i].ref.Hash]; ok {
			continue
		}
		entries, err := av[i].load(ctx, st, cipher)
		if err != nil {
			return nil, err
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
		entries, err := bv[i].load(ctx, st, cipher)
		if err != nil {
			return nil, err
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
		if differs(oldE, newE) {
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

func differs(a, b Entry) bool {
	return a.NormalizedKind() != b.NormalizedKind() ||
		a.Mode != b.Mode ||
		a.FileHash != b.FileHash ||
		a.LinkTarget != b.LinkTarget ||
		a.Size != b.Size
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
