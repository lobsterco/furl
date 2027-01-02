package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/view"
)

func TestCreateAndForkRefuseExistingLocalAndRemoteNames(t *testing.T) {
	ctx := context.Background()
	remote := "file://" + filepath.Join(t.TempDir(), "remote")
	dir := t.TempDir()
	r, err := Init(dir, remote, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}

	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, expDir, "exp.txt", []byte("exp\n"))
	expCommit := mustCommit(t, exp, "exp commit")
	_ = exp.Close()

	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"create existing", func() error { return r.CreateBranch(ctx, "exp", "") }},
		{"fork existing", func() error { _, err := r.NewWorktree(ctx, "exp", "", view.FullSpec()); return err }},
	} {
		if err := tc.call(); err == nil || !strings.Contains(strings.ToLower(err.Error()), "already exists") {
			t.Fatalf("%s should fail with already-exists, got %v", tc.name, err)
		}
	}
	ref, _, err := manifest.ReadRef(ctx, r.Local, "exp")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Commit != expCommit {
		t.Fatalf("existing exp ref moved: %s -> %s", expCommit, ref.Commit)
	}

	// Put a branch on the default remote with no local ref; both create and
	// fork must refuse to shadow it.
	mainRef, _, err := manifest.ReadRef(ctx, r.Local, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.WriteRef(ctx, r.Remote, "ronly", *mainRef, ""); err != nil {
		t.Fatalf("write remote-only ref: %v", err)
	}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"create remote-only", func() error { return r.CreateBranch(ctx, "ronly", "") }},
		{"fork remote-only", func() error { _, err := r.NewWorktree(ctx, "ronly", "", view.FullSpec()); return err }},
	} {
		if err := tc.call(); err == nil || !strings.Contains(err.Error(), "exists on remote") {
			t.Fatalf("%s should fail with remote exists error, got %v", tc.name, err)
		}
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, "ronly"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused remote-only creation created a local ref: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".furl", "work", "ronly")); !os.IsNotExist(err) {
		t.Fatalf("refused remote-only fork created a worktree: %v", err)
	}
}

func TestCreateBranchRefOnlyThenRootSwitch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")

	if err := r.CreateBranch(ctx, "feature", ""); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	ref, _, err := manifest.ReadRef(ctx, r.Local, "feature")
	if err != nil {
		t.Fatalf("feature ref missing: %v", err)
	}
	mainRef, _, err := manifest.ReadRef(ctx, r.Local, "main")
	if err != nil || ref.Commit != mainRef.Commit {
		t.Fatalf("feature commit = %q, want main %q (err=%v)", ref.Commit, mainRef.Commit, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".furl", "work", "feature")); !os.IsNotExist(err) {
		t.Fatalf("branch create should not create a worktree: %v", err)
	}
	if r.Info.Branch != "main" {
		t.Fatalf("branch create changed current branch to %q", r.Info.Branch)
	}

	if err := r.Switch(ctx, "feature", view.FullSpec()); err != nil {
		t.Fatalf("switch root to feature: %v", err)
	}
	if r.Info.Branch != "feature" {
		t.Fatalf("root branch = %q, want feature", r.Info.Branch)
	}
	if err := r.Switch(ctx, "main", view.FullSpec()); err != nil {
		t.Fatalf("switch root back to main: %v", err)
	}
	if r.Info.Branch != "main" {
		t.Fatalf("root branch = %q, want main", r.Info.Branch)
	}
}

