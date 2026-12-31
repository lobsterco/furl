package history

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/lobsterco/furl/pkg/store"
	"golang.org/x/sync/errgroup"
)

const (
	// indexPrefixInitialRead is the speculative first range read for an
	// unencrypted v4 index object: large enough to cover the header, supersedes
	// strings, and sparse directory of typical indexes in one round trip.
	indexPrefixInitialRead = 8 << 10
	indexPageFetchParallel = 8
	// Adaptive bounds: when a lookup wave needs many buckets, or a descriptor
	// has already served many bucket pages, fall back to one whole-object read.
	// That keeps wide walks (manifest tree walks, maintenance) to one index GET
	// instead of up to 256 per-bucket range reads.
	indexLazyMaxBatchPages = 8
	indexLazyMaxDocPages   = 16
)

// indexDescriptor is one active index document with its metadata prefix and
// lazy bucket-page state. Descriptors are kept in canonical ingestion order
// (cumulative newest-first, then ordinary fragments newest-first) so a lazy
// bucket load reproduces the same key precedence as a full eager load.
type indexDescriptor struct {
	info          store.ObjectInfo
	key           string
	size          int64
	prefix        *indexPrefix
	cumulative    bool
	fullyLoaded   bool
	loadedBuckets map[uint16]struct{}
}

func newLoadedIndexDescriptor(info store.ObjectInfo, doc *IndexDoc, cumulative bool) *indexDescriptor {
	return &indexDescriptor{
		info:        info,
		key:         info.Key,
		size:        info.Size,
		prefix:      &indexPrefix{supersedes: doc.Supersedes, supersedesPacks: doc.SupersedesPacks},
		cumulative:  cumulative,
		fullyLoaded: true,
	}
}

func sortIndexDescriptors(descs []*indexDescriptor) {
	sort.SliceStable(descs, func(i, j int) bool {
		a, b := descs[i], descs[j]
		if a.cumulative != b.cumulative {
			return a.cumulative
		}
		return newerInfo(a.info, b.info)
	})
}

// readIndexPrefixLocked range-reads only the metadata prefix of an unencrypted
// v4 index object: header, supersedes lists, and page directory.
func (s *Store) readIndexPrefixLocked(ctx context.Context, info store.ObjectInfo) (*indexPrefix, error) {
	size := info.Size
	n := int64(indexPrefixInitialRead)
	if size > 0 && size < n {
		n = size
	}
	buf, err := readRangeAll(ctx, s.base, info.Key, 0, n)
	if err != nil {
		return nil, err
	}
	if len(buf) < indexHeaderSize {
		return nil, fmt.Errorf("%w: index too small", ErrCorruptPack)
	}
	if string(buf[:8]) != indexFormatMagic {
		return nil, fmt.Errorf("%w: bad index magic", ErrCorruptPack)
	}
	vr := &indexReader{data: buf, pos: 8}
	version, _ := vr.u32()
	if version != IndexVersion {
		return nil, fmt.Errorf("%w: unsupported index version %d", ErrCorruptPack, version)
	}
	r := &indexReader{data: buf, pos: 32}
	dirOffset, ok1 := r.u64()
	dirLen, ok2 := r.u32()
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("%w: truncated index header", ErrCorruptPack)
	}
	if dirOffset < indexHeaderSize || dirOffset > maxIndexObjectBytes || dirLen > indexBucketCount*indexDirRecord {
		return nil, fmt.Errorf("%w: invalid index directory bounds", ErrCorruptPack)
	}
	prefixLen := int64(dirOffset) + int64(dirLen)
	if prefixLen > maxIndexObjectBytes {
		return nil, fmt.Errorf("%w: index prefix too large", ErrCorruptPack)
	}
	if size > 0 && prefixLen > size {
		return nil, fmt.Errorf("%w: index prefix exceeds object size", ErrCorruptPack)
	}
	if int64(len(buf)) < prefixLen {
		rest, rerr := readRangeAll(ctx, s.base, info.Key, int64(len(buf)), prefixLen-int64(len(buf)))
		if rerr != nil {
			return nil, rerr
		}
		buf = append(buf, rest...)
	}
	if int64(len(buf)) > prefixLen {
		buf = buf[:prefixLen]
	}
	return parseIndexPrefix(buf)
}

