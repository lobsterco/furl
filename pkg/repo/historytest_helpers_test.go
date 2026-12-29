package repo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/history"
	"github.com/lobsterco/furl/pkg/store"
)

// logicalView returns a fresh history-pack-aware view over a raw store for
// tests that previously inspected loose logical keys directly.
func logicalView(t *testing.T, st store.Store, cipher *furlcrypto.Cipher) *history.Store {
	t.Helper()
	hv := history.Wrap(st)
	hv.SetCipher(cipher)
	return hv
}

func packedEntry(t *testing.T, ctx context.Context, raw store.Store, cipher *furlcrypto.Cipher, key string) (packKey string, entry history.Entry) {
	t.Helper()
	infos, err := raw.List(ctx, history.IndexesPrefix)
	if err != nil {
		t.Fatalf("list history indexes: %v", err)
	}
	for _, info := range infos {
		rc, _, err := raw.Get(ctx, info.Key)
		if err != nil {
			t.Fatalf("get index %s: %v", info.Key, err)
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			t.Fatal(rerr)
		}
		doc, perr := history.ParseIndex(data, cipher)
		if perr != nil {
			t.Fatalf("parse index %s: %v", info.Key, perr)
		}
		for _, p := range doc.Packs {
			for _, e := range p.Entries {
				if e.Key == key {
					return history.PacksPrefix + p.PackHash + ".pack", e
				}
			}
		}
	}
	t.Fatalf("packed entry %s not found", key)
	return "", history.Entry{}
}

// corruptPackedMember rewrites one member's bytes inside its pack (simulating
// a malicious storage server) and returns a restore function.
func corruptPackedMember(t *testing.T, ctx context.Context, raw store.Store, cipher *furlcrypto.Cipher, key string, replacement []byte) func() {
	t.Helper()
	packKey, entry := packedEntry(t, ctx, raw, cipher, key)
	rc, etag, err := raw.Get(ctx, packKey)
	if err != nil {
		t.Fatalf("get pack %s: %v", packKey, err)
	}
	orig, rerr := io.ReadAll(rc)
	_ = rc.Close()
	if rerr != nil {
		t.Fatal(rerr)
	}
	mod := append([]byte(nil), orig...)
	start := entry.Offset
	end := entry.Offset + entry.StoredLen
	if replacement == nil {
		// Flip one byte inside the sealed member payload.
		if end <= start {
			t.Fatalf("empty member %s", key)
		}
		mod[int(start+entry.StoredLen/2)] ^= 0xff
	} else {
		if int64(len(replacement)) != entry.StoredLen {
			// Keep member bounds stable: overwrite prefix and keep the tail, or
			// pad with zeros when shorter. This still produces invalid bytes for
			// ciphertext/AAD corruption tests.
			if int64(len(replacement)) > entry.StoredLen {
				mod = append(mod[:start], append(append([]byte(nil), replacement[:entry.StoredLen]...), mod[end:]...)...)
			} else {
				copy(mod[start:end], replacement)
			}
		} else {
			copy(mod[start:end], replacement)
		}
	}
	newETag, err := raw.CompareAndSwap(ctx, packKey, etag, bytes.NewReader(mod))
	if err != nil {
		t.Fatalf("overwrite pack %s: %v", packKey, err)
	}
	return func() {
		if _, rerr := raw.CompareAndSwap(ctx, packKey, newETag, bytes.NewReader(orig)); rerr != nil && !errors.Is(rerr, store.ErrPreconditionFailed) {
			t.Fatalf("restore pack %s: %v", packKey, rerr)
		}
	}
}

func logicalKeyTrimPrefix(key, prefix string) string {
	return strings.TrimPrefix(key, prefix)
}
