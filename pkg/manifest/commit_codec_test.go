package manifest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func commitTestHash(tag string) string {
	var d [32]byte
	for i := range d {
		d[i] = byte(i) + byte(len(tag))
	}
	copy(d[:], tag)
	return hex.EncodeToString(d[:])
}

func commitCodecTestCommit() Commit {
	return Commit{
		Version:     1,
		Parents:     []string{commitTestHash("p1"), commitTestHash("p2")},
		Manifest:    commitTestHash("manifest"),
		CreatedAt:   time.Date(2026, 12, 29, 12, 34, 56, 123456789, time.UTC),
		Author:      "Taylor Sather <t@example.com>",
		AuthorName:  "Taylor Sather",
		AuthorEmail: "t@example.com",
		Message:     "commit message\n\nbody with unicode: ✓\n",
		Meta:        map[string]string{"lr": "3e-4", "author": "someone"},
	}
}

func TestCommitBinaryRoundTrip(t *testing.T) {
	commit := commitCodecTestCommit()
	commit.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "ssh-ed25519 AAAA", Signature: "U0lHTg=="}
	plain, err := EncodeCommit(commit)
	if err != nil {
		t.Fatalf("EncodeCommit: %v", err)
	}
	if !bytes.HasPrefix(plain, []byte(commitMagic)) {
		t.Fatalf("commit record missing magic: %q", plain[:8])
	}
	if string(plain[:8]) != "FURLCMIT" {
		t.Fatalf("commit record magic = %q, want FURLCMIT", plain[:8])
	}
	got, err := DecodeCommit(plain)
	if err != nil {
		t.Fatalf("DecodeCommit: %v", err)
	}
	if !reflect.DeepEqual(got, commit) {
		t.Fatalf("round-trip mismatch:\n got=%+v\nwant=%+v", got, commit)
	}
	// DecodeCommit must not alias its input buffer.
	for i := range plain {
		plain[i] = 0
	}
	if got.Message != commit.Message || got.Meta["lr"] != "3e-4" {
		t.Fatalf("decoded commit aliased caller buffer: %+v", got)
	}
}

// TestCommitBinaryFurlCmitV1Layout pins the exact FURLCMIT v1 wire layout:
// header, manifest, parents, sorted meta, timestamp, strings, and no ancestor
// hint block between meta and the timestamp.
func TestCommitBinaryFurlCmitV1Layout(t *testing.T) {
	commit := commitCodecTestCommit()
	plain, err := EncodeCommit(commit)
	if err != nil {
		t.Fatalf("EncodeCommit: %v", err)
	}
	w := binaryWriter{buf: make([]byte, 0, len(plain))}
	w.raw([]byte("FURLCMIT"))
	w.u32(CommitFormatVersion)
	w.u32(0) // flags
	w.u32(uint32(commit.Version))
	w.u32(0) // reserved
	if err := w.hashString(commit.Manifest); err != nil {
		t.Fatal(err)
	}
	w.u32(uint32(len(commit.Parents)))
	for _, p := range commit.Parents {
		if err := w.hashString(p); err != nil {
			t.Fatal(err)
		}
	}
	metaKeys := make([]string, 0, len(commit.Meta))
	for k := range commit.Meta {
		metaKeys = append(metaKeys, k)
	}
	sort.Strings(metaKeys)
	w.u32(uint32(len(metaKeys)))
	for _, k := range metaKeys {
		w.str(k)
		w.str(commit.Meta[k])
	}
	// FURLCMIT v1 goes straight from meta to the timestamp; the ancestor
	// count/hash block that FURLSNPS v2 carried is gone.
	w.i64(commit.CreatedAt.Unix())
	w.u32(uint32(commit.CreatedAt.Nanosecond()))
	w.str(commit.Author)
	w.str(commit.AuthorName)
	w.str(commit.AuthorEmail)
	w.str(commit.Message)
	if !bytes.Equal(plain, w.buf) {
		t.Fatalf("FURLCMIT v1 layout mismatch:\n got=%x\nwant=%x", plain, w.buf)
	}
	if CommitFormatVersion != 1 {
		t.Fatalf("CommitFormatVersion = %d, want 1", CommitFormatVersion)
	}
	if got := string(plain[8:12]); got != "\x01\x00\x00\x00" {
		t.Fatalf("encoded version bytes = %x, want 01000000", got)
	}
}

