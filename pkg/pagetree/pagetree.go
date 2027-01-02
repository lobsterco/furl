// Package pagetree implements the generic ordered, content-addressed page tree
// shared by metadata accelerators (commit graph, directory listings,
// file-content chunk lists, chunk locations).
//
// A tree is a sequence of immutable pages:
//   - leaf pages hold sorted {key, value} records;
//   - internal pages hold sorted {first_key, last_key, child_hash} child refs.
//
// Pages are canonical little-endian binary with an explicit magic/version and
// are addressed by BLAKE3-256 of their encoded bytes. Leaf/internal page sizes
// are bounded; split boundaries are content-defined from key hashes so
// unchanged regions keep identical page bytes (and therefore identical page
// hashes) across rebuilds. Trees are height-adaptive (2-3 levels typical) and
// never store sibling page pointers, so rewrites never cascade.
//
// Storage (history packs, zstd, sealing, root descriptors, caching) belongs to
// callers; this package only encodes, decodes, builds and walks pages.
package pagetree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"github.com/zeebo/blake3"
)

const (
	// Magic identifies an encoded page.
	Magic = "FURLPTRE"
	// Version is the page encoding version.
	Version = 1
	// KindLeaf and KindInternal identify page kinds.
	KindLeaf     uint8 = 0
	KindInternal uint8 = 1

	// Hard bounds for decoder hygiene.
	maxRecordCount = 1 << 20
	maxKeyBytes    = 1 << 20
	maxValueBytes  = 256 << 20
	maxPageBytes   = 320 << 20

	headerSize        = 20 // magic(8)+version(4)+kind(1)+flags(1)+reserved(2)+count(4)
	minLeafRecord     = 8  // u32 keyLen + u32 valueLen
	minInternalRecord = 40 // u32 firstLen + u32 lastLen + 32-byte hash
)

// ErrCorruptPage wraps all structural page decoding errors.
var ErrCorruptPage = errors.New("pagetree: corrupt page")

// LeafRecord is one sorted key/value record in a leaf page.
type LeafRecord struct {
	Key   []byte
	Value []byte
}

// ChildRef is one child entry in an internal page.
type ChildRef struct {
	FirstKey []byte
	LastKey  []byte
	Hash     [32]byte
}

// Page is a decoded leaf or internal page.
type Page struct {
	Kind     uint8
	Leaves   []LeafRecord
	Children []ChildRef
}

// PageBlob is an encoded, content-addressed page ready to persist.
type PageBlob struct {
	Hash [32]byte
	Kind uint8
	Data []byte
}

// Built is a freshly built tree. Pages holds unique encoded pages (root
// included); Root is the hash of the single top page.
type Built struct {
	Root   [32]byte
	Height int
	Pages  []PageBlob
}

// Options controls page splitting. Zero fields use defaults.
type Options struct {
	// LeafMinBytes is the minimum page size before a content-defined split may
	// happen. LeafMaxBytes forces a split; a single record larger than the max
	// still occupies its own page.
	LeafMinBytes int
	LeafMaxBytes int
	// SplitMask is applied to key-hash low bits: a split is allowed once Min is
	// reached when hash&SplitMask == 0. Larger mask = smaller average pages.
	SplitMask uint64
	// InternalMaxBytes bounds internal page bytes (soft minimum is half).
	InternalMaxBytes int
}

// DefaultOptions returns the standard page sizing shared by accelerators.
func DefaultOptions() Options {
	return Options{
		LeafMinBytes:     12 << 10,
		LeafMaxBytes:     24 << 10,
		SplitMask:        7,
		InternalMaxBytes: 16 << 10,
	}
}

func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.LeafMinBytes <= 0 {
		o.LeafMinBytes = d.LeafMinBytes
	}
	if o.LeafMaxBytes <= 0 {
		o.LeafMaxBytes = d.LeafMaxBytes
	}
	if o.LeafMaxBytes < o.LeafMinBytes {
		o.LeafMaxBytes = o.LeafMinBytes
	}
	if o.SplitMask == 0 {
		o.SplitMask = d.SplitMask
	}
	if o.InternalMaxBytes <= 0 {
		o.InternalMaxBytes = d.InternalMaxBytes
	}
	return o
}

