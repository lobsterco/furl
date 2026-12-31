package history

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

const (
	// DefaultCompactTargetBytes bounds both the compressed input batch and the
	// output pack buffer for one geometric compaction step. Inputs are chosen so
	// their total size fits one output pack, so each step strictly reduces pack
	// count (geometric pack-size progression instead of all-in-one).
	DefaultCompactTargetBytes = 160 << 20
	// DefaultCompactMaxInputBytes is the optional per-batch compressed input
	// cap; 0 means automatic (bounded by pack fanout and geometric class).
	// Compaction streams one input pack at a time, so memory is bounded by one
	// input pack plus one output pack buffer regardless of batch size.
	DefaultCompactMaxInputBytes = 0
	// DefaultCompactHotPacks keeps the newest pack(s) out of opportunistic
	// compaction so tip commits stay in fast full-member packs.
	DefaultCompactHotPacks = 1
	// DefaultCompactMinMergePacks is the minimum number of packs to combine.
	DefaultCompactMinMergePacks = 2
	// maxCompactionFanout bounds packs selected per geometric merge step.
	maxCompactionFanout = 64
)

// CompactOptions configures history pack compaction. Compaction rewrites cold
// packs into delta/dictionary-packed packs, publishes a compacted index, and
// (optionally) deletes replaced packs and indexes. It is additive until the
// index is durable and safe to re-run after a crash.
type CompactOptions struct {
	// Delta enables zstd-dictionary delta encoding against earlier members of
	// the same output pack.
	Delta bool
	// MinMergePacks is the minimum number of packs to combine (default 2).
	MinMergePacks int
	// TargetBytes bounds the output pack size (default 160 MiB).
	TargetBytes int64
	// MaxInputBytes optionally bounds total compressed input bytes per step
	// (0 = automatic/uncapped beyond fanout and geometric class limits).
	MaxInputBytes int64
	// HotPacks keeps the newest N packs uncompacted (default 1); 0 compacts all.
	HotPacks int
	// MinPackBytes stops geometric merging once the smallest eligible pack is
	// at least this large (default = TargetBytes/2).
	MinPackBytes int64
	// DeleteOld deletes replaced packs and superseded index objects after the
	// compacted index is durable.
	DeleteOld bool
	// MaxBatches bounds compaction steps (0 = until no eligible merge remains).
	MaxBatches int
}

func normalizeCompactOptions(opts CompactOptions) CompactOptions {
	if opts.MinMergePacks <= 0 {
		opts.MinMergePacks = DefaultCompactMinMergePacks
	}
	if opts.TargetBytes <= 0 {
		opts.TargetBytes = DefaultCompactTargetBytes
	}
	if opts.MaxInputBytes < 0 {
		opts.MaxInputBytes = 0
	}
	if opts.HotPacks < 0 {
		opts.HotPacks = 0
	}
	if opts.MinPackBytes <= 0 {
		opts.MinPackBytes = opts.TargetBytes / 2
	}
	return opts
}

// CompactReport summarizes one Compact call.
type CompactReport struct {
	Batches           int      `json:"batches"`
	InputPacks        int      `json:"input_packs"`
	OutputPacks       int      `json:"output_packs"`
	Members           int      `json:"members"`
	InputBytes        int64    `json:"input_bytes"`
	OutputBytes       int64    `json:"output_bytes"`
	DeletedPacks      int      `json:"deleted_packs"`
	DeletedIndexes    int      `json:"deleted_indexes"`
	CompactedIndexKey string   `json:"compacted_index_key,omitempty"`
	HotSkipped        []string `json:"hot_skipped,omitempty"`
}

type activePack struct {
	hash    string
	size    int64
	entries []Entry
	lastMod time.Time
}

type activeIndexState struct {
	packs           map[string]*activePack
	activeIndexKey  []string
	superseded      []string
	supersededPacks []string
}

