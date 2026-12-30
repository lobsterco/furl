package chunk

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
	"golang.org/x/sync/errgroup"
)

const (
	packMagic        = "FURLPACK"
	packTrailerMagic = "KCAPLRUF"
	packHeaderLen    = 12
	packTrailerLen   = 12
	// chunkPackVersion is written into the pack body header. Readers resolve
	// chunks via index/footer offsets and validate the footer magic/version
	// (FURLCPFT v2), so the header version is informative for diagnostics; a
	// v1 JSON-footer pack is still rejected loudly at the footer magic.
	chunkPackVersion = uint16(2) // matches PackFooterVersion

	// TargetPackBytes is the point a pack is flushed; MaxPackBytes is the
	// hard ceiling a single oversized chunk may push a pack to.
	TargetPackBytes    = 8 << 20
	MinPackTargetBytes = 256 << 10
	MaxPackBytes       = 16 << 20
)

// Compression identifiers stored per chunk.
const (
	CompressionNone = 0
	CompressionZstd = 1
)

// ErrCorruptChunk means stored bytes did not match their declared hash/length.
var ErrCorruptChunk = errors.New("chunk: corrupt chunk data")

// PackEntry locates one chunk inside a pack.
type PackEntry struct {
	Hash        string `json:"hash"`
	Offset      int64  `json:"offset"`
	StoredLen   int64  `json:"stored_len"`
	RawLen      int64  `json:"raw_len"`
	Compression int    `json:"compression"`
}

// PackInfo describes a finished pack and the chunks it holds.
type PackInfo struct {
	PackHash string
	PackSize int64
	Entries  []PackEntry
}

// PackWriter accumulates chunks and flushes them into immutable pack objects.
type PackWriter struct {
	st        store.Store
	cipher    *furlcrypto.Cipher
	enc       *zstd.Encoder
	buf       bytes.Buffer
	entries   []PackEntry
	seen      map[string]struct{}
	seenAll   map[string]struct{}
	packs     []PackInfo
	threshold int64
}

// NewPackWriter creates an unencrypted pack writer targeting the default pack size.
func NewPackWriter(st store.Store) (*PackWriter, error) {
	return NewPackWriterWithCipher(st, nil)
}

// zstdEncoderPool reuses single-threaded chunk/encoder state across short-lived
// pack writers and index writes; zstd encoder setup otherwise allocates
// ~2.5 MiB per call.
var zstdEncoderPool = sync.Pool{
	New: func() any {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			return nil
		}
		return enc
	},
}

func acquireZstdEncoder() (*zstd.Encoder, error) {
	if enc, _ := zstdEncoderPool.Get().(*zstd.Encoder); enc != nil {
		return enc, nil
	}
	return zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedDefault))
}

func releaseZstdEncoder(enc *zstd.Encoder) {
	if enc != nil {
		zstdEncoderPool.Put(enc)
	}
}

// NewPackWriterWithCipher creates a pack writer that optionally seals chunks
// and pack footers using cipher (nil = plaintext).
func NewPackWriterWithCipher(st store.Store, cipher *furlcrypto.Cipher) (*PackWriter, error) {
	enc, err := acquireZstdEncoder()
	if err != nil {
		return nil, err
	}
	w := &PackWriter{st: st, cipher: cipher, enc: enc, threshold: TargetPackBytes, seenAll: make(map[string]struct{})}
	w.reset()
	return w, nil
}

// SetTargetBytes overrides the pack flush target (for per-repo perf config).
// Non-positive values keep the current threshold; values are clamped to
// [MinPackTargetBytes, MaxPackBytes].
func (w *PackWriter) SetTargetBytes(targetBytes int64) {
	if targetBytes <= 0 {
		return
	}
	if targetBytes < MinPackTargetBytes {
		targetBytes = MinPackTargetBytes
	}
	if targetBytes > MaxPackBytes {
		targetBytes = MaxPackBytes
	}
	w.threshold = targetBytes
}

// Close releases the writer's pooled compressor. The writer must not be used
// after Close.
func (w *PackWriter) Close() {
	if w != nil && w.enc != nil {
		releaseZstdEncoder(w.enc)
		w.enc = nil
	}
}

