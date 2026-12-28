package workspace

import (
	"os"
	"reflect"
	"testing"
)

func TestDirWalkCodecRoundTripAndCorruption(t *testing.T) {
	entries := map[string]DirWalkEntry{
		"/repo/data":    {MtimeNS: 123, Size: 4, Inode: 7, CtimeNS: 321, Names: []string{"l00", "l01"}},
		"/repo/data/l0": {MtimeNS: 456, Size: 2, Inode: 9, CtimeNS: 654},
	}
	blob := encodeDirWalk(entries)
	got, err := decodeDirWalk(blob)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, entries) {
		t.Fatalf("roundtrip mismatch:\ngot  %#v\nwant %#v", got, entries)
	}
	oldVersion := append([]byte(nil), blob...)
	oldVersion[8] = 1
	for _, bad := range [][]byte{
		nil,
		[]byte("badmagic"),
		oldVersion,
		blob[:len(blob)-1],
		append(append([]byte(nil), blob...), 1),
	} {
		if _, err := decodeDirWalk(bad); err == nil {
			t.Fatalf("corrupt dirwalk accepted: %d bytes", len(bad))
		}
	}

	db, err := OpenState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveDirWalk(entries); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.LoadDirWalk()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded, entries) {
		t.Fatalf("LoadDirWalk mismatch: %#v", loaded)
	}
	// Corruption is treated as an empty advisory cache.
	if err := os.WriteFile(db.dirWalkFile(), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty, err := db.LoadDirWalk()
	if err != nil || len(empty) != 0 {
		t.Fatalf("corrupt dirwalk load = %v err=%v, want empty", empty, err)
	}
}

func FuzzDecodeDirWalk(f *testing.F) {
	seed := encodeDirWalk(map[string]DirWalkEntry{
		"/repo/a": {MtimeNS: 1, Size: 2, Inode: 3, CtimeNS: 4, Names: []string{"b", "c"}},
	})
	f.Add(seed)
	f.Add([]byte("FURLDW01"))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodeDirWalk(data)
		if err != nil {
			return
		}
		again, err := decodeDirWalk(encodeDirWalk(got))
		if err != nil || !reflect.DeepEqual(got, again) {
			t.Fatalf("fuzz roundtrip mismatch: %v", err)
		}
	})
}
