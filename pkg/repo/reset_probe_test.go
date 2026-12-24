package repo

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/manifest"
	"github.com/lobsterco/furl/pkg/store"
	"github.com/lobsterco/furl/pkg/storetest"
	"github.com/lobsterco/furl/pkg/view"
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
	firstDir, err := r.NewWorktree(ctx, "first", "", view.FullSpec())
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

type brokenListAfterStore struct {
	store.Store
}

func (b *brokenListAfterStore) ListAfter(ctx context.Context, prefix, startAfter string) ([]store.ObjectInfo, error) {
	// Simulate an endpoint that ignores StartAfter and returns every key
	// matching the prefix, including the startAfter key itself.
	return b.Store.List(ctx, prefix)
}

// TestProbeRemoteCompatibleAndIncompatible verifies ProbeRemote passes all 6
// checks on LocalFS and RustFS (leaving 0 objects behind) and catches a broken
// S3 endpoint that silently ignores If-Match or StartAfter!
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
	if !rep.Compatible || len(rep.Checks) != 6 {
		t.Fatalf("expected compatible 6-check probe on %s, got %+v", p.URI, rep)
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

	// 4. Broken ListAfter store (ignores StartAfter) MUST fail the offset list check and clean up!
	local4, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	badRep4 := ProbeRemoteStore(ctx, "s3://broken-listafter/test", &brokenListAfterStore{Store: local4})
	if badRep4.Compatible {
		t.Fatalf("expected broken ListAfter store to fail probe, got %+v", badRep4)
	}
	foundListFail := false
	for _, c := range badRep4.Checks {
		if strings.Contains(c.Name, "offset list") && !c.OK {
			foundListFail = true
		}
	}
	if !foundListFail {
		t.Fatalf("expected offset list check failure in report: %+v", badRep4.Checks)
	}
	leftovers4, _ := local4.List(ctx, ".furl-probe-")
	if len(leftovers4) != 0 {
		t.Fatalf("failed ListAfter probe leaked objects: %+v", leftovers4)
	}
}