// readActiveIndexState lists and parses active history indexes (skipping
// documents superseded by a newer one without downloading them), returning
// active (non-superseded) packs and the set of index keys a new compacted index
// would supersede.
func (s *Store) readActiveIndexState(ctx context.Context) (*activeIndexState, error) {
	cipher := s.getCipher()
	read := func(ctx context.Context, key string, _ int64) ([]byte, error) {
		rc, _, gerr := s.base.Get(ctx, key)
		if gerr != nil {
			return nil, gerr
		}
		data, rerr := readAllLimited(rc, 1<<30)
		_ = rc.Close()
		if rerr != nil {
			return nil, rerr
		}
		return data, nil
	}
	var (
		docs       []parsedIndexDoc
		superseded map[string]struct{}
	)
	for attempt := 0; ; attempt++ {
		infos, err := s.base.List(ctx, IndexesPrefix)
		if err != nil {
			return nil, err
		}
		var missing int
		docs, superseded, missing, err = loadActiveIndexDocs(ctx, infos, cipher, read)
		if err != nil {
			return nil, err
		}
		if missing == 0 {
			break
		}
		if attempt >= 2 {
			return nil, fmt.Errorf("history: index listing kept referencing removed objects")
		}
	}
	supersededPacks := map[string]struct{}{}
	state := &activeIndexState{packs: map[string]*activePack{}}
	for _, d := range docs {
		if _, skip := superseded[d.info.Key]; skip {
			continue
		}
		state.activeIndexKey = append(state.activeIndexKey, d.info.Key)
		for _, h := range d.doc.SupersedesPacks {
			supersededPacks[h] = struct{}{}
		}
		for _, p := range d.doc.Packs {
			ap := state.packs[p.PackHash]
			if ap == nil {
				ap = &activePack{hash: p.PackHash, size: p.PackSize}
				state.packs[p.PackHash] = ap
			}
			if p.PackSize > ap.size {
				ap.size = p.PackSize
			}
			if d.info.LastModified.After(ap.lastMod) {
				ap.lastMod = d.info.LastModified
			}
			seen := make(map[int64]struct{}, len(ap.entries))
			for _, e := range ap.entries {
				seen[e.Offset] = struct{}{}
			}
			for _, e := range p.Entries {
				if _, dup := seen[e.Offset]; dup {
					continue
				}
				seen[e.Offset] = struct{}{}
				ap.entries = append(ap.entries, e)
			}
		}
	}
	for k := range superseded {
		state.superseded = append(state.superseded, k)
	}
	for h := range supersededPacks {
		if _, active := state.packs[h]; !active {
			state.supersededPacks = append(state.supersededPacks, h)
		}
	}
	sort.Strings(state.activeIndexKey)
	sort.Strings(state.superseded)
	sort.Strings(state.supersededPacks)
	return state, nil
}

func readAllLimited(rc io.Reader, max int64) ([]byte, error) {
	lr := io.LimitReader(rc, max+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("history: object too large")
	}
	return data, nil
}

func selectCompactionPacks(state *activeIndexState, opts CompactOptions) (selected []*activePack, hot []string, ok bool) {
	var packs []*activePack
	for _, ap := range state.packs {
		if ap.size <= 0 {
			// Unknown pack size: skip rather than risk unbounded memory.
			continue
		}
		packs = append(packs, ap)
	}
	// Newest packs are hot (kept as full-member tip packs).
	sort.Slice(packs, func(i, j int) bool {
		if !packs[i].lastMod.Equal(packs[j].lastMod) {
			return packs[i].lastMod.After(packs[j].lastMod)
		}
		if packs[i].size != packs[j].size {
			return packs[i].size > packs[j].size
		}
		return packs[i].hash < packs[j].hash
	})
	if opts.HotPacks > 0 {
		n := opts.HotPacks
		if n > len(packs) {
			n = len(packs)
		}
		for _, p := range packs[:n] {
			hot = append(hot, p.hash)
		}
		packs = packs[n:]
	}
	if len(packs) < opts.MinMergePacks {
		return nil, hot, false
	}
	// Geometric selection: gather eligible packs up to the output target size
	// (fanout/optional input cap bounded), then trim the largest packs until the
	// batch rewrites into strictly fewer output packs (sum <= (n-1)*target).
	// Output packs are bounded to the target size, giving Git-style geometric
	// pack-size progression instead of an all-in-one giant pack.
	sort.Slice(packs, func(i, j int) bool {
		if packs[i].size != packs[j].size {
			return packs[i].size < packs[j].size
		}
		if !packs[i].lastMod.Equal(packs[j].lastMod) {
			return packs[i].lastMod.Before(packs[j].lastMod)
		}
		return packs[i].hash < packs[j].hash
	})
	base := packs[0].size
	if base >= opts.MinPackBytes {
		return nil, hot, false
	}
	var total int64
	for _, p := range packs {
		if len(selected) >= maxCompactionFanout {
			break
		}
		// Packs already at/above the output target are large enough; never
		// rewrite them together with smaller packs (keep geometric progression).
		if p.size > opts.TargetBytes {
			break
		}
		if opts.MaxInputBytes > 0 && total+p.size > opts.MaxInputBytes {
			break
		}
		selected = append(selected, p)
		total += p.size
	}
	for len(selected) >= opts.MinMergePacks && total > int64(len(selected)-1)*opts.TargetBytes {
		total -= selected[len(selected)-1].size
		selected = selected[:len(selected)-1]
	}
	if len(selected) < opts.MinMergePacks {
		return nil, hot, false
	}
	return selected, hot, true
}

