package crypto

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"filippo.io/age/armor"
	"github.com/zeebo/blake3"
)

// KeyFile is the JSON document stored at keys/<id>.age in an encrypted repo.
// It carries one recipient's age-wrapped copy of the 32-byte Repo Master Key.
type KeyFile struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	Label     string    `json:"label,omitempty"`
	Recipient string    `json:"recipient"`
	CreatedAt time.Time `json:"created_at"`
	Wrapped   string    `json:"wrapped"`
}

func trimWS(s string) string { return strings.Trim(s, " \t\r\n\v\f") }

// RecipientID computes a stable 16-char hex fingerprint for a normalized
// public key string.
func RecipientID(normalizedRecipient string) string {
	sum := blake3.Sum256([]byte(normalizedRecipient))
	return hex.EncodeToString(sum[:8])
}

// ParseRecipient parses an age1… public key, an SSH public key (ssh-ed25519 /
// ssh-rsa), or a path to a file containing one. Returns the age.Recipient and
// the normalized public key string.
func ParseRecipient(input string) (age.Recipient, string, error) {
	s := trimWS(input)
	if s == "" {
		return nil, "", fmt.Errorf("crypto: empty recipient")
	}
	// If input points to an existing file (e.g. ~/.ssh/id_ed25519.pub), read its first key line.
	if fi, err := os.Stat(s); err == nil && !fi.IsDir() {
		raw, rerr := os.ReadFile(s)
		if rerr != nil {
			return nil, "", rerr
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = trimWS(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			s = line
			break
		}
	}

	if strings.HasPrefix(s, "age1") {
		rec, err := age.ParseX25519Recipient(s)
		if err != nil {
			return nil, "", fmt.Errorf("crypto: parse age recipient: %w", err)
		}
		return rec, rec.String(), nil
	}
	if strings.HasPrefix(s, "ssh-") {
		rec, err := agessh.ParseRecipient(s)
		if err != nil {
			return nil, "", fmt.Errorf("crypto: parse ssh recipient: %w", err)
		}
		// Normalize to "<type> <base64>" (strip trailing email/host comment).
		fields := strings.Fields(s)
		norm := s
		if len(fields) >= 2 {
			norm = fields[0] + " " + fields[1]
		}
		return rec, norm, nil
	}
	return nil, "", fmt.Errorf("crypto: unsupported recipient %q (expected age1... key, ssh-ed25519/ssh-rsa key, or .pub file path)", input)
}

// WrapMasterKey encrypts master to one recipient using age ASCII armor.
func WrapMasterKey(master [32]byte, recipientInput, label string) (*KeyFile, error) {
	rec, norm, err := ParseRecipient(recipientInput)
	if err != nil {
		return nil, err
	}
	var armored bytes.Buffer
	aw := armor.NewWriter(&armored)
	w, err := age.Encrypt(aw, rec)
	if err != nil {
		return nil, fmt.Errorf("crypto: age encrypt: %w", err)
	}
	if _, err := w.Write(master[:]); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if err := aw.Close(); err != nil {
		return nil, err
	}
	return &KeyFile{
		Version:   1,
		ID:        RecipientID(norm),
		Label:     trimWS(label),
		Recipient: norm,
		CreatedAt: time.Now().UTC(),
		Wrapped:   armored.String(),
	}, nil
}

// UnwrapMasterKey tries each KeyFile against identities and returns the first
// unlocked 32-byte master key plus the matching KeyFile ID.
func UnwrapMasterKey(keyFiles []KeyFile, identities []age.Identity) ([32]byte, string, error) {
	var zero [32]byte
	if len(identities) == 0 {
		return zero, "", ErrNoMatchingKey
	}
	for _, kf := range keyFiles {
		ar := armor.NewReader(strings.NewReader(kf.Wrapped))
		r, err := age.Decrypt(ar, identities...)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(r)
		if err != nil || len(raw) != 32 {
			continue
		}
		var out [32]byte
		copy(out[:], raw)
		return out, kf.ID, nil
	}
	return zero, "", ErrNoMatchingKey
}

// EncodeKeyFile serializes a KeyFile to canonical JSON.
func EncodeKeyFile(kf KeyFile) ([]byte, error) {
	b, err := json.MarshalIndent(kf, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// DecodeKeyFile parses a KeyFile from JSON.
func DecodeKeyFile(data []byte) (*KeyFile, error) {
	var kf KeyFile
	if err := json.Unmarshal(data, &kf); err != nil {
		return nil, err
	}
	if kf.Version != 1 || kf.ID == "" || kf.Wrapped == "" {
		return nil, fmt.Errorf("crypto: malformed key file")
	}
	return &kf, nil
}

// LoadIdentitiesFromFile loads age secret keys or an unencrypted SSH private
// key from path.
func LoadIdentitiesFromFile(path string) ([]age.Identity, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	if strings.Contains(text, "AGE-SECRET-KEY-") {
		ids, err := age.ParseIdentities(strings.NewReader(text))
		if err != nil {
			return nil, fmt.Errorf("crypto: parse age identities in %s: %w", path, err)
		}
		return ids, nil
	}
	if strings.Contains(text, "PRIVATE KEY-----") {
		id, err := agessh.ParseIdentity(raw)
		if err != nil {
			return nil, fmt.Errorf("crypto: parse ssh identity in %s: %w", path, err)
		}
		return []age.Identity{id}, nil
	}
	return nil, fmt.Errorf("crypto: no age or SSH private key found in %s", path)
}

// DiscoverIdentities searches standard key locations in priority order:
// extraPaths, FURL_KEY_FILE, SOPS_AGE_KEY_FILE, ~/.config/sops/age/keys.txt,
// ~/.config/furl/keys.txt, ~/.ssh/id_ed25519, ~/.ssh/id_rsa.
// Missing or passphrase-protected files are skipped cleanly.
func DiscoverIdentities(extraPaths ...string) []age.Identity {
	var paths []string
	for _, p := range extraPaths {
		if t := trimWS(p); t != "" {
			paths = append(paths, t)
		}
	}
	for _, env := range []string{"FURL_KEY_FILE", "SOPS_AGE_KEY_FILE"} {
		if v := trimWS(os.Getenv(env)); v != "" {
			paths = append(paths, v)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths,
			filepath.Join(home, ".config", "sops", "age", "keys.txt"),
			filepath.Join(home, ".config", "furl", "keys.txt"),
			filepath.Join(home, ".ssh", "id_ed25519"),
			filepath.Join(home, ".ssh", "id_rsa"),
		)
	}

	seen := map[string]bool{}
	var out []age.Identity
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		ids, err := LoadIdentitiesFromFile(p)
		if err != nil {
			continue
		}
		out = append(out, ids...)
	}
	return out
}

// DiscoverDefaultRecipient finds a public key matching the user's local
// identity (for `furl init --encrypt` when no --recipient is specified):
// checks FURL_KEY_FILE / SOPS_AGE_KEY_FILE / ~/.config/sops/age/keys.txt /
// ~/.config/furl/keys.txt (deriving the age1... public key), then
// ~/.ssh/id_ed25519.pub / ~/.ssh/id_rsa.pub.
func DiscoverDefaultRecipient(extraKeyFile string) (string, error) {
	for _, p := range candidateKeyFiles(extraKeyFile) {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		text := string(raw)
		if strings.Contains(text, "AGE-SECRET-KEY-") {
			ids, err := age.ParseIdentities(strings.NewReader(text))
			if err != nil {
				continue
			}
			for _, id := range ids {
				if x, ok := id.(*age.X25519Identity); ok {
					return x.Recipient().String(), nil
				}
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, pub := range []string{
			filepath.Join(home, ".ssh", "id_ed25519.pub"),
			filepath.Join(home, ".ssh", "id_rsa.pub"),
		} {
			if _, norm, err := ParseRecipient(pub); err == nil {
				return norm, nil
			}
		}
	}
	return "", errors.New("crypto: no default age or SSH key found (pass --recipient or generate one with `furl key gen`)")
}

func candidateKeyFiles(extra string) []string {
	var paths []string
	if t := trimWS(extra); t != "" {
		paths = append(paths, t)
	}
	for _, env := range []string{"FURL_KEY_FILE", "SOPS_AGE_KEY_FILE"} {
		if v := trimWS(os.Getenv(env)); v != "" {
			paths = append(paths, v)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		paths = append(paths,
			filepath.Join(home, ".config", "sops", "age", "keys.txt"),
			filepath.Join(home, ".config", "furl", "keys.txt"),
		)
	}
	return paths
}

// GenerateAgeKeyFile writes a fresh X25519 age private key (mode 0600) to path
// and returns its public `age1...` recipient string. Refuses to overwrite an
// existing file.
func GenerateAgeKeyFile(path string) (string, error) {
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("crypto: key file %s already exists", path)
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	content := fmt.Sprintf("# created: %s\n# public key: %s\n%s\n",
		time.Now().UTC().Format(time.RFC3339),
		id.Recipient().String(),
		id.String(),
	)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", err
	}
	return id.Recipient().String(), nil
}