// loadIndexDescriptorsLocked reads the metadata of active index documents in
// info order (sorted newest-first in equal-timestamp batches so same-time
// supersedes edges are observed). Unencrypted repositories read only prefixes;
// encrypted repositories must read and decrypt whole documents (sealed-whole)
// and fully ingest their entries.
func (s *Store) loadIndexDescriptorsLocked(ctx context.Context, infos []store.ObjectInfo) (descs []*indexDescriptor, superseded map[string]struct{}, missing int, err error) {
	if s.cipher != nil {
		return s.loadEncryptedIndexDescriptorsLocked(ctx, infos)
	}
	sorted := append([]store.ObjectInfo(nil), infos...)
	sort.SliceStable(sorted, func(i, j int) bool { return newerInfo(sorted[i], sorted[j]) })
	superseded = map[string]struct{}{}
	active := make([]*indexDescriptor, 0, len(sorted))
	for i := 0; i < len(sorted); {
		batchTime := sorted[i].LastModified
		j := i
		for j < len(sorted) && sorted[j].LastModified.Equal(batchTime) {
			j++
		}
		for k := i; k < j; k++ {
			info := sorted[k]
			if _, covered := superseded[info.Key]; covered {
				continue
			}
			prefix, perr := s.readIndexPrefixLocked(ctx, info)
			if perr != nil {
				if errors.Is(perr, store.ErrNotFound) {
					return nil, nil, 1, nil
				}
				return nil, nil, 0, perr
			}
			for _, key := range prefix.supersedes {
				superseded[key] = struct{}{}
			}
			cumulative := isCompactedIndexKey(info.Key) || len(prefix.supersedes) > 0
			active = append(active, &indexDescriptor{
				info:          info,
				key:           info.Key,
				size:          info.Size,
				prefix:        prefix,
				cumulative:    cumulative,
				loadedBuckets: map[uint16]struct{}{},
			})
		}
		i = j
	}
	// Descriptors in canonical ingestion order: cumulative newest-first, then
	// ordinary newest-first.
	cumulative := make([]*indexDescriptor, 0, len(active))
	ordinary := make([]*indexDescriptor, 0, len(active))
	for _, d := range active {
		if d.cumulative {
			cumulative = append(cumulative, d)
		} else {
			ordinary = append(ordinary, d)
		}
	}
	sort.SliceStable(cumulative, func(i, j int) bool { return newerInfo(cumulative[i].info, cumulative[j].info) })
	sort.SliceStable(ordinary, func(i, j int) bool { return newerInfo(ordinary[i].info, ordinary[j].info) })
	descs = append(cumulative, ordinary...)
	return descs, superseded, 0, nil
}

// loadEncryptedIndexDescriptorsLocked is the sealed-whole path: whole-object
// reads only (no ranged prefix/page reads) with entries ingested eagerly.
func (s *Store) loadEncryptedIndexDescriptorsLocked(ctx context.Context, infos []store.ObjectInfo) (descs []*indexDescriptor, superseded map[string]struct{}, missing int, err error) {
	docs, superseded, missing, err := loadActiveIndexDocs(ctx, infos, s.cipher, func(ctx context.Context, key string, size int64) ([]byte, error) {
		return s.readRawSizedLocked(ctx, key, size)
	})
	if err != nil || missing > 0 {
		return nil, superseded, missing, err
	}
	var cumulative, ordinary []parsedIndexDoc
	for _, pd := range docs {
		if _, covered := superseded[pd.info.Key]; covered {
			continue
		}
		if isCompactedIndexKey(pd.info.Key) || len(pd.doc.Supersedes) > 0 {
			cumulative = append(cumulative, pd)
		} else {
			ordinary = append(ordinary, pd)
		}
	}
	sort.SliceStable(cumulative, func(i, j int) bool { return newerInfo(cumulative[i].info, cumulative[j].info) })
	sort.SliceStable(ordinary, func(i, j int) bool { return newerInfo(ordinary[i].info, ordinary[j].info) })
	for _, pd := range cumulative {
		s.ingestDocLocked(pd.doc, pd.info.LastModified, true)
		descs = append(descs, newLoadedIndexDescriptor(pd.info, pd.doc, true))
	}
	for _, pd := range ordinary {
		s.ingestDocLocked(pd.doc, pd.info.LastModified, false)
		descs = append(descs, newLoadedIndexDescriptor(pd.info, pd.doc, false))
	}
	return descs, superseded, 0, nil
}

