package workspace

import (
	"bytes"
	"reflect"
	"testing"
)

func FuzzParseStatRecord(f *testing.F) {
	row := StatRow{
		CheckoutID: "c",
		Path:       "a/b.txt",
		MtimeNS:    1,
		CtimeNS:    2,
		Size:       3,
		Inode:      4,
		Mode:       0o644,
		FileHash:   "hash",
		Chunks:     []string{"c1", "c2"},
	}
	f.Add(encodeStatRecord(nil, &row))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, rec []byte) {
		v, ok := parseStatRecord(rec)
		if !ok {
			return
		}
		arena := &stringArena{blockSize: 8}
		parsedRow := statRowFromView(v, "c", false, true, arena)
		rec2 := encodeStatRecord(nil, &parsedRow)
		v2, ok := parseStatRecord(rec2)
		if !ok {
			t.Fatalf("re-encoded stat record failed to parse")
		}
		if !bytes.Equal(v2.path, v.path) || v2.mtimeNS != v.mtimeNS || v2.ctimeNS != v.ctimeNS ||
			v2.size != v.size || v2.inode != v.inode || v2.mode != v.mode {
			t.Fatalf("stat record roundtrip metadata mismatch")
		}
		if !reflect.DeepEqual(v2.chunksInto(&stringArena{blockSize: 8}), v.chunksInto(&stringArena{blockSize: 8})) {
			t.Fatalf("stat record roundtrip chunks mismatch")
		}
	})
}
