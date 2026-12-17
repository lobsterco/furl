package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/chunk"
	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/store"
)

func testCipher(t *testing.T) *furlcrypto.Cipher {
	t.Helper()
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 7)
	}
	c, err := furlcrypto.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func sortedCopy(entries []Entry) []Entry {
	out := make([]Entry, len(entries))
	copy(out, entries)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func TestParallelWalksDeterministicOrder(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{name: "plain", cipher: nil},
		{name: "sealed", cipher: testCipher(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			entries := mkEntries(10000)
			built, err := BuildWithCipher(entries, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if len(built.Leaves) < 3 {
				t.Fatalf("expected multi-leaf tree, got %d leaves", len(built.Leaves))
			}
			if _, err := PersistAllSealed(ctx, st, built, tc.cipher); err != nil {
				t.Fatal(err)
			}
			root, err := LoadSealed(ctx, st, built.RootHash, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			want := sortedCopy(entries)
			got, err := EntriesSealed(ctx, st, root, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("EntriesSealed did not return sorted entries (got %d want %d)", len(got), len(want))
			}
			for _, prefix := range []string{"src/pkg0", "src/pkg042", "src/pkg09", "zzz"} {
				var wantPrefix []Entry
				for _, e := range want {
					if strings.HasPrefix(e.Path, prefix) {
						wantPrefix = append(wantPrefix, e)
					}
				}
				gotPrefix, err := WalkPrefixSealed(ctx, st, root, prefix, tc.cipher)
				if err != nil {
					t.Fatalf("WalkPrefixSealed(%q): %v", prefix, err)
				}
				if !reflect.DeepEqual(gotPrefix, wantPrefix) {
					t.Fatalf("WalkPrefixSealed(%q) mismatch: got %d want %d", prefix, len(gotPrefix), len(wantPrefix))
				}
			}
		})
	}
}

func TestFindEntrySealedLoadsSingleLeaf(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{name: "plain", cipher: nil},
		{name: "sealed", cipher: testCipher(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cs := &countingStore{Store: base}
			entries := mkEntries(10000)
			built, err := BuildWithCipher(entries, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := PersistAllSealed(ctx, cs, built, tc.cipher); err != nil {
				t.Fatal(err)
			}
			root, err := LoadSealed(ctx, cs, built.RootHash, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			want := sortedCopy(entries)
			target := want[len(want)/2]

			cs.reset()
			got, leafHash, err := FindEntrySealed(ctx, cs, root, target.Path, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || !reflect.DeepEqual(*got, target) {
				t.Fatalf("FindEntrySealed returned %+v, want %+v", got, target)
			}
			if leafHash == "" {
				t.Fatal("expected a leaf page hash for multi-leaf manifest")
			}
			if cs.total() != 1 {
				t.Fatalf("FindEntrySealed loaded %d objects (%v), want exactly 1 leaf", cs.total(), cs.gets)
			}
			if cs.gets["manifests/"+leafHash+".zst"] != 1 {
				t.Fatalf("expected 1 get for leaf %s, got %v", leafHash, cs.gets)
			}

			// A path outside any page range loads zero leaves.
			cs.reset()
			if _, _, err := FindEntrySealed(ctx, cs, root, "zzzz/outside.txt", tc.cipher); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("missing path err = %v, want ErrNotFound", err)
			}
			if cs.total() != 0 {
				t.Fatalf("out-of-range lookup loaded %d objects, want 0", cs.total())
			}

			// Inline manifest lookup loads nothing at all.
			inlineBuilt, err := BuildWithCipher(mkEntries(50), tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if len(inlineBuilt.Leaves) != 0 {
				t.Fatal("expected inline manifest")
			}
			inlineEntries := sortedCopy(mkEntries(50))
			found, h, err := FindEntrySealed(ctx, cs, &inlineBuilt.Root, inlineEntries[10].Path, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if h != "" || found == nil || found.Path != inlineEntries[10].Path {
				t.Fatalf("inline FindEntrySealed got %+v hash=%q err=%v", found, h, err)
			}
			if _, _, err := FindEntrySealed(ctx, cs, &inlineBuilt.Root, "nope.txt", tc.cipher); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("inline missing err = %v", err)
			}
		})
	}
}

func aggregateExpected(entries []Entry, dirPrefix string) []DirChild {
	prefixSlash := ""
	if dirPrefix != "" {
		prefixSlash = dirPrefix + "/"
	}
	type dirAgg struct {
		name  string
		path  string
		size  int64
		files int
	}
	dirs := map[string]*dirAgg{}
	var files []DirChild
	for _, e := range entries {
		if prefixSlash != "" && !strings.HasPrefix(e.Path, prefixSlash) {
			continue
		}
		rest := strings.TrimPrefix(e.Path, prefixSlash)
		if rest == "" {
			continue
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			name := rest[:slash]
			agg, ok := dirs[name]
			if !ok {
				agg = &dirAgg{name: name + "/", path: prefixSlash + name}
				dirs[name] = agg
			}
			agg.size += e.Size
			agg.files++
			continue
		}
		files = append(files, DirChild{
			Name: rest,
			Path: e.Path,
			Kind: e.NormalizedKind(),
			Size: e.Size,
		})
	}
	out := make([]DirChild, 0, len(dirs)+len(files))
	for _, d := range dirs {
		out = append(out, DirChild{Name: d.name, Path: d.path, Kind: "dir", Size: d.size, Files: d.files})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return append(out, files...)
}

func TestDirIndexRoundTripMatchesAggregate(t *testing.T) {
	ctx := context.Background()
	entries := []Entry{
		{Path: "README.txt", Kind: "file", Mode: 0o644, Size: 5, FileHash: "1"},
		{Path: "docs/readme.md", Kind: "file", Mode: 0o644, Size: 7, FileHash: "2"},
		{Path: "docs/guide.md", Kind: "file", Mode: 0o644, Size: 11, FileHash: "3"},
		{Path: "README.md", Kind: "file", Mode: 0o644, Size: 13, FileHash: "4"},
		{Path: "readme", Kind: "file", Mode: 0o644, Size: 17, FileHash: "5"},
		{Path: "src/a.go", Kind: "file", Mode: 0o644, Size: 19, FileHash: "6"},
		{Path: "src/sub/b.go", Kind: "file", Mode: 0o644, Size: 23, FileHash: "7"},
		{Path: "src/link", Kind: "symlink", Mode: 0, Size: 0, FileHash: "8", LinkTarget: "a.go"},
		{Path: ".furl/views/dev.view", Kind: "file", Mode: 0o644, Size: 3, FileHash: "9"},
		{Path: ".furl/views/main.view", Kind: "file", Mode: 0o644, Size: 3, FileHash: "10"},
		{Path: ".furl/views/nested/bad.view", Kind: "file", Mode: 0o644, Size: 3, FileHash: "11"},
	}
	sorted := sortedCopy(entries)
	idx := BuildDirIndex("mh", sorted)
	if idx.Version != DirIndexVersion || idx.ManifestHash != "mh" {
		t.Fatalf("unexpected header: %+v", idx)
	}
	if idx.TotalFiles != len(entries) {
		t.Fatalf("TotalFiles=%d want %d", idx.TotalFiles, len(entries))
	}
	var totalBytes int64
	for _, e := range entries {
		totalBytes += e.Size
	}
	if idx.TotalBytes != totalBytes {
		t.Fatalf("TotalBytes=%d want %d", idx.TotalBytes, totalBytes)
	}
	if want := []string{".furl/views/dev.view", ".furl/views/main.view"}; !reflect.DeepEqual(idx.Views, want) {
		t.Fatalf("Views=%v want %v", idx.Views, want)
	}
	if idx.ReadmePath != "README.md" || idx.ReadmeEntry == nil || idx.ReadmeEntry.Size != 13 {
		t.Fatalf("ReadmePath=%q ReadmeEntry=%+v, want README.md", idx.ReadmePath, idx.ReadmeEntry)
	}
	for _, dir := range []string{"", "docs", "src", "src/sub", ".furl", ".furl/views"} {
		want := aggregateExpected(sorted, dir)
		got := idx.Dirs[dir]
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("dir %q children=%+v want %+v", dir, got, want)
		}
	}

	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{name: "plain", cipher: nil},
		{name: "sealed", cipher: testCipher(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteDirIndexSealed(ctx, st, idx, tc.cipher); err != nil {
				t.Fatal(err)
			}
			// Re-writing is idempotent (ErrAlreadyExists ignored).
			if err := WriteDirIndexSealed(ctx, st, idx, tc.cipher); err != nil {
				t.Fatalf("idempotent write: %v", err)
			}
			got, err := ReadDirIndexSealed(ctx, st, "mh", tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, idx) {
				t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v", got, idx)
			}
		})
	}

	// Tamper rejection and hash/version mismatch rejection.
	cipher := testCipher(t)
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteDirIndexSealed(ctx, st, idx, cipher); err != nil {
		t.Fatal(err)
	}
	rc, _, err := st.Get(ctx, DirIndexKey("mh"))
	if err != nil {
		t.Fatal(err)
	}
	blob := new(bytes.Buffer)
	_, _ = blob.ReadFrom(rc)
	_ = rc.Close()
	corrupted := append([]byte(nil), blob.Bytes()...)
	corrupted[len(corrupted)-1] ^= 0xff
	if err := st.Delete(ctx, DirIndexKey("mh")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutIfAbsent(ctx, DirIndexKey("mh"), bytes.NewReader(corrupted)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDirIndexSealed(ctx, st, "mh", cipher); err == nil {
		t.Fatal("expected tampered sealed dir index to fail AAD authentication")
	}

	// Wrong hash inside the payload is rejected.
	bad := *idx
	bad.ManifestHash = "other"
	plain, _ := json.Marshal(bad)
	z, err := compress(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, DirIndexKey("mh")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutIfAbsent(ctx, DirIndexKey("mh"), bytes.NewReader(z)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDirIndex(ctx, st, "mh"); err == nil {
		t.Fatal("expected manifest hash mismatch to error")
	}
	bad.Version = 99
	bad.ManifestHash = "mh"
	plain, _ = json.Marshal(bad)
	z, _ = compress(plain)
	if err := st.Delete(ctx, DirIndexKey("mh")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutIfAbsent(ctx, DirIndexKey("mh"), bytes.NewReader(z)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDirIndex(ctx, st, "mh"); err == nil {
		t.Fatal("expected unsupported version to error")
	}
}

func TestLeafChunkLocsRoundTripAndMerklePurity(t *testing.T) {
	ctx := context.Background()
	entries := []Entry{
		{Path: "a.txt", Kind: "file", Size: 5, Chunks: []string{"c1", "c2"}},
		{Path: "b.txt", Kind: "file", Size: 6, Chunks: []string{"c2", "c3"}},
	}
	locMap := map[string]chunk.Location{
		"c1": {PackHash: "packB", Offset: 100, StoredLen: 10, RawLen: 20, Compression: 1},
		"c2": {PackHash: "packA", Offset: 50, StoredLen: 11, RawLen: 21, Compression: 0},
		"c3": {PackHash: "packB", Offset: 120, StoredLen: 12, RawLen: 22, Compression: 2},
	}
	lookup := func(h string) (chunk.Location, bool) {
		l, ok := locMap[h]
		return l, ok
	}
	locs := BuildLeafChunkLocs("leafhash", entries, lookup)
	if locs == nil {
		t.Fatal("expected locs")
	}
	if locs.Hash != "leafhash" || locs.Version != ChunkLocsVersion {
		t.Fatalf("unexpected header: %+v", locs)
	}
	if want := []string{"packA", "packB"}; !reflect.DeepEqual(locs.Packs, want) {
		t.Fatalf("Packs=%v want %v (sorted deterministically)", locs.Packs, want)
	}
	if got := BuildLeafChunkLocs("empty", []Entry{{Path: "x"}}, lookup); got != nil {
		t.Fatalf("expected nil locs when no chunks resolve, got %+v", got)
	}

	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{name: "plain", cipher: nil},
		{name: "sealed", cipher: testCipher(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteLeafChunkLocsSealed(ctx, st, locs, tc.cipher); err != nil {
				t.Fatal(err)
			}
			if err := WriteLeafChunkLocsSealed(ctx, st, locs, tc.cipher); err != nil {
				t.Fatalf("idempotent write: %v", err)
			}
			got, err := ReadLeafChunkLocsSealed(ctx, st, "leafhash", tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, locMap) {
				t.Fatalf("round-trip mismatch:\ngot  %+v\nwant %+v", got, locMap)
			}
		})
	}

	// Tamper rejection.
	cipher := testCipher(t)
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteLeafChunkLocsSealed(ctx, st, locs, cipher); err != nil {
		t.Fatal(err)
	}
	rc, _, err := st.Get(ctx, ChunkLocsKey("leafhash"))
	if err != nil {
		t.Fatal(err)
	}
	blob := new(bytes.Buffer)
	_, _ = blob.ReadFrom(rc)
	_ = rc.Close()
	corrupted := append([]byte(nil), blob.Bytes()...)
	corrupted[len(corrupted)-1] ^= 0xff
	if err := st.Delete(ctx, ChunkLocsKey("leafhash")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutIfAbsent(ctx, ChunkLocsKey("leafhash"), bytes.NewReader(corrupted)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLeafChunkLocsSealed(ctx, st, "leafhash", cipher); err == nil {
		t.Fatal("expected tampered sealed locs to fail authentication")
	}

	// Out-of-bounds PackIdx / hash mismatch rejection.
	bad := *locs
	bad.Hash = "leafhash"
	bad.Chunks = map[string]CompactLoc{
		"c1": {PackIdx: 9, Offset: 0, StoredLen: 1, RawLen: 1},
	}
	verifyBad := func(t *testing.T, bl *LeafChunkLocs, storeHash string) {
		t.Helper()
		plain, _ := json.Marshal(bl)
		z, cerr := compress(plain)
		if cerr != nil {
			t.Fatal(cerr)
		}
		_ = st.Delete(ctx, ChunkLocsKey(storeHash))
		if _, perr := st.PutIfAbsent(ctx, ChunkLocsKey(storeHash), bytes.NewReader(z)); perr != nil {
			t.Fatal(perr)
		}
		if _, rerr := ReadLeafChunkLocs(ctx, st, storeHash); rerr == nil {
			t.Fatal("expected corrupt locs to be rejected")
		}
	}
	verifyBad(t, &bad, "leafhash")

	mismatch := *locs
	mismatch.Hash = "wrong"
	verifyBad(t, &mismatch, "leafhash")

	// Negative/invalid bounds are rejected too.
	for _, c := range []CompactLoc{
		{PackIdx: 0, Offset: -1, StoredLen: 1, RawLen: 1},
		{PackIdx: 0, Offset: 0, StoredLen: 0, RawLen: 1},
		{PackIdx: 0, Offset: 0, StoredLen: 1, RawLen: -1},
	} {
		b := *locs
		b.Chunks = map[string]CompactLoc{"c1": c}
		verifyBad(t, &b, "leafhash")
	}
	emptyPack := *locs
	emptyPack.Packs = []string{""}
	emptyPack.Chunks = map[string]CompactLoc{"c1": {PackIdx: 0, Offset: 0, StoredLen: 1, RawLen: 1}}
	verifyBad(t, &emptyPack, "leafhash")

	// Merkle purity: manifest hashes are identical regardless of pack layout.
	plainEntries := []Entry{
		{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 5, FileHash: "fh1", Chunks: []string{"c1", "c2"}},
		{Path: "b.txt", Kind: "file", Mode: 0o644, Size: 6, FileHash: "fh2", Chunks: []string{"c2", "c3"}},
	}
	b1, err := Build(plainEntries)
	if err != nil {
		t.Fatal(err)
	}
	altLookup := func(h string) (chunk.Location, bool) {
		return chunk.Location{PackHash: "different-pack", Offset: 1, StoredLen: 2, RawLen: 3}, true
	}
	if locsA := BuildLeafChunkLocs("h", plainEntries, lookup); locsA == nil {
		t.Fatal("missing locsA")
	}
	if locsB := BuildLeafChunkLocs("h", plainEntries, altLookup); locsB == nil {
		t.Fatal("missing locsB")
	} else if locsB.Packs[0] != "different-pack" {
		t.Fatalf("expected alt pack, got %v", locsB.Packs)
	}
	b2, err := Build(plainEntries)
	if err != nil {
		t.Fatal(err)
	}
	if b1.RootHash != b2.RootHash {
		t.Fatalf("manifest hash changed with pack locations: %s != %s", b1.RootHash, b2.RootHash)
	}
}

func TestAncestorsBuilderSidecarAndSnapshotPurity(t *testing.T) {
	if got := BuildAncestors("", nil); got != nil {
		t.Fatalf("BuildAncestors(empty) = %v, want nil", got)
	}
	if got := BuildAncestors("p1", nil); !reflect.DeepEqual(got, []string{"p1"}) {
		t.Fatalf("BuildAncestors(p1,nil) = %v", got)
	}
	parent := &Snapshot{Ancestors: []string{"p1", "p2", "p3"}}
	if got := BuildAncestors("p1", parent); !reflect.DeepEqual(got, []string{"p1", "p2", "p3"}) {
		t.Fatalf("BuildAncestors dedupe = %v", got)
	}
	longParent := &Snapshot{Ancestors: make([]string, 100)}
	for i := range longParent.Ancestors {
		longParent.Ancestors[i] = fmt.Sprintf("a%03d", i)
	}
	// Include a duplicate of the new parent hash inside the chain.
	longParent.Ancestors[5] = "newparent"
	got := BuildAncestors("newparent", longParent)
	if len(got) != MaxSnapshotAncestors {
		t.Fatalf("capped ancestors len=%d want %d", len(got), MaxSnapshotAncestors)
	}
	if got[0] != "newparent" {
		t.Fatalf("first ancestor=%q want newparent", got[0])
	}
	seen := map[string]bool{}
	for _, a := range got {
		if seen[a] {
			t.Fatalf("duplicate ancestor %q in %v", a, got)
		}
		seen[a] = true
	}

	ctx := context.Background()
	list := &AncestorList{Version: AncestorListVersion, Snapshot: "snap1", Ancestors: []string{"p1", "p2"}}
	for _, tc := range []struct {
		name   string
		cipher *furlcrypto.Cipher
	}{
		{name: "plain", cipher: nil},
		{name: "sealed", cipher: testCipher(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteAncestorsSealed(ctx, st, list, tc.cipher); err != nil {
				t.Fatal(err)
			}
			if err := WriteAncestorsSealed(ctx, st, list, tc.cipher); err != nil {
				t.Fatalf("idempotent write: %v", err)
			}
			got, err := ReadAncestorsSealed(ctx, st, "snap1", tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, list.Ancestors) {
				t.Fatalf("ancestors=%v want %v", got, list.Ancestors)
			}
		})
	}

	cipher := testCipher(t)
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteAncestorsSealed(ctx, st, list, cipher); err != nil {
		t.Fatal(err)
	}
	rc, _, err := st.Get(ctx, AncestorsKey("snap1"))
	if err != nil {
		t.Fatal(err)
	}
	blob := new(bytes.Buffer)
	_, _ = blob.ReadFrom(rc)
	_ = rc.Close()
	corrupted := append([]byte(nil), blob.Bytes()...)
	corrupted[len(corrupted)-1] ^= 0xff
	_ = st.Delete(ctx, AncestorsKey("snap1"))
	if _, err := st.PutIfAbsent(ctx, AncestorsKey("snap1"), bytes.NewReader(corrupted)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAncestorsSealed(ctx, st, "snap1", cipher); err == nil {
		t.Fatal("expected tampered sealed ancestors to fail authentication")
	}

	// Version / snapshot mismatch rejection.
	bad := *list
	bad.Snapshot = "other"
	plain, _ := json.Marshal(bad)
	z, _ := compress(plain)
	_ = st.Delete(ctx, AncestorsKey("snap1"))
	if _, err := st.PutIfAbsent(ctx, AncestorsKey("snap1"), bytes.NewReader(z)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAncestors(ctx, st, "snap1"); err == nil {
		t.Fatal("expected snapshot mismatch to error")
	}
	bad = *list
	bad.Version = 42
	plain, _ = json.Marshal(bad)
	z, _ = compress(plain)
	_ = st.Delete(ctx, AncestorsKey("snap1"))
	if _, err := st.PutIfAbsent(ctx, AncestorsKey("snap1"), bytes.NewReader(z)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAncestors(ctx, st, "snap1"); err == nil {
		t.Fatal("expected version mismatch to error")
	}

	// Legacy snapshots without Ancestors keep the exact signing payload shape.
	legacy := Snapshot{Version: 1, Manifest: "m", Message: "msg", CreatedAt: time.Unix(1, 0).UTC()}
	payload, err := legacy.SigningPayload()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "ancestors") {
		t.Fatalf("legacy signing payload unexpectedly includes ancestors: %s", payload)
	}
	if ref := RefForSnapshot("s", &legacy, time.Unix(2, 0).UTC(), "me"); ref.Snapshot != "s" || ref.Manifest != "m" {
		t.Fatalf("RefForSnapshot = %+v", ref)
	}
	if ref := RefForSnapshot("s", nil, time.Unix(2, 0).UTC(), "me"); ref.Manifest != "" {
		t.Fatalf("RefForSnapshot(nil) manifest = %q", ref.Manifest)
	}
}
