package history

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
)

func TestCompactDeduplicatesLogicalKeysAcrossInputPacks(t *testing.T) {
	ctx := context.Background()
	raw, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shared := []byte("shared metadata payload")
	sharedHash := hashHex(shared)
	sharedKey := LogicalKey(KindCommit, sharedHash)
	a := []byte("only in pack a")
	aHash := hashHex(a)
	aKey := LogicalKey(KindCommit, aHash)
	b := []byte("only in pack b")
	bHash := hashHex(b)
	bKey := LogicalKey(KindCommit, bHash)

	for _, members := range [][]packMember{
		{
			{key: sharedKey, kind: KindCommit, hash: sharedHash, plain: shared},
			{key: aKey, kind: KindCommit, hash: aHash, plain: a},
		},
		{
			{key: sharedKey, kind: KindCommit, hash: sharedHash, plain: shared},
			{key: bKey, kind: KindCommit, hash: bHash, plain: b},
		},
	} {
		rawPack, info, perr := encodePack(members, nil)
		if perr != nil {
			t.Fatalf("encodePack: %v", perr)
		}
		if _, perr := raw.PutIfAbsent(ctx, PacksPrefix+info.PackHash+".pack", bytes.NewReader(rawPack)); perr != nil && !errors.Is(perr, store.ErrAlreadyExists) {
			t.Fatalf("put pack: %v", perr)
		}
		doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{PackHash: info.PackHash, PackSize: info.PackSize, Entries: info.Entries}}}
		if _, _, perr := writeIndexObject(ctx, raw, doc, "", nil); perr != nil {
			t.Fatalf("write fragment index: %v", perr)
		}
	}

	hs := Wrap(raw)
	rep, err := hs.Compact(ctx, CompactOptions{
		Delta:        true,
		HotPacks:     0,
		TargetBytes:  1 << 20,
		MinPackBytes: 1 << 20,
		DeleteOld:    true,
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if rep.Batches == 0 {
		t.Fatalf("Compact did not run: %+v", rep)
	}
	infos, err := raw.List(ctx, IndexesPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) == 0 {
		t.Fatal("no indexes after compaction")
	}
	for _, info := range infos {
		data, rerr := storeIndexDocReader(raw)(ctx, info.Key, info.Size)
		if rerr != nil {
			t.Fatalf("read index %s: %v", info.Key, rerr)
		}
		if _, perr := ParseIndex(data, nil); perr != nil {
			t.Fatalf("ParseIndex(%s): %v", info.Key, perr)
		}
	}
	fresh := Wrap(raw)
	for key, want := range map[string][]byte{sharedKey: shared, aKey: a, bKey: b} {
		rc, _, gerr := fresh.Get(ctx, key)
		if gerr != nil {
			t.Fatalf("fresh Get(%s): %v", key, gerr)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, want) {
			t.Fatalf("fresh Get(%s) payload mismatch", key)
		}
	}
}