func TestCommitBinaryNilSlicesAndEmptyMeta(t *testing.T) {
	commit := Commit{Version: 1, Manifest: commitTestHash("m"), CreatedAt: time.Unix(1, 0).UTC(), Message: "legacy"}
	plain, err := EncodeCommit(commit)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeCommit(plain)
	if err != nil {
		t.Fatal(err)
	}
	if got.Parents != nil || got.Meta != nil || got.Signature != nil {
		t.Fatalf("absent optional fields decoded non-nil: %+v", got)
	}
	if !got.CreatedAt.Equal(commit.CreatedAt) {
		t.Fatalf("created_at = %v, want %v", got.CreatedAt, commit.CreatedAt)
	}
}

func TestCommitBinaryDeterministicMetaOrder(t *testing.T) {
	a := commitCodecTestCommit()
	b := commitCodecTestCommit()
	b.Meta = map[string]string{"author": "someone", "lr": "3e-4"}
	pa, err := EncodeCommit(a)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := EncodeCommit(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pa, pb) {
		t.Fatal("commit encoding depends on meta map iteration order")
	}
}

func TestCommitBinarySigningPayloadExcludesSignature(t *testing.T) {
	unsigned := commitCodecTestCommit()
	payload, err := unsigned.SigningPayload()
	if err != nil {
		t.Fatal(err)
	}
	signed := unsigned
	signed.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	signedPayload, err := signed.SigningPayload()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, signedPayload) {
		t.Fatal("signing payload changed when signature is attached")
	}
	encoded, err := EncodeCommit(signed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(encoded, payload) {
		t.Fatal("encoded signed record must include signature fields")
	}
}

// TestCommitSignedRoundTripVerifies exercises SSHSIG signing/verification
// over canonical binary bytes end to end.
func TestCommitSignedRoundTripVerifies(t *testing.T) {
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubLine := string(ssh.MarshalAuthorizedKey(sshPub))
	keyFile := filepath.Join(dir, "id_ed25519")
	pemBlock, err := ssh.MarshalPrivateKey(priv, "test-ssh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	commit := commitCodecTestCommit()
	if err := commit.Sign(keyFile); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	plain, err := EncodeCommit(commit)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeCommit(plain)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := furlcrypto.ParseAllowedSigners("t@example.com " + pubLine)
	if err != nil || len(allowed) == 0 {
		t.Fatalf("ParseAllowedSigners: %v (%d signers)", err, len(allowed))
	}
	vr := decoded.Verify(allowed)
	if !vr.Signed || !vr.Valid {
		t.Fatalf("Verify = %+v, want signed+valid", vr)
	}
	// Flipping a byte in the signed message invalidates the signature.
	tamperedMsg := commit
	tamperedMsg.Signature = decoded.Signature
	tamperedMsg.Message = commit.Message + " tampered"
	if vr := tamperedMsg.Verify(allowed); vr.Valid {
		t.Fatalf("tampered commit verified: %+v", vr)
	}
	// Flipping signature bytes invalidates the signature. Decode the base64
	// SSH signature blob and flip a meaningful byte so the corruption cannot be
	// a base64 no-op/padding-bit change.
	badSig := decoded
	sigCopy := *decoded.Signature
	rawSig, err := base64.StdEncoding.DecodeString(sigCopy.Signature)
	if err != nil || len(rawSig) == 0 {
		t.Fatalf("decode signature base64: len=%d err=%v", len(rawSig), err)
	}
	rawSig[len(rawSig)-1] ^= 0x01
	sigCopy.Signature = base64.StdEncoding.EncodeToString(rawSig)
	badSig.Signature = &sigCopy
	if vr := badSig.Verify(allowed); vr.Valid {
		t.Fatalf("corrupt signature verified: %+v", vr)
	}
}

func TestDecodeCommitBinaryRejectsCorrupt(t *testing.T) {
	commit := commitCodecTestCommit()
	commit.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	valid, err := EncodeCommit(commit)
	if err != nil {
		t.Fatal(err)
	}
	mut := func(f func([]byte) []byte) []byte {
		b := append([]byte(nil), valid...)
		return f(b)
	}
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short header", valid[:commitHeaderSize-1]},
		{"bad magic", mut(func(b []byte) []byte { b[0] = 'X'; return b })},
		{"legacy FURLSNPS magic", mut(func(b []byte) []byte { copy(b[:8], "FURLSNPS"); return b })},
		{"old version 0", mut(func(b []byte) []byte { b[8] = 0; return b })},
		{"legacy version 2", mut(func(b []byte) []byte { b[8] = 2; return b })},
		{"future version", mut(func(b []byte) []byte { b[8] = 99; return b })},
		{"bad flags", mut(func(b []byte) []byte { b[12] |= 0x80; return b })},
		{"reserved set", mut(func(b []byte) []byte { b[20] = 1; return b })},
		{"trailing bytes", append(append([]byte(nil), valid...), 0)},
		{"truncated body", valid[:len(valid)-3]},
		{"truncated header fields", valid[:commitHeaderSize+2]},
	}
	for _, tc := range cases {
		if _, err := decodeCommitBinary(tc.data); err == nil {
			t.Fatalf("decode accepted %s", tc.name)
		}
	}
	// Invalid UTF-8 in a string field.
	idx := bytes.Index(valid, []byte("commit message"))
	if idx < 0 {
		t.Fatal("seed message not found in record")
	}
	badUTF := append([]byte(nil), valid...)
	badUTF[idx] = 0xff
	if _, err := decodeCommitBinary(badUTF); err == nil {
		t.Fatal("decode accepted invalid UTF-8")
	}
	// Non-canonical hash string encoding (tag 2 with a canonical digest).
	// Manifest hash starts at offset 24 with tag byte; rewrite as tag 2 by
	// constructing a commit whose canonical hash is stored via tag 2 is not
	// reachable through the encoder, so verify the reader helper directly.
	h := strings.Repeat("ab", 32)
	raw := append([]byte{hashTagString, byte(len(h)), 0, 0, 0}, []byte(h)...)
	r := &binaryReader{data: raw}
	if _, ok := r.hashString(&manifestStringArena{}); ok {
		t.Fatal("hashString accepted canonical digest encoded as tag 2")
	}

	// Decode failures via ReadCommitSealed surface as errors.
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutIfAbsent(t.Context(), "commits/"+strings.Repeat("a", 64)+".json", bytes.NewReader([]byte("{}"))); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCommit(t.Context(), st, strings.Repeat("a", 64)); err == nil {
		t.Fatal("ReadCommit accepted legacy JSON commit")
	}
}

