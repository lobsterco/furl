package history

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

func historyTestFileContent(t *testing.T, seed string) manifest.FileContent {
	t.Helper()
	chunks := make([]string, 0, 4)
	for i := 0; i < 3; i++ {
		chunks = append(chunks, chunk.Hex(chunk.HashBytes([]byte(seed+string(rune('a'+i))))))
	}
	chunks = append(chunks, chunks[0]) // repeated chunk is legitimate
	h := blake3.New()
	for _, c := range chunks {
		b, err := chunk.ParseHex(c)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = h.Write(b[:])
	}
	var fh [32]byte
	copy(fh[:], h.Sum(nil))
	return manifest.FileContent{FileHash: chunk.Hex(fh), Chunks: chunks}
}

func TestFileContentLogicalKeyKindAndAAD(t *testing.T) {
	h := strings.Repeat("ab", 32)
	wantKey := "files/" + h + ".flc"
	if got := LogicalKey(KindFileContent, h); got != wantKey {
		t.Fatalf("LogicalKey(filecontent) = %q, want %q", got, wantKey)
	}
	kind, got, ok := ParseLogicalKey(wantKey)
	if !ok || kind != KindFileContent || got != h {
		t.Fatalf("ParseLogicalKey(filecontent key) = (%q, %q, %v)", kind, got, ok)
	}
	for _, bad := range []string{
		"files/" + h,
		"files/" + h + ".zst",
		"files/.flc",
		"files/",
		"manifests/" + h + ".flc",
	} {
		if k, v, ok := ParseLogicalKey(bad); ok {
			t.Fatalf("ParseLogicalKey(%q) = (%q, %q, true); want rejected", bad, k, v)
		}
	}
	if got := aadFor(KindFileContent, h); got != "file:"+h {
		t.Fatalf("aadFor(filecontent) = %q, want file:<hash>", got)
	}
	if logicalCompressed(KindFileContent) {
		t.Fatal("file content record must be stored uncompressed")
	}
	if isContentAddressed(KindFileContent) {
		t.Fatal("file content key is a Merkle root, not a plaintext hash")
	}
	if indexKindCodeMust(t, KindFileContent) != 6 {
		t.Fatalf("file content index kind code != 6")
	}
	if isMetadataPrefix("files/") != true || isMetadataPrefix("files") != false {
		t.Fatal("isMetadataPrefix(files/) mismatch")
	}
	if !mayIncludeMetadata("fi") || !mayIncludeMetadata("files/") || !mayIncludeMetadata("") {
		t.Fatal("mayIncludeMetadata(files/) mismatch")
	}
}

func indexKindCodeMust(t *testing.T, kind string) uint8 {
	t.Helper()
	code, ok := indexKindCode(kind)
	if !ok {
		t.Fatalf("indexKindCode(%q) rejected", kind)
	}
	back, ok := indexKindString(code)
	if !ok || back != kind {
		t.Fatalf("indexKindString(%d) = %q ok=%v", code, back, ok)
	}
	prefix, suffix, ok := indexKeyLayout(kind)
	if !ok || prefix != "files/" || suffix != ".flc" {
		t.Fatalf("indexKeyLayout(filecontent) = (%q, %q, %v)", prefix, suffix, ok)
	}
	return code
}

