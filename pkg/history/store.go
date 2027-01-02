package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
	"golang.org/x/sync/errgroup"
)

type location struct {
	Entry
	PackHash string
	modTime  time.Time
}

type pendingObject struct {
	kind    string
	hash    string
	plain   []byte
	wire    []byte
	opaque  bool
	etag    string
	created time.Time
}

func (p pendingObject) size() int64 {
	if p.opaque {
		return int64(len(p.wire))
	}
	return int64(len(p.plain))
}

const (
	defaultCoalesceGap = 64 << 10
	defaultCoalesceMax = 4 << 20
)

// Store wraps an underlying store.Store, transparently packing immutable
// history metadata under history/packs/ and resolving logical metadata keys
// (commits/, manifests/, dirs/, locs/, logs/) through the history index.
// All other keys (config.json, keys/, refs/, events/, chunks/, ...) pass
// through unchanged.
type Store struct {
	base store.Store

	mu          sync.Mutex
	cipher      *furlcrypto.Cipher
	targetBytes int64

	loaded             bool
	loadedIndexKeys    map[string]struct{}
	supersededIndexKey map[string]struct{}
	indexDocs          []*indexDescriptor
	entries            map[string]*location
	packOffsets        map[string]map[int64]*location
	packSizes          map[string]int64
	tombstones         map[string]struct{}
	fragmentCount      int
	pending            map[string]pendingObject
	pendingBytes       int64
	lastRefresh        time.Time
	missSuppressed     bool

	memberCache *byteLRU
	rangeCache  *byteLRU
	diskCache   *diskCache
	coalesceGap int64
	coalesceMax int64

	// locArena bump-allocates location records so ingesting a large cumulative
	// index does not issue one heap allocation per member. Pointers into a
	// chunk stay valid because chunks are never grown past their capacity.
	locArena []location
}

const locationArenaChunk = 4096

// newLocationLocked returns a location stored in the arena. Callers hold s.mu.
func (s *Store) newLocationLocked(entry Entry, packHash string) *location {
	if len(s.locArena) == cap(s.locArena) {
		s.locArena = make([]location, 0, locationArenaChunk)
	}
	s.locArena = append(s.locArena, location{Entry: entry, PackHash: packHash})
	return &s.locArena[len(s.locArena)-1]
}

var _ store.Store = (*Store)(nil)
var _ store.PlainObjectWriter = (*Store)(nil)
var _ store.PlainObjectReader = (*Store)(nil)
var _ store.PlainObjectSource = (*Store)(nil)
var _ store.BulkPrefetcher = (*Store)(nil)

// Wrap returns a history-pack-aware store over base.
func Wrap(base store.Store) *Store {
	return &Store{
		base:               base,
		targetBytes:        DefaultPackTargetBytes,
		loadedIndexKeys:    map[string]struct{}{},
		supersededIndexKey: map[string]struct{}{},
		entries:            map[string]*location{},
		packOffsets:        map[string]map[int64]*location{},
		packSizes:          map[string]int64{},
		tombstones:         map[string]struct{}{},
		pending:            map[string]pendingObject{},
		memberCache:        newByteLRU(DefaultMemberCacheBytes),
		rangeCache:         newByteLRU(DefaultRangeCacheBytes),
		coalesceGap:        defaultCoalesceGap,
		coalesceMax:        defaultCoalesceMax,
	}
}

// SetCipher sets the cipher used to seal/read pack footers, indexes, and
// member payloads.
func (s *Store) SetCipher(cipher *furlcrypto.Cipher) {
	s.mu.Lock()
	s.cipher = cipher
	s.mu.Unlock()
}

func (s *Store) getCipher() *furlcrypto.Cipher {
	s.mu.Lock()
	c := s.cipher
	s.mu.Unlock()
	return c
}

// SetTargetBytes sets the pack flush target, clamped to supported bounds.
func (s *Store) SetTargetBytes(n int64) {
	if n <= 0 {
		return
	}
	if n < MinPackTargetBytes {
		n = MinPackTargetBytes
	}
	if n > MaxPackTargetBytes {
		n = MaxPackTargetBytes
	}
	s.mu.Lock()
	s.targetBytes = n
	s.mu.Unlock()
}

// SetCacheLimits bounds the in-memory decoded-member and raw-range caches.
func (s *Store) SetCacheLimits(memberBytes, rangeBytes int64) {
	s.memberCache.setMax(memberBytes)
	s.rangeCache.setMax(rangeBytes)
}

// SetCacheDir enables a bounded on-disk decoded-member cache rooted at dir.
func (s *Store) SetCacheDir(dir string, maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = DefaultDiskCacheBytes
	}
	s.diskCache = newDiskCache(dir, maxBytes)
}

// SetCoalesce tunes range coalescing for PrefetchObjects: spans separated by
// at most gapBytes with a merged size of at most maxRangeBytes are read in one
// range GET.
func (s *Store) SetCoalesce(gapBytes, maxRangeBytes int64) {
	if gapBytes < 0 {
		gapBytes = 0
	}
	if maxRangeBytes <= 0 {
		maxRangeBytes = defaultCoalesceMax
	}
	s.coalesceGap = gapBytes
	s.coalesceMax = maxRangeBytes
}

// Unwrap exposes the underlying physical store for maintenance/copying.
func (s *Store) Unwrap() store.Store { return s.base }

// Unsynced keeps the same buffered pack writer; history pack flushes already
// coalesce many objects into one canonical file.
func (s *Store) Unsynced() store.Store { return s }

func isMetadataPrefix(prefix string) bool {
	for _, mp := range []string{commitKeyPrefix, "manifests/", "files/", "dirs/", "locs/", "logs/"} {
		if strings.HasPrefix(prefix, mp) {
			return true
		}
	}
	return false
}

func mayIncludeMetadata(prefix string) bool {
	if prefix == "" {
		return true
	}
	for _, mp := range []string{commitKeyPrefix, "manifests/", "files/", "dirs/", "locs/", "logs/"} {
		if strings.HasPrefix(mp, prefix) || strings.HasPrefix(prefix, mp) {
			return true
		}
	}
	return false
}

func isPhysicalOrControlPrefix(prefix string) bool {
	for _, p := range []string{"chunks/", "history/", "refs/", "keys/", "events/"} {
		if strings.HasPrefix(prefix, p) {
			return true
		}
	}
	return false
}

func hashHex(data []byte) string {
	sum := blake3.Sum256(data)
	return fmt.Sprintf("%x", sum[:])
}

func (s *Store) ensureLoadedLocked(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	return s.refreshLocked(ctx)
}

func (s *Store) refreshTombstonesLocked(ctx context.Context) error {
	infos, err := s.base.List(ctx, TombstonesPrefix)
	if err != nil {
		return err
	}
	for _, info := range infos {
		key := strings.TrimPrefix(info.Key, TombstonesPrefix)
		if key != "" {
			s.tombstones[key] = struct{}{}
		}
	}
	return nil
}