// HashPage returns the content address of encoded page bytes.
func HashPage(data []byte) [32]byte { return blake3.Sum256(data) }

// EncodePage encodes a page deterministically.
func EncodePage(p *Page) ([]byte, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: nil page", ErrCorruptPage)
	}
	switch p.Kind {
	case KindLeaf:
		if len(p.Children) > 0 {
			return nil, fmt.Errorf("%w: leaf page has children", ErrCorruptPage)
		}
		if len(p.Leaves) > maxRecordCount {
			return nil, fmt.Errorf("%w: too many leaf records", ErrCorruptPage)
		}
		for i := range p.Leaves {
			r := &p.Leaves[i]
			if len(r.Key) == 0 || len(r.Key) > maxKeyBytes {
				return nil, fmt.Errorf("%w: invalid leaf key length %d", ErrCorruptPage, len(r.Key))
			}
			if len(r.Value) > maxValueBytes {
				return nil, fmt.Errorf("%w: leaf value too large", ErrCorruptPage)
			}
			if i > 0 && bytes.Compare(p.Leaves[i-1].Key, r.Key) >= 0 {
				return nil, fmt.Errorf("%w: leaf keys not strictly sorted", ErrCorruptPage)
			}
		}
		buf := make([]byte, headerSize, headerSize+len(p.Leaves)*64)
		putHeader(buf, KindLeaf, len(p.Leaves))
		for i := range p.Leaves {
			r := &p.Leaves[i]
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(r.Key)))
			buf = append(buf, r.Key...)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(r.Value)))
			buf = append(buf, r.Value...)
		}
		return buf, nil
	case KindInternal:
		if len(p.Leaves) > 0 {
			return nil, fmt.Errorf("%w: internal page has leaves", ErrCorruptPage)
		}
		if len(p.Children) > maxRecordCount {
			return nil, fmt.Errorf("%w: too many internal children", ErrCorruptPage)
		}
		for i := range p.Children {
			c := &p.Children[i]
			if len(c.FirstKey) == 0 || len(c.LastKey) == 0 || len(c.FirstKey) > maxKeyBytes || len(c.LastKey) > maxKeyBytes {
				return nil, fmt.Errorf("%w: invalid child key range", ErrCorruptPage)
			}
			if bytes.Compare(c.FirstKey, c.LastKey) > 0 {
				return nil, fmt.Errorf("%w: child first key after last key", ErrCorruptPage)
			}
			if i > 0 && bytes.Compare(p.Children[i-1].LastKey, c.FirstKey) >= 0 {
				return nil, fmt.Errorf("%w: child ranges not strictly ordered", ErrCorruptPage)
			}
		}
		buf := make([]byte, headerSize, headerSize+len(p.Children)*64)
		putHeader(buf, KindInternal, len(p.Children))
		for i := range p.Children {
			c := &p.Children[i]
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(c.FirstKey)))
			buf = append(buf, c.FirstKey...)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(c.LastKey)))
			buf = append(buf, c.LastKey...)
			buf = append(buf, c.Hash[:]...)
		}
		return buf, nil
	default:
		return nil, fmt.Errorf("%w: unknown page kind %d", ErrCorruptPage, p.Kind)
	}
}

func putHeader(buf []byte, kind uint8, count int) {
	copy(buf[0:8], Magic)
	binary.LittleEndian.PutUint32(buf[8:12], Version)
	buf[12] = kind
	buf[13] = 0 // flags
	buf[14], buf[15] = 0, 0
	binary.LittleEndian.PutUint32(buf[16:20], uint32(count))
}

