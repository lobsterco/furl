package manifest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func fileContentForChunks(chunks []string) FileContent {
	return FileContent{FileHash: mustFileHashForChunks(chunks), Chunks: chunks}
}

func TestFileContentCodecRoundTripDeterminismAndDuplicates(t *testing.T) {
	chunks := []string{testChunkHash("a"), testChunkHash("b"), testChunkHash("a")}
	fc := fileContentForChunks(chunks)

	plain, err := EncodeFileContent(fc)
	if err != nil {
		t.Fatalf("EncodeFileContent: %v", err)
	}
	if len(plain) < fileContentHeaderSize || string(plain[:8]) != fileContentFormatMagic {
		t.Fatalf("bad header: %q", plain[:min(len(plain), 8)])
	}
	got, err := DecodeFileContent(plain)
	if err != nil {
		t.Fatalf("DecodeFileContent: %v", err)
	}
	if got.FileHash != fc.FileHash {
		t.Fatalf("file hash = %s, want %s", got.FileHash, fc.FileHash)
	}
	if !reflect.DeepEqual(got.Chunks, chunks) {
		t.Fatalf("chunks = %v, want %v", got.Chunks, chunks)
	}
	// Canonical determinism and stability through decode/encode.
	again, err := EncodeFileContent(got)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if !bytes.Equal(again, plain) {
		t.Fatal("file content encode/decode/encode not byte-stable")
	}
	// Decode decouples strings from the input buffer.
	mutated := append([]byte(nil), plain...)
	got2, err := DecodeFileContent(mutated)
	if err != nil {
		t.Fatalf("DecodeFileContent: %v", err)
	}
	for i := range mutated {
		mutated[i] = 0
	}
	if !reflect.DeepEqual(got2, got) {
		t.Fatal("DecodeFileContent aliased its input buffer")
	}
	if FileContentKey(fc.FileHash) != "files/"+fc.FileHash+".flc" {
		t.Fatalf("FileContentKey = %q", FileContentKey(fc.FileHash))
	}
}

func TestEncodeFileContentValidation(t *testing.T) {
	chunks := []string{testChunkHash("one"), testChunkHash("two")}
	good := fileContentForChunks(chunks)
	cases := []struct {
		name string
		fc   FileContent
	}{
		{"empty chunks", FileContent{FileHash: good.FileHash}},
		{"empty file hash", FileContent{Chunks: chunks}},
		{"non-canonical file hash", FileContent{FileHash: strings.ToUpper(good.FileHash), Chunks: chunks}},
		{"mismatched file hash", FileContent{FileHash: mustFileHashForChunks([]string{testChunkHash("other")}), Chunks: chunks}},
		{"non-canonical chunk hash", FileContent{FileHash: good.FileHash, Chunks: []string{"abc"}}},
		{"empty chunk hash", FileContent{FileHash: good.FileHash, Chunks: []string{""}}},
	}
	for _, tc := range cases {
		if _, err := EncodeFileContent(tc.fc); err == nil {
			t.Fatalf("EncodeFileContent accepted %s", tc.name)
		}
	}
	if _, err := EncodeFileContent(good); err != nil {
		t.Fatalf("good record rejected: %v", err)
	}
}

