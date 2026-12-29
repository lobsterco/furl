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