func (s *Store) ingestDocLocked(doc *IndexDoc, modified time.Time, prefer bool) {
	for _, k := range doc.Supersedes {
		if s.supersededIndexKey != nil {
			s.supersededIndexKey[k] = struct{}{}
		}
	}
	for _, p := range doc.Packs {
		if p.PackSize > 0 {
			s.packSizes[p.PackHash] = p.PackSize
		}
		offs := s.packOffsets[p.PackHash]
		if offs == nil {
			offs = make(map[int64]*location, len(p.Entries))
			s.packOffsets[p.PackHash] = offs
		}
		for _, e := range p.Entries {
			entry := e
			loc := offs[e.Offset]
			if loc == nil || loc.Key != entry.Key || loc.Hash != entry.Hash {
				loc = s.newLocationLocked(entry, p.PackHash)
				offs[e.Offset] = loc
			}
			if _, exists := s.entries[e.Key]; exists && !prefer {
				continue
			}
			if !modified.IsZero() {
				loc.modTime = modified
			}
			s.entries[e.Key] = loc
		}
	}
}

// refreshTombstonesParallelLocked starts the tombstone listing so it overlaps
// the index listing/prefix reads (both are independent R2 round-trips). The
// returned channel carries the discovered tombstone keys; callers must receive
// from it and apply the keys after the index refresh finishes.
func (s *Store) listTombstoneKeysLocked(ctx context.Context, out chan<- tombstoneListResult) {
	infos, err := s.base.List(ctx, TombstonesPrefix)
	if err != nil {
		out <- tombstoneListResult{err: err}
		return
	}
	keys := make([]string, 0, len(infos))
	for _, info := range infos {
		if key := strings.TrimPrefix(info.Key, TombstonesPrefix); key != "" {
			keys = append(keys, key)
		}
	}
	out <- tombstoneListResult{keys: keys}
}

type tombstoneListResult struct {
	keys []string
	err  error
}

func (s *Store) refreshLocked(ctx context.Context) error {
	tombCh := make(chan tombstoneListResult, 1)
	go s.listTombstoneKeysLocked(ctx, tombCh)
	err := s.refreshIndexStateLocked(ctx)
	tomb := <-tombCh
	if err != nil {
		return err
	}
	if tomb.err != nil {
		return tomb.err
	}
	for _, key := range tomb.keys {
		s.tombstones[key] = struct{}{}
	}
	return nil
}

func (s *Store) refreshIndexStateLocked(ctx context.Context) error {
	var (
		infos      []store.ObjectInfo
		unseen     []store.ObjectInfo
		newDescs   []*indexDescriptor
		superseded map[string]struct{}
	)
	for attempt := 0; ; attempt++ {
		all, err := s.base.List(ctx, IndexesPrefix)
		if err != nil {
			return err
		}
		if len(all) == 0 {
			if !s.loaded {
				// Index loss recovery: rebuild the in-memory lookup from pack footers.
				if perr := s.rebuildFromPacksLocked(ctx); perr != nil {
					return perr
				}
			}
			s.loaded = true
			s.lastRefresh = time.Now()
			return nil
		}
		infos = all
		unseen = unseen[:0]
		for _, info := range infos {
			if _, seen := s.loadedIndexKeys[info.Key]; seen {
				continue
			}
			if _, covered := s.supersededIndexKey[info.Key]; covered {
				continue
			}
			unseen = append(unseen, info)
		}
		if len(unseen) == 0 {
			newDescs, superseded = nil, nil
			break
		}
		// Load only active documents: superseded cumulative indexes are skipped
		// without being downloaded (unencrypted v4 indexes range-read only their
		// metadata prefix; encrypted sealed-whole indexes are read whole), so
		// index loading cost tracks the active index set rather than the full
		// compaction history. A missing object means a concurrent compaction
		// removed an index after our List; re-list to pick up the superseding
		// index it published first.
		var missing int
		newDescs, superseded, missing, err = s.loadIndexDescriptorsLocked(ctx, unseen)
		if err != nil {
			return err
		}
		if missing == 0 && s.cipher == nil && len(s.entries) > 0 {
			// Once entries are populated, a newly published cumulative index must
			// override them eagerly (matching the old full-load refresh): its
			// prefer=true ingest replaces stale locations for keys whose old packs
			// another writer's compaction replaced. Initial cold loads stay lazy.
			for _, d := range newDescs {
				if !d.cumulative || len(d.prefix.supersedes) == 0 {
					continue
				}
				if merr := s.materializeDescriptorLocked(ctx, d); merr != nil {
					if errors.Is(merr, store.ErrNotFound) {
						missing = 1
						break
					}
					return merr
				}
			}
			if missing != 0 {
				newDescs, superseded = nil, nil
			}
		}
		if missing == 0 {
			break
		}
		if attempt >= 2 {
			return fmt.Errorf("history: index listing kept referencing removed objects")
		}
	}
	for k := range superseded {
		s.supersededIndexKey[k] = struct{}{}
	}
	for _, info := range unseen {
		if _, covered := s.supersededIndexKey[info.Key]; covered {
			s.loadedIndexKeys[info.Key] = struct{}{}
		}
	}
	kept := make([]*indexDescriptor, 0, len(s.indexDocs)+len(newDescs))
	for _, d := range s.indexDocs {
		if _, covered := s.supersededIndexKey[d.key]; covered {
			continue
		}
		kept = append(kept, d)
	}
	for _, d := range newDescs {
		s.loadedIndexKeys[d.key] = struct{}{}
		kept = append(kept, d)
	}
	sortIndexDescriptors(kept)
	s.indexDocs = kept
	if !s.loaded {
		count := 0
		for _, d := range kept {
			if !d.cumulative {
				count++
			}
		}
		s.fragmentCount = count
	}
	s.loaded = true
	s.lastRefresh = time.Now()
	return nil
}

func (s *Store) rebuildFromPacksLocked(ctx context.Context) error {
	infos, err := s.base.List(ctx, PacksPrefix)
	if err != nil {
		return err
	}
	for _, info := range infos {
		if !strings.HasSuffix(info.Key, ".pack") {
			continue
		}
		hash := strings.TrimSuffix(strings.TrimPrefix(info.Key, PacksPrefix), ".pack")
		s.packSizes[hash] = info.Size
		entries, err := ReadPackFooter(ctx, s.base, hash, info.Size, s.cipher)
		if err != nil {
			return err
		}
		doc := &IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: hash, PackSize: info.Size, Entries: entries}}}
		s.ingestDocLocked(doc, info.LastModified, false)
	}
	return nil
}

func (s *Store) readRawLocked(ctx context.Context, key string) ([]byte, error) {
	return s.readRawSizedLocked(ctx, key, 0)
}

