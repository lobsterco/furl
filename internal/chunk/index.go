package chunk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/klauspost/compress/zstd"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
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
	idx := Index{Version: 1}
	for _, p := range packs {
		idx.Packs = append(idx.Packs, IndexPack{PackHash: p.PackHash, PackSize: p.PackSize, Chunks: p.Entries})
	}
	plain, err := json.Marshal(idx)
	if err != nil {
		return "", err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return "", err
	}
	defer enc.Close()
	wire := enc.EncodeAll(plain, nil)
	if cipher != nil {
		wire, err = cipher.Seal(furlcrypto.DomainMeta, "index", wire)
		if err != nil {
			return "", err
		}
	}
	sum := blake3.Sum256(wire)
	key := "indexes/" + fmt.Sprintf("%x", sum[:]) + ".idx"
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
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	plain, err := dec.DecodeAll(opened, nil)
	if err != nil {
		return nil, err
	}
	var idx Index
	if err := json.Unmarshal(plain, &idx); err != nil {
		return nil, err
	}
	return &idx, nil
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
			if len(group) > 0 && (l.Offset-end > 64*1024 || l.Offset+l.StoredLen-cur.Offset > 4<<20) {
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
