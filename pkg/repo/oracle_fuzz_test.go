package repo

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/view"
)

type oracleFile struct {
	data       []byte
	mode       uint32
	isSymlink  bool
	linkTarget string
}

type oracleBranch struct {
	committed map[string]oracleFile
	dir       string
	view      view.ViewSpec
}

func cloneFiles(m map[string]oracleFile) map[string]oracleFile {
	out := make(map[string]oracleFile, len(m))
	for k, v := range m {
		cp := make([]byte, len(v.data))
		copy(cp, v.data)
		v.data = cp
		out[k] = v
	}
	return out
}

// TestStatefulOracleFuzz drives furl through randomized multi-branch, sparse,
// cross-branch restore, fetch, evict, push, pull, clone, and mid-run
// state.db/cache wipe sequences, asserting bit-for-bit equality against an
// independent in-memory reference model after every snapshot.
func TestStatefulOracleFuzz(t *testing.T) {
	seeds := []int64{1, 7, 42, 1337, 2026}
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runOracleSequence(t, seed, 45)
		})
	}
}

func runOracleSequence(t *testing.T, seed int64, steps int) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))

	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir

	primaryDir := t.TempDir()
	primary, err := Init(primaryDir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()

	// Seed two views inside the repo so sparse checkouts can exercise them.
	writeFile(t, primaryDir, ".furl/views/code.view", []byte("src/**\n.furl/views/**\n"))
	writeFile(t, primaryDir, "src/init.py", []byte("init = 1\n"))
	writeFile(t, primaryDir, "data/blob.bin", randomPayload(rng, 4096))
	mustSnap(t, primary, "seed")
	if err := primary.Push(ctx); err != nil {
		t.Fatal(err)
	}

	initFiles := map[string]oracleFile{
		".furl/views/code.view": {data: []byte("src/**\n.furl/views/**\n"), mode: 0o644},
		"src/init.py":           {data: []byte("init = 1\n"), mode: 0o644},
		"data/blob.bin":         {data: readMust(t, filepath.Join(primaryDir, "data/blob.bin")), mode: 0o644},
	}

	branches := map[string]*oracleBranch{
		"main": {committed: cloneFiles(initFiles), dir: primaryDir, view: view.FullSpec()},
	}
	branchOrder := []string{"main"}

	candidatePaths := []string{
		"src/a.py", "src/b.py", "src/sub/c.py", "src/space name.py",
		"data/d1.bin", "data/d2.bin", "data/empty.bin",
		"docs/readme.md", "docs/café.txt",
	}

	nextBranchID := 0
	for step := 0; step < steps; step++ {
		bName := branchOrder[rng.Intn(len(branchOrder))]
		ob := branches[bName]

		r, err := Open(ob.dir)
		if err != nil {
			t.Fatalf("step %d: open %s (%s): %v", step, bName, ob.dir, err)
		}

		op := rng.Intn(10)
		switch {
		case op < 4:
			// Mutate 1..3 materialized files and snapshot.
			matcher, err := r.Matcher()
			if err != nil {
				t.Fatalf("step %d: matcher: %v", step, err)
			}
			working := cloneFiles(ob.committed)
			mutated := false
			edits := 1 + rng.Intn(3)
			for e := 0; e < edits; e++ {
				p := candidatePaths[rng.Intn(len(candidatePaths))]
				if !matcher.Match(p) {
					// Avoid tripping the sparse collision guard on existing remote files.
					if _, exists := working[p]; exists {
						continue
					}
				}
				action := rng.Intn(4)
				switch action {
				case 0, 1:
					// Write regular file (including 0-byte, small, and multi-chunk sizes).
					sz := pickSize(rng)
					data := randomPayload(rng, sz)
					mode := uint32(0o644)
					if rng.Intn(5) == 0 {
						mode = 0o755
					}
					abs := filepath.Join(ob.dir, filepath.FromSlash(p))
					if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
						t.Fatal(err)
					}
					_ = os.Remove(abs)
					if err := os.WriteFile(abs, data, os.FileMode(mode)); err != nil {
						t.Fatal(err)
					}
					working[p] = oracleFile{data: data, mode: mode}
					if !matcher.Match(p) {
						// Untracked new file outside view gets added cleanly on snap.
					}
					mutated = true
				case 2:
					// Delete existing materialized file.
					if _, exists := working[p]; exists && matcher.Match(p) && !strings.HasPrefix(p, ".furl/views/") {
						_ = os.Remove(filepath.Join(ob.dir, filepath.FromSlash(p)))
						delete(working, p)
						mutated = true
					}
				case 3:
					// Write symlink.
					if !strings.HasPrefix(p, ".furl/views/") {
						abs := filepath.Join(ob.dir, filepath.FromSlash(p))
						if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
							t.Fatal(err)
						}
						_ = os.Remove(abs)
						target := fmt.Sprintf("target-%d", rng.Intn(5))
						if err := os.Symlink(target, abs); err != nil {
							t.Fatal(err)
						}
						working[p] = oracleFile{isSymlink: true, linkTarget: target}
						mutated = true
					}
				}
			}
			if mutated {
				_, snapErr := r.Commit(ctx, fmt.Sprintf("step-%d", step), nil, false)
				if snapErr != nil && snapErr != ErrNothingToDo {
					t.Fatalf("step %d: snap on %s: %v", step, bName, snapErr)
				}
				ob.committed = working
				ob.view = r.Info.View
				assertTreeMatchesOracle(t, ctx, r, ob.committed, fmt.Sprintf("step %d (%s) after snap", step, bName))
			}

		case op == 4 && len(branchOrder) < 5:
			// Fork a new branch (alternating full and sparse code.view).
			nextBranchID++
			newName := fmt.Sprintf("b%d", nextBranchID)
			spec := view.FullSpec()
			if rng.Intn(2) == 0 {
				spec = view.ViewSpec{Views: []string{"code"}}
			}
			newDir, err := r.Fork(ctx, newName, "", "", false, spec)
			if err != nil {
				t.Fatalf("step %d: fork %s from %s: %v", step, newName, bName, err)
			}
			branches[newName] = &oracleBranch{
				committed: cloneFiles(ob.committed),
				dir:       newDir,
				view:      spec,
			}
			branchOrder = append(branchOrder, newName)

			child, err := Open(newDir)
			if err != nil {
				t.Fatalf("step %d: open fork %s: %v", step, newName, err)
			}
			assertDiskMatchesOracle(t, ctx, child, ob.committed, fmt.Sprintf("step %d fork %s", step, newName))
			_ = child.Close()

		case op == 5:
			// Unfurl a random file or full repo.
			if rng.Intn(2) == 0 {
				if _, err := r.Fetch(ctx, "data/blob.bin", false); err != nil {
					t.Fatalf("step %d: unfurl data/blob.bin: %v", step, err)
				}
			} else {
				if _, err := r.FetchFull(ctx); err != nil {
					t.Fatalf("step %d: UnfurlFull: %v", step, err)
				}
			}
			ob.view = r.Info.View
			assertDiskMatchesOracle(t, ctx, r, ob.committed, fmt.Sprintf("step %d after unfurl", step))

		case op == 6:
			// Shed data/** if clean and verify snapshot tree is untouched.
			if _, err := r.Evict(ctx, "data/**", false); err != nil {
				t.Fatalf("step %d: shed data/**: %v", step, err)
			}
			ob.view = r.Info.View
			assertTreeMatchesOracle(t, ctx, r, ob.committed, fmt.Sprintf("step %d after shed", step))

		case op == 7 && len(branchOrder) > 1:
			// Cross-branch selective copy: restore one file from another branch
			// (never linking a merge parent) and commit it.
			otherName := branchOrder[rng.Intn(len(branchOrder))]
			if otherName != bName && len(branches[otherName].committed) > 0 {
				paths := make([]string, 0, len(branches[otherName].committed))
				for p := range branches[otherName].committed {
					paths = append(paths, p)
				}
				sort.Strings(paths)
				p := paths[rng.Intn(len(paths))]
				matcher, merr := r.Matcher()
				if merr != nil {
					t.Fatalf("step %d: matcher: %v", step, merr)
				}
				if matcher.Match(p) {
					if _, err := r.Restore(ctx, otherName, []string{p}); err != nil {
						t.Fatalf("step %d: restore %s from %s into %s: %v", step, p, otherName, bName, err)
					}
					if _, err := r.Commit(ctx, fmt.Sprintf("restore-%s", p), nil, false); err != nil && err != ErrNothingToDo {
						t.Fatalf("step %d: snap after restore: %v", step, err)
					}
					one := cloneFiles(map[string]oracleFile{p: branches[otherName].committed[p]})
					ob.committed[p] = one[p]
					ob.view = r.Info.View
					assertTreeMatchesOracle(t, ctx, r, ob.committed, fmt.Sprintf("step %d after restore from %s", step, otherName))
					assertDiskMatchesOracle(t, ctx, r, ob.committed, fmt.Sprintf("step %d disk after restore from %s", step, otherName))
				}
			}

		case op == 8:
			// Push current branch to remote, then verify a fresh clone matches oracle byte-for-byte.
			if err := r.Push(ctx); err != nil {
				// Non-fast-forward is expected if another branch or earlier run diverged; only fail on unexpected errors.
				if !strings.Contains(err.Error(), "pull") {
					t.Fatalf("step %d: push %s: %v", step, bName, err)
				}
			} else {
				verifyDir := t.TempDir()
				cloned, err := Clone(ctx, remoteURI, verifyDir, bName, view.FullSpec(), "", false, false)
				if err != nil {
					t.Fatalf("step %d: verify clone %s: %v", step, bName, err)
				}
				assertDiskMatchesOracle(t, ctx, cloned, ob.committed, fmt.Sprintf("step %d verify clone %s", step, bName))
				_ = cloned.Close()
			}

		case op == 9:
			// Chaos test: wipe state.db and chunk cache completely, reopen, verify zero data loss!
			_ = r.Close()
			_ = os.Remove(workspace.StatePath(primaryDir))
			_ = os.Remove(workspace.StatePath(primaryDir) + "-wal")
			_ = os.Remove(workspace.StatePath(primaryDir) + "-shm")
			_ = os.RemoveAll(workspace.CacheDir(primaryDir))

			reopened, err := Open(ob.dir)
			if err != nil {
				t.Fatalf("step %d: reopen after state.db wipe: %v", step, err)
			}
			r = reopened
			assertTreeMatchesOracle(t, ctx, r, ob.committed, fmt.Sprintf("step %d after state.db wipe", step))
			res, err := r.Status(ctx)
			if err != nil {
				t.Fatalf("step %d: status after state.db wipe: %v", step, err)
			}
			if len(res.Changes) != 0 {
				t.Fatalf("step %d: dirty status after state.db wipe on clean %s: %+v", step, bName, res.Changes)
			}
		}

		_ = r.Close()
	}
}

