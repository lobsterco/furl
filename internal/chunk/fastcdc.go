// Package chunk splits files into content-defined chunks, compresses them,
// bundles them into immutable pack objects, and maintains pack indexes.
package chunk

import (
	"fmt"
	"io"
	"sync"

	"github.com/zeebo/blake3"
)

// Default FastCDC parameters, recorded in the remote config so that every
// client chunks identically.
const (
	DefaultMinBytes = 16 * 1024
	DefaultAvgBytes = 256 * 1024
	DefaultMaxBytes = 1024 * 1024
)

// Options are the FastCDC window settings.
type Options struct {
	MinBytes int
	AvgBytes int
	MaxBytes int
	// HashFunc optionally overrides the per-chunk digest (e.g. keyed BLAKE3
	// for encrypted repositories). When nil, standard unkeyed BLAKE3-256 is used.
	HashFunc func([]byte) [32]byte
}

// Normalize fills in defaults and clamps inconsistent values.
func (o Options) Normalize() Options {
	if o.MinBytes <= 0 {
		o.MinBytes = DefaultMinBytes
	}
	if o.AvgBytes <= 0 {
		o.AvgBytes = DefaultAvgBytes
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.MaxBytes < o.MinBytes {
		o.MaxBytes = o.MinBytes
	}
	if o.AvgBytes < o.MinBytes {
		o.AvgBytes = o.MinBytes
	}
	if o.AvgBytes > o.MaxBytes {
		o.AvgBytes = o.MaxBytes
	}
	return o
}

// ChunkRef identifies one chunk by the BLAKE3 hash of its uncompressed bytes.
type ChunkRef struct {
	Hash [32]byte
	Size uint32
}

// gear is the FastCDC gear table. It is generated deterministically so that
// every client produces identical boundaries for identical bytes.
var gear = newGearTable()

func newGearTable() *[256]uint64 {
	var t [256]uint64
	x := uint64(0x9E3779B97F4A7C15)
	for i := 0; i < 256; i++ {
		x += 0x9E3779B97F4A7C15
		z := x
		z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
		z = (z ^ (z >> 27)) * 0x94D049BB133111EB
		t[i] = z ^ (z >> 31)
	}
	return &t
}

func maskBits(avg int) (uint64, error) {
	if avg <= 0 {
		return 0, fmt.Errorf("chunk: avg size must be positive")
	}
	bits := 0
	for (1<<bits) < avg && bits < 62 {
		bits++
	}
	return (uint64(1) << uint(bits)) - 1, nil
}

// windowPool recycles the chunking window. Without it, every file allocates
// options.MaxBytes, which is catastrophic for a tree of small files.
var windowPool = sync.Pool{New: func() any {
	b := make([]byte, 0, DefaultMaxBytes)
	return &b
}}

// ChunkReader streams r through FastCDC, invoking fn for each chunk with its
// BLAKE3 hash and raw bytes. It returns the file digest and its total size.
// An empty reader yields no chunks and the digest of "".
//
// fn must copy raw if it retains it past the call.
func ChunkReader(r io.Reader, opts Options, fn func(hash [32]byte, raw []byte) error) ([32]byte, int64, error) {
	o := opts.Normalize()
	mask, err := maskBits(o.AvgBytes)
	if err != nil {
		return [32]byte{}, 0, err
	}

	var window []byte
	if o.MaxBytes == DefaultMaxBytes {
		holder := windowPool.Get().(*[]byte)
		window = (*holder)[:0]
		defer func() {
			*holder = window[:0]
			windowPool.Put(holder)
		}()
	} else {
		window = make([]byte, 0, o.MaxBytes)
	}

	// The file digest is a Merkle root over the ordered chunk digests, not a
	// second hash of the raw bytes. Hashing the file separately would double
	// the BLAKE3 work (measured at ~2 GiB/s per pass) for no extra integrity:
	// every byte is already covered by its chunk digest.
	metaHasher := blake3.New()
	var total int64
	eof := false

	readMore := func() error {
		if len(window) == cap(window) {
			return nil
		}
		n, rerr := r.Read(window[len(window):cap(window)])
		window = window[:len(window)+n]
		if rerr == io.EOF {
			eof = true
			return nil
		}
		if rerr != nil {
			return rerr
		}
		if n == 0 {
			return io.ErrNoProgress
		}
		return nil
	}

	for {
		if len(window) == 0 && eof {
			break
		}
		for !eof && len(window) < o.MaxBytes {
			if err := readMore(); err != nil {
				return [32]byte{}, 0, err
			}
		}
		if len(window) == 0 {
			break
		}

		cut := 0
		var rolling uint64
		for i := 0; i < len(window); i++ {
			rolling = (rolling << 1) + gear[window[i]]
			if i+1 >= o.MinBytes && rolling&mask == 0 {
				cut = i + 1
				break
			}
		}
		if cut == 0 {
			if len(window) >= o.MaxBytes || eof {
				cut = len(window)
			} else {
				// Need more data before a boundary decision is meaningful.
				continue
			}
		}

		raw := window[:cut]
		total += int64(len(raw))
		var sum [32]byte
		if o.HashFunc != nil {
			sum = o.HashFunc(raw)
		} else {
			sum = blake3.Sum256(raw)
		}
		_, _ = metaHasher.Write(sum[:])
		if err := fn(sum, raw); err != nil {
			return [32]byte{}, 0, err
		}

		copy(window, window[cut:])
		window = window[:len(window)-cut]
	}

	var out [32]byte
	copy(out[:], metaHasher.Sum(nil))
	return out, total, nil
}
