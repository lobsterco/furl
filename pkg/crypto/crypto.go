// Package crypto implements furl's optional at-rest envelope encryption.
//
// Design:
//   - One random 32-byte repo master key, never written in plaintext.
//   - Three domain-separated 32-byte subkeys derived via BLAKE3 DeriveKey:
//     1. chunk_id_key:   keyed BLAKE3 for chunk IDs (preserves intra-repo dedup
//     without cross-repo fingerprinting or dictionary leaks)
//     2. chunk_aead_key: XChaCha20-Poly1305 for chunk payloads and pack footers
//     3. meta_aead_key:  XChaCha20-Poly1305 for indexes, manifests, snapshots, events
//   - Every sealed object carries a fresh 24-byte random nonce and binds its
//     object kind + identifier as AEAD Associated Data (AAD) to prevent swap attacks.
//   - The master key is wrapped per authorized recipient (age or SSH public key)
//     using filippo.io/age and stored under keys/<id>.age.
package crypto

import (
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/zeebo/blake3"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	sealMagic     = "FENC"
	sealVersion   = 1
	sealHeaderLen = 4 + 1 + chacha20poly1305.NonceSizeX // 29 bytes
)

// Domain identifies which derived AEAD subkey seals an object.
type Domain int

const (
	DomainChunk Domain = iota
	DomainMeta
)

// Sentinel errors.
var (
	ErrEncryptedRepo = errors.New("crypto: repository is encrypted; unlock with a matching age or SSH key")
	ErrCorruptCipher = errors.New("crypto: decryption failed (corrupt data, wrong key, or AAD mismatch)")
	ErrNoMatchingKey = errors.New("crypto: none of the local age/SSH identities can unlock this repository")
)

// Cipher holds the in-memory derived subkeys for one unlocked encrypted repo.
// A nil *Cipher represents an unencrypted repository (Seal/Open are pass-through).
type Cipher struct {
	master     [32]byte
	chunkIDKey [32]byte
	chunkAEAD  cipher.AEAD
	metaAEAD   cipher.AEAD
}

// GenerateMasterKey creates a fresh 32-byte random master key.
func GenerateMasterKey() ([32]byte, error) {
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		return k, fmt.Errorf("crypto: generate master key: %w", err)
	}
	return k, nil
}

// NewCipher derives the domain-separated subkeys from a 32-byte master key.
func NewCipher(master [32]byte) (*Cipher, error) {
	var chunkIDKey, chunkKey, metaKey [32]byte
	blake3.DeriveKey("furl v1 chunk-id", master[:], chunkIDKey[:])
	blake3.DeriveKey("furl v1 chunk-aead", master[:], chunkKey[:])
	blake3.DeriveKey("furl v1 meta-aead", master[:], metaKey[:])

	chunkAEAD, err := chacha20poly1305.NewX(chunkKey[:])
	if err != nil {
		return nil, err
	}
	metaAEAD, err := chacha20poly1305.NewX(metaKey[:])
	if err != nil {
		return nil, err
	}
	return &Cipher{
		master:     master,
		chunkIDKey: chunkIDKey,
		chunkAEAD:  chunkAEAD,
		metaAEAD:   metaAEAD,
	}, nil
}

// MasterKey returns a copy of the 32-byte master key for wrapping to a new recipient.
func (c *Cipher) MasterKey() [32]byte { return c.master }

// ChunkID returns the keyed BLAKE3-256 digest of plaintext chunk bytes.
// When c is nil, returns the standard unkeyed BLAKE3-256 digest.
func (c *Cipher) ChunkID(raw []byte) [32]byte {
	if c == nil {
		return blake3.Sum256(raw)
	}
	h, _ := blake3.NewKeyed(c.chunkIDKey[:])
	_, _ = h.Write(raw)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// IsSealed reports whether b starts with the FENC sealed-object header.
func IsSealed(b []byte) bool {
	return len(b) >= sealHeaderLen && string(b[:4]) == sealMagic && b[4] == sealVersion
}

// Seal encrypts plaintext under domain with a fresh 24-byte random nonce and
// binds aad. When c is nil, Seal returns plaintext unchanged.
func (c *Cipher) Seal(domain Domain, aad string, plaintext []byte) ([]byte, error) {
	if c == nil {
		return plaintext, nil
	}
	aead := c.aeadFor(domain)
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("crypto: nonce: %w", err)
	}
	out := make([]byte, 0, sealHeaderLen+len(plaintext)+aead.Overhead())
	out = append(out, sealMagic...)
	out = append(out, sealVersion)
	out = append(out, nonce...)
	out = aead.Seal(out, nonce, plaintext, []byte(aad))
	return out, nil
}

// Open decrypts and authenticates a sealed blob against domain and aad.
// When c is nil, Open returns data unchanged unless it starts with FENC (in
// which case it returns ErrEncryptedRepo).
func (c *Cipher) Open(domain Domain, aad string, data []byte) ([]byte, error) {
	if c == nil {
		if IsSealed(data) {
			return nil, ErrEncryptedRepo
		}
		return data, nil
	}
	if !IsSealed(data) {
		return nil, fmt.Errorf("%w: expected encrypted payload", ErrCorruptCipher)
	}
	aead := c.aeadFor(domain)
	nonce := data[5:sealHeaderLen]
	ciphertext := data[sealHeaderLen:]
	plain, err := aead.Open(nil, nonce, ciphertext, []byte(aad))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorruptCipher, err)
	}
	return plain, nil
}

func (c *Cipher) aeadFor(d Domain) cipher.AEAD {
	if d == DomainChunk {
		return c.chunkAEAD
	}
	return c.metaAEAD
}
