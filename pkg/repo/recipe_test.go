package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func listRecipeKeys(t *testing.T, ctx context.Context, st store.Store) []string {
	t.Helper()
	infos, err := st.List(ctx, "manifests/")
	if err != nil {
		t.Fatalf("list manifests/: %v", err)
	}
	var out []string
	for _, info := range infos {
		if strings.HasSuffix(info.Key, ".rcp") {
			out = append(out, info.Key)
		}
	}
	return out
}

func TestCleanTombstonesUnreachableRecipes(t *testing.T) {
	ctx := context.Background()
	r, err := Init(t.TempDir(), "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	chunks := make([]string, manifest.RecipeChunkThreshold+1)
	for i := range chunks {
		chunks[i] = fmt.Sprintf("%064x", i+1)
	}
	built, err := manifest.Build([]manifest.Entry{{
		Path: "orphan/big.bin", Kind: "file", Mode: 0o644, Size: 1,
		FileHash: "", Chunks: chunks,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.PersistAllSealed(ctx, r.Local, built, r.Cipher); err != nil {
		t.Fatal(err)
	}
	// Locate the recipe key from the orphan manifest itself.
	root, err := manifest.LoadSealed(ctx, r.Local, built.RootHash, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	recipeHash := root.Entries[0].RecipeHash()
	if recipeHash == "" {
		t.Fatal("orphan entry did not get a recipe")
	}
	recipeKey := manifest.RecipeKey(recipeHash)
	if err := r.FlushHistory(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.LoadSealed(ctx, r.Local, built.RootHash, r.Cipher); err != nil {
		t.Fatalf("orphan manifest load before clean: %v", err)
	}
	if _, err := r.Clean(ctx, CleanOptions{OlderThan: 0}); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if _, _, err := r.Local.Get(ctx, recipeKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unreachable recipe Get after clean = %v, want ErrNotFound", err)
	}
}

func TestRecipeIndirectionEndToEndCloneFetchCleanCheck(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	big := deterministicNoise(4242, 20<<20) // >= 20 FastCDC chunks (> recipe threshold)
	writeFile(t, aliceDir, "weights/big.bin", big)
	writeFile(t, aliceDir, "src/small.txt", []byte("small v1\n"))
	commit1 := mustCommit(t, alice, "big file")

	// v2 drops the big file so the tip clone does not see its recipe.
	if err := os.Remove(filepath.Join(aliceDir, "weights", "big.bin")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, aliceDir, "src/small.txt", []byte("small v2\n"))
	mustCommit(t, alice, "drop big file")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	commitObj1, err := manifest.ReadCommitSealed(ctx, alice.Content, commit1, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	m1, err := manifest.LoadSealed(ctx, alice.Content, commitObj1.Manifest, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	entries1, err := manifest.EntriesSealed(ctx, alice.Content, m1, alice.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	var bigEntry *manifest.Entry
	for i := range entries1 {
		if entries1[i].Path == "weights/big.bin" {
			bigEntry = &entries1[i]
		}
	}
	if bigEntry == nil {
		t.Fatal("big file entry missing from commit1")
	}
	if bigEntry.RecipeHash() == "" {
		t.Fatal("big file entry did not use a chunk-list recipe")
	}
	if len(bigEntry.Chunks) <= manifest.RecipeChunkThreshold {
		t.Fatalf("big file chunks = %d, want > %d", len(bigEntry.Chunks), manifest.RecipeChunkThreshold)
	}
	recipeKey := manifest.RecipeKey(bigEntry.RecipeHash())
	localRecipes := listRecipeKeys(t, ctx, alice.Local)
	found := false
	for _, k := range localRecipes {
		if k == recipeKey {
			found = true
		}
	}
	if !found {
		t.Fatalf("local recipes %v missing %s", localRecipes, recipeKey)
	}

	// Check and clean must see the recipe as live reachable metadata.
	chk, err := alice.Check(ctx, CheckOptions{})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !chk.OK {
		t.Fatalf("Check errors: %v", chk.Errors)
	}
	if _, err := alice.Clean(ctx, CleanOptions{OlderThan: 0}); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if _, err := manifest.LoadSealed(ctx, alice.Content, commitObj1.Manifest, alice.Cipher); err != nil {
		t.Fatalf("manifest load after clean: %v", err)
	}
	if _, _, err := alice.Local.Get(ctx, recipeKey); err != nil {
		t.Fatalf("recipe missing after clean: %v", err)
	}

	// A fresh clone of the tip has no big-file entry; FetchHistory of commit1
	// must copy the manifest leaves plus the referenced recipe into local
	// storage so offline metadata reads work.
	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	if got := listRecipeKeys(t, ctx, bob.Local); len(got) != 0 {
		t.Fatalf("tip clone unexpectedly fetched big-file recipes: %v", got)
	}
	rep, err := bob.FetchHistory(ctx, FetchHistoryOptions{
		Refs:         []string{commit1},
		Depth:        1,
		AllPaths:     true,
		MetadataOnly: true,
	})
	if err != nil {
		t.Fatalf("FetchHistory: %v", err)
	}
	if rep.Commits != 1 || rep.Manifests == 0 {
		t.Fatalf("FetchHistory report = %+v", rep)
	}
	bobRecipes := listRecipeKeys(t, ctx, bob.Local)
	found = false
	for _, k := range bobRecipes {
		if k == recipeKey {
			found = true
		}
	}
	if !found {
		t.Fatalf("fetched recipes %v missing %s", bobRecipes, recipeKey)
	}
	goOfflineForHistoryTest(t, bob)
	offlineEntries, err := bob.Tree(ctx, commit1, "weights/")
	if err != nil {
		t.Fatalf("offline Tree(commit1): %v", err)
	}
	if len(offlineEntries) != 1 || offlineEntries[0].Path != "weights/big.bin" || len(offlineEntries[0].Chunks) != len(bigEntry.Chunks) {
		t.Fatalf("offline Tree(commit1) entries = %+v", offlineEntries)
	}
}
