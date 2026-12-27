package repo

import "unsafe"

// scanArena bump-allocates transient scan strings (file paths and directory
// entry names) in fixed-size heap blocks. Returned strings are immutable views
// into those blocks; the Go GC keeps a block alive while any retained string
// points into it, so entries/changes from the scan remain valid after the walk
// finishes without per-string allocations.
type scanArena struct {
	cur       []byte
	blockSize int
}

const defaultScanArenaBlock = 256 << 10

func newScanArena() *scanArena { return &scanArena{blockSize: defaultScanArenaBlock} }

func (a *scanArena) alloc(n int) []byte {
	if a == nil || n > a.blockSize {
		return make([]byte, n)
	}
	if cap(a.cur)-len(a.cur) < n {
		a.cur = make([]byte, 0, a.blockSize)
	}
	start := len(a.cur)
	a.cur = a.cur[:start+n]
	return a.cur[start : start+n : start+n]
}

func (a *scanArena) copyBytes(src []byte) string {
	if len(src) == 0 {
		return ""
	}
	if a == nil {
		return string(src)
	}
	dst := a.alloc(len(src))
	copy(dst, src)
	return unsafe.String(unsafe.SliceData(dst), len(dst))
}

func (a *scanArena) joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	if a == nil {
		return parent + "/" + name
	}
	n := len(parent) + 1 + len(name)
	dst := a.alloc(n)
	copy(dst, parent)
	dst[len(parent)] = '/'
	copy(dst[len(parent)+1:], name)
	return unsafe.String(unsafe.SliceData(dst), n)
}
