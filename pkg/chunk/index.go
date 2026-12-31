package chunk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

// Index maps chunk hashes to their location inside packs.
type Index struct {
	Version int         `json:"version"`
	Packs   []IndexPack `json:"packs"`
}

// IndexPack is the chunk listing for one pack.
type IndexPack struct {
	PackHash string      `json:"pack_hash"`
	PackSize int64       `json:"pack_size"`
	Chunks   []PackEntry `json:"chunks"`
}

// WriteIndex serializes packs into one immutable index object and returns its key.
func WriteIndex(ctx context.Context, st store.Store, packs []PackInfo) (string, error) {
	return WriteIndexWithCipher(ctx, st, packs, nil)
}

// WriteIndexWithCipher serializes and optionally seals packs into an index object.
func WriteIndexWithCipher(ctx context.Context, st store.Store, packs []PackInfo, cipher *furlcrypto.Cipher) (string, error) {
	if len(packs) == 0 {
		return "", nil
	}
	idx := Index{Version: IndexVersion}
	for _, p := range packs {
		idx.Packs = append(idx.Packs, IndexPack{PackHash: p.PackHash, PackSize: p.PackSize, Chunks: p.Entries})
	}
	return writeIndexObject(ctx, st, idx, "chunks/indexes/", cipher)
}

// IndexEntry is a flattened chunk-to-pack location used to build compacted
// multi-pack indexes.
type IndexEntry struct {
	ChunkHash   string `json:"chunk_hash"`
	PackHash    string `json:"pack_hash"`
	Offset      int64  `json:"offset"`
	StoredLen   int64  `json:"stored_len"`
	RawLen      int64  `json:"raw_len"`
	Compression int    `json:"compression"`
}

// CompactIndexEntries deduplicates entries by ChunkHash and sorts them
// lexicographically by ChunkHash so compacted index bytes (and their BLAKE3
// key) are deterministic regardless of input order.
func CompactIndexEntries(entries []IndexEntry) []IndexEntry {
	if len(entries) == 0 {
		return nil
	}
	out := append([]IndexEntry(nil), entries...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].ChunkHash != out[j].ChunkHash {
			return out[i].ChunkHash < out[j].ChunkHash
		}
		if out[i].PackHash != out[j].PackHash {
			return out[i].PackHash < out[j].PackHash
		}
		if out[i].Offset != out[j].Offset {
			return out[i].Offset < out[j].Offset
		}
		if out[i].StoredLen != out[j].StoredLen {
			return out[i].StoredLen < out[j].StoredLen
		}
		if out[i].RawLen != out[j].RawLen {
			return out[i].RawLen < out[j].RawLen
		}
		return out[i].Compression < out[j].Compression
	})
	dedup := out[:0]
	for _, e := range out {
		if len(dedup) > 0 && dedup[len(dedup)-1].ChunkHash == e.ChunkHash {
			continue
		}
		dedup = append(dedup, e)
	}
	return dedup
}

// WriteCompactedIndexWithCipher writes a deterministic compacted multi-pack
// index to indexes/c-<blake3>.idx via PutIfAbsent. Compaction is purely
// additive: it never deletes or mutates existing .idx objects, so it is safe
// for concurrent readers and backwards-compatible with every existing reader.
func WriteCompactedIndexWithCipher(ctx context.Context, st store.Store, entries []IndexEntry, cipher *furlcrypto.Cipher) (string, error) {
	compacted := CompactIndexEntries(entries)
	if len(compacted) == 0 {
		return "", nil
	}
	byPack := make(map[string][]PackEntry)
	for _, e := range compacted {
		byPack[e.PackHash] = append(byPack[e.PackHash], PackEntry{
			Hash:        e.ChunkHash,
			Offset:      e.Offset,
			StoredLen:   e.StoredLen,
			RawLen:      e.RawLen,
			Compression: e.Compression,
		})
	}
	packHashes := make([]string, 0, len(byPack))
	for ph := range byPack {
		packHashes = append(packHashes, ph)
	}
	sort.Strings(packHashes)
	idx := Index{Version: IndexVersion}
	for _, ph := range packHashes {
		idx.Packs = append(idx.Packs, IndexPack{PackHash: ph, Chunks: byPack[ph]})
	}
	return writeIndexObject(ctx, st, idx, "chunks/indexes/c-", cipher)
}

func isCompactedIndexKey(key string) bool {
	return strings.HasPrefix(strings.TrimPrefix(key, "chunks/indexes/"), "c-")
}

func newerIndexInfo(a, b store.ObjectInfo) bool {
	if !a.LastModified.Equal(b.LastModified) {
		return a.LastModified.After(b.LastModified)
	}
	if a.Size != b.Size {
		return a.Size > b.Size
	}
	return a.Key < b.Key
}

