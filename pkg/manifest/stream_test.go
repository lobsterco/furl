package manifest

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func streamTestEntries() []Entry {
	out := make([]Entry, 0, 8000)
	for i := 0; i < 4000; i++ {
		out = append(out, Entry{
			Path:     fmt.Sprintf("data/file%05d.bin", i),
			Kind:     "file",
			Mode:     0o644,
			Size:     int64(i),
			FileHash: fmt.Sprintf("%064x", i+1),
		})
	}
	for i := 0; i < 4000; i++ {
		out = append(out, Entry{
			Path:     fmt.Sprintf("src/file%05d.go", i),
			Kind:     "file",
			Mode:     0o644,
			Size:     int64(i + 10000),
			FileHash: fmt.Sprintf("%064x", i+10001),
		})
	}
	return out
}

func TestEntryStreamMatchesEntriesSealed(t *testing.T) {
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
			entries := streamTestEntries()
			built, err := BuildWithCipher(entries, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			if len(built.Leaves) < 3 {
				t.Fatalf("expected multi-leaf manifest, got %d leaves", len(built.Leaves))
			}
			if _, err := PersistAllSealed(ctx, cs, built, tc.cipher); err != nil {
				t.Fatal(err)
			}
			root, err := LoadSealed(ctx, cs, built.RootHash, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			want, err := EntriesSealed(ctx, cs, root, tc.cipher)
			if err != nil {
				t.Fatal(err)
			}
			cs.reset()
			stream := NewEntryStream(ctx, cs, root, tc.cipher, nil)
			var got []Entry
			for stream.Next() {
				got = append(got, stream.Entry())
			}
			if err := stream.Err(); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("stream yielded %d entries, want %d in identical order", len(got), len(want))
			}
			wantObjects := len(built.Leaves) + len(built.Internal)
			if cs.total() != wantObjects {
				t.Fatalf("stream loaded %d objects, want exactly %d (internal+leaves)", cs.total(), wantObjects)
			}
		})
	}
}

func TestEntryStreamSkipLeafAndLazyLookup(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: base}
	built, err := Build(streamTestEntries())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PersistAll(ctx, cs, built); err != nil {
		t.Fatal(err)
	}
	root, err := Load(ctx, cs, built.RootHash)
	if err != nil {
		t.Fatal(err)
	}
	skip := func(p PageRef) bool { return p.LastPath < "src/" }
	leafRefs := built.LeafRefs()
	skipped := map[int]bool{}
	for i, p := range leafRefs {
		if skip(p) {
			skipped[i] = true
		}
	}
	if len(skipped) == 0 || len(skipped) == len(leafRefs) {
		t.Fatalf("test manifest pages not split across data/src: %d/%d skipped", len(skipped), len(leafRefs))
	}
	var want []Entry
	for i, leaf := range built.Leaves {
		if skipped[i] {
			continue
		}
		want = append(want, leaf.Manifest.Entries...)
	}

	cs.reset()
	stream := NewEntryStream(ctx, cs, root, nil, skip)
	var got []Entry
	for stream.Next() {
		got = append(got, stream.Entry())
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("skipped stream yielded %d entries, want %d", len(got), len(want))
	}
	wantObjects := len(built.Internal) + len(leafRefs) - len(skipped)
	if cs.total() != wantObjects {
		t.Fatalf("stream loaded %d objects, want %d (internal pages + unskipped leaves)", cs.total(), wantObjects)
	}

	// A path inside a skipped leaf is reported as potentially skipped and can
	// be resolved lazily without touching the sequential cursor.
	var skippedIdx int
	for i := range skipped {
		skippedIdx = i
		break
	}
	target := built.Leaves[skippedIdx].Manifest.Entries[0]
	if !stream.CouldBeSkipped(target.Path) {
		t.Fatalf("CouldBeSkipped(%q) = false", target.Path)
	}
	before := cs.total()
	gotEntry, ok, err := stream.Lookup(target.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !reflect.DeepEqual(gotEntry, target) {
		t.Fatalf("Lookup(%q) = %+v, %v; want %+v", target.Path, gotEntry, ok, target)
	}
	if cs.total() != before+1 {
		t.Fatalf("lazy Lookup loaded %d objects, want 1 leaf", cs.total()-before)
	}
	// A second lookup in the same leaf uses the one-leaf cache.
	if _, ok, err := stream.Lookup(built.Leaves[skippedIdx].Manifest.Entries[1].Path); err != nil || !ok {
		t.Fatalf("cached Lookup failed: ok=%v err=%v", ok, err)
	}
	if cs.total() != before+1 {
		t.Fatalf("cached Lookup loaded extra objects: %d", cs.total()-before)
	}
	if stream.CouldBeSkipped(want[0].Path) {
		t.Fatalf("CouldBeSkipped(%q) = true for yielded path", want[0].Path)
	}
	if _, ok, err := stream.Lookup("missing/path.txt"); err != nil || ok {
		t.Fatalf("Lookup(missing) = ok=%v err=%v", ok, err)
	}
}

