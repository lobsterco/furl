package manifest

// Commit-log chunk sidecars (logs/<anchor>.zst) are canonical binary pages
// (magic FURLLGCH, version 2). v1 stored zstd-compressed JSON and embedded the
// full commit record for every entry, including the 49-ancestor traversal hint
// and commit metadata; backfilling every snapshot therefore exploded in size.
// v2 stores compact commit summaries: the fields needed to render and traverse
// log history (hash, manifest, parents, timestamp, author fields, message, and
// optional signature). Ancestor hints and Meta are omitted from pages and read
// as nil; callers needing the full commit record read the snapshot itself.
//
// Layout of the uncompressed chunk payload (the wire object is zstd of these
// bytes, then sealed with DomainMeta/"logs:v1:<anchor>" when encrypted):
//
//	offset size  field
//	0      8     magic "FURLLGCH"
//	8      4     format version (u32 = CommitLogChunkVersion = 2)
//	12     4     flags (must be zero)
//	16     4     reserved (must be zero)
//	20     4     entry_count (u32, must be > 0)
//	24     ...   hash-string anchor
//	...          hash-string next (tag 0 empty when there is no older page)
//	...          entry_count entry records in order (newest first):
//	               hash-string hash
//	               u32 snapshot schema version
//	               hash-string manifest
//	               u32 parent_count | parent_count hash-strings
//	               i64 created_unix_seconds | u32 created_nanoseconds (UTC)
//	               string author | author_name | author_email | message
//	               u8 signature_present (0/1); when 1:
//	                 string format | public_key | signature
//
// Strings are u32 length + UTF-8 bytes; hash strings use the manifest codec
// convention (tag 1 = 32 raw digest bytes, tag 2 = non-canonical UTF-8).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

// ErrUnsupportedCommitLogChunkVersion indicates a chunk written by a newer format version.
var ErrUnsupportedCommitLogChunkVersion = errors.New("manifest: unsupported commit log chunk version")

const (
	// CommitLogChunkVersion is the current commit-log chunk sidecar format version.
	CommitLogChunkVersion = 2
	// CommitLogPageSize is the number of first-parent commit summaries per chunk.
	// Kept equal to MaxSnapshotAncestors+1 so anchor + one embedded Ancestors
	// window fills a page in a single parallel snapshot wave.
	CommitLogPageSize = MaxSnapshotAncestors + 1

	logChunkMagic      = "FURLLGCH"
	logChunkHeaderSize = 24
)

// CommitLogEntry is one compact commit summary inside a commit-log chunk. The
// embedded Snapshot carries display/traversal fields only: Ancestors and Meta
// are intentionally omitted from pages (v2) and decode as nil.
type CommitLogEntry struct {
	Hash     string   `json:"hash"`
	Snapshot Snapshot `json:"snapshot"`
}

// CommitLogChunk is an immutable page of first-parent commit summaries starting
// at Anchor (newest first), with Next naming the anchor of the next older page.
type CommitLogChunk struct {
	Version int              `json:"version"`
	Anchor  string           `json:"anchor"`
	Next    string           `json:"next,omitempty"`
	Entries []CommitLogEntry `json:"entries"`
}

// CommitLogChunkKey returns the content-addressed key for a log page anchored
// at the given snapshot hash.
func CommitLogChunkKey(anchor string) string { return "logs/" + anchor + ".zst" }

func logChunkStringField(w *binaryWriter, s string) error {
	if len(s) > math.MaxUint32 || !validUTF8(s) {
		return fmt.Errorf("manifest: commit log field is not valid UTF-8 or too large")
	}
	w.str(s)
	return nil
}

