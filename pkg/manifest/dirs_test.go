package manifest

import (
	"reflect"
	"testing"
)

func TestBuildDirIndexStructureAndOrdering(t *testing.T) {
	entries := []Entry{
		{Path: ".furl/views/ci.view", Mode: 0o644, FileHash: "v"},
		{Path: "README.md", Mode: 0o644, Size: 4, FileHash: "r"},
		{Path: "a.txt", Mode: 0o644, Size: 1, FileHash: "a"},
		{Path: "pkg/b.go", Mode: 0o644, Size: 2, FileHash: "b"},
		{Path: "pkg/sub/c.go", Mode: 0o644, Size: 3, FileHash: "c"},
		{Path: "pkg/z.txt", Mode: 0o755, Size: 5, FileHash: "z"},
		{Path: "pkg/link", Kind: "symlink", LinkTarget: "a.txt"},
	}
	// Deliberately unsorted: BuildDirIndex sorts per-directory children itself.
	idx := BuildDirIndex("mh", entries)
	if idx.Version != DirIndexVersion || idx.ManifestHash != "mh" || idx.TotalFiles != len(entries) {
		t.Fatalf("header = %+v", idx)
	}
	if idx.TotalBytes != 15 || idx.ReadmePath != "README.md" || len(idx.Views) != 1 || idx.Views[0] != ".furl/views/ci.view" {
		t.Fatalf("summary = %+v", idx)
	}
	wantRoot := []DirChild{
		{Name: ".furl/", Path: ".furl", Kind: "dir", Size: 0, Files: 1},
		{Name: "pkg/", Path: "pkg", Kind: "dir", Size: 10, Files: 4},
		{Name: "README.md", Path: "README.md", Kind: "file", Size: 4},
		{Name: "a.txt", Path: "a.txt", Kind: "file", Size: 1},
	}
	if !reflect.DeepEqual(idx.Dirs[""], wantRoot) {
		t.Fatalf("root children = %+v\nwant %+v", idx.Dirs[""], wantRoot)
	}
	wantPkg := []DirChild{
		{Name: "sub/", Path: "pkg/sub", Kind: "dir", Size: 3, Files: 1},
		{Name: "b.go", Path: "pkg/b.go", Kind: "file", Size: 2},
		{Name: "link", Path: "pkg/link", Kind: "symlink", Size: 0},
		{Name: "z.txt", Path: "pkg/z.txt", Kind: "file", Size: 5},
	}
	if !reflect.DeepEqual(idx.Dirs["pkg"], wantPkg) {
		t.Fatalf("pkg children = %+v\nwant %+v", idx.Dirs["pkg"], wantPkg)
	}
	if got := idx.Dirs["pkg/sub"]; len(got) != 1 || got[0].Name != "c.go" || got[0].Size != 3 {
		t.Fatalf("pkg/sub children = %+v", got)
	}
	if got := idx.Dirs[".furl/views"]; len(got) != 1 || got[0].Name != "ci.view" {
		t.Fatalf(".furl/views children = %+v", got)
	}
}