func TestEntryStreamInlineAndHasPathPrefix(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: base}
	entries := mkEntries(50)
	built, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PersistAll(ctx, cs, built); err != nil {
		t.Fatal(err)
	}
	root, err := Load(ctx, cs, built.RootHash)
	if err != nil {
		t.Fatal(err)
	}
	stream := NewEntryStream(ctx, cs, root, nil, func(PageRef) bool { return true })
	var got []Entry
	for stream.Next() {
		got = append(got, stream.Entry())
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, sortedCopy(entries)) {
		t.Fatalf("inline stream returned wrong entries")
	}
	if stream.CouldBeSkipped(entries[0].Path) {
		t.Fatal("inline stream must never report a skipped path")
	}
	target := entries[7]
	gotEntry, ok, err := stream.Lookup(target.Path)
	if err != nil || !ok || !reflect.DeepEqual(gotEntry, target) {
		t.Fatalf("inline Lookup = %+v, %v, %v", gotEntry, ok, err)
	}
	ok, err = HasPathPrefixSealed(ctx, cs, root, "", nil)
	if err != nil || !ok {
		t.Fatalf("HasPathPrefix(empty) = %v, %v", ok, err)
	}
	ok, err = HasPathPrefixSealed(ctx, cs, root, target.Path, nil)
	if err != nil || !ok {
		t.Fatalf("HasPathPrefix(%q) = %v, %v", target.Path, ok, err)
	}
	ok, err = HasPathPrefixSealed(ctx, cs, root, "missing/", nil)
	if err != nil || ok {
		t.Fatalf("HasPathPrefix(missing) = %v, %v", ok, err)
	}
}

func TestHasPathPrefixSealedMultiLeaf(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: base}
	built, err := Build(streamTestEntries())
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Leaves) < 2 {
		t.Fatal("expected multi-leaf manifest")
	}
	if _, err := PersistAll(ctx, cs, built); err != nil {
		t.Fatal(err)
	}
	root, err := Load(ctx, cs, built.RootHash)
	if err != nil {
		t.Fatal(err)
	}
	cs.reset()
	ok, err := HasPathPrefixSealed(ctx, cs, root, "src/", nil)
	if err != nil || !ok {
		t.Fatalf("HasPathPrefix(src/) = %v, %v", ok, err)
	}
	ok, err = HasPathPrefixSealed(ctx, cs, root, "src/file00010.go", nil)
	if err != nil || !ok {
		t.Fatalf("HasPathPrefix(src/file00010.go) = %v, %v", ok, err)
	}
	ok, err = HasPathPrefixSealed(ctx, cs, root, "missing/", nil)
	if err != nil || ok {
		t.Fatalf("HasPathPrefix(missing/) = %v, %v", ok, err)
	}
}

func TestHasPathPrefixMatchingSealed(t *testing.T) {
	ctx := context.Background()
	base, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: base}
	built, err := Build(streamTestEntries())
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Leaves) < 2 {
		t.Fatal("expected multi-leaf manifest")
	}
	if _, err := PersistAll(ctx, cs, built); err != nil {
		t.Fatal(err)
	}
	root, err := Load(ctx, cs, built.RootHash)
	if err != nil {
		t.Fatal(err)
	}
	srcOnly := func(p string) bool { return strings.HasPrefix(p, "src/") }
	ok, err := HasPathPrefixMatchingSealed(ctx, cs, root, "data/", nil, srcOnly)
	if err != nil || ok {
		t.Fatalf("data/ with src-only predicate = %v, %v; want false", ok, err)
	}
	ok, err = HasPathPrefixMatchingSealed(ctx, cs, root, "data/", nil, func(p string) bool {
		return strings.HasSuffix(p, "file00010.bin")
	})
	if err != nil || !ok {
		t.Fatalf("data/ with matching predicate = %v, %v; want true", ok, err)
	}
	ok, err = HasPathPrefixMatchingSealed(ctx, cs, root, "src/", nil, func(string) bool { return true })
	if err != nil || !ok {
		t.Fatalf("src/ with true predicate = %v, %v; want true", ok, err)
	}

	inline, err := Build(mkEntries(20))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PersistAll(ctx, cs, inline); err != nil {
		t.Fatal(err)
	}
	inlineRoot, err := Load(ctx, cs, inline.RootHash)
	if err != nil {
		t.Fatal(err)
	}
	ok, err = HasPathPrefixMatchingSealed(ctx, cs, inlineRoot, "", nil, func(string) bool { return false })
	if err != nil || ok {
		t.Fatalf("inline empty prefix with false predicate = %v, %v; want false", ok, err)
	}
	ok, err = HasPathPrefixMatchingSealed(ctx, cs, inlineRoot, "", nil, nil)
	if err != nil || !ok {
		t.Fatalf("inline empty prefix with nil predicate = %v, %v; want true", ok, err)
	}
}
