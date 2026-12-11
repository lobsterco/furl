package chunk

import (
	"encoding/hex"
	"fmt"

	"github.com/zeebo/blake3"
)

// HashBytes returns the BLAKE3-256 digest of b.
func HashBytes(b []byte) [32]byte { return blake3.Sum256(b) }

// Hex renders a digest as lowercase hex, the canonical on-wire form.
func Hex(h [32]byte) string { return fmt.Sprintf("%x", h[:]) }

// ParseHex decodes a 64-character lowercase hex digest.
func ParseHex(s string) ([32]byte, error) {
	var out [32]byte
	raw, err := hex.DecodeString(s)
	if err != nil {
		return out, err
	}
	if len(raw) != 32 {
		return out, fmt.Errorf("chunk: digest must be 32 bytes, got %d", len(raw))
	}
	copy(out[:], raw)
	return out, nil
}
