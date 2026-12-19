package manifest

import (
	"context"
	"strings"
	"sync"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func TestCommitLogChunkRoundTripSealedAndConcurrent(t *testing.T) {
	ctx := context.Background()
	cipher := testCipher(t)
	anchor := strings.Repeat("a", 64)
	chunk := &CommitLogChunk{
		Anchor: anchor,
		Next:   strings.Repeat("b", 64),
		Entries: []CommitLogEntry{
			{Hash: anchor, Snapshot: Snapshot{Version: 1, Manifest: strings.Repeat("c", 64), Message: "newest", Author: "A <a@x>"}},
			{Hash: strings.Repeat("d", 64), Snapshot: Snapshot{Version: 1, Manifest: strings.Repeat("c", 64), Message: "older", Author: "A <a@x>"}},
		},
	}
	for _, tc := range []struct {
		name string
		c    *furlcrypto.Cipher
	}{{"plain", nil}, {"sealed", cipher}} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := store.NewLocalFS(t.TempDir())
			if err := WriteCommitLogChunkSealed(ctx, st, chunk, tc.c); err != nil {
				t.Fatal(err)
			}
			got, err := ReadCommitLogChunkSealed(ctx, st, anchor, tc.c)
			if err != nil {
				t.Fatalf("ReadCommitLogChunkSealed: %v", err)
			}
			if got.Next != chunk.Next || len(got.Entries) != 2 || got.Entries[1].Snapshot.Message != "older" {
				t.Fatalf("chunk mismatch: %+v", got)
			}
			if tc.c != nil {
				if _, err := ReadCommitLogChunkSealed(ctx, st, anchor, nil); err == nil {
					t.Fatal("encrypted log chunk readable without cipher")
				}
			}
		})
	}
	// corruption
	stBad, _ := store.NewLocalFS(t.TempDir())
	if _, err := stBad.PutIfAbsent(ctx, CommitLogChunkKey(anchor), strings.NewReader("garbage")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCommitLogChunkSealed(ctx, stBad, anchor, nil); err == nil {
		t.Fatal("expected corrupt log chunk error")
	}
	// concurrent PutIfAbsent writers race-safe
	stRace, _ := store.NewLocalFS(t.TempDir())
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := WriteCommitLogChunkSealed(ctx, stRace, chunk, nil); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
