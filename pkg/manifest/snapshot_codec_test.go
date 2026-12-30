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
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	furlcrypto "github.com/lobsterco/furl/pkg/crypto"
	"github.com/lobsterco/furl/pkg/store"
)

func snapTestHash(tag string) string {
	var d [32]byte
	for i := range d {
		d[i] = byte(i) + byte(len(tag))
	}
	copy(d[:], tag)
	return hex.EncodeToString(d[:])
}

func snapCodecTestSnapshot() Snapshot {
	return Snapshot{
		Version:     1,
		Parents:     []string{snapTestHash("p1"), snapTestHash("p2")},
		Manifest:    snapTestHash("manifest"),
		CreatedAt:   time.Date(2026, 12, 29, 12, 34, 56, 123456789, time.UTC),
		Author:      "Taylor Sather <t@example.com>",
		AuthorName:  "Taylor Sather",
		AuthorEmail: "t@example.com",
		Message:     "commit message\n\nbody with unicode: ✓\n",
		Meta:        map[string]string{"lr": "3e-4", "author": "someone"},
		Ancestors:   []string{snapTestHash("p1"), snapTestHash("a2"), snapTestHash("a3")},
	}
}

func TestSnapshotBinaryRoundTrip(t *testing.T) {
	snap := snapCodecTestSnapshot()
	snap.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "ssh-ed25519 AAAA", Signature: "U0lHTg=="}
	plain, err := EncodeSnapshot(snap)
	if err != nil {
		t.Fatalf("EncodeSnapshot: %v", err)
	}
	if !bytes.HasPrefix(plain, []byte(snapshotMagic)) {
		t.Fatalf("snapshot record missing magic: %q", plain[:8])
	}
	got, err := DecodeSnapshot(plain)
	if err != nil {
		t.Fatalf("DecodeSnapshot: %v", err)
	}
	if !reflect.DeepEqual(got, snap) {
		t.Fatalf("round-trip mismatch:\n got=%+v\nwant=%+v", got, snap)
	}
	// DecodeSnapshot must not alias its input buffer.
	for i := range plain {
		plain[i] = 0
	}
	if got.Message != snap.Message || got.Meta["lr"] != "3e-4" {
		t.Fatalf("decoded snapshot aliased caller buffer: %+v", got)
	}
}

func TestSnapshotBinaryNilSlicesAndEmptyMeta(t *testing.T) {
	snap := Snapshot{Version: 1, Manifest: snapTestHash("m"), CreatedAt: time.Unix(1, 0).UTC(), Message: "legacy"}
	plain, err := EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSnapshot(plain)
	if err != nil {
		t.Fatal(err)
	}
	if got.Parents != nil || got.Ancestors != nil || got.Meta != nil || got.Signature != nil {
		t.Fatalf("absent optional fields decoded non-nil: %+v", got)
	}
	if !got.CreatedAt.Equal(snap.CreatedAt) {
		t.Fatalf("created_at = %v, want %v", got.CreatedAt, snap.CreatedAt)
	}
}

func TestSnapshotBinaryDeterministicMetaOrder(t *testing.T) {
	a := snapCodecTestSnapshot()
	b := snapCodecTestSnapshot()
	b.Meta = map[string]string{"author": "someone", "lr": "3e-4"}
	pa, err := EncodeSnapshot(a)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := EncodeSnapshot(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pa, pb) {
		t.Fatal("snapshot encoding depends on meta map iteration order")
	}
}

func TestSnapshotBinarySigningPayloadExcludesSignature(t *testing.T) {
	unsigned := snapCodecTestSnapshot()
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
	encoded, err := EncodeSnapshot(signed)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(encoded, payload) {
		t.Fatal("encoded signed record must include signature fields")
	}
}

