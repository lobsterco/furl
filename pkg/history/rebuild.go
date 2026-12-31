package history

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

// RebuildIndexOptions configures RebuildIndex.
type RebuildIndexOptions struct {
	// DeleteOld deletes every pre-existing index object after the rebuilt
	// cumulative index is durable (best-effort resumable migration cleanup).
	DeleteOld bool
	// DryRun computes and validates the rebuilt index without writing or
	// deleting anything.
	DryRun bool
}

// RebuildIndexReport summarizes one RebuildIndex call.
type RebuildIndexReport struct {
	Packs          int      `json:"packs"`
	Entries        int      `json:"entries"`
	IndexKey       string   `json:"index_key,omitempty"`
	IndexBytes     int64    `json:"index_bytes,omitempty"`
	OldIndexes     []string `json:"old_indexes,omitempty"`
	DeletedIndexes int      `json:"deleted_indexes"`
	DryRun         bool     `json:"dry_run,omitempty"`
}

const rebuildStableAttempts = 5

func (s *Store) listSortedIndexKeys(ctx context.Context) ([]string, error) {
	infos, err := s.base.List(ctx, IndexesPrefix)
	if err != nil {
		return nil, fmt.Errorf("history: list indexes: %w", err)
	}
	keys := make([]string, 0, len(infos))
	for _, info := range infos {
		keys = append(keys, info.Key)
	}
	sort.Strings(keys)
	return keys, nil
}

func (s *Store) listSortedPackInfos(ctx context.Context) ([]store.ObjectInfo, error) {
	infos, err := s.base.List(ctx, PacksPrefix)
	if err != nil {
		return nil, fmt.Errorf("history: list packs: %w", err)
	}
	packs := make([]store.ObjectInfo, 0, len(infos))
	for _, info := range infos {
		if strings.HasSuffix(info.Key, ".pack") {
			packs = append(packs, info)
		}
	}
	sort.Slice(packs, func(i, j int) bool { return packs[i].Key < packs[j].Key })
	return packs, nil
}

func sameIndexKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func samePackInfos(a, b []store.ObjectInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].Size != b[i].Size {
			return false
		}
	}
	return true
}

// RebuildIndex rebuilds the history metadata index from physical pack footers,
// publishing one cumulative FURLHIDX v4 index that supersedes every existing
// index object and (when DeleteOld is set) deleting the old indexes once the
// new one is durable. It is the write-only migration path for clean-start
// format bumps: it never reads old index documents (their readers are gone) and
// never rewrites logical metadata or packs. Re-running is safe and idempotent.
//
// The pack snapshot and the supersedes index snapshot are taken from separate
// listings, so RebuildIndex verifies both are stable across the footer reads
// and retries when a concurrent push/compaction changed them. Without that
// check, an index published for a pack written after the pack listing would be
// superseded (and deleted) while its pack's entries were missing from the
// rebuilt index, orphaning those members.
func (s *Store) RebuildIndex(ctx context.Context, opts RebuildIndexOptions) (*RebuildIndexReport, error) {
	cipher := s.getCipher()
	for attempt := 0; attempt < rebuildStableAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		idxBefore, err := s.listSortedIndexKeys(ctx)
		if err != nil {
			return nil, err
		}
		packsBefore, err := s.listSortedPackInfos(ctx)
		if err != nil {
			return nil, err
		}
		report := &RebuildIndexReport{DryRun: opts.DryRun}
		doc := IndexDoc{Version: IndexVersion}
		unstable := false
		for _, info := range packsBefore {
			hash := strings.TrimSuffix(strings.TrimPrefix(info.Key, PacksPrefix), ".pack")
			if !isValidPackHash(hash) || info.Size <= 0 {
				return nil, fmt.Errorf("history: invalid pack object %q", info.Key)
			}
			entries, ferr := ReadPackFooter(ctx, s.base, hash, info.Size, cipher)
			if ferr != nil {
				if errors.Is(ferr, store.ErrNotFound) && attempt < rebuildStableAttempts-1 {
					unstable = true
					break
				}
				return nil, fmt.Errorf("history: rebuild index from pack %s: %w", hash, ferr)
			}
			doc.Packs = append(doc.Packs, IndexPack{PackHash: hash, PackSize: info.Size, Entries: entries})
			report.Packs++
			report.Entries += len(entries)
		}
		if unstable {
			continue
		}
		idxAfter, err := s.listSortedIndexKeys(ctx)
		if err != nil {
			return nil, err
		}
		packsAfter, err := s.listSortedPackInfos(ctx)
		if err != nil {
			return nil, err
		}
		if !sameIndexKeys(idxBefore, idxAfter) || !samePackInfos(packsBefore, packsAfter) {
			if attempt == rebuildStableAttempts-1 {
				return nil, fmt.Errorf("history: rebuild index: packs/indexes kept changing concurrently; retry when writers are quiescent")
			}
			continue
		}
		for _, key := range idxAfter {
			doc.Supersedes = append(doc.Supersedes, key)
		}
		report.OldIndexes = append([]string(nil), idxAfter...)

		if opts.DryRun {
			// Validate representability and estimate the wire size without writing.
			wire, eerr := encodeShardedIndex(doc, cipher != nil)
			if eerr != nil {
				return nil, eerr
			}
			if cipher != nil {
				if wire, eerr = cipher.Seal(furlcrypto.DomainMeta, "history-index", wire); eerr != nil {
					return nil, eerr
				}
			}
			report.IndexBytes = int64(len(wire))
			return report, nil
		}
		key, wire, err := writeIndexObject(ctx, s.base, doc, "c-", cipher)
		if err != nil {
			return nil, err
		}
		report.IndexKey = key
		report.IndexBytes = int64(len(wire))

		if opts.DeleteOld {
			for _, old := range doc.Supersedes {
				if old == key || !strings.HasPrefix(old, IndexesPrefix) {
					continue
				}
				if derr := s.base.Delete(ctx, old); derr != nil && !errors.Is(derr, store.ErrNotFound) {
					return report, fmt.Errorf("history: delete superseded index %s: %w", old, derr)
				}
				report.DeletedIndexes++
			}
		}

		// Reset in-memory index state so the next access loads the rebuilt index.
		s.mu.Lock()
		s.loaded = false
		s.loadedIndexKeys = map[string]struct{}{}
		s.supersededIndexKey = map[string]struct{}{}
		s.indexDocs = nil
		s.entries = map[string]*location{}
		s.packOffsets = map[string]map[int64]*location{}
		s.packSizes = map[string]int64{}
		s.fragmentCount = 0
		s.lastRefresh = time.Time{}
		s.mu.Unlock()
		return report, nil
	}
	return nil, fmt.Errorf("history: rebuild index: packs/indexes kept changing concurrently; retry when writers are quiescent")
}
