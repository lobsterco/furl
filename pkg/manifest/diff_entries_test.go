package manifest

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"github.com/lobsterco/furl/pkg/store"
)

func TestDiffEntriesMatchesDiffManifests(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		count int
	}{
		{"inline", 20},
		{"paged", InlineMaxEntries + 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := mkEntries(tc.count)
			sort.Slice(before, func(i, j int) bool { return before[i].Path < before[j].Path })
			after := make([]Entry, 0, len(before)+2)
			for i, e := range before {
				switch i {
				case 0:
					// deleted: omit
					continue
				case 1:
					e.FileHash = "modified"
					e.Size++
				case 2:
					e.Mode = 0o755
				}
				after = append(after, e)
			}
			after = append(after,
				Entry{Path: "zz-new-a.txt", Kind: "file", Mode: 0o644, Size: 1, FileHash: "zz1"},
				Entry{Path: "zz-new-b.txt", Kind: "file", Mode: 0o644, Size: 2, FileHash: "zz2"},
			)
			sort.Slice(after, func(i, j int) bool { return after[i].Path < after[j].Path })

			lf, err := store.NewLocalFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ba, err := Build(before)
			if err != nil {
				t.Fatal(err)
			}
			bb, err := Build(after)
			if err != nil {
				t.Fatal(err)
			}
			ha, err := PersistAll(ctx, lf, ba)
			if err != nil {
				t.Fatal(err)
			}
			hb, err := PersistAll(ctx, lf, bb)
			if err != nil {
				t.Fatal(err)
			}
			ra, err := Load(ctx, lf, ha)
			if err != nil {
				t.Fatal(err)
			}
			rb, err := Load(ctx, lf, hb)
			if err != nil {
				t.Fatal(err)
			}
			want, err := DiffManifests(ctx, lf, ra, rb, ha, hb)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DiffEntries(before, after)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("DiffEntries mismatch:\ngot  %+v\nwant %+v", got, want)
			}
			identical, err := DiffEntries(before, before)
			if err != nil {
				t.Fatal(err)
			}
			if len(identical) != 0 {
				t.Fatalf("identical entries diff = %+v, want none", identical)
			}
		})
	}
}

func TestDiffEntriesKindNormalizationAndSymlink(t *testing.T) {
	a := []Entry{{Path: "a.txt", Kind: "", Mode: 0o644, Size: 3, FileHash: "abc"}}
	b := []Entry{{Path: "a.txt", Kind: "file", Mode: 0o644, Size: 3, FileHash: "abc"}}
	got, err := DiffEntries(a, b)
	if err != nil || len(got) != 0 {
		t.Fatalf("normalized kind diff = %+v err=%v, want none", got, err)
	}
	oldLink := Entry{Path: "l", Kind: "symlink", Mode: 0o777, Size: 2, FileHash: "hh", LinkTarget: "old"}
	newLink := oldLink
	newLink.LinkTarget = "new"
	got, err = DiffEntries([]Entry{oldLink}, []Entry{newLink})
	if err != nil || len(got) != 1 || got[0].Kind != ChangeModified {
		t.Fatalf("symlink target diff = %+v err=%v", got, err)
	}
	if got, err := DiffEntries(nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty diff = %+v err=%v", got, err)
	}
}

func TestDiffEntriesRejectsUnsortedAndDuplicate(t *testing.T) {
	a := Entry{Path: "a.txt", Kind: "file", Size: 1, FileHash: "a"}
	b := Entry{Path: "b.txt", Kind: "file", Size: 2, FileHash: "b"}
	if _, err := DiffEntries([]Entry{b, a}, nil); err == nil {
		t.Fatal("expected unsorted old entries error")
	}
	if _, err := DiffEntries(nil, []Entry{a, a}); err == nil {
		t.Fatal("expected duplicate new entries error")
	}
	if _, err := DiffEntries([]Entry{a, b}, []Entry{a, b}); err != nil {
		t.Fatalf("sorted unique diff: %v", err)
	}
}
