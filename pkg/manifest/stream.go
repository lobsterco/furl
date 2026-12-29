package manifest

import (
	"context"
	"sort"
	"strings"
	"sync"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

// EntryStream iterates manifest entries in path order, loading one leaf page at
// a time instead of materializing the whole manifest into a slice or map.
//
// When skipLeaf is non-nil, qualifying leaf pages are skipped during sequential
// iteration. Skipped pages can still be resolved on demand with Lookup, which
// keeps a one-leaf cache, so callers that skip pages for a sparse view can
// still resolve on-disk paths outside the view (collision detection and
// tracked-file override persistence).
type EntryStream struct {
	mu       sync.Mutex
	ctx      context.Context
	st       store.Store
	cipher   *furlcrypto.Cipher
	root     *Manifest
	skipLeaf func(PageRef) bool

	inlineIdx int

	// leafRefs holds the flattened leaf page references of a multi-level tree.
	leafRefs     []PageRef
	leavesLoaded bool
	leavesErr    error
	nextPage     int
	// loadedPageIdx/curLeaf hold the leaf currently being iterated.
	loadedPageIdx int
	curLeaf       []Entry
	curIdx        int
	// lazyPageIdx/lazyLeaf cache the most recent out-of-band Lookup leaf.
	lazyPageIdx int
	lazyLeaf    []Entry

	cur  Entry
	done bool
	err  error
}

// NewEntryStream creates a path-ordered entry iterator for m. The caller must
// treat the returned entries as read-only.
func NewEntryStream(ctx context.Context, st store.Store, m *Manifest, cipher *furlcrypto.Cipher, skipLeaf func(PageRef) bool) *EntryStream {
	return &EntryStream{
		ctx:           ctx,
		st:            st,
		cipher:        cipher,
		root:          m,
		skipLeaf:      skipLeaf,
		loadedPageIdx: -1,
		lazyPageIdx:   -1,
	}
}

// ensureLeafRefs flattens internal pages into ordered leaf refs once. The
// caller holds s.mu.
func (s *EntryStream) ensureLeafRefs() error {
	if s.leavesLoaded || s.leavesErr != nil {
		return s.leavesErr
	}
	if len(s.root.Pages) == 0 {
		s.leavesLoaded = true
		return nil
	}
	leaves, err := LeafRefsSealed(s.ctx, s.st, s.root, s.cipher)
	if err != nil {
		s.leavesErr = err
		return err
	}
	s.leafRefs = leaves
	s.leavesLoaded = true
	return nil
}

// Next advances to the next entry in path order. It returns false at the end of
// the manifest or on error; call Err to distinguish the two.
func (s *EntryStream) Next() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || s.err != nil {
		return false
	}
	if err := s.ctx.Err(); err != nil {
		s.err = err
		s.done = true
		return false
	}
	if len(s.root.Pages) == 0 {
		if s.inlineIdx >= len(s.root.Entries) {
			s.done = true
			return false
		}
		s.cur = s.root.Entries[s.inlineIdx]
		s.inlineIdx++
		return true
	}
	for {
		if s.curIdx < len(s.curLeaf) {
			s.cur = s.curLeaf[s.curIdx]
			s.curIdx++
			return true
		}
		if err := s.ensureLeafRefs(); err != nil {
			s.err = err
			s.done = true
			return false
		}
		if s.nextPage >= len(s.leafRefs) {
			s.done = true
			return false
		}
		idx := s.nextPage
		s.nextPage++
		page := s.leafRefs[idx]
		if s.skipLeaf != nil && s.skipLeaf(page) {
			continue
		}
		if err := s.ctx.Err(); err != nil {
			s.err = err
			s.done = true
			return false
		}
		leaf, err := LoadSealed(s.ctx, s.st, page.Hash, s.cipher)
		if err != nil {
			s.err = err
			s.done = true
			return false
		}
		s.loadedPageIdx = idx
		s.curLeaf = leaf.Entries
		s.curIdx = 0
	}
}

// Entry returns the entry most recently returned by Next.
func (s *EntryStream) Entry() Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// Err returns the first iteration error, if any.
func (s *EntryStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Lookup resolves a single path out of band. It works for paths in skipped leaf
// pages as well as unskipped pages and caches the last lazily loaded leaf.
func (s *EntryStream) Lookup(path string) (Entry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return Entry{}, false, s.err
	}
	if err := s.ctx.Err(); err != nil {
		return Entry{}, false, err
	}
	if len(s.root.Pages) == 0 {
		i := sort.Search(len(s.root.Entries), func(i int) bool { return s.root.Entries[i].Path >= path })
		if i < len(s.root.Entries) && s.root.Entries[i].Path == path {
			return s.root.Entries[i], true, nil
		}
		return Entry{}, false, nil
	}
	idx := s.pageContaining(path)
	if idx < 0 {
		return Entry{}, false, nil
	}
	if err := s.ensureLeafRefs(); err != nil {
		return Entry{}, false, err
	}
	var entries []Entry
	switch idx {
	case s.loadedPageIdx:
		entries = s.curLeaf
	case s.lazyPageIdx:
		entries = s.lazyLeaf
	default:
		leaf, err := LoadSealed(s.ctx, s.st, s.leafRefs[idx].Hash, s.cipher)
		if err != nil {
			return Entry{}, false, err
		}
		s.lazyPageIdx = idx
		s.lazyLeaf = leaf.Entries
		entries = s.lazyLeaf
	}
	i := sort.Search(len(entries), func(i int) bool { return entries[i].Path >= path })
	if i < len(entries) && entries[i].Path == path {
		return entries[i], true, nil
	}
	return Entry{}, false, nil
}