// TestDecodeCommitBinaryRejectsMalformedFields covers bounded-count overflow,
// meta ordering/duplicates, non-UTF-8 strings, timestamp bounds, signature
// flag validation, and canonical hash-string rules for FURLCMIT v1.
func TestDecodeCommitBinaryRejectsMalformedFields(t *testing.T) {
	manifestHash := commitTestHash("manifest")
	prefix := func() binaryWriter {
		w := binaryWriter{buf: make([]byte, 0, 128)}
		w.raw([]byte("FURLCMIT"))
		w.u32(CommitFormatVersion)
		w.u32(0) // flags
		w.u32(1) // schema version
		w.u32(0) // reserved
		if err := w.hashString(manifestHash); err != nil {
			t.Fatalf("hashString manifest: %v", err)
		}
		return w
	}
	tail := func(w *binaryWriter) {
		w.i64(1)
		w.u32(0)
		w.str("author")
		w.str("")
		w.str("")
		w.str("message")
	}
	cases := []struct {
		name string
		w    binaryWriter
	}{
		{
			"parent count overflow",
			func() binaryWriter { w := prefix(); w.u32(0xffffffff); return w }(),
		},
		{
			"meta count overflow",
			func() binaryWriter { w := prefix(); w.u32(0); w.u32(0xffffffff); return w }(),
		},
		{
			"unsorted meta keys",
			func() binaryWriter {
				w := prefix()
				w.u32(0)
				w.u32(2)
				w.str("b")
				w.str("2")
				w.str("a")
				w.str("1")
				tail(&w)
				return w
			}(),
		},
		{
			"duplicate meta keys",
			func() binaryWriter {
				w := prefix()
				w.u32(0)
				w.u32(2)
				w.str("a")
				w.str("1")
				w.str("a")
				w.str("2")
				tail(&w)
				return w
			}(),
		},
		{
			"invalid UTF-8 meta key",
			func() binaryWriter {
				w := prefix()
				w.u32(0)
				w.u32(1)
				w.str("\xff")
				w.str("v")
				tail(&w)
				return w
			}(),
		},
		{
			"invalid UTF-8 meta value",
			func() binaryWriter {
				w := prefix()
				w.u32(0)
				w.u32(1)
				w.str("k")
				w.str("\xff")
				tail(&w)
				return w
			}(),
		},
		{
			"invalid UTF-8 author",
			func() binaryWriter {
				w := prefix()
				w.u32(0)
				w.u32(0)
				w.i64(1)
				w.u32(0)
				w.str("\xff")
				w.str("")
				w.str("")
				w.str("message")
				return w
			}(),
		},
		{
			"nanoseconds out of range",
			func() binaryWriter {
				w := prefix()
				w.u32(0)
				w.u32(0)
				w.i64(1)
				w.u32(1_000_000_000)
				w.str("author")
				w.str("")
				w.str("")
				w.str("message")
				return w
			}(),
		},
		{
			"signed flag without signature fields",
			func() binaryWriter {
				w := prefix()
				w.buf[12] = commitFlagSigned
				w.u32(0)
				w.u32(0)
				tail(&w)
				return w
			}(),
		},
		{
			"canonical manifest digest encoded as tag 2",
			func() binaryWriter {
				w := binaryWriter{buf: make([]byte, 0, 160)}
				w.raw([]byte("FURLCMIT"))
				w.u32(CommitFormatVersion)
				w.u32(0)
				w.u32(1)
				w.u32(0)
				w.u8(hashTagString)
				w.u32(uint32(len(manifestHash)))
				w.rawString(manifestHash)
				w.u32(0)
				w.u32(0)
				tail(&w)
				return w
			}(),
		},
		{
			"truncated parent hash",
			func() binaryWriter {
				w := prefix()
				w.u32(1)
				// no parent hash bytes
				return w
			}(),
		},
	}
	for _, tc := range cases {
		if _, err := decodeCommitBinary(tc.w.buf); err == nil {
			t.Fatalf("decode accepted %s", tc.name)
		}
	}
	// Control: the hand-built valid record decodes.
	w := prefix()
	w.u32(0)
	w.u32(0)
	tail(&w)
	got, err := decodeCommitBinary(w.buf)
	if err != nil {
		t.Fatalf("valid hand-built record rejected: %v", err)
	}
	if got.Manifest != manifestHash || got.Message != "message" || got.Author != "author" {
		t.Fatalf("decoded hand-built record = %+v", got)
	}
}