func TestDecodeFileContentRejectsCorrupt(t *testing.T) {
	chunks := []string{testChunkHash("c1"), testChunkHash("c2")}
	valid, err := EncodeFileContent(fileContentForChunks(chunks))
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(fn func([]byte) []byte) []byte {
		return fn(append([]byte(nil), valid...))
	}
	// Hand-built strings-mode payload with a non-canonical string chunk.
	stringsMode := append([]byte(nil), fileContentFormatMagic...)
	stringsMode = append(stringsMode, 1, 0, 0, 0) // version 1
	stringsMode = append(stringsMode, 0, 0, 0, 0) // reserved
	stringsMode = append(stringsMode, 1, 0, 0, 0) // count 1
	stringsMode = append(stringsMode, chunkListStrings)
	stringsMode = append(stringsMode, hashTagString)
	stringsMode = append(stringsMode, 3, 0, 0, 0)
	stringsMode = append(stringsMode, 'a', 'b', 'c')
	// A digest tag in strings mode is non-canonical too.
	canonicalTag := []byte{32}
	canonicalTag = append(canonicalTag, bytes.Repeat([]byte{0xab}, 32)...)
	stringsCanonical := append([]byte(nil), stringsMode[:21]...)
	stringsCanonical = append(stringsCanonical, chunkListStrings, hashTagDigest)
	stringsCanonical = append(stringsCanonical, canonicalTag[1:]...)

	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short header", valid[:fileContentHeaderSize-1]},
		{"bad magic", mutate(func(b []byte) []byte { b[0] = 'X'; return b })},
		{"version 0", mutate(func(b []byte) []byte { b[8] = 0; return b })},
		{"version 2", mutate(func(b []byte) []byte { b[8] = 2; return b })},
		{"reserved set", mutate(func(b []byte) []byte { b[12] = 1; return b })},
		{"zero count", mutate(func(b []byte) []byte { b[16], b[17], b[18], b[19] = 0, 0, 0, 0; return b })},
		{"huge count overflow", mutate(func(b []byte) []byte { b[16], b[17], b[18], b[19] = 0xff, 0xff, 0xff, 0xff; return b })},
		{"truncated chunk list", valid[:len(valid)-1]},
		{"invalid mode", mutate(func(b []byte) []byte { b[fileContentHeaderSize] = 2; return b })},
		{"non-canonical string chunk", stringsMode},
		{"canonical digest in strings mode", stringsCanonical},
		{"trailing byte", append(append([]byte(nil), valid...), 0)},
	}
	for _, tc := range cases {
		if _, err := DecodeFileContent(tc.data); err == nil {
			t.Fatalf("DecodeFileContent accepted %s", tc.name)
		}
	}
}

type hasPutCountingStore struct {
	store.Store
	puts int
}

func (s *hasPutCountingStore) PutIfAbsent(ctx context.Context, key string, r io.Reader) (string, error) {
	s.puts++
	return s.Store.PutIfAbsent(ctx, key, r)
}

func (s *hasPutCountingStore) Has(key string) bool {
	if h, ok := s.Store.(interface{ Has(string) bool }); ok {
		return h.Has(key)
	}
	return false
}

func TestWriteReadFileContentUnsealedAndSealed(t *testing.T) {
	ctx := context.Background()
	chunks := []string{testChunkHash("x1"), testChunkHash("x2"), testChunkHash("x1")}
	fc := fileContentForChunks(chunks)

	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{name: "plain"},
		{name: "sealed", cipher: testCipher(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cs := &hasPutCountingStore{Store: base}
			if err := WriteFileContentSealed(ctx, cs, fc, tc.cipher); err != nil {
				t.Fatalf("WriteFileContentSealed: %v", err)
			}
			fc2 := FileContent{FileHash: mustFileHashForChunks([]string{testChunkHash("y")}), Chunks: []string{testChunkHash("y")}}
			if err := WriteFileContentSealed(ctx, cs, fc2, tc.cipher); err != nil {
				t.Fatalf("WriteFileContentSealed second: %v", err)
			}
			if cs.puts != 2 {
				t.Fatalf("puts = %d, want 2", cs.puts)
			}
			got, err := ReadFileContentSealed(ctx, base, fc.FileHash, tc.cipher)
			if err != nil {
				t.Fatalf("ReadFileContentSealed: %v", err)
			}
			if got.FileHash != fc.FileHash || !reflect.DeepEqual(got.Chunks, chunks) {
				t.Fatalf("read back %+v, want %+v", got, fc)
			}
			// Unsealed record is stored as raw canonical bytes.
			rc, _, err := base.Get(ctx, FileContentKey(fc.FileHash))
			if err != nil {
				t.Fatal(err)
			}
			wire, _ := io.ReadAll(rc)
			_ = rc.Close()
			if tc.cipher == nil {
				plain, _ := EncodeFileContent(fc)
				if !bytes.Equal(wire, plain) {
					t.Fatal("unsealed file content bytes differ from canonical encoding")
				}
			} else if bytes.Contains(wire, []byte(fileContentFormatMagic)) {
				t.Fatal("encrypted file content leaked plaintext magic")
			}
			// Second write is idempotent and skipped before encoding/putting.
			if err := WriteFileContentSealed(ctx, cs, fc, tc.cipher); err != nil {
				t.Fatalf("idempotent rewrite: %v", err)
			}
			if cs.puts != 2 {
				t.Fatalf("idempotent rewrite issued a put (puts=%d)", cs.puts)
			}
			gotAgain, err := ReadFileContentSealed(ctx, base, fc.FileHash, tc.cipher)
			if err != nil {
				t.Fatalf("read after rewrite: %v", err)
			}
			if !reflect.DeepEqual(gotAgain, got) {
				t.Fatal("idempotent rewrite changed file content record")
			}
		})
	}
}

