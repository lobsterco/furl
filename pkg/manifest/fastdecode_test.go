package manifest

import (
	"encoding/json"
	"reflect"
	"testing"
)

func referenceDecode(t *testing.T, data []byte) (*Manifest, error) {
	t.Helper()
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func TestFastDecodeManifestParity(t *testing.T) {
	small := Manifest{
		Version:    Version,
		Kind:       KindLeaf,
		TotalFiles: 2,
		TotalBytes: 42,
		Entries: []Entry{
			{Path: "a.txt", Mode: 0o644, Size: 10, FileHash: "h1", Chunks: []string{"c1", "c2"}},
			{Path: "link", Kind: "symlink", LinkTarget: "../target"},
			{Path: "empty-chunks", Mode: 0o755, Size: 0, FileHash: "h2", Chunks: []string{}},
		},
	}
	root := Manifest{
		Version:    Version,
		Kind:       KindRoot,
		TotalFiles: 5000,
		TotalBytes: 123456,
		Pages: []PageRef{
			{FirstPath: "a", LastPath: "m", Hash: "p1", FileCount: 2048, TotalBytes: 52000},
			{FirstPath: "n", LastPath: "\xff", Hash: "p2", FileCount: 2952, TotalBytes: 71456},
		},
	}
	for _, m := range []Manifest{small, root, {Version: Version, Kind: KindLeaf}} {
		data, err := Encode(m)
		if err != nil {
			t.Fatal(err)
		}
		fast, ok := decodeManifestFast(data)
		if !ok {
			t.Fatalf("canonical manifest %+v did not take fast path (%s)", m, data)
		}
		ref, err := referenceDecode(t, data)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(fast, ref) {
			t.Fatalf("fast != reference\nfast=%#v\nref=%#v", fast, ref)
		}
		dec, err := Decode(data)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(dec, ref) {
			t.Fatalf("Decode != reference")
		}
		aliased, err := decodeManifest(append([]byte(nil), data...))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(aliased, ref) {
			t.Fatalf("aliased decodeManifest != reference")
		}
	}

	// Arbitrary key order and whitespace are still handled by the fast path.
	reordered := []byte(` {
		"pages" : [ ],
		"kind" : "leaf",
		"entries" : [ { "file_hash" : "h", "chunks" : [ "c1" ], "mode" : 420, "size" : 7, "kind" : "file", "path" : "x.go" } ],
		"version" : 1
	} `)
	fast, ok := decodeManifestFast(reordered)
	if !ok {
		t.Fatalf("reordered JSON should use fast path")
	}
	ref, err := referenceDecode(t, reordered)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fast, ref) {
		t.Fatalf("reordered fast != reference\nfast=%#v\nref=%#v", fast, ref)
	}
}