// encodeCommitLogChunk encodes a page in the canonical binary layout. Ancestors
// and Meta are dropped from embedded summaries.
func encodeCommitLogChunk(chunk *CommitLogChunk) ([]byte, error) {
	if chunk == nil || chunk.Anchor == "" {
		return nil, fmt.Errorf("manifest: commit log chunk requires anchor")
	}
	if len(chunk.Entries) == 0 {
		return nil, fmt.Errorf("manifest: commit log chunk is empty")
	}
	if len(chunk.Entries) > math.MaxUint32 {
		return nil, fmt.Errorf("manifest: commit log chunk has too many entries")
	}
	if chunk.Entries[0].Hash != chunk.Anchor {
		return nil, fmt.Errorf("manifest: commit log %s first entry %q != anchor", chunk.Anchor, chunk.Entries[0].Hash)
	}
	seenHashes := make(map[string]struct{}, len(chunk.Entries))
	for _, e := range chunk.Entries {
		if e.Hash == "" {
			return nil, fmt.Errorf("manifest: commit log chunk entry missing hash")
		}
		if _, dup := seenHashes[e.Hash]; dup {
			return nil, fmt.Errorf("manifest: duplicate commit log chunk entry %q", e.Hash)
		}
		seenHashes[e.Hash] = struct{}{}
	}
	w := binaryWriter{buf: make([]byte, 0, logChunkHeaderSize+256+len(chunk.Entries)*128)}
	w.buf = append(w.buf, logChunkMagic...)
	w.u32(CommitLogChunkVersion)
	w.u32(0) // flags
	w.u32(0) // reserved
	w.u32(uint32(len(chunk.Entries)))
	if err := w.hashString(chunk.Anchor); err != nil {
		return nil, err
	}
	if err := w.hashString(chunk.Next); err != nil {
		return nil, err
	}
	for _, e := range chunk.Entries {
		if err := w.hashString(e.Hash); err != nil {
			return nil, err
		}
		s := e.Snapshot
		w.u32(uint32(s.Version))
		if err := w.hashString(s.Manifest); err != nil {
			return nil, err
		}
		if len(s.Parents) > math.MaxUint32 {
			return nil, fmt.Errorf("manifest: commit log entry has too many parents")
		}
		w.u32(uint32(len(s.Parents)))
		for _, p := range s.Parents {
			if err := w.hashString(p); err != nil {
				return nil, err
			}
		}
		w.i64(s.CreatedAt.Unix())
		w.u32(uint32(s.CreatedAt.Nanosecond()))
		for _, field := range []string{s.Author, s.AuthorName, s.AuthorEmail, s.Message} {
			if err := logChunkStringField(&w, field); err != nil {
				return nil, err
			}
		}
		if s.Signature != nil {
			w.u8(1)
			for _, field := range []string{s.Signature.Format, s.Signature.PublicKey, s.Signature.Signature} {
				if err := logChunkStringField(&w, field); err != nil {
					return nil, err
				}
			}
		} else {
			w.u8(0)
		}
	}
	return w.buf, nil
}