type prefetchCountingStore struct {
	store.Store
	prefetched []string
}

func (p *prefetchCountingStore) PrefetchGetURLs(ctx context.Context, keys []string) error {
	p.prefetched = append(p.prefetched, keys...)
	return nil
}

func TestReadFileContentErrorsAndLegacyRejected(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chunks := []string{testChunkHash("r1")}
	fc := fileContentForChunks(chunks)

	if _, err := ReadFileContent(ctx, base, fc.FileHash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing record err = %v, want ErrNotFound wrapping", err)
	}

	// Record bytes at the wrong content-addressed key fail Merkle verification.
	plain, err := EncodeFileContent(fc)
	if err != nil {
		t.Fatal(err)
	}
	wrongHash := mustFileHashForChunks([]string{testChunkHash("different")})
	if err := putLogicalPlain(ctx, base, FileContentKey(wrongHash), plain, store.CodecRaw, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFileContent(ctx, base, wrongHash); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("mismatched Merkle root err = %v", err)
	}

	// Old recipe format bytes at a file-content key are rejected.
	recipeBytes, err := encodeRecipe(chunks)
	if err != nil {
		t.Fatal(err)
	}
	otherChunks := []string{testChunkHash("r2")}
	other := fileContentForChunks(otherChunks)
	if err := putLogicalPlain(ctx, base, FileContentKey(other.FileHash), recipeBytes, store.CodecRaw, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFileContent(ctx, base, other.FileHash); err == nil || !strings.Contains(err.Error(), "invalid file content header") {
		t.Fatalf("legacy recipe bytes err = %v", err)
	}

	// Sealed record with the canonical AAD reads only with the matching cipher;
	// decrypt failures wrap furlcrypto.ErrCorruptCipher.
	cipher := testCipher(t)
	var wrongKey [32]byte
	for i := range wrongKey {
		wrongKey[i] = byte(200 - i)
	}
	wrongCipher, err := furlcrypto.NewCipher(wrongKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFileContentSealed(ctx, base, fc, cipher); err != nil {
		t.Fatalf("WriteFileContentSealed(sealed): %v", err)
	}
	if _, err := ReadFileContentSealed(ctx, base, fc.FileHash, wrongCipher); !errors.Is(err, furlcrypto.ErrCorruptCipher) {
		t.Fatalf("wrong cipher err = %v, want ErrCorruptCipher", err)
	}
	if _, err := ReadFileContent(ctx, base, fc.FileHash); err == nil {
		t.Fatal("sealed record read as unencrypted")
	}
	// Wrong AAD on a sealed write: a record sealed under a different AAD does
	// not open with the file AAD.
	hash2 := mustFileHashForChunks([]string{testChunkHash("r3")})
	plain2, err := EncodeFileContent(FileContent{FileHash: hash2, Chunks: []string{testChunkHash("r3")}})
	if err != nil {
		t.Fatal(err)
	}
	sealedWrongAAD, err := cipher.Seal(furlcrypto.DomainMeta, "recipe:"+hash2, plain2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.PutIfAbsent(ctx, FileContentKey(hash2), bytes.NewReader(sealedWrongAAD)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFileContentSealed(ctx, base, hash2, cipher); !errors.Is(err, furlcrypto.ErrCorruptCipher) {
		t.Fatalf("wrong AAD err = %v, want ErrCorruptCipher", err)
	}
}

func TestWriteFileContentsSealedDedupeSkipAndValidation(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := &putCountingStore{Store: base}
	chunksA := []string{testChunkHash("fa"), testChunkHash("fb"), testChunkHash("fa")}
	chunksB := []string{testChunkHash("fc")}
	fcA := fileContentForChunks(chunksA)
	fcB := fileContentForChunks(chunksB)
	entries := []Entry{
		{Path: "a1", Kind: "file", Mode: 0o644, Size: 10, FileHash: fcA.FileHash, Chunks: chunksA},
		{Path: "a2", Kind: "file", Mode: 0o644, Size: 10, FileHash: fcA.FileHash, Chunks: chunksA},
		{Path: "b", Kind: "file", Mode: 0o644, Size: 5, FileHash: fcB.FileHash, Chunks: chunksB},
		{Path: "empty", Kind: "file", Mode: 0o644, Size: 0, FileHash: chunk.Hex(chunk.HashBytes(nil))},
		{Path: "link", Kind: "symlink", LinkTarget: "a1", FileHash: fcA.FileHash, Chunks: chunksA},
		{Path: "nochunks", Kind: "file", Mode: 0o644, Size: 99, FileHash: fcB.FileHash},
	}
	if err := WriteFileContentsSealed(ctx, cs, entries, map[string]struct{}{fcB.FileHash: {}}, nil); err != nil {
		t.Fatalf("WriteFileContentsSealed: %v", err)
	}
	if cs.puts != 1 {
		t.Fatalf("puts = %d, want 1 (deduped/skipped entries)", cs.puts)
	}
	if _, err := ReadFileContent(ctx, base, fcA.FileHash); err != nil {
		t.Fatalf("record A missing: %v", err)
	}
	if _, err := ReadFileContent(ctx, base, fcB.FileHash); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("skipped record B exists: err=%v", err)
	}

	// All-skip writes nothing.
	cs.puts = 0
	if err := WriteFileContentsSealed(ctx, cs, entries, map[string]struct{}{fcA.FileHash: {}, fcB.FileHash: {}}, nil); err != nil {
		t.Fatal(err)
	}
	if cs.puts != 0 {
		t.Fatalf("puts with full skip = %d, want 0", cs.puts)
	}

	// Conflicting FileHash/chunks fails before writing anything.
	badBase, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	badCS := &putCountingStore{Store: badBase}
	badEntries := []Entry{{Path: "bad", Kind: "file", Mode: 0o644, Size: 3, FileHash: fcA.FileHash, Chunks: chunksB}}
	if err := WriteFileContentsSealed(ctx, badCS, badEntries, nil, nil); err == nil {
		t.Fatal("WriteFileContentsSealed accepted conflicting FileHash/chunks")
	}
	if badCS.puts != 0 {
		t.Fatalf("conflicting entry wrote %d objects", badCS.puts)
	}
	// Same FileHash with different chunk lists is rejected.
	conflictBase, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	conflicting := []Entry{
		{Path: "x", Kind: "file", Mode: 0o644, Size: 3, FileHash: fcA.FileHash, Chunks: chunksA},
		{Path: "y", Kind: "file", Mode: 0o644, Size: 3, FileHash: fcA.FileHash, Chunks: chunksB},
	}
	if err := WriteFileContentsSealed(ctx, conflictBase, conflicting, nil, nil); err == nil {
		t.Fatal("WriteFileContentsSealed accepted conflicting duplicate FileHash")
	}
}

func TestResolveEntryChunksSealedPopulatesDedupesAndValidates(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chunksA := []string{testChunkHash("ra1"), testChunkHash("ra2")}
	chunksB := []string{testChunkHash("rb1")}
	fcA := fileContentForChunks(chunksA)
	fcB := fileContentForChunks(chunksB)
	if err := WriteFileContent(ctx, base, fcA); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileContent(ctx, base, fcB); err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: base}

	entries := []Entry{
		{Path: "a1", Kind: "file", Mode: 0o644, Size: 10, FileHash: fcA.FileHash},
		{Path: "a2", Kind: "file", Mode: 0o644, Size: 10, FileHash: fcA.FileHash},
		{Path: "b", Kind: "file", Mode: 0o644, Size: 5, FileHash: fcB.FileHash},
		{Path: "populated", Kind: "file", Mode: 0o644, Size: 5, FileHash: fcA.FileHash, Chunks: chunksA},
		{Path: "empty", Kind: "file", Mode: 0o644, Size: 0, FileHash: chunk.Hex(chunk.HashBytes(nil))},
		{Path: "link", Kind: "symlink", LinkTarget: "a1", FileHash: chunk.Hex(chunk.HashBytes([]byte("a1")))},
	}
	if err := ResolveEntryChunksSealed(ctx, cs, entries, nil); err != nil {
		t.Fatalf("ResolveEntryChunksSealed: %v", err)
	}
	for _, idx := range []int{0, 1} {
		if !reflect.DeepEqual(entries[idx].Chunks, chunksA) {
			t.Fatalf("entry %d chunks = %v, want %v", idx, entries[idx].Chunks, chunksA)
		}
	}
	if !reflect.DeepEqual(entries[2].Chunks, chunksB) {
		t.Fatalf("entry b chunks = %v, want %v", entries[2].Chunks, chunksB)
	}
	if entries[3].Chunks == nil || !reflect.DeepEqual(entries[3].Chunks, chunksA) {
		t.Fatal("already-populated entry was modified")
	}
	if entries[4].Chunks != nil || entries[5].Chunks != nil {
		t.Fatal("empty/symlink entries gained chunks")
	}
	// Each unique record is read exactly once.
	if got := cs.gets[FileContentKey(fcA.FileHash)]; got != 1 {
		t.Fatalf("record A gets = %d, want 1 (deduped across paths)", got)
	}
	if got := cs.gets[FileContentKey(fcB.FileHash)]; got != 1 {
		t.Fatalf("record B gets = %d, want 1", got)
	}

	// Missing record errors and leaves unresolved entries untouched.
	missingChunks := []string{testChunkHash("missing")}
	missingFC := fileContentForChunks(missingChunks)
	missingEntries := []Entry{{Path: "m", Kind: "file", Mode: 0o644, Size: 4, FileHash: missingFC.FileHash}}
	err = ResolveEntryChunksSealed(ctx, base, missingEntries, nil)
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing record err = %v, want ErrNotFound wrapping", err)
	}

	// Conflicting populated chunks are rejected.
	conflict := []Entry{{Path: "c", Kind: "file", Mode: 0o644, Size: 4, FileHash: fcA.FileHash, Chunks: chunksB}}
	if err := ResolveEntryChunksSealed(ctx, base, conflict, nil); err == nil {
		t.Fatal("ResolveEntryChunksSealed accepted conflicting populated chunks")
	}

	// Sealed records resolve with the matching cipher.
	cipher := testCipher(t)
	sealedBase, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFileContentSealed(ctx, sealedBase, fcA, cipher); err != nil {
		t.Fatal(err)
	}
	sealedEntries := []Entry{{Path: "sa", Kind: "file", Mode: 0o644, Size: 10, FileHash: fcA.FileHash}}
	if err := ResolveEntryChunksSealed(ctx, sealedBase, sealedEntries, cipher); err != nil {
		t.Fatalf("sealed resolve: %v", err)
	}
	if !reflect.DeepEqual(sealedEntries[0].Chunks, chunksA) {
		t.Fatalf("sealed resolved chunks = %v", sealedEntries[0].Chunks)
	}
}

func TestResolveEntryChunksPrefetchInOneWave(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var entries []Entry
	for i := 0; i < 6; i++ {
		chunks := []string{testChunkHash("pf-" + string(rune('a'+i)))}
		fc := fileContentForChunks(chunks)
		if err := WriteFileContent(ctx, base, fc); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, Entry{Path: "f" + string(rune('a'+i)), Kind: "file", Mode: 0o644, Size: 2, FileHash: fc.FileHash})
	}
	ds := &delayedGetStore{Store: base, delay: 5 * time.Millisecond}
	ps := &prefetchCountingStore{Store: ds}
	if err := ResolveEntryChunksSealed(ctx, ps, entries, nil); err != nil {
		t.Fatalf("ResolveEntryChunksSealed: %v", err)
	}
	if len(ps.prefetched) != len(entries) {
		t.Fatalf("prefetched %d keys, want %d", len(ps.prefetched), len(entries))
	}
	for _, k := range ps.prefetched {
		if !strings.HasPrefix(k, FileContentKeyPrefix) || !strings.HasSuffix(k, ".flc") {
			t.Fatalf("unexpected prefetch key %q", k)
		}
	}
	if got := ds.maxInFlight.Load(); got < 2 {
		t.Fatalf("peak in-flight gets = %d, want parallel >= 2", got)
	}
	if got := ds.gets.Load(); got != int64(len(entries)) {
		t.Fatalf("gets = %d, want %d", got, len(entries))
	}
}