func TestFastDecodeFallbacksMatchEncodingJSON(t *testing.T) {
	cases := []struct {
		name string
		data string
		fast bool // whether the fast parser is expected to accept it
	}{
		{
			name: "escaped string",
			data: `{"version":1,"kind":"leaf","entries":[{"path":"a\u0026b","mode":420,"size":1,"file_hash":"h"}]}`,
			fast: false,
		},
		{
			name: "quote escape",
			data: `{"version":1,"kind":"leaf","entries":[{"path":"a\"b","mode":420,"size":1,"file_hash":"h"}]}`,
			fast: false,
		},
		{
			name: "unknown field",
			data: `{"version":1,"kind":"leaf","extra":{"nested":[1,2]},"entries":[]}`,
			fast: false,
		},
		{
			name: "duplicate key",
			data: `{"version":1,"version":1,"kind":"leaf","entries":[]}`,
			fast: false,
		},
		{
			name: "float number",
			data: `{"version":1,"kind":"leaf","entries":[{"path":"a","mode":420,"size":1.5,"file_hash":"h"}]}`,
			fast: false,
		},
		{
			name: "leading zero mode",
			data: `{"version":1,"kind":"leaf","entries":[{"path":"a","mode":007,"size":1,"file_hash":"h"}]}`,
			fast: false,
		},
		{
			name: "leading zero size",
			data: `{"version":1,"kind":"leaf","entries":[{"path":"a","mode":420,"size":007,"file_hash":"h"}]}`,
			fast: false,
		},
		{
			name: "leading zero version",
			data: `{"version":01,"kind":"leaf"}`,
			fast: false,
		},
		{
			name: "negative zero unsigned mode",
			data: `{"version":1,"kind":"leaf","entries":[{"path":"a","mode":-0,"size":1,"file_hash":"h"}]}`,
			fast: false,
		},
		{
			name: "negative leading zero total_bytes",
			data: `{"version":1,"kind":"leaf","total_bytes":-01}`,
			fast: false,
		},
		{
			name: "null arrays",
			data: `{"version":1,"kind":"leaf","entries":null,"pages":null}`,
			fast: true,
		},
		{
			name: "empty arrays",
			data: `{"version":1,"kind":"leaf","entries":[],"pages":[]}`,
			fast: true,
		},
		{
			name: "missing fields",
			data: `{"version":1}`,
			fast: true,
		},
		{
			name: "negative total bytes",
			data: `{"version":1,"kind":"leaf","total_bytes":-5}`,
			fast: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.data)
			_, fastOK := decodeManifestFast(data)
			if fastOK != tc.fast {
				t.Fatalf("fast path ok=%v, want %v", fastOK, tc.fast)
			}
			ref, refErr := referenceDecode(t, data)
			got, gotErr := Decode(data)
			if (refErr == nil) != (gotErr == nil) {
				t.Fatalf("error mismatch: reference=%v Decode=%v", refErr, gotErr)
			}
			if refErr == nil && !reflect.DeepEqual(got, ref) {
				t.Fatalf("Decode != reference\n got=%#v\n ref=%#v", got, ref)
			}
		})
	}

	for _, bad := range []string{`not json`, `{"version":1`, `{"version":1,"entries":[}`, `[]`, `{"version":1,}`} {
		if _, err := Decode([]byte(bad)); err == nil {
			t.Fatalf("Decode(%q) succeeded", bad)
		}
	}
}

func TestDecodeResultDoesNotAliasInput(t *testing.T) {
	data, err := Encode(Manifest{Version: Version, Kind: KindLeaf, Entries: []Entry{{Path: "abc.txt", Mode: 0o644, FileHash: "hash"}}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	for i := range data {
		if data[i] != ' ' {
			data[i] = ' '
		}
	}
	if m.Entries[0].Path != "abc.txt" || m.Entries[0].FileHash != "hash" {
		t.Fatalf("Decode aliased caller input: %+v", m.Entries[0])
	}
}

func FuzzDecodeManifestFast(f *testing.F) {
	seeds := []string{
		`{"version":1,"kind":"leaf"}`,
		`{"version":1,"kind":"root","pages":[{"first_path":"a","last_path":"b","hash":"h","file_count":1,"total_bytes":2}]}`,
		`{"version":1,"kind":"leaf","entries":[{"path":"a","kind":"file","mode":420,"size":1,"file_hash":"h","chunks":["c1","c2"]}]}`,
		`{"version":1,"kind":"leaf","entries":[{"path":"a\u0026b","mode":420,"size":1,"file_hash":"h"}]}`,
		`{"version":1,"kind":"leaf","entries":null}`,
		`{"version":1,"kind":"leaf","entries":[{"path":"a","mode":-1}]}`,
		`{"version":1,"kind":"leaf","entries":[{"path":"a","chunks":["x",]}]}`,
		`{"version":1,"kind":"leaf","entries":[{"path":"a","mode":007,"size":1,"file_hash":"h"}]}`,
		`{"version":1,"kind":"leaf","entries":[{"path":"a","mode":-0,"size":1,"file_hash":"h"}]}`,
		`{"version":1,"kind":"leaf","total_bytes":-01}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		// Must never panic, and whenever Decode succeeds the result must match
		// encoding/json's interpretation of the same bytes.
		got, err := Decode(data)
		if err != nil {
			return
		}
		var ref Manifest
		if jerr := json.Unmarshal(data, &ref); jerr != nil {
			t.Fatalf("Decode succeeded where encoding/json failed: %v", jerr)
		}
		if !reflect.DeepEqual(got, &ref) {
			t.Fatalf("Decode != encoding/json\n got=%#v\n ref=%#v", got, ref)
		}
		aliased, aerr := decodeManifest(data)
		if aerr != nil || !reflect.DeepEqual(aliased, &ref) {
			t.Fatalf("aliased decodeManifest mismatch: %v %#v", aerr, aliased)
		}
	})
}
