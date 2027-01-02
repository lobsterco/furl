package history

import (
	"context"
	"encoding/hex"
	"reflect"
	"testing"
	"time"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

func historyCommitTestKey(t *testing.T, tag string) string {
	t.Helper()
	var d [32]byte
	for i := range d {
		d[i] = byte(i) + byte(len(tag))
	}
	copy(d[:], tag)
	return hex.EncodeToString(d[:])
}

// TestHistoryPackCommitRecordRoundTrip stores real FURLCMIT v1 commit records
// through the history metadata pack layer and reads them back through a fresh
// wrapper, for plaintext and encrypted repositories.
func TestHistoryPackCommitRecordRoundTrip(t *testing.T) {
	ctx := context.Background()
	commit := manifest.Commit{
		Version:     1,
		Parents:     []string{historyCommitTestKey(t, "parent-a"), historyCommitTestKey(t, "parent-b")},
		Manifest:    historyCommitTestKey(t, "manifest"),
		CreatedAt:   time.Date(2027, 1, 2, 3, 4, 5, 6, time.UTC),
		Author:      "A <a@example.com>",
		AuthorName:  "A",
		AuthorEmail: "a@example.com",
		Message:     "history pack commit ✓",
		Meta:        map[string]string{"b": "2", "a": "1"},
		Signature:   &furlcrypto.Signature{Format: "sshsig", PublicKey: "ssh-ed25519 AAAA", Signature: "U0lHTg=="},
	}
	canonical, err := manifest.EncodeCommit(commit)
	if err != nil {
		t.Fatalf("EncodeCommit: %v", err)
	}

	var key [32]byte
	for i := range key {
		key[i] = byte(i + 11)
	}
	cipher, err := furlcrypto.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{{"plain", nil}, {"sealed", cipher}} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			hs := Wrap(raw)
			hs.SetCipher(tc.cipher)
			hash, err := manifest.WriteCommitSealed(ctx, hs, commit, tc.cipher)
			if err != nil {
				t.Fatalf("WriteCommitSealed: %v", err)
			}
			if err := hs.Flush(ctx); err != nil {
				t.Fatalf("Flush: %v", err)
			}
			// Metadata lives in history packs, never as loose commits/ objects.
			if infos, err := raw.List(ctx, "commits/"); err != nil || len(infos) != 0 {
				t.Fatalf("loose commits/ objects = %d err=%v, want 0", len(infos), err)
			}
			if packs, err := raw.List(ctx, PacksPrefix); err != nil || len(packs) != 1 {
				t.Fatalf("history packs = %d err=%v, want 1", len(packs), err)
			}
			// A fresh history wrapper resolves the commit through the index.
			fresh := Wrap(raw)
			fresh.SetCipher(tc.cipher)
			got, err := manifest.ReadCommitSealed(ctx, fresh, hash, tc.cipher)
			if err != nil {
				t.Fatalf("ReadCommitSealed: %v", err)
			}
			if !reflect.DeepEqual(*got, commit) {
				t.Fatalf("commit round-trip mismatch:\n got=%+v\nwant=%+v", *got, commit)
			}
			reencoded, err := manifest.EncodeCommit(*got)
			if err != nil {
				t.Fatalf("re-encode: %v", err)
			}
			if string(reencoded) != string(canonical) {
				t.Fatalf("history pack commit bytes not canonical:\n got=%x\nwant=%x", reencoded, canonical)
			}
			if tc.cipher != nil {
				if _, err := manifest.ReadCommitSealed(ctx, fresh, hash, nil); err == nil {
					t.Fatal("sealed commit readable without cipher")
				}
			}
		})
	}
}
