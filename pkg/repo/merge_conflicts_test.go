package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
)

// TestMergeAllConflictQuadrants exercises every 3-way conflict shape:
//   - modify / delete (both directions)
//   - add / add with different content (conflict) vs identical content (clean)
//   - delete / delete (clean)
//   - file / symlink type conflict
//   - partial --resolve with restore --from, synthesized resolution, last-resolve
//     auto-commit, and a subsequent clean merge recording a second merge parent.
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
	mustCommit(t, r, "base")

	// Branch A (exp-a)
	expADir, err := r.NewWorktree(ctx, "exp-a", "", view.FullSpec())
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
	expACommit := mustCommit(t, expA, "exp-a changes")

	// Branch B (exp-b) for 3-parent multi-merge test.
	expBDir, err := r.NewWorktree(ctx, "exp-b", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	expB, err := Open(expBDir)
	if err != nil {
		t.Fatal(err)
	}
	defer expB.Close()
	writeFile(t, expBDir, "only_b.py", []byte("incoming from b\n"))
	expBCommit := mustCommit(t, expB, "exp-b changes")

	// Main changes:
	writeFile(t, dir, "mod_del.py", []byte("ours-modified\n"))      // ours modifies, theirs deletes
	_ = os.Remove(filepath.Join(dir, "del_mod.py"))                 // ours deletes, theirs modifies
	_ = os.Remove(filepath.Join(dir, "both_del.py"))                // both delete
	writeFile(t, dir, "add_diff.py", []byte("ours-add\n"))          // add/add different
	writeFile(t, dir, "add_same.py", []byte("identical-new\n"))     // add/add identical
	writeFile(t, dir, "kind_flip.txt", []byte("ours-regular-v2\n")) // ours regular, theirs symlink
	mainCommit := mustCommit(t, r, "main changes")

	rep, err := r.Merge(ctx, MergeOptions{Ref: "exp-a"})
	if err != nil {
		t.Fatalf("merge exp-a: %v", err)
	}
	if !rep.Pending || rep.Committed {
		t.Fatalf("expected pending conflicted merge: %+v", rep)
	}

	// Only `only_a.py` should be incoming; identical add_same.py and both_del.py must NOT conflict.
	if len(rep.Incoming) != 1 || rep.Incoming[0].Path != "only_a.py" || !rep.Incoming[0].Applied {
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
	if conflictMap["mod_del.py"].BaseFile == "" || conflictMap["mod_del.py"].TheirsFile != "" {
		t.Fatalf("mod_del files = %+v", conflictMap["mod_del.py"])
	}
	if conflictMap["del_mod.py"].OursStatus != "deleted" || conflictMap["del_mod.py"].TheirsStatus != "modified" {
		t.Fatalf("del_mod statuses = %+v", conflictMap["del_mod.py"])
	}
	if conflictMap["add_diff.py"].BaseFile != "" || conflictMap["add_diff.py"].TheirsFile == "" {
		t.Fatalf("add_diff files = %+v", conflictMap["add_diff.py"])
	}
	if _, statErr := os.Stat(filepath.Join(dir, "only_a.py")); statErr != nil {
		t.Fatalf("clean incoming only_a.py was not applied: %v", statErr)
	}

	// Pull theirs for two conflict paths with restore --from, then accept disk
	// bytes with --resolve; the merge stays pending with two conflicts left.
	if n, err := r.Restore(ctx, "exp-a", []string{"del_mod.py", "kind_flip.txt"}); err != nil || n != 2 {
		t.Fatalf("restore --from exp-a: n=%d err=%v", n, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "del_mod.py")); err != nil || string(got) != "theirs-modified\n" {
		t.Fatalf("del_mod.py after restore = %q err=%v", got, err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "kind_flip.txt")); err != nil || target != "target-a" {
		t.Fatalf("kind_flip.txt after restore = %q err=%v", target, err)
	}
	partial, err := r.ResolveMerge(ctx, []string{"del_mod.py", "kind_flip.txt"})
	if err != nil {
		t.Fatalf("partial resolve: %v", err)
	}
	if partial.Committed || len(partial.Remaining) != 2 {
		t.Fatalf("partial resolve should leave 2 conflicts: %+v", partial)
	}

	// Synthesize add_diff.py and accept mod_del.py as ours without editing it.
	writeFile(t, dir, "add_diff.py", []byte("synthesized-both\n"))
	if _, err := r.ResolveMerge(ctx, []string{"add_diff.py"}); err != nil {
		t.Fatal(err)
	}
	final, err := r.ResolveMerge(ctx, []string{"mod_del.py"})
	if err != nil {
		t.Fatalf("final resolve: %v", err)
	}
	if !final.Committed || final.Commit == "" || len(final.Remaining) != 0 {
		t.Fatalf("last resolution should auto-commit: %+v", final)
	}
	mergedCommit := final.Commit
	commitObj, err := manifest.ReadCommit(ctx, r.Content, mergedCommit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != mainCommit || commitObj.Parents[1] != expACommit {
		t.Fatalf("merge parents = %v, want [%s %s]", commitObj.Parents, mainCommit, expACommit)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "mod_del.py")); err != nil || string(got) != "ours-modified\n" {
		t.Fatalf("mod_del.py kept as ours = %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "only_a.py")); err != nil || string(got) != "incoming from a\n" {
		t.Fatalf("only_a.py = %q err=%v", got, err)
	}

	// A subsequent merge of exp-b is clean and auto-commits with parents
	// [mergedCommit, expBCommit].
	repB, err := r.Merge(ctx, MergeOptions{Ref: "exp-b"})
	if err != nil {
		t.Fatalf("merge exp-b: %v", err)
	}
	if !repB.Committed || repB.Pending || len(repB.Conflicts) != 0 {
		t.Fatalf("exp-b merge should be clean and auto-commit: %+v", repB)
	}
	commitObj, err = manifest.ReadCommit(ctx, r.Content, repB.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(commitObj.Parents) != 2 || commitObj.Parents[0] != mergedCommit || commitObj.Parents[1] != expBCommit {
		t.Fatalf("exp-b merge parents = %v, want [%s %s]", commitObj.Parents, mergedCommit, expBCommit)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "only_b.py")); err != nil || string(got) != "incoming from b\n" {
		t.Fatalf("only_b.py = %q err=%v", got, err)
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
			mustCommit(t, alice, "seed")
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
			mustCommit(t, alice, "alice tunes lr")
			if err := alice.Push(ctx); err != nil {
				t.Fatalf("alice push: %v", err)
			}

			if encrypted {
				isolateKeyEnv(t, bobPrivPath)
			}
			writeFile(t, bobDir, "src/train.py", []byte("lr = 1e-3\nepochs = 25\n"))
			writeFile(t, bobDir, "src/bob_only.py", []byte("bob = 1\n"))
			bobLocalCommit := mustCommit(t, bob, "bob increases epochs")

			// Bob's push AND pull must both fail cleanly without clobbering Bob's local ref.
			if err := bob.Push(ctx); err == nil {
				t.Fatal("bob push must be rejected after alice pushed")
			}
			if _, err := bob.Pull(ctx); err == nil || !strings.Contains(err.Error(), "merge remote/main") {
				t.Fatalf("bob pull should suggest merge remote/main, got %v", err)
			}
			if bob.Info.Head != bobLocalCommit {
				t.Fatal("failed pull mutated bob's local HEAD")
			}

			// Bob runs `merge remote/main`: alice_only.py lands, src/train.py conflicts cleanly!
			rep, err := bob.Merge(ctx, MergeOptions{Ref: "remote/main"})
			if err != nil {
				t.Fatalf("bob merge remote/main: %v", err)
			}
			if !rep.Pending || len(rep.Incoming) != 1 || rep.Incoming[0].Path != "src/alice_only.py" {
				t.Fatalf("unexpected merge report: %+v", rep)
			}
			if len(rep.Conflicts) != 1 || rep.Conflicts[0].Path != "src/train.py" {
				t.Fatalf("unexpected conflicts: %+v", rep.Conflicts)
			}
			if bob.Info.Head != bobLocalCommit || bob.Info.PendingMerge == nil {
				t.Fatalf("conflicted merge must stay pending without moving HEAD")
			}
			// Verify clean base and theirs copies (no conflict markers!).
			theirsCopy, err := os.ReadFile(rep.Conflicts[0].TheirsFile)
			if err != nil || string(theirsCopy) != "lr = 3e-4\nepochs = 10\n" {
				t.Fatalf("theirs copy = %q err=%v", theirsCopy, err)
			}

			// Bob synthesizes both changes into a new src/train.py, accepts it,
			// and the merge auto-commits; then he pushes!
			writeFile(t, bobDir, "src/train.py", []byte("lr = 3e-4\nepochs = 25\n"))
			resRep, err := bob.ResolveMerge(ctx, []string{"src/train.py"})
			if err != nil {
				t.Fatalf("bob resolve src/train.py: %v", err)
			}
			if !resRep.Committed || resRep.Commit == "" || bob.Info.Head != resRep.Commit {
				t.Fatalf("resolve should auto-commit merge: %+v head=%s", resRep, bob.Info.Head)
			}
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
