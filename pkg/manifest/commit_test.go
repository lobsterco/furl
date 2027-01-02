package manifest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lobsterco/furl/pkg/store"
)

func writeTestCommit(t *testing.T, ctx context.Context, st store.Store, msg string, parents ...string) string {
	t.Helper()
	h, err := WriteCommit(ctx, st, Commit{
		Version:   1,
		Parents:   parents,
		Manifest:  "m-" + msg,
		CreatedAt: time.Now().UTC(),
		Author:    "Test <test@example.com>",
		Message:   msg,
	})
	if err != nil {
		t.Fatalf("WriteCommit(%s): %v", msg, err)
	}
	return h
}

// TestIsAncestorLinearMergeCrissCrossAndDeep exercises Ancestry via Parents
// BFS only (commits no longer embed ancestor hints) across linear, merge,
// criss-cross, and deep histories.
func TestIsAncestorLinearMergeCrissCrossAndDeep(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Linear history: L0 <- L1 <- ... <- L300.
	const linearLen = 200
	linear := make([]string, linearLen)
	linear[0] = writeTestCommit(t, ctx, st, "L0")
	for i := 1; i < linearLen; i++ {
		linear[i] = writeTestCommit(t, ctx, st, fmt.Sprintf("L%d", i), linear[i-1])
	}
	tip := linear[linearLen-1]
	root := linear[0]
	checks := []struct {
		anc, desc string
		want      bool
	}{
		{root, tip, true},
		{tip, root, false},
		{linear[50], linear[100], true},
		{linear[100], linear[50], false},
		{linear[linearLen-2], tip, true},
		{tip, tip, true},
		{root, root, true},
	}
	for _, c := range checks {
		got, err := IsAncestor(ctx, st, c.anc, c.desc)
		if err != nil {
			t.Fatalf("IsAncestor(%s, %s): %v", c.anc, c.desc, err)
		}
		if got != c.want {
			t.Fatalf("IsAncestor(%s, %s) = %v, want %v", c.anc, c.desc, got, c.want)
		}
	}

	// Merge: root2 <- main1; root2 <- feat1 <- feat2; merge(main1, feat2).
	root2 := writeTestCommit(t, ctx, st, "root2")
	main1 := writeTestCommit(t, ctx, st, "main1", root2)
	feat1 := writeTestCommit(t, ctx, st, "feat1", root2)
	feat2 := writeTestCommit(t, ctx, st, "feat2", feat1)
	merge := writeTestCommit(t, ctx, st, "merge", main1, feat2)
	for _, anc := range []string{root2, main1, feat1, feat2, merge} {
		ok, err := IsAncestor(ctx, st, anc, merge)
		if err != nil || !ok {
			t.Fatalf("IsAncestor(%s, merge) = (%v, %v), want true", anc, ok, err)
		}
	}
	if ok, err := IsAncestor(ctx, st, merge, feat2); err != nil || ok {
		t.Fatalf("IsAncestor(merge, feat2) = (%v, %v), want false", ok, err)
	}
	if ok, err := IsAncestor(ctx, st, feat1, main1); err != nil || ok {
		t.Fatalf("IsAncestor(feat1, main1) = (%v, %v), want false (sibling branch)", ok, err)
	}

	// Criss-cross: X(root3), Y(root3), A(X, Y), B(Y, X).
	root3 := writeTestCommit(t, ctx, st, "root3")
	x := writeTestCommit(t, ctx, st, "cx", root3)
	y := writeTestCommit(t, ctx, st, "cy", root3)
	a := writeTestCommit(t, ctx, st, "cA", x, y)
	b := writeTestCommit(t, ctx, st, "cB", y, x)
	for _, anc := range []string{root3, x, y} {
		for _, desc := range []string{a, b} {
			ok, err := IsAncestor(ctx, st, anc, desc)
			if err != nil || !ok {
				t.Fatalf("IsAncestor(%s, %s) = (%v, %v), want true", anc, desc, ok, err)
			}
		}
	}
	for _, pair := range [][2]string{{x, y}, {y, x}, {a, b}, {b, a}} {
		ok, err := IsAncestor(ctx, st, pair[0], pair[1])
		if err != nil || ok {
			t.Fatalf("IsAncestor(%s, %s) = (%v, %v), want false", pair[0], pair[1], ok, err)
		}
	}

	// Unrelated histories share no ancestor.
	island := writeTestCommit(t, ctx, st, "island")
	if ok, err := IsAncestor(ctx, st, island, a); err != nil || ok {
		t.Fatalf("IsAncestor(island, a) = (%v, %v), want false", ok, err)
	}

	// A missing descendant surfaces the read error.
	if _, err := IsAncestor(ctx, st, root, "missing-descendant"); err == nil {
		t.Fatal("IsAncestor with missing descendant succeeded, want error")
	}
}

