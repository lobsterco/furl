package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/lobsterco/furl/internal/store"
)

func writeTestSnapshot(t *testing.T, ctx context.Context, st store.Store, msg string, parents ...string) string {
	t.Helper()
	h, err := WriteSnapshot(ctx, st, Snapshot{
		Version:   1,
		Parents:   parents,
		Manifest:  "m-" + msg,
		CreatedAt: time.Now().UTC(),
		Author:    "Test <test@example.com>",
		Message:   msg,
	})
	if err != nil {
		t.Fatalf("WriteSnapshot(%s): %v", msg, err)
	}
	return h
}

func TestFindLCACrissCrossDeterministicAndSymmetric(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := writeTestSnapshot(t, ctx, st, "root")
	x := writeTestSnapshot(t, ctx, st, "x", root)
	y := writeTestSnapshot(t, ctx, st, "y", root)
	a := writeTestSnapshot(t, ctx, st, "A", x, y) // merge(X, Y)
	b := writeTestSnapshot(t, ctx, st, "B", y, x) // merge(Y, X)

	ab, err := FindLCA(ctx, st, a, b)
	if err != nil {
		t.Fatal(err)
	}
	ba, err := FindLCA(ctx, st, b, a)
	if err != nil {
		t.Fatal(err)
	}
	if ab != ba {
		t.Fatalf("FindLCA not symmetric on criss-cross: FindLCA(A,B)=%s FindLCA(B,A)=%s", ab, ba)
	}
	if ab != x && ab != y {
		t.Fatalf("FindLCA(A,B) = %s, want one of {X=%s, Y=%s} (never root=%s)", ab, x, y, root)
	}
}

func TestFindLCAAsymmetricCrissCrossAndStackedSyncs(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Asymmetric criss-cross: X has 2 extra commits on one side, Y has 1.
	root := writeTestSnapshot(t, ctx, st, "root")
	x1 := writeTestSnapshot(t, ctx, st, "x1", root)
	x2 := writeTestSnapshot(t, ctx, st, "x2", x1)
	y1 := writeTestSnapshot(t, ctx, st, "y1", root)
	a := writeTestSnapshot(t, ctx, st, "A", x2, y1)
	y2 := writeTestSnapshot(t, ctx, st, "y2", y1)
	x3 := writeTestSnapshot(t, ctx, st, "x3", x2)
	b := writeTestSnapshot(t, ctx, st, "B", y2, x3)

	ab, err := FindLCA(ctx, st, a, b)
	if err != nil {
		t.Fatal(err)
	}
	ba, err := FindLCA(ctx, st, b, a)
	if err != nil {
		t.Fatal(err)
	}
	if ab != ba {
		t.Fatalf("asymmetric criss-cross FindLCA not symmetric: A,B=%s B,A=%s", ab, ba)
	}
	if ab != x2 && ab != y1 {
		t.Fatalf("asymmetric criss-cross LCA = %s, want one of {x2=%s, y1=%s}", ab, x2, y1)
	}
	if ab == root {
		t.Fatalf("non-maximal root must never win over a maximal common ancestor")
	}

	// Deep 3-level stack with repeated merge-forward syncs.
	// M1 -> M2 -> M3(M2, A2)
	// A1 -> A2 -> A3
	// B1 -> B2 -> B3(B2, A3)
	m1 := writeTestSnapshot(t, ctx, st, "M1")
	m2 := writeTestSnapshot(t, ctx, st, "M2", m1)
	a1 := writeTestSnapshot(t, ctx, st, "A1", m2)
	a2 := writeTestSnapshot(t, ctx, st, "A2", a1)
	m3 := writeTestSnapshot(t, ctx, st, "M3", m2, a2)
	a3 := writeTestSnapshot(t, ctx, st, "A3", a2)
	b1 := writeTestSnapshot(t, ctx, st, "B1", a3)
	b2 := writeTestSnapshot(t, ctx, st, "B2", b1)
	// B1 was forked off A2 originally; make explicit chain B1(A2) -> B2 -> B3(B2, A3)
	// so that B2's ancestry includes A2 via B1.
	b1 = writeTestSnapshot(t, ctx, st, "B1b", a2)
	b2 = writeTestSnapshot(t, ctx, st, "B2b", b1)
	b3 := writeTestSnapshot(t, ctx, st, "B3", b2, a3)

	got, err := FindLCA(ctx, st, m3, b2)
	if err != nil {
		t.Fatal(err)
	}
	if got != a2 {
		t.Fatalf("FindLCA(M3, B2) = %s, want A2=%s", got, a2)
	}
	got, err = FindLCA(ctx, st, b2, m3)
	if err != nil {
		t.Fatal(err)
	}
	if got != a2 {
		t.Fatalf("FindLCA(B2, M3) = %s, want A2=%s", got, a2)
	}
	got, err = FindLCA(ctx, st, a3, b3)
	if err != nil {
		t.Fatal(err)
	}
	if got != a3 {
		t.Fatalf("FindLCA(A3, B3) = %s, want A3=%s", got, a3)
	}
	got, err = FindLCA(ctx, st, b3, a3)
	if err != nil {
		t.Fatal(err)
	}
	if got != a3 {
		t.Fatalf("FindLCA(B3, A3) = %s, want A3=%s", got, a3)
	}
}
