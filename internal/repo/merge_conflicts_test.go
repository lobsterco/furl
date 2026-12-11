package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/storetest"
	"github.com/lobsterco/furl/internal/view"
)

// TestMergeAllConflictQuadrants exercises every 3-way conflict shape:
// - modify / delete (both directions)
// - add / add with different content (conflict) vs identical content (clean)
// - delete / delete (clean)
// - file / symlink type conflict
// - selective path take (`merge exp-1 <path>`) and 3-parent multi-merge + selective --clear
func TestMergeAllConflictQuadrants(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "mod_del.py", []byte("base\n"))
	writeFile(t, dir, "del_mod.py", []byte("base\n"))
	writeFile(t, dir, "both_del.py", []byte("base\n"))
	writeFile(t, dir, "kind_flip.txt", []byte("regular-base\n"))
	mustSnap(t, r, "base")

	// Branch A (exp-a)
	expADir, err := r.Fork(ctx, "exp-a", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	expA, err := Open(expADir)
	if err != nil {
		t.Fatal(err)
	}
	defer expA.Close()
	_ = os.Remove(filepath.Join(expADir, "mod_del.py"))              // theirs deletes
	writeFile(t, expADir, "del_mod.py", []byte("theirs-modified\n")) // theirs modifies
	_ = os.Remove(filepath.Join(expADir, "both_del.py"))             // both delete (clean!)
	writeFile(t, expADir, "add_diff.py", []byte("theirs-add\n"))     // add/add different (conflict)
	writeFile(t, expADir, "add_same.py", []byte("identical-new\n"))  // add/add identical (clean!)
	_ = os.Remove(filepath.Join(expADir, "kind_flip.txt"))           // theirs turns into symlink
	if err := os.Symlink("target-a", filepath.Join(expADir, "kind_flip.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, expADir, "only_a.py", []byte("incoming from a\n"))
	expASnap := mustSnap(t, expA, "exp-a changes")

	// Branch B (exp-b) for 3-parent multi-merge test.
	expBDir, err := r.Fork(ctx, "exp-b", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	expB, err := Open(expBDir)
	if err != nil {
		t.Fatal(err)
	}
	defer expB.Close()
	writeFile(t, expBDir, "only_b.py", []byte("incoming from b\n"))
	expBSnap := mustSnap(t, expB, "exp-b changes")

	// Main changes:
	writeFile(t, dir, "mod_del.py", []byte("ours-modified\n"))      // ours modifies, theirs deletes
	_ = os.Remove(filepath.Join(dir, "del_mod.py"))                 // ours deletes, theirs modifies
	_ = os.Remove(filepath.Join(dir, "both_del.py"))                // both delete
	writeFile(t, dir, "add_diff.py", []byte("ours-add\n"))          // add/add different
	writeFile(t, dir, "add_same.py", []byte("identical-new\n"))     // add/add identical
	writeFile(t, dir, "kind_flip.txt", []byte("ours-regular-v2\n")) // ours regular, theirs symlink
	mainSnap := mustSnap(t, r, "main changes")

	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp-a", Incoming: true})
	if err != nil {
		t.Fatalf("merge exp-a: %v", err)
	}

	// Only `only_a.py` should be incoming; identical add_same.py and both_del.py must NOT conflict.
	if len(rep.Incoming) != 1 || rep.Incoming[0].Path != "only_a.py" {
		t.Fatalf("unexpected incoming: %+v", rep.Incoming)
	}
	conflictMap := map[string]MergeConflict{}
	for _, c := range rep.Conflicts {
		conflictMap[c.Path] = c
	}
	wantConflicts := []string{"add_diff.py", "del_mod.py", "kind_flip.txt", "mod_del.py"}
	if len(conflictMap) != len(wantConflicts) {
		t.Fatalf("conflicts = %+v, want %v", conflictMap, wantConflicts)
	}
	for _, p := range wantConflicts {
		if _, ok := conflictMap[p]; !ok {
			t.Fatalf("missing expected conflict %q", p)
		}
	}
	if conflictMap["mod_del.py"].OursStatus != "modified" || conflictMap["mod_del.py"].TheirsStatus != "deleted" {
		t.Fatalf("mod_del statuses = %+v", conflictMap["mod_del.py"])
	}
	if conflictMap["del_mod.py"].OursStatus != "deleted" || conflictMap["del_mod.py"].TheirsStatus != "modified" {
		t.Fatalf("del_mod statuses = %+v", conflictMap["del_mod.py"])
	}

	// Selectively take theirs for `del_mod.py` and `kind_flip.txt`, synthesize `add_diff.py`.
	if _, err := r.Merge(ctx, MergeOptions{Ref: "exp-a", Paths: []string{"del_mod.py", "kind_flip.txt"}}); err != nil {
		t.Fatalf("selective take: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "del_mod.py")); err != nil || string(got) != "theirs-modified\n" {
		t.Fatalf("del_mod.py after take = %q err=%v", got, err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "kind_flip.txt")); err != nil || target != "target-a" {
		t.Fatalf("kind_flip.txt after take = %q err=%v", target, err)
	}
	writeFile(t, dir, "add_diff.py", []byte("synthesized-both\n"))

	// Also merge exp-b, verify both exp-a and exp-b are pending, clear exp-b, then re-merge exp-b!
	if _, err := r.Merge(ctx, MergeOptions{Ref: "exp-b", Incoming: true}); err != nil {
		t.Fatal(err)
	}
	if len(r.Info.Merging) != 2 {
		t.Fatalf("expected 2 pending merges, got %+v", r.Info.Merging)
	}
	if n, err := r.ClearMerge("exp-b"); err != nil || n != 1 || len(r.Info.Merging) != 1 || r.Info.Merging[0].Ref != "exp-a" {
		t.Fatalf("selective ClearMerge(exp-b) failed: n=%d remaining=%+v err=%v", n, r.Info.Merging, err)
	}
	if _, err := r.Merge(ctx, MergeOptions{Ref: "exp-b", Incoming: true}); err != nil {
		t.Fatal(err)
	}

	// Single commit records ALL THREE parents: [main, exp-a, exp-b]!
	mergedSnap := mustSnap(t, r, "combine exp-a and exp-b")
	snapObj, err := manifest.ReadSnapshot(ctx, r.Content, mergedSnap)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapObj.Parents) != 3 || snapObj.Parents[0] != mainSnap || snapObj.Parents[1] != expASnap || snapObj.Parents[2] != expBSnap {
		t.Fatalf("3-parent commit parents = %v, want [%s %s %s]", snapObj.Parents, mainSnap, expASnap, expBSnap)
	}
}

// TestTwoUserRemoteSameFileConflictPingPong tests full two-user collaboration
// over a real remote (RustFS or GCS/S3/R2) — both unencrypted AND encrypted —
// when Alice and Bob repeatedly modify the SAME file concurrently, hit push
// rejection, reconcile with `merge remote/main`, push, and fast-forward pull.
func TestTwoUserRemoteSameFileConflictPingPong(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "plaintext"
		if encrypted {
			name = "encrypted_age_and_ssh"
		}
		t.Run(name, func(t *testing.T) {
			p := storetest.Acquire(t)
			ctx := context.Background()
			raw := storetest.Open(t, ctx, p)
			storetest.Cleanup(t, raw)

			var aliceKey, bobPrivPath string
			var initOpts = InitOptions{
				RemoteURI: p.URI,
				Endpoint:  p.Endpoint,
				PathStyle: p.PathStyle,
			}
			if encrypted {
				keyDir := t.TempDir()
				aliceKey = filepath.Join(keyDir, "alice.age")
				alicePub, err := furlcrypto.GenerateAgeKeyFile(aliceKey)
				if err != nil {
					t.Fatal(err)
				}
				bobPubPath, bobPriv := generateTestSSHKeyPair(t, keyDir)
				bobPrivPath = bobPriv
				isolateKeyEnv(t, aliceKey)
				initOpts.Encrypt = true
				initOpts.Recipients = []string{alicePub, bobPubPath}
			}

			// Alice seeds the repo and pushes.
			aliceDir := t.TempDir()
			alice, err := InitWithOptions(aliceDir, initOpts)
			if err != nil {
				t.Fatalf("alice init: %v", err)
			}
			defer alice.Close()
			writeFile(t, aliceDir, "src/train.py", []byte("lr = 1e-3\nepochs = 10\n"))
			mustSnap(t, alice, "seed")
			if err := alice.Push(ctx); err != nil {
				t.Fatal(err)
			}

			// Bob clones.
			if encrypted {
				isolateKeyEnv(t, bobPrivPath)
			}
			bobDir := t.TempDir()
			bob, err := Clone(ctx, p.URI, bobDir, "main", view.FullSpec(), p.Endpoint, p.PathStyle, true)
			if err != nil {
				t.Fatalf("bob clone: %v", err)
			}
			defer bob.Close()

			// Round 1: Both Alice and Bob edit src/train.py differently!
			if encrypted {
				isolateKeyEnv(t, aliceKey)
			}
			writeFile(t, aliceDir, "src/train.py", []byte("lr = 3e-4\nepochs = 10\n"))
			writeFile(t, aliceDir, "src/alice_only.py", []byte("alice = 1\n"))
			mustSnap(t, alice, "alice tunes lr")
			if err := alice.Push(ctx); err != nil {
				t.Fatalf("alice push: %v", err)
			}

			if encrypted {
				isolateKeyEnv(t, bobPrivPath)
			}
			writeFile(t, bobDir, "src/train.py", []byte("lr = 1e-3\nepochs = 25\n"))
			writeFile(t, bobDir, "src/bob_only.py", []byte("bob = 1\n"))
			bobLocalSnap := mustSnap(t, bob, "bob increases epochs")

			// Bob's push AND pull must both fail cleanly without clobbering Bob's local ref.
			if err := bob.Push(ctx); err == nil {
				t.Fatal("bob push must be rejected after alice pushed")
			}
			if _, err := bob.Pull(ctx); err == nil || !strings.Contains(err.Error(), "merge remote/main") {
				t.Fatalf("bob pull should suggest merge remote/main, got %v", err)
			}
			if bob.Info.Head != bobLocalSnap {
				t.Fatal("failed pull mutated bob's local HEAD")
			}

			// Bob runs `merge remote/main --incoming`: alice_only.py lands, src/train.py conflicts cleanly!
			rep, err := bob.Merge(ctx, MergeOptions{Ref: "remote/main", Incoming: true})
			if err != nil {
				t.Fatalf("bob merge remote/main: %v", err)
			}
			if len(rep.Incoming) != 1 || rep.Incoming[0].Path != "src/alice_only.py" {
				t.Fatalf("unexpected incoming: %+v", rep.Incoming)
			}
			if len(rep.Conflicts) != 1 || rep.Conflicts[0].Path != "src/train.py" {
				t.Fatalf("unexpected conflicts: %+v", rep.Conflicts)
			}
			// Verify clean base and theirs copies (no conflict markers!).
			theirsCopy, err := os.ReadFile(rep.Conflicts[0].TheirsFile)
			if err != nil || string(theirsCopy) != "lr = 3e-4\nepochs = 10\n" {
				t.Fatalf("theirs copy = %q err=%v", theirsCopy, err)
			}

			// Bob synthesizes both changes into a new src/train.py, commits, and pushes!
			writeFile(t, bobDir, "src/train.py", []byte("lr = 3e-4\nepochs = 25\n"))
			mustSnap(t, bob, "combine alice lr + bob epochs")
			if err := bob.Push(ctx); err != nil {
				t.Fatalf("bob push after reconcile: %v", err)
			}

			// Alice fast-forward pulls and sees BOTH changes + bob_only.py!
			if encrypted {
				isolateKeyEnv(t, aliceKey)
			}
			if _, err := alice.Pull(ctx); err != nil {
				t.Fatalf("alice pull after bob reconcile: %v", err)
			}
			gotTrain, _ := os.ReadFile(filepath.Join(aliceDir, "src/train.py"))
			if string(gotTrain) != "lr = 3e-4\nepochs = 25\n" {
				t.Fatalf("alice src/train.py = %q", gotTrain)
			}
			if _, err := os.Stat(filepath.Join(aliceDir, "src/bob_only.py")); err != nil {
				t.Fatalf("alice missing src/bob_only.py: %v", err)
			}

			// Remote deep integrity check passes on the full reconciled history!
			chk, err := alice.Check(ctx, CheckOptions{Remote: true, Deep: true})
			if err != nil || !chk.OK {
				t.Fatalf("final deep remote check failed: %+v err=%v", chk, err)
			}
		})
	}
}