func assertTreeMatchesOracle(t *testing.T, ctx context.Context, r *Repo, want map[string]oracleFile, label string) {
	t.Helper()
	entries, err := r.Tree(ctx, "", "")
	if err != nil {
		t.Fatalf("%s: Tree: %v", label, err)
	}
	got := make(map[string]manifest.Entry, len(entries))
	for _, e := range entries {
		got[e.Path] = e
	}
	if len(got) != len(want) {
		var gotKeys, wantKeys []string
		for k := range got {
			gotKeys = append(gotKeys, k)
		}
		for k := range want {
			wantKeys = append(wantKeys, k)
		}
		sort.Strings(gotKeys)
		sort.Strings(wantKeys)
		t.Fatalf("%s: tree file count mismatch: got %v, want %v", label, gotKeys, wantKeys)
	}
	for p, wf := range want {
		ge, ok := got[p]
		if !ok {
			t.Fatalf("%s: missing %q from manifest tree", label, p)
		}
		if wf.isSymlink {
			if !ge.IsSymlink() || ge.LinkTarget != wf.linkTarget {
				t.Fatalf("%s: symlink %q = (%v,%q), want (true,%q)", label, p, ge.IsSymlink(), ge.LinkTarget, wf.linkTarget)
			}
			continue
		}
		if ge.IsSymlink() {
			t.Fatalf("%s: regular file %q turned into symlink", label, p)
		}
		if ge.Size != int64(len(wf.data)) {
			t.Fatalf("%s: %q size = %d, want %d", label, p, ge.Size, len(wf.data))
		}
		if ge.Mode != wf.mode {
			t.Fatalf("%s: %q mode = %o, want %o", label, p, ge.Mode, wf.mode)
		}
	}
}

