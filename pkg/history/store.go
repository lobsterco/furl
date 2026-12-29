package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

type location struct {
	Entry
	PackHash string
}

type pendingObject struct {
	kind    string
	hash    string
	data    []byte
	created time.Time
}

// Store wraps an underlying store.Store, transparently packing immutable
// history metadata under history/packs/ and resolving logical metadata keys
// (snapshots/, manifests/, dirs/, locs/, logs/) through the history index.
// All other keys (config.json, keys/, refs/, events/, chunks/, ...) pass
// through unchanged.
type Store struct {
	base store.Store

	mu          sync.Mutex
	cipher      *furlcrypto.Cipher
	targetBytes int64

	loaded          bool
	loadedIndexKeys map[string]struct{}
	entries         map[string]location
	modTimes        map[string]time.Time
	tombstones      map[string]struct{}
	fragmentCount   int
	pending         map[string]pendingObject
	pendingBytes    int64
	lastRefresh     time.Time
	missSuppressed  bool
}

var _ store.Store = (*Store)(nil)

// Wrap returns a history-pack-aware store over base.
func Wrap(base store.Store) *Store {
	return &Store{
		base:            base,
		targetBytes:     DefaultPackTargetBytes,
		loadedIndexKeys: map[string]struct{}{},
		entries:         map[string]location{},
		modTimes:        map[string]time.Time{},
		tombstones:      map[string]struct{}{},
		pending:         map[string]pendingObject{},
	}
}

