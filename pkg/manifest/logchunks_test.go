package manifest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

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
			{Hash: anchor, Commit: Commit{Version: 1, Manifest: strings.Repeat("c", 64), Message: "newest", Author: "A <a@x>"}},
			{Hash: strings.Repeat("d", 64), Commit: Commit{Version: 1, Manifest: strings.Repeat("c", 64), Message: "older", Author: "A <a@x>"}},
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
			if got.Next != chunk.Next || len(got.Entries) != 2 || got.Entries[1].Commit.Message != "older" {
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

// TestBuildCommitLogChunkPagesAcrossBoundary verifies first-parent page
// building from Parents alone (no embedded ancestor hints): page size,
// anchor/Next chaining, summaries, root termination, and the merge case that
// follows only the first parent.
func TestBuildCommitLogChunkPagesAcrossBoundary(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2027, 1, 2, 3, 4, 5, 6, time.UTC)
	const total = 130
	hashes := make([]string, total)
	commits := make([]Commit, total)
	for i := 0; i < total; i++ {
		c := Commit{
			Version:     1,
			Manifest:    commitTestHash(fmt.Sprintf("manifest-%d", i)),
			CreatedAt:   baseTime.Add(time.Duration(i) * time.Second),
			Author:      "A <a@x>",
			AuthorName:  "A",
			AuthorEmail: "a@x",
			Message:     fmt.Sprintf("commit %03d", i),
			Meta:        map[string]string{"i": fmt.Sprint(i)},
		}
		if i > 0 {
			c.Parents = []string{hashes[i-1]}
		}
		h, werr := WriteCommit(ctx, st, c)
		if werr != nil {
			t.Fatalf("WriteCommit(%d): %v", i, werr)
		}
		hashes[i] = h
		commits[i] = c
	}

	checkEntries := func(t *testing.T, page *CommitLogChunk, firstIndex int) {
		t.Helper()
		for j, e := range page.Entries {
			src := firstIndex - j
			if e.Hash != hashes[src] {
				t.Fatalf("entry[%d].Hash = %s, want %s", j, e.Hash, hashes[src])
			}
			want := commits[src]
			if e.Commit.Manifest != want.Manifest || len(e.Commit.Parents) != len(want.Parents) ||
				!e.Commit.CreatedAt.Equal(want.CreatedAt) || e.Commit.Author != want.Author ||
				e.Commit.Message != want.Message {
				t.Fatalf("entry[%d] summary = %+v, want %+v", j, e.Commit, want)
			}
			for p := range e.Commit.Parents {
				if e.Commit.Parents[p] != want.Parents[p] {
					t.Fatalf("entry[%d] parent[%d] = %s, want %s", j, p, e.Commit.Parents[p], want.Parents[p])
				}
			}
			if e.Commit.Meta != nil {
				t.Fatalf("entry[%d] page summary retained meta: %+v", j, e.Commit.Meta)
			}
		}
	}

	// Page 1: newest 50 (indices 129..80), Next = hashes[79].
	page1, err := BuildCommitLogChunk(ctx, st, hashes[total-1], nil)
	if err != nil {
		t.Fatalf("BuildCommitLogChunk(page1): %v", err)
	}
	if page1.Anchor != hashes[total-1] || page1.Next != hashes[total-1-CommitLogPageSize] {
		t.Fatalf("page1 anchor/next = %s/%s", page1.Anchor, page1.Next)
	}
	if len(page1.Entries) != CommitLogPageSize {
		t.Fatalf("page1 entries = %d, want %d", len(page1.Entries), CommitLogPageSize)
	}
	checkEntries(t, page1, total-1)

	// Page 2: indices 79..30, Next = hashes[29].
	page2, err := BuildCommitLogChunk(ctx, st, page1.Next, nil)
	if err != nil {
		t.Fatalf("BuildCommitLogChunk(page2): %v", err)
	}
	if page2.Anchor != hashes[total-1-CommitLogPageSize] || page2.Next != hashes[total-1-2*CommitLogPageSize] {
		t.Fatalf("page2 anchor/next = %s/%s", page2.Anchor, page2.Next)
	}
	if len(page2.Entries) != CommitLogPageSize {
		t.Fatalf("page2 entries = %d, want %d", len(page2.Entries), CommitLogPageSize)
	}
	checkEntries(t, page2, total-1-CommitLogPageSize)

	// Page 3: indices 29..0, Next = "".
	page3, err := BuildCommitLogChunk(ctx, st, page2.Next, nil)
	if err != nil {
		t.Fatalf("BuildCommitLogChunk(page3): %v", err)
	}
	if page3.Next != "" {
		t.Fatalf("page3 next = %q, want empty at root", page3.Next)
	}
	if want := total - 2*CommitLogPageSize; len(page3.Entries) != want {
		t.Fatalf("page3 entries = %d, want %d", len(page3.Entries), want)
	}
	checkEntries(t, page3, total-1-2*CommitLogPageSize)

	// A root anchor yields a single-entry page with no Next.
	rootPage, err := BuildCommitLogChunk(ctx, st, hashes[0], nil)
	if err != nil {
		t.Fatalf("BuildCommitLogChunk(root): %v", err)
	}
	if len(rootPage.Entries) != 1 || rootPage.Entries[0].Hash != hashes[0] || rootPage.Next != "" {
		t.Fatalf("root page = %+v", rootPage)
	}

	// Merge commit: only the first parent chain is paged; the second parent
	// (hashes[10]) is never spliced into the page or used as Next.
	mergeCommit := Commit{
		Version:   1,
		Parents:   []string{hashes[total-1], hashes[10]},
		Manifest:  commitTestHash("merge-manifest"),
		CreatedAt: baseTime.Add(time.Duration(total) * time.Second),
		Author:    "A <a@x>",
		Message:   "merge",
	}
	mergeHash, err := WriteCommit(ctx, st, mergeCommit)
	if err != nil {
		t.Fatal(err)
	}
	mergePage, err := BuildCommitLogChunk(ctx, st, mergeHash, nil)
	if err != nil {
		t.Fatalf("BuildCommitLogChunk(merge): %v", err)
	}
	if mergePage.Entries[0].Hash != mergeHash || len(mergePage.Entries[0].Commit.Parents) != 2 {
		t.Fatalf("merge page first entry = %+v", mergePage.Entries[0])
	}
	if len(mergePage.Entries) != CommitLogPageSize {
		t.Fatalf("merge page entries = %d, want %d", len(mergePage.Entries), CommitLogPageSize)
	}
	if mergePage.Entries[1].Hash != hashes[total-1] {
		t.Fatalf("merge page second entry = %s, want first parent %s", mergePage.Entries[1].Hash, hashes[total-1])
	}
	if mergePage.Next != hashes[total-1-(CommitLogPageSize-1)] {
		t.Fatalf("merge page next = %s, want %s", mergePage.Next, hashes[total-1-(CommitLogPageSize-1)])
	}
	for _, e := range mergePage.Entries[1:] {
		if e.Hash == hashes[10] {
			t.Fatal("merge page followed the second parent instead of the first-parent chain")
		}
	}

	// Empty anchor and missing commit are errors.
	if _, err := BuildCommitLogChunk(ctx, st, "", nil); err == nil {
		t.Fatal("BuildCommitLogChunk(empty anchor) succeeded, want error")
	}
	if _, err := BuildCommitLogChunk(ctx, st, commitTestHash("missing-commit"), nil); err == nil {
		t.Fatal("BuildCommitLogChunk(missing commit) succeeded, want error")
	}
}