// Has reports whether the writer has staged this chunk, either in the pack it
// is currently filling or in one it already flushed.
func (w *PackWriter) Has(hash string) bool {
	_, ok := w.seenAll[hash]
	return ok
}

func (w *PackWriter) reset() {
	w.buf.Reset()
	w.buf.WriteString(packMagic)
	_ = binary.Write(&w.buf, binary.LittleEndian, chunkPackVersion)
	_ = binary.Write(&w.buf, binary.LittleEndian, uint16(0))
	w.entries = nil
	w.seen = make(map[string]struct{})
}

// Add appends one chunk, deduplicating against chunks already in the current
// pack. Flushing is triggered automatically once the pack reaches its target.
func (w *PackWriter) Add(hash [32]byte, raw []byte) error {
	key := fmt.Sprintf("%x", hash[:])
	if _, ok := w.seen[key]; ok {
		return nil
	}
	stored, compression := raw, CompressionNone
	if len(raw) > 0 {
		compressed := w.enc.EncodeAll(raw, nil)
		if len(compressed) < len(raw) {
			stored, compression = compressed, CompressionZstd
		}
	}
	if w.cipher != nil {
		var err error
		stored, err = w.cipher.Seal(furlcrypto.DomainChunk, "chunk:"+key, stored)
		if err != nil {
			return err
		}
	}
	if w.buf.Len()+len(stored) > MaxPackBytes && len(w.entries) > 0 {
		if err := w.Flush(context.Background()); err != nil {
			return err
		}
	}
	entry := PackEntry{
		Hash:        key,
		Offset:      int64(w.buf.Len()),
		StoredLen:   int64(len(stored)),
		RawLen:      int64(len(raw)),
		Compression: compression,
	}
	w.buf.Write(stored)
	w.entries = append(w.entries, entry)
	w.seen[key] = struct{}{}
	w.seenAll[key] = struct{}{}

	if int64(w.buf.Len()) >= w.threshold {
		return w.Flush(context.Background())
	}
	return nil
}

// Flush writes the current pack (if any) and starts a fresh one.
func (w *PackWriter) Flush(ctx context.Context) error {
	if len(w.entries) == 0 {
		return nil
	}
	footer, err := encodePackFooterBinary(w.entries)
	if err != nil {
		return err
	}
	if w.cipher != nil {
		footer, err = w.cipher.Seal(furlcrypto.DomainChunk, "pack-footer", footer)
		if err != nil {
			return err
		}
	}
	var tail [packTrailerLen]byte
	binary.LittleEndian.PutUint32(tail[:4], uint32(len(footer)))
	copy(tail[4:], packTrailerMagic)

	body := make([]byte, 0, w.buf.Len()+len(footer)+packTrailerLen)
	body = append(body, w.buf.Bytes()...)
	body = append(body, footer...)
	body = append(body, tail[:]...)

	sum := blake3.Sum256(body)
	packHash := fmt.Sprintf("%x", sum[:])
	key := "chunks/packs/" + packHash + ".pack"
	if _, err := w.st.PutIfAbsent(ctx, key, bytes.NewReader(body)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	w.packs = append(w.packs, PackInfo{PackHash: packHash, PackSize: int64(len(body)), Entries: w.entries})
	w.reset()
	return nil
}

// Packs returns the packs written so far.
func (w *PackWriter) Packs() []PackInfo { return w.packs }

// zstdDecoderPool reuses decoders across chunk and footer reads.
// Each decoder is single-threaded and bounded to 64 MiB so pooled instances
// cannot retain unbounded memory across large or malformed frames.
var zstdDecoderPool = sync.Pool{
	New: func() any {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
		if err != nil {
			return nil
		}
		return dec
	},
}

func acquireZstdDecoder() (*zstd.Decoder, error) {
	if dec, _ := zstdDecoderPool.Get().(*zstd.Decoder); dec != nil {
		return dec, nil
	}
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
}

func releaseZstdDecoder(dec *zstd.Decoder) {
	if dec != nil {
		zstdDecoderPool.Put(dec)
	}
}

func decodeZstd(data []byte) ([]byte, error) {
	dec, err := acquireZstdDecoder()
	if err != nil {
		return nil, err
	}
	defer releaseZstdDecoder(dec)
	return dec.DecodeAll(data, nil)
}

// indexZstdDecoderPool decodes index objects, which can be much larger than
// a single chunk. The 512 MiB bound avoids ErrDecoderSizeExceeded on large
// repositories while still capping memory per pooled decoder.
var indexZstdDecoderPool = sync.Pool{
	New: func() any {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20))
		if err != nil {
			return nil
		}
		return dec
	},
}