func TestCommitLogChunkBinaryRoundTripStripsRedundantFields(t *testing.T) {
	anchor := commitTestHash("anchor")
	next := commitTestHash("next")
	s1 := commitCodecTestCommit()
	s1.Parents = nil
	s2 := commitCodecTestCommit()
	s2.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	chunk := &CommitLogChunk{
		Anchor: anchor,
		Next:   next,
		Entries: []CommitLogEntry{
			{Hash: anchor, Commit: s1},
			{Hash: commitTestHash("older"), Commit: s2},
		},
	}
	payload, err := EncodeCommitLogChunk(chunk)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !bytes.HasPrefix(payload, []byte(logChunkMagic)) {
		t.Fatalf("log chunk missing magic")
	}
	got, err := DecodeCommitLogChunk(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Anchor != anchor || got.Next != next || len(got.Entries) != 2 {
		t.Fatalf("decoded chunk = %+v", got)
	}
	if got.Entries[0].Hash != anchor || got.Entries[0].Commit.Message != s1.Message {
		t.Fatalf("entry 0 = %+v", got.Entries[0])
	}
	// Summary pages omit Meta (FURLCMIT v1 commits carry no ancestor hints).
	for i, e := range got.Entries {
		if e.Commit.Meta != nil {
			t.Fatalf("entry %d retained redundant summary fields: %+v", i, e.Commit)
		}
	}
	if got.Entries[1].Commit.Signature == nil || got.Entries[1].Commit.Signature.Signature != "sig" {
		t.Fatalf("entry 1 lost signature: %+v", got.Entries[1].Commit.Signature)
	}
	if !got.Entries[0].Commit.CreatedAt.Equal(s1.CreatedAt) {
		t.Fatalf("created_at = %v, want %v", got.Entries[0].Commit.CreatedAt, s1.CreatedAt)
	}
	if got.Entries[0].Commit.Parents != nil || len(got.Entries[1].Commit.Parents) != 2 {
		t.Fatalf("parents mismatch: %+v", got.Entries)
	}
}

func TestDecodeCommitLogChunkRejectsCorrupt(t *testing.T) {
	anchor := commitTestHash("anchor")
	chunk := &CommitLogChunk{
		Anchor:  anchor,
		Entries: []CommitLogEntry{{Hash: anchor, Commit: commitCodecTestCommit()}},
	}
	valid, err := EncodeCommitLogChunk(chunk)
	if err != nil {
		t.Fatal(err)
	}
	mut := func(f func([]byte) []byte) []byte {
		b := append([]byte(nil), valid...)
		return f(b)
	}
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", valid[:logChunkHeaderSize-1]},
		{"bad magic", mut(func(b []byte) []byte { b[1] = 'X'; return b })},
		{"old version", mut(func(b []byte) []byte { b[8] = 1; return b })},
		{"bad flags", mut(func(b []byte) []byte { b[12] = 1; return b })},
		{"reserved", mut(func(b []byte) []byte { b[16] = 1; return b })},
		{"zero entries", mut(func(b []byte) []byte { b[20], b[21], b[22], b[23] = 0, 0, 0, 0; return b })},
		{"huge count", mut(func(b []byte) []byte { b[20], b[21], b[22], b[23] = 0xff, 0xff, 0xff, 0xff; return b })},
		{"trailing", append(append([]byte(nil), valid...), 0)},
		{"truncated", valid[:len(valid)-1]},
	}
	for _, tc := range cases {
		if _, err := decodeCommitLogChunkBinary(tc.data); err == nil {
			t.Fatalf("decode accepted %s", tc.name)
		}
	}
	// Anchor mismatch (corrupt the header anchor digest so it no longer
	// matches the first entry hash) is rejected by validation.
	badAnchor := mut(func(b []byte) []byte {
		b[logChunkHeaderSize+1] ^= 0xff
		return b
	})
	if _, err := decodeCommitLogChunkBinary(badAnchor); err == nil {
		t.Fatal("decode accepted anchor mismatch")
	}
}

