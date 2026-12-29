package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func compactTestPayload(seed int64, size int, marker byte) []byte {
	rng := rand.New(rand.NewSource(seed))
	buf := make([]byte, size)
	_, _ = rng.Read(buf)
	copy(buf, []byte("SECRETMARKER-"+strings.Repeat("x", 20)))
	buf[size/2] = marker
	return buf
}

func putCommitPlain(t *testing.T, ctx context.Context, hs *Store, payload []byte, cipher *furlcrypto.Cipher) string {
	t.Helper()
	sum := cipher.ChunkID(payload)
	hash := fmt.Sprintf("%x", sum[:])
	key := LogicalKey(KindCommit, hash)
	aad := ""
	if cipher != nil {
		aad = aadFor(KindCommit, hash)
	}
	if _, err := hs.PutPlainObject(ctx, store.PlainObject{
		Key:   key,
		Plain: payload,
		Codec: store.CodecRaw,
		AAD:   aad,
	}); err != nil {
		t.Fatalf("PutPlainObject: %v", err)
	}
	if err := hs.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	return key
}

func TestCompactDeltaPacksRoundTripAndChainBounds(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	shared := compactTestPayload(7, 8192, 0)
	var (
		keys     []string
		payloads [][]byte
	)
	for i := 0; i < 10; i++ {
		p := append([]byte(nil), shared...)
		p[len(p)/2] = byte(i + 1)
		payloads = append(payloads, p)
		keys = append(keys, putCommitPlain(t, ctx, hs, p, nil))
	}
	packsBefore, err := raw.List(ctx, PacksPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(packsBefore) != len(keys) {
		t.Fatalf("setup packs = %d, want %d", len(packsBefore), len(keys))
	}
	rep, err := hs.Compact(ctx, CompactOptions{
		Delta:         true,
		HotPacks:      0,
		TargetBytes:   1 << 20,
		MaxInputBytes: 1 << 20,
		MinPackBytes:  1 << 20,
		DeleteOld:     true,
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if rep.Batches != 1 || rep.InputPacks != len(keys) || rep.OutputPacks != 1 {
		t.Fatalf("compact report = %+v", rep)
	}
	if rep.OutputBytes >= rep.InputBytes {
		t.Fatalf("delta compaction did not shrink: in=%d out=%d", rep.InputBytes, rep.OutputBytes)
	}
	packsAfter, err := raw.List(ctx, PacksPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(packsAfter) != 1 {
		t.Fatalf("packs after compaction = %d, want 1", len(packsAfter))
	}
	packHash := strings.TrimSuffix(strings.TrimPrefix(packsAfter[0].Key, PacksPrefix), ".pack")
	entries, err := ReadPackFooter(ctx, raw, packHash, packsAfter[0].Size, nil)
	if err != nil {
		t.Fatalf("ReadPackFooter: %v", err)
	}
	deltaCount, fullCount := 0, 0
	byOffset := map[int64]Entry{}
	for _, e := range entries {
		byOffset[e.Offset] = e
	}
	for _, e := range entries {
		if e.Codec == memberCodecDeltaZstd {
			deltaCount++
			base, ok := byOffset[e.BaseOffset]
			if !ok || base.Offset >= e.Offset {
				t.Fatalf("delta entry %s has invalid base offset %d", e.Key, e.BaseOffset)
			}
		} else {
			fullCount++
		}
	}
	if deltaCount < 6 || fullCount < 2 {
		t.Fatalf("delta=%d full=%d; expected bounded chains with multiple full members", deltaCount, fullCount)
	}
	// Chain depths are bounded by MaxDeltaChainDepth.
	for _, e := range entries {
		depth := 0
		cur := e
		for cur.Codec == memberCodecDeltaZstd {
			depth++
			cur = byOffset[cur.BaseOffset]
			if depth > MaxDeltaChainDepth {
				t.Fatalf("entry %s chain depth > %d", e.Key, MaxDeltaChainDepth)
			}
		}
	}

	// Fresh wrapper reads every member back to exact canonical plaintext.
	fresh := Wrap(raw)
	for i, key := range keys {
		got, ok, err := fresh.GetPlain(ctx, key, nil)
		if err != nil || !ok {
			t.Fatalf("GetPlain(%s): ok=%v err=%v", key, ok, err)
		}
		if !bytes.Equal(got, payloads[i]) {
			t.Fatalf("member %d mismatch after compaction", i)
		}
		rc, _, err := fresh.Get(ctx, key)
		if err != nil {
			t.Fatalf("Get(%s): %v", key, err)
		}
		wire, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(wire, payloads[i]) {
			t.Fatalf("wire member %d mismatch", i)
		}
	}
	// Re-running compaction is a no-op (idempotent/resumable).
	rep2, err := hs.Compact(ctx, CompactOptions{Delta: true, HotPacks: 0, DeleteOld: true})
	if err != nil {
		t.Fatalf("second Compact: %v", err)
	}
	if rep2.Batches != 0 {
		t.Fatalf("second Compact batched %d, want 0 (only one active pack)", rep2.Batches)
	}
}

func TestCompactEncryptedDeltaSealsMembers(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	master, err := furlcrypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := furlcrypto.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	hs.SetCipher(cipher)
	shared := compactTestPayload(11, 8192, 0)
	var keys []string
	var payloads [][]byte
	for i := 0; i < 5; i++ {
		p := append([]byte(nil), shared...)
		p[len(p)/2] = byte(i + 1)
		payloads = append(payloads, p)
		keys = append(keys, putCommitPlain(t, ctx, hs, p, cipher))
	}
	rep, err := hs.Compact(ctx, CompactOptions{
		Delta:         true,
		HotPacks:      0,
		TargetBytes:   1 << 20,
		MaxInputBytes: 1 << 20,
		MinPackBytes:  1 << 20,
		DeleteOld:     true,
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if rep.OutputPacks != 1 {
		t.Fatalf("output packs = %d, want 1", rep.OutputPacks)
	}
	packs, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs = %v err=%v", packs, err)
	}
	packBytes, err := readRawStoreKey(ctx, raw, packs[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(packBytes, []byte("SECRETMARKER")) {
		t.Fatal("encrypted compacted pack leaked plaintext marker")
	}
	// Without the cipher, plaintext access/reads must fail.
	fresh := Wrap(raw)
	if _, ok, err := fresh.GetPlain(ctx, keys[0], nil); err == nil && ok {
		t.Fatal("unencrypted reader obtained plaintext from encrypted pack")
	}
	if _, _, err := fresh.Get(ctx, keys[0]); err == nil {
		t.Fatal("unencrypted reader decrypted encrypted pack")
	}
	// With the cipher, every member decodes and verifies.
	fresh.SetCipher(cipher)
	for i, key := range keys {
		got, ok, err := fresh.GetPlain(ctx, key, cipher)
		if err != nil || !ok {
			t.Fatalf("GetPlain(%s): ok=%v err=%v", key, ok, err)
		}
		if !bytes.Equal(got, payloads[i]) {
			t.Fatalf("encrypted compacted member %d mismatch", i)
		}
	}
}

func readRawStoreKey(ctx context.Context, st store.Store, key string) ([]byte, error) {
	rc, _, err := st.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func TestCompactCorruptionIsDetected(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	shared := compactTestPayload(21, 4096, 0)
	var keys []string
	for i := 0; i < 5; i++ {
		p := append([]byte(nil), shared...)
		p[len(p)/2] = byte(i + 1)
		keys = append(keys, putCommitPlain(t, ctx, hs, p, nil))
	}
	if _, err := hs.Compact(ctx, CompactOptions{
		Delta:         true,
		HotPacks:      0,
		TargetBytes:   1 << 20,
		MaxInputBytes: 1 << 20,
		MinPackBytes:  1 << 20,
		DeleteOld:     true,
	}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	packs, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs = %v err=%v", packs, err)
	}
	packKey := packs[0].Key
	orig, err := readRawStoreKey(ctx, raw, packKey)
	if err != nil {
		t.Fatal(err)
	}
	packHash := strings.TrimSuffix(strings.TrimPrefix(packKey, PacksPrefix), ".pack")
	entries, err := ReadPackFooter(ctx, raw, packHash, int64(len(orig)), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Pick a delta member and corrupt a byte in its payload.
	var target Entry
	for _, e := range entries {
		if e.Codec == memberCodecDeltaZstd {
			target = e
			break
		}
	}
	if target.Key == "" {
		t.Fatal("setup: no delta member in compacted pack")
	}
	corrupted := append([]byte(nil), orig...)
	corrupted[target.Offset+target.StoredLen/2] ^= 0xff
	if err := raw.Delete(ctx, packKey); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, packKey, bytes.NewReader(corrupted)); err != nil {
		t.Fatal(err)
	}
	fresh := Wrap(raw)
	if _, _, err := fresh.Get(ctx, target.Key); err == nil {
		t.Fatal("corrupted delta member decoded without error")
	}
	// Truncated pack must fail too.
	if err := raw.Delete(ctx, packKey); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutIfAbsent(ctx, packKey, bytes.NewReader(orig[:len(orig)/2])); err != nil {
		t.Fatal(err)
	}
	fresh2 := Wrap(raw)
	if _, _, err := fresh2.Get(ctx, keys[0]); err == nil {
		t.Fatal("truncated pack decoded without error")
	}
}

func TestParseIndexRejectsInvalidPackHashAndOversizedDeltaBase(t *testing.T) {
	key := LogicalKey(KindCommit, strings.Repeat("a", 64))
	base := Entry{
		Key: key, Kind: KindCommit, Hash: strings.Repeat("a", 64),
		Offset: 12, StoredLen: 10, RawLen: MaxDeltaBaseBytes + 1, Codec: memberCodecZstd,
	}
	delta := base
	delta.Key = LogicalKey(KindCommit, strings.Repeat("b", 64))
	delta.Hash = strings.Repeat("b", 64)
	delta.Offset = 22
	delta.RawLen = 10
	delta.Codec = memberCodecDeltaZstd
	delta.BaseOffset = 12
	if _, err := ParseIndex(mustIndexPayload(t, IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("a", 64), PackSize: 100, Entries: []Entry{base, delta},
	}}}), nil); err == nil {
		t.Fatal("ParseIndex accepted delta base over MaxDeltaBaseBytes")
	}
	goodBase := base
	goodBase.RawLen = 10
	goodDelta := delta
	goodDelta.BaseOffset = 12
	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: "../../escape", PackSize: 100, Entries: []Entry{goodBase, goodDelta},
	}}}
	if _, err := ParseIndex(mustIndexPayload(t, doc), nil); err == nil {
		t.Fatal("ParseIndex accepted non-hex/traversal pack hash")
	}
	if _, err := ReadPackFooter(context.Background(), nil, "../../escape", 100, nil); err == nil {
		t.Fatal("ReadPackFooter accepted invalid pack hash")
	}
}

func TestParseIndexRejectsInvalidDeltaChains(t *testing.T) {
	key := LogicalKey(KindCommit, strings.Repeat("a", 64))
	base := Entry{
		Key: key, Kind: KindCommit, Hash: strings.Repeat("a", 64),
		Offset: 12, StoredLen: 10, RawLen: 10, Codec: memberCodecZstd,
	}
	delta := base
	delta.Key = LogicalKey(KindCommit, strings.Repeat("b", 64))
	delta.Hash = strings.Repeat("b", 64)
	delta.Offset = 22
	delta.Codec = memberCodecDeltaZstd
	delta.BaseOffset = 12
	// Missing base offset.
	missing := delta
	missing.BaseOffset = 999
	if _, err := ParseIndex(mustIndexPayload(t, IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("c", 64), PackSize: 100, Entries: []Entry{delta},
	}}}), nil); err == nil {
		t.Fatal("ParseIndex accepted delta with missing base")
	}
	// Valid chain parses.
	if _, err := ParseIndex(mustIndexPayload(t, IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("c", 64), PackSize: 100, Entries: []Entry{base, delta},
	}}}), nil); err != nil {
		t.Fatalf("ParseIndex rejected valid delta: %v", err)
	}
	// Chain deeper than MaxDeltaChainDepth is rejected.
	entries := []Entry{base}
	prevOffset := base.Offset
	for i := 1; i <= MaxDeltaChainDepth+1; i++ {
		e := base
		e.Key = LogicalKey(KindCommit, strings.Repeat(string(rune('b'+i)), 64))
		e.Hash = strings.Repeat(string(rune('b'+i)), 64)
		e.Offset = prevOffset + 10
		e.Codec = memberCodecDeltaZstd
		e.BaseOffset = prevOffset
		prevOffset = e.Offset
		entries = append(entries, e)
	}
	if _, err := ParseIndex(mustIndexPayload(t, IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("c", 64), PackSize: 200, Entries: entries,
	}}}), nil); err == nil {
		t.Fatalf("ParseIndex accepted chain deeper than %d", MaxDeltaChainDepth)
	}
}