// readRawSizedLocked reads a whole object, using size as an allocation hint
// when known (index objects are multi-megabyte and otherwise copied repeatedly
// while io.ReadAll grows its buffer).
func (s *Store) readRawSizedLocked(ctx context.Context, key string, size int64) ([]byte, error) {
	rc, _, err := s.base.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	const maxHint = 1 << 30
	if size <= 0 || size > maxHint {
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

// Refresh reloads any newly published history index fragments/tombstones from
// the underlying store. Call after another writer uploads history packs.
func (s *Store) Refresh(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		// Force re-list even if loaded.
		s.lastRefresh = time.Time{}
	}
	return s.refreshLocked(ctx)
}

func (s *Store) flushPendingLocked(ctx context.Context) error {
	if len(s.pending) == 0 {
		return nil
	}
	keys := make([]string, 0, len(s.pending))
	for k := range s.pending {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	members := make([]packMember, 0, len(keys))
	revived := make([]string, 0)
	for _, k := range keys {
		p := s.pending[k]
		members = append(members, packMember{
			key:    k,
			kind:   p.kind,
			hash:   p.hash,
			plain:  p.plain,
			wire:   p.wire,
			opaque: p.opaque,
		})
		if _, tomb := s.tombstones[k]; tomb {
			revived = append(revived, k)
		}
	}
	raw, info, err := encodePack(members, s.cipher)
	if err != nil {
		return err
	}
	packKey := PacksPrefix + info.PackHash + ".pack"
	if _, err := s.base.PutIfAbsent(ctx, packKey, bytes.NewReader(raw)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return fmt.Errorf("history: write pack %s: %w", info.PackHash, err)
	}
	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: info.Entries}}}
	idxKey, idxWire, err := writeIndexObject(ctx, s.base, doc, "", s.cipher)
	if err != nil {
		return fmt.Errorf("history: write index for %s: %w", info.PackHash, err)
	}
	now := time.Now().UTC()
	// Revived keys become visible again; remove the matching tombstone marker.
	for _, k := range revived {
		delete(s.tombstones, k)
		if err := s.base.Delete(ctx, TombstonesPrefix+k); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("history: clear tombstone %s: %w", k, err)
		}
	}
	s.ingestDocLocked(&doc, now, false)
	// Newly flushed members (including revived keys that were tombstoned but
	// still present in s.entries from an older pack) must point at the new pack.
	// LastModified semantics match the previous modTimes map: fresh members use
	// the flush time (ingestDocLocked assigned it), revived keys keep the
	// pending object's creation time.
	for _, e := range info.Entries {
		loc := s.packOffsets[info.PackHash][e.Offset]
		if loc == nil {
			continue
		}
		prev := s.entries[e.Key]
		s.entries[e.Key] = loc
		if prev != nil && prev != loc {
			if p, ok := s.pending[e.Key]; ok && !p.created.IsZero() {
				loc.modTime = p.created
			}
		} else if loc.modTime.IsZero() {
			loc.modTime = now
		}
	}
	s.loadedIndexKeys[idxKey] = struct{}{}
	s.indexDocs = append(s.indexDocs, newLoadedIndexDescriptor(
		store.ObjectInfo{Key: idxKey, Size: int64(len(idxWire)), LastModified: now}, &doc, false))
	sortIndexDescriptors(s.indexDocs)
	s.fragmentCount++
	s.pending = map[string]pendingObject{}
	s.pendingBytes = 0
	if s.fragmentCount >= compactThreshold {
		// Best-effort: index compaction must never make a successful flush fail.
		// Local flushes keep superseded fragments (push uploads non-c-* fragments
		// and skips local c-* indexes, so deleting fragments here would leave the
		// remote without an index covering the flushed packs); remote compaction
		// (MaybeCompact) reclaims them instead.
		_ = s.maybeCompactLocked(ctx, false)
	}
	return nil
}

// Flush writes all buffered history metadata to immutable pack(s) and index
// fragment(s). Call at operation boundaries (commit, merge, import, backfill)
// before advancing refs so canonical objects are durable first.
func (s *Store) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushPendingLocked(ctx)
}

// MaybeCompact opportunistically merges index fragments into a compacted index
// when enough uncompacted fragments exist. Unencrypted indexes are deterministic;
// encrypted indexes use randomized AEAD sealing (readers tolerate multiple).
func (s *Store) MaybeCompact(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		if err := s.ensureLoadedLocked(ctx); err != nil {
			return err
		}
	}
	return s.maybeCompactLocked(ctx, true)
}

func (s *Store) maybeCompactLocked(ctx context.Context, deleteSuperseded bool) error {
	var (
		infos      []store.ObjectInfo
		docs       []parsedIndexDoc
		superseded map[string]struct{}
	)
	for attempt := 0; ; attempt++ {
		all, err := s.base.List(ctx, IndexesPrefix)
		if err != nil {
			return err
		}
		infos = all
		var missing int
		docs, superseded, missing, err = loadActiveIndexDocs(ctx, infos, s.cipher, func(ctx context.Context, key string, size int64) ([]byte, error) {
			return s.readRawSizedLocked(ctx, key, size)
		})
		if err != nil {
			return err
		}
		if missing == 0 {
			break
		}
		if attempt >= 2 {
			return fmt.Errorf("history: index listing kept referencing removed objects")
		}
	}
	if deleteSuperseded {
		// Reclaim documents already superseded by active indexes (bounded remote
		// index listing), even when no new compaction batch is needed.
		for k := range superseded {
			if strings.HasPrefix(k, IndexesPrefix) {
				_ = s.base.Delete(ctx, k)
			}
		}
	}
	uncompactedCount := 0
	packsByHash := map[string]IndexPack{}
	supersedesSet := map[string]struct{}{}
	for k := range superseded {
		supersedesSet[k] = struct{}{}
	}
	for _, pd := range docs {
		if _, covered := superseded[pd.info.Key]; covered {
			continue
		}
		supersedesSet[pd.info.Key] = struct{}{}
		if !isCompactedIndexKey(pd.info.Key) && len(pd.doc.Supersedes) == 0 {
			uncompactedCount++
		}
		for _, p := range pd.doc.Packs {
			existing, ok := packsByHash[p.PackHash]
			if !ok {
				existing = IndexPack{PackHash: p.PackHash, PackSize: p.PackSize}
			}
			// Dedupe entries within the same pack (multiple index docs may list
			// the same pack) but keep all packs' entries even when logical keys
			// repeat across packs: delta bases must remain addressable.
			seen := map[int64]struct{}{}
			for _, e := range existing.Entries {
				seen[e.Offset] = struct{}{}
			}
			for _, e := range p.Entries {
				if _, dup := seen[e.Offset]; dup {
					continue
				}
				seen[e.Offset] = struct{}{}
				existing.Entries = append(existing.Entries, e)
			}
			if p.PackSize > 0 {
				existing.PackSize = p.PackSize
			}
			packsByHash[p.PackHash] = existing
		}
	}
	if uncompactedCount < compactThreshold || len(packsByHash) == 0 {
		return nil
	}
	packHashes := make([]string, 0, len(packsByHash))
	for h := range packsByHash {
		packHashes = append(packHashes, h)
	}
	sort.Strings(packHashes)
	supersedes := make([]string, 0, len(supersedesSet))
	for k := range supersedesSet {
		supersedes = append(supersedes, k)
	}
	sort.Strings(supersedes)
	doc := IndexDoc{Version: IndexVersion, Supersedes: supersedes}
	for _, h := range packHashes {
		ip := packsByHash[h]
		sort.Slice(ip.Entries, func(i, j int) bool { return ip.Entries[i].Key < ip.Entries[j].Key })
		doc.Packs = append(doc.Packs, ip)
	}
	key, wire, err := writeIndexObject(ctx, s.base, doc, "c-", s.cipher)
	if err != nil {
		return err
	}
	s.loadedIndexKeys[key] = struct{}{}
	for _, k := range supersedes {
		s.supersededIndexKey[k] = struct{}{}
		// Skip re-fetching documents this new cumulative index supersedes.
		if _, loaded := s.loadedIndexKeys[k]; !loaded {
			s.loadedIndexKeys[k] = struct{}{}
		}
	}
	now := time.Now().UTC()
	s.ingestDocLocked(&doc, now, true)
	s.indexDocs = []*indexDescriptor{newLoadedIndexDescriptor(
		store.ObjectInfo{Key: key, Size: int64(len(wire)), LastModified: now}, &doc, true)}
	s.fragmentCount = 0
	if deleteSuperseded {
		// Best-effort deletion of superseded index objects once the new
		// cumulative index is durable. Readers re-list when a listed index
		// disappears, so deleting old cumulative indexes keeps remote index
		// listings bounded instead of accumulating one multi-megabyte index per
		// compaction.
		for _, k := range supersedes {
			if k == key || !strings.HasPrefix(k, IndexesPrefix) {
				continue
			}
			_ = s.base.Delete(ctx, k)
		}
	}
	return nil
}

