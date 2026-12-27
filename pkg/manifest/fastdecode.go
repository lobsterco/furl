package manifest

import (
	"math"
	"unicode/utf8"
	"unsafe"
)

// manifestStringArena bump-allocates []string blocks for decoded chunk lists so
// fast manifest decoding does not allocate one slice per entry.
type manifestStringArena struct {
	block     []string
	blockSize int
}

const manifestChunkArenaBlock = 1024

func (a *manifestStringArena) alloc(n int) []string {
	if n == 0 {
		return []string{}
	}
	if a.blockSize == 0 {
		a.blockSize = manifestChunkArenaBlock
	}
	if n > a.blockSize {
		return make([]string, n)
	}
	if cap(a.block)-len(a.block) < n {
		a.block = make([]string, 0, a.blockSize)
	}
	start := len(a.block)
	a.block = a.block[:start+n]
	return a.block[start : start+n : start+n]
}

func manifestBytesString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// manifestJSONParser decodes the canonical JSON manifest format without
// encoding/json reflection/string allocations. Strings are returned as views
// into data. Anything outside the canonical fast subset (escaped strings,
// unknown/duplicate fields, non-integer numbers, malformed syntax) returns
// ok=false so Decode falls back to encoding/json for exact semantics/errors.
type manifestJSONParser struct {
	data   []byte
	pos    int
	chunks manifestStringArena
}

func decodeManifestFast(data []byte) (*Manifest, bool) {
	p := &manifestJSONParser{data: data}
	m, ok := p.parseManifest()
	if !ok {
		return nil, false
	}
	return m, true
}

func (p *manifestJSONParser) skipWS() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *manifestJSONParser) consume(c byte) bool {
	p.skipWS()
	if p.pos < len(p.data) && p.data[p.pos] == c {
		p.pos++
		return true
	}
	return false
}

func (p *manifestJSONParser) consumeNull() bool {
	p.skipWS()
	d := p.data
	if p.pos+4 <= len(d) && d[p.pos] == 'n' && d[p.pos+1] == 'u' && d[p.pos+2] == 'l' && d[p.pos+3] == 'l' {
		p.pos += 4
		return true
	}
	return false
}

func (p *manifestJSONParser) parseString() (string, bool) {
	p.skipWS()
	d := p.data
	if p.pos >= len(d) || d[p.pos] != '"' {
		return "", false
	}
	p.pos++
	start := p.pos
	for p.pos < len(d) {
		c := d[p.pos]
		if c == '"' {
			if !utf8.Valid(d[start:p.pos]) {
				return "", false
			}
			s := manifestBytesString(d[start:p.pos])
			p.pos++
			return s, true
		}
		if c == '\\' || c < 0x20 {
			return "", false
		}
		p.pos++
	}
	return "", false
}

func (p *manifestJSONParser) parseNullableString() (string, bool) {
	if p.consumeNull() {
		return "", true
	}
	return p.parseString()
}

