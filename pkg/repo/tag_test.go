package repo

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func TestTagLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("v1\n"))
	commit1 := mustCommit(t, r, "first")

	tags, err := r.Tags(ctx)
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if len(tags) != 0 {
		t.Fatalf("expected no tags, got %+v", tags)
	}

	got, err := r.CreateTag(ctx, "v1.0", "", false)
	if err != nil {
		t.Fatalf("CreateTag v1.0: %v", err)
	}
	if got != commit1 {
		t.Fatalf("tag target = %s, want HEAD %s", got, commit1)
	}

	// Invalid names are rejected before touching the store.
	for _, bad := range []string{"", "/leading", "trailing/", "a//b", "has space", "..", "a/../b", `back\slash`} {
		if _, err := r.CreateTag(ctx, bad, "", false); err == nil {
			t.Fatalf("CreateTag(%q) succeeded, want error", bad)
		}
		if err := r.DeleteTag(ctx, bad); err == nil {
			t.Fatalf("DeleteTag(%q) succeeded, want error", bad)
		}
	}

	// Duplicate without force is rejected; --force moves the tag.
	if _, err := r.CreateTag(ctx, "v1.0", "", false); !errors.Is(err, ErrTagExists) {
		t.Fatalf("duplicate CreateTag err = %v, want ErrTagExists", err)
	}
	writeFile(t, dir, "b.txt", []byte("v2\n"))
	commit2 := mustCommit(t, r, "second")
	got, err = r.CreateTag(ctx, "v1.0", "", true)
	if err != nil {
		t.Fatalf("force CreateTag v1.0: %v", err)
	}
	if got != commit2 {
		t.Fatalf("forced tag target = %s, want %s", got, commit2)
	}

	got, err = r.CreateTag(ctx, "v2", "", false)
	if err != nil || got != commit2 {
		t.Fatalf("CreateTag v2 = (%s, %v), want (%s, nil)", got, err, commit2)
	}
	got, err = r.CreateTag(ctx, "v1-bis", commit1, false)
	if err != nil || got != commit1 {
		t.Fatalf("CreateTag v1-bis = (%s, %v), want (%s, nil)", got, err, commit1)
	}

	tags, err = r.Tags(ctx)
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	wantOrder := []string{"v1-bis", "v1.0", "v2"}
	if len(tags) != len(wantOrder) {
		t.Fatalf("tags = %+v, want %d", tags, len(wantOrder))
	}
	for i, want := range wantOrder {
		if tags[i].Name != want {
			t.Fatalf("tags[%d].Name = %q, want %q (all=%+v)", i, tags[i].Name, want, tags)
		}
		if tags[i].UpdatedAt.IsZero() {
			t.Fatalf("tags[%d].UpdatedAt is zero", i)
		}
	}
	if tags[0].Commit != commit1 || tags[1].Commit != commit2 || tags[2].Commit != commit2 {
		t.Fatalf("unexpected tag commits: %+v", tags)
	}

	if err := r.DeleteTag(ctx, "v2"); err != nil {
		t.Fatalf("DeleteTag v2: %v", err)
	}
	if err := r.DeleteTag(ctx, "v2"); err == nil {
		t.Fatal("DeleteTag missing tag succeeded, want error")
	}
	tags, err = r.Tags(ctx)
	if err != nil {
		t.Fatalf("Tags after delete: %v", err)
	}
	if len(tags) != 2 || tags[0].Name != "v1-bis" || tags[1].Name != "v1.0" {
		t.Fatalf("tags after delete = %+v", tags)
	}
}

func TestCreateTagOnEmptyRepoFails(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Simulate an unborn branch with no commit at HEAD.
	r.Info.Head = ""
	if _, err := r.CreateTag(ctx, "v1.0", "", false); err == nil {
		t.Fatal("CreateTag on repo with no commits succeeded, want error")
	}
	if _, err := r.CreateTag(ctx, "v1.0", "", true); err == nil {
		t.Fatal("forced CreateTag on repo with no commits succeeded, want error")
	}
}

func tagsByName(t *testing.T, tags []TagInfo) map[string]TagInfo {
	t.Helper()
	out := make(map[string]TagInfo, len(tags))
	for _, tg := range tags {
		out[tg.Name] = tg
	}
	return out
}