func TestHistoryPackFileContentRoundTripUnsealedAndSealed(t *testing.T) {
	ctx := context.Background()
	fc := historyTestFileContent(t, "packed")
	var keyBytes [32]byte
	for i := range keyBytes {
		keyBytes[i] = byte(i + 21)
	}
	cipher, err := furlcrypto.NewCipher(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{name: "plain"},
		{name: "sealed", cipher: cipher},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			hs := Wrap(raw)
			hs.SetCipher(tc.cipher)
			if err := manifest.WriteFileContentSealed(ctx, hs, fc, tc.cipher); err != nil {
				t.Fatalf("WriteFileContentSealed: %v", err)
			}
			if err := hs.Flush(ctx); err != nil {
				t.Fatalf("Flush: %v", err)
			}
			packs, err := raw.List(ctx, PacksPrefix)
			if err != nil || len(packs) != 1 {
				t.Fatalf("history packs = %d err=%v, want 1", len(packs), err)
			}
			packHash := strings.TrimSuffix(strings.TrimPrefix(packs[0].Key, PacksPrefix), ".pack")
			entries, err := ReadPackFooter(ctx, raw, packHash, packs[0].Size, tc.cipher)
			if err != nil {
				t.Fatalf("ReadPackFooter: %v", err)
			}
			if len(entries) != 1 {
				t.Fatalf("pack entries = %d, want 1", len(entries))
			}
			e := entries[0]
			if e.Kind != KindFileContent || e.Hash != fc.FileHash || e.Key != manifest.FileContentKey(fc.FileHash) {
				t.Fatalf("pack entry = %+v", e)
			}
			plain, perr := manifest.EncodeFileContent(fc)
			if perr != nil {
				t.Fatal(perr)
			}
			if e.RawLen != int64(len(plain)) {
				t.Fatalf("pack entry raw len = %d, want canonical plaintext len %d", e.RawLen, len(plain))
			}
			if tc.cipher != nil && e.Flags&entryFlagSealed == 0 {
				t.Fatal("encrypted file content record is not sealed")
			}
			if tc.cipher == nil && e.Flags&entryFlagSealed != 0 {
				t.Fatal("unencrypted file content record marked sealed")
			}
			// Fresh wrapper reads the packed record back.
			fresh := Wrap(raw)
			fresh.SetCipher(tc.cipher)
			got, err := manifest.ReadFileContentSealed(ctx, fresh, fc.FileHash, tc.cipher)
			if err != nil {
				t.Fatalf("ReadFileContentSealed: %v", err)
			}
			if got.FileHash != fc.FileHash || !reflect.DeepEqual(got.Chunks, fc.Chunks) {
				t.Fatalf("read back %+v, want %+v", got, fc)
			}
			// Listings see the virtual files/ prefix; no loose files directory exists.
			infos, err := fresh.List(ctx, "files/")
			if err != nil || len(infos) != 1 || infos[0].Key != manifest.FileContentKey(fc.FileHash) {
				t.Fatalf("files/ listing = %+v err=%v", infos, err)
			}
			if loose, lerr := raw.List(ctx, "files/"); lerr != nil || len(loose) != 0 {
				t.Fatalf("loose files/ objects = %+v err=%v", loose, lerr)
			}
			// Wrong cipher fails to decrypt the packed member.
			if tc.cipher != nil {
				var otherKey [32]byte
				for i := range otherKey {
					otherKey[i] = byte(99 - i)
				}
				other, err := furlcrypto.NewCipher(otherKey)
				if err != nil {
					t.Fatal(err)
				}
				bad := Wrap(raw)
				bad.SetCipher(other)
				if _, err := manifest.ReadFileContentSealed(ctx, bad, fc.FileHash, other); err == nil {
					t.Fatal("read encrypted file content with wrong cipher")
				}
			}
		})
	}
}

func TestHistoryPutPlainObjectFileContentCodecAndAAD(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fc := historyTestFileContent(t, "plainobj")
	plain, err := manifest.EncodeFileContent(fc)
	if err != nil {
		t.Fatal(err)
	}
	var keyBytes [32]byte
	for i := range keyBytes {
		keyBytes[i] = byte(i + 5)
	}
	cipher, err := furlcrypto.NewCipher(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	hs.SetCipher(cipher)
	if _, err := hs.PutPlainObject(ctx, store.PlainObject{
		Key:   manifest.FileContentKey(fc.FileHash),
		Plain: plain,
		Codec: store.CodecZstd,
		AAD:   "file:" + fc.FileHash,
	}); err == nil {
		t.Fatal("PutPlainObject accepted zstd codec for file content")
	}
	if _, err := hs.PutPlainObject(ctx, store.PlainObject{
		Key:   manifest.FileContentKey(fc.FileHash),
		Plain: plain,
		Codec: store.CodecRaw,
		AAD:   "recipe:" + fc.FileHash,
	}); err == nil {
		t.Fatal("PutPlainObject accepted wrong AAD for file content")
	}
	if _, err := hs.PutPlainObject(ctx, store.PlainObject{
		Key:   manifest.FileContentKey(fc.FileHash),
		Plain: plain,
		Codec: store.CodecRaw,
		AAD:   "file:" + fc.FileHash,
	}); err != nil {
		t.Fatalf("PutPlainObject rejected file content AAD: %v", err)
	}
}

func TestHistoryIndexRejectsV4AndEncodesFileContentKind(t *testing.T) {
	h := strings.Repeat("cd", 32)
	entry := Entry{
		Key: manifest.FileContentKey(h), Kind: KindFileContent, Hash: h,
		Offset: PackHeaderLen, StoredLen: 32, RawLen: 128, Codec: memberCodecRaw,
	}
	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("ef", 32), PackSize: 4096, Entries: []Entry{entry},
	}}}
	wire, err := encodeIndexPayload(doc)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	got, err := ParseIndex(wire, nil)
	if err != nil {
		t.Fatalf("ParseIndex: %v", err)
	}
	if len(got.Packs) != 1 || len(got.Packs[0].Entries) != 1 || got.Packs[0].Entries[0].Kind != KindFileContent || got.Packs[0].Entries[0].Key != manifest.FileContentKey(h) {
		t.Fatalf("decoded doc = %+v", got)
	}
	// A v4 index object is rejected (clean-start format bump).
	v4 := doc
	v4.Version = 4
	v4Wire, err := encodeIndexPayload(v4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseIndex(v4Wire, nil); !errors.Is(err, ErrCorruptPack) {
		t.Fatalf("ParseIndex(v4) err = %v, want ErrCorruptPack", err)
	}
	if _, err := parseIndexPrefix(v4Wire); !errors.Is(err, ErrCorruptPack) {
		t.Fatalf("parseIndexPrefix(v4) err = %v, want ErrCorruptPack", err)
	}
}