func (p *manifestJSONParser) parseInt() (int64, bool) {
	p.skipWS()
	d := p.data
	neg := false
	if p.pos < len(d) && d[p.pos] == '-' {
		neg = true
		p.pos++
	}
	start := p.pos
	var v uint64
	for p.pos < len(d) {
		c := d[p.pos]
		if c < '0' || c > '9' {
			break
		}
		if p.pos == start && c == '0' && p.pos+1 < len(d) && d[p.pos+1] >= '0' && d[p.pos+1] <= '9' {
			// JSON forbids leading zeros (e.g. 007).
			return 0, false
		}
		if v > (math.MaxUint64-9)/10 {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
		p.pos++
	}
	if p.pos == start {
		return 0, false
	}
	if neg {
		if v > 1<<63 {
			return 0, false
		}
		if v == 1<<63 {
			return math.MinInt64, true
		}
		return -int64(v), true
	}
	if v > math.MaxInt64 {
		return 0, false
	}
	return int64(v), true
}

func (p *manifestJSONParser) parseNullableInt() (int64, bool) {
	if p.consumeNull() {
		return 0, true
	}
	return p.parseInt()
}

func (p *manifestJSONParser) parseUint32() (uint32, bool) {
	if p.consumeNull() {
		return 0, true
	}
	p.skipWS()
	// encoding/json rejects any sign on unsigned fields, including -0.
	if p.pos < len(p.data) && (p.data[p.pos] == '-' || p.data[p.pos] == '+') {
		return 0, false
	}
	v, ok := p.parseInt()
	if !ok || v < 0 || v > math.MaxUint32 {
		return 0, false
	}
	return uint32(v), true
}

// countArray counts the elements of the top-level JSON array at p.pos without
// allocating, so callers can size slices exactly. It returns ok=false on
// escapes (unsupported by the fast path) and malformed structure.
func (p *manifestJSONParser) countArray() (int, bool) {
	p.skipWS()
	d := p.data
	if p.pos >= len(d) || d[p.pos] != '[' {
		return 0, false
	}
	pos := p.pos + 1
	depth := 0
	inStr := false
	hasToken := false
	commas := 0
	for pos < len(d) {
		c := d[pos]
		if inStr {
			if c == '\\' {
				return 0, false
			}
			if c == '"' {
				inStr = false
			}
			pos++
			continue
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			pos++
		case '"':
			inStr = true
			hasToken = true
			pos++
		case '{', '[':
			depth++
			hasToken = true
			pos++
		case '}', ']':
			if depth == 0 {
				if c != ']' {
					return 0, false
				}
				if !hasToken {
					return 0, true
				}
				return commas + 1, true
			}
			depth--
			pos++
		case ',':
			if depth == 0 {
				commas++
			}
			pos++
		default:
			if c == ':' || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' ||
				(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				hasToken = true
				pos++
				continue
			}
			return 0, false
		}
	}
	return 0, false
}

func (p *manifestJSONParser) parseStringArray() ([]string, bool) {
	count, ok := p.countArray()
	if !ok {
		return nil, false
	}
	if count == 0 {
		if !p.consume('[') || !p.consume(']') {
			return nil, false
		}
		return []string{}, true
	}
	if !p.consume('[') {
		return nil, false
	}
	out := p.chunks.alloc(count)
	for i := 0; i < count; i++ {
		s, ok := p.parseString()
		if !ok {
			return nil, false
		}
		out[i] = s
		if i == count-1 {
			if !p.consume(']') {
				return nil, false
			}
		} else if !p.consume(',') {
			return nil, false
		}
	}
	return out, true
}

func (p *manifestJSONParser) parseEntry() (Entry, bool) {
	if !p.consume('{') {
		return Entry{}, false
	}
	var e Entry
	var seen uint8
	if p.consume('}') {
		return e, true
	}
	for {
		key, ok := p.parseString()
		if !ok || !p.consume(':') {
			return Entry{}, false
		}
		var bit uint8
		switch key {
		case "path":
			bit = 1 << 0
			v, ok := p.parseNullableString()
			if !ok {
				return Entry{}, false
			}
			e.Path = v
		case "kind":
			bit = 1 << 1
			v, ok := p.parseNullableString()
			if !ok {
				return Entry{}, false
			}
			e.Kind = v
		case "mode":
			bit = 1 << 2
			v, ok := p.parseUint32()
			if !ok {
				return Entry{}, false
			}
			e.Mode = v
		case "size":
			bit = 1 << 3
			v, ok := p.parseNullableInt()
			if !ok {
				return Entry{}, false
			}
			e.Size = v
		case "file_hash":
			bit = 1 << 4
			v, ok := p.parseNullableString()
			if !ok {
				return Entry{}, false
			}
			e.FileHash = v
		case "chunks":
			bit = 1 << 5
			if p.consumeNull() {
				e.Chunks = nil
			} else {
				v, ok := p.parseStringArray()
				if !ok {
					return Entry{}, false
				}
				e.Chunks = v
			}
		case "link_target":
			bit = 1 << 6
			v, ok := p.parseNullableString()
			if !ok {
				return Entry{}, false
			}
			e.LinkTarget = v
		default:
			return Entry{}, false
		}
		if seen&bit != 0 {
			return Entry{}, false
		}
		seen |= bit
		if p.consume(',') {
			continue
		}
		if p.consume('}') {
			return e, true
		}
		return Entry{}, false
	}
}

func (p *manifestJSONParser) parseEntries() ([]Entry, bool) {
	count, ok := p.countArray()
	if !ok {
		return nil, false
	}
	if count == 0 {
		if !p.consume('[') || !p.consume(']') {
			return nil, false
		}
		return []Entry{}, true
	}
	if !p.consume('[') {
		return nil, false
	}
	out := make([]Entry, count)
	for i := 0; i < count; i++ {
		e, ok := p.parseEntry()
		if !ok {
			return nil, false
		}
		out[i] = e
		if i == count-1 {
			if !p.consume(']') {
				return nil, false
			}
		} else if !p.consume(',') {
			return nil, false
		}
	}
	return out, true
}

func (p *manifestJSONParser) parsePage() (PageRef, bool) {
	if !p.consume('{') {
		return PageRef{}, false
	}
	var pg PageRef
	var seen uint8
	if p.consume('}') {
		return pg, true
	}
	for {
		key, ok := p.parseString()
		if !ok || !p.consume(':') {
			return PageRef{}, false
		}
		var bit uint8
		switch key {
		case "first_path":
			bit = 1 << 0
			v, ok := p.parseNullableString()
			if !ok {
				return PageRef{}, false
			}
			pg.FirstPath = v
		case "last_path":
			bit = 1 << 1
			v, ok := p.parseNullableString()
			if !ok {
				return PageRef{}, false
			}
			pg.LastPath = v
		case "hash":
			bit = 1 << 2
			v, ok := p.parseNullableString()
			if !ok {
				return PageRef{}, false
			}
			pg.Hash = v
		case "file_count":
			bit = 1 << 3
			v, ok := p.parseNullableInt()
			if !ok {
				return PageRef{}, false
			}
			pg.FileCount = int(v)
		case "total_bytes":
			bit = 1 << 4
			v, ok := p.parseNullableInt()
			if !ok {
				return PageRef{}, false
			}
			pg.TotalBytes = v
		default:
			return PageRef{}, false
		}
		if seen&bit != 0 {
			return PageRef{}, false
		}
		seen |= bit
		if p.consume(',') {
			continue
		}
		if p.consume('}') {
			return pg, true
		}
		return PageRef{}, false
	}
}

func (p *manifestJSONParser) parsePages() ([]PageRef, bool) {
	count, ok := p.countArray()
	if !ok {
		return nil, false
	}
	if count == 0 {
		if !p.consume('[') || !p.consume(']') {
			return nil, false
		}
		return []PageRef{}, true
	}
	if !p.consume('[') {
		return nil, false
	}
	out := make([]PageRef, count)
	for i := 0; i < count; i++ {
		pg, ok := p.parsePage()
		if !ok {
			return nil, false
		}
		out[i] = pg
		if i == count-1 {
			if !p.consume(']') {
				return nil, false
			}
		} else if !p.consume(',') {
			return nil, false
		}
	}
	return out, true
}

func (p *manifestJSONParser) parseManifest() (*Manifest, bool) {
	if !p.consume('{') {
		return nil, false
	}
	m := &Manifest{}
	var seen uint8
	if p.consume('}') {
		p.skipWS()
		return m, p.pos == len(p.data)
	}
	for {
		key, ok := p.parseString()
		if !ok || !p.consume(':') {
			return nil, false
		}
		var bit uint8
		switch key {
		case "version":
			bit = 1 << 0
			v, ok := p.parseNullableInt()
			if !ok {
				return nil, false
			}
			m.Version = int(v)
		case "kind":
			bit = 1 << 1
			v, ok := p.parseNullableString()
			if !ok {
				return nil, false
			}
			m.Kind = v
		case "total_files":
			bit = 1 << 2
			v, ok := p.parseNullableInt()
			if !ok {
				return nil, false
			}
			m.TotalFiles = int(v)
		case "total_bytes":
			bit = 1 << 3
			v, ok := p.parseNullableInt()
			if !ok {
				return nil, false
			}
			m.TotalBytes = v
		case "entries":
			bit = 1 << 4
			if p.consumeNull() {
				m.Entries = nil
			} else {
				v, ok := p.parseEntries()
				if !ok {
					return nil, false
				}
				m.Entries = v
			}
		case "pages":
			bit = 1 << 5
			if p.consumeNull() {
				m.Pages = nil
			} else {
				v, ok := p.parsePages()
				if !ok {
					return nil, false
				}
				m.Pages = v
			}
		default:
			return nil, false
		}
		if seen&bit != 0 {
			return nil, false
		}
		seen |= bit
		if p.consume(',') {
			continue
		}
		if p.consume('}') {
			break
		}
		return nil, false
	}
	p.skipWS()
	if p.pos != len(p.data) {
		return nil, false
	}
	return m, true
}