// DecodePage decodes a page, copying keys and values into owned slices so the
// result does not alias the input buffer.
func DecodePage(data []byte) (*Page, error) {
	if len(data) < headerSize {
		return nil, fmt.Errorf("%w: page too small", ErrCorruptPage)
	}
	if len(data) > maxPageBytes {
		return nil, fmt.Errorf("%w: page too large", ErrCorruptPage)
	}
	if string(data[:8]) != Magic {
		return nil, fmt.Errorf("%w: bad page magic", ErrCorruptPage)
	}
	if v := binary.LittleEndian.Uint32(data[8:12]); v != Version {
		return nil, fmt.Errorf("%w: unsupported page version %d", ErrCorruptPage, v)
	}
	kind := data[12]
	if data[13] != 0 || data[14] != 0 || data[15] != 0 {
		return nil, fmt.Errorf("%w: page flags/reserved set", ErrCorruptPage)
	}
	count := int(binary.LittleEndian.Uint32(data[16:20]))
	if count > maxRecordCount {
		return nil, fmt.Errorf("%w: page record count %d too large", ErrCorruptPage, count)
	}
	body := data[headerSize:]
	minRecord := minLeafRecord
	if kind == KindInternal {
		minRecord = minInternalRecord
	} else if kind != KindLeaf {
		return nil, fmt.Errorf("%w: unknown page kind %d", ErrCorruptPage, kind)
	}
	if count > len(body)/minRecord {
		return nil, fmt.Errorf("%w: page record count exceeds payload", ErrCorruptPage)
	}
	p := &Page{Kind: kind}
	pos := 0
	readBytes := func() ([]byte, bool) {
		if len(body)-pos < 4 {
			return nil, false
		}
		n := int(binary.LittleEndian.Uint32(body[pos : pos+4]))
		pos += 4
		if n < 0 || n > len(body)-pos {
			return nil, false
		}
		b := append([]byte(nil), body[pos:pos+n]...)
		pos += n
		return b, true
	}
	if kind == KindLeaf {
		p.Leaves = make([]LeafRecord, count)
		for i := range p.Leaves {
			k, ok := readBytes()
			if !ok || len(k) == 0 || len(k) > maxKeyBytes {
				return nil, fmt.Errorf("%w: invalid leaf key", ErrCorruptPage)
			}
			if i > 0 && bytes.Compare(p.Leaves[i-1].Key, k) >= 0 {
				return nil, fmt.Errorf("%w: leaf keys not strictly sorted", ErrCorruptPage)
			}
			v, ok := readBytes()
			if !ok || len(v) > maxValueBytes {
				return nil, fmt.Errorf("%w: invalid leaf value", ErrCorruptPage)
			}
			p.Leaves[i] = LeafRecord{Key: k, Value: v}
		}
	} else {
		p.Children = make([]ChildRef, count)
		for i := range p.Children {
			fk, ok := readBytes()
			if !ok || len(fk) == 0 || len(fk) > maxKeyBytes {
				return nil, fmt.Errorf("%w: invalid child first key", ErrCorruptPage)
			}
			lk, ok := readBytes()
			if !ok || len(lk) == 0 || len(lk) > maxKeyBytes || bytes.Compare(fk, lk) > 0 {
				return nil, fmt.Errorf("%w: invalid child last key", ErrCorruptPage)
			}
			if i > 0 && bytes.Compare(p.Children[i-1].LastKey, fk) >= 0 {
				return nil, fmt.Errorf("%w: child ranges not strictly ordered", ErrCorruptPage)
			}
			if len(body)-pos < 32 {
				return nil, fmt.Errorf("%w: truncated child hash", ErrCorruptPage)
			}
			var h [32]byte
			copy(h[:], body[pos:pos+32])
			pos += 32
			p.Children[i] = ChildRef{FirstKey: fk, LastKey: lk, Hash: h}
		}
	}
	if pos != len(body) {
		return nil, fmt.Errorf("%w: trailing page bytes (%d)", ErrCorruptPage, len(body)-pos)
	}
	return p, nil
}

func keyHash64(key []byte) uint64 {
	sum := blake3.Sum256(key)
	return binary.LittleEndian.Uint64(sum[:8])
}

func encodeAndHash(p *Page) (PageBlob, error) {
	data, err := EncodePage(p)
	if err != nil {
		return PageBlob{}, err
	}
	return PageBlob{Hash: HashPage(data), Kind: p.Kind, Data: data}, nil
}