// canonicalWire reconstructs the loose-object wire bytes for a logical member
// from its canonical plaintext (compression per kind + AEAD sealing).
func canonicalWire(kind, hash string, plain []byte, cipher *furlcrypto.Cipher) ([]byte, error) {
	out := plain
	if logicalCompressed(kind) {
		comp, err := zstdCompress(plain)
		if err != nil {
			return nil, err
		}
		out = comp
	}
	if cipher != nil {
		return cipher.Seal(furlcrypto.DomainMeta, aadFor(kind, hash), out)
	}
	return out, nil
}

// normalizeWire converts loose wire bytes for a logical key into canonical
// plaintext when possible. ok=false means the bytes are not a canonical
// compressed/sealed form for this kind and must be stored as opaque wire.
func normalizeWire(kind, hash string, data []byte, cipher *furlcrypto.Cipher) (plain []byte, ok bool) {
	if cipher != nil {
		opened, err := cipher.Open(furlcrypto.DomainMeta, aadFor(kind, hash), data)
		if err != nil {
			return nil, false
		}
		data = opened
	} else if furlcrypto.IsSealed(data) {
		return nil, false
	}
	if logicalCompressed(kind) {
		dec, err := zstdDecompress(data)
		if err != nil {
			return nil, false
		}
		return dec, true
	}
	return append([]byte(nil), data...), true
}

func (s *Store) checkPutLocked(key string) error {
	if err := s.ensureLoadedLocked(context.Background()); err != nil {
		return err
	}
	if _, pending := s.pending[key]; pending {
		return store.ErrAlreadyExists
	}
	if _, tomb := s.tombstones[key]; !tomb {
		_, exists, lerr := s.lookupLocationLocked(context.Background(), key)
		if lerr != nil {
			return lerr
		}
		if exists {
			return store.ErrAlreadyExists
		}
	}
	return nil
}