func TestManifestFileContentRefsHelpers(t *testing.T) {
	chunksA := []string{testChunkHash("ha")}
	chunksB := []string{testChunkHash("hb")}
	fcA := fileContentForChunks(chunksA)
	fcB := fileContentForChunks(chunksB)
	entries := []Entry{
		{Path: "a", Kind: "file", Mode: 0o644, Size: 1, FileHash: fcA.FileHash, Chunks: chunksA},
		{Path: "b", Kind: "file", Mode: 0o644, Size: 1, FileHash: fcB.FileHash, Chunks: chunksB},
		{Path: "a2", Kind: "file", Mode: 0o644, Size: 1, FileHash: fcA.FileHash, Chunks: chunksA},
		{Path: "link", Kind: "symlink", LinkTarget: "a", FileHash: fcB.FileHash},
		{Path: "empty", Kind: "file", Mode: 0o644, Size: 0},
	}
	m := Manifest{Version: Version, Kind: KindLeaf, Entries: entries}
	plain, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := ManifestPlainFileRefs(plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("refs = %v, want 2 unique hashes", refs)
	}
	// Sorted unique.
	if refs[0] >= refs[1] {
		t.Fatalf("refs not sorted/unique: %v", refs)
	}
	want := []string{fcA.FileHash, fcB.FileHash}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	if !reflect.DeepEqual(refs, want) {
		t.Fatalf("refs = %v, want %v", refs, want)
	}
	// Sealed object refs helper decodes compressed/encrypted manifest bytes.
	cipher := testCipher(t)
	built, err := BuildWithCipher(entries, cipher)
	if err != nil {
		t.Fatal(err)
	}
	plain2, err := encodeManifestWithRecipes(built.Root, manifestEncodeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := compress(plain2)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := cipher.Seal(furlcrypto.DomainMeta, "manifest:"+built.RootHash, wire)
	if err != nil {
		t.Fatal(err)
	}
	gotRefs, err := ManifestObjectFileRefs(built.RootHash, sealed, cipher)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotRefs) != 2 {
		t.Fatalf("object refs = %v, want 2", gotRefs)
	}
}

func FuzzDecodeFileContentBinary(f *testing.F) {
	chunks := []string{testChunkHash("fuzz-a"), testChunkHash("fuzz-a"), testChunkHash("fuzz-b")}
	if seed, err := EncodeFileContent(fileContentForChunks(chunks)); err == nil {
		f.Add(seed)
		for _, n := range []int{0, 8, fileContentHeaderSize - 1, fileContentHeaderSize, len(seed) / 2, len(seed) - 1} {
			if n > 0 && n < len(seed) {
				f.Add(seed[:n])
			}
		}
		f.Add(append(append([]byte(nil), seed...), 0))
	}
	f.Add([]byte(fileContentFormatMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodeFileContentBinary(data)
		if err != nil {
			return
		}
		again, err := encodeFileContent(got)
		if err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
		if !bytes.Equal(again, data) {
			t.Fatalf("file content decode/encode not canonical")
		}
		got2, err := decodeFileContentBinary(again)
		if err != nil || !reflect.DeepEqual(got, got2) {
			t.Fatalf("second decode mismatch: %v", err)
		}
	})
}