// readPackBody reads the header+payload bytes of a pack (everything before the
// footer) using two range reads, validating magic/version and trailer.
func (s *Store) readPackBody(ctx context.Context, packHash string, packSize int64) ([]byte, error) {
	if packSize < PackHeaderLen+packTrailerLen {
		return nil, fmt.Errorf("%w: pack %s too small", ErrCorruptPack, packHash)
	}
	packKey := PacksPrefix + packHash + ".pack"
	tail, err := readRangeAll(ctx, s.base, packKey, packSize-packTrailerLen, packTrailerLen)
	if err != nil {
		return nil, err
	}
	if len(tail) != packTrailerLen || string(tail[4:12]) != packTrailerMagic {
		return nil, fmt.Errorf("%w: bad trailer on pack %s", ErrCorruptPack, packHash)
	}
	footerLen := int64(binary.LittleEndian.Uint32(tail[:4]))
	if footerLen <= 0 || footerLen > packSize-PackHeaderLen-packTrailerLen {
		return nil, fmt.Errorf("%w: invalid footer length on pack %s", ErrCorruptPack, packHash)
	}
	payloadEnd := packSize - packTrailerLen - footerLen
	body, err := readRangeAll(ctx, s.base, packKey, 0, payloadEnd)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != payloadEnd {
		return nil, fmt.Errorf("%w: short pack body (%d/%d)", ErrCorruptPack, len(body), payloadEnd)
	}
	if len(body) < PackHeaderLen || string(body[0:8]) != PackMagic {
		return nil, fmt.Errorf("%w: bad pack header magic", ErrCorruptPack)
	}
	if ver := binary.LittleEndian.Uint16(body[8:10]); ver != PackVersion {
		return nil, fmt.Errorf("%w: unsupported pack version %d", ErrCorruptPack, ver)
	}
	if flags := binary.LittleEndian.Uint16(body[10:12]); flags != 0 {
		return nil, fmt.Errorf("%w: unsupported pack flags %d", ErrCorruptPack, flags)
	}
	return body, nil
}

type payloadRef struct {
	packHash string
	body     []byte
}

func (p payloadRef) payload(e Entry) ([]byte, error) {
	start := e.Offset
	end := e.Offset + e.StoredLen
	if start < PackHeaderLen || end < start || end > int64(len(p.body)) {
		return nil, fmt.Errorf("%w: entry %q out of pack body bounds", ErrCorruptPack, e.Key)
	}
	return p.body[start:end], nil
}