// PutPlainObject accepts canonical plaintext for a logical metadata object,
// letting the pack layer compress/delta/seal it directly.
func (s *Store) PutPlainObject(ctx context.Context, obj store.PlainObject) (string, error) {
	if err := store.ValidateKey(obj.Key); err != nil {
		return "", err
	}
	kind, hash, ok := ParseLogicalKey(obj.Key)
	if !ok {
		return "", fmt.Errorf("history: PutPlainObject requires logical metadata key %q", obj.Key)
	}
	wantCodec := store.CodecRaw
	if logicalCompressed(kind) {
		wantCodec = store.CodecZstd
	}
	if obj.Codec != wantCodec {
		return "", fmt.Errorf("history: %s codec %d does not match kind %s", obj.Key, obj.Codec, kind)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(ctx); err != nil {
		return "", err
	}
	if s.cipher != nil {
		if obj.AAD != aadFor(kind, hash) {
			return "", fmt.Errorf("history: %s AAD does not match kind/hash", obj.Key)
		}
	} else if obj.AAD != "" {
		return "", fmt.Errorf("history: %s sealed AAD provided to unencrypted repository", obj.Key)
	}
	if _, pending := s.pending[obj.Key]; pending {
		return "", store.ErrAlreadyExists
	}
	if _, tomb := s.tombstones[obj.Key]; !tomb {
		_, exists, lerr := s.lookupLocationLocked(ctx, obj.Key)
		if lerr != nil {
			return "", lerr
		}
		if exists {
			return "", store.ErrAlreadyExists
		}
	}
	plain := append([]byte(nil), obj.Plain...)
	created := time.Now().UTC()
	s.pending[obj.Key] = pendingObject{
		kind:    kind,
		hash:    hash,
		plain:   plain,
		etag:    hashHex(plain),
		created: created,
	}
	s.pendingBytes += int64(len(plain))
	if s.pendingBytes >= s.targetBytes {
		if err := s.flushPendingLocked(ctx); err != nil {
			return "", err
		}
	}
	return hashHex(plain), nil
}

func (s *Store) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if err := store.ValidateKey(key); err != nil {
		return "", err
	}
	kind, hash, ok := ParseLogicalKey(key)
	if !ok {
		return s.base.PutIfAbsent(ctx, key, r)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(ctx); err != nil {
		return "", err
	}
	if _, pending := s.pending[key]; pending {
		return "", store.ErrAlreadyExists
	}
	if _, tomb := s.tombstones[key]; !tomb {
		_, exists, lerr := s.lookupLocationLocked(ctx, key)
		if lerr != nil {
			return "", lerr
		}
		if exists {
			return "", store.ErrAlreadyExists
		}
	}
	created := time.Now().UTC()
	p := pendingObject{kind: kind, hash: hash, etag: hashHex(data), created: created}
	if plain, ok := normalizeWire(kind, hash, data, s.cipher); ok {
		p.plain = plain
	} else {
		p.opaque = true
		p.wire = append([]byte(nil), data...)
	}
	s.pending[key] = p
	s.pendingBytes += p.size()
	if s.pendingBytes >= s.targetBytes {
		if err := s.flushPendingLocked(ctx); err != nil {
			return "", err
		}
	}
	return p.etag, nil
}

// GetPlainObject returns canonical plaintext plus codec/AAD metadata for a
// logical metadata key, enabling metadata-preserving copies between packed
// history stores without wire recompression.
func (s *Store) GetPlainObject(ctx context.Context, key string) (store.PlainObject, bool, error) {
	kind, hash, ok := ParseLogicalKey(key)
	if !ok {
		return store.PlainObject{}, false, nil
	}
	plain, ok, err := s.GetPlain(ctx, key, s.getCipher())
	if err != nil || !ok {
		return store.PlainObject{}, ok, err
	}
	codec := store.CodecRaw
	if logicalCompressed(kind) {
		codec = store.CodecZstd
	}
	aad := ""
	if s.getCipher() != nil {
		aad = aadFor(kind, hash)
	}
	return store.PlainObject{Key: key, Plain: plain, Codec: codec, AAD: aad}, true, nil
}

type metaResolution struct {
	pending    bool
	pendingObj pendingObject
	etag       string
	loc        *location
}

// resolveMetaLocked resolves a logical metadata key to either a buffered
// pending write or a pack location. It performs no pack-body I/O; callers
// release s.mu before issuing range reads so concurrent metadata reads run in
// parallel.
func (s *Store) resolveMetaLocked(ctx context.Context, key string, allowRefresh bool) (metaResolution, error) {
	if err := s.ensureLoadedLocked(ctx); err != nil {
		return metaResolution{}, err
	}
	if p, ok := s.pending[key]; ok {
		return metaResolution{pending: true, pendingObj: p, etag: p.etag}, nil
	}
	if _, tomb := s.tombstones[key]; tomb {
		return metaResolution{}, store.ErrNotFound
	}
	kind, _, _ := ParseLogicalKey(key)
	canonical := kind == KindCommit || kind == KindManifest || kind == KindRecipe || kind == KindFileContent
	loc, ok, lerr := s.lookupLocationLocked(ctx, key)
	if lerr != nil {
		return metaResolution{}, lerr
	}
	if !ok {
		if allowRefresh && (!s.missSuppressed || canonical) {
			// A remote index may have advanced since this wrapper loaded it (a
			// different client pushed). Always refresh canonical commit/manifest
			// misses; derived sidecars refresh once and then suppress repeated
			// miss-refreshes until a control-plane read signals a new state.
			if rerr := s.refreshLocked(ctx); rerr != nil {
				return metaResolution{}, rerr
			}
			if !canonical {
				s.missSuppressed = true
			}
			if p, pok := s.pending[key]; pok {
				return metaResolution{pending: true, pendingObj: p, etag: p.etag}, nil
			}
			loc, ok, lerr = s.lookupLocationLocked(ctx, key)
			if lerr != nil {
				return metaResolution{}, lerr
			}
			if !ok {
				return metaResolution{}, store.ErrNotFound
			}
		} else {
			return metaResolution{}, store.ErrNotFound
		}
	}
	if _, tomb := s.tombstones[key]; tomb {
		return metaResolution{}, store.ErrNotFound
	}
	return metaResolution{etag: loc.Hash, loc: loc}, nil
}

func (s *Store) readMetaPlain(ctx context.Context, key string) (res metaResolution, plain []byte, opaque bool, err error) {
	for attempt := 0; attempt < 2; attempt++ {
		s.mu.Lock()
		res, err = s.resolveMetaLocked(ctx, key, true)
		s.mu.Unlock()
		if err != nil {
			return metaResolution{}, nil, false, err
		}
		if res.pending {
			if res.pendingObj.opaque {
				return res, nil, true, nil
			}
			return res, res.pendingObj.plain, false, nil
		}
		plain, opaque, lerr := s.loadMemberPlain(ctx, res.loc.PackHash, res.loc, 0)
		if lerr == nil {
			s.mu.Lock()
			s.missSuppressed = false
			s.mu.Unlock()
			return res, plain, opaque, nil
		}
		if attempt > 0 {
			return metaResolution{}, nil, false, lerr
		}
		// A pack range read may fail because a newer index points elsewhere
		// (remote recompact/mirror/compaction deleted the old pack). Always
		// refresh once and retry if the location changed, even for non-canonical
		// sidecars whose miss-refresh was previously suppressed.
		s.mu.Lock()
		s.missSuppressed = false
		_ = s.refreshLocked(ctx)
		loc2, ok2, lerr2 := s.lookupLocationLocked(ctx, key)
		if lerr2 != nil {
			s.mu.Unlock()
			return metaResolution{}, nil, false, lerr2
		}
		if ok2 && (loc2.PackHash != res.loc.PackHash || loc2.Offset != res.loc.Offset || loc2.StoredLen != res.loc.StoredLen) {
			res.loc = loc2
			res.etag = loc2.Hash
			s.mu.Unlock()
			continue
		}
		s.mu.Unlock()
		return metaResolution{}, nil, false, lerr
	}
	return metaResolution{}, nil, false, store.ErrNotFound
}

// GetPlain returns canonical plaintext for a logical metadata key. ok is false
// when the key is not metadata or is stored opaquely (caller should fall back
// to Get).
func (s *Store) GetPlain(ctx context.Context, key string, cipher *furlcrypto.Cipher) ([]byte, bool, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, false, err
	}
	if _, _, ok := ParseLogicalKey(key); !ok {
		return nil, false, nil
	}
	if !sameCipher(cipher, s.getCipher()) {
		return nil, false, nil
	}
	res, plain, opaque, err := s.readMetaPlain(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if res.pending && res.pendingObj.opaque || opaque {
		return nil, false, nil
	}
	return plain, true, nil
}

func sameCipher(a, b *furlcrypto.Cipher) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.MasterKey() == b.MasterKey()
}

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, "", err
	}
	kind, hash, ok := ParseLogicalKey(key)
	if !ok {
		s.mu.Lock()
		s.missSuppressed = false
		s.mu.Unlock()
		return s.base.Get(ctx, key)
	}
	res, plain, opaque, err := s.readMetaPlain(ctx, key)
	if err != nil {
		return nil, "", err
	}
	if opaque {
		if res.pending {
			return io.NopCloser(bytes.NewReader(res.pendingObj.wire)), res.etag, nil
		}
		wire, werr := s.readOpaqueWire(ctx, key, res.loc)
		if werr != nil {
			return nil, "", werr
		}
		return io.NopCloser(bytes.NewReader(wire)), res.etag, nil
	}
	wire, err := canonicalWire(kind, hash, plain, s.getCipher())
	if err != nil {
		return nil, "", err
	}
	return io.NopCloser(bytes.NewReader(wire)), res.etag, nil
}

func (s *Store) readOpaqueWire(ctx context.Context, key string, loc *location) ([]byte, error) {
	data, err := s.readPackRange(ctx, loc.PackHash, loc.Offset, loc.StoredLen)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != loc.StoredLen {
		return nil, fmt.Errorf("%w: short read for %s (%d/%d bytes)", ErrCorruptPack, key, len(data), loc.StoredLen)
	}
	return data, nil
}

