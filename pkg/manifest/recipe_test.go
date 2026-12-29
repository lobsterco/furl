package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/chunk"
	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/zeebo/blake3"
)

func testChunkHash(seed string) string {
	return chunk.Hex(chunk.HashBytes([]byte(seed)))
}

func mustFileHashForChunks(chunks []string) string {
	h := blake3.New()
	for _, c := range chunks {
		d, err := chunk.ParseHex(c)
		if err != nil {
			panic(err)
		}
		_, _ = h.Write(d[:])
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return chunk.Hex(out)
}

func fileHashForChunks(t *testing.T, chunks []string) string {
	t.Helper()
	return mustFileHashForChunks(chunks)
}

func TestManifestV2BinaryHashesAndElidedFileHashes(t *testing.T) {
	chunks1 := []string{testChunkHash("a")}
	chunks2 := []string{testChunkHash("b1"), testChunkHash("b2")}
	entries := []Entry{
		{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 10, FileHash: fileHashForChunks(t, chunks1), Chunks: chunks1},
		{Path: "b.txt", Kind: "file", Mode: 0o644, Size: 20, FileHash: fileHashForChunks(t, chunks2), Chunks: chunks2},
		{Path: "empty.txt", Kind: "file", Mode: 0o644, FileHash: chunk.Hex(chunk.HashBytes(nil))},
		{Path: "link", Kind: "symlink", LinkTarget: "../target", FileHash: chunk.Hex(chunk.HashBytes([]byte("../target")))},
		// Synthetic/noncanonical hashes must keep their exact values (explicit
		// file_hash, hash-string tag 2 for chunks).
		{Path: "synthetic.txt", Kind: "file", Mode: 0o644, Size: 3, FileHash: "h-synthetic", Chunks: []string{"c1", "c2"}},
		// Uppercase hex is not canonical and must round-trip explicitly.
		{Path: "upper.txt", Kind: "file", Mode: 0o644, Size: 1, FileHash: strings.ToUpper(fileHashForChunks(t, chunks1)), Chunks: chunks1},
	}
	m := Manifest{Version: Version, Kind: KindLeaf, Entries: entries}
	enc, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(enc)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Entries, entries) {
		t.Fatalf("v2 round-trip mismatch:\n got=%#v\nwant=%#v", got.Entries, entries)
	}
	// Canonical encoding is stable.
	enc2, err := Encode(*got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(enc, enc2) {
		t.Fatal("manifest v2 encode/decode/encode not byte-stable")
	}
}

func TestRecipeIndirectionInlineAndLeaf(t *testing.T) {
	ctx := context.Background()
	bigChunks := make([]string, RecipeChunkThreshold+5)
	for i := range bigChunks {
		bigChunks[i] = testChunkHash(fmt.Sprintf("big-%04d", i))
	}
	bigEntry := Entry{
		Path: "big.bin", Kind: "file", Mode: 0o644, Size: int64(len(bigChunks) * 1024),
		FileHash: fileHashForChunks(t, bigChunks), Chunks: bigChunks,
	}
	smallChunks := []string{testChunkHash("small")}
	smallEntry := Entry{
		Path: "small.txt", Kind: "file", Mode: 0o644, Size: 10,
		FileHash: fileHashForChunks(t, smallChunks), Chunks: smallChunks,
	}

	cases := []struct {
		name    string
		entries []Entry
	}{
		{name: "inline-root", entries: []Entry{smallEntry, bigEntry}},
		{name: "multi-leaf", entries: func() []Entry {
			out := make([]Entry, 0, 2200)
			for i := 0; i < 2199; i++ {
				out = append(out, Entry{
					Path: fmt.Sprintf("src/f%05d.txt", i), Kind: "file", Mode: 0o644, Size: 1,
					FileHash: fileHashForChunks(t, []string{testChunkHash(fmt.Sprintf("s-%d", i))}),
					Chunks:   []string{testChunkHash(fmt.Sprintf("s-%d", i))},
				})
			}
			out = append(out, Entry{
				Path: "zzz/big.bin", Kind: "file", Mode: 0o644, Size: bigEntry.Size,
				FileHash: bigEntry.FileHash, Chunks: bigChunks,
			})
			return out
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, withCipher := range []bool{false, true} {
				var cipher *furlcrypto.Cipher
				if withCipher {
					cipher = testCipher(t)
				}
				st, err := store.NewLocalFS(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				built, err := BuildWithCipher(tc.entries, cipher)
				if err != nil {
					t.Fatal(err)
				}
				if len(built.recipes) != 1 {
					t.Fatalf("built recipes = %d, want 1", len(built.recipes))
				}
				recipeHash := built.recipes[0].hash
				rootHash, err := PersistAllSealed(ctx, st, built, cipher)
				if err != nil {
					t.Fatalf("PersistAllSealed: %v", err)
				}
				// Recipe object exists at its content-addressed key and is
				// sealed on encrypted repos.
				rc, _, err := st.Get(ctx, RecipeKey(recipeHash))
				if err != nil {
					t.Fatalf("recipe object missing: %v", err)
				}
				wire, _ := io.ReadAll(rc)
				_ = rc.Close()
				if withCipher && bytes.Contains(wire, []byte(recipeFormatMagic)) {
					t.Fatal("encrypted recipe leaked plaintext magic")
				}
				if !withCipher && !bytes.Equal(wire, built.recipes[0].plain) {
					t.Fatal("plaintext recipe object bytes differ from canonical plain")
				}

				// Raw Decode exposes the unresolved recipe reference; Encode
				// reproduces the exact canonical manifest bytes.
				plains := make([][]byte, 0, 1+len(built.Leaves))
				if len(built.rootPlain) > 0 {
					plains = append(plains, built.rootPlain)
				}
				for _, l := range built.Leaves {
					plains = append(plains, l.plain)
				}
				foundRef := false
				for _, rawPlain := range plains {
					if bytes.Contains(rawPlain, []byte(recipeFormatMagic)) {
						t.Fatal("manifest inlined recipe payload bytes instead of referencing them")
					}
					unresolved, derr := Decode(rawPlain)
					if derr != nil {
						t.Fatalf("Decode raw: %v", derr)
					}
					matched := false
					for _, e := range unresolved.Entries {
						if e.RecipeHash() == recipeHash {
							matched = true
							if len(e.Chunks) != 0 {
								t.Fatal("Decode unexpectedly resolved recipe chunks")
							}
						}
					}
					if !matched {
						continue
					}
					foundRef = true
					reenc, eerr := Encode(*unresolved)
					if eerr != nil {
						t.Fatal(eerr)
					}
					if !bytes.Equal(reenc, rawPlain) {
						t.Fatal("Encode(Decode(raw)) did not reproduce canonical bytes")
					}
					break
				}
				if !foundRef {
					t.Fatalf("unresolved manifest missing recipe ref %s", recipeHash)
				}

				// Load resolves recipes into full chunk lists.
				root, err := LoadSealed(ctx, st, rootHash, cipher)
				if err != nil {
					t.Fatalf("LoadSealed: %v", err)
				}
				var entries []Entry
				if len(root.Pages) == 0 {
					entries = root.Entries
				} else {
					for _, p := range root.Pages {
						leaf, lerr := LoadSealed(ctx, st, p.Hash, cipher)
						if lerr != nil {
							t.Fatalf("LoadSealed leaf: %v", lerr)
						}
						entries = append(entries, leaf.Entries...)
					}
				}
				if len(entries) != len(tc.entries) {
					t.Fatalf("entries = %d, want %d", len(entries), len(tc.entries))
				}
				var gotBig *Entry
				for i := range entries {
					if entries[i].Path == "big.bin" || entries[i].Path == "zzz/big.bin" {
						gotBig = &entries[i]
					}
				}
				if gotBig == nil {
					t.Fatal("big entry missing after load")
				}
				if gotBig.RecipeHash() != recipeHash {
					t.Fatalf("loaded RecipeHash = %q, want %q", gotBig.RecipeHash(), recipeHash)
				}
				if !reflect.DeepEqual(gotBig.Chunks, bigChunks) {
					t.Fatalf("loaded chunks mismatch (%d vs %d)", len(gotBig.Chunks), len(bigChunks))
				}
				if gotBig.FileHash != bigEntry.FileHash {
					t.Fatal("loaded file hash mismatch")
				}
				// Leaf/root Manifest Encode after resolution stays canonical.
				if len(root.Pages) == 0 {
					gotEnc, err := Encode(*root)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(gotEnc, built.rootPlain) {
						t.Fatal("Encode(LoadSealed(root)) changed canonical bytes")
					}
				}

				loadTree := func(c *furlcrypto.Cipher) error {
					root, lerr := LoadSealed(ctx, st, rootHash, c)
					if lerr != nil {
						return lerr
					}
					for _, p := range root.Pages {
						if _, lerr := LoadSealed(ctx, st, p.Hash, c); lerr != nil {
							return lerr
						}
					}
					return nil
				}
				if withCipher {
					// Wrong cipher fails to open AAD-bound recipe.
					var otherKey [32]byte
					for i := range otherKey {
						otherKey[i] = byte(99 - i)
					}
					other, _ := furlcrypto.NewCipher(otherKey)
					if err := loadTree(other); err == nil {
						t.Fatal("loaded encrypted manifest with wrong cipher")
					}
				} else {
					// Tampering with the recipe must be rejected by digest check.
					rc, _, err := st.Get(ctx, RecipeKey(recipeHash))
					if err != nil {
						t.Fatal(err)
					}
					orig, _ := io.ReadAll(rc)
					_ = rc.Close()
					tampered := append([]byte(nil), orig...)
					tampered[len(tampered)-1] ^= 0xff
					if err := st.Delete(ctx, RecipeKey(recipeHash)); err != nil {
						t.Fatal(err)
					}
					if _, err := st.PutIfAbsent(ctx, RecipeKey(recipeHash), bytes.NewReader(tampered)); err != nil {
						t.Fatal(err)
					}
					if err := loadTree(nil); err == nil {
						t.Fatal("tampered recipe was accepted")
					}
				}
			}
		})
	}
}

func TestMissingRecipeFailsLoad(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chunks := make([]string, RecipeChunkThreshold+1)
	for i := range chunks {
		chunks[i] = testChunkHash(fmt.Sprintf("m-%d", i))
	}
	built, err := Build([]Entry{{Path: "big.bin", Kind: "file", Mode: 0o644, Size: 1, FileHash: fileHashForChunks(t, chunks), Chunks: chunks}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := PersistAll(ctx, st, built)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, RecipeKey(built.recipes[0].hash)); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(ctx, st, h); err == nil {
		t.Fatal("Load succeeded with missing recipe")
	}
}

func referenceLeafCount(entries []Entry) int {
	if len(entries) <= InlineMaxEntries {
		return 0
	}
	leaves := 0
	start := 0
	for i := range entries {
		last := i == len(entries)-1
		boundary := isSplitBoundary(entries[i].Path)
		size := i - start + 1
		if !last && !boundary && size < MaxLeafEntries {
			continue
		}
		leaves++
		start = i + 1
	}
	return leaves
}

func TestNormalManifestsKeepLeafCounts(t *testing.T) {
	entries := mkEntries(12000)
	want := referenceLeafCount(entries)
	built, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Leaves) != want {
		t.Fatalf("normal manifest leaves = %d, want unchanged %d", len(built.Leaves), want)
	}
	for _, leaf := range built.Leaves {
		payload := 0
		for i := range leaf.Manifest.Entries {
			payload += entryEncodedSize(&leaf.Manifest.Entries[i])
		}
		if payload > MaxLeafEncodedBytes {
			t.Fatalf("normal leaf payload %d exceeds budget %d", payload, MaxLeafEncodedBytes)
		}
	}
}

func TestPayloadBoundedLeafSplittingIsolatesPathologicalLeaves(t *testing.T) {
	// Pick paths with no Prolly boundary so only the payload budget can split.
	var entries []Entry
	for i := 0; len(entries) < 3000; i++ {
		path := fmt.Sprintf("heavy/i%06d.bin", i)
		if isSplitBoundary(path) {
			continue
		}
		chunks := make([]string, RecipeChunkThreshold)
		for j := range chunks {
			chunks[j] = testChunkHash(fmt.Sprintf("h-%d-%d", i, j))
		}
		entries = append(entries, Entry{
			Path: path, Kind: "file", Mode: 0o644, Size: 1 << 20,
			FileHash: fileHashForChunks(t, chunks), Chunks: chunks,
		})
	}
	wantOld := referenceLeafCount(entries)
	if wantOld != 1 {
		t.Fatalf("test setup: reference leaves = %d, want 1", wantOld)
	}
	built, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Leaves) < 2 {
		t.Fatalf("payload budget did not split pathological leaf: leaves=%d", len(built.Leaves))
	}
	if built.Root.TotalFiles != len(entries) {
		t.Fatalf("total files = %d, want %d", built.Root.TotalFiles, len(entries))
	}
	total := 0
	for _, leaf := range built.Leaves {
		payload := 0
		for i := range leaf.Manifest.Entries {
			payload += entryEncodedSize(&leaf.Manifest.Entries[i])
		}
		if len(leaf.Manifest.Entries) > 1 && payload > MaxLeafEncodedBytes {
			t.Fatalf("leaf with %d entries payload %d exceeds budget %d", len(leaf.Manifest.Entries), payload, MaxLeafEncodedBytes)
		}
		total += len(leaf.Manifest.Entries)
	}
	if total != len(entries) {
		t.Fatalf("leaf entries total = %d, want %d", total, len(entries))
	}
}

func FuzzDecodeRecipeBinary(f *testing.F) {
	chunks := make([]string, RecipeChunkThreshold+1)
	for i := range chunks {
		chunks[i] = testChunkHash(fmt.Sprintf("fuzz-%d", i))
	}
	seed, err := encodeRecipe(chunks)
	if err == nil {
		f.Add(seed)
	}
	f.Add([]byte("FURLRCPE"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodeRecipeBinary(data)
		if err != nil {
			return
		}
		again, err := encodeRecipe(got)
		if err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
		if !bytes.Equal(again, data) {
			t.Fatalf("recipe decode/encode not canonical")
		}
		got2, err := decodeRecipeBinary(again)
		if err != nil || !reflect.DeepEqual(got, got2) {
			t.Fatalf("second decode mismatch: %v", err)
		}
	})
}
