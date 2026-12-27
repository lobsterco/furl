package repo

import (
	"fmt"
	"strings"
	"testing"
)

func TestScanArenaSpansBlocksAndKeepsOldViews(t *testing.T) {
	a := newScanArena()
	var kept, want []string
	payload := strings.Repeat("p", 1000)
	for i := 0; i < 600; i++ {
		src := []byte(fmt.Sprintf("%s-%04d", payload, i))
		kept = append(kept, a.copyBytes(src))
		want = append(want, string(src))
	}
	parent := "deep/" + strings.Repeat("segment/", 20)
	for i := 0; i < 1500; i++ {
		name := fmt.Sprintf("file-%05d-%s", i, strings.Repeat("n", 40))
		kept = append(kept, a.joinPath(parent, name))
		want = append(want, parent+"/"+name)
	}
	// A single allocation larger than a block must still work.
	huge := strings.Repeat("h", defaultScanArenaBlock+17)
	kept = append(kept, a.copyBytes([]byte(huge)))
	want = append(want, huge)
	for i := range kept {
		if kept[i] != want[i] {
			t.Fatalf("arena value %d corrupted after block churn", i)
		}
	}
	if got := a.joinPath("", "root.txt"); got != "root.txt" {
		t.Fatalf("root joinPath = %q", got)
	}
	if got := a.copyBytes(nil); got != "" {
		t.Fatalf("empty copyBytes = %q", got)
	}
}