func FuzzDecodeCommitBinary(f *testing.F) {
	commit := commitCodecTestCommit()
	commit.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	seed, err := EncodeCommit(commit)
	if err == nil {
		f.Add(seed)
		for _, n := range []int{0, 8, commitHeaderSize, commitHeaderSize + 3, len(seed) / 2, len(seed) - 1} {
			if n > 0 && n < len(seed) {
				f.Add(seed[:n])
			}
		}
		f.Add(append(append([]byte(nil), seed...), 0))
	}
	f.Add([]byte(commitMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		got, derr := decodeCommitBinary(data)
		if derr != nil {
			return
		}
		// Valid decodes must re-encode deterministically and decode again.
		again, eerr := EncodeCommit(*got)
		if eerr != nil {
			t.Fatalf("decoded commit failed to re-encode: %v", eerr)
		}
		if _, derr := decodeCommitBinary(again); derr != nil {
			t.Fatalf("re-encoded commit failed to decode: %v", derr)
		}
	})
}

func FuzzDecodeCommitLogChunkBinary(f *testing.F) {
	anchor := commitTestHash("anchor")
	chunk := &CommitLogChunk{
		Anchor: anchor,
		Next:   commitTestHash("next"),
		Entries: []CommitLogEntry{
			{Hash: anchor, Commit: commitCodecTestCommit()},
			{Hash: commitTestHash("older"), Commit: Commit{Version: 1, Manifest: commitTestHash("m"), Message: "older"}},
		},
	}
	chunk.Entries[0].Commit.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	seed, err := encodeCommitLogChunk(chunk)
	if err == nil {
		f.Add(seed)
		for _, n := range []int{0, 8, logChunkHeaderSize, logChunkHeaderSize + 4, len(seed) / 2, len(seed) - 1} {
			if n > 0 && n < len(seed) {
				f.Add(seed[:n])
			}
		}
		f.Add(append(append([]byte(nil), seed...), 0))
	}
	f.Add([]byte(logChunkMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		got, derr := decodeCommitLogChunkBinary(data)
		if derr != nil {
			return
		}
		again, eerr := encodeCommitLogChunk(got)
		if eerr != nil {
			t.Fatalf("decoded log chunk failed to re-encode: %v", eerr)
		}
		if _, derr := decodeCommitLogChunkBinary(again); derr != nil {
			t.Fatalf("re-encoded log chunk failed to decode: %v", derr)
		}
	})
}