// ensureKeyPagesLocked loads missing bucket pages covering keys from all active
// descriptors. Pages are fetched concurrently and ingested in descriptor order
// so key precedence matches a full eager load.
func (s *Store) ensureKeyPagesLocked(ctx context.Context, keys []string) error {
	if len(s.indexDocs) == 0 || len(keys) == 0 {
		return nil
	}
	bucketSet := map[uint16]struct{}{}
	for _, key := range keys {
		if _, ok := s.entries[key]; ok {
			continue
		}
		_, hash, ok := ParseLogicalKey(key)
		if !ok {
			continue
		}
		bucketSet[logicalBucket(hash)] = struct{}{}
	}
	if len(bucketSet) == 0 {
		return nil
	}
	buckets := make([]uint16, 0, len(bucketSet))
	for b := range bucketSet {
		buckets = append(buckets, b)
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i] < buckets[j] })
	type pageTask struct {
		meta indexPageMeta
	}
	type docTask struct {
		desc      *indexDescriptor
		full      bool
		pageMetas []pageTask
	}
	var docTasks []docTask
	for _, desc := range s.indexDocs {
		if desc.fullyLoaded {
			continue
		}
		var metas []pageTask
		for _, b := range buckets {
			if _, done := desc.loadedBuckets[b]; done {
				continue
			}
			meta, ok := desc.prefix.pageFor(b)
			if !ok {
				desc.loadedBuckets[b] = struct{}{}
				continue
			}
			metas = append(metas, pageTask{meta: meta})
		}
		if len(metas) == 0 {
			continue
		}
		if len(metas) > indexLazyMaxBatchPages || len(desc.loadedBuckets)+len(metas) > indexLazyMaxDocPages {
			docTasks = append(docTasks, docTask{desc: desc, full: true})
			continue
		}
		docTasks = append(docTasks, docTask{desc: desc, pageMetas: metas})
	}
	if len(docTasks) == 0 {
		return nil
	}
	type taskResult struct {
		doc   *IndexDoc
		pages [][]IndexPack
	}
	results := make([]taskResult, len(docTasks))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(indexPageFetchParallel)
	for di := range docTasks {
		di := di
		dt := docTasks[di]
		if dt.full {
			g.Go(func() error {
				data, rerr := s.readRawSizedLocked(gctx, dt.desc.key, dt.desc.size)
				if rerr != nil {
					return rerr
				}
				doc, derr := decodeIndexBinary(data)
				if derr != nil {
					return derr
				}
				if verr := validateIndexDoc(doc); verr != nil {
					return verr
				}
				results[di].doc = doc
				return nil
			})
			continue
		}
		results[di].pages = make([][]IndexPack, len(dt.pageMetas))
		for pi := range dt.pageMetas {
			pi := pi
			meta := dt.pageMetas[pi].meta
			g.Go(func() error {
				data, rerr := readRangeAll(gctx, s.base, dt.desc.key, meta.offset, int64(meta.storedLen))
				if rerr != nil {
					return rerr
				}
				if len(data) != meta.storedLen {
					return fmt.Errorf("%w: short index page read (%d/%d bytes)", ErrCorruptPack, len(data), meta.storedLen)
				}
				packs, perr := decodeIndexPage(data, meta)
				if perr != nil {
					return perr
				}
				results[di].pages[pi] = packs
				return nil
			})
		}
	}
	if err := g.Wait(); err != nil {
		return fmt.Errorf("history: load index page: %w", err)
	}
	for di, dt := range docTasks {
		if dt.full {
			s.ingestDocLocked(results[di].doc, dt.desc.info.LastModified, dt.desc.cumulative)
			dt.desc.fullyLoaded = true
			continue
		}
		for pi, pt := range dt.pageMetas {
			doc := &IndexDoc{Version: IndexVersion, Packs: results[di].pages[pi]}
			s.ingestDocLocked(doc, dt.desc.info.LastModified, dt.desc.cumulative)
			dt.desc.loadedBuckets[pt.meta.bucket] = struct{}{}
		}
	}
	return nil
}