func TestForkRefusesNonEmptyWorkDirAndCleansRef(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")

	stuck := filepath.Join(workspaceWorkDir(dir), "stuck")
	writeFile(t, stuck, "keep.txt", []byte("do-not-touch\n"))
	if _, err := r.NewWorktree(ctx, "stuck", "", view.FullSpec()); err == nil || !strings.Contains(err.Error(), "non-empty") {
		t.Fatalf("fork into non-empty workdir should fail, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(stuck, "keep.txt")); err != nil || string(got) != "do-not-touch\n" {
		t.Fatalf("failed fork modified existing workdir: %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(stuck, ".furl")); !os.IsNotExist(err) {
		t.Fatalf("failed fork wrote .furl into non-empty dir: %v", err)
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, "stuck"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed fork left branch ref: err=%v", err)
	}
	entries, err := os.ReadDir(workspaceWorkDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".furl-checkout-") {
			t.Fatalf("failed fork left temp checkout dir %q", e.Name())
		}
	}

	// Existing empty workdir is accepted and replaced atomically.
	empty := filepath.Join(workspaceWorkDir(dir), "empty-wt")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.NewWorktree(ctx, "empty-wt", "", view.FullSpec()); err != nil {
		t.Fatalf("fork into empty existing workdir: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(empty, "a.txt")); err != nil || string(got) != "base\n" {
		t.Fatalf("fork into empty workdir did not materialize a.txt: %q err=%v", got, err)
	}
}

func workspaceWorkDir(repoDir string) string {
	return filepath.Join(repoDir, ".furl", "work")
}

func TestSwitchRootOnlyAndDropSemantics(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	baseCommit := mustCommit(t, r, "base")
	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()

	// Switch is root-only.
	if err := exp.Switch(ctx, "main", view.FullSpec()); err == nil || !strings.Contains(err.Error(), "primary checkout") {
		t.Fatalf("switch from worktree should be refused, got %v", err)
	}
	// Clean target worktree blocks switch unless --drop.
	if err := r.Switch(ctx, "exp", view.FullSpec()); err == nil || !strings.Contains(err.Error(), "already open") {
		t.Fatalf("switch onto open worktree should fail, got %v", err)
	}
	if err := r.SwitchWithOptions(ctx, "exp", view.FullSpec(), SwitchOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "requires --drop") {
		t.Fatalf("--force without --drop should fail, got %v", err)
	}
	// --drop removes a clean worktree and switches the root.
	if err := r.SwitchWithOptions(ctx, "exp", view.FullSpec(), SwitchOptions{Drop: true}); err != nil {
		t.Fatalf("switch --drop: %v", err)
	}
	if r.Info.Branch != "exp" {
		t.Fatalf("root branch = %q, want exp", r.Info.Branch)
	}
	if _, err := os.Stat(expDir); !os.IsNotExist(err) {
		t.Fatalf("switch --drop should remove exp worktree: %v", err)
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, "exp"); err != nil {
		t.Fatalf("switch --drop should keep exp ref: %v", err)
	}

	// Return root to main, then test dirty target worktree behavior.
	if err := r.Switch(ctx, "main", view.FullSpec()); err != nil {
		t.Fatalf("switch back to main: %v", err)
	}
	dirtyDir, err := r.NewWorktree(ctx, "dirty", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dirtyDir, "dirty.txt", []byte("wip\n"))
	if err := r.SwitchWithOptions(ctx, "dirty", view.FullSpec(), SwitchOptions{Drop: true}); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("switch --drop on dirty worktree should fail, got %v", err)
	}
	if _, err := os.Stat(dirtyDir); err != nil {
		t.Fatalf("refused --drop removed dirty worktree: %v", err)
	}
	if err := r.SwitchWithOptions(ctx, "dirty", view.FullSpec(), SwitchOptions{Drop: true, Force: true}); err != nil {
		t.Fatalf("switch --drop --force: %v", err)
	}
	if r.Info.Branch != "dirty" {
		t.Fatalf("root branch = %q, want dirty", r.Info.Branch)
	}
	if _, err := os.Stat(dirtyDir); !os.IsNotExist(err) {
		t.Fatalf("switch --drop --force should remove dirty worktree: %v", err)
	}

	// --drop on a branch without a worktree is a no-op; on a commit it errors.
	if err := r.CreateBranch(ctx, "refonly", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.SwitchWithOptions(ctx, "refonly", view.FullSpec(), SwitchOptions{Drop: true}); err != nil {
		t.Fatalf("switch --drop refonly: %v", err)
	}
	if r.Info.Branch != "refonly" {
		t.Fatalf("root branch = %q, want refonly", r.Info.Branch)
	}
	if err := r.SwitchWithOptions(ctx, baseCommit, view.FullSpec(), SwitchOptions{Drop: true}); err == nil || !strings.Contains(err.Error(), "--drop requires") {
		t.Fatalf("switch --drop on commit should fail, got %v", err)
	}

	// --drop refuses a target worktree that is mid-merge, even with --force.
	if err := r.Switch(ctx, "main", view.FullSpec()); err != nil {
		t.Fatalf("switch back to main: %v", err)
	}
	mergeDir, err := r.NewWorktree(ctx, "mexp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	mergeInfo, err := workspace.LoadCheckoutFile(mergeDir)
	if err != nil {
		t.Fatal(err)
	}
	mainRef, _, err := manifest.ReadRef(ctx, r.Local, "main")
	if err != nil {
		t.Fatal(err)
	}
	mergeInfo.PendingMerge = &workspace.PendingMerge{Ref: "main", Commit: mainRef.Commit}
	if err := workspace.SaveCheckout(mergeDir, *mergeInfo); err != nil {
		t.Fatal(err)
	}
	if err := r.SwitchWithOptions(ctx, "mexp", view.FullSpec(), SwitchOptions{Drop: true, Force: true}); err == nil || !strings.Contains(err.Error(), "merge in progress") {
		t.Fatalf("switch --drop on pending-merge worktree should fail, got %v", err)
	}
	if _, err := os.Stat(mergeDir); err != nil {
		t.Fatalf("refused --drop removed pending-merge worktree: %v", err)
	}
	if r.Info.Branch != "main" {
		t.Fatalf("refused --drop changed root branch to %q", r.Info.Branch)
	}
}

func TestBranchDropAndDeleteSemantics(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")
	expDir, err := r.NewWorktree(ctx, "exp", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	exp, err := Open(expDir)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()

	// Current checkout and branch open in home cannot be dropped/deleted.
	if _, err := exp.DropWorktree(ctx, "exp", true); err == nil || !strings.Contains(err.Error(), "current") {
		t.Fatalf("drop current checkout should fail, got %v", err)
	}
	if _, err := exp.DeleteBranch(ctx, "exp", true); err == nil || !strings.Contains(err.Error(), "current") {
		t.Fatalf("delete current branch should fail, got %v", err)
	}
	if _, err := r.DropWorktree(ctx, "main", true); err == nil || !strings.Contains(err.Error(), "primary checkout") {
		t.Fatalf("drop home branch worktree should fail, got %v", err)
	}
	if _, err := r.DeleteBranch(ctx, "main", true); err == nil || !strings.Contains(err.Error(), "current") {
		t.Fatalf("delete current home branch should fail, got %v", err)
	}
	if _, err := exp.DeleteBranch(ctx, "main", true); err == nil || !strings.Contains(err.Error(), "primary checkout") {
		t.Fatalf("delete branch open in home should fail, got %v", err)
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, "main"); err != nil {
		t.Fatalf("main ref deleted while open: %v", err)
	}

	// Drop worktree keeps the branch ref; dirty worktree requires --force.
	writeFile(t, expDir, "dirty.txt", []byte("wip\n"))
	if _, err := r.DropWorktree(ctx, "exp", false); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("drop dirty worktree without force should fail, got %v", err)
	}
	if _, err := r.DropWorktree(ctx, "exp", true); err != nil {
		t.Fatalf("drop dirty worktree with force: %v", err)
	}
	if _, err := os.Stat(expDir); !os.IsNotExist(err) {
		t.Fatalf("worktree should be removed after drop: %v", err)
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, "exp"); err != nil {
		t.Fatalf("branch ref should remain after drop: %v", err)
	}
	if _, err := r.DropWorktree(ctx, "exp", false); err == nil || !strings.Contains(err.Error(), "no worktree") {
		t.Fatalf("drop with no worktree should fail, got %v", err)
	}
	// Delete removes the ref-only branch.
	if removed, err := r.DeleteBranch(ctx, "exp", false); err != nil || removed != "branch exp" {
		t.Fatalf("delete ref-only branch = (%q, %v)", removed, err)
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, "exp"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("exp ref should be deleted: err=%v", err)
	}

	// Delete removes a non-current worktree + ref; dirty needs --force.
	delDir, err := r.NewWorktree(ctx, "del", "", view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, delDir, "dirty.txt", []byte("wip\n"))
	if _, err := r.DeleteBranch(ctx, "del", false); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("delete dirty branch without force should fail, got %v", err)
	}
	if _, err := r.DeleteBranch(ctx, "del", true); err != nil {
		t.Fatalf("delete dirty branch with force: %v", err)
	}
	if _, err := os.Stat(delDir); !os.IsNotExist(err) {
		t.Fatalf("delete should remove worktree: %v", err)
	}
	if _, _, err := manifest.ReadRef(ctx, r.Local, "del"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("del ref should be deleted: err=%v", err)
	}
}

func TestEnsureCheckoutNonEmptyAndStaleRowsAndConcurrentCreation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")

	if err := r.CreateBranch(ctx, "lazy", ""); err != nil {
		t.Fatal(err)
	}
	workLazy := filepath.Join(workspaceWorkDir(dir), "lazy")
	writeFile(t, workLazy, "keep.txt", []byte("keep\n"))
	if _, err := r.EnsureCheckout(ctx, "lazy", view.FullSpec()); err == nil || !strings.Contains(err.Error(), "non-empty") {
		t.Fatalf("EnsureCheckout into non-empty workdir should fail, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(workLazy, "keep.txt")); err != nil || string(got) != "keep\n" {
		t.Fatalf("failed EnsureCheckout modified non-empty dir: %q err=%v", got, err)
	}
	if err := os.RemoveAll(workLazy); err != nil {
		t.Fatal(err)
	}
	firstDir, err := r.EnsureCheckout(ctx, "lazy", view.FullSpec())
	if err != nil {
		t.Fatalf("EnsureCheckout lazy: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(firstDir, "a.txt")); err != nil || string(got) != "base\n" {
		t.Fatalf("lazy worktree missing a.txt: %q err=%v", got, err)
	}

	// Concurrent Fork with the same name: exactly one wins, the other fails
	// without deleting the winner's checkout.
	r2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	dirs := make([]string, 2)
	for i, rr := range []*Repo{r, r2} {
		i, rr := i, rr
		wg.Add(1)
		go func() {
			defer wg.Done()
			dirs[i], errs[i] = rr.NewWorktree(ctx, "racer", "", view.FullSpec())
		}()
	}
	wg.Wait()
	wins := 0
	for i := range errs {
		if errs[i] == nil {
			wins++
			if dirs[i] == "" {
				t.Fatal("winning Fork returned empty dir")
			}
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent Fork wins = %d (errs=%v), want 1", wins, errs)
	}
	raceDir := filepath.Join(workspaceWorkDir(dir), "racer")
	if _, err := os.Stat(filepath.Join(raceDir, ".furl", "checkout.json")); err != nil {
		t.Fatalf("winner checkout metadata missing after concurrent Fork: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(raceDir, "a.txt")); err != nil || string(got) != "base\n" {
		t.Fatalf("winner checkout missing a.txt: %q err=%v", got, err)
	}

	// Concurrent EnsureCheckout for the same branch: both succeed and leave a
	// complete checkout (one builds, the other reuses the completed dir).
	if err := r.CreateBranch(ctx, "lazy2", ""); err != nil {
		t.Fatal(err)
	}
	r3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Close()
	wg = sync.WaitGroup{}
	errs = make([]error, 2)
	for i, rr := range []*Repo{r, r3} {
		i, rr := i, rr
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = rr.EnsureCheckout(ctx, "lazy2", view.FullSpec())
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent EnsureCheckout %d: %v", i, err)
		}
	}
	lazy2Dir := filepath.Join(workspaceWorkDir(dir), "lazy2")
	if _, err := os.Stat(filepath.Join(lazy2Dir, ".furl", "checkout.json")); err != nil {
		t.Fatalf("concurrent EnsureCheckout left incomplete checkout: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(lazy2Dir, "a.txt")); err != nil || string(got) != "base\n" {
		t.Fatalf("concurrent EnsureCheckout missing a.txt: %q err=%v", got, err)
	}
}

func TestConcurrentForkVsEnsureCheckoutAndForkVsSwitch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	writeFile(t, dir, "a.txt", []byte("base\n"))
	mustCommit(t, r, "base")

	// Fork vs EnsureCheckout for the same new branch: EnsureCheckout may either
	// wait and reuse the completed worktree or fail "not found" if it runs
	// before the ref exists; in all cases the ref and complete checkout survive.
	for i := 0; i < 5; i++ {
		name := "mixed-" + string(rune('a'+i))
		r2, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var forkErr, ensureErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, forkErr = r.NewWorktree(ctx, name, "", view.FullSpec())
		}()
		go func() {
			defer wg.Done()
			_, ensureErr = r2.EnsureCheckout(ctx, name, view.FullSpec())
		}()
		wg.Wait()
		_ = r2.Close()
		if forkErr != nil {
			t.Fatalf("iteration %d Fork(%s): %v", i, name, forkErr)
		}
		if ensureErr != nil && !strings.Contains(ensureErr.Error(), "not found") {
			t.Fatalf("iteration %d EnsureCheckout(%s): %v", i, name, ensureErr)
		}
		ref, _, err := manifest.ReadRef(ctx, r.Local, name)
		if err != nil {
			t.Fatalf("iteration %d branch ref %s missing after race: %v", i, name, err)
		}
		_ = ref
		homeOn, worktreeRows, err := r.branchCheckouts(name)
		if err != nil {
			t.Fatal(err)
		}
		if homeOn || len(worktreeRows) != 1 {
			t.Fatalf("iteration %d checkouts for %s: homeOn=%v worktreeRows=%+v", i, name, homeOn, worktreeRows)
		}
		workDir := filepath.Join(workspaceWorkDir(dir), name)
		if _, err := os.Stat(filepath.Join(workDir, ".furl", "checkout.json")); err != nil {
			t.Fatalf("iteration %d incomplete checkout: %v", i, err)
		}
	}

	// Fork vs Switch for the same new branch: the branch lock must ensure the
	// root never switches onto it while Fork is still materializing its worktree.
	r4, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r4.Close()
	var wg sync.WaitGroup
	var forkErr, switchErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, forkErr = r.NewWorktree(ctx, "race-switch", "", view.FullSpec())
	}()
	go func() {
		defer wg.Done()
		switchErr = r4.Switch(ctx, "race-switch", view.FullSpec())
	}()
	wg.Wait()
	if forkErr != nil {
		t.Fatalf("Fork race-switch: %v", forkErr)
	}
	if switchErr == nil {
		t.Fatal("Switch must not race Fork onto the branch (it should fail not-found or already-open)")
	}
	if r4.Info.Branch == "race-switch" {
		t.Fatalf("root switched onto race-switch concurrently with Fork")
	}
	homeOn, worktreeRows, err := r.branchCheckouts("race-switch")
	if err != nil {
		t.Fatal(err)
	}
	if homeOn || len(worktreeRows) != 1 {
		t.Fatalf("race-switch not confined to one worktree: homeOn=%v worktreeRows=%+v", homeOn, worktreeRows)
	}
}
