package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

type parsedIndexDoc struct {
	info store.ObjectInfo
	doc  *IndexDoc
}

type indexDocReadFunc func(ctx context.Context, key string, size int64) ([]byte, error)

// loadActiveIndexDocs reads the index listing newest-first and returns only the
// documents that are not superseded by a newer one, plus the complete set of
// superseded keys. Old cumulative compacted indexes are skipped without being
// downloaded or parsed, keeping index loading bounded as remote compaction
// history grows. missing reports index objects that disappeared between List
// and Get (deleted by a concurrent compaction); callers must re-list and retry
// so they pick up the durable superseding index that replaced them.
func loadActiveIndexDocs(ctx context.Context, infos []store.ObjectInfo, cipher *furlcrypto.Cipher, read indexDocReadFunc) (docs []parsedIndexDoc, superseded map[string]struct{}, missing int, err error) {
	sorted := append([]store.ObjectInfo(nil), infos...)
	sort.SliceStable(sorted, func(i, j int) bool { return newerInfo(sorted[i], sorted[j]) })
	superseded = map[string]struct{}{}
	for i := 0; i < len(sorted); {
		batchTime := sorted[i].LastModified
		j := i
		for j < len(sorted) && sorted[j].LastModified.Equal(batchTime) {
			j++
		}
		// Documents sharing one timestamp are all read (minus those already
		// superseded earlier in the batch) so a supersedes edge between
		// same-timestamp documents is still observed before older docs skip.
		for k := i; k < j; k++ {
			info := sorted[k]
			if _, covered := superseded[info.Key]; covered {
				continue
			}
			data, rerr := read(ctx, info.Key, info.Size)
			if rerr != nil {
				if errors.Is(rerr, store.ErrNotFound) {
					return nil, nil, 1, nil
				}
				return nil, nil, 0, rerr
			}
			doc, perr := ParseIndex(data, cipher)
			if perr != nil {
				return nil, nil, 0, fmt.Errorf("history: parse %s: %w", info.Key, perr)
			}
			for _, k := range doc.Supersedes {
				superseded[k] = struct{}{}
			}
			docs = append(docs, parsedIndexDoc{info: info, doc: doc})
		}
		i = j
	}
	return docs, superseded, 0, nil
}

// CleanupSupersededIndexes deletes history index objects that active
// (non-superseded) documents already supersede. It is a lightweight
// space-reclamation pass for callers that cannot rewrite packs or do not need
// pack compaction. It expects an unencrypted store and returns the number of
// index objects deleted.
func CleanupSupersededIndexes(ctx context.Context, st store.Store) (int, error) {
	reader := storeIndexDocReader(st)
	var superseded map[string]struct{}
	for attempt := 0; ; attempt++ {
		infos, err := st.List(ctx, IndexesPrefix)
		if err != nil {
			return 0, err
		}
		var missing int
		_, superseded, missing, err = loadActiveIndexDocs(ctx, infos, nil, reader)
		if err != nil {
			return 0, err
		}
		if missing == 0 {
			break
		}
		if attempt >= 2 {
			return 0, fmt.Errorf("history: index listing kept referencing removed objects")
		}
	}
	deleted := 0
	for k := range superseded {
		if !strings.HasPrefix(k, IndexesPrefix) {
			continue
		}
		err := st.Delete(ctx, k)
		if err == nil {
			deleted++
		} else if !errors.Is(err, store.ErrNotFound) {
			return deleted, err
		}
	}
	return deleted, nil
}

func storeIndexDocReader(st store.Store) indexDocReadFunc {
	return func(ctx context.Context, key string, size int64) ([]byte, error) {
		rc, _, err := st.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		if size <= 0 || size > 1<<30 {
			return io.ReadAll(rc)
		}
		buf := make([]byte, 0, size)
		for {
			if len(buf) == cap(buf) {
				buf = append(buf, 0)[:len(buf)]
			}
			n, rerr := rc.Read(buf[len(buf):cap(buf)])
			buf = buf[:len(buf)+n]
			if rerr == io.EOF {
				return buf, nil
			}
			if rerr != nil {
				return nil, rerr
			}
		}
	}
}

// ActiveIndexFragmentCount counts active (non-superseded) uncompacted history
// index fragments without downloading superseded documents. It expects an
// unencrypted store (sealed indexes cannot be parsed without the repository
// cipher).
func ActiveIndexFragmentCount(ctx context.Context, st store.Store) (int, error) {
	reader := storeIndexDocReader(st)
	for attempt := 0; attempt < 3; attempt++ {
		infos, err := st.List(ctx, IndexesPrefix)
		if err != nil {
			return 0, err
		}
		docs, superseded, missing, derr := loadActiveIndexDocs(ctx, infos, nil, reader)
		if derr != nil {
			return 0, derr
		}
		if missing > 0 {
			continue
		}
		n := 0
		for _, d := range docs {
			if _, covered := superseded[d.info.Key]; covered {
				continue
			}
			if isCompactedIndexKey(d.info.Key) || len(d.doc.Supersedes) > 0 {
				continue
			}
			n++
		}
		return n, nil
	}
	return 0, fmt.Errorf("history: index listing kept referencing removed objects")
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