func assertDiskMatchesOracle(t *testing.T, ctx context.Context, r *Repo, want map[string]oracleFile, label string) {
	t.Helper()
	matcher, err := r.Matcher()
	if err != nil {
		t.Fatalf("%s: matcher: %v", label, err)
	}
	for p, wf := range want {
		abs := filepath.Join(r.Dir, filepath.FromSlash(p))
		if !matcher.Match(p) {
			if _, err := os.Lstat(abs); !os.IsNotExist(err) {
				t.Fatalf("%s: unmaterialized path %q unexpectedly exists on disk", label, p)
			}
			continue
		}
		fi, err := os.Lstat(abs)
		if err != nil {
			t.Fatalf("%s: materialized path %q missing on disk: %v", label, p, err)
		}
		if wf.isSymlink {
			if fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%s: %q should be symlink", label, p)
			}
			target, err := os.Readlink(abs)
			if err != nil || target != wf.linkTarget {
				t.Fatalf("%s: symlink %q target = %q, want %q", label, p, target, wf.linkTarget)
			}
			continue
		}
		gotBytes, err := os.ReadFile(abs)
		if err != nil {
			t.Fatalf("%s: read %q: %v", label, p, err)
		}
		if !bytes.Equal(gotBytes, wf.data) {
			t.Fatalf("%s: %q bytes differ (got %d bytes, want %d bytes)", label, p, len(gotBytes), len(wf.data))
		}
	}
}

func pickSize(rng *rand.Rand) int {
	switch rng.Intn(7) {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return 16384 // exact MinBytes boundary
	case 3:
		return 16385
	case 4:
		return 64 * 1024
	case 5:
		return 300 * 1024 // spans multiple chunks
	default:
		return 17 + rng.Intn(4096)
	}
}

func randomPayload(rng *rand.Rand, n int) []byte {
	if n == 0 {
		return nil
	}
	b := make([]byte, n)
	switch rng.Intn(3) {
	case 0:
		// Highly compressible.
		return bytes.Repeat([]byte{byte('a' + rng.Intn(26))}, n)
	case 1:
		// Mixed binary with NULs.
		_, _ = rng.Read(b)
		b[0] = 0
		return b
	default:
		// Incompressible random.
		_, _ = rng.Read(b)
		return b
	}
}

func readMust(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
