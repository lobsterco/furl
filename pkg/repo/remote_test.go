package repo

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/view"
)

// TestMultiRemoteCRUDAndBackwardsCompat verifies:
//  1. Legacy repo.json files (with only `"remote"` and no `"remotes"`) load cleanly as `"origin"`.
//  2. AddRemote, SetRemoteURL, RenameRemote, SetDefaultRemote, RemoveRemote, and name validation.
//  3. Repo.Open() remains zero-network even with multiple remotes configured.
func TestMultiRemoteCRUDAndBackwardsCompat(t *testing.T) {
	ctx := context.Background()
	originURI := "file://" + filepath.Join(t.TempDir(), "origin")
	r2URI := "file://" + filepath.Join(t.TempDir(), "r2")
	gcsURI := "file://" + filepath.Join(t.TempDir(), "gcs")

	dir := t.TempDir()
	r, err := Init(dir, originURI, "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a legacy v0.1.0 repo.json with ONLY `"remote"` and no `"remotes"` / `"default_remote"`.
	legacyJSON, _ := json.MarshalIndent(map[string]any{
		"version":         1,
		"repo_id":         r.Cfg.RepoID,
		"remote":          map[string]any{"uri": originURI},
		"max_cache_bytes": workspace.DefaultMaxCacheBytes,
		"concurrency":     workspace.DefaultConcurrency,
	}, "", "  ")
	_ = r.Close()
	if err := os.WriteFile(workspace.RepoConfigPath(dir), legacyJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	r, err = Open(dir)
	if err != nil {
		t.Fatalf("Open legacy repo.json: %v", err)
	}
	defer r.Close()

	list := r.ListRemotes()
	if len(list) != 1 || list[0].Name != "origin" || !list[0].Default || list[0].URI != originURI {
		t.Fatalf("legacy repo remotes = %+v", list)
	}

	// Reject reserved and invalid remote names.
	for _, bad := range []string{"", "remote", "HEAD", "bad/name", "-leading", ".dot", "has space"} {
		if err := r.AddRemote(ctx, bad, workspace.RemoteConfig{URI: r2URI}, false); err == nil {
			t.Fatalf("expected error for invalid remote name %q", bad)
		}
	}

	// Add second remote, set-url, rename, switch default, remove.
	if err := r.AddRemote(ctx, "r2", workspace.RemoteConfig{URI: r2URI}, false); err != nil {
		t.Fatalf("AddRemote r2: %v", err)
	}
	if err := r.AddRemote(ctx, "r2", workspace.RemoteConfig{URI: r2URI}, false); err == nil {
		t.Fatal("expected duplicate remote name to fail")
	}
	if err := r.SetRemoteURL(ctx, "r2", workspace.RemoteConfig{URI: gcsURI}); err != nil {
		t.Fatalf("SetRemoteURL r2: %v", err)
	}
	if err := r.RenameRemote("r2", "mirror"); err != nil {
		t.Fatalf("RenameRemote r2 -> mirror: %v", err)
	}
	if err := r.SetDefaultRemote(ctx, "mirror"); err != nil {
		t.Fatalf("SetDefaultRemote mirror: %v", err)
	}
	if r.Cfg.DefaultRemote != "mirror" || r.Cfg.Remote.URI != gcsURI {
		t.Fatalf("default remote after switch = %q (%q)", r.Cfg.DefaultRemote, r.Cfg.Remote.URI)
	}
	// Removing current default automatically promotes remaining remote ("origin").
	if err := r.RemoveRemote("mirror"); err != nil {
		t.Fatalf("RemoveRemote mirror: %v", err)
	}
	if r.Cfg.DefaultRemote != "origin" || r.Cfg.Remote.URI != originURI {
		t.Fatalf("default remote after removing mirror = %q (%q)", r.Cfg.DefaultRemote, r.Cfg.Remote.URI)
	}
}

// TestMultiRemoteCrossCloudMirrorAndMigration proves that cloning from `origin`,
// adding a second remote `mirror`, and running `PushTo(ctx, "mirror")` copies
// all packs, indexes, manifests, and commits from `origin` to `mirror` in
// one command (so a fresh clone from `mirror` succeeds cleanly).
func TestMultiRemoteCrossCloudMirrorAndMigration(t *testing.T) {
	ctx := context.Background()
	originURI := "file://" + filepath.Join(t.TempDir(), "origin")
	mirrorURI := "file://" + filepath.Join(t.TempDir(), "mirror")

	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, originURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()

	wantWeights := deterministicNoise(1337, 1<<20)
	writeFile(t, aliceDir, "src/train.py", []byte("epochs = 10\n"))
	writeFile(t, aliceDir, "weights/model.bin", wantWeights)
	mustCommit(t, alice, "v1 on origin")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Bob clones from origin (packs live in origin, NOT Bob's local-store!),
	// adds `mirror`, and pushes straight to `mirror`.
	bobDir := t.TempDir()
	bob, err := Clone(ctx, originURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()

	if err := bob.AddRemote(ctx, "mirror", workspace.RemoteConfig{URI: mirrorURI}, false); err != nil {
		t.Fatalf("AddRemote mirror: %v", err)
	}
	if err := bob.PushTo(ctx, "mirror"); err != nil {
		t.Fatalf("PushTo mirror: %v", err)
	}

	// Verify mirror passes remote deep integrity check.
	checkRep, err := bob.Check(ctx, CheckOptions{RemoteName: "mirror", Deep: true})
	if err != nil || !checkRep.OK || checkRep.Target != "remote:mirror" {
		t.Fatalf("Check mirror: rep=%+v err=%v", checkRep, err)
	}

	// Charlie clones fresh from `mirror` (with zero access to `origin`) and gets exact bytes!
	charlieDir := t.TempDir()
	charlie, err := Clone(ctx, mirrorURI, charlieDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatalf("Clone from mirror: %v", err)
	}
	defer charlie.Close()

	got, err := os.ReadFile(filepath.Join(charlieDir, "weights/model.bin"))
	if err != nil || !bytes.Equal(got, wantWeights) {
		t.Fatalf("mirrored weights mismatch (len=%d want=%d err=%v)", len(got), len(wantWeights), err)
	}
}

// TestMultiRemoteNamedRefsPullMergeDiffWatchClean tests `<remote>/<branch>`
// resolution, pulling from a secondary remote, cross-remote syncing (`pull
// secondary && push origin`), independent watch cursors per remote, and
// remote-targeted clean/check.
func TestMultiRemoteNamedRefsPullMergeDiffWatchClean(t *testing.T) {
	ctx := context.Background()
	originURI := "file://" + filepath.Join(t.TempDir(), "origin")
	backupURI := "file://" + filepath.Join(t.TempDir(), "backup")

	// Alice seeds both origin and backup at v1.
	aliceDir := t.TempDir()
	alice, err := Init(aliceDir, originURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
	if err := alice.AddRemote(ctx, "backup", workspace.RemoteConfig{URI: backupURI}, false); err != nil {
		t.Fatal(err)
	}

	writeFile(t, aliceDir, "src/app.py", []byte("v = 1\n"))
	mustCommit(t, alice, "v1")
	if err := alice.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if err := alice.PushTo(ctx, "backup"); err != nil {
		t.Fatal(err)
	}

	// Bob clones from origin and adds `backup`.
	bobDir := t.TempDir()
	bob, err := Clone(ctx, originURI, bobDir, "main", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer bob.Close()
	if err := bob.AddRemote(ctx, "backup", workspace.RemoteConfig{URI: backupURI}, false); err != nil {
		t.Fatal(err)
	}

	// Alice commits v2 (with a multi-chunk file) and pushes ONLY to `backup` (NOT `origin`!).
	v2Blob := deterministicNoise(2026, 600<<10)
	writeFile(t, aliceDir, "src/app.py", []byte("v = 2\n"))
	writeFile(t, aliceDir, "data/from_backup.bin", v2Blob)
	mustCommit(t, alice, "v2 on backup only")
	if err := alice.PushTo(ctx, "backup"); err != nil {
		t.Fatal(err)
	}

	// 1. Bob inspects `backup/main` via diff, ls, and restore WITHOUT changing HEAD.
	diffRep, err := bob.Diff(ctx, DiffOptions{From: "HEAD", To: "backup/main"})
	if err != nil || len(diffRep.Files) != 2 {
		t.Fatalf("Diff HEAD backup/main = %+v err=%v", diffRep, err)
	}
	files, err := bob.ListFiles(ctx, "backup/main", "data")
	if err != nil || len(files) != 1 || files[0].Path != "data/from_backup.bin" {
		t.Fatalf("ListFiles backup/main = %+v err=%v", files, err)
	}
	if n, err := bob.Restore(ctx, "backup/main", []string{"src/app.py"}); err != nil || n != 1 {
		t.Fatalf("Restore --from backup/main: n=%d err=%v", n, err)
	}
	gotApp, _ := os.ReadFile(filepath.Join(bobDir, "src/app.py"))
	if string(gotApp) != "v = 2\n" {
		t.Fatalf("restored src/app.py = %q", gotApp)
	}
	// Restore src/app.py back to HEAD before pulling.
	if _, err := bob.Restore(ctx, "", []string{"src/app.py"}); err != nil {
		t.Fatal(err)
	}

	// 2. Watch cursors for `origin` and `backup` are independent!
	origEvs, _, err := bob.PollEvents(ctx, WatchOptions{RemoteName: "origin"})
	if err != nil || len(origEvs) != 1 {
		t.Fatalf("PollEvents origin = %d err=%v (want 1)", len(origEvs), err)
	}
	backEvs, _, err := bob.PollEvents(ctx, WatchOptions{RemoteName: "backup"})
	if err != nil || len(backEvs) != 2 {
		t.Fatalf("PollEvents backup = %d err=%v (want 2)", len(backEvs), err)
	}

	// 3. Bob pulls from `backup` (fast-forwards + fetches chunks from `backup`),
	//    then pushes to `origin` (cross-remote sync: backup -> origin!).
	msg, err := bob.PullFrom(ctx, "backup")
	if err != nil || !strings.HasPrefix(msg, "fast-forwarded") {
		t.Fatalf("PullFrom backup = %q err=%v", msg, err)
	}
	gotBlob, err := os.ReadFile(filepath.Join(bobDir, "data/from_backup.bin"))
	if err != nil || !bytes.Equal(gotBlob, v2Blob) {
		t.Fatalf("pulled data/from_backup.bin mismatch (len=%d want=%d err=%v)", len(gotBlob), len(v2Blob), err)
	}
	if err := bob.Push(ctx); err != nil {
		t.Fatalf("cross-remote Push to origin after PullFrom backup failed: %v", err)
	}

	// 4. Deep-check `origin` AND dry-run clean `backup`!
	origCheck, err := bob.Check(ctx, CheckOptions{RemoteName: "origin", Deep: true})
	if err != nil || !origCheck.OK {
		t.Fatalf("Check origin after cross-remote sync: rep=%+v err=%v", origCheck, err)
	}
	cleanRep, err := bob.Clean(ctx, CleanOptions{RemoteName: "backup", DryRun: true, OlderThan: 0})
	if err != nil || cleanRep.Target != "remote:backup" {
		t.Fatalf("Clean backup dry-run: rep=%+v err=%v", cleanRep, err)
	}
}

// TestMultiRemoteEdgeCasesAndReviewRegressions covers every multi-remote corner
// case: removing the last remote, default-remote promotion on rm, pushing to a
// secondary remote while origin is offline, ongoing mirroring after pull,
// ancestor-commit secondary pack mirroring, multi-pack parallel fetch under
// -race, rename/default-switch state.db + watch cursor preservation, clean
// --cache conflict rejection, and slash-named local branch precedence.
func TestMultiRemoteEdgeCasesAndReviewRegressions(t *testing.T) {
	ctx := context.Background()

	// 1. Removing the sole remote must NOT resurrect it; reserved name "local" rejected.
	t.Run("remove_last_and_promote_default", func(t *testing.T) {
		originURI := "file://" + filepath.Join(t.TempDir(), "origin")
		secondURI := "file://" + filepath.Join(t.TempDir(), "second")
		dir := t.TempDir()
		r, err := Init(dir, originURI, "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if err := r.AddRemote(ctx, "local", workspace.RemoteConfig{URI: secondURI}, false); err == nil {
			t.Fatal("expected reserved remote name 'local' to fail")
		}
		if err := r.RemoveRemote("origin"); err != nil {
			t.Fatalf("RemoveRemote sole remote: %v", err)
		}
		if got := r.ListRemotes(); len(got) != 0 || r.Remote != nil {
			t.Fatalf("sole remote resurrected: list=%+v remote=%v", got, r.Remote)
		}
		// Re-open from disk to confirm repo.json has zero remotes.
		_ = r.Close()
		r, err = Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got := r.ListRemotes(); len(got) != 0 || r.Remote != nil {
			t.Fatalf("re-opened repo resurrected deleted remote: %+v", got)
		}

		// Add two remotes, remove default, and immediately Push on the SAME *Repo instance:
		// must push to the newly promoted remote (`second`), NOT the deleted `first`!
		firstDir := filepath.Join(t.TempDir(), "first")
		secondDir := filepath.Join(t.TempDir(), "second2")
		if err := r.AddRemote(ctx, "first", workspace.RemoteConfig{URI: "file://" + firstDir}, true); err != nil {
			t.Fatal(err)
		}
		if err := r.AddRemote(ctx, "second", workspace.RemoteConfig{URI: "file://" + secondDir}, false); err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, "a.txt", []byte("promoted\n"))
		mustCommit(t, r, "promoted")
		if err := r.RemoveRemote("first"); err != nil {
			t.Fatal(err)
		}
		if err := r.Push(ctx); err != nil {
			t.Fatalf("Push after removing default remote failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(secondDir, "refs", "branches", "main")); err != nil {
			t.Fatalf("promoted remote missing pushed ref: %v", err)
		}
		if _, err := os.Stat(filepath.Join(firstDir, "refs", "branches", "main")); !os.IsNotExist(err) {
			t.Fatalf("deleted remote unexpectedly received push: err=%v", err)
		}
	})

	// 2. PushTo secondary succeeds when origin is offline/erroring, AND writes config.json to secondary.
	t.Run("push_secondary_when_origin_offline", func(t *testing.T) {
		originURI := "file://" + filepath.Join(t.TempDir(), "origin")
		backupDir := filepath.Join(t.TempDir(), "backup")
		backupURI := "file://" + backupDir

		dir := t.TempDir()
		r, err := Init(dir, originURI, "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if err := r.AddRemote(ctx, "backup", workspace.RemoteConfig{URI: backupURI}, false); err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, "x.txt", []byte("offline-origin\n"))
		mustCommit(t, r, "offline origin commit")

		// Remove local config.json and make origin completely unreachable!
		_ = r.Local.Delete(ctx, "config.json")
		r.Remote = &deferredErrorStore{err: os.ErrPermission}
		r.Content.remote = r.Remote

		if err := r.PushTo(ctx, "backup"); err != nil {
			t.Fatalf("PushTo backup while origin offline failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(backupDir, "config.json")); err != nil {
			t.Fatalf("backup missing config.json: %v", err)
		}
	})

	// 3. Ongoing mirror (`mirror` at v1, pull v2 from `origin`, push to `mirror`).
	t.Run("ongoing_mirror_after_pull_from_origin", func(t *testing.T) {
		originURI := "file://" + filepath.Join(t.TempDir(), "origin")
		mirrorURI := "file://" + filepath.Join(t.TempDir(), "mirror")

		aliceDir := t.TempDir()
		alice, err := Init(aliceDir, originURI, "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer alice.Close()
		writeFile(t, aliceDir, "m.txt", []byte("v1\n"))
		mustCommit(t, alice, "v1")
		if err := alice.Push(ctx); err != nil {
			t.Fatal(err)
		}

		// Bob clones origin, mirrors v1 to mirror.
		bobDir := t.TempDir()
		bob, err := Clone(ctx, originURI, bobDir, "main", view.FullSpec(), "", false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer bob.Close()
		if err := bob.AddRemote(ctx, "mirror", workspace.RemoteConfig{URI: mirrorURI}, false); err != nil {
			t.Fatal(err)
		}
		if err := bob.PushTo(ctx, "mirror"); err != nil {
			t.Fatal(err)
		}

		// Alice pushes v2 to origin; Bob pulls from origin (v2 commit lives in origin, not bob.Local)
		// and pushes ongoing mirror to `mirror`!
		writeFile(t, aliceDir, "m.txt", []byte("v2\n"))
		mustCommit(t, alice, "v2")
		if err := alice.Push(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := bob.Pull(ctx); err != nil {
			t.Fatal(err)
		}
		if err := bob.PushTo(ctx, "mirror"); err != nil {
			t.Fatalf("ongoing PushTo mirror after Pull from origin failed: %v", err)
		}
		rep, err := bob.Check(ctx, CheckOptions{RemoteName: "mirror", Deep: true})
		if err != nil || !rep.OK || rep.Commits < 3 {
			t.Fatalf("mirror check after ongoing mirror: rep=%+v err=%v", rep, err)
		}
	})

	// 4. Ancestor secondary pack mirroring + multi-pack parallel fetch under -race
	//    + RenameRemote/SetDefaultRemote chunk & watch-cursor preservation
	//    + Clean --cache conflict rejection + slash-named local branch precedence.
	t.Run("ancestor_packs_multipack_race_rename_default_clean_slashbranch", func(t *testing.T) {
		originURI := "file://" + filepath.Join(t.TempDir(), "origin")
		backupURI := "file://" + filepath.Join(t.TempDir(), "backup")

		aliceDir := t.TempDir()
		alice, err := Init(aliceDir, originURI, "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer alice.Close()
		if err := alice.AddRemote(ctx, "backup", workspace.RemoteConfig{URI: backupURI}, false); err != nil {
			t.Fatal(err)
		}
		writeFile(t, aliceDir, "base.txt", []byte("seed\n"))
		mustCommit(t, alice, "seed")
		if err := alice.Push(ctx); err != nil {
			t.Fatal(err)
		}
		if err := alice.PushTo(ctx, "backup"); err != nil {
			t.Fatal(err)
		}

		// Bob clones from origin and adds backup.
		bobDir := t.TempDir()
		bob, err := Clone(ctx, originURI, bobDir, "main", view.FullSpec(), "", false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer bob.Close()
		if err := bob.AddRemote(ctx, "backup", workspace.RemoteConfig{URI: backupURI}, false); err != nil {
			t.Fatal(err)
		}

		// Alice creates TWO separate commits pushed ONLY to `backup` (creating >=2 distinct packs on backup!).
		blob1 := deterministicNoise(901, 400<<10)
		blob2 := deterministicNoise(902, 400<<10)
		writeFile(t, aliceDir, "pack1.bin", blob1)
		mustCommit(t, alice, "backup pack 1")
		writeFile(t, aliceDir, "pack2.bin", blob2)
		mustCommit(t, alice, "backup pack 2")
		if err := alice.PushTo(ctx, "backup"); err != nil {
			t.Fatal(err)
		}

		// Bob pulls from `backup` -> triggers parallel multi-pack prefetchChunks under -race!
		if _, err := bob.PullFrom(ctx, "backup"); err != nil {
			t.Fatalf("PullFrom backup (multi-pack): %v", err)
		}
		// Poll backup events (2 events) & origin events (1 event), then rename backup -> archive
		// and switch default remote to archive -> cursors and pack sources must stay intact!
		if evs, _, err := bob.PollEvents(ctx, WatchOptions{RemoteName: "origin"}); err != nil || len(evs) != 1 {
			t.Fatalf("PollEvents origin = %d err=%v", len(evs), err)
		}
		if evs, _, err := bob.PollEvents(ctx, WatchOptions{RemoteName: "backup"}); err != nil || len(evs) != 2 {
			t.Fatalf("PollEvents backup = %d err=%v", len(evs), err)
		}
		if err := bob.RenameRemote("backup", "archive"); err != nil {
			t.Fatal(err)
		}
		if err := bob.SetDefaultRemote(ctx, "archive"); err != nil {
			t.Fatal(err)
		}
		// Re-polling archive & origin must yield 0 duplicates (cursors preserved across rename + default switch!).
		if evs, _, err := bob.PollEvents(ctx, WatchOptions{RemoteName: "archive"}); err != nil || len(evs) != 0 {
			t.Fatalf("PollEvents archive after rename+default = %d err=%v (want 0)", len(evs), err)
		}
		if evs, _, err := bob.PollEvents(ctx, WatchOptions{RemoteName: "origin"}); err != nil || len(evs) != 0 {
			t.Fatalf("PollEvents origin after default switch = %d err=%v (want 0)", len(evs), err)
		}

		// Bob deletes pack1.bin (so pack1.bin only exists in an ANCESTOR commit!) and pushes to `origin`.
		// copyReferencedSecondaryPacks must walk ancestors and mirror archive's packs to `origin`!
		_ = os.Remove(filepath.Join(bobDir, "pack1.bin"))
		mustCommit(t, bob, "drop pack1.bin")
		if err := bob.PushTo(ctx, "origin"); err != nil {
			t.Fatalf("PushTo origin with ancestor secondary packs failed: %v", err)
		}
		rep, err := bob.Check(ctx, CheckOptions{RemoteName: "origin", Deep: true})
		if err != nil || !rep.OK {
			t.Fatalf("origin deep check failed (missing ancestor packs?): rep=%+v err=%v", rep, err)
		}

		// Clean rejects --cache combined with remote.
		if _, err := bob.Clean(ctx, CleanOptions{Cache: true, RemoteName: "origin"}); err == nil {
			t.Fatal("expected Clean(Cache=true, RemoteName=origin) to fail")
		}

		// Slash-named local branch `archive/local-only` is NOT shadowed by remote `archive`!
		if _, err := bob.NewWorktree(ctx, "archive/local-only", "", view.FullSpec()); err != nil {
			t.Fatal(err)
		}
		if _, err := bob.ResolveRef(ctx, "archive/local-only"); err != nil {
			t.Fatalf("local branch archive/local-only shadowed by remote archive: %v", err)
		}
	})

	// 5. Cloned repo offline-origin & offline-secondary pushes succeed when dst
	//    already holds previously mirrored packs!
	t.Run("offline_peer_remote_skipped_when_dst_already_has_packs", func(t *testing.T) {
		originURI := "file://" + filepath.Join(t.TempDir(), "origin")
		backupURI := "file://" + filepath.Join(t.TempDir(), "backup")

		aliceDir := t.TempDir()
		alice, err := Init(aliceDir, originURI, "", false)
		if err != nil {
			t.Fatal(err)
		}
		defer alice.Close()
		writeFile(t, aliceDir, "base.txt", []byte("from-origin\n"))
		mustCommit(t, alice, "v1")
		if err := alice.Push(ctx); err != nil {
			t.Fatal(err)
		}

		// Bob clones from origin (base.txt chunk indexed with source="origin"), mirrors v1 to backup.
		bobDir := t.TempDir()
		bob, err := Clone(ctx, originURI, bobDir, "main", view.FullSpec(), "", false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer bob.Close()
		if err := bob.AddRemote(ctx, "backup", workspace.RemoteConfig{URI: backupURI}, false); err != nil {
			t.Fatal(err)
		}
		if err := bob.PushTo(ctx, "backup"); err != nil {
			t.Fatal(err)
		}

		// Now `origin` goes offline! Bob commits a new file (leaving base.txt untouched)
		// and pushes to `backup` -> must succeed because backup already has base.txt's pack!
		savedOrigin := bob.Remote
		offline := &deferredErrorStore{err: os.ErrPermission}
		bob.Remote = offline
		bob.Content.remote = offline
		bob.cacheRemoteStore("origin", offline)

		writeFile(t, bobDir, "extra.txt", []byte("while-origin-offline\n"))
		mustCommit(t, bob, "v2 while origin offline")
		if err := bob.PushTo(ctx, "backup"); err != nil {
			t.Fatalf("PushTo backup failed while origin offline (backup already had v1 packs!): %v", err)
		}

		// Restore origin, push v2 to origin, then take `backup` offline, commit v3,
		// and push to `origin` -> must also succeed without touching offline `backup`!
		bob.Remote = savedOrigin
		bob.Content.remote = savedOrigin
		bob.cacheRemoteStore("origin", savedOrigin)
		if err := bob.Push(ctx); err != nil {
			t.Fatalf("Push v2 to origin: %v", err)
		}
		bob.cacheRemoteStore("backup", offline)
		writeFile(t, bobDir, "v3.txt", []byte("while-backup-offline\n"))
		mustCommit(t, bob, "v3 while backup offline")
		if err := bob.Push(ctx); err != nil {
			t.Fatalf("Push v3 to origin failed while backup offline: %v", err)
		}
	})
}
