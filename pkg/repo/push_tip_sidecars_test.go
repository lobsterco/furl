package repo

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
)

func TestPushReplicatesPackedHistoryAndTipSidecars(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir
	dir := t.TempDir()
	r, err := Init(dir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("one\n"))
	commit1 := mustCommit(t, r, "one")
	writeFile(t, dir, "b.txt", []byte("two\n"))
	commit2 := mustCommit(t, r, "two")
	if commit1 == commit2 {
		t.Fatal("expected distinct commits")
	}
	// Populate dirs/locs/logs for both commits locally so the push filter is
	// exercised (commit writes dirs/locs; backfill adds logs).
	if _, err := r.Backfill(ctx, BackfillOptions{AllCommits: true, Objects: []string{"dirs", "locs", "logs"}}); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	s1, err := manifest.ReadCommitSealed(ctx, r.Content, commit1, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := manifest.ReadCommitSealed(ctx, r.Content, commit2, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Manifest == s2.Manifest {
		t.Fatal("expected distinct manifests")
	}
	if err := WriteCommitLogChunkForTip(ctx, r.Content, r.Content, commit1, r.Cipher); err != nil {
		t.Fatalf("write old log chunk: %v", err)
	}
	if rc, _, gerr := r.Local.Get(ctx, manifest.CommitLogChunkKey(commit1)); gerr != nil {
		t.Fatalf("local log for commit1 missing: %v", gerr)
	} else {
		_ = rc.Close()
	}

	if err := r.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}
	remoteFS, err := store.NewLocalFS(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	remote := logicalView(t, remoteFS, nil)
	mustExist := func(key string) {
		t.Helper()
		rc, _, gerr := remote.Get(ctx, key)
		if gerr != nil {
			t.Fatalf("remote missing %s: %v", key, gerr)
		}
		_ = rc.Close()
	}
	mustMissing := func(key string) {
		t.Helper()
		rc, _, gerr := remote.Get(ctx, key)
		if rc != nil {
			_ = rc.Close()
		}
		if !errors.Is(gerr, store.ErrNotFound) {
			t.Fatalf("remote unexpectedly has %s (err=%v)", key, gerr)
		}
	}

	mustExist(manifest.DirIndexKey(s2.Manifest))
	mustExist(manifest.LeafAcceleratorKey(s2.Manifest))
	mustExist(manifest.CommitLogChunkKey(commit2))
	// History packs are the replication unit: metadata is never uploaded as
	// loose logical keys on the remote.
	if infos, err := remoteFS.List(ctx, "dirs/"); err != nil || len(infos) != 0 {
		t.Fatalf("loose dirs/ objects uploaded to remote: %d err=%v", len(infos), err)
	}
	if infos, err := remoteFS.List(ctx, "manifests/"); err != nil || len(infos) != 0 {
		t.Fatalf("loose manifests/ objects uploaded to remote: %d err=%v", len(infos), err)
	}
	_ = mustMissing

	// A tag created later on an older commit must upload that tag tip's
	// sidecars on the next push even though their local mtimes predate lastPush.
	if _, err := r.CreateTag(ctx, "v1", commit1, false); err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if err := r.Push(ctx); err != nil {
		t.Fatalf("second Push: %v", err)
	}
	mustExist(manifest.DirIndexKey(s1.Manifest))
	mustExist(manifest.LeafAcceleratorKey(s1.Manifest))
	mustExist(manifest.CommitLogChunkKey(commit1))
}