// TestSnapshotSignedRoundTripVerifies exercises SSHSIG signing/verification
// over canonical binary bytes end to end.
func TestSnapshotSignedRoundTripVerifies(t *testing.T) {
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
	snap := snapCodecTestSnapshot()
	if err := snap.Sign(keyFile); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	plain, err := EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeSnapshot(plain)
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
	tamperedMsg := snap
	tamperedMsg.Signature = decoded.Signature
	tamperedMsg.Message = snap.Message + " tampered"
	if vr := tamperedMsg.Verify(allowed); vr.Valid {
		t.Fatalf("tampered snapshot verified: %+v", vr)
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

func TestDecodeSnapshotBinaryRejectsCorrupt(t *testing.T) {
	snap := snapCodecTestSnapshot()
	snap.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	valid, err := EncodeSnapshot(snap)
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
		{"short header", valid[:snapshotHeaderSize-1]},
		{"bad magic", mut(func(b []byte) []byte { b[0] = 'X'; return b })},
		{"old version", mut(func(b []byte) []byte { b[8] = 1; return b })},
		{"future version", mut(func(b []byte) []byte { b[8] = 3; return b })},
		{"bad flags", mut(func(b []byte) []byte { b[12] |= 0x80; return b })},
		{"reserved set", mut(func(b []byte) []byte { b[20] = 1; return b })},
		{"trailing bytes", append(append([]byte(nil), valid...), 0)},
		{"truncated body", valid[:len(valid)-3]},
		{"truncated header fields", valid[:snapshotHeaderSize+2]},
	}
	for _, tc := range cases {
		if _, err := decodeSnapshotBinary(tc.data); err == nil {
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
	if _, err := decodeSnapshotBinary(badUTF); err == nil {
		t.Fatal("decode accepted invalid UTF-8")
	}
	// Non-canonical hash string encoding (tag 2 with a canonical digest).
	// Manifest hash starts at offset 24 with tag byte; rewrite as tag 2 by
	// constructing a snapshot whose canonical hash is stored via tag 2 is not
	// reachable through the encoder, so verify the reader helper directly.
	h := strings.Repeat("ab", 32)
	raw := append([]byte{hashTagString, byte(len(h)), 0, 0, 0}, []byte(h)...)
	r := &binaryReader{data: raw}
	if _, ok := r.hashString(&manifestStringArena{}); ok {
		t.Fatal("hashString accepted canonical digest encoded as tag 2")
	}

	// Decode failures via ReadSnapshotSealed surface as errors.
	st, err := store.NewLocalFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutIfAbsent(t.Context(), "commits/"+strings.Repeat("a", 64)+".json", bytes.NewReader([]byte("{}"))); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSnapshot(t.Context(), st, strings.Repeat("a", 64)); err == nil {
		t.Fatal("ReadSnapshot accepted legacy JSON snapshot")
	}
}

func TestCommitLogChunkBinaryRoundTripStripsRedundantFields(t *testing.T) {
	anchor := snapTestHash("anchor")
	next := snapTestHash("next")
	s1 := snapCodecTestSnapshot()
	s1.Parents = nil
	s2 := snapCodecTestSnapshot()
	s2.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	chunk := &CommitLogChunk{
		Anchor: anchor,
		Next:   next,
		Entries: []CommitLogEntry{
			{Hash: anchor, Snapshot: s1},
			{Hash: snapTestHash("older"), Snapshot: s2},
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
	if got.Entries[0].Hash != anchor || got.Entries[0].Snapshot.Message != s1.Message {
		t.Fatalf("entry 0 = %+v", got.Entries[0])
	}
	// Summary pages omit Ancestors and Meta.
	for i, e := range got.Entries {
		if e.Snapshot.Ancestors != nil || e.Snapshot.Meta != nil {
			t.Fatalf("entry %d retained redundant summary fields: %+v", i, e.Snapshot)
		}
	}
	if got.Entries[1].Snapshot.Signature == nil || got.Entries[1].Snapshot.Signature.Signature != "sig" {
		t.Fatalf("entry 1 lost signature: %+v", got.Entries[1].Snapshot.Signature)
	}
	if !got.Entries[0].Snapshot.CreatedAt.Equal(s1.CreatedAt) {
		t.Fatalf("created_at = %v, want %v", got.Entries[0].Snapshot.CreatedAt, s1.CreatedAt)
	}
	if got.Entries[0].Snapshot.Parents != nil || len(got.Entries[1].Snapshot.Parents) != 2 {
		t.Fatalf("parents mismatch: %+v", got.Entries)
	}
}

func TestDecodeCommitLogChunkRejectsCorrupt(t *testing.T) {
	anchor := snapTestHash("anchor")
	chunk := &CommitLogChunk{
		Anchor:  anchor,
		Entries: []CommitLogEntry{{Hash: anchor, Snapshot: snapCodecTestSnapshot()}},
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

func FuzzDecodeSnapshotBinary(f *testing.F) {
	snap := snapCodecTestSnapshot()
	snap.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
	seed, err := EncodeSnapshot(snap)
	if err == nil {
		f.Add(seed)
		for _, n := range []int{0, 8, snapshotHeaderSize, snapshotHeaderSize + 3, len(seed) / 2, len(seed) - 1} {
			if n > 0 && n < len(seed) {
				f.Add(seed[:n])
			}
		}
		f.Add(append(append([]byte(nil), seed...), 0))
	}
	f.Add([]byte(snapshotMagic))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		got, derr := decodeSnapshotBinary(data)
		if derr != nil {
			return
		}
		// Valid decodes must re-encode deterministically and decode again.
		again, eerr := EncodeSnapshot(*got)
		if eerr != nil {
			t.Fatalf("decoded snapshot failed to re-encode: %v", eerr)
		}
		if _, derr := decodeSnapshotBinary(again); derr != nil {
			t.Fatalf("re-encoded snapshot failed to decode: %v", derr)
		}
	})
}

func FuzzDecodeCommitLogChunkBinary(f *testing.F) {
	anchor := snapTestHash("anchor")
	chunk := &CommitLogChunk{
		Anchor: anchor,
		Next:   snapTestHash("next"),
		Entries: []CommitLogEntry{
			{Hash: anchor, Snapshot: snapCodecTestSnapshot()},
			{Hash: snapTestHash("older"), Snapshot: Snapshot{Version: 1, Manifest: snapTestHash("m"), Message: "older"}},
		},
	}
	chunk.Entries[0].Snapshot.Signature = &furlcrypto.Signature{Format: "sshsig", PublicKey: "k", Signature: "sig"}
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