// TestEncodeCommitLogChunkValidatesPageShape covers the encoder's anchor and
// entry validation (duplicate hashes, first entry != anchor, empty page).
func TestEncodeCommitLogChunkValidatesPageShape(t *testing.T) {
	anchor := commitTestHash("anchor")
	older := commitTestHash("older")
	entry := CommitLogEntry{Hash: anchor, Commit: Commit{Version: 1, Manifest: commitTestHash("m"), Message: "m"}}
	olderEntry := CommitLogEntry{Hash: older, Commit: Commit{Version: 1, Manifest: commitTestHash("m"), Message: "o"}}
	cases := []struct {
		name  string
		chunk *CommitLogChunk
	}{
		{"nil", nil},
		{"empty anchor", &CommitLogChunk{Entries: []CommitLogEntry{entry}}},
		{"empty entries", &CommitLogChunk{Anchor: anchor}},
		{"first entry not anchor", &CommitLogChunk{Anchor: anchor, Entries: []CommitLogEntry{olderEntry}}},
		{"duplicate entry hashes", &CommitLogChunk{Anchor: anchor, Entries: []CommitLogEntry{entry, entry}}},
		{"entry missing hash", &CommitLogChunk{Anchor: anchor, Entries: []CommitLogEntry{entry, {Commit: Commit{Version: 1, Manifest: commitTestHash("m")}}}}},
	}
	for _, tc := range cases {
		if _, err := EncodeCommitLogChunk(tc.chunk); err == nil {
			t.Fatalf("EncodeCommitLogChunk accepted %s", tc.name)
		}
	}
}

func TestCommitLogChunkRejectsUnsupportedSchemaVersion(t *testing.T) {
	anchor := commitTestHash("anchor")
	for _, version := range []int{0, 2} {
		chunk := &CommitLogChunk{Anchor: anchor, Entries: []CommitLogEntry{{
			Hash:   anchor,
			Commit: Commit{Version: version, Manifest: commitTestHash("m"), Message: "m"},
		}}}
		if _, err := EncodeCommitLogChunk(chunk); !errors.Is(err, ErrUnsupportedCommitVersion) {
			t.Fatalf("EncodeCommitLogChunk(schema version=%d) err=%v, want ErrUnsupportedCommitVersion", version, err)
		}

		w := binaryWriter{buf: make([]byte, 0, 128)}
		w.raw([]byte(logChunkMagic))
		w.u32(CommitLogChunkVersion)
		w.u32(0)
		w.u32(0)
		w.u32(1)
		if err := w.hashString(anchor); err != nil {
			t.Fatal(err)
		}
		if err := w.hashString(""); err != nil {
			t.Fatal(err)
		}
		if err := w.hashString(anchor); err != nil {
			t.Fatal(err)
		}
		w.u32(uint32(version))
		if err := w.hashString(commitTestHash("m")); err != nil {
			t.Fatal(err)
		}
		w.u32(0)
		w.i64(1)
		w.u32(0)
		for _, s := range []string{"", "", "", "m"} {
			w.str(s)
		}
		w.u8(0)
		if _, err := DecodeCommitLogChunk(w.buf); !errors.Is(err, ErrUnsupportedCommitVersion) {
			t.Fatalf("DecodeCommitLogChunk(schema version=%d) err=%v, want ErrUnsupportedCommitVersion", version, err)
		}
	}
}