// Build constructs an immutable page tree from strictly sorted unique leaf
// records. It returns the root hash, height, and all unique encoded pages.
func Build(records []LeafRecord, opts Options) (*Built, error) {
	opts = opts.withDefaults()
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: empty tree", ErrCorruptPage)
	}
	for i := range records {
		r := &records[i]
		if len(r.Key) == 0 || len(r.Key) > maxKeyBytes {
			return nil, fmt.Errorf("%w: invalid record key length %d", ErrCorruptPage, len(r.Key))
		}
		if len(r.Value) > maxValueBytes {
			return nil, fmt.Errorf("%w: record value too large", ErrCorruptPage)
		}
		if i > 0 && bytes.Compare(records[i-1].Key, r.Key) >= 0 {
			return nil, fmt.Errorf("%w: records not strictly sorted", ErrCorruptPage)
		}
	}
	built := &Built{}
	seen := map[[32]byte]struct{}{}
	addPage := func(p *Page) (PageBlob, error) {
		blob, err := encodeAndHash(p)
		if err != nil {
			return PageBlob{}, err
		}
		if _, dup := seen[blob.Hash]; !dup {
			seen[blob.Hash] = struct{}{}
			built.Pages = append(built.Pages, blob)
		}
		return blob, nil
	}
	// Leaf level: content-defined splitting by key hash so unchanged regions
	// keep identical page bytes across rebuilds/insertions.
	type rangeItem struct {
		first, last []byte
		size        int
	}
	items := make([]rangeItem, len(records))
	for i := range records {
		items[i] = rangeItem{first: records[i].Key, last: records[i].Key, size: 8 + len(records[i].Key) + len(records[i].Value)}
	}
	var children []ChildRef
	var height int
	type group struct{ start, end int }
	var gs []group
	{
		start := 0
		bytesIn := 0
		for i := 0; i < len(items); i++ {
			it := items[i]
			if i > start && bytesIn+it.size > opts.LeafMaxBytes {
				gs = append(gs, group{start, i})
				start = i
				bytesIn = 0
			}
			bytesIn += it.size
			if bytesIn >= opts.LeafMinBytes && keyHash64(it.first)&opts.SplitMask == 0 {
				gs = append(gs, group{start, i + 1})
				start = i + 1
				bytesIn = 0
			}
		}
		if start < len(records) {
			gs = append(gs, group{start, len(records)})
		}
	}
	for _, g := range gs {
		p := &Page{Kind: KindLeaf, Leaves: records[g.start:g.end]}
		blob, err := addPage(p)
		if err != nil {
			return nil, err
		}
		children = append(children, ChildRef{
			FirstKey: append([]byte(nil), records[g.start].Key...),
			LastKey:  append([]byte(nil), records[g.end-1].Key...),
			Hash:     blob.Hash,
		})
	}
	height = 1
	// Build internal levels until one root page remains.
	for len(children) > 1 {
		type parentGroup struct{ start, end int }
		childItems := make([]rangeItem, len(children))
		for i := range children {
			c := &children[i]
			childItems[i] = rangeItem{first: c.FirstKey, last: c.LastKey, size: 8 + len(c.FirstKey) + len(c.LastKey) + 32}
		}
		var pgs []parentGroup
		start := 0
		bytesIn := 0
		minBytes := opts.InternalMaxBytes / 2
		if minBytes < 1 {
			minBytes = 1
		}
		for i := 0; i < len(children); i++ {
			it := childItems[i]
			if i > start && bytesIn+it.size > opts.InternalMaxBytes {
				pgs = append(pgs, parentGroup{start, i})
				start = i
				bytesIn = 0
			}
			bytesIn += it.size
			if bytesIn >= minBytes && keyHash64(it.first)&opts.SplitMask == 0 {
				pgs = append(pgs, parentGroup{start, i + 1})
				start = i + 1
				bytesIn = 0
			}
		}
		if start < len(children) {
			pgs = append(pgs, parentGroup{start, len(children)})
		}
		next := make([]ChildRef, 0, len(pgs))
		for _, g := range pgs {
			p := &Page{Kind: KindInternal, Children: children[g.start:g.end]}
			blob, err := addPage(p)
			if err != nil {
				return nil, err
			}
			next = append(next, ChildRef{
				FirstKey: append([]byte(nil), children[g.start].FirstKey...),
				LastKey:  append([]byte(nil), children[g.end-1].LastKey...),
				Hash:     blob.Hash,
			})
		}
		children = next
		height++
		if height > 64 {
			return nil, fmt.Errorf("%w: tree too tall", ErrCorruptPage)
		}
	}
	built.Root = children[0].Hash
	built.Height = height
	return built, nil
}