// CouldBeSkipped reports whether path falls in a leaf page that the sequential
// iterator will skip. Callers use it to decide whether Lookup is needed to see
// a parent entry that the sequential stream will not yield.
func (s *EntryStream) CouldBeSkipped(path string) bool {
	if s.skipLeaf == nil || len(s.root.Pages) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLeafRefs(); err != nil {
		return true
	}
	idx := s.pageContaining(path)
	if idx < 0 {
		return false
	}
	return s.skipLeaf(s.leafRefs[idx])
}

func (s *EntryStream) pageContaining(path string) int {
	if s.leavesErr != nil || len(s.root.Pages) == 0 {
		return -1
	}
	if !s.leavesLoaded {
		if err := s.ensureLeafRefs(); err != nil {
			return -1
		}
	}
	idx := sort.Search(len(s.leafRefs), func(i int) bool { return s.leafRefs[i].FirstPath > path }) - 1
	if idx < 0 || idx >= len(s.leafRefs) {
		return -1
	}
	page := s.leafRefs[idx]
	if path < page.FirstPath || path > page.LastPath {
		return -1
	}
	return idx
}

// HasPathPrefixSealed reports whether any manifest entry path begins with
// prefix. It loads only leaf pages whose [FirstPath,LastPath] ranges can
// overlap the prefix and stops at the first match.
func HasPathPrefixSealed(ctx context.Context, st store.Store, m *Manifest, prefix string, cipher *furlcrypto.Cipher) (bool, error) {
	return HasPathPrefixMatchingSealed(ctx, st, m, prefix, cipher, nil)
}

// HasPathPrefixMatchingSealed is HasPathPrefixSealed with an optional path
// predicate. When match is non-nil, a prefix match only counts when
// match(path) reports true (for example, a status path filter). It loads only
// leaf pages that can overlap the prefix range.
func HasPathPrefixMatchingSealed(ctx context.Context, st store.Store, m *Manifest, prefix string, cipher *furlcrypto.Cipher, match func(string) bool) (bool, error) {
	if prefix == "" {
		if match == nil {
			if len(m.Pages) == 0 {
				return len(m.Entries) > 0, nil
			}
			return len(m.Pages) > 0, nil
		}
		if len(m.Pages) == 0 {
			for _, e := range m.Entries {
				if match(e.Path) {
					return true, nil
				}
			}
			return false, nil
		}
		leafRefs, err := LeafRefsSealed(ctx, st, m, cipher)
		if err != nil {
			return false, err
		}
		for _, page := range leafRefs {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			leaf, err := LoadSealed(ctx, st, page.Hash, cipher)
			if err != nil {
				return false, err
			}
			for _, e := range leaf.Entries {
				if match(e.Path) {
					return true, nil
				}
			}
		}
		return false, nil
	}
	if len(m.Pages) == 0 {
		i := sort.Search(len(m.Entries), func(i int) bool { return m.Entries[i].Path >= prefix })
		for ; i < len(m.Entries) && strings.HasPrefix(m.Entries[i].Path, prefix); i++ {
			if match == nil || match(m.Entries[i].Path) {
				return true, nil
			}
		}
		return false, nil
	}
	leafRefs, err := LeafRefsSealed(ctx, st, m, cipher)
	if err != nil {
		return false, err
	}
	upper := prefix + "\xff"
	idx := sort.Search(len(leafRefs), func(i int) bool { return leafRefs[i].LastPath >= prefix })
	matchRefs := leafRefs[idx:]
	end := 0
	for _, p := range matchRefs {
		if p.FirstPath > upper {
			break
		}
		end++
	}
	matchRefs = matchRefs[:end]
	if len(matchRefs) > 1 {
		keys := make([]string, len(matchRefs))
		for i, p := range matchRefs {
			keys[i] = "manifests/" + p.Hash + ".zst"
		}
		prefetchKeys(ctx, st, keys)
	}
	for _, page := range matchRefs {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		leaf, err := LoadSealed(ctx, st, page.Hash, cipher)
		if err != nil {
			return false, err
		}
		i := sort.Search(len(leaf.Entries), func(i int) bool { return leaf.Entries[i].Path >= prefix })
		for ; i < len(leaf.Entries) && strings.HasPrefix(leaf.Entries[i].Path, prefix); i++ {
			if match == nil || match(leaf.Entries[i].Path) {
				return true, nil
			}
		}
	}
	return false, nil
}
