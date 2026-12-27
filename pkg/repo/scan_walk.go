package repo

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lobsterco/furl/internal/glob"
	"github.com/lobsterco/furl/pkg/manifest"
)

// scanFSEntry is one working-tree file (or symlink) yielded in byte-wise path
// order by scanWalker.
type scanFSEntry struct {
	rel     string
	dirAbs  string
	name    string
	de      scanDirEntry
	ignored bool
}

type scanWalkOptions struct {
	rootDir           string
	rootScope         *manifest.IgnoreScope
	pruneToFilters    bool
	matchesFilter     func(string) bool
	filterAllowsDir   func(string) bool
	parentContainsDir func(string) (bool, error)
}

type scanWalkFrame struct {
	rel     string
	abs     string
	scope   *manifest.IgnoreScope
	entries []scanDirEntry
	idx     int
}

// scanWalker performs a recursive depth-first walk that yields files in
// byte-wise sorted repo-relative path order. Directories are ordered as
// "name/" (Git's tree path comparator), so descending a directory at its sorted
// position yields the same global order as sorting all file paths.
type scanWalker struct {
	ctx         context.Context
	opts        scanWalkOptions
	stack       []scanWalkFrame
	arena       *scanArena
	rootStarted bool
	done        bool
	err         error
}

func newScanWalker(ctx context.Context, opts scanWalkOptions) *scanWalker {
	return &scanWalker{ctx: ctx, opts: opts, arena: newScanArena()}
}

func (w *scanWalker) Err() error { return w.err }

func (w *scanWalker) fail(err error) (scanFSEntry, bool) {
	if w.err == nil {
		w.err = err
	}
	w.done = true
	return scanFSEntry{}, false
}

// scanEntryLess compares two directory entries with directory names ordered
// as if they had a trailing slash. This matches byte-wise ordering of full
// repo-relative paths for a depth-first walk.
func scanEntryLess(a, b *scanDirEntry) bool {
	alen := len(a.name)
	if a.isDir {
		alen++
	}
	blen := len(b.name)
	if b.isDir {
		blen++
	}
	n := alen
	if blen < n {
		n = blen
	}
	for i := 0; i < n; i++ {
		var ca, cb byte
		if i < len(a.name) {
			ca = a.name[i]
		} else {
			ca = '/'
		}
		if i < len(b.name) {
			cb = b.name[i]
		} else {
			cb = '/'
		}
		if ca != cb {
			return ca < cb
		}
	}
	return alen < blen
}

func (w *scanWalker) loadFrame(rel, abs string, parentScope *manifest.IgnoreScope, isRoot bool) (scanWalkFrame, error) {
	entries, err := readScanDirArena(abs, w.arena)
	if err != nil {
		return scanWalkFrame{}, err
	}
	scope := parentScope
	if !isRoot {
		hasGit, hasFurl := false, false
		for i := range entries {
			switch entries[i].name {
			case ".gitignore":
				hasGit = true
			case ".furlignore":
				hasFurl = true
			}
		}
		if hasGit || hasFurl {
			nextScope, derr := scope.Descend(rel, abs, hasGit, hasFurl)
			if derr != nil {
				return scanWalkFrame{}, derr
			}
			scope = nextScope
		}
	}
	slices.SortFunc(entries, func(a, b scanDirEntry) int {
		if scanEntryLess(&a, &b) {
			return -1
		}
		if scanEntryLess(&b, &a) {
			return 1
		}
		return 0
	})
	return scanWalkFrame{rel: rel, abs: abs, scope: scope, entries: entries}, nil
}

// Next returns the next working-tree file in sorted path order.
func (w *scanWalker) Next() (scanFSEntry, bool) {
	if w.done || w.err != nil {
		return scanFSEntry{}, false
	}
	for {
		if err := w.ctx.Err(); err != nil {
			return w.fail(err)
		}
		if !w.rootStarted {
			w.rootStarted = true
			frame, err := w.loadFrame("", w.opts.rootDir, w.opts.rootScope, true)
			if err != nil {
				return w.fail(err)
			}
			w.stack = append(w.stack, frame)
		}
		if len(w.stack) == 0 {
			w.done = true
			return scanFSEntry{}, false
		}
		top := &w.stack[len(w.stack)-1]
		if top.idx >= len(top.entries) {
			w.stack = w.stack[:len(w.stack)-1]
			continue
		}
		de := top.entries[top.idx]
		top.idx++
		name := de.name
		rel := name
		if top.rel != "" {
			rel = w.arena.joinPath(top.rel, name)
		}
		if de.isDir {
			switch rel {
			case ".git", ".furl/cache", ".furl/local-store", ".furl/state", ".furl/work", ".furl/merge", ".furl/locks":
				continue
			}
			if w.opts.pruneToFilters && !w.opts.filterAllowsDir(rel) {
				continue
			}
			if top.scope.MayPrune(rel) {
				tracked := false
				if w.opts.parentContainsDir != nil {
					var err error
					tracked, err = w.opts.parentContainsDir(rel)
					if err != nil {
						return w.fail(err)
					}
				}
				if !tracked {
					continue
				}
			}
			abs := filepath.Join(top.abs, name)
			child, err := w.loadFrame(rel, abs, top.scope, false)
			if err != nil {
				return w.fail(err)
			}
			w.stack = append(w.stack, child)
			continue
		}
		if !w.opts.matchesFilter(rel) {
			continue
		}
		return scanFSEntry{
			rel:     rel,
			dirAbs:  top.abs,
			name:    name,
			de:      de,
			ignored: top.scope.MatchFile(rel),
		}, true
	}
}

// filterPathsMayMatchRange conservatively reports whether any path in
// [first,last] can match one of the path filter arguments.
func filterPathsMayMatchRange(filterPaths []string, first, last string) bool {
	for _, fp := range filterPaths {
		if filterPathMayMatchRange(fp, first, last) {
			return true
		}
	}
	return false
}

func filterPathMayMatchRange(arg, first, last string) bool {
	if first > last {
		return true
	}
	if arg == "" {
		return first <= "" && "" <= last
	}
	if first <= arg && arg <= last {
		return true
	}
	trimmed := strings.TrimSuffix(arg, "/")
	if trimmed != "" && glob.RangeIntersectsPrefix(first, last, trimmed+"/") {
		return true
	}
	if strings.ContainsAny(arg, "*?") {
		if glob.RangeIntersectsPrefix(first, last, glob.LiteralPrefix(arg)) {
			return true
		}
	}
	return false
}