func mustIndexPayload(t *testing.T, doc IndexDoc) []byte {
	t.Helper()
	plain, err := encodeIndexPayload(doc)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

type failDeleteOnceStore struct {
	store.Store
	failKey string
	failed  bool
}

func (s *failDeleteOnceStore) Delete(ctx context.Context, key string) error {
	if !s.failed && strings.HasPrefix(key, PacksPrefix) {
		s.failed = true
		return errors.New("injected delete failure")
	}
	return s.Store.Delete(ctx, key)
}

func TestCompactResumesAfterCrashBeforeDelete(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	shared := compactTestPayload(31, 4096, 0)
	var keys []string
	var payloads [][]byte
	for i := 0; i < 4; i++ {
		p := append([]byte(nil), shared...)
		p[len(p)/2] = byte(i + 1)
		payloads = append(payloads, p)
		keys = append(keys, putCommitPlain(t, ctx, hs, p, nil))
	}
	failing := Wrap(&failDeleteOnceStore{Store: raw})
	if _, err := failing.Compact(ctx, CompactOptions{
		Delta:         true,
		HotPacks:      0,
		TargetBytes:   1 << 20,
		MaxInputBytes: 1 << 20,
		MinPackBytes:  1 << 20,
		DeleteOld:     true,
	}); err == nil {
		t.Fatal("expected injected delete failure")
	}
	// Fresh wrapper still reads everything through the newly published index.
	fresh := Wrap(raw)
	for i, key := range keys {
		got, ok, err := fresh.GetPlain(ctx, key, nil)
		if err != nil || !ok || !bytes.Equal(got, payloads[i]) {
			t.Fatalf("read during crash state %d: ok=%v err=%v", i, ok, err)
		}
	}
	// Re-running compaction resumes the cleanup of superseded packs/indexes.
	rep, err := Wrap(raw).Compact(ctx, CompactOptions{
		Delta: true, HotPacks: 0, DeleteOld: true, TargetBytes: 1 << 20, MaxInputBytes: 1 << 20, MinPackBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("resume Compact: %v", err)
	}
	if rep.DeletedPacks == 0 && rep.DeletedIndexes == 0 {
		t.Fatalf("resume did not clean superseded objects: %+v", rep)
	}
	packs, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs after resume = %d err=%v, want 1", len(packs), err)
	}
	indexes, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(indexes) != 1 {
		t.Fatalf("indexes after resume = %d err=%v, want 1", len(indexes), err)
	}
}

func TestCompactKeepsHotPackFullAndProducesGeometricOutputPacks(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	shared := compactTestPayload(51, 8192, 0)
	var keys []string
	var payloads [][]byte
	for i := 0; i < 12; i++ {
		p := append([]byte(nil), shared...)
		p[len(p)/2] = byte(i + 1)
		payloads = append(payloads, p)
		keys = append(keys, putCommitPlain(t, ctx, hs, p, nil))
	}
	if _, err := raw.List(ctx, PacksPrefix); err != nil {
		t.Fatal(err)
	}
	rep, err := hs.Compact(ctx, CompactOptions{
		Delta:        true,
		HotPacks:     1,
		TargetBytes:  20 << 10,
		MinPackBytes: 1 << 20,
		DeleteOld:    true,
		MaxBatches:   1,
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if rep.Batches != 1 {
		t.Fatalf("batches = %d, want 1", rep.Batches)
	}
	if len(rep.HotSkipped) != 1 {
		t.Fatalf("hot skipped = %v, want 1 pack", rep.HotSkipped)
	}
	if rep.OutputPacks < 1 || rep.OutputPacks >= rep.InputPacks {
		t.Fatalf("geometric output packs = %d from %d inputs; want fewer", rep.OutputPacks, rep.InputPacks)
	}
	hotHash := strings.TrimPrefix(rep.HotSkipped[0], "")
	packsAfter, err := raw.List(ctx, PacksPrefix)
	if err != nil {
		t.Fatal(err)
	}
	hotStillPresent := false
	for _, info := range packsAfter {
		if strings.Contains(info.Key, hotHash) {
			hotStillPresent = true
		}
	}
	if !hotStillPresent {
		t.Fatal("hot/tip pack was compacted or deleted")
	}
	// The hot pack remains full-member (no delta entries).
	for _, info := range packsAfter {
		if !strings.Contains(info.Key, hotHash) {
			continue
		}
		entries, ferr := ReadPackFooter(ctx, raw, hotHash, info.Size, nil)
		if ferr != nil {
			t.Fatal(ferr)
		}
		for _, e := range entries {
			if e.Codec == memberCodecDeltaZstd {
				t.Fatalf("hot pack entry %s was delta encoded", e.Key)
			}
		}
	}
	fresh := Wrap(raw)
	for i, key := range keys {
		got, ok, err := fresh.GetPlain(ctx, key, nil)
		if err != nil || !ok || !bytes.Equal(got, payloads[i]) {
			t.Fatalf("member %d after geometric compaction: ok=%v err=%v", i, ok, err)
		}
	}
}

func TestCompactedIndexSupersedesListsStayBounded(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	shared := compactTestPayload(61, 2048, 0)
	makeBatch := func(start int) []string {
		var keys []string
		for i := 0; i < 4; i++ {
			p := append([]byte(nil), shared...)
			p[len(p)/2] = byte(start + i + 1)
			keys = append(keys, putCommitPlain(t, ctx, hs, p, nil))
		}
		return keys
	}
	allKeys := makeBatch(0)
	opts := CompactOptions{
		Delta: true, HotPacks: 0, TargetBytes: 4 << 20, MinPackBytes: 4 << 20, DeleteOld: true,
	}
	if _, err := hs.Compact(ctx, opts); err != nil {
		t.Fatalf("compact 1: %v", err)
	}
	allKeys = append(allKeys, makeBatch(10)...)
	if _, err := hs.Compact(ctx, opts); err != nil {
		t.Fatalf("compact 2: %v", err)
	}
	indexes, err := raw.List(ctx, IndexesPrefix)
	if err != nil || len(indexes) != 1 {
		t.Fatalf("indexes after compaction = %d err=%v, want 1", len(indexes), err)
	}
	rc, _, err := raw.Get(ctx, indexes[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	doc, err := ParseIndex(data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Supersedes) > 6 {
		t.Fatalf("Supersedes grew unbounded: %d entries (%v)", len(doc.Supersedes), doc.Supersedes)
	}
	entryCount := 0
	for _, p := range doc.Packs {
		entryCount += len(p.Entries)
	}
	if entryCount != len(allKeys) {
		t.Fatalf("compacted index entries = %d, want %d", entryCount, len(allKeys))
	}
	fresh := Wrap(raw)
	for i, k := range allKeys {
		if _, ok, err := fresh.GetPlain(ctx, k, nil); err != nil || !ok {
			t.Fatalf("member %d unreadable: ok=%v err=%v", i, ok, err)
		}
	}
}
