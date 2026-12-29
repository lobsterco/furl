package history

import "testing"

func FuzzParseIndex(f *testing.F) {
	doc := IndexDoc{Version: IndexVersion, Packs: []IndexPack{{
		PackHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PackSize: 100,
		Entries: []Entry{{
			Key:       "commits/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.json",
			Kind:      KindCommit,
			Hash:      "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Offset:    PackHeaderLen,
			StoredLen: 10,
			RawLen:    10,
		}},
	}}}
	seed, _ := encodeIndexPayload(doc)
	f.Add(seed)
	doc.Packs[0].Entries = append(doc.Packs[0].Entries, Entry{
		Key:       "manifests/cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc.rcp",
		Kind:      KindRecipe,
		Hash:      "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		Offset:    64,
		StoredLen: 32,
		RawLen:    32,
	})
	recipeSeed, _ := encodeIndexPayload(doc)
	f.Add(recipeSeed)
	f.Add([]byte("not-an-index"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseIndex(data, nil)
		_, _ = ParseIndex(data, nil)
	})
}

func FuzzDecodePackFooter(f *testing.F) {
	f.Add([]byte("garbage"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = decodeFooter(data, nil)
	})
}
