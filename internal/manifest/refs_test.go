package manifest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/store"
)

func TestRefLifecycle(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	ref := Ref{Snapshot: "snap-a", UpdatedAt: time.Unix(1, 0).UTC(), UpdatedBy: "tester"}
	etag, err := WriteRef(ctx, lf, "main", ref, "")
	if err != nil {
		t.Fatal(err)
	}
	got, gotETag, err := ReadRef(ctx, lf, "main")
	if err != nil {
		t.Fatal(err)
	}
	if got.Snapshot != "snap-a" || gotETag != etag {
		t.Fatalf("read back %+v etag=%q", got, gotETag)
	}

	if _, err := WriteRef(ctx, lf, "main", Ref{Snapshot: "snap-b"}, "stale-etag"); !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("stale write: want ErrPreconditionFailed, got %v", err)
	}
	if _, err := WriteRef(ctx, lf, "main", Ref{Snapshot: "snap-b"}, etag); err != nil {
		t.Fatal(err)
	}

	if _, err := WriteRef(ctx, lf, "bad//name", Ref{}, ""); !errors.Is(err, store.ErrInvalidKey) {
		t.Fatalf("invalid ref name: got %v", err)
	}

	if _, _, err := ReadRef(ctx, lf, "absent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("absent ref: got %v", err)
	}

	refs, err := ListBranches(ctx, lf)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs["main"].Snapshot != "snap-b" {
		t.Fatalf("branches = %+v", refs)
	}
}

func TestAncestryWalk(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	write := func(message string, parents ...string) string {
		hash, err := WriteSnapshot(ctx, lf, Snapshot{
			Version: 1, Parents: parents, Manifest: "m", CreatedAt: time.Unix(1, 0).UTC(), Author: "t", Message: message,
		})
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}

	root := write("root")
	mid := write("mid", root)
	tip := write("tip", mid)
	sibling := write("sibling", root)

	ok, err := IsAncestor(ctx, lf, root, tip)
	if err != nil || !ok {
		t.Fatalf("root should be an ancestor of tip: %v %v", ok, err)
	}
	ok, err = IsAncestor(ctx, lf, tip, root)
	if err != nil || ok {
		t.Fatalf("tip must not be an ancestor of root: %v %v", ok, err)
	}
	ok, err = IsAncestor(ctx, lf, mid, sibling)
	if err != nil || ok {
		t.Fatalf("mid must not be an ancestor of sibling: %v %v", ok, err)
	}
	ok, err = IsAncestor(ctx, lf, root, root)
	if err != nil || !ok {
		t.Fatalf("a snapshot is its own ancestor: %v %v", ok, err)
	}
	// An unknown ancestor is simply not an ancestor.
	if ok, err := IsAncestor(ctx, lf, "missing", tip); err != nil || ok {
		t.Fatalf("unknown ancestor: ok=%v err=%v", ok, err)
	}
	// An unknown descendant cannot be walked at all.
	if _, err := IsAncestor(ctx, lf, root, "missing"); err == nil {
		t.Fatal("expected an error for a missing descendant")
	}
}

func TestWalkPrefixInline(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entries := []Entry{
		{Path: "a/x.txt", Kind: "file", Mode: 0o644, FileHash: "a"},
		{Path: "a/y.txt", Kind: "file", Mode: 0o644, FileHash: "b"},
		{Path: "b/z.txt", Kind: "file", Mode: 0o644, FileHash: "c"},
	}
	built, err := Build(entries)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := PersistAll(ctx, lf, built)
	if err != nil {
		t.Fatal(err)
	}
	root, err := Load(ctx, lf, hash)
	if err != nil {
		t.Fatal(err)
	}
	got, err := WalkPrefix(ctx, lf, root, "a/")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("inline prefix walk = %d entries", len(got))
	}
	all, err := Entries(ctx, lf, root)
	if err != nil || len(all) != 3 {
		t.Fatalf("entries = %d, err = %v", len(all), err)
	}
}

func TestDecodeRejectsUnknownVersion(t *testing.T) {
	if _, err := Decode([]byte(`{"version":99,"kind":"root"}`)); err == nil {
		t.Fatal("expected an unsupported-version error")
	}
	if _, err := Decode([]byte(`not json`)); err == nil {
		t.Fatal("expected a decode error")
	}
}

func TestFindLCA(t *testing.T) {
	ctx := context.Background()
	lf, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(msg string, parents ...string) string {
		h, err := WriteSnapshot(ctx, lf, Snapshot{
			Version: 1, Parents: parents, Manifest: "m", CreatedAt: time.Unix(1, 0).UTC(), Author: "t", Message: msg,
		})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	root := write("root")
	a1 := write("a1", root)
	a2 := write("a2", a1)
	b1 := write("b1", root)
	merged := write("merged", a2, b1)
	b2 := write("b2", b1)
	orphan := write("orphan")

	got, err := FindLCA(ctx, lf, a2, b1)
	if err != nil || got != root {
		t.Fatalf("FindLCA(a2, b1) = %q, want %q (err=%v)", got, root, err)
	}
	// After merging b1 into a2, the LCA with b2 must advance from root to b1.
	got, err = FindLCA(ctx, lf, merged, b2)
	if err != nil || got != b1 {
		t.Fatalf("FindLCA(merged, b2) = %q, want %q (err=%v)", got, b1, err)
	}
	got, err = FindLCA(ctx, lf, a1, orphan)
	if err != nil || got != "" {
		t.Fatalf("FindLCA(disjoint) = %q, want empty (err=%v)", got, err)
	}
}
