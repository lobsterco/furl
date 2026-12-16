package hub

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/lobsterco/furl/internal/hub/db"
)

func TestHubTemplatesAlwaysUseCacheBustedStaticURL(t *testing.T) {
	entries, err := fs.ReadDir(templatesFS, "templates")
	if err != nil {
		t.Fatalf("ReadDir templates: %v", err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(templatesFS, "templates/"+ent.Name())
		if err != nil {
			t.Fatalf("ReadFile %s: %v", ent.Name(), err)
		}
		src := string(raw)
		for _, bad := range []string{`href="/static/hub.css"`, `src="/static/hub.js"`, `src="/static/theme.js"`, `src="/static/htmx.min.js"`} {
			if strings.Contains(src, bad) {
				t.Fatalf("template %s contains unversioned static asset reference %q; include ?v=", ent.Name(), bad)
			}
		}
	}
}

func TestResolveCompareStoreCacheVersionNamespacesByDeployRevision(t *testing.T) {
	t.Setenv("K_REVISION", "furl-hub-00042-xyz")
	t.Setenv("HUB_BUILD_SHA", "deadbeef1234")
	if got := resolveCompareStoreCacheVersion(); got != "v2-furl-hub-00042-xyz" {
		t.Fatalf("K_REVISION cache version = %q, want v2-furl-hub-00042-xyz", got)
	}

	t.Setenv("K_REVISION", "")
	t.Setenv("HUB_BUILD_SHA", "../bad/sha! 1234")
	if got := resolveCompareStoreCacheVersion(); got != "v2-badsha1234" {
		t.Fatalf("sanitized HUB_BUILD_SHA cache version = %q, want v2-badsha1234", got)
	}
}

func TestBuildPRStackFanOutTreeStableAcrossSiblings(t *testing.T) {
	// Linear stack: main <- #1 <- #2 <- #3
	linear := []db.PullRequest{
		{Number: 1, HeadBranch: "feat/a", BaseBranch: "main", State: "open"},
		{Number: 2, HeadBranch: "feat/b", BaseBranch: "feat/a", State: "open"},
		{Number: 3, HeadBranch: "feat/c", BaseBranch: "feat/b", State: "open"},
	}
	for i := range linear {
		st := buildPRStack(linear, &linear[i])
		if st == nil {
			t.Fatalf("linear PR #%d stack = nil", linear[i].Number)
		}
		if st.IsTree {
			t.Fatalf("linear PR #%d IsTree = true, want false", linear[i].Number)
		}
		if len(st.Nodes) != 3 {
			t.Fatalf("linear PR #%d nodes = %d, want 3", linear[i].Number, len(st.Nodes))
		}
	}

	// Fan-out tree:
	//   main
	//    └─ #1 feat/a
	//        ├─ #2 feat/b
	//        │  └─ #4 feat/d
	//        └─ #3 feat/c
	tree := []db.PullRequest{
		{Number: 1, HeadBranch: "feat/a", BaseBranch: "main", State: "open"},
		{Number: 2, HeadBranch: "feat/b", BaseBranch: "feat/a", State: "open"},
		{Number: 3, HeadBranch: "feat/c", BaseBranch: "feat/a", State: "open"},
		{Number: 4, HeadBranch: "feat/d", BaseBranch: "feat/b", State: "open"},
	}
	wantOrder := []int{1, 2, 4, 3}
	wantDepth := []int{0, 1, 2, 1}
	wantParent := []int{0, 1, 2, 1}
	wantPrefix := []string{"└─ ", "   ├─ ", "   │  └─ ", "   └─ "}

	for i := range tree {
		cur := tree[i]
		st := buildPRStack(tree, &cur)
		if st == nil {
			t.Fatalf("tree PR #%d stack = nil", cur.Number)
		}
		if !st.IsTree {
			t.Fatalf("tree PR #%d IsTree = false, want true", cur.Number)
		}
		if st.RootBranch != "main" {
			t.Fatalf("tree PR #%d RootBranch = %q, want main", cur.Number, st.RootBranch)
		}
		if len(st.Nodes) != len(wantOrder) {
			t.Fatalf("tree PR #%d len(Nodes) = %d, want %d", cur.Number, len(st.Nodes), len(wantOrder))
		}
		for j, n := range st.Nodes {
			if n.Number != wantOrder[j] || n.Depth != wantDepth[j] || n.ParentNumber != wantParent[j] || n.TreePrefix != wantPrefix[j] {
				t.Fatalf("viewing PR #%d node[%d] = (#%d depth=%d parent=%d prefix=%q), want (#%d depth=%d parent=%d prefix=%q)",
					cur.Number, j, n.Number, n.Depth, n.ParentNumber, n.TreePrefix,
					wantOrder[j], wantDepth[j], wantParent[j], wantPrefix[j])
			}
			if n.IsCurrent != (n.Number == cur.Number) {
				t.Fatalf("viewing PR #%d node #%d IsCurrent=%v", cur.Number, n.Number, n.IsCurrent)
			}
		}
	}

	// Duplicate head_branch under the same parent must never drop current or
	// falsely set IsTree = true when deduplicated to a single child.
	dupSameParent := []db.PullRequest{
		{Number: 1, HeadBranch: "feat/a", BaseBranch: "main", State: "open"},
		{Number: 2, HeadBranch: "feat/b", BaseBranch: "feat/a", State: "open"},
		{Number: 3, HeadBranch: "feat/b", BaseBranch: "feat/a", State: "open"},
	}
	st3 := buildPRStack(dupSameParent, &dupSameParent[2])
	if st3 == nil {
		t.Fatal("dupSameParent PR #3 stack = nil")
	}
	if st3.IsTree {
		t.Fatalf("dupSameParent PR #3 IsTree = true, want false after duplicate head dedup")
	}
	foundCurrent := false
	for _, n := range st3.Nodes {
		if n.Number == 3 && n.IsCurrent {
			foundCurrent = true
		}
	}
	if !foundCurrent {
		t.Fatalf("dupSameParent PR #3 missing from its own stack nodes: %+v", st3.Nodes)
	}

	// Cross-branch duplicate head_branch in a fan-out tree must keep current
	// (#5) present even after sibling subtree visits #4 with the same head.
	dupCross := []db.PullRequest{
		{Number: 1, HeadBranch: "feat/a", BaseBranch: "main", State: "open"},
		{Number: 2, HeadBranch: "feat/b", BaseBranch: "feat/a", State: "open"},
		{Number: 3, HeadBranch: "feat/c", BaseBranch: "feat/a", State: "open"},
		{Number: 4, HeadBranch: "feat/shared", BaseBranch: "feat/b", State: "open"},
		{Number: 5, HeadBranch: "feat/shared", BaseBranch: "feat/c", State: "open"},
	}
	st5 := buildPRStack(dupCross, &dupCross[4])
	if st5 == nil {
		t.Fatal("dupCross PR #5 stack = nil")
	}
	found5 := false
	for _, n := range st5.Nodes {
		if n.Number == 5 && n.IsCurrent {
			found5 = true
		}
	}
	if !found5 {
		t.Fatalf("dupCross PR #5 dropped from its own stack nodes: %+v", st5.Nodes)
	}
}
