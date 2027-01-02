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

	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/view"
)

type mergeOracleCommit struct {
	commit  string
	files   map[string]oracleFile
	parents []*mergeOracleCommit
}

type mergeOracleBranch struct {
	name  string
	dir   string
	repo  *Repo
	files map[string]oracleFile
	head  *mergeOracleCommit
}

// TestMergeOracleFuzz drives randomized branch commits and three-way merges
// (clean and conflicted) and asserts both the manifest tree and disk match an
// independent oracle, including merge commit parents.
func TestMergeOracleFuzz(t *testing.T) {
	for _, seed := range []int64{3, 17, 91} {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runMergeOracle(t, seed, 24)
		})
	}
}

func runMergeOracle(t *testing.T, seed int64, steps int) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))

	dir := t.TempDir()
	mainRepo, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer mainRepo.Close()

	initial := map[string]oracleFile{
		"a.txt":     {data: []byte("a0\n"), mode: 0o644},
		"b.txt":     {data: []byte("b0\n"), mode: 0o644},
		"dir/c.txt": {data: []byte("c0\n"), mode: 0o755},
		"link":      {isSymlink: true, linkTarget: "a.txt"},
	}
	for p, f := range initial {
		writeMergeOracleFile(t, dir, p, f)
	}
	baseCommit, err := mainRepo.Commit(ctx, "base", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	baseNode := &mergeOracleCommit{commit: baseCommit, files: cloneFiles(initial)}
	main := &mergeOracleBranch{name: "main", dir: dir, repo: mainRepo, files: cloneFiles(initial), head: baseNode}

	expDir, err := mainRepo.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	expRepo, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer expRepo.Close()
	exp := &mergeOracleBranch{name: "exp", dir: expDir, repo: expRepo, files: cloneFiles(initial), head: baseNode}

	cleanMerges, conflictMerges := 0, 0
	for step := 0; step < steps; step++ {
		if rng.Intn(5) < 3 {
			ob := main
			if rng.Intn(2) == 0 {
				ob = exp
			}
			mutateMergeOracle(t, ob, rng, step)
			commit, err := ob.repo.Commit(ctx, fmt.Sprintf("step-%d-%s", step, ob.name), nil, false)
			if err != nil {
				t.Fatalf("step %d: commit %s: %v", step, ob.name, err)
			}
			ob.head = &mergeOracleCommit{commit: commit, files: cloneFiles(ob.files), parents: []*mergeOracleCommit{ob.head}}
			assertMergeOracleState(t, ctx, ob, fmt.Sprintf("step %d commit %s", step, ob.name))
			continue
		}

		base := mergeOracleLCA(main.head, exp.head)
		if base == exp.head {
			continue // exp has no changes since the last merged base
		}
		oldMain, oldExp := main.head, exp.head
		merged, conflicts := oracleThreeWayMerge(base.files, main.files, exp.files)
		sort.Strings(conflicts)
		rep, err := main.repo.Merge(ctx, MergeOptions{Ref: "exp"})
		if err != nil {
			t.Fatalf("step %d: merge exp into main: %v", step, err)
		}
		if len(conflicts) == 0 {
			if rep.Pending || !rep.Committed || rep.Commit == "" {
				t.Fatalf("step %d: expected clean auto-commit merge, got %+v", step, rep)
			}
			main.files = merged
			main.head = &mergeOracleCommit{commit: rep.Commit, files: cloneFiles(main.files), parents: []*mergeOracleCommit{oldMain, oldExp}}
			assertMergeOracleParents(t, ctx, main.repo, rep.Commit, oldMain.commit, oldExp.commit)
			assertMergeOracleState(t, ctx, main, fmt.Sprintf("step %d clean merge", step))
			cleanMerges++
			continue
		}

		if !rep.Pending || rep.Committed || rep.Commit != "" {
			t.Fatalf("step %d: expected pending conflicted merge, got %+v (oracle conflicts %v)", step, rep, conflicts)
		}
		gotConflicts := make([]string, 0, len(rep.Conflicts))
		for _, c := range rep.Conflicts {
			gotConflicts = append(gotConflicts, c.Path)
		}
		sort.Strings(gotConflicts)
		if strings.Join(gotConflicts, "\x00") != strings.Join(conflicts, "\x00") {
			t.Fatalf("step %d: conflicts = %v, want %v", step, gotConflicts, conflicts)
		}
		final := cloneFiles(merged)
		for _, p := range conflicts {
			ours, hasOurs := main.files[p]
			theirs, hasTheirs := exp.files[p]
			if rng.Intn(2) == 0 {
				if hasOurs {
					final[p] = ours
					writeMergeOracleFile(t, main.dir, p, ours)
				} else {
					delete(final, p)
					removeMergeOraclePath(t, main.dir, p)
				}
			} else {
				if hasTheirs {
					final[p] = theirs
					writeMergeOracleFile(t, main.dir, p, theirs)
				} else {
					delete(final, p)
					removeMergeOraclePath(t, main.dir, p)
				}
			}
		}
		resRep, err := main.repo.ResolveMerge(ctx, nil)
		if err != nil {
			t.Fatalf("step %d: resolve merge: %v", step, err)
		}
		if !resRep.Committed || resRep.Commit == "" || len(resRep.Remaining) != 0 {
			t.Fatalf("step %d: expected resolved merge commit, got %+v", step, resRep)
		}
		main.files = final
		main.head = &mergeOracleCommit{commit: resRep.Commit, files: cloneFiles(final), parents: []*mergeOracleCommit{oldMain, oldExp}}
		assertMergeOracleParents(t, ctx, main.repo, resRep.Commit, oldMain.commit, oldExp.commit)
		assertMergeOracleState(t, ctx, main, fmt.Sprintf("step %d conflicted merge", step))
		conflictMerges++
	}
	if cleanMerges == 0 || conflictMerges == 0 {
		t.Fatalf("merge oracle seed %d covered clean=%d conflict=%d merges; want both", seed, cleanMerges, conflictMerges)
	}
}