// TestResolveShortSnapshotHashAndRelativeRefs verifies that 4..63-char hex
// snapshot prefixes (including 12-char `furl log` hashes, uppercase hex,
// remote-only snapshots, and ambiguity errors) plus `~N`/`^` parent traversal
// work consistently through resolveSnapshot and Reset.
func TestResolveShortSnapshotHashAndRelativeRefs(t *testing.T) {
	ctx := context.Background()
	remoteDir := filepath.Join(t.TempDir(), "remote")
	remoteURI := "file://" + remoteDir

	dir1 := t.TempDir()
	r1, err := Init(dir1, remoteURI, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r1.Close()

	writeFile(t, dir1, "a.txt", []byte("v1\n"))
	s1 := mustSnap(t, r1, "v1")
	writeFile(t, dir1, "a.txt", []byte("v2\n"))
	s2 := mustSnap(t, r1, "v2")
	writeFile(t, dir1, "a.txt", []byte("v3\n"))
	s3 := mustSnap(t, r1, "v3")
	if err := r1.Push(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. 12-char short hash (exact `furl log` format) & uppercase hex resolve cleanly.
	for _, query := range []string{s1[:12], strings.ToUpper(s1[:12]), s2[:8], s3[:64]} {
		got, err := r1.resolveSnapshot(ctx, query)
		if err != nil {
			t.Fatalf("resolveSnapshot(%q) failed: %v", query, err)
		}
		want := s1
		if strings.HasPrefix(s2, strings.ToLower(query)) {
			want = s2
		} else if strings.HasPrefix(s3, strings.ToLower(query)) {
			want = s3
		}
		if got != want {
			t.Fatalf("resolveSnapshot(%q) = %s, want %s", query, got, want)
		}
	}

	// 2. Relative parent syntax: HEAD~1, HEAD^, HEAD~2, HEAD^^, main~1, <short>~1, remote/main~2.
	relCases := []struct {
		ref  string
		want string
	}{
		{"HEAD~0", s3},
		{"HEAD~1", s2},
		{"HEAD~", s2},
		{"HEAD^", s2},
		{"HEAD~2", s1},
		{"HEAD^^", s1},
		{"HEAD~1^", s1},
		{"main~1", s2},
		{"remote/main~2", s1},
		{s3[:12] + "~2", s1},
	}
	for _, tc := range relCases {
		got, err := r1.resolveSnapshot(ctx, tc.ref)
		if err != nil {
			t.Fatalf("resolveSnapshot(%q) failed: %v", tc.ref, err)
		}
		if got != tc.want {
			t.Fatalf("resolveSnapshot(%q) = %s, want %s", tc.ref, got, tc.want)
		}
	}

	// Stepping past the root snapshot fails cleanly.
	if _, err := r1.resolveSnapshot(ctx, "HEAD~99"); err == nil || !strings.Contains(err.Error(), "no parent") {
		t.Fatalf("expected root overflow error for HEAD~99, got %v", err)
	}

	// 3. `Reset` accepts a 12-char short hash and `HEAD~1` directly!
	if _, err := r1.Reset(ctx, s2[:12], false, false); err != nil {
		t.Fatalf("Reset(s2[:12]): %v", err)
	}
	if r1.Info.Head != s2 {
		t.Fatalf("Head after Reset(short) = %s, want %s", r1.Info.Head, s2)
	}
	if _, err := r1.Reset(ctx, "HEAD~1", false, false); err != nil {
		t.Fatalf("Reset(HEAD~1): %v", err)
	}
	if r1.Info.Head != s1 {
		t.Fatalf("Head after Reset(HEAD~1) = %s, want %s", r1.Info.Head, s1)
	}

	// 4. Remote-only short hash resolution (second client hasn't pulled s4 yet).
	dir2 := t.TempDir()
	r2, err := Clone(ctx, remoteURI, dir2, "", view.FullSpec(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	// Reset r1 back to s3, add s4, push to remote.
	if _, err := r1.Reset(ctx, s3, false, false); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir1, "remote_only.txt", []byte("from r1\n"))
	s4 := mustSnap(t, r1, "v4 remote only")
	if err := r1.Push(ctx); err != nil {
		t.Fatal(err)
	}
	gotRemote, err := r2.resolveSnapshot(ctx, s4[:12])
	if err != nil || gotRemote != s4 {
		t.Fatalf("remote-only short hash resolve(%q) = %q, err=%v (want %s)", s4[:12], gotRemote, err, s4)
	}

	// 5. Ambiguous short hash prefix returns a clear ambiguity error.
	ambStore, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hA := strings.Repeat("a", 63) + "1"
	hB := strings.Repeat("a", 63) + "2"
	_, _ = ambStore.PutIfAbsent(ctx, "snapshots/"+hA+".json", strings.NewReader("{}"))
	_, _ = ambStore.PutIfAbsent(ctx, "snapshots/"+hB+".json", strings.NewReader("{}"))
	if _, matched, err := resolveSnapshotPrefix(ctx, ambStore, "aaaa", "aaaa"); !matched || err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error for 'aaaa', got matched=%v err=%v", matched, err)
	}
}

func TestRecordScannedEntryAndSameFinalEntryTreatEmptyKindAsFile(t *testing.T) {
	parentEmpty := manifest.Entry{Path: "README.md", Kind: "", Mode: 0o644, Size: 10, FileHash: "h1"}
	diskFile := manifest.Entry{Path: "README.md", Kind: "file", Mode: 0o644, Size: 10, FileHash: "h1"}
	parentView := manifest.Entry{Path: ".furl/views/code.view", Kind: "", Mode: 0o644, Size: 8, FileHash: "h2"}
	diskView := manifest.Entry{Path: ".furl/views/code.view", Kind: "file", Mode: 0o644, Size: 8, FileHash: "h2"}

	if !sameFinalEntry(&parentEmpty, &diskFile) {
		t.Fatal("sameFinalEntry must treat Kind:\"\" and Kind:\"file\" as equal")
	}

	m, err := view.NewMatcher(t.TempDir(), view.ViewSpec{Include: []string{"README.md"}})
	if err != nil {
		t.Fatal(err)
	}
	parentByPath := map[string]manifest.Entry{
		parentEmpty.Path: parentEmpty,
		parentView.Path:  parentView,
	}
	var out scanWorkerOut
	recordScannedEntry(diskFile.Path, diskFile, parentByPath, m, false, false, &out)
	recordScannedEntry(diskView.Path, diskView, parentByPath, m, false, false, &out)
	if len(out.changes) != 0 || len(out.collisions) != 0 {
		t.Fatalf("expected 0 changes/collisions when parent Kind is empty and disk Kind is 'file', got changes=%+v collisions=%v", out.changes, out.collisions)
	}
}

func TestResetForceRemovesUntrackedFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := Init(dir, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	writeFile(t, dir, "a.txt", []byte("a\n"))
	snap := mustSnap(t, r, "base")
	writeFile(t, dir, "untracked.txt", []byte("scratch\n"))
	if _, err := r.Reset(ctx, snap, false, false); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("reset over untracked-only tree should require --force, got %v", err)
	}
	res, err := r.Reset(ctx, snap, false, true)
	if err != nil {
		t.Fatalf("forced reset: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "untracked.txt")); !os.IsNotExist(err) {
		t.Fatalf("untracked file survived forced reset: err=%v", err)
	}
	if res.Discarded != 1 {
		t.Fatalf("discarded = %d, want 1 untracked file", res.Discarded)
	}
}
