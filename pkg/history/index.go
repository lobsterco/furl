package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

const (
	IndexVersion     = 2
	compactThreshold = 8
	compactOverlap   = 5 * time.Minute
)

// IndexDoc is one immutable metadata index fragment or compacted index.
type IndexDoc struct {
	Version int         `json:"version"`
	Packs   []IndexPack `json:"packs"`
	// Supersedes lists index object keys whose entries are fully covered by
	// this (compacted) index, letting readers skip redundant fragments/old
	// compacted indexes without list heuristics.
	Supersedes []string `json:"supersedes,omitempty"`
	// SupersedesPacks lists physical pack hashes replaced by this compacted
	// index (fully covered by the new packs). It lets resumable GC delete packs
	// even if a crash happened after publishing the index but before deletion.
	SupersedesPacks []string `json:"supersedes_packs,omitempty"`
}

// IndexPack lists the history objects contained in one pack.
type IndexPack struct {
	PackHash string  `json:"pack_hash"`
	PackSize int64   `json:"pack_size"`
	Entries  []Entry `json:"entries"`
}

func isCompactedIndexKey(key string) bool {
	return strings.HasPrefix(strings.TrimPrefix(key, IndexesPrefix), "c-")
}

func newerInfo(a, b store.ObjectInfo) bool {
	if !a.LastModified.Equal(b.LastModified) {
		return a.LastModified.After(b.LastModified)
	}
	if a.Size != b.Size {
		return a.Size > b.Size
	}
	return a.Key < b.Key
}

// selectIndexInfos picks the newest compacted index plus uncompacted indexes
// that may not be folded into it, mirroring chunk index sync semantics.
func selectIndexInfos(infos []store.ObjectInfo) (selected []store.ObjectInfo, uncompactedCount int) {
	var newestCompacted *store.ObjectInfo
	for i := range infos {
		if !isCompactedIndexKey(infos[i].Key) {
			uncompactedCount++
			continue
		}
		if newestCompacted == nil || newerInfo(infos[i], *newestCompacted) {
			cp := infos[i]
			newestCompacted = &cp
		}
	}
	var uncompacted []store.ObjectInfo
	for _, info := range infos {
		if !isCompactedIndexKey(info.Key) {
			uncompacted = append(uncompacted, info)
		}
	}
	// Compaction can run independently on multiple clients/wrappers, so each
	// compacted index is cumulative over what its writer could see, not
	// necessarily a superset of every other client's compacted index. Load all
	// compacted indexes plus uncompacted fragments near the newest compaction;
	// compaction always merges that complete set.
	var compacted []store.ObjectInfo
	for _, info := range infos {
		if isCompactedIndexKey(info.Key) {
			compacted = append(compacted, info)
		}
	}
	if newestCompacted != nil {
		selected = append(selected, compacted...)
		cutoff := newestCompacted.LastModified.Add(-compactOverlap)
		for _, info := range uncompacted {
			if newestCompacted.LastModified.IsZero() || info.LastModified.IsZero() || !info.LastModified.Before(cutoff) {
				selected = append(selected, info)
			}
		}
	} else {
		selected = append(selected, uncompacted...)
	}
	sort.SliceStable(selected, func(i, j int) bool {
		ci := isCompactedIndexKey(selected[i].Key)
		cj := isCompactedIndexKey(selected[j].Key)
		if ci != cj {
			return ci
		}
		return selected[i].Key < selected[j].Key
	})
	return selected, uncompactedCount
}

func encodeIndexPayload(doc IndexDoc) ([]byte, error) {
	plain, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return zstdCompress(plain)
}

func writeIndexObject(ctx context.Context, st store.Store, doc IndexDoc, prefix string, cipher *furlcrypto.Cipher) (string, []byte, error) {
	wire, err := encodeIndexPayload(doc)
	if err != nil {
		return "", nil, err
	}
	if cipher != nil {
		wire, err = cipher.Seal(furlcrypto.DomainMeta, "history-index", wire)
		if err != nil {
			return "", nil, err
		}
	}
	sum := blake3.Sum256(wire)
	key := IndexesPrefix + prefix + fmt.Sprintf("%x", sum[:]) + ".idx"
	if _, err := st.PutIfAbsent(ctx, key, bytes.NewReader(wire)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return "", nil, err
	}
	return key, wire, nil
}

// ParseIndex decodes an optionally sealed metadata index object.
func ParseIndex(data []byte, cipher *furlcrypto.Cipher) (*IndexDoc, error) {
	opened, err := cipher.Open(furlcrypto.DomainMeta, "history-index", data)
	if err != nil {
		return nil, err
	}
	plain, err := zstdDecompress(opened)
	if err != nil {
		return nil, fmt.Errorf("%w: decode index: %v", ErrCorruptPack, err)
	}
	var doc IndexDoc
	if err := json.Unmarshal(plain, &doc); err != nil {
		return nil, fmt.Errorf("%w: parse index: %v", ErrCorruptPack, err)
	}
	if doc.Version != IndexVersion {
		return nil, fmt.Errorf("%w: unsupported index version %d", ErrCorruptPack, doc.Version)
	}
	for _, p := range doc.Packs {
		if !isValidPackHash(p.PackHash) || p.PackSize < 0 {
			return nil, fmt.Errorf("%w: invalid index pack %q", ErrCorruptPack, p.PackHash)
		}
		packLen := p.PackSize // 0 means unknown for compacted/index-merged docs
		seen := make(map[string]struct{}, len(p.Entries))
		byOffset := make(map[int64]Entry, len(p.Entries))
		for _, e := range p.Entries {
			if err := validateEntry(e, packLen); err != nil {
				return nil, err
			}
			if _, dup := seen[e.Key]; dup {
				return nil, fmt.Errorf("%w: duplicate entry %q in index", ErrCorruptPack, e.Key)
			}
			seen[e.Key] = struct{}{}
			if _, dup := byOffset[e.Offset]; dup {
				return nil, fmt.Errorf("%w: duplicate entry offset %d in index", ErrCorruptPack, e.Offset)
			}
			byOffset[e.Offset] = e
		}
		sorted := append([]Entry(nil), p.Entries...)
		sort.Slice(sorted, func(i, j int) bool {
			if sorted[i].Offset != sorted[j].Offset {
				return sorted[i].Offset < sorted[j].Offset
			}
			return sorted[i].Key < sorted[j].Key
		})
		var prevEnd int64
		for _, e := range sorted {
			if prevEnd > e.Offset {
				return nil, fmt.Errorf("%w: overlapping entry %q in index", ErrCorruptPack, e.Key)
			}
			prevEnd = e.Offset + e.StoredLen
		}
		// Validate bounded delta chains within this pack.
		depthMemo := make(map[int64]int, len(p.Entries))
		for _, e := range sorted {
			if e.Codec != memberCodecDeltaZstd {
				depthMemo[e.Offset] = 0
				continue
			}
			base, ok := byOffset[e.BaseOffset]
			if !ok {
				return nil, fmt.Errorf("%w: entry %q delta base %d missing from index pack", ErrCorruptPack, e.Key, e.BaseOffset)
			}
			d := depthMemo[base.Offset] + 1
			if base.Codec == memberCodecOpaque || base.RawLen > MaxDeltaBaseBytes || d > MaxDeltaChainDepth {
				return nil, fmt.Errorf("%w: entry %q delta chain invalid in index", ErrCorruptPack, e.Key)
			}
			depthMemo[e.Offset] = d
		}
	}
	return &doc, nil
}