func mergeOracleLCA(a, b *mergeOracleCommit) *mergeOracleCommit {
	if a == b {
		return a
	}
	ancestors := map[*mergeOracleCommit]struct{}{}
	stack := []*mergeOracleCommit{a}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, ok := ancestors[n]; ok {
			continue
		}
		ancestors[n] = struct{}{}
		stack = append(stack, n.parents...)
	}
	queue := []*mergeOracleCommit{b}
	seen := map[*mergeOracleCommit]struct{}{}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		if _, ok := ancestors[n]; ok {
			return n
		}
		queue = append(queue, n.parents...)
	}
	return nil
}

func mergeOracleFilesEqual(a, b oracleFile) bool {
	if a.isSymlink != b.isSymlink {
		return false
	}
	if a.isSymlink {
		return a.linkTarget == b.linkTarget
	}
	return a.mode == b.mode && bytes.Equal(a.data, b.data)
}

func sameMergeOraclePath(a oracleFile, aok bool, b oracleFile, bok bool) bool {
	if aok != bok {
		return false
	}
	return !aok || mergeOracleFilesEqual(a, b)
}

func oracleThreeWayMerge(base, ours, theirs map[string]oracleFile) (map[string]oracleFile, []string) {
	paths := map[string]struct{}{}
	for p := range base {
		paths[p] = struct{}{}
	}
	for p := range ours {
		paths[p] = struct{}{}
	}
	for p := range theirs {
		paths[p] = struct{}{}
	}
	merged := map[string]oracleFile{}
	var conflicts []string
	for p := range paths {
		b, bok := base[p]
		o, ook := ours[p]
		th, tok := theirs[p]
		switch {
		case sameMergeOraclePath(o, ook, th, tok):
			if ook {
				merged[p] = o
			}
		case sameMergeOraclePath(o, ook, b, bok):
			if tok {
				merged[p] = th
			}
		case sameMergeOraclePath(th, tok, b, bok):
			if ook {
				merged[p] = o
			}
		default:
			conflicts = append(conflicts, p)
		}
	}
	return merged, conflicts
}

func mutateMergeOracle(t *testing.T, ob *mergeOracleBranch, rng *rand.Rand, step int) {
	t.Helper()
	paths := []string{"a.txt", "b.txt", "dir/c.txt", "dir/d.txt", "other/e.bin", "link"}
	p := paths[rng.Intn(len(paths))]
	action := rng.Intn(4)
	if action == 3 {
		if _, ok := ob.files[p]; !ok {
			action = 0
		}
	}
	switch action {
	case 0, 1:
		mode := uint32(0o644)
		if rng.Intn(4) == 0 {
			mode = 0o755
		}
		data := append([]byte(fmt.Sprintf("step-%d-%s\n", step, ob.name)), randomPayload(rng, rng.Intn(256))...)
		f := oracleFile{data: data, mode: mode}
		writeMergeOracleFile(t, ob.dir, p, f)
		ob.files[p] = f
	case 2:
		f := oracleFile{isSymlink: true, linkTarget: fmt.Sprintf("target-%d-%s-%d", step, ob.name, rng.Intn(1000))}
		writeMergeOracleFile(t, ob.dir, p, f)
		ob.files[p] = f
	case 3:
		removeMergeOraclePath(t, ob.dir, p)
		delete(ob.files, p)
	}
}

func writeMergeOracleFile(t *testing.T, root, rel string, f oracleFile) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(abs); err != nil {
		t.Fatal(err)
	}
	if f.isSymlink {
		if err := os.Symlink(f.linkTarget, abs); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(abs, f.data, os.FileMode(f.mode)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(abs, os.FileMode(f.mode)); err != nil {
		t.Fatal(err)
	}
}

func removeMergeOraclePath(t *testing.T, root, rel string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func assertMergeOracleParents(t *testing.T, ctx context.Context, r *Repo, commit, ours, theirs string) {
	t.Helper()
	s, err := manifest.ReadCommitSealed(ctx, r.Content, commit, r.Cipher)
	if err != nil {
		t.Fatalf("read merge commit: %v", err)
	}
	if len(s.Parents) != 2 || s.Parents[0] != ours || s.Parents[1] != theirs {
		t.Fatalf("merge parents = %v, want [%s %s]", s.Parents, ours, theirs)
	}
}

func assertMergeOracleState(t *testing.T, ctx context.Context, ob *mergeOracleBranch, label string) {
	t.Helper()
	assertTreeMatchesOracle(t, ctx, ob.repo, ob.files, label)
	assertDiskMatchesOracle(t, ctx, ob.repo, ob.files, label+" disk")
	st, err := ob.repo.Status(ctx)
	if err != nil {
		t.Fatalf("%s: status: %v", label, err)
	}
	if len(st.Changes) != 0 || len(st.Collisions) != 0 {
		t.Fatalf("%s: dirty status = %+v", label, st)
	}
}
