package chunk

import (
	"bytes"
	"context"
	"math/rand"
	"testing"

	"github.com/lobsterco/furl/internal/store"
)

func BenchmarkChunkReaderZeros(b *testing.B) {
	data := make([]byte, 16<<20)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := ChunkReader(bytes.NewReader(data), Options{}, func(_ [32]byte, _ []byte) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkChunkReaderIncompressible(b *testing.B) {
	data := make([]byte, 16<<20)
	_, _ = rand.New(rand.NewSource(9)).Read(data)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := ChunkReader(bytes.NewReader(data), Options{}, func(_ [32]byte, _ []byte) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPackWriteAndRead(b *testing.B) {
	ctx := context.Background()
	st, err := store.NewLocalFS(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	payload := bytes.Repeat([]byte("compress-this-chunk-payload-"), 4096) // ~112 KiB
	h := HashBytes(payload)
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w, err := NewPackWriter(st)
		if err != nil {
			b.Fatal(err)
		}
		if err := w.Add(h, payload); err != nil {
			b.Fatal(err)
		}
		if err := w.Flush(ctx); err != nil {
			b.Fatal(err)
		}
		p := w.Packs()[0]
		if _, err := ReadChunk(ctx, st, p.PackHash, p.Entries[0]); err != nil {
			b.Fatal(err)
		}
	}
}