// decodeEntryPayload decodes one member payload (already de-sealed? no: this
// handles sealing/compression/delta/hash verification) using refs to resolve
// delta bases within the same pack.
func decodeEntryPayload(ctx context.Context, cipher *furlcrypto.Cipher, e Entry, ref payloadRef, byOffset map[int64]Entry, depth int, _ map[string]payloadRef) ([]byte, error) {
	if depth > MaxDeltaChainDepth {
		return nil, fmt.Errorf("%w: delta chain too deep for %q", ErrCorruptPack, e.Key)
	}
	if e.Codec == memberCodecOpaque {
		payload, err := ref.payload(e)
		if err != nil {
			return nil, err
		}
		if int64(len(payload)) != e.RawLen {
			return nil, fmt.Errorf("%w: opaque member %q length mismatch", ErrCorruptPack, e.Key)
		}
		return append([]byte(nil), payload...), nil
	}
	payload, err := ref.payload(e)
	if err != nil {
		return nil, err
	}
	var basePlain []byte
	if e.Codec == memberCodecDeltaZstd {
		base, ok := byOffset[e.BaseOffset]
		if !ok {
			return nil, fmt.Errorf("%w: delta base %d missing for %q", ErrCorruptPack, e.BaseOffset, e.Key)
		}
		if base.Codec == memberCodecOpaque {
			return nil, fmt.Errorf("%w: delta base is opaque for %q", ErrCorruptPack, e.Key)
		}
		bp, berr := decodeEntryPayload(ctx, cipher, base, ref, byOffset, depth+1, nil)
		if berr != nil {
			return nil, berr
		}
		basePlain = bp
	}
	sealed := e.Flags&entryFlagSealed != 0
	if sealed {
		opened, oerr := cipher.Open(furlcrypto.DomainMeta, aadFor(e.Kind, e.Hash), payload)
		if oerr != nil {
			return nil, fmt.Errorf("%w: decrypt member %q: %v", ErrCorruptPack, e.Key, oerr)
		}
		payload = opened
	} else if cipher != nil && e.Codec != memberCodecOpaque {
		return nil, fmt.Errorf("%w: unsealed member %q in encrypted pack", ErrCorruptPack, e.Key)
	}
	var plain []byte
	switch e.Codec {
	case memberCodecRaw:
		plain = append([]byte(nil), payload...)
	case memberCodecZstd:
		dec, derr := zstdDecompress(payload)
		if derr != nil {
			return nil, fmt.Errorf("%w: decompress member %q: %v", ErrCorruptPack, e.Key, derr)
		}
		plain = dec
	case memberCodecDeltaZstd:
		dec, derr := zstdDecompressDict(payload, basePlain)
		if derr != nil {
			return nil, fmt.Errorf("%w: delta-decompress member %q: %v", ErrCorruptPack, e.Key, derr)
		}
		plain = dec
	default:
		return nil, fmt.Errorf("%w: member %q unsupported codec %d", ErrCorruptPack, e.Key, e.Codec)
	}
	if int64(len(plain)) != e.RawLen {
		return nil, fmt.Errorf("%w: member %q decoded length %d != %d", ErrCorruptPack, e.Key, len(plain), e.RawLen)
	}
	if isContentAddressed(e.Kind) {
		sum := cipher.ChunkID(plain)
		if got := fmt.Sprintf("%x", sum[:]); got != e.Hash {
			return nil, fmt.Errorf("%w: member %q hash mismatch (%s)", ErrCorruptPack, e.Key, got)
		}
	}
	return plain, nil
}

