package crypto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"golang.org/x/crypto/ssh"
)

func TestCipherSealOpenAndSwapResistance(t *testing.T) {
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}

	plain := []byte("sensitive parquet header and patient_ids")
	sealed, err := c.Seal(DomainChunk, "chunk:abc", plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("plaintext leaked in ciphertext")
	}
	if !IsSealed(sealed) {
		t.Fatal("expected IsSealed == true")
	}

	// Same plaintext seals with a different random nonce every time.
	sealed2, err := c.Seal(DomainChunk, "chunk:abc", plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(sealed, sealed2) {
		t.Fatal("nonce was reused")
	}

	got, err := c.Open(DomainChunk, "chunk:abc", sealed)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open mismatch: got=%q err=%v", got, err)
	}

	// Swap attack: same ciphertext under a different AAD must fail!
	if _, err := c.Open(DomainChunk, "chunk:def", sealed); !errors.Is(err, ErrCorruptCipher) {
		t.Fatalf("AAD swap must fail with ErrCorruptCipher, got %v", err)
	}
	// Cross-domain attack: chunk ciphertext opened with meta key must fail!
	if _, err := c.Open(DomainMeta, "chunk:abc", sealed); !errors.Is(err, ErrCorruptCipher) {
		t.Fatalf("domain swap must fail with ErrCorruptCipher, got %v", err)
	}
	// Bit-flip tamper detection.
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := c.Open(DomainChunk, "chunk:abc", tampered); !errors.Is(err, ErrCorruptCipher) {
		t.Fatalf("tampered ciphertext must fail, got %v", err)
	}
	// Opening sealed data with nil cipher must fail with ErrEncryptedRepo.
	var nilCipher *Cipher
	if _, err := nilCipher.Open(DomainChunk, "chunk:abc", sealed); !errors.Is(err, ErrEncryptedRepo) {
		t.Fatalf("nil cipher on sealed bytes: want ErrEncryptedRepo, got %v", err)
	}
}

func TestKeyedChunkIDsDeduplicateWithinRepoAndDifferAcrossRepos(t *testing.T) {
	m1, _ := GenerateMasterKey()
	m2, _ := GenerateMasterKey()
	c1, _ := NewCipher(m1)
	c2, _ := NewCipher(m2)

	data := []byte("shared chunk content")
	if c1.ChunkID(data) != c1.ChunkID(data) {
		t.Fatal("keyed chunk ID must be deterministic within one repo")
	}
	if c1.ChunkID(data) == c2.ChunkID(data) {
		t.Fatal("two encrypted repos must not produce identical chunk IDs")
	}
	var unenc *Cipher
	if c1.ChunkID(data) == unenc.ChunkID(data) {
		t.Fatal("keyed chunk ID must differ from unkeyed BLAKE3")
	}
}

func TestAgeAndSSHEnvelopeWrapping(t *testing.T) {
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}

	// 1. Native age X25519 keypair.
	ageID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	kfAge, err := WrapMasterKey(master, ageID.Recipient().String(), "alice-age")
	if err != nil {
		t.Fatalf("wrap age: %v", err)
	}
	gotMaster, gotID, err := UnwrapMasterKey([]KeyFile{*kfAge}, []age.Identity{ageID})
	if err != nil || gotMaster != master || gotID != kfAge.ID {
		t.Fatalf("unwrap age failed: id=%q err=%v", gotID, err)
	}

	// 2. Real SSH Ed25519 keypair (like ~/.ssh/id_ed25519 & id_ed25519.pub).
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "id_ed25519.pub")
	privPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(pubPath, ssh.MarshalAuthorizedKey(sshPub), 0o644); err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "test-ssh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	// Wrap using the .pub file path, unwrap using the private key file!
	kfSSH, err := WrapMasterKey(master, pubPath, "bob-ssh")
	if err != nil {
		t.Fatalf("wrap ssh: %v", err)
	}
	sshIDs, err := LoadIdentitiesFromFile(privPath)
	if err != nil {
		t.Fatalf("load ssh identity: %v", err)
	}
	gotSSHMaster, gotSSHID, err := UnwrapMasterKey([]KeyFile{*kfAge, *kfSSH}, sshIDs)
	if err != nil || gotSSHMaster != master || gotSSHID != kfSSH.ID {
		t.Fatalf("unwrap ssh failed: id=%q err=%v", gotSSHID, err)
	}

	// Wrong identity must fail cleanly with ErrNoMatchingKey.
	otherID, _ := age.GenerateX25519Identity()
	if _, _, err := UnwrapMasterKey([]KeyFile{*kfAge, *kfSSH}, []age.Identity{otherID}); !errors.Is(err, ErrNoMatchingKey) {
		t.Fatalf("wrong key: want ErrNoMatchingKey, got %v", err)
	}
}

func TestGenerateAgeKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.txt")
	pub, err := GenerateAgeKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if pub == "" {
		t.Fatal("expected non-empty public key")
	}
	// Refuses to overwrite existing key file.
	if _, err := GenerateAgeKeyFile(path); err == nil {
		t.Fatal("GenerateAgeKeyFile must refuse to overwrite existing file")
	}
	ids, err := LoadIdentitiesFromFile(path)
	if err != nil || len(ids) != 1 {
		t.Fatalf("reload generated key: ids=%d err=%v", len(ids), err)
	}
}

func TestSSHRSAAndDiscoveryPaths(t *testing.T) {
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}

	// 1. SSH RSA 2048-bit keypair.
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(&rsaPriv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rsaPubPath := filepath.Join(sshDir, "id_rsa.pub")
	rsaPrivPath := filepath.Join(sshDir, "id_rsa")
	if err := os.WriteFile(rsaPubPath, ssh.MarshalAuthorizedKey(sshPub), 0o644); err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(rsaPriv, "test-rsa")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rsaPrivPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	// DiscoverDefaultRecipient finds ~/.ssh/id_rsa.pub when no age key exists.
	t.Setenv("HOME", home)
	t.Setenv("FURL_KEY_FILE", "")
	t.Setenv("SOPS_AGE_KEY_FILE", "")

	defRec, err := DiscoverDefaultRecipient("")
	if err != nil || !strings.HasPrefix(defRec, "ssh-rsa ") {
		t.Fatalf("DiscoverDefaultRecipient ssh-rsa = %q err=%v", defRec, err)
	}
	kfRSA, err := WrapMasterKey(master, defRec, "rsa-key")
	if err != nil {
		t.Fatalf("wrap ssh-rsa: %v", err)
	}
	// Encode/Decode round-trip.
	encoded, err := EncodeKeyFile(*kfRSA)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeKeyFile(encoded)
	if err != nil || decoded.ID != kfRSA.ID || decoded.Label != "rsa-key" {
		t.Fatalf("decode keyfile = %+v err=%v", decoded, err)
	}

	// DiscoverIdentities finds ~/.ssh/id_rsa automatically and unwraps.
	ids := DiscoverIdentities()
	got, _, err := UnwrapMasterKey([]KeyFile{*decoded}, ids)
	if err != nil || got != master {
		t.Fatalf("DiscoverIdentities unwrap ssh-rsa failed: err=%v", err)
	}

	// 2. SOPS_AGE_KEY_FILE takes precedence for DiscoverDefaultRecipient.
	sopsPath := filepath.Join(home, "sops-age.txt")
	sopsPub, err := GenerateAgeKeyFile(sopsPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOPS_AGE_KEY_FILE", sopsPath)
	defAge, err := DiscoverDefaultRecipient("")
	if err != nil || defAge != sopsPub {
		t.Fatalf("DiscoverDefaultRecipient SOPS = %q, want %q (err=%v)", defAge, sopsPub, err)
	}
	kfSops, err := WrapMasterKey(master, defAge, "sops")
	if err != nil {
		t.Fatal(err)
	}
	ids = DiscoverIdentities()
	if got, _, err := UnwrapMasterKey([]KeyFile{*kfSops}, ids); err != nil || got != master {
		t.Fatalf("DiscoverIdentities SOPS unwrap failed: err=%v", err)
	}
}

func TestCryptoErrorPaths(t *testing.T) {
	if _, _, err := ParseRecipient(""); err == nil {
		t.Fatal("empty recipient must fail")
	}
	if _, _, err := ParseRecipient("not-a-valid-key"); err == nil {
		t.Fatal("garbage recipient must fail")
	}
	if _, _, err := ParseRecipient("age1invalid"); err == nil {
		t.Fatal("invalid age recipient must fail")
	}
	if _, _, err := ParseRecipient("ssh-ed25519 invalid"); err == nil {
		t.Fatal("invalid ssh recipient must fail")
	}
	if _, err := DecodeKeyFile([]byte(`{"version":2}`)); err == nil {
		t.Fatal("bad keyfile version must fail")
	}
	badFile := filepath.Join(t.TempDir(), "junk.txt")
	_ = os.WriteFile(badFile, []byte("not a key"), 0o600)
	if _, err := LoadIdentitiesFromFile(badFile); err == nil {
		t.Fatal("junk identity file must fail")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("FURL_KEY_FILE", "")
	t.Setenv("SOPS_AGE_KEY_FILE", "")
	if _, err := DiscoverDefaultRecipient(""); err == nil {
		t.Fatal("missing default key must error")
	}
	if _, _, err := UnwrapMasterKey(nil, nil); !errors.Is(err, ErrNoMatchingKey) {
		t.Fatalf("empty unwrap want ErrNoMatchingKey, got %v", err)
	}
}
