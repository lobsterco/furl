package pagetree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
)

func makeRecords(n int) []LeafRecord {
	out := make([]LeafRecord, n)
	for i := range out {
		key := make([]byte, 8)
		binary.BigEndian.PutUint64(key, uint64(i))
		val := []byte(fmt.Sprintf("value-%06d-%s", i, bytes.Repeat([]byte("x"), 40)))
		out[i] = LeafRecord{Key: append([]byte("k"), key...), Value: val}
	}
	return out
}

func pageGetter(built *Built) (GetPage, map[[32]byte][]byte) {
	m := make(map[[32]byte][]byte, len(built.Pages))
	for _, p := range built.Pages {
		m[p.Hash] = p.Data
	}
	return func(h [32]byte) ([]byte, error) {
		d, ok := m[h]
		if !ok {
			return nil, fmt.Errorf("missing page %x", h[:4])
		}
		return d, nil
	}, m
}

func smallOpts() Options {
	return Options{LeafMinBytes: 400, LeafMaxBytes: 900, SplitMask: 3, InternalMaxBytes: 500}
}

func TestBuildLookupAndWalk(t *testing.T) {
	records := makeRecords(1000)
	built, err := Build(records, smallOpts())
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if built.Height < 2 {
		t.Fatalf("height = %d, want >=2", built.Height)
	}
	get, _ := pageGetter(built)
	for i, r := range records {
		v, ok, err := Lookup(get, built.Root, r.Key)
		if err != nil || !ok || !bytes.Equal(v, r.Value) {
			t.Fatalf("Lookup(%d): ok=%v err=%v", i, ok, err)
		}
	}
	if _, ok, err := Lookup(get, built.Root, []byte("missing")); err != nil || ok {
		t.Fatalf("Lookup missing: ok=%v err=%v", ok, err)
	}
	// Walk range subset.
	lo, hi := records[100].Key, records[250].Key
	var got []string
	if err := WalkRange(get, built.Root, lo, hi, func(k, v []byte) error {
		got = append(got, string(k))
		return nil
	}); err != nil {
		t.Fatalf("WalkRange: %v", err)
	}
	if len(got) != 150 || got[0] != string(lo) || got[len(got)-1] != string(records[249].Key) {
		t.Fatalf("WalkRange got %d entries (%q..%q)", len(got), first(got), last(got))
	}
	// WalkPrefix with prefix "k" visits all.
	count := 0
	if err := WalkPrefix(get, built.Root, []byte("k"), func(k, v []byte) error { count++; return nil }); err != nil {
		t.Fatalf("WalkPrefix: %v", err)
	}
	if count != len(records) {
		t.Fatalf("WalkPrefix count = %d, want %d", count, len(records))
	}
	// Build is deterministic.
	again, err := Build(records, smallOpts())
	if err != nil {
		t.Fatal(err)
	}
	if again.Root != built.Root || len(again.Pages) != len(built.Pages) {
		t.Fatal("build not deterministic")
	}
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}
func last(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

func TestRebuildSharesUnchangedPages(t *testing.T) {
	records := makeRecords(2000)
	opts := Options{LeafMinBytes: 1 << 10, LeafMaxBytes: 2 << 10, SplitMask: 7, InternalMaxBytes: 1 << 10}
	before, err := Build(records, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Change one record value and add one record at the end.
	mod := append([]LeafRecord(nil), records...)
	mod[1000].Value = append([]byte(nil), mod[1000].Value...)
	mod[1000].Value[0] ^= 0xff
	key := make([]byte, 9)
	binary.BigEndian.PutUint64(key[:8], uint64(99999))
	mod = append(mod, LeafRecord{Key: append([]byte("k"), key...), Value: []byte("new")})
	after, err := Build(mod, opts)
	if err != nil {
		t.Fatal(err)
	}
	oldPages := map[[32]byte]struct{}{}
	for _, p := range before.Pages {
		if p.Kind == KindLeaf {
			oldPages[p.Hash] = struct{}{}
		}
	}
	reused := 0
	total := 0
	for _, p := range after.Pages {
		if p.Kind == KindLeaf {
			total++
			if _, ok := oldPages[p.Hash]; ok {
				reused++
			}
		}
	}
	if total == 0 || reused*2 < total {
		t.Fatalf("leaf page reuse = %d/%d, want at least half shared", reused, total)
	}
}

func TestDecodePageRejectsCorrupt(t *testing.T) {
	leaf, err := EncodePage(&Page{Kind: KindLeaf, Leaves: []LeafRecord{{Key: []byte("a"), Value: []byte("1")}, {Key: []byte("b"), Value: []byte("2")}}})
	if err != nil {
		t.Fatal(err)
	}
	internal, err := EncodePage(&Page{Kind: KindInternal, Children: []ChildRef{{FirstKey: []byte("a"), LastKey: []byte("m"), Hash: [32]byte{1}}, {FirstKey: []byte("n"), LastKey: []byte("z"), Hash: [32]byte{2}}}})
	if err != nil {
		t.Fatal(err)
	}
	mut := func(src []byte, fn func([]byte) []byte) []byte {
		b := append([]byte(nil), src...)
		return fn(b)
	}
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", leaf[:headerSize-1]},
		{"bad magic", mut(leaf, func(b []byte) []byte { b[0] = 'X'; return b })},
		{"bad version", mut(leaf, func(b []byte) []byte { b[8] = 9; return b })},
		{"bad kind", mut(leaf, func(b []byte) []byte { b[12] = 7; return b })},
		{"flags set", mut(leaf, func(b []byte) []byte { b[13] = 1; return b })},
		{"reserved set", mut(leaf, func(b []byte) []byte { b[14] = 1; return b })},
		{"huge count", mut(leaf, func(b []byte) []byte { b[16], b[17], b[18], b[19] = 0xff, 0xff, 0xff, 0xff; return b })},
		{"trailing", append(append([]byte(nil), leaf...), 0)},
		{"truncated leaf value", leaf[:len(leaf)-1]},
		{"unsorted leaf", mut(leaf, func(b []byte) []byte {
			// swap keys "a" and "b" by flipping 'a'->'c'
			idx := bytes.Index(b, []byte("a"))
			b[idx] = 'c'
			return b
		})},
		{"unsorted internal", mut(internal, func(b []byte) []byte {
			// first child last key "m" -> "zz" (overlaps/after second first key "n")
			idx := bytes.Index(b, []byte("m"))
			b[idx] = 'z'
			b = append(b, 'z')
			return b
		})},
		{"bad child hash truncated", internal[:len(internal)-1]},
	}
	for _, tc := range cases {
		if _, derr := DecodePage(tc.data); derr == nil {
			t.Fatalf("DecodePage accepted %s", tc.name)
		} else if !errors.Is(derr, ErrCorruptPage) {
			t.Fatalf("DecodePage %s error %v does not wrap ErrCorruptPage", tc.name, derr)
		}
	}
	// Valid round trips.
	for _, raw := range [][]byte{leaf, internal} {
		p, err := DecodePage(raw)
		if err != nil {
			t.Fatalf("DecodePage valid: %v", err)
		}
		again, err := EncodePage(p)
		if err != nil || !bytes.Equal(again, raw) {
			t.Fatalf("round trip mismatch err=%v", err)
		}
	}
}

func TestBuildRejectsInvalidRecords(t *testing.T) {
	if _, err := Build(nil, Options{}); err == nil {
		t.Fatal("Build accepted empty tree")
	}
	for _, recs := range [][]LeafRecord{
		{{Key: []byte("b")}, {Key: []byte("a")}},
		{{Key: []byte("a")}, {Key: []byte("a")}},
		{{Key: nil}},
	} {
		if _, err := Build(recs, Options{}); err == nil {
			t.Fatalf("Build accepted %+v", recs)
		}
	}
}