// compactBatch rewrites one geometric set of packs into delta/dictionary
// packed output pack(s), publishes a compacted index, and optionally deletes
// the replaced packs/indexes.
func (s *Store) compactBatch(ctx context.Context, state *activeIndexState, opts CompactOptions, report *CompactReport) (bool, error) {
	selected, hot, ok := selectCompactionPacks(state, opts)
	if !ok {
		report.HotSkipped = append(report.HotSkipped, hot...)
		return false, nil
	}
	cipher := s.getCipher()
	// Process packs in deterministic chronological-ish order so similar
	// consecutive versions are adjacent in the output pack stream.
	ordered := append([]*activePack(nil), selected...)
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].lastMod.Equal(ordered[j].lastMod) {
			return ordered[i].lastMod.Before(ordered[j].lastMod)
		}
		return ordered[i].hash < ordered[j].hash
	})
	var (
		outputs []PackInfo
		outSize int64
	)
	target := opts.TargetBytes
	w := newPackWriter(cipher, target, opts.Delta, func(raw []byte, info PackInfo) error {
		packKey := PacksPrefix + info.PackHash + ".pack"
		if _, err := s.base.PutIfAbsent(ctx, packKey, bytes.NewReader(raw)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			return fmt.Errorf("history: write compacted pack %s: %w", info.PackHash, err)
		}
		outputs = append(outputs, info)
		outSize += info.PackSize
		return nil
	})
	var (
		memberCount int
		inputBytes  int64
		seenKeys    = map[string]struct{}{}
	)
	for _, ap := range ordered {
		body, err := s.readPackBody(ctx, ap.hash, ap.size)
		if err != nil {
			return false, err
		}
		inputBytes += int64(len(body))
		ref := payloadRef{packHash: ap.hash, body: body}
		byOffset := make(map[int64]Entry, len(ap.entries))
		for _, e := range ap.entries {
			byOffset[e.Offset] = e
		}
		// Cluster this pack's members by (kind, hint, hash) so similar versions
		// are adjacent and delta chains are effective.
		tasks := append([]Entry(nil), ap.entries...)
		sort.Slice(tasks, func(i, j int) bool {
			a, b := tasks[i], tasks[j]
			if a.Kind != b.Kind {
				return a.Kind < b.Kind
			}
			if a.Hint != b.Hint {
				return a.Hint < b.Hint
			}
			if a.Hash != b.Hash {
				return a.Hash < b.Hash
			}
			return a.Offset < b.Offset
		})
		for _, e := range tasks {
			// Content-addressed metadata can appear in more than one input pack
			// (re-imports/duplicate pushes). An output pack must not contain the
			// same logical key twice (pack footers and index decoders reject
			// duplicates), so keep the first deterministic copy and skip repeats.
			if _, dup := seenKeys[e.Key]; dup {
				continue
			}
			seenKeys[e.Key] = struct{}{}
			var (
				plain  []byte
				wire   []byte
				opaque bool
			)
			if e.Codec == memberCodecOpaque {
				wb, perr := ref.payload(e)
				if perr != nil {
					return false, perr
				}
				wire = append([]byte(nil), wb...)
				opaque = true
			} else {
				var derr error
				plain, derr = decodeEntryPayload(ctx, cipher, e, ref, byOffset, 0, nil)
				if derr != nil {
					return false, derr
				}
			}
			if err := w.add(packMember{
				key:    e.Key,
				kind:   e.Kind,
				hash:   e.Hash,
				plain:  plain,
				wire:   wire,
				opaque: opaque,
			}); err != nil {
				return false, err
			}
			memberCount++
		}
		body = nil
		ref.body = nil
	}
	if err := w.finish(); err != nil {
		return false, err
	}
	if len(outputs) == 0 {
		return false, nil
	}
	if len(outputs) >= len(selected) {
		// Defensive: should not happen with the geometric selection bound, but
		// never publish a rewrite that failed to reduce pack count; leave the
		// newly written packs as unreferenced orphans for a later GC pass.
		return false, fmt.Errorf("history: compaction produced %d packs from %d inputs", len(outputs), len(selected))
	}
	// Build the new cumulative compacted index: all active packs except
	// selected ones, plus the new output packs.
	supersedes := append([]string(nil), state.activeIndexKey...)
	selectedSet := map[string]bool{}
	for _, ap := range selected {
		selectedSet[ap.hash] = true
	}
	var supersededPacks []string
	if !opts.DeleteOld {
		// Keep forwarding previously superseded objects when deletion is
		// disabled; with deletion enabled cleanup already removed them so
		// Supersedes lists stay bounded.
		supersedes = append(supersedes, state.superseded...)
		supersededPacks = append(supersededPacks, state.supersededPacks...)
	}
	sort.Strings(supersedes)
	dedup := supersedes[:0]
	for i, k := range supersedes {
		if i == 0 || k != supersedes[i-1] {
			dedup = append(dedup, k)
		}
	}
	for h := range selectedSet {
		supersededPacks = append(supersededPacks, h)
	}
	sort.Strings(supersededPacks)
	dedupPacks := supersededPacks[:0]
	for i, h := range supersededPacks {
		if i == 0 || h != supersededPacks[i-1] {
			dedupPacks = append(dedupPacks, h)
		}
	}
	doc := IndexDoc{Version: IndexVersion, Supersedes: dedup, SupersedesPacks: dedupPacks}
	packHashes := make([]string, 0, len(state.packs))
	for h := range state.packs {
		if selectedSet[h] {
			continue
		}
		packHashes = append(packHashes, h)
	}
	sort.Strings(packHashes)
	for _, h := range packHashes {
		ap := state.packs[h]
		entries := append([]Entry(nil), ap.entries...)
		sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
		doc.Packs = append(doc.Packs, IndexPack{PackHash: h, PackSize: ap.size, Entries: entries})
	}
	for _, o := range outputs {
		doc.Packs = append(doc.Packs, IndexPack{PackHash: o.PackHash, PackSize: o.PackSize, Entries: o.Entries})
	}
	// Write one cumulative index fragment (non-c- prefix) describing ALL active
	// packs plus the new outputs, with Supersedes/SupersedesPacks for replaced
	// index docs/packs. Keeping it non-c- means incremental push ships it (push
	// skips local c-* indexes that remote index compaction will regenerate), so
	// remotes always receive an index covering every compacted pack.
	key, _, err := writeIndexObject(ctx, s.base, doc, "", cipher)
	if err != nil {
		return false, err
	}
	// Index is durable: install the new active view in memory, then delete
	// replaced packs and superseded index objects (best effort/resumable).
	s.mu.Lock()
	s.entries = map[string]*location{}
	s.packOffsets = map[string]map[int64]*location{}
	s.packSizes = map[string]int64{}
	now := time.Now().UTC()
	s.ingestDocLocked(&doc, now, true)
	s.loadedIndexKeys[key] = struct{}{}
	s.loaded = true
	s.mu.Unlock()

	report.Batches++
	report.InputPacks += len(selected)
	report.OutputPacks += len(outputs)
	report.Members += memberCount
	report.InputBytes += inputBytes
	report.OutputBytes += outSize
	report.CompactedIndexKey = key
	report.HotSkipped = append(report.HotSkipped, hot...)

	if opts.DeleteOld {
		for _, ap := range selected {
			if ap.hash == "" {
				continue
			}
			if derr := s.base.Delete(ctx, PacksPrefix+ap.hash+".pack"); derr != nil && !errors.Is(derr, store.ErrNotFound) {
				return true, fmt.Errorf("history: delete compacted pack %s: %w", ap.hash, derr)
			}
			report.DeletedPacks++
		}
		for _, k := range doc.Supersedes {
			if k == key || !strings.HasPrefix(k, IndexesPrefix) {
				continue
			}
			if derr := s.base.Delete(ctx, k); derr != nil && !errors.Is(derr, store.ErrNotFound) {
				return true, fmt.Errorf("history: delete superseded index %s: %w", k, derr)
			}
			report.DeletedIndexes++
		}
	}
	return true, nil
}