func decodeIndexZstd(data []byte) ([]byte, error) {
	dec, _ := indexZstdDecoderPool.Get().(*zstd.Decoder)
	if dec == nil {
		var err error
		dec, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20))
		if err != nil {
			return nil, err
		}
	}
	defer indexZstdDecoderPool.Put(dec)
	return dec.DecodeAll(data, nil)
}

// ReadPackFooter recovers a pack's entries from its trailing bytes, without
// downloading the pack payload.
func ReadPackFooter(ctx context.Context, st store.Store, packHash string, packSize int64) ([]PackEntry, error) {
	return ReadPackFooterWithCipher(ctx, st, packHash, packSize, nil)
}

// ReadPackFooterWithCipher recovers and optionally decrypts a pack's footer.
func ReadPackFooterWithCipher(ctx context.Context, st store.Store, packHash string, packSize int64, cipher *furlcrypto.Cipher) ([]PackEntry, error) {
	if packSize < packHeaderLen+packTrailerLen {
		return nil, fmt.Errorf("chunk: pack %s too small (%d bytes)", packHash, packSize)
	}
	key := "chunks/packs/" + packHash + ".pack"
	tail, err := readAllRange(ctx, st, key, packSize-packTrailerLen, packTrailerLen)
	if err != nil {
		return nil, err
	}
	if string(tail[4:]) != packTrailerMagic {
		return nil, fmt.Errorf("chunk: pack %s bad trailer magic", packHash)
	}
	footerLen := int64(binary.LittleEndian.Uint32(tail[:4]))
	if footerLen <= 0 || footerLen > packSize-packHeaderLen-packTrailerLen {
		return nil, fmt.Errorf("chunk: pack %s bad footer length %d", packHash, footerLen)
	}
	off := packSize - packTrailerLen - footerLen
	raw, err := readAllRange(ctx, st, key, off, footerLen)
	if err != nil {
		return nil, err
	}
	raw, err = cipher.Open(furlcrypto.DomainChunk, "pack-footer", raw)
	if err != nil {
		return nil, fmt.Errorf("chunk: decrypt pack %s footer: %w", packHash, err)
	}
	entries, err := decodePackFooterBinary(raw)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: pack %s footer is empty", ErrCorruptChunk, packHash)
	}
	payloadEnd := off
	for i := range entries {
		e := &entries[i]
		if err := validateChunkEntry(e, 0); err != nil {
			return nil, err
		}
		if e.Offset < packHeaderLen || e.Offset+e.StoredLen > payloadEnd {
			return nil, fmt.Errorf("%w: pack %s entry %s out of payload bounds", ErrCorruptChunk, packHash, e.Hash)
		}
	}
	return entries, nil
}

func readAllRange(ctx context.Context, st store.Store, key string, off, n int64) ([]byte, error) {
	rc, err := st.GetRange(ctx, key, off, n)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// DecodeChunkBytes decompresses and verifies an unencrypted chunk's stored bytes.
func DecodeChunkBytes(raw []byte, e PackEntry) ([]byte, error) {
	return DecodeChunkBytesWithCipher(raw, e, nil)
}

// DecodeChunkBytesWithCipher optionally decrypts (verifying AAD "chunk:<hash>"),
// decompresses, and verifies a chunk's length and (keyed) BLAKE3 digest.
func DecodeChunkBytesWithCipher(raw []byte, e PackEntry, cipher *furlcrypto.Cipher) ([]byte, error) {
	if e.StoredLen == 0 {
		return []byte{}, nil
	}
	payload, err := cipher.Open(furlcrypto.DomainChunk, "chunk:"+e.Hash, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorruptChunk, err)
	}
	var out []byte
	switch e.Compression {
	case CompressionNone:
		out = payload
	case CompressionZstd:
		out, err = decodeZstd(payload)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCorruptChunk, err)
		}
	default:
		return nil, fmt.Errorf("%w: unknown compression %d", ErrCorruptChunk, e.Compression)
	}
	if int64(len(out)) != e.RawLen {
		return nil, fmt.Errorf("%w: length %d != %d", ErrCorruptChunk, len(out), e.RawLen)
	}
	sum := cipher.ChunkID(out)
	if fmt.Sprintf("%x", sum[:]) != e.Hash {
		return nil, fmt.Errorf("%w: hash mismatch", ErrCorruptChunk)
	}
	return out, nil
}