// GetPage fetches and returns encoded page bytes for a page hash.
type GetPage func(hash [32]byte) ([]byte, error)

// Lookup returns the value for key, if present.
func Lookup(get GetPage, root [32]byte, key []byte) ([]byte, bool, error) {
	h := root
	for depth := 0; depth < 64; depth++ {
		data, err := get(h)
		if err != nil {
			return nil, false, err
		}
		p, err := DecodePage(data)
		if err != nil {
			return nil, false, err
		}
		if p.Kind == KindLeaf {
			i := sort.Search(len(p.Leaves), func(i int) bool { return bytes.Compare(p.Leaves[i].Key, key) >= 0 })
			if i < len(p.Leaves) && bytes.Equal(p.Leaves[i].Key, key) {
				return p.Leaves[i].Value, true, nil
			}
			return nil, false, nil
		}
		i := sort.Search(len(p.Children), func(i int) bool { return bytes.Compare(p.Children[i].FirstKey, key) > 0 }) - 1
		if i < 0 || i >= len(p.Children) || bytes.Compare(key, p.Children[i].LastKey) > 0 {
			return nil, false, nil
		}
		h = p.Children[i].Hash
	}
	return nil, false, fmt.Errorf("%w: lookup depth exceeded", ErrCorruptPage)
}

// WalkPrefix visits all records whose key starts with prefix in key order.
// Returning a non-nil error from fn stops the walk.
func WalkPrefix(get GetPage, root [32]byte, prefix []byte, fn func(key, value []byte) error) error {
	end := prefixEnd(prefix)
	return walkRange(get, root, prefix, end, fn)
}

// Walks all records with start <= key < end (nil bounds are open).
func WalkRange(get GetPage, root [32]byte, start, end []byte, fn func(key, value []byte) error) error {
	return walkRange(get, root, start, end, fn)
}

func walkRange(get GetPage, root [32]byte, start, end []byte, fn func(key, value []byte) error) error {
	var walk func(h [32]byte, depth int) error
	walk = func(h [32]byte, depth int) error {
		if depth > 64 {
			return fmt.Errorf("%w: walk depth exceeded", ErrCorruptPage)
		}
		data, err := get(h)
		if err != nil {
			return err
		}
		p, err := DecodePage(data)
		if err != nil {
			return err
		}
		if p.Kind == KindLeaf {
			i := 0
			if start != nil {
				i = sort.Search(len(p.Leaves), func(i int) bool { return bytes.Compare(p.Leaves[i].Key, start) >= 0 })
			}
			for ; i < len(p.Leaves); i++ {
				k := p.Leaves[i].Key
				if end != nil && bytes.Compare(k, end) >= 0 {
					return nil
				}
				if err := fn(k, p.Leaves[i].Value); err != nil {
					return err
				}
			}
			return nil
		}
		for i := range p.Children {
			c := &p.Children[i]
			if end != nil && bytes.Compare(c.FirstKey, end) >= 0 {
				break
			}
			if start != nil && bytes.Compare(c.LastKey, start) < 0 {
				continue
			}
			if err := walk(c.Hash, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, 0)
}

// prefixEnd returns the smallest key greater than all keys with prefix, or nil
// if prefix is all 0xff / empty (meaning unbounded).
func prefixEnd(prefix []byte) []byte {
	if len(prefix) == 0 {
		return nil
	}
	out := append([]byte(nil), prefix...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i] != 0xff {
			out[i]++
			return out[:i+1]
		}
	}
	return nil
}
