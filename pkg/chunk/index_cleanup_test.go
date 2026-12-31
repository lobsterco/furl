package chunk

import "testing"

func TestIndexCovers(t *testing.T) {
	idx := &Index{Packs: []IndexPack{{PackHash: "p1", Chunks: []PackEntry{{Hash: "a"}, {Hash: "b"}}}}}
	covered := map[string]struct{}{"a": {}, "b": {}, "c": {}}
	if !IndexCovers(idx, covered) {
		t.Fatal("IndexCovers = false, want true when every chunk is covered")
	}
	delete(covered, "b")
	if IndexCovers(idx, covered) {
		t.Fatal("IndexCovers = true, want false when a chunk is missing")
	}
}