// materializeDescriptorLocked reads one descriptor's whole object, decodes and
// validates every page, and ingests all of its entries.
func (s *Store) materializeDescriptorLocked(ctx context.Context, desc *indexDescriptor) error {
	if desc.fullyLoaded {
		return nil
	}
	data, err := s.readRawSizedLocked(ctx, desc.key, desc.size)
	if err != nil {
		return err
	}
	doc, derr := decodeIndexBinary(data)
	if derr != nil {
		return derr
	}
	if verr := validateIndexDoc(doc); verr != nil {
		return verr
	}
	s.ingestDocLocked(doc, desc.info.LastModified, desc.cumulative)
	desc.fullyLoaded = true
	return nil
}

// ensureAllPagesLocked fully materializes every active unencrypted index
// descriptor (whole-object reads) for listing and maintenance operations that
// genuinely need every entry.
func (s *Store) ensureAllPagesLocked(ctx context.Context) error {
	for _, desc := range s.indexDocs {
		if desc.fullyLoaded {
			continue
		}
		if err := s.materializeDescriptorLocked(ctx, desc); err != nil {
			return err
		}
	}
	return nil
}

// lookupLocationLocked resolves a logical metadata key through the active
// descriptors, lazily loading the key's bucket pages on a miss. A missing index
// object means another writer's compaction deleted the index we listed; refresh
// (re-listing active indexes) and retry once instead of failing the read.
func (s *Store) lookupLocationLocked(ctx context.Context, key string) (*location, bool, error) {
	if err := s.ensureLoadedLocked(ctx); err != nil {
		return nil, false, err
	}
	if loc, ok := s.entries[key]; ok {
		return loc, true, nil
	}
	if len(s.indexDocs) > 0 {
		err := s.ensureKeyPagesLocked(ctx, []string{key})
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				return nil, false, err
			}
			if rerr := s.refreshLocked(ctx); rerr != nil {
				return nil, false, rerr
			}
			if len(s.indexDocs) > 0 {
				if err2 := s.ensureKeyPagesLocked(ctx, []string{key}); err2 != nil && !errors.Is(err2, store.ErrNotFound) {
					return nil, false, err2
				}
			}
		}
	}
	loc, ok := s.entries[key]
	return loc, ok, nil
}

// resetIndexDocsLocked installs a freshly written in-memory document as the
// only active index (used by pack compaction, which publishes a cumulative
// index covering every active pack).
func (s *Store) resetIndexDocsLocked(key string, size int64, doc *IndexDoc, modified time.Time, cumulative bool) {
	s.entries = map[string]*location{}
	s.packOffsets = map[string]map[int64]*location{}
	s.packSizes = map[string]int64{}
	for _, k := range doc.Supersedes {
		s.supersededIndexKey[k] = struct{}{}
	}
	s.ingestDocLocked(doc, modified, true)
	info := store.ObjectInfo{Key: key, Size: size, LastModified: modified}
	s.indexDocs = []*indexDescriptor{newLoadedIndexDescriptor(info, doc, cumulative)}
	s.loaded = true
}
