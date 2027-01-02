package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

const (
	// IndexVersion is the history metadata index format version: v5 is the
	// sharded binary layout in index_codec.go (FURLHIDX with bucket pages,
	// optionally sealed whole) with kind code 6 for file-content records. v4 and
	// older indexes are rejected; clean-start buckets only (use RebuildIndex to
	// migrate a bucket from pack footers).
	IndexVersion     = 5
	compactThreshold = 8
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
//
// Skipping without reading a superseded document relies on the writer
// invariant that every superseding index lists all older documents it covers
// transitively (pkg/history's maybeCompactLocked and Compact both flatten
// Supersedes this way).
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
	// Refuse to publish an index whose pack records contain the same logical
	// key twice; decoders reject such indexes and a written bad index breaks
	// every subsequent reader.
	for i := range doc.Packs {
		p := &doc.Packs[i]
		if len(p.Entries) < 2 {
			continue
		}
		seen := make(map[string]struct{}, len(p.Entries))
		for _, e := range p.Entries {
			if _, dup := seen[e.Key]; dup {
				return "", nil, fmt.Errorf("history: duplicate entry %q in index pack %s", e.Key, p.PackHash)
			}
			seen[e.Key] = struct{}{}
		}
	}
	wire, err := encodeShardedIndex(doc, cipher != nil)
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
// are canonical sharded binary (FURLHIDX v4; see index_codec.go), optionally
// AEAD-sealed whole with DomainMeta/"history-index". Legacy v3/JSON indexes
// are rejected; use RebuildIndex to migrate a bucket from pack footers.
func ParseIndex(data []byte, cipher *furlcrypto.Cipher) (*IndexDoc, error) {
	opened, err := cipher.Open(furlcrypto.DomainMeta, "history-index", data)
	if err != nil {
		return nil, err
	}
	doc, err := decodeIndexBinary(opened)
	if err != nil {
		return nil, err
	}
	if err := validateIndexDoc(doc); err != nil {
		return nil, err
	}
	return doc, nil
}