// ReadChunksCoalesced fetches, decompresses, and verifies a set of chunks
// using coalesced pack range reads in parallel. It issues at most one range
// GET per contiguous group of chunks (and one parallel wave across packs)
// instead of one sequential GET per chunk.
func ReadChunksCoalesced(ctx context.Context, st store.Store, locs map[string]Location, hashes []string, cipher *furlcrypto.Cipher, concurrency int) (map[string][]byte, error) {
	return ReadChunksCoalescedTuned(ctx, st, locs, hashes, cipher, concurrency, 64*1024, 4<<20)
}

// ReadChunksCoalescedTuned is ReadChunksCoalesced with explicit coalescing
// gap/range bounds for repo-local perf configuration.
func ReadChunksCoalescedTuned(ctx context.Context, st store.Store, locs map[string]Location, hashes []string, cipher *furlcrypto.Cipher, concurrency int, maxGap, maxRange int64) (map[string][]byte, error) {
	if len(hashes) == 0 {
		return map[string][]byte{}, nil
	}
	needed := make(map[string]Location, len(hashes))
	for _, h := range hashes {
		if _, ok := needed[h]; ok {
			continue
		}
		loc, ok := locs[h]
		if !ok {
			return nil, fmt.Errorf("chunk: missing location for %s", h)
		}
		needed[h] = loc
	}
	if concurrency <= 0 {
		concurrency = 8
	}
	ranges := CoalesceTuned(needed, maxGap, maxRange)
	if pf := store.AsGetPrefetcher(st); pf != nil && len(ranges) > 0 {
		seen := make(map[string]struct{}, len(ranges))
		keys := make([]string, 0, len(ranges))
		for _, rg := range ranges {
			key := "chunks/packs/" + rg.PackHash + ".pack"
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
		_ = pf.PrefetchGetURLs(ctx, keys)
	}
	out := make(map[string][]byte, len(needed))
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(concurrency)
	for _, rg := range ranges {
		rg := rg
		g.Go(func() error {
			rc, err := st.GetRange(gctx, "chunks/packs/"+rg.PackHash+".pack", rg.Offset, rg.Length)
			if err != nil {
				return err
			}
			buf, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr != nil {
				return readErr
			}
			local := make(map[string][]byte, len(rg.Hashes))
			for _, h := range rg.Hashes {
				loc := needed[h]
				rel := loc.Offset - rg.Offset
				if rel < 0 || rel+loc.StoredLen > int64(len(buf)) {
					return fmt.Errorf("chunk: coalesced range out of bounds for chunk %s", h)
				}
				plain, derr := DecodeChunkBytesWithCipher(buf[rel:rel+loc.StoredLen], PackEntry{
					Hash:        h,
					Offset:      loc.Offset,
					StoredLen:   loc.StoredLen,
					RawLen:      loc.RawLen,
					Compression: loc.Compression,
				}, cipher)
				if derr != nil {
					return derr
				}
				local[h] = plain
			}
			mu.Lock()
			for h, b := range local {
				out[h] = b
			}
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// ReadChunk fetches, decompresses and verifies a single unencrypted chunk.
func ReadChunk(ctx context.Context, st store.Store, packHash string, e PackEntry) ([]byte, error) {
	return ReadChunkWithCipher(ctx, st, packHash, e, nil)
}

// ReadChunkWithCipher fetches, optionally decrypts, decompresses, and verifies a chunk.
func ReadChunkWithCipher(ctx context.Context, st store.Store, packHash string, e PackEntry, cipher *furlcrypto.Cipher) ([]byte, error) {
	if e.StoredLen == 0 {
		return []byte{}, nil
	}
	raw, err := readAllRange(ctx, st, "chunks/packs/"+packHash+".pack", e.Offset, e.StoredLen)
	if err != nil {
		return nil, err
	}
	return DecodeChunkBytesWithCipher(raw, e, cipher)
}