// SetCipher sets the cipher used to seal/read pack footers and index objects.
func (s *Store) SetCipher(cipher *furlcrypto.Cipher) {
	s.mu.Lock()
	s.cipher = cipher
	s.mu.Unlock()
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

// Unwrap exposes the underlying physical store for maintenance/copying.
func (s *Store) Unwrap() store.Store { return s.base }

// Unsynced keeps the same buffered pack writer; history pack flushes already
// coalesce many objects into one canonical file.
func (s *Store) Unsynced() store.Store { return s }

func isMetadataPrefix(prefix string) bool {
	for _, mp := range []string{"commits/", "manifests/", "dirs/", "locs/", "logs/"} {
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
	for _, mp := range []string{"commits/", "manifests/", "dirs/", "locs/", "logs/"} {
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

func (s *Store) ingestDocLocked(doc *IndexDoc, modified time.Time) {
	for _, p := range doc.Packs {
		for _, e := range p.Entries {
			if _, exists := s.entries[e.Key]; exists {
				continue
			}
			entry := e
			s.entries[e.Key] = location{Entry: entry, PackHash: p.PackHash}
			if !modified.IsZero() {
				s.modTimes[e.Key] = modified
			}
		}
	}
}

func (s *Store) refreshLocked(ctx context.Context) error {
	infos, err := s.base.List(ctx, IndexesPrefix)
	if err != nil {
		return err
	}
	if err := s.refreshTombstonesLocked(ctx); err != nil {
		return err
	}
	if len(infos) == 0 {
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
	// Parse compacted indexes first so their Supersedes sets let us skip
	// covered fragments. All compacted indexes are loaded to tolerate
	// independent clients compacting concurrently.
	var compacted, fragments []store.ObjectInfo
	for _, info := range infos {
		if isCompactedIndexKey(info.Key) {
			compacted = append(compacted, info)
		} else {
			fragments = append(fragments, info)
		}
	}
	superseded := map[string]struct{}{}
	ingestOne := func(info store.ObjectInfo) error {
		if _, seen := s.loadedIndexKeys[info.Key]; seen {
			return nil
		}
		data, err := s.readRawLocked(ctx, info.Key)
		if err != nil {
			return err
		}
		doc, err := ParseIndex(data, s.cipher)
		if err != nil {
			return fmt.Errorf("history: parse %s: %w", info.Key, err)
		}
		for _, k := range doc.Supersedes {
			superseded[k] = struct{}{}
		}
		s.ingestDocLocked(doc, info.LastModified)
		s.loadedIndexKeys[info.Key] = struct{}{}
		return nil
	}
	for _, info := range compacted {
		if err := ingestOne(info); err != nil {
			return err
		}
	}
	uncompactedCount := 0
	for _, info := range fragments {
		if _, covered := superseded[info.Key]; covered {
			s.loadedIndexKeys[info.Key] = struct{}{}
			continue
		}
		uncompactedCount++
		if err := ingestOne(info); err != nil {
			return err
		}
	}
	if !s.loaded {
		s.fragmentCount = uncompactedCount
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
		entries, err := ReadPackFooter(ctx, s.base, hash, info.Size, s.cipher)
		if err != nil {
			return err
		}
		doc := &IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: hash, PackSize: info.Size, Entries: entries}}}
		s.ingestDocLocked(doc, info.LastModified)
	}
	return nil
}

func (s *Store) readRawLocked(ctx context.Context, key string) ([]byte, error) {
	rc, _, err := s.base.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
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
	members := make([]member, 0, len(keys))
	revived := make([]string, 0)
	for _, k := range keys {
		p := s.pending[k]
		members = append(members, member{key: k, kind: p.kind, hash: p.hash, data: p.data})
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
	idxKey, _, err := writeIndexObject(ctx, s.base, doc, "", s.cipher)
	if err != nil {
		return fmt.Errorf("history: write index for %s: %w", info.PackHash, err)
	}
	now := time.Now().UTC()
	for _, k := range keys {
		if s.pending[k].created.IsZero() {
			s.modTimes[k] = now
		} else {
			s.modTimes[k] = s.pending[k].created
		}
	}
	// Revived keys become visible again; remove the matching tombstone marker.
	for _, k := range revived {
		delete(s.tombstones, k)
		if err := s.base.Delete(ctx, TombstonesPrefix+k); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("history: clear tombstone %s: %w", k, err)
		}
	}
	s.ingestDocLocked(&doc, now)
	for _, e := range info.Entries {
		s.entries[e.Key] = location{Entry: e, PackHash: info.PackHash}
		if s.modTimes[e.Key].IsZero() {
			s.modTimes[e.Key] = now
		}
	}
	s.loadedIndexKeys[idxKey] = struct{}{}
	s.fragmentCount++
	s.pending = map[string]pendingObject{}
	s.pendingBytes = 0
	if s.fragmentCount >= compactThreshold {
		// Best-effort: compaction must never make a successful flush fail.
		_ = s.maybeCompactLocked(ctx)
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
	return s.maybeCompactLocked(ctx)
}

func (s *Store) maybeCompactLocked(ctx context.Context) error {
	infos, err := s.base.List(ctx, IndexesPrefix)
	if err != nil {
		return err
	}
	selected, uncompactedCount := selectIndexInfos(infos)
	if uncompactedCount < compactThreshold {
		return nil
	}
	packsByHash := map[string]IndexPack{}
	supersedes := make([]string, 0, len(selected))
	for _, info := range selected {
		data, err := s.readRawLocked(ctx, info.Key)
		if err != nil {
			return err
		}
		doc, err := ParseIndex(data, s.cipher)
		if err != nil {
			return err
		}
		supersedes = append(supersedes, info.Key)
		for _, k := range doc.Supersedes {
			supersedes = append(supersedes, k)
		}
		for _, p := range doc.Packs {
			existing, ok := packsByHash[p.PackHash]
			if !ok {
				existing = IndexPack{PackHash: p.PackHash, PackSize: p.PackSize}
			}
			existing.Entries = append(existing.Entries, p.Entries...)
			if p.PackSize > 0 {
				existing.PackSize = p.PackSize
			}
			packsByHash[p.PackHash] = existing
		}
	}
	if len(packsByHash) == 0 {
		return nil
	}
	type flatPackEntry struct {
		packHash string
		entry    Entry
	}
	seenKeys := map[string]struct{}{}
	var flat []flatPackEntry
	packHashesUnsorted := make([]string, 0, len(packsByHash))
	for h := range packsByHash {
		packHashesUnsorted = append(packHashesUnsorted, h)
	}
	sort.Strings(packHashesUnsorted)
	for _, h := range packHashesUnsorted {
		for _, e := range packsByHash[h].Entries {
			if _, dup := seenKeys[e.Key]; dup {
				continue
			}
			seenKeys[e.Key] = struct{}{}
			flat = append(flat, flatPackEntry{packHash: h, entry: e})
		}
	}
	sort.Slice(flat, func(i, j int) bool {
		if flat[i].entry.Key != flat[j].entry.Key {
			return flat[i].entry.Key < flat[j].entry.Key
		}
		return flat[i].packHash < flat[j].packHash
	})
	byPack := map[string]IndexPack{}
	for _, fe := range flat {
		ip := byPack[fe.packHash]
		ip.PackHash = fe.packHash
		ip.PackSize = packsByHash[fe.packHash].PackSize
		ip.Entries = append(ip.Entries, fe.entry)
		byPack[fe.packHash] = ip
	}
	if len(byPack) == 0 {
		return nil
	}
	packHashes := make([]string, 0, len(byPack))
	for h := range byPack {
		packHashes = append(packHashes, h)
	}
	sort.Strings(packHashes)
	sort.Strings(supersedes)
	dedupSup := supersedes[:0]
	for i, k := range supersedes {
		if i == 0 || k != supersedes[i-1] {
			dedupSup = append(dedupSup, k)
		}
	}
	doc := IndexDoc{Version: IndexVersion, Supersedes: dedupSup}
	for _, h := range packHashes {
		ip := byPack[h]
		sort.Slice(ip.Entries, func(i, j int) bool { return ip.Entries[i].Key < ip.Entries[j].Key })
		doc.Packs = append(doc.Packs, ip)
	}
	key, _, err := writeIndexObject(ctx, s.base, doc, "c-", s.cipher)
	if err != nil {
		return err
	}
	s.loadedIndexKeys[key] = struct{}{}
	s.ingestDocLocked(&doc, time.Now().UTC())
	s.fragmentCount = 0
	return nil
}

func (s *Store) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	if err := store.ValidateKey(key); err != nil {
		return "", err
	}
	kind, hash, ok := ParseLogicalKey(key)
	if !ok {
		return s.base.PutIfAbsent(ctx, key, r)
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
		if _, exists := s.entries[key]; exists {
			return "", store.ErrAlreadyExists
		}
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	created := time.Now().UTC()
	s.pending[key] = pendingObject{kind: kind, hash: hash, data: data, created: created}
	s.pendingBytes += int64(len(data))
	etag := hashHex(data)
	if s.pendingBytes >= s.targetBytes {
		if err := s.flushPendingLocked(ctx); err != nil {
			return "", err
		}
	}
	return etag, nil
}

type metaResolution struct {
	pending     bool
	pendingData []byte
	etag        string
	loc         location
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
		return metaResolution{pending: true, pendingData: append([]byte(nil), p.data...), etag: hashHex(p.data)}, nil
	}
	if _, tomb := s.tombstones[key]; tomb {
		return metaResolution{}, store.ErrNotFound
	}
	kind, _, _ := ParseLogicalKey(key)
	canonical := kind == KindCommit || kind == KindManifest || kind == KindRecipe
	loc, ok := s.entries[key]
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
				return metaResolution{pending: true, pendingData: append([]byte(nil), p.data...), etag: hashHex(p.data)}, nil
			}
			loc, ok = s.entries[key]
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

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	if err := store.ValidateKey(key); err != nil {
		return nil, "", err
	}
	if _, _, ok := ParseLogicalKey(key); !ok {
		s.mu.Lock()
		s.missSuppressed = false
		s.mu.Unlock()
		return s.base.Get(ctx, key)
	}
	s.mu.Lock()
	res, err := s.resolveMetaLocked(ctx, key, true)
	s.mu.Unlock()
	if err != nil {
		return nil, "", err
	}
	if res.pending {
		return io.NopCloser(bytes.NewReader(res.pendingData)), res.etag, nil
	}
	kind, _, _ := ParseLogicalKey(key)
	canonical := kind == KindCommit || kind == KindManifest || kind == KindRecipe
	for attempt := 0; attempt < 2; attempt++ {
		packKey := PacksPrefix + res.loc.PackHash + ".pack"
		data, rerr := readRangeAll(ctx, s.base, packKey, res.loc.Offset, res.loc.StoredLen)
		if rerr == nil {
			if int64(len(data)) != res.loc.StoredLen {
				rerr = fmt.Errorf("%w: short read for %s (%d/%d bytes)", ErrCorruptPack, key, len(data), res.loc.StoredLen)
			} else {
				s.mu.Lock()
				s.missSuppressed = false
				s.mu.Unlock()
				return io.NopCloser(bytes.NewReader(data)), res.etag, nil
			}
		}
		if attempt > 0 {
			return nil, "", rerr
		}
		// A pack range read may fail because a newer index points elsewhere
		// (remote recompact/mirror). Refresh and retry once if the location
		// changed.
		s.mu.Lock()
		refreshAllowed := canonical || !s.missSuppressed
		if refreshAllowed {
			if !canonical {
				s.missSuppressed = true
			}
			_ = s.refreshLocked(ctx)
			loc2, ok2 := s.entries[key]
			if ok2 && (loc2.PackHash != res.loc.PackHash || loc2.Offset != res.loc.Offset || loc2.StoredLen != res.loc.StoredLen) {
				res.loc = loc2
				res.etag = loc2.Hash
				s.mu.Unlock()
				continue
			}
		}
		s.mu.Unlock()
		return nil, "", rerr
	}
	return nil, "", store.ErrNotFound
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
			LastModified: s.modTimes[key],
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
			Size:         int64(len(p.data)),
			ETag:         hashHex(p.data),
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
	out := s.collectMetaLocked(prefix)
	if len(out) == 0 && !s.missSuppressed {
		s.missSuppressed = true
		if err := s.refreshLocked(ctx); err != nil {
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
		s.pendingBytes -= int64(len(p.data))
		if s.pendingBytes < 0 {
			s.pendingBytes = 0
		}
		return nil
	}
	if _, ok := s.entries[key]; ok {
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
		_, ok := s.entries[key]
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
	seen := map[string]struct{}{}
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if kind, hash, ok := ParseLogicalKey(key); ok {
			_ = kind
			_ = hash
			loc, exists := s.entries[key]
			if !exists {
				if p, pending := s.pending[key]; pending {
					_ = p
					continue
				}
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