// SupersededIndexKeys returns chunk index keys that can be reclaimed because a
// newer compacted c-* index covers them (all older compacted indexes and
// uncompacted fragments older than the compaction overlap window). It returns
// nil when no compacted index exists.
func SupersededIndexKeys(infos []store.ObjectInfo, overlap time.Duration) []string {
	var newest *store.ObjectInfo
	for i := range infos {
		if !isCompactedIndexKey(infos[i].Key) {
			continue
		}
		if newest == nil || newerIndexInfo(infos[i], *newest) {
			cp := infos[i]
			newest = &cp
		}
	}
	if newest == nil {
		return nil
	}
	cutoff := newest.LastModified.Add(-overlap)
	var superseded []string
	for _, info := range infos {
		if info.Key == newest.Key {
			continue
		}
		if isCompactedIndexKey(info.Key) {
			superseded = append(superseded, info.Key)
			continue
		}
		if !newest.LastModified.IsZero() && !info.LastModified.IsZero() && info.LastModified.Before(cutoff) {
			superseded = append(superseded, info.Key)
		}
	}
	sort.Strings(superseded)
	return superseded
}

func writeIndexObject(ctx context.Context, st store.Store, idx Index, keyPrefix string, cipher *furlcrypto.Cipher) (string, error) {
	plain, err := encodeIndexBinary(idx)
	if err != nil {
		return "", err
	}
	enc, err := acquireZstdEncoder()
	if err != nil {
		return "", err
	}
	wire := enc.EncodeAll(plain, nil)
	releaseZstdEncoder(enc)
	if cipher != nil {
		wire, err = cipher.Seal(furlcrypto.DomainMeta, "index", wire)
		if err != nil {
			return "", err
		}
	}
	sum := blake3.Sum256(wire)
	key := keyPrefix + fmt.Sprintf("%x", sum[:]) + ".idx"
	if _, err := st.PutIfAbsent(ctx, key, bytes.NewReader(wire)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return "", err
	}
	return key, nil
}

// ParseIndex decodes an unencrypted index object.
func ParseIndex(data []byte) (*Index, error) {
	return ParseIndexWithCipher(data, nil)
}

// ParseIndexWithCipher optionally decrypts and decodes an index object.
func ParseIndexWithCipher(data []byte, cipher *furlcrypto.Cipher) (*Index, error) {
	opened, err := cipher.Open(furlcrypto.DomainMeta, "index", data)
	if err != nil {
		return nil, err
	}
	plain, err := decodeIndexZstd(opened)
	if err != nil {
		return nil, err
	}
	return decodeChunkIndexBinary(plain)
}

// Location is a resolved chunk position.
type Location struct {
	PackHash    string
	Offset      int64
	StoredLen   int64
	RawLen      int64
	Compression int
}

// Range is a coalesced read of adjacent chunks from a single pack.
type Range struct {
	PackHash string
	Offset   int64
	Length   int64
	Hashes   []string
}

// Coalesce groups chunk locations by pack and merges nearby reads so the
// fetcher issues far fewer object requests.
func Coalesce(locs map[string]Location) []Range {
	return CoalesceTuned(locs, 64*1024, 4<<20)
}

// CoalesceTuned merges chunk reads across gaps of at most maxGap and into
// ranges of at most maxRange bytes. A smaller gap trades more requests for
// fewer wasted bytes when chunk density inside packs is low (large clones on
// compressed, sparsely-referenced packs).
func CoalesceTuned(locs map[string]Location, maxGap, maxRange int64) []Range {
	byPack := make(map[string][]string)
	for h, l := range locs {
		byPack[l.PackHash] = append(byPack[l.PackHash], h)
	}
	var out []Range
	for pack, hashes := range byPack {
		sort.Slice(hashes, func(i, j int) bool { return locs[hashes[i]].Offset < locs[hashes[j]].Offset })
		cur := Range{PackHash: pack, Offset: locs[hashes[0]].Offset}
		end := locs[hashes[0]].Offset + locs[hashes[0]].StoredLen
		var group []string
		for _, h := range hashes {
			l := locs[h]
			if len(group) > 0 && (l.Offset-end > maxGap || l.Offset+l.StoredLen-cur.Offset > maxRange) {
				cur.Length = end - cur.Offset
				cur.Hashes = group
				out = append(out, cur)
				cur = Range{PackHash: pack, Offset: l.Offset}
				end = l.Offset + l.StoredLen
				group = nil
			}
			group = append(group, h)
			if l.Offset+l.StoredLen > end {
				end = l.Offset + l.StoredLen
			}
		}
		cur.Length = end - cur.Offset
		cur.Hashes = group
		out = append(out, cur)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PackHash != out[j].PackHash {
			return out[i].PackHash < out[j].PackHash
		}
		return out[i].Offset < out[j].Offset
	})
	return out
}
