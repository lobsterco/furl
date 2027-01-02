package pagetree

import (
	"testing"
)

func FuzzDecodePage(f *testing.F) {
	leaf, _ := EncodePage(&Page{Kind: KindLeaf, Leaves: []LeafRecord{{Key: []byte("a"), Value: []byte("1")}, {Key: []byte("b"), Value: []byte("2")}}})
	internal, _ := EncodePage(&Page{Kind: KindInternal, Children: []ChildRef{{FirstKey: []byte("a"), LastKey: []byte("m"), Hash: [32]byte{1}}, {FirstKey: []byte("n"), LastKey: []byte("z"), Hash: [32]byte{2}}}})
	f.Add(leaf)
	f.Add(internal)
	f.Add(leaf[:headerSize])
	f.Add([]byte(Magic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := DecodePage(data)
		if err != nil {
			return
		}
		again, eerr := EncodePage(p)
		if eerr != nil {
			t.Fatalf("decoded page failed to re-encode: %v", eerr)
		}
		if _, derr := DecodePage(again); derr != nil {
			t.Fatalf("re-encoded page failed to decode: %v", derr)
		}
	})
}