// decodeCommitLogChunkBinary decodes and validates a canonical binary page.
func decodeCommitLogChunkBinary(data []byte) (*CommitLogChunk, error) {
	if len(data) < logChunkHeaderSize {
		return nil, fmt.Errorf("manifest: commit log chunk too small")
	}
	if string(data[:8]) != logChunkMagic {
		return nil, fmt.Errorf("manifest: bad commit log chunk magic")
	}
	r := binaryReader{data: data, pos: 8}
	version, ok1 := r.u32()
	flags, ok2 := r.u32()
	reserved, ok3 := r.u32()
	count, ok4 := r.u32()
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, fmt.Errorf("manifest: truncated commit log chunk header")
	}
	if version != CommitLogChunkVersion {
		return nil, fmt.Errorf("%w: version %d", ErrUnsupportedCommitLogChunkVersion, version)
	}
	if flags != 0 || reserved != 0 {
		return nil, fmt.Errorf("manifest: unsupported commit log chunk flags %d", flags)
	}
	if count == 0 {
		return nil, fmt.Errorf("manifest: commit log chunk is empty")
	}
	// Minimum entry size: hash tag (1) + schema version (4) + manifest hash
	// tag (1) + parent count (4) + timestamp (12) + 4 empty strings (16) +
	// signature flag (1) = 39 bytes.
	if int64(count)*39 > int64(r.remaining()) {
		return nil, fmt.Errorf("manifest: commit log chunk entry count exceeds payload")
	}
	arena := &manifestStringArena{hexSize: snapshotArenaSize(len(data))}
	anchor, ok := r.hashString(arena)
	if !ok {
		return nil, fmt.Errorf("manifest: invalid commit log chunk anchor")
	}
	next, ok := r.hashString(arena)
	if !ok {
		return nil, fmt.Errorf("manifest: invalid commit log chunk next anchor")
	}
	chunk := &CommitLogChunk{
		Version: CommitLogChunkVersion,
		Anchor:  anchor,
		Next:    next,
		Entries: make([]CommitLogEntry, count),
	}
	seenHashes := make(map[string]struct{}, count)
	for i := range chunk.Entries {
		hash, ok := r.hashString(arena)
		if !ok || hash == "" {
			return nil, fmt.Errorf("manifest: invalid commit log chunk entry hash")
		}
		schemaVersion, ok := r.u32()
		if !ok {
			return nil, fmt.Errorf("manifest: invalid commit log chunk entry")
		}
		manifestHash, ok := r.hashString(arena)
		if !ok {
			return nil, fmt.Errorf("manifest: invalid commit log chunk entry manifest")
		}
		parentCount, ok := r.u32()
		if !ok || int64(parentCount) > int64(r.remaining()/minHashStringBytes) {
			return nil, fmt.Errorf("manifest: invalid commit log chunk parent count")
		}
		var parents []string
		if parentCount > 0 {
			parents = make([]string, parentCount)
			for j := range parents {
				p, ok := r.hashString(arena)
				if !ok {
					return nil, fmt.Errorf("manifest: invalid commit log chunk parent hash")
				}
				parents[j] = p
			}
		}
		sec, ok1 := r.i64()
		nsec, ok2 := r.u32()
		if !ok1 || !ok2 || nsec > 999999999 {
			return nil, fmt.Errorf("manifest: invalid commit log chunk timestamp")
		}
		author, ok1 := r.str()
		authorName, ok2 := r.str()
		authorEmail, ok3 := r.str()
		message, ok4 := r.str()
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return nil, fmt.Errorf("manifest: invalid commit log chunk string field")
		}
		sigFlag, ok := r.u8()
		if !ok || sigFlag > 1 {
			return nil, fmt.Errorf("manifest: invalid commit log chunk signature flag")
		}
		var sig *furlcrypto.Signature
		if sigFlag == 1 {
			format, ok1 := r.str()
			key, ok2 := r.str()
			sigBody, ok3 := r.str()
			if !ok1 || !ok2 || !ok3 || format == "" || key == "" || sigBody == "" {
				return nil, fmt.Errorf("manifest: invalid commit log chunk signature")
			}
			sig = &furlcrypto.Signature{Format: format, PublicKey: key, Signature: sigBody}
		}
		chunk.Entries[i] = CommitLogEntry{
			Hash: hash,
			Snapshot: Snapshot{
				Version:     int(schemaVersion),
				Parents:     parents,
				Manifest:    manifestHash,
				CreatedAt:   time.Unix(sec, int64(nsec)).UTC(),
				Author:      author,
				AuthorName:  authorName,
				AuthorEmail: authorEmail,
				Message:     message,
				Signature:   sig,
			},
		}
		if _, dup := seenHashes[hash]; dup {
			return nil, fmt.Errorf("manifest: duplicate commit log chunk entry %q", hash)
		}
		seenHashes[hash] = struct{}{}
	}
	if r.remaining() != 0 {
		return nil, fmt.Errorf("manifest: trailing commit log chunk bytes (%d)", r.remaining())
	}
	if chunk.Entries[0].Hash != anchor {
		return nil, fmt.Errorf("manifest: commit log %s first entry %q != anchor", anchor, chunk.Entries[0].Hash)
	}
	return chunk, nil
}

// EncodeCommitLogChunk renders the canonical binary commit-log chunk payload.
func EncodeCommitLogChunk(chunk *CommitLogChunk) ([]byte, error) {
	return encodeCommitLogChunk(chunk)
}

// DecodeCommitLogChunk parses a canonical binary commit-log chunk from a
// standalone copy of data (returned strings do not alias the caller's buffer).
func DecodeCommitLogChunk(data []byte) (*CommitLogChunk, error) {
	return decodeCommitLogChunkBinary(bytes.Clone(data))
}