func TestTagSyncPushPullCloneNeverOverwrites(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "a.txt", []byte("a\n"))
	commitA := mustCommit(t, alice, "a")
	if _, err := alice.CreateTag(ctx, "v1.0", "", false); err != nil {
		t.Fatalf("alice CreateTag v1.0: %v", err)
	}
	if _, err := alice.CreateTag(ctx, "release/v1", "", false); err != nil {
		t.Fatalf("alice CreateTag release/v1: %v", err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("alice Push: %v", err)
	}
	rtags, err := alice.RemoteTags(ctx, "")
	if err != nil {
		t.Fatalf("RemoteTags after push: %v", err)
	}
	rm := tagsByName(t, rtags)
	if len(rtags) != 2 || rm["v1.0"].Commit != commitA || rm["release/v1"].Commit != commitA {
		t.Fatalf("remote tags after alice push = %+v", rtags)
	}

	// Bob clones and receives remote tags into the local tier.
	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	btags, err := bob.Tags(ctx)
	if err != nil {
		t.Fatalf("bob Tags after clone: %v", err)
	}
	bm := tagsByName(t, btags)
	if len(btags) != 2 || bm["v1.0"].Commit != commitA || bm["release/v1"].Commit != commitA {
		t.Fatalf("bob tags after clone = %+v", btags)
	}

	// Bob commits commitB, moves local v1.0 to commitB, adds v2, and pushes.
	// The conflicting remote tag must fail the push loudly and leave the remote
	// unchanged; restoring the local tag to commitA lets v2 push normally.
	writeFile(t, bobDir, "b.txt", []byte("b\n"))
	commitB := mustCommit(t, bob, "b")
	if got, err := bob.CreateTag(ctx, "v1.0", "", true); err != nil || got != commitB {
		t.Fatalf("bob force v1.0 = (%s, %v), want (%s, nil)", got, err, commitB)
	}
	if got, err := bob.CreateTag(ctx, "v2", "", false); err != nil || got != commitB {
		t.Fatalf("bob CreateTag v2 = (%s, %v), want (%s, nil)", got, err, commitB)
	}
	if err := bob.Push(ctx); err == nil || !strings.Contains(err.Error(), "remote tag(s) differ") {
		t.Fatalf("bob Push tag conflict err = %v, want remote tag conflict", err)
	}
	rtags, err = bob.RemoteTags(ctx, "")
	if err != nil {
		t.Fatalf("RemoteTags after conflicted push: %v", err)
	}
	rm = tagsByName(t, rtags)
	if len(rtags) != 2 || rm["v1.0"].Commit != commitA || rm["release/v1"].Commit != commitA {
		t.Fatalf("remote tags after conflicted push = %+v", rtags)
	}
	if got, err := bob.CreateTag(ctx, "v1.0", commitA, true); err != nil || got != commitA {
		t.Fatalf("bob restore local v1.0 = (%s, %v), want (%s, nil)", got, err, commitA)
	}
	if err := bob.Push(ctx); err != nil {
		t.Fatalf("bob Push after resolving tag conflict: %v", err)
	}
	rtags, err = bob.RemoteTags(ctx, "")
	if err != nil {
		t.Fatalf("RemoteTags after bob push: %v", err)
	}
	rm = tagsByName(t, rtags)
	if rm["v1.0"].Commit != commitA {
		t.Fatalf("remote v1.0 changed: got %s, want %s", rm["v1.0"].Commit, commitA)
	}
	if rm["v2"].Commit != commitB || rm["release/v1"].Commit != commitA {
		t.Fatalf("remote tags after bob push = %+v", rtags)
	}
	if _, err := bob.CreateTag(ctx, "keep-local", commitB, false); err != nil {
		t.Fatalf("bob CreateTag keep-local: %v", err)
	}

	// Alice advances and pushes two new tags. Bob has local tags "keep-local"
	// and "from-alice" beforehand; pull must fetch the new remote tag but never
	// clobber Bob's existing local tags.
	if _, err := alice.Pull(ctx); err != nil {
		t.Fatalf("alice Pull: %v", err)
	}
	if _, err := alice.CreateTag(ctx, "from-alice", "", false); err != nil {
		t.Fatalf("alice CreateTag from-alice: %v", err)
	}
	if _, err := alice.CreateTag(ctx, "new-remote", "", false); err != nil {
		t.Fatalf("alice CreateTag new-remote: %v", err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("alice second Push: %v", err)
	}
	if _, err := bob.CreateTag(ctx, "from-alice", commitA, false); err != nil {
		t.Fatalf("bob CreateTag from-alice: %v", err)
	}
	if _, err := bob.Pull(ctx); err != nil {
		t.Fatalf("bob Pull: %v", err)
	}
	btags, err = bob.Tags(ctx)
	if err != nil {
		t.Fatalf("bob Tags after pull: %v", err)
	}
	bm = tagsByName(t, btags)
	if bm["keep-local"].Commit != commitB {
		t.Fatalf("local keep-local clobbered by pull: got %s, want %s", bm["keep-local"].Commit, commitB)
	}
	if bm["from-alice"].Commit != commitA {
		t.Fatalf("local from-alice clobbered by pull: got %s, want %s", bm["from-alice"].Commit, commitA)
	}
	if bm["new-remote"].Commit != commitB {
		t.Fatalf("pull did not fetch new remote tag new-remote: %+v", btags)
	}

	// A fresh clone sees the remote's authoritative set (v1.0 == commitA).
	charlieDir := t.TempDir()
	charlie, err := Clone(ctx, remoteURI, charlieDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer charlie.Close()
	ctags, err := charlie.Tags(ctx)
	if err != nil {
		t.Fatalf("charlie Tags: %v", err)
	}
	cm := tagsByName(t, ctags)
	if cm["v1.0"].Commit != commitA || cm["release/v1"].Commit != commitA ||
		cm["v2"].Commit != commitB || cm["from-alice"].Commit != commitB || cm["new-remote"].Commit != commitB {
		t.Fatalf("charlie clone tags = %+v", ctags)
	}
}

func TestTagPackPushCloneSingleObject(t *testing.T) {
	ctx := context.Background()
	remotePath := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remotePath
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	writeFile(t, aliceDir, "a.txt", []byte("a\n"))
	commit := mustCommit(t, alice, "a")
	const count = 250
	refs := make(map[string]manifest.Ref, count)
	now := time.Now().UTC()
	for i := 0; i < count; i++ {
		refs[fmt.Sprintf("v%03d", i)] = manifest.Ref{
			Commit:    commit,
			Manifest:  mustCommitManifest(t, alice, commit),
			UpdatedAt: now,
			UpdatedBy: "tester",
		}
	}
	if err := manifest.PutTags(ctx, alice.Local, refs, false); err != nil {
		t.Fatalf("PutTags: %v", err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatalf("Push: %v", err)
	}

	raw, err := store.NewLocalFS(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	remoteTags, err := manifest.ListTags(ctx, raw)
	if err != nil || len(remoteTags) != count {
		t.Fatalf("remote tags = %d err=%v, want %d", len(remoteTags), err, count)
	}
	if infos, err := raw.List(ctx, "refs/tags/"); err != nil || len(infos) != 0 {
		t.Fatalf("remote wrote loose tag refs: %+v err=%v", infos, err)
	}
	if _, _, err := raw.Get(ctx, manifest.TagPackKey); err != nil {
		t.Fatalf("remote missing %s: %v", manifest.TagPackKey, err)
	}

	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	bobTags, err := bob.Tags(ctx)
	if err != nil || len(bobTags) != count {
		t.Fatalf("clone tags = %d err=%v, want %d", len(bobTags), err, count)
	}
	if infos, err := bob.Local.List(ctx, "refs/tags/"); err != nil || len(infos) != 0 {
		t.Fatalf("clone wrote loose tag refs: %+v err=%v", infos, err)
	}
	if _, _, err := bob.Local.Get(ctx, manifest.TagPackKey); err != nil {
		t.Fatalf("clone missing local %s: %v", manifest.TagPackKey, err)
	}
}

func mustCommitManifest(t *testing.T, r *Repo, commit string) string {
	t.Helper()
	obj, err := manifest.ReadCommitSealed(context.Background(), r.Content, commit, r.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	return obj.Manifest
}

func TestPushForceTagsAndDeleteRemoteTag(t *testing.T) {
	ctx := context.Background()
	remoteURI := "file://" + filepath.Join(t.TempDir(), "remote")
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	writeFile(t, aliceDir, "a.txt", []byte("a\n"))
	commitA := mustCommit(t, alice, "a")
	if _, err := alice.CreateTag(ctx, "v1", "", false); err != nil {
		t.Fatal(err)
	}
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	bobDir := t.TempDir()
	bob, err := Clone(ctx, remoteURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	writeFile(t, bobDir, "b.txt", []byte("b\n"))
	commitB := mustCommit(t, bob, "b")
	if got, err := bob.CreateTag(ctx, "v1", "", true); err != nil || got != commitB {
		t.Fatalf("bob force v1 = (%s, %v), want (%s, nil)", got, err, commitB)
	}
	if err := bob.Push(ctx); err == nil || !strings.Contains(err.Error(), "force-tags") {
		t.Fatalf("bob Push conflict err = %v, want force-tags guidance", err)
	}
	if err := bob.PushToOptions(ctx, "", PushOptions{ForceTags: true}); err != nil {
		t.Fatalf("bob Push --force-tags: %v", err)
	}
	rtags, err := bob.RemoteTags(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if rm := tagsByName(t, rtags); len(rtags) != 1 || rm["v1"].Commit != commitB {
		t.Fatalf("remote tags after --force-tags = %+v", rtags)
	}
	if err := bob.DeleteRemoteTag(ctx, "v1", ""); err != nil {
		t.Fatalf("DeleteRemoteTag: %v", err)
	}
	rtags, err = bob.RemoteTags(ctx, "")
	if err != nil || len(rtags) != 0 {
		t.Fatalf("remote tags after delete = %+v err=%v", rtags, err)
	}
	if err := bob.DeleteRemoteTag(ctx, "v1", ""); err == nil || !strings.Contains(err.Error(), "no such remote tag") {
		t.Fatalf("second DeleteRemoteTag err = %v", err)
	}
	// Local tag remains after deleting the remote copy.
	if btags, err := bob.Tags(ctx); err != nil || len(btags) != 1 || btags[0].Name != "v1" {
		t.Fatalf("local tags after remote delete = %+v err=%v", btags, err)
	}
	_ = commitA
}
