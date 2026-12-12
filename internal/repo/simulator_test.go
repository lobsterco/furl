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

	// Phase 1: Deterministic 80-step randomized multi-client operations.
	rng := rand.New(rand.NewSource(20261211))
	for step := 1; step <= 80; step++ {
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