// cleanupSuperseded deletes packs and index objects listed as superseded by
// the active compacted indexes (resuming a crashed compaction's garbage
// collection). It never touches active packs/indexes.
func (s *Store) cleanupSuperseded(ctx context.Context, state *activeIndexState, report *CompactReport) error {
	activeIdx := map[string]struct{}{}
	for _, k := range state.activeIndexKey {
		activeIdx[k] = struct{}{}
	}
	activePacks := map[string]struct{}{}
	for h := range state.packs {
		activePacks[h] = struct{}{}
	}
	existingPacks := map[string]bool{}
	if infos, err := s.base.List(ctx, PacksPrefix); err == nil {
		for _, info := range infos {
			if strings.HasSuffix(info.Key, ".pack") {
				existingPacks[strings.TrimSuffix(strings.TrimPrefix(info.Key, PacksPrefix), ".pack")] = true
			}
		}
	}
	for _, h := range state.supersededPacks {
		if _, active := activePacks[h]; active || !existingPacks[h] {
			continue
		}
		if err := s.base.Delete(ctx, PacksPrefix+h+".pack"); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("history: gc superseded pack %s: %w", h, err)
		}
		report.DeletedPacks++
	}
	existingIdx := map[string]bool{}
	if infos, err := s.base.List(ctx, IndexesPrefix); err == nil {
		for _, info := range infos {
			existingIdx[info.Key] = true
		}
	}
	for _, k := range state.superseded {
		if _, active := activeIdx[k]; active {
			continue
		}
		if !strings.HasPrefix(k, IndexesPrefix) || !existingIdx[k] {
			continue
		}
		if err := s.base.Delete(ctx, k); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("history: gc superseded index %s: %w", k, err)
		}
		report.DeletedIndexes++
	}
	return nil
}

// Compact rewrites cold history packs into delta/dictionary packed packs
// according to the geometric policy in opts. Each step writes new packs, then
// a durable compacted index superseding the inputs, and only then deletes the
// replaced packs (when DeleteOld is set). Re-running after a crash is safe:
// unreferenced new packs are ignored and the step is recomputed.
func (s *Store) Compact(ctx context.Context, opts CompactOptions) (*CompactReport, error) {
	opts = normalizeCompactOptions(opts)
	report := &CompactReport{}
	for batch := 0; opts.MaxBatches == 0 || batch < opts.MaxBatches; batch++ {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		state, err := s.readActiveIndexState(ctx)
		if err != nil {
			return report, err
		}
		if opts.DeleteOld {
			if err := s.cleanupSuperseded(ctx, state, report); err != nil {
				return report, err
			}
		}
		did, err := s.compactBatch(ctx, state, opts, report)
		if err != nil {
			return report, err
		}
		if !did {
			break
		}
	}
	return report, nil
}

// CompactStore runs Compact on a history-pack-aware store wrapper.
func CompactStore(ctx context.Context, st store.Store, opts CompactOptions) (*CompactReport, error) {
	for cur := st; cur != nil; {
		if hs, ok := cur.(*Store); ok {
			return hs.Compact(ctx, opts)
		}
		u, ok := cur.(interface{ Unwrap() store.Store })
		if !ok {
			return nil, fmt.Errorf("history: store is not history-pack-backed")
		}
		cur = u.Unwrap()
	}
	return nil, fmt.Errorf("history: store is not history-pack-backed")
}
