package hub

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime    = 1
	argonMemory  = 64 * 1024 // 64 MiB
	argonThreads = 4
	argonKeyLen  = 32
	argonSaltLen = 16
	// maxPasswordBytes caps Argon2id input so huge form values cannot force
	// unbounded memory/CPU in the password hasher.
	maxPasswordBytes = 1024
)

// argonSem bounds concurrent 64 MiB Argon2id derivations so simultaneous login
// requests cannot OOM a Cloud Run container.
var argonSem = make(chan struct{}, 4)

// argonCalls counts Argon2id derivations for tests that assert rejected inputs
// never reach the expensive password hash.
var argonCalls atomic.Int64

func deriveArgon2(password string, salt []byte, t, mem uint32, threads uint8, keyLen uint32) []byte {
	argonCalls.Add(1)
	argonSem <- struct{}{}
	defer func() { <-argonSem }()
	return argon2.IDKey([]byte(password), salt, t, mem, threads, keyLen)
}

// HashPassword hashes a plaintext password with Argon2id and a random 16-byte
// salt, returning a standard PHC string.
func HashPassword(password string) (string, error) {
	if len(password) < 8 {
		return "", errors.New("password must be at least 8 characters")
	}
	if len(password) > maxPasswordBytes {
		return "", errors.New("password must be at most 1024 bytes")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hash := deriveArgon2(password, salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		argonMemory,
		argonTime,
		argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// VerifyPassword verifies a plaintext password against a stored Argon2id PHC hash.
func VerifyPassword(password, encoded string) bool {
	if encoded == "" || password == "" || len(password) > maxPasswordBytes {
		return false
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var mem, t uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &t, &threads); err != nil {
		return false
	}
	if mem == 0 || mem > 256*1024 || t == 0 || t > 10 || threads == 0 || threads > 16 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) == 0 {
		return false
	}
	got := deriveArgon2(password, salt, t, mem, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

var (
	dummyHashOnce sync.Once
	dummyHashVal  string
)

// dummyPasswordHash returns a lazily-computed Argon2id PHC hash used to keep
// login timing uniform when the account does not exist (or has no password).
func dummyPasswordHash() string {
	dummyHashOnce.Do(func() {
		dummyHashVal, _ = HashPassword("furl-hub-timing-equalizer-not-a-real-password")
	})
	return dummyHashVal
}

// verifyPasswordOrDummy verifies password against stored. When stored is empty
// it still performs an Argon2id derivation against the dummy hash so unknown
// accounts take the same time as a wrong password.
func verifyPasswordOrDummy(password, stored string) bool {
	if stored == "" {
		_ = VerifyPassword(password, dummyPasswordHash())
		return false
	}
	return VerifyPassword(password, stored)
}

// HashToken returns the hex SHA-256 digest of a bearer/session/device secret.
func HashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewSessionToken returns (plaintextCookieValue, sha256Hash).
func NewSessionToken() (plain, hash string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	plain = base64.RawURLEncoding.EncodeToString(b)
	return plain, HashToken(plain)
}

// NewAPIToken returns (plaintextToken, prefix, sha256Hash).
func NewAPIToken() (plain, prefix, hash string) {
	raw := randomHex(24)
	plain = "furl_" + raw
	prefix = "furl_" + raw[:8]
	return plain, prefix, HashToken(plain)
}

const userCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// NewDeviceCodes returns (deviceSecret, deviceHash, humanUserCode like "ABCD-EFGH").
func NewDeviceCodes() (deviceSecret, deviceHash, userCode string) {
	deviceSecret = randomHex(24)
	deviceHash = HashToken(deviceSecret)
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	var chars [8]byte
	for i := range chars {
		chars[i] = userCodeAlphabet[int(raw[i])%len(userCodeAlphabet)]
	}
	userCode = string(chars[:4]) + "-" + string(chars[4:])
	return deviceSecret, deviceHash, userCode
}

const sealedSecretPrefix = "enc:v1:"

// integrationSealKey returns the server's validated secret key (>= 16 bytes
// enforced by New).
func (s *Server) integrationSealKey() []byte {
	if s != nil {
		return s.secretKey
	}
	return nil
}

// SealSecret encrypts plaintext with AES-256-GCM using sha256(key) as the
// 32-byte key, returning "enc:v1:" + base64url(nonce || ciphertext). Empty
// plaintext is returned unchanged as "" so optional secrets stay empty.
func SealSecret(key []byte, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if len(key) == 0 {
		return "", errors.New("sealed secret: empty encryption key")
	}
	sum := sha256.Sum256(key)
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, nonce, []byte(plaintext), nil)
	out := make([]byte, 0, len(nonce)+len(sealed))
	out = append(out, nonce...)
	out = append(out, sealed...)
	return sealedSecretPrefix + base64.RawURLEncoding.EncodeToString(out), nil
}

// OpenSecret decrypts a value produced by SealSecret. Tampered, wrongly-keyed,
// or malformed ciphertexts return an error.
func OpenSecret(key []byte, sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	if len(key) == 0 {
		return "", errors.New("sealed secret: empty encryption key")
	}
	if !strings.HasPrefix(sealed, sealedSecretPrefix) {
		return "", errors.New("sealed secret: missing enc:v1 prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(sealed, sealedSecretPrefix))
	if err != nil {
		return "", fmt.Errorf("sealed secret: invalid base64: %w", err)
	}
	sum := sha256.Sum256(key)
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize+gcm.Overhead() {
		return "", errors.New("sealed secret: ciphertext too short")
	}
	nonce := raw[:nonceSize]
	ciphertext := raw[nonceSize:]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("sealed secret: decrypt failed: %w", err)
	}
	return string(plain), nil
}

// SignBlobToken mints an HMAC-SHA256 signature for fallback localfs blob URLs
// when the underlying object store does not support native S3/R2 presigning.
func SignBlobToken(secret []byte, repoID, method, key string, expiresUnix int64) string {
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%s\n%s\n%s\n%d", repoID, method, key, expiresUnix)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyBlobToken validates an HMAC-SHA256 fallback blob signature and expiry.
func VerifyBlobToken(secret []byte, repoID, method, key, expStr, sig string) bool {
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	want := SignBlobToken(secret, repoID, method, key, exp)
	return subtle.ConstantTimeCompare([]byte(want), []byte(sig)) == 1
}

// SignState signs a short-lived OAuth state payload with HMAC-SHA256.
func SignState(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyState validates and decodes a signed OAuth state token.
func VerifyState(secret []byte, token string) (string, bool) {
	p64, _, ok := strings.Cut(token, ".")
	if !ok {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(p64)
	if err != nil {
		return "", false
	}
	want := SignState(secret, string(raw))
	if subtle.ConstantTimeCompare([]byte(want), []byte(token)) != 1 {
		return "", false
	}
	return string(raw), true
}
