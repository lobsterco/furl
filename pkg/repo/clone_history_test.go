package repo

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/view"
)

func TestCloneWithOptionsHistoryDepthAndMetadataOnly(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "a.txt", []byte(strings.Repeat("v1-", 4000)))
	_ = mustCommit(t, alice, "v1")
	writeFile(t, aliceDir, "a.txt", []byte(strings.Repeat("v2-", 4000)))
	commit2 := mustCommit(t, alice, "v2")
	writeFile(t, aliceDir, "a.txt", []byte(strings.Repeat("v3-", 4000)))
	mustCommit(t, alice, "v3")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Depth 2 deepens the clone from tip to its parent, including content.
	bobDir := t.TempDir()
	bob, rep, err := CloneWithOptions(ctx, remoteURI, bobDir, CloneOptions{
		View:    view.FullSpec(),
		History: &FetchHistoryOptions{Depth: 2},
	})
	if err != nil {
		t.Fatalf("CloneWithOptions depth 2: %v", err)
	}
	if rep == nil || rep.Commits != 2 || rep.Chunks == 0 {
		t.Fatalf("depth-2 clone history report = %+v", rep)
	}
	goOfflineForHistoryTest(t, bob)
	var buf bytes.Buffer
	if err := bob.Cat(ctx, commit2, "a.txt", &buf); err != nil {
		t.Fatalf("offline cat depth-2 parent: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), []byte(strings.Repeat("v2-", 4000))) {
		t.Fatalf("offline parent content mismatch (%d bytes)", buf.Len())
	}
	_ = bob.Close()

	// Metadata-only all-history clone keeps manifests/commits offline but
	// deliberately omits old file chunks.
	carolDir := t.TempDir()
	carol, metaRep, err := CloneWithOptions(ctx, remoteURI, carolDir, CloneOptions{
		View:    view.FullSpec(),
		History: &FetchHistoryOptions{Depth: 0, MetadataOnly: true},
	})
	if err != nil {
		t.Fatalf("CloneWithOptions metadata-only: %v", err)
	}
	if metaRep == nil || !metaRep.MetadataOnly || metaRep.ChunksCopied != 0 || metaRep.Commits < 3 {
		t.Fatalf("metadata-only clone history report = %+v", metaRep)
	}
	goOfflineForHistoryTest(t, carol)
	if entries, err := carol.Tree(ctx, commit2, ""); err != nil || len(entries) == 0 {
		t.Fatalf("offline metadata tree for parent = %v err=%v", entries, err)
	}
	if err := carol.Cat(ctx, commit2, "a.txt", &buf); err == nil {
		t.Fatal("metadata-only clone unexpectedly had parent content offline")
	}
	_ = carol.Close()

	// A post-checkout history error rolls back the newly created clone.
	badDir := t.TempDir()
	if _, _, err := CloneWithOptions(ctx, remoteURI, badDir, CloneOptions{
		View: view.FullSpec(),
		History: &FetchHistoryOptions{
			AllPaths: true,
			Paths:    []string{"a.txt"},
		},
	}); err == nil {
		t.Fatal("expected invalid clone history combination to fail")
	}
	entries, err := os.ReadDir(badDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed clone with history left entries: %v", entries)
	}
}

func TestCloneWithOptionsHistoryUsesCloneView(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "src/keep.txt", []byte(strings.Repeat("keep-", 4000)))
	writeFile(t, aliceDir, "data/skip.bin", []byte(strings.Repeat("skip-", 4000)))
	commit := mustCommit(t, alice, "base")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	daveDir := t.TempDir()
	dave, rep, err := CloneWithOptions(ctx, remoteURI, daveDir, CloneOptions{
		View:    view.ViewSpec{Include: []string{"src/**"}},
		History: &FetchHistoryOptions{Depth: 0},
	})
	if err != nil {
		t.Fatalf("sparse CloneWithOptions: %v", err)
	}
	if rep == nil || rep.Commits == 0 {
		t.Fatalf("sparse clone history report = %+v", rep)
	}
	goOfflineForHistoryTest(t, dave)
	var buf bytes.Buffer
	if err := dave.Cat(ctx, commit, "src/keep.txt", &buf); err != nil {
		t.Fatalf("offline in-view cat: %v", err)
	}
	if err := dave.Cat(ctx, commit, "data/skip.bin", &buf); err == nil {
		t.Fatal("sparse clone history fetched out-of-view content")
	}
	_ = dave.Close()
}

func TestCloneWithOptionsHistoryResolvedDefaultBranch(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "a.txt", []byte(strings.Repeat("one-", 4000)))
	_ = mustCommit(t, alice, "one")
	if err := alice.CreateBranch(ctx, "trunk", ""); err != nil {
		t.Fatal(err)
	}
	if err := alice.Switch(ctx, "trunk", view.FullSpec()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, aliceDir, "a.txt", []byte(strings.Repeat("two-", 4000)))
	commitOld := mustCommit(t, alice, "two")
	writeFile(t, aliceDir, "a.txt", []byte(strings.Repeat("three-", 4000)))
	mustCommit(t, alice, "three")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// No --branch: clone resolves the sole remote branch (trunk), and history
	// deepening must default to that resolved branch.
	erinDir := t.TempDir()
	erin, rep, err := CloneWithOptions(ctx, remoteURI, erinDir, CloneOptions{
		View:    view.FullSpec(),
		History: &FetchHistoryOptions{Depth: 0},
	})
	if err != nil {
		t.Fatalf("CloneWithOptions default branch: %v", err)
	}
	if erin.Info.Branch != "trunk" {
		t.Fatalf("resolved clone branch = %q, want trunk", erin.Info.Branch)
	}
	if rep == nil || rep.Commits < 3 {
		t.Fatalf("default-branch history report = %+v", rep)
	}
	goOfflineForHistoryTest(t, erin)
	var buf bytes.Buffer
	if err := erin.Cat(ctx, commitOld, "a.txt", &buf); err != nil {
		t.Fatalf("offline cat resolved-branch history: %v", err)
	}
	_ = erin.Close()
}