// BuildCommitLogChunk builds a first-parent commit-log page of up to
// CommitLogPageSize snapshots starting at anchor (newest first), using snapshot
// Ancestors hints with parallel prefetching and a sequential legacy fallback.
func BuildCommitLogChunk(ctx context.Context, readSt store.Store, anchor string, cipher *furlcrypto.Cipher) (*CommitLogChunk, error) {
	anchorSnap, err := ReadSnapshotSealed(ctx, readSt, anchor, cipher)
	if err != nil {
		return nil, err
	}
	pageSize := CommitLogPageSize
	entries := make([]CommitLogEntry, 0, pageSize)
	entries = append(entries, CommitLogEntry{Hash: anchor, Snapshot: *anchorSnap})
	seen := map[string]struct{}{anchor: {}}
	curSnap := anchorSnap
	next := ""
	if len(anchorSnap.Parents) > 0 {
		next = anchorSnap.Parents[0]
	}
	for next != "" && len(entries) < pageSize {
		if _, dup := seen[next]; dup {
			break
		}
		chain := curSnap.Ancestors
		if len(chain) > 0 {
			need := pageSize - len(entries)
			n := len(chain)
			if n > need {
				n = need
			}
			hashes := make([]string, n)
			copy(hashes, chain[:n])
			if pf := store.AsGetPrefetcher(readSt); pf != nil && n > 1 {
				keys := make([]string, n)
				for i, h := range hashes {
					keys[i] = "commits/" + h + ".json"
				}
				_ = pf.PrefetchGetURLs(ctx, keys)
			}
			snaps := make([]*Snapshot, n)
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(16)
			for i := range hashes {
				i := i
				g.Go(func() error {
					s, serr := ReadSnapshotSealed(gctx, readSt, hashes[i], cipher)
					if serr == nil {
						snaps[i] = s
					}
					return nil
				})
			}
			if err := g.Wait(); err != nil {
				return nil, err
			}
			progressed := false
			for i := 0; i < n; i++ {
				h := hashes[i]
				if _, dup := seen[h]; dup {
					break
				}
				if snaps[i] == nil || h != next {
					break
				}
				seen[h] = struct{}{}
				entries = append(entries, CommitLogEntry{Hash: h, Snapshot: *snaps[i]})
				curSnap = snaps[i]
				progressed = true
				if len(snaps[i].Parents) == 0 {
					next = ""
					break
				}
				next = snaps[i].Parents[0]
				if len(entries) >= pageSize {
					break
				}
			}
			if progressed {
				continue
			}
		}
		if _, dup := seen[next]; dup {
			break
		}
		snap, serr := ReadSnapshotSealed(ctx, readSt, next, cipher)
		if serr != nil {
			return nil, serr
		}
		seen[next] = struct{}{}
		entries = append(entries, CommitLogEntry{Hash: next, Snapshot: *snap})
		curSnap = snap
		if len(snap.Parents) == 0 {
			next = ""
			break
		}
		next = snap.Parents[0]
	}
	return &CommitLogChunk{Anchor: anchor, Next: next, Entries: entries}, nil
}

// WriteCommitLogChunkSealed persists an optionally encrypted commit-log chunk
// sidecar. PutIfAbsent keeps concurrent writers idempotent.
func WriteCommitLogChunkSealed(ctx context.Context, st store.Store, chunk *CommitLogChunk, cipher *furlcrypto.Cipher) error {
	if chunk == nil || chunk.Anchor == "" {
		return fmt.Errorf("manifest: commit log chunk requires anchor")
	}
	plain, err := encodeCommitLogChunk(chunk)
	if err != nil {
		return err
	}
	return putLogicalPlain(ctx, st, CommitLogChunkKey(chunk.Anchor), plain, store.CodecZstd, canonicalAAD(cipher, "logs:v1:", chunk.Anchor), cipher)
}

// ReadCommitLogChunkSealed loads and validates a commit-log chunk sidecar.
func ReadCommitLogChunkSealed(ctx context.Context, st store.Store, anchor string, cipher *furlcrypto.Cipher) (*CommitLogChunk, error) {
	plain, err := readLogicalPlain(ctx, st, CommitLogChunkKey(anchor), store.CodecZstd, canonicalAAD(cipher, "logs:v1:", anchor), cipher)
	if err != nil {
		if errors.Is(err, furlcrypto.ErrCorruptCipher) {
			return nil, fmt.Errorf("manifest: decrypt commit log %s: %w", anchor, err)
		}
		return nil, err
	}
	chunk, err := decodeCommitLogChunkBinary(plain)
	if err != nil {
		return nil, fmt.Errorf("manifest: decode commit log %s: %w", anchor, err)
	}
	if chunk.Anchor != anchor {
		return nil, fmt.Errorf("manifest: commit log %s anchor mismatch %q", anchor, chunk.Anchor)
	}
	return chunk, nil
}