func (s *Store) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("store: negative range")
	}
	if _, _, ok := ParseLogicalKey(key); !ok {
		return s.base.GetRange(ctx, key, offset, length)
	}
	rc, _, err := s.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	if offset >= int64(len(data)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := offset + length
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	return io.NopCloser(bytes.NewReader(data[offset:end])), nil
}

// CompareAndSwap passes mutable/control CAS keys through; metadata is immutable
// and never CAS-updated.
func (s *Store) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	if _, _, ok := ParseLogicalKey(key); ok {
		return "", fmt.Errorf("history: metadata keys are immutable and cannot be CAS-updated")
	}
	return s.base.CompareAndSwap(ctx, key, expectedETag, r)
}

func (s *Store) collectMetaLocked(prefix string) []store.ObjectInfo {
	seen := map[string]struct{}{}
	out := make([]store.ObjectInfo, 0)
	for key, loc := range s.entries {
		if _, tomb := s.tombstones[key]; tomb {
			continue
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, store.ObjectInfo{
			Key:          key,
			Size:         loc.StoredLen,
			ETag:         loc.Hash,
			LastModified: loc.modTime,
		})
	}
	for key, p := range s.pending {
		if _, dup := seen[key]; dup {
			continue
		}
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		out = append(out, store.ObjectInfo{
			Key:          key,
			Size:         p.size(),
			ETag:         p.etag,
			LastModified: p.created,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (s *Store) listMetaLocked(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	if err := s.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
	// Listing a virtual metadata prefix enumerates every entry, so this path
	// materializes all active index pages (maintenance/backfill/CLI, never a
	// hot point lookup).
	if err := s.ensureAllPagesLocked(ctx); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if rerr := s.refreshLocked(ctx); rerr != nil {
			return nil, rerr
		}
		if err := s.ensureAllPagesLocked(ctx); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	out := s.collectMetaLocked(prefix)
	if len(out) == 0 && !s.missSuppressed {
		s.missSuppressed = true
		if err := s.refreshLocked(ctx); err != nil {
			return nil, err
		}
		if err := s.ensureAllPagesLocked(ctx); err != nil {
			return nil, err
		}
		out = s.collectMetaLocked(prefix)
	} else if len(out) > 0 {
		s.missSuppressed = false
	}
	return out, nil
}

func (s *Store) List(ctx context.Context, prefix string) ([]store.ObjectInfo, error) {
	if err := store.ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	if isMetadataPrefix(prefix) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.listMetaLocked(ctx, prefix)
	}
	if isPhysicalOrControlPrefix(prefix) || !mayIncludeMetadata(prefix) {
		s.mu.Lock()
		s.missSuppressed = false
		s.mu.Unlock()
		return s.base.List(ctx, prefix)
	}
	// Broader prefix (usually ""): union physical/control and virtual metadata.
	baseInfos, err := s.base.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	if !mayIncludeMetadata(prefix) {
		return baseInfos, nil
	}
	s.mu.Lock()
	metaInfos, merr := s.listMetaLocked(ctx, prefix)
	s.mu.Unlock()
	if merr != nil {
		return nil, merr
	}
	seen := map[string]struct{}{}
	for _, i := range baseInfos {
		seen[i.Key] = struct{}{}
	}
	out := append([]store.ObjectInfo(nil), baseInfos...)
	for _, i := range metaInfos {
		if _, dup := seen[i.Key]; !dup {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (s *Store) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	if err := store.ValidateKeyPrefix(prefix); err != nil {
		return nil, err
	}
	if mayIncludeMetadata(prefix) && !isPhysicalOrControlPrefix(prefix) {
		infos, err := s.List(ctx, prefix)
		if err != nil {
			return nil, err
		}
		out := infos[:0]
		for _, info := range infos {
			if info.Key > startAfter {
				out = append(out, info)
			}
		}
		return out, nil
	}
	return s.base.ListAfter(ctx, prefix, startAfter)
}

func (s *Store) Delete(ctx context.Context, key string) error {
	if err := store.ValidateKey(key); err != nil {
		return err
	}
	if _, _, ok := ParseLogicalKey(key); !ok {
		return s.base.Delete(ctx, key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	if p, ok := s.pending[key]; ok {
		delete(s.pending, key)
		s.pendingBytes -= p.size()
		if s.pendingBytes < 0 {
			s.pendingBytes = 0
		}
		return nil
	}
	_, exists, lerr := s.lookupLocationLocked(ctx, key)
	if lerr != nil {
		return lerr
	}
	if exists {
		s.tombstones[key] = struct{}{}
		if _, err := s.base.PutIfAbsent(ctx, TombstonesPrefix+key, strings.NewReader("1")); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			return err
		}
	}
	return nil
}

// Has reports whether a logical or physical key exists without reading bodies.
func (s *Store) Has(key string) bool {
	if _, _, ok := ParseLogicalKey(key); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := s.ensureLoadedLocked(context.Background()); err != nil {
			return false
		}
		if _, ok := s.pending[key]; ok {
			return true
		}
		if _, tomb := s.tombstones[key]; tomb {
			return false
		}
		_, ok, err := s.lookupLocationLocked(context.Background(), key)
		if err != nil {
			return false
		}
		return ok
	}
	if h, ok := s.base.(interface{ Has(string) bool }); ok {
		return h.Has(key)
	}
	rc, _, err := s.base.Get(context.Background(), key)
	if err != nil {
		return false
	}
	_ = rc.Close()
	return true
}

// SkipConditionalWriteProbe forwards the provider-specific conditional-write
// guarantee when the underlying store provides one.
func (s *Store) SkipConditionalWriteProbe() bool {
	if sk, ok := s.base.(store.ConditionalProbeSkipper); ok {
		return sk.SkipConditionalWriteProbe()
	}
	return false
}

// ProbeConditionalWrites forwards the conditional-write probe.
func (s *Store) ProbeConditionalWrites(ctx context.Context) error {
	if p, ok := s.base.(store.ConditionalProber); ok {
		return p.ProbeConditionalWrites(ctx)
	}
	return nil
}

// PrefetchPutURLs forwards batch presigning for physical/control keys.
func (s *Store) PrefetchPutURLs(ctx context.Context, keys []string) error {
	pf := store.AsPutPrefetcher(s.base)
	if pf == nil {
		return nil
	}
	physical := make([]string, 0, len(keys))
	for _, key := range keys {
		if _, _, ok := ParseLogicalKey(key); ok {
			continue // metadata writes are buffered into local/remote history packs
		}
		physical = append(physical, key)
	}
	if len(physical) == 0 {
		return nil
	}
	return pf.PrefetchPutURLs(ctx, physical)
}

// PrefetchGetURLs maps logical metadata keys to their containing pack keys and
// forwards a deduplicated batch GET presign request.
func (s *Store) PrefetchGetURLs(ctx context.Context, keys []string) error {
	pf := store.AsGetPrefetcher(s.base)
	if pf == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(ctx); err != nil {
		return nil
	}
	var logicalKeys []string
	for _, key := range keys {
		if _, _, ok := ParseLogicalKey(key); ok {
			logicalKeys = append(logicalKeys, key)
		}
	}
	if len(logicalKeys) > 0 {
		if err := s.ensureKeyPagesLocked(ctx, logicalKeys); err != nil {
			return nil
		}
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if _, _, ok := ParseLogicalKey(key); ok {
			loc, exists := s.entries[key]
			if !exists {
				continue
			}
			packKey := PacksPrefix + loc.PackHash + ".pack"
			if _, dup := seen[packKey]; dup {
				continue
			}
			seen[packKey] = struct{}{}
			out = append(out, packKey)
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	if len(out) == 0 {
		return nil
	}
	return pf.PrefetchGetURLs(ctx, out)
}

// FlushStore flushes st if it is a history store.
func FlushStore(ctx context.Context, st store.Store) error {
	for cur := st; cur != nil; {
		if hs, ok := cur.(*Store); ok {
			return hs.Flush(ctx)
		}
		u, ok := cur.(interface{ Unwrap() store.Store })
		if !ok {
			return nil
		}
		cur = u.Unwrap()
	}
	return nil
}

// MaybeCompactStore opportunistically compacts history indexes on st.
func MaybeCompactStore(ctx context.Context, st store.Store) error {
	for cur := st; cur != nil; {
		if hs, ok := cur.(*Store); ok {
			return hs.MaybeCompact(ctx)
		}
		u, ok := cur.(interface{ Unwrap() store.Store })
		if !ok {
			return nil
		}
		cur = u.Unwrap()
	}
	return nil
}

// RefreshStore refreshes cached history indexes on st if applicable.
func RefreshStore(ctx context.Context, st store.Store) error {
	for cur := st; cur != nil; {
		if hs, ok := cur.(*Store); ok {
			return hs.Refresh(ctx)
		}
		u, ok := cur.(interface{ Unwrap() store.Store })
		if !ok {
			return nil
		}
		cur = u.Unwrap()
	}
	return nil
}

// AsStore unwraps a history store if present.
func AsStore(st store.Store) (*Store, bool) {
	for cur := st; cur != nil; {
		if hs, ok := cur.(*Store); ok {
			return hs, true
		}
		u, ok := cur.(interface{ Unwrap() store.Store })
		if !ok {
			return nil, false
		}
		cur = u.Unwrap()
	}
	return nil, false
}

// memberCacheKey identifies a decoded member by immutable pack location.
func memberCacheKey(packHash string, off, storedLen, rawLen int64) string {
	return packHash + "|" + strconv.FormatInt(off, 10) + "|" + strconv.FormatInt(storedLen, 10) + "|" + strconv.FormatInt(rawLen, 10)
}

func rangeCacheKey(packHash string, off, length int64) string {
	return packHash + "|" + strconv.FormatInt(off, 10) + "|" + strconv.FormatInt(length, 10)
}

func (s *Store) readPackRange(ctx context.Context, packHash string, off, length int64) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	key := rangeCacheKey(packHash, off, length)
	if v, ok := s.rangeCache.get(key); ok {
		return v, nil
	}
	data, err := readRangeAll(ctx, s.base, PacksPrefix+packHash+".pack", off, length)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != length {
		return nil, fmt.Errorf("%w: short pack range (%d/%d bytes)", ErrCorruptPack, len(data), length)
	}
	s.rangeCache.put(key, data)
	return data, nil
}

// baseLocation resolves the delta base entry for loc within the same pack,
// reading/validating the pack footer if the in-memory index did not carry the
// base offset.
func (s *Store) baseLocation(ctx context.Context, packHash string, loc *location) (*location, error) {
	s.mu.Lock()
	if offs := s.packOffsets[packHash]; offs != nil {
		if base, ok := offs[loc.BaseOffset]; ok {
			s.mu.Unlock()
			return base, nil
		}
	}
	packSize := s.packSizes[packHash]
	cipher := s.cipher
	s.mu.Unlock()
	if packSize <= 0 {
		return nil, fmt.Errorf("%w: delta base offset %d unknown for pack %s", ErrCorruptPack, loc.BaseOffset, packHash)
	}
	entries, err := ReadPackFooter(ctx, s.base, packHash, packSize, cipher)
	if err != nil {
		return nil, err
	}
	offs := make(map[int64]*location, len(entries))
	for _, e := range entries {
		entry := e
		offs[entry.Offset] = &location{Entry: entry, PackHash: packHash}
	}
	s.mu.Lock()
	s.packOffsets[packHash] = offs
	base := offs[loc.BaseOffset]
	s.mu.Unlock()
	if base == nil {
		return nil, fmt.Errorf("%w: delta base offset %d missing in pack %s", ErrCorruptPack, loc.BaseOffset, packHash)
	}
	return base, nil
}

// loadMemberPlain returns canonical plaintext (or opaque wire when opaque is
// true) for a pack location, resolving delta bases recursively and caching
// decoded members/dictionaries in bounded memory+disk caches.
func (s *Store) loadMemberPlain(ctx context.Context, packHash string, loc *location, depth int) ([]byte, bool, error) {
	if depth > MaxDeltaChainDepth {
		return nil, false, fmt.Errorf("%w: delta chain too deep for %s", ErrCorruptPack, loc.Key)
	}
	if loc.Codec == memberCodecOpaque {
		data, err := s.readPackRange(ctx, packHash, loc.Offset, loc.StoredLen)
		if err != nil {
			return nil, true, err
		}
		if int64(len(data)) != loc.RawLen {
			return nil, true, fmt.Errorf("%w: opaque member %s length mismatch", ErrCorruptPack, loc.Key)
		}
		return data, true, nil
	}
	mkey := memberCacheKey(packHash, loc.Offset, loc.StoredLen, loc.RawLen)
	if v, ok := s.memberCache.get(mkey); ok {
		return v, false, nil
	}
	if s.diskCache != nil {
		if v, ok := s.diskCache.get(mkey); ok && int64(len(v)) == loc.RawLen {
			s.memberCache.put(mkey, v)
			return v, false, nil
		}
	}
	var basePlain []byte
	if loc.Codec == memberCodecDeltaZstd {
		base, err := s.baseLocation(ctx, packHash, loc)
		if err != nil {
			return nil, false, err
		}
		if base.Codec == memberCodecOpaque {
			return nil, false, fmt.Errorf("%w: %s delta base is opaque", ErrCorruptPack, loc.Key)
		}
		bp, _, berr := s.loadMemberPlain(ctx, packHash, base, depth+1)
		if berr != nil {
			return nil, false, berr
		}
		basePlain = bp
	}
	payload, err := s.readPackRange(ctx, packHash, loc.Offset, loc.StoredLen)
	if err != nil {
		return nil, false, err
	}
	cipher := s.getCipher()
	sealed := loc.Flags&entryFlagSealed != 0
	if sealed {
		opened, oerr := cipher.Open(furlcrypto.DomainMeta, aadFor(loc.Kind, loc.Hash), payload)
		if oerr != nil {
			return nil, false, fmt.Errorf("%w: decrypt member %s: %v", ErrCorruptPack, loc.Key, oerr)
		}
		payload = opened
	} else if cipher != nil && loc.Codec != memberCodecOpaque {
		return nil, false, fmt.Errorf("%w: unsealed member %s in encrypted pack", ErrCorruptPack, loc.Key)
	}
	var plain []byte
	switch loc.Codec {
	case memberCodecRaw:
		plain = payload
	case memberCodecZstd:
		dec, derr := zstdDecompress(payload)
		if derr != nil {
			return nil, false, fmt.Errorf("%w: decompress member %s: %v", ErrCorruptPack, loc.Key, derr)
		}
		plain = dec
	case memberCodecDeltaZstd:
		dec, derr := zstdDecompressDict(payload, basePlain)
		if derr != nil {
			return nil, false, fmt.Errorf("%w: delta-decompress member %s: %v", ErrCorruptPack, loc.Key, derr)
		}
		plain = dec
	default:
		return nil, false, fmt.Errorf("%w: member %s unsupported codec %d", ErrCorruptPack, loc.Key, loc.Codec)
	}
	if int64(len(plain)) != loc.RawLen {
		return nil, false, fmt.Errorf("%w: member %s decoded length %d != %d", ErrCorruptPack, loc.Key, len(plain), loc.RawLen)
	}
	if isContentAddressed(loc.Kind) {
		sum := cipher.ChunkID(plain)
		if got := fmt.Sprintf("%x", sum[:]); got != loc.Hash {
			return nil, false, fmt.Errorf("%w: member %s hash mismatch (%s)", ErrCorruptPack, loc.Key, got)
		}
	}
	s.memberCache.put(mkey, plain)
	if s.diskCache != nil {
		s.diskCache.put(mkey, plain)
	}
	return plain, false, nil
}

// PrefetchObjects resolves logical metadata keys to their pack locations and
// coalesces nearby ranges in the same history pack (including delta bases and
// dictionaries) into a small number of range reads, decoding requested members
// into the bounded cache. Prefetch is advisory and never fails reads.
func (s *Store) PrefetchObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	type req struct {
		packHash string
		loc      *location
	}
	s.mu.Lock()
	if err := s.ensureLoadedLocked(ctx); err != nil {
		s.mu.Unlock()
		return nil
	}
	// Resolve only the requested keys' bucket pages (parallel range reads)
	// instead of forcing a full index load; prefetch stays advisory.
	var logicalKeys []string
	for _, key := range keys {
		if _, _, ok := ParseLogicalKey(key); !ok {
			continue
		}
		if _, pending := s.pending[key]; pending {
			continue
		}
		if _, tomb := s.tombstones[key]; tomb {
			continue
		}
		logicalKeys = append(logicalKeys, key)
	}
	if len(logicalKeys) > 0 {
		if err := s.ensureKeyPagesLocked(ctx, logicalKeys); err != nil {
			s.mu.Unlock()
			return nil
		}
	}
	seen := map[string]bool{}
	var reqs []req
	var add func(packHash string, loc *location, depth int)
	add = func(packHash string, loc *location, depth int) {
		k := packHash + "|" + strconv.FormatInt(loc.Offset, 10) + "|" + strconv.FormatInt(loc.StoredLen, 10)
		if seen[k] {
			return
		}
		seen[k] = true
		reqs = append(reqs, req{packHash: packHash, loc: loc})
		if loc.Codec == memberCodecDeltaZstd && depth < MaxDeltaChainDepth {
			if offs := s.packOffsets[packHash]; offs != nil {
				if base, ok := offs[loc.BaseOffset]; ok {
					add(packHash, base, depth+1)
				}
			}
		}
	}
	for _, key := range keys {
		if _, _, ok := ParseLogicalKey(key); !ok {
			continue
		}
		if _, pending := s.pending[key]; pending {
			continue
		}
		if _, tomb := s.tombstones[key]; tomb {
			continue
		}
		if loc, ok := s.entries[key]; ok {
			add(loc.PackHash, loc, 0)
		}
	}
	gap := s.coalesceGap
	maxRange := s.coalesceMax
	s.mu.Unlock()

	// Filter members already decoded in memory.
	var need []req
	for _, r := range reqs {
		if _, ok := s.memberCache.get(memberCacheKey(r.packHash, r.loc.Offset, r.loc.StoredLen, r.loc.RawLen)); ok {
			continue
		}
		need = append(need, r)
	}
	if len(need) == 0 {
		return nil
	}
	byPack := map[string][]*location{}
	for _, r := range need {
		byPack[r.packHash] = append(byPack[r.packHash], r.loc)
	}
	type span struct {
		packHash string
		start    int64
		end      int64
		locs     []*location
	}
	var spans []span
	for packHash, locs := range byPack {
		sort.Slice(locs, func(i, j int) bool { return locs[i].Offset < locs[j].Offset })
		var cur *span
		for _, loc := range locs {
			start, end := loc.Offset, loc.Offset+loc.StoredLen
			if cur != nil && start-cur.end <= gap && end-cur.start <= maxRange {
				if end > cur.end {
					cur.end = end
				}
				cur.locs = append(cur.locs, loc)
				continue
			}
			if cur != nil {
				spans = append(spans, *cur)
			}
			cur = &span{packHash: packHash, start: start, end: end, locs: []*location{loc}}
		}
		if cur != nil {
			spans = append(spans, *cur)
		}
	}
	if pf := store.AsGetPrefetcher(s.base); pf != nil {
		seenPacks := map[string]struct{}{}
		var packKeys []string
		for _, sp := range spans {
			key := PacksPrefix + sp.packHash + ".pack"
			if _, dup := seenPacks[key]; dup {
				continue
			}
			seenPacks[key] = struct{}{}
			packKeys = append(packKeys, key)
		}
		if len(packKeys) > 0 {
			_ = pf.PrefetchGetURLs(ctx, packKeys)
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for _, sp := range spans {
		sp := sp
		g.Go(func() error {
			data, err := readRangeAll(gctx, s.base, PacksPrefix+sp.packHash+".pack", sp.start, sp.end-sp.start)
			if err != nil || int64(len(data)) != sp.end-sp.start {
				return nil
			}
			s.rangeCache.put(rangeCacheKey(sp.packHash, sp.start, sp.end-sp.start), data)
			for _, loc := range sp.locs {
				lo := loc.Offset - sp.start
				hi := lo + loc.StoredLen
				if lo < 0 || hi > int64(len(data)) {
					continue
				}
				s.rangeCache.put(rangeCacheKey(sp.packHash, loc.Offset, loc.StoredLen), data[lo:hi])
			}
			// Decode requested members (bases sort earlier by offset and decode
			// first) to warm the member/dictionary cache.
			for _, loc := range sp.locs {
				_, _, _ = s.loadMemberPlain(gctx, sp.packHash, loc, 0)
			}
			return nil
		})
	}
	_ = g.Wait()
	return nil
}
