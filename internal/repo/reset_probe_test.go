package repo

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/store"
	"github.com/lobsterco/furl/internal/storetest"
	"github.com/lobsterco/furl/internal/view"
	"github.com/lobsterco/furl/internal/workspace"
)

// TestResetHardSoftForceAndProtectedMainFlow exercises the exact workflow:
// accidentally commit to local `main` -> save on branch `first` -> `Reset("remote/main")`
// -> verify local `main` is back at v1 and `first` still has v2 -> plus `--soft`,
// dirty guard, `-f/--force` on same-content dirty file, and detached HEAD refusal.
func TestResetHardSoftForceAndProtectedMainFlow(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir

	dir := t.TempDir()
	r, err := Init(dir, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Unborn branch with empty HEAD must refuse Reset("HEAD") cleanly.
	savedHead := r.Info.Head
	r.Info.Head = ""
	if _, err := r.Reset(ctx, "HEAD", false, true); err == nil || !strings.Contains(err.Error(), "no snapshots yet") {
		t.Fatalf("expected unborn HEAD reset to fail, got %v", err)
	}
	r.Info.Head = savedHead

	writeFile(t, dir, "a.txt", []byte("v1\n"))
	s1 := mustSnap(t, r, "v1")
	if err := r.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// Oops: commit on local main!
	writeFile(t, dir, "test.csv", []byte("1\n2\n3\n"))
	s2 := mustSnap(t, r, "accidental commit on main")

	// Save the commit on branch `first`.
	firstDir, err := r.Fork(ctx, "first", "", "", false, view.FullSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(firstDir, "test.csv")); err != nil {
		t.Fatalf("forked branch first missing test.csv: %v", err)
	}

	// Dirty working tree must refuse hard reset without --force.
	writeFile(t, dir, "a.txt", []byte("uncommitted\n"))
	if _, err := r.Reset(ctx, "remote/main", false, false); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("expected dirty reset without --force to fail, got %v", err)
	}

	// --soft reset moves main back to s1 while KEEPING working-tree edits intact!
	resSoft, err := r.Reset(ctx, "remote/main", true, false)
	if err != nil {
		t.Fatalf("Reset --soft remote/main: %v", err)
	}
	if resSoft.From != s2 || resSoft.To != s1 || !resSoft.Soft {
		t.Fatalf("unexpected soft reset result: %+v", resSoft)
	}
	gotA, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(gotA) != "uncommitted\n" {
		t.Fatalf("soft reset clobbered a.txt: %q", gotA)
	}
	if _, err := os.Stat(filepath.Join(dir, "test.csv")); err != nil {
		t.Fatalf("soft reset deleted test.csv: %v", err)
	}

	// Move main back to s2 (via soft) then run hard Reset with force=true -> discards BOTH test.csv AND dirty a.txt!
	if _, err := r.Reset(ctx, s2, true, false); err != nil {
		t.Fatal(err)
	}
	resHard, err := r.Reset(ctx, "remote/main", false, true)
	if err != nil {
		t.Fatalf("Reset -f remote/main: %v", err)
	}
	if resHard.To != s1 {
		t.Fatalf("hard reset target = %s, want %s", resHard.To, s1)
	}
	gotA, _ = os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(gotA) != "v1\n" {
		t.Fatalf("hard reset -f did not restore dirty a.txt back to v1: %q", gotA)
	}
	if _, err := os.Stat(filepath.Join(dir, "test.csv")); !os.IsNotExist(err) {
		t.Fatalf("hard reset did not remove test.csv: err=%v", err)
	}
	st, err := r.Status(ctx)
	if err != nil || len(st.Changes) != 0 {
		t.Fatalf("expected clean status after hard reset, got %+v err=%v", st, err)
	}

	// Detached checkout must refuse Reset cleanly.
	if err := r.Switch(ctx, s1, view.FullSpec()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reset(ctx, s2, false, true); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("expected detached reset to fail, got %v", err)
	}
}

type brokenCASStore struct {
	store.Store
}

func (b *brokenCASStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	// Simulate a broken S3 clone that ignores If-Match and overwrites unconditionally!
	_ = b.Store.Delete(ctx, key)
	return b.Store.PutIfAbsent(ctx, key, r)
}

type brokenMissingCASStore struct {
	store.Store
}

func (b *brokenMissingCASStore) CompareAndSwap(ctx context.Context, key, expectedETag string, r io.Reader) (string, error) {
	// Enforce If-Match on existing keys, but wrongly create missing keys unconditionally!
	rc, _, err := b.Store.Get(ctx, key)
	if rc != nil {
		_ = rc.Close()
	}
	if err == nil {
		return b.Store.CompareAndSwap(ctx, key, expectedETag, r)
	}
	return b.Store.PutIfAbsent(ctx, key, r)
}

// TestProbeRemoteCompatibleAndIncompatible verifies ProbeRemote passes all 5
// checks on LocalFS and RustFS (leaving 0 objects behind) and catches a broken
// S3 endpoint that silently ignores If-Match!
func TestProbeRemoteCompatibleAndIncompatible(t *testing.T) {
	ctx := context.Background()

	// 1. Compatible provider (file:// locally or live FURL_TEST_STORE_URI).
	p := storetest.AcquireOrLocal(t)
	rep, err := ProbeRemote(ctx, workspace.RemoteConfig{
		URI:       p.URI,
		Endpoint:  p.Endpoint,
		PathStyle: p.PathStyle,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Compatible || len(rep.Checks) != 5 {
		t.Fatalf("expected compatible 5-check probe on %s, got %+v", p.URI, rep)
	}
	for _, c := range rep.Checks {
		if !c.OK {
			t.Fatalf("probe check %q failed: %+v", c.Name, c)
		}
	}
	// Verify 0 leftover probe objects!
	raw := storetest.Open(t, ctx, p)
	leftovers, err := raw.List(ctx, ".furl-probe-")
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("ProbeRemote leaked objects: %+v err=%v", leftovers, err)
	}

	// 2. Broken non-conditional store MUST be reported Incompatible on CAS check!
	local, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	badRep := ProbeRemoteStore(ctx, "s3://broken-endpoint/test", &brokenCASStore{Store: local})
	if badRep.Compatible {
		t.Fatalf("expected broken CAS store to fail probe, got %+v", badRep)
	}
	foundCASFail := false
	for _, c := range badRep.Checks {
		if strings.Contains(c.Name, "CAS") && !c.OK {
			foundCASFail = true
		}
	}
	if !foundCASFail {
		t.Fatalf("expected CAS check failure in report: %+v", badRep.Checks)
	}
	// Defer cleanup must still have removed the probe object!
	leftovers2, _ := local.List(ctx, ".furl-probe-")
	if len(leftovers2) != 0 {
		t.Fatalf("failed probe leaked objects: %+v", leftovers2)
	}

	// 3. Broken missing-key CAS store MUST fail probe AND clean up `.furl-probe-missing-*` too!
	local3, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	badRep3 := ProbeRemoteStore(ctx, "s3://broken-missing-cas/test", &brokenMissingCASStore{Store: local3})
	if badRep3.Compatible {
		t.Fatalf("expected broken missing-key CAS store to fail probe, got %+v", badRep3)
	}
	leftovers3, _ := local3.List(ctx, ".furl-probe-")
	if len(leftovers3) != 0 {
		t.Fatalf("failed missing-key CAS probe leaked objects: %+v", leftovers3)
	}
}
