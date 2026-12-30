package history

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

const (
	// IndexVersion is the history metadata index format version: v3 is the
	// canonical binary layout in index_codec.go (zstd(FURLHIDX), optionally
	// sealed). v2 (zstd JSON) indexes are rejected; clean-start buckets only.
	IndexVersion     = 3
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

// ParseIndex decodes an optionally sealed metadata index object. Index objects
// are zstd-compressed canonical binary (FURLHIDX v3; see index_codec.go),
// optionally AEAD-sealed with DomainMeta/"history-index". Legacy JSON indexes
// are rejected.
func ParseIndex(data []byte, cipher *furlcrypto.Cipher) (*IndexDoc, error) {
	opened, err := cipher.Open(furlcrypto.DomainMeta, "history-index", data)
	if err != nil {
		return nil, err
	}
	plain, err := zstdDecompress(opened)
	if err != nil {
		return nil, fmt.Errorf("%w: decode index: %v", ErrCorruptPack, err)
	}
	doc, err := decodeIndexBinary(plain)
	if err != nil {
		return nil, err
	}
	if err := validateIndexDoc(doc); err != nil {
		return nil, err
	}
	return doc, nil
}
