package repo

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	furlcrypto "github.com/lobsterco/furl/internal/crypto"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/storetest"
	"github.com/lobsterco/furl/internal/view"
)

// TestMultiClientRandomizedSimulator is a deterministic property-based
// multi-client simulator ("Jepsen-lite") exercising 5 independent workstations
// (mixed full & sparse views) against one shared remote (RustFS or
// FURL_TEST_STORE_URI).
//
// Invariants checked after every remote advance and at the end:
//  1. Ref monotonicity / linearizability: remote/main NEVER rewinds or drops
//     an already-pushed ancestor snapshot.
//  2. Sparse-snapshot safety: unmaterialized files (e.g. weights/pinned.safetensors)
//     are NEVER accidentally deleted when sparse clients commit, merge, or push.
//  3. Concurrent convergence: after a parallel push race across all 5 clients,
//     reconciling via `merge remote/main --incoming` preserves every client's
//     unique artifact and passes `Check(Remote: true, Deep: true)`.
func TestMultiClientRandomizedSimulator(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	// Seed the repository with a default sparse view (src/**) and a pinned remote weight file.
	seedDir := t.TempDir()
	seedRepo, err := Init(seedDir, p.URI, p.Endpoint, p.PathStyle)
	if err != nil {
		t.Fatal(err)
	}
	defer seedRepo.Close()

	pinnedWeights := buildBigSafetensors(4242, 256<<10, false)
	writeFile(t, seedDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, seedDir, "src/shared.txt", []byte("v0\n"))
	writeFile(t, seedDir, "weights/pinned.safetensors", pinnedWeights)
	seedSnap := mustSnap(t, seedRepo, "seed")
	if err := seedRepo.Push(ctx); err != nil {
		t.Fatal(err)
	}

	type client struct {
		name   string
		dir    string
		r      *Repo
		sparse bool
	}

	clients := make([]*client, 5)
	for i := 0; i < 5; i++ {
		dir := t.TempDir()
		sparse := i%2 == 1 // clients 1 & 3 use default sparse view (src/** only)
		spec := view.FullSpec()
		if sparse {
			spec = view.ViewSpec{} // honor .furl/views/default.view
		}
		r, err := Clone(ctx, p.URI, dir, "main", spec, p.Endpoint, p.PathStyle, false)
		if err != nil {
			t.Fatalf("clone client %d: %v", i, err)
		}
		defer r.Close()
		clients[i] = &client{
			name:   fmt.Sprintf("c%d", i),
			dir:    dir,
			r:      r,
			sparse: sparse,
		}
	}

	lastRemoteSnap := seedSnap
	verifyRemoteInvariants := func(step string) {
		t.Helper()
		ref, _, err := manifest.ReadRef(ctx, seedRepo.Remote, "main")
		if err != nil {
			t.Fatalf("[%s] ReadRef remote/main: %v", step, err)
		}
		if ref.Snapshot != lastRemoteSnap {
			if err := seedRepo.SyncIndexes(ctx); err != nil {
				t.Fatalf("[%s] SyncIndexes: %v", step, err)
			}
			// Invariant 1: Linearizability / ancestry monotonicity (no lost pushed commits!).
			ok, err := manifest.IsAncestorSealed(ctx, seedRepo.Content, lastRemoteSnap, ref.Snapshot, seedRepo.Cipher)
			if err != nil {
				t.Fatalf("[%s] IsAncestor(%s, %s): %v", step, lastRemoteSnap, ref.Snapshot, err)
			}
			if !ok {
				t.Fatalf("[%s] INVARIANT VIOLATION: remote/main rewound or lost commit %s -> %s", step, lastRemoteSnap, ref.Snapshot)
			}
			// Invariant 2: Sparse safety — weights/pinned.safetensors MUST still exist with identical hash!
			m, err := seedRepo.manifestForRef(ctx, ref.Snapshot)
			if err != nil {
				t.Fatalf("[%s] manifestForRef: %v", step, err)
			}
			entries, err := manifest.EntriesSealed(ctx, seedRepo.Content, m, seedRepo.Cipher)
			if err != nil {
				t.Fatalf("[%s] EntriesSealed: %v", step, err)
			}
			foundPinned := false
			for _, e := range entries {
				if e.Path == "weights/pinned.safetensors" && e.Size == int64(len(pinnedWeights)) {
					foundPinned = true
				}
			}
			if !foundPinned {
				t.Fatalf("[%s] INVARIANT VIOLATION: weights/pinned.safetensors disappeared from remote/main!", step)
			}
			lastRemoteSnap = ref.Snapshot
		}
	}

	// Phase 1: Deterministic randomized multi-client operations (80 steps on
	// local/RustFS; 25 steps over real WAN cloud providers to stay crisp in
	// live R2/GCS/S3 runs, overridable via FURL_SIM_STEPS).
	steps := 80
	if p.Kind != "file" && !strings.Contains(p.Endpoint, "127.0.0.1") && !strings.Contains(p.Endpoint, "localhost") {
		steps = 25
	}
	if rawSteps := strings.TrimSpace(os.Getenv("FURL_SIM_STEPS")); rawSteps != "" {
		if n, serr := fmt.Sscanf(rawSteps, "%d", &steps); serr != nil || n != 1 || steps <= 0 {
			steps = 25
		}
	}
	rng := rand.New(rand.NewSource(20261211))
	for step := 1; step <= steps; step++ {
		c := clients[rng.Intn(len(clients))]
		op := rng.Intn(7)
		label := fmt.Sprintf("step=%d client=%s op=%d", step, c.name, op)

		switch op {
		case 0, 1: // Edit client-owned file + commit
			writeFile(t, c.dir, fmt.Sprintf("src/%s.txt", c.name), []byte(fmt.Sprintf("%s-step-%d\n", c.name, step)))
			if _, err := c.r.Commit(ctx, fmt.Sprintf("%s edit %d", c.name, step), nil, false); err != nil {
				t.Fatalf("[%s] Commit: %v", label, err)
			}
		case 2: // Push (if diverged, reconcile via merge remote/main --incoming and push!)
			if err := c.r.Push(ctx); err != nil {
				if !strings.Contains(err.Error(), "furl pull") && !strings.Contains(err.Error(), "kept changing") {
					t.Fatalf("[%s] unexpected Push error: %v", label, err)
				}
				if _, merr := c.r.Merge(ctx, MergeOptions{Ref: "remote/main", Incoming: true}); merr != nil {
					t.Fatalf("[%s] Merge remote/main: %v", label, merr)
				}
				if _, cerr := c.r.Commit(ctx, fmt.Sprintf("%s merge %d", c.name, step), nil, false); cerr != nil {
					t.Fatalf("[%s] Commit after merge: %v", label, cerr)
				}
				if perr := c.r.Push(ctx); perr != nil {
					t.Fatalf("[%s] Push after merge: %v", label, perr)
				}
			}
			verifyRemoteInvariants(label)
		case 3: // Pull (if diverged, that's expected & clean — verify local HEAD untouched)
			beforeHead := c.r.Info.Head
			if _, err := c.r.Pull(ctx); err != nil {
				if !strings.Contains(err.Error(), "diverged") {
					t.Fatalf("[%s] unexpected Pull error: %v", label, err)
				}
				if c.r.Info.Head != beforeHead {
					t.Fatalf("[%s] diverged Pull mutated HEAD: %s -> %s", label, beforeHead, c.r.Info.Head)
				}
			}
		case 4: // Temporary dirty edit + Restore back to HEAD
			target := fmt.Sprintf("src/%s-scratch.txt", c.name)
			cleanBody := fmt.Sprintf("clean-%d\n", step)
			writeFile(t, c.dir, target, []byte(cleanBody))
			if _, err := c.r.Commit(ctx, fmt.Sprintf("add scratch %d", step), nil, false); err != nil {
				t.Fatalf("[%s] commit scratch: %v", label, err)
			}
			writeFile(t, c.dir, target, []byte("dirty\n"))
			if _, err := c.r.Restore(ctx, "", []string{target}); err != nil {
				t.Fatalf("[%s] Restore: %v", label, err)
			}
			got, _ := os.ReadFile(filepath.Join(c.dir, target))
			if string(got) != cleanBody {
				t.Fatalf("[%s] Restore left %q, want %q", label, got, cleanBody)
			}
		case 5: // Sparse client toggles fetch/evict on weights/pinned.safetensors
			if c.sparse {
				if _, statErr := os.Stat(filepath.Join(c.dir, "weights/pinned.safetensors")); statErr == nil {
					if _, err := c.r.Evict(ctx, "weights/pinned.safetensors", false); err != nil {
						t.Fatalf("[%s] Evict: %v", label, err)
					}
				} else {
					if _, err := c.r.Fetch(ctx, "weights/pinned.safetensors", false); err != nil {
						t.Fatalf("[%s] Fetch: %v", label, err)
					}
					got, err := os.ReadFile(filepath.Join(c.dir, "weights/pinned.safetensors"))
					if err != nil || !bytes.Equal(got, pinnedWeights) {
						t.Fatalf("[%s] fetched pinned weights mismatch", label)
					}
				}
			}
		case 6: // Status check must always succeed cleanly
			if _, err := c.r.Status(ctx); err != nil {
				t.Fatalf("[%s] Status: %v", label, err)
			}
		}
	}

	// Phase 2: Concurrent push race across all 5 clients simultaneously under -race.
	for i, c := range clients {
		writeFile(t, c.dir, fmt.Sprintf("src/race-%d.txt", i), []byte(fmt.Sprintf("winner-%d\n", i)))
		if _, err := c.r.Commit(ctx, fmt.Sprintf("race commit %d", i), nil, false); err != nil {
			t.Fatalf("race commit %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	pushErrs := make([]error, len(clients))
	for i, c := range clients {
		i, c := i, c
		wg.Add(1)
		go func() {
			defer wg.Done()
			pushErrs[i] = c.r.Push(ctx)
		}()
	}
	wg.Wait()
	verifyRemoteInvariants("post-race")

	// Reconcile any losers via merge remote/main --incoming -> commit -> push.
	for i, c := range clients {
		if pushErrs[i] == nil {
			continue
		}
		if _, err := c.r.Merge(ctx, MergeOptions{Ref: "remote/main", Incoming: true}); err != nil {
			t.Fatalf("reconcile merge client %d: %v", i, err)
		}
		if _, err := c.r.Commit(ctx, fmt.Sprintf("reconcile race %d", i), nil, false); err != nil {
			t.Fatalf("reconcile commit client %d: %v", i, err)
		}
		if err := c.r.Push(ctx); err != nil {
			t.Fatalf("reconcile push client %d: %v", i, err)
		}
		verifyRemoteInvariants(fmt.Sprintf("reconcile-%d", i))
	}

	// Final convergence check: every client's race file + pinned weights exist on remote/main,
	// AND remote deep check is 100% green!
	finalEntries, err := seedRepo.Tree(ctx, "remote/main", "")
	if err != nil {
		t.Fatalf("Tree remote/main: %v", err)
	}
	present := map[string]bool{}
	for _, e := range finalEntries {
		present[e.Path] = true
	}
	if !present["weights/pinned.safetensors"] {
		t.Fatal("final remote/main missing weights/pinned.safetensors")
	}
	for i := range clients {
		want := fmt.Sprintf("src/race-%d.txt", i)
		if !present[want] {
			t.Fatalf("final remote/main missing concurrent client file %s", want)
		}
	}

	checkRep, err := seedRepo.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !checkRep.OK {
		t.Fatalf("final remote deep check failed: rep=%+v err=%v", checkRep, err)
	}
	t.Logf("simulator verified %d snapshots, %d chunks across 5 mixed full/sparse clients with 0 invariant violations", checkRep.Snapshots, checkRep.Chunks)
}

// TestEncryptedMultiClientSimulator runs a 5-client encrypted (`--encrypt`)
// mixed full/sparse concurrent workload with key sharing (`KeyAdd`) and a
// 5-way push race against any `storetest.Acquire` backend (RustFS, R2, GCS, S3),
// verifying zero plaintext leaks in the remote bucket and 100% deep integrity.
func TestEncryptedMultiClientSimulator(t *testing.T) {
	p := storetest.Acquire(t)
	ctx := context.Background()
	raw := storetest.Open(t, ctx, p)
	storetest.Cleanup(t, raw)

	keyFile := filepath.Join(t.TempDir(), "team-key.txt")
	pub1, err := furlcrypto.GenerateAgeKeyFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	keyFile2 := filepath.Join(t.TempDir(), "teammate-key.txt")
	pub2, err := furlcrypto.GenerateAgeKeyFile(keyFile2)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FURL_KEY_FILE", keyFile)

	seedDir := t.TempDir()
	seedRepo, err := InitWithOptions(seedDir, InitOptions{
		RemoteURI:  p.URI,
		Endpoint:   p.Endpoint,
		PathStyle:  p.PathStyle,
		Encrypt:    true,
		Recipients: []string{pub1},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer seedRepo.Close()

	// Authorize second recipient before pushing.
	if _, err := seedRepo.KeyAdd(ctx, pub2, "teammate"); err != nil {
		t.Fatalf("KeyAdd: %v", err)
	}

	secretMarker := "TOP-SECRET-WEIGHTS-CANARY-99182"
	writeFile(t, seedDir, ".furl/views/default.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, seedDir, "src/config.py", []byte("secret = \""+secretMarker+"\"\n"))
	pinnedWeights := buildBigSafetensors(8080, 256<<10, false)
	writeFile(t, seedDir, "weights/secret.safetensors", pinnedWeights)
	mustSnap(t, seedRepo, "encrypted seed")
	if err := seedRepo.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Spin up 5 encrypted clients (mixed full & sparse).
	type encClient struct {
		dir string
		r   *Repo
	}
	clients := make([]*encClient, 5)
	for i := 0; i < 5; i++ {
		dir := t.TempDir()
		spec := view.FullSpec()
		if i%2 == 1 {
			spec = view.ViewSpec{} // sparse: src/** only
		}
		r, err := Clone(ctx, p.URI, dir, "main", spec, p.Endpoint, p.PathStyle, false)
		if err != nil {
			t.Fatalf("encrypted clone %d: %v", i, err)
		}
		defer r.Close()
		clients[i] = &encClient{dir: dir, r: r}
	}

	// Each client commits a unique file, then all 5 race Push simultaneously under -race.
	for i, c := range clients {
		writeFile(t, c.dir, fmt.Sprintf("src/enc-%d.txt", i), []byte(fmt.Sprintf("confidential-%d\n", i)))
		if _, err := c.r.Commit(ctx, fmt.Sprintf("enc commit %d", i), nil, false); err != nil {
			t.Fatalf("enc commit %d: %v", i, err)
		}
	}
	var wg sync.WaitGroup
	pushErrs := make([]error, len(clients))
	for i, c := range clients {
		i, c := i, c
		wg.Add(1)
		go func() {
			defer wg.Done()
			pushErrs[i] = c.r.Push(ctx)
		}()
	}
	wg.Wait()

	// Reconcile losers via merge remote/main --incoming -> commit -> push.
	for i, c := range clients {
		if pushErrs[i] == nil {
			continue
		}
		if _, err := c.r.Merge(ctx, MergeOptions{Ref: "remote/main", Incoming: true}); err != nil {
			t.Fatalf("enc reconcile merge %d: %v", i, err)
		}
		if _, err := c.r.Commit(ctx, fmt.Sprintf("enc reconcile %d", i), nil, false); err != nil {
			t.Fatalf("enc reconcile commit %d: %v", i, err)
		}
		if err := c.r.Push(ctx); err != nil {
			t.Fatalf("enc reconcile push %d: %v", i, err)
		}
	}

	// Verify every client's file + unmaterialized weights/secret.safetensors survived,
	// AND zero remote pack/manifest objects contain the plaintext secretMarker!
	entries, err := seedRepo.Tree(ctx, "remote/main", "")
	if err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	for _, e := range entries {
		present[e.Path] = true
	}
	if !present["weights/secret.safetensors"] {
		t.Fatal("encrypted remote/main missing weights/secret.safetensors")
	}
	for i := range clients {
		want := fmt.Sprintf("src/enc-%d.txt", i)
		if !present[want] {
			t.Fatalf("encrypted remote/main missing %s", want)
		}
	}

	for _, prefix := range []string{"packs/", "manifests/", "snapshots/"} {
		objs, err := raw.List(ctx, prefix)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			rc, _, err := raw.Get(ctx, o.Key)
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(rc)
			_ = rc.Close()
			if bytes.Contains(buf.Bytes(), []byte(secretMarker)) {
				t.Fatalf("PLAINTEXT LEAK: remote object %s contains %q", o.Key, secretMarker)
			}
		}
	}

	checkRep, err := seedRepo.Check(ctx, CheckOptions{Remote: true, Deep: true})
	if err != nil || !checkRep.OK {
		t.Fatalf("encrypted remote deep check failed: rep=%+v err=%v", checkRep, err)
	}
}