// TestFindLCALinearMergeAndEdgeCases complements the criss-cross/stack LCA
// tests with linear, merge, and empty/identical inputs.
func TestFindLCALinearMergeAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := writeTestCommit(t, ctx, st, "lca-root")
	main1 := writeTestCommit(t, ctx, st, "lca-main1", root)
	main2 := writeTestCommit(t, ctx, st, "lca-main2", main1)
	feat1 := writeTestCommit(t, ctx, st, "lca-feat1", root)
	merge := writeTestCommit(t, ctx, st, "lca-merge", main2, feat1)

	if got, err := FindLCA(ctx, st, "", main2); err != nil || got != "" {
		t.Fatalf("FindLCA(empty, x) = (%q, %v), want empty", got, err)
	}
	if got, err := FindLCA(ctx, st, main2, main2); err != nil || got != main2 {
		t.Fatalf("FindLCA(x, x) = (%q, %v), want %s", got, err, main2)
	}
	if got, err := FindLCA(ctx, st, main1, main2); err != nil || got != main1 {
		t.Fatalf("FindLCA(main1, main2) = (%q, %v), want %s", got, err, main1)
	}
	if got, err := FindLCA(ctx, st, main2, main1); err != nil || got != main1 {
		t.Fatalf("FindLCA(main2, main1) = (%q, %v), want %s", got, err, main1)
	}
	if got, err := FindLCA(ctx, st, feat1, main2); err != nil || got != root {
		t.Fatalf("FindLCA(feat1, main2) = (%q, %v), want %s", got, err, root)
	}
	if got, err := FindLCA(ctx, st, merge, feat1); err != nil || got != feat1 {
		t.Fatalf("FindLCA(merge, feat1) = (%q, %v), want %s", got, err, feat1)
	}
	if got, err := FindLCA(ctx, st, merge, main2); err != nil || got != main2 {
		t.Fatalf("FindLCA(merge, main2) = (%q, %v), want %s", got, err, main2)
	}
}

func TestFindLCACrissCrossDeterministicAndSymmetric(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := writeTestCommit(t, ctx, st, "root")
	x := writeTestCommit(t, ctx, st, "x", root)
	y := writeTestCommit(t, ctx, st, "y", root)
	a := writeTestCommit(t, ctx, st, "A", x, y) // merge(X, Y)
	b := writeTestCommit(t, ctx, st, "B", y, x) // merge(Y, X)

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
	root := writeTestCommit(t, ctx, st, "root")
	x1 := writeTestCommit(t, ctx, st, "x1", root)
	x2 := writeTestCommit(t, ctx, st, "x2", x1)
	y1 := writeTestCommit(t, ctx, st, "y1", root)
	a := writeTestCommit(t, ctx, st, "A", x2, y1)
	y2 := writeTestCommit(t, ctx, st, "y2", y1)
	x3 := writeTestCommit(t, ctx, st, "x3", x2)
	b := writeTestCommit(t, ctx, st, "B", y2, x3)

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
	m1 := writeTestCommit(t, ctx, st, "M1")
	m2 := writeTestCommit(t, ctx, st, "M2", m1)
	a1 := writeTestCommit(t, ctx, st, "A1", m2)
	a2 := writeTestCommit(t, ctx, st, "A2", a1)
	m3 := writeTestCommit(t, ctx, st, "M3", m2, a2)
	a3 := writeTestCommit(t, ctx, st, "A3", a2)
	b1 := writeTestCommit(t, ctx, st, "B1", a3)
	b2 := writeTestCommit(t, ctx, st, "B2", b1)
	// B1 was forked off A2 originally; make explicit chain B1(A2) -> B2 -> B3(B2, A3)
	// so that B2's ancestry includes A2 via B1.
	b1 = writeTestCommit(t, ctx, st, "B1b", a2)
	b2 = writeTestCommit(t, ctx, st, "B2b", b1)
	b3 := writeTestCommit(t, ctx, st, "B3", b2, a3)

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

func TestFindLCAStackedPRMergeDiamond(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Three-commit stack: R <- C1 <- C2 <- C3, main merges the stack tip
	// (M_main = merge(R, C3)), and a divergent child D1 sits on C1.
	// The LCA of (M_main, D1) must be C1 — never R, even though R is one hop
	// from M_main and two hops from D1 while C1 is three hops from M_main.
	r := writeTestCommit(t, ctx, st, "R")
	c1 := writeTestCommit(t, ctx, st, "C1", r)
	c2 := writeTestCommit(t, ctx, st, "C2", c1)
	c3 := writeTestCommit(t, ctx, st, "C3", c2)
	mMain := writeTestCommit(t, ctx, st, "M_main", r, c3)
	d1 := writeTestCommit(t, ctx, st, "D1", c1)

	got, err := FindLCA(ctx, st, mMain, d1)
	if err != nil {
		t.Fatal(err)
	}
	if got != c1 {
		t.Fatalf("FindLCA(M_main, D1) = %s, want C1=%s (never R=%s)", got, c1, r)
	}
	got, err = FindLCA(ctx, st, d1, mMain)
	if err != nil {
		t.Fatal(err)
	}
	if got != c1 {
		t.Fatalf("FindLCA(D1, M_main) = %s, want C1=%s (never R=%s)", got, c1, r)
	}

	// Two-commit stack: R <- C1 <- C2, M_main = merge(R, C2), D1 <- C1.
	r2 := writeTestCommit(t, ctx, st, "R2")
	x1 := writeTestCommit(t, ctx, st, "X1", r2)
	x2 := writeTestCommit(t, ctx, st, "X2", x1)
	mMain2 := writeTestCommit(t, ctx, st, "M_main2", r2, x2)
	d2 := writeTestCommit(t, ctx, st, "D2", x1)

	got, err = FindLCA(ctx, st, mMain2, d2)
	if err != nil {
		t.Fatal(err)
	}
	if got != x1 {
		t.Fatalf("FindLCA(M_main2, D2) = %s, want X1=%s (never R2=%s)", got, x1, r2)
	}
	got, err = FindLCA(ctx, st, d2, mMain2)
	if err != nil {
		t.Fatal(err)
	}
	if got != x1 {
		t.Fatalf("FindLCA(D2, M_main2) = %s, want X1=%s (never R2=%s)", got, x1, r2)
	}
}
