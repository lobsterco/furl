package history

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

func TestCommitLogicalKeyHasNoJSONSuffix(t *testing.T) {
	h := strings.Repeat("ab", 32)
	if got := LogicalKey(KindCommit, h); got != "commits/"+h {
		t.Fatalf("LogicalKey(commit) = %q, want commits/<hash>", got)
	}
	if kind, got, ok := ParseLogicalKey("commits/" + h); !ok || kind != KindCommit || got != h {
		t.Fatalf("ParseLogicalKey(new commit key) = (%q, %q, %v)", kind, got, ok)
	}
	for _, legacy := range []string{
		"commits/" + h + ".json",
		"commits/",
		"commits/a/b",
	} {
		if kind, got, ok := ParseLogicalKey(legacy); ok {
			t.Fatalf("ParseLogicalKey(%q) = (%q, %q, true); want rejected", legacy, kind, got)
		}
	}

	legacyEntry := Entry{Key: "commits/" + h + ".json", Kind: KindCommit, Hash: h, Offset: PackHeaderLen, StoredLen: 1, RawLen: 1}
	if err := validateEntry(legacyEntry, 0); !errors.Is(err, ErrCorruptPack) {
		t.Fatalf("validateEntry(legacy commit key) err=%v, want ErrCorruptPack", err)
	}
	footerJSON, err := json.Marshal(packFooter{Version: int(PackVersion), Entries: []Entry{legacyEntry}})
	if err != nil {
		t.Fatal(err)
	}
	footer, err := zstdCompress(footerJSON)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeFooter(footer, nil); !errors.Is(err, ErrCorruptPack) {
		t.Fatalf("decodeFooter(legacy commit key) err=%v, want ErrCorruptPack", err)
	}

	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: strings.Repeat("c", 64),
		PackSize: 100,
		Entries:  []Entry{legacyEntry},
	}}}
	if _, err := encodeIndexBinary(doc); err == nil {
		t.Fatal("encodeIndexBinary accepted legacy commits/<hash>.json entry")
	}

	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	if _, err := hs.PutPlainObject(ctx, store.PlainObject{
		Key:   "commits/" + h + ".json",
		Plain: []byte("{}"),
		Codec: store.CodecRaw,
	}); err == nil {
		t.Fatal("PutPlainObject accepted legacy commits/<hash>.json key")
	}
	if plain, ok, err := hs.GetPlain(ctx, "commits/"+h+".json", nil); err != nil || ok || plain != nil {
		t.Fatalf("GetPlain(legacy commit key) = (%q, %v, %v), want not metadata", plain, ok, err)
	}
}

func TestHistoryPackCommitKeyAndAAD(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hs := Wrap(raw)
	commit := manifest.Commit{
		Version:   manifest.CommitVersion,
		Manifest:  strings.Repeat("12", 32),
		CreatedAt: time.Unix(1700000000, 0).UTC(),
		Message:   "packed commit key",
	}
	hash, err := manifest.WriteCommitSealed(ctx, hs, commit, nil)
	if err != nil {
		t.Fatalf("WriteCommitSealed: %v", err)
	}
	if err := hs.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	packs, err := raw.List(ctx, PacksPrefix)
	if err != nil || len(packs) != 1 {
		t.Fatalf("history packs = %d err=%v, want 1", len(packs), err)
	}
	packHash := strings.TrimSuffix(strings.TrimPrefix(packs[0].Key, PacksPrefix), ".pack")
	entries, err := ReadPackFooter(ctx, raw, packHash, packs[0].Size, nil)
	if err != nil {
		t.Fatalf("ReadPackFooter: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("pack entries = %d, want 1", len(entries))
	}
	if entries[0].Kind != KindCommit || entries[0].Hash != hash || entries[0].Key != manifest.CommitKey(hash) {
		t.Fatalf("pack entry = %+v, want key %s", entries[0], manifest.CommitKey(hash))
	}
	if strings.HasSuffix(entries[0].Key, ".json") {
		t.Fatalf("pack commit key %q still has .json suffix", entries[0].Key)
	}
	fresh := Wrap(raw)
	got, err := manifest.ReadCommitSealed(ctx, fresh, hash, nil)
	if err != nil || got.Message != commit.Message {
		t.Fatalf("ReadCommitSealed via history = (%+v, %v)", got, err)
	}

	// aadFor uses commit:<hash>; the removed snapshot:<hash> AAD is rejected.
	if got := aadFor(KindCommit, hash); got != "commit:"+hash {
		t.Fatalf("aadFor(commit) = %q, want commit:<hash>", got)
	}
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 9)
	}
	cipher, err := furlcrypto.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	rawEnc, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hsEnc := Wrap(rawEnc)
	hsEnc.SetCipher(cipher)
	if _, err := hsEnc.PutPlainObject(ctx, store.PlainObject{
		Key:   manifest.CommitKey(hash),
		Plain: []byte("sealed"),
		Codec: store.CodecRaw,
		AAD:   "snapshot:" + hash,
	}); err == nil {
		t.Fatal("PutPlainObject accepted old snapshot:<hash> AAD")
	}
	if _, err := hsEnc.PutPlainObject(ctx, store.PlainObject{
		Key:   manifest.CommitKey(hash),
		Plain: []byte("sealed"),
		Codec: store.CodecRaw,
		AAD:   "commit:" + hash,
	}); err != nil {
		t.Fatalf("PutPlainObject rejected commit:<hash> AAD: %v", err)
	}
}
