package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func TestHistoryLayoutPacksMetadataAndReplicatesPacks(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	dir := t.TempDir()
	r, err := Init(dir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "README.md", []byte("# packed history\n"))
	writeFile(t, dir, "src/a.txt", []byte("alpha\n"))
	commit := mustCommit(t, r, "first")
	writeFile(t, dir, "src/a.txt", []byte("alpha v2\n"))
	commit2 := mustCommit(t, r, "second")

	local := filepath.Join(dir, ".furl", "local-store")
	for _, loose := range []string{"commits", "manifests", "dirs", "locs", "logs"} {
		if entries, err := os.ReadDir(filepath.Join(local, loose)); err == nil && len(entries) > 0 {
			t.Fatalf("loose %s/ metadata objects exist in local-store: %d", loose, len(entries))
		}
	}
	packs, err := os.ReadDir(filepath.Join(local, "history", "packs"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("expected history packs, got %d err=%v", len(packs), err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}
	remoteFS, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, loose := range []string{"commits", "manifests", "dirs", "locs", "logs"} {
		if entries, err := os.ReadDir(filepath.Join(remoteDir, loose)); err == nil && len(entries) > 0 {
			t.Fatalf("loose %s/ metadata objects uploaded to remote: %d", loose, len(entries))
		}
	}
	remotePacks, err := remoteFS.List(ctx, "history/packs/")
	if err != nil || len(remotePacks) == 0 {
		t.Fatalf("remote history packs = %d err=%v", len(remotePacks), err)
	}
	remoteIndexes, err := remoteFS.List(ctx, "history/indexes/")
	if err != nil || len(remoteIndexes) == 0 {
		t.Fatalf("remote history indexes = %d err=%v", len(remoteIndexes), err)
	}
	// Logical commit/manifest/sidecar reads resolve through the remote packs.
	remoteView := logicalView(t, remoteFS, nil)
	commitObj, err := manifest.ReadCommitSealed(ctx, remoteView, commit2, nil)
	if err != nil {
		t.Fatalf("remote ReadCommit: %v", err)
	}
	if commitObj.Message != "second" {
		t.Fatalf("remote commit message = %q", commitObj.Message)
	}
	if _, err := manifest.ReadDirIndexSealed(ctx, remoteView, commitObj.Manifest, nil); err != nil {
		t.Fatalf("remote ReadDirIndex: %v", err)
	}
	if _, _, err := remoteView.Get(ctx, manifest.CommitKey(strings.Repeat("f", 64))); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing commit Get = %v, want ErrNotFound", err)
	}
	_ = commit
	// Fresh clone reads packed history cleanly.
	cloneDir := t.TempDir()
	cloned, err := Clone(ctx, remoteURI, cloneDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	defer cloned.Close()
	got, err := os.ReadFile(filepath.Join(cloneDir, "src", "a.txt"))
	if err != nil || string(got) != "alpha v2\n" {
		t.Fatalf("cloned file = %q err=%v", got, err)
	}
	if _, err := cloned.Log(ctx, 1); err != nil {
		t.Fatalf("cloned Log: %v", err)
	}
}
