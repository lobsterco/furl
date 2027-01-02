package crypto

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

const (
	// SSHSigFormat identifies furl's OpenSSH SSHSIG commit signature encoding.
	SSHSigFormat = "sshsig-v1"
	// SSHSigNamespace domain-separates furl commit signatures from other SSHSIG uses.
	// The clean-start wire rename moved it from the legacy "furl-snapshot" value;
	// signatures made under the old namespace do not verify.
	SSHSigNamespace = "furl-commit"
)

// Signature is a cryptographic signature embedded inside a Commit.
type Signature struct {
	Format    string `json:"format"`
	PublicKey string `json:"public_key"`
	Signature string `json:"signature"`
}

// AllowedSigner is one parsed entry from an OpenSSH allowed_signers file.
type AllowedSigner struct {
	Principals []string
	PublicKey  ssh.PublicKey
	KeyLine    string
}

// VerifyResult describes cryptographic validity and trust status of a signature.
type VerifyResult struct {
	Signed         bool     `json:"signed"`
	Valid          bool     `json:"valid"`
	Trusted        bool     `json:"trusted"`
	KeyFingerprint string   `json:"key_fingerprint,omitempty"`
	PublicKey      string   `json:"public_key,omitempty"`
	Principals     []string `json:"principals,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

// SignPayload signs payload with the resolved SSH signer (trying ssh-agent
// first so passphrase-protected keys, 1Password, Touch ID, and YubiKeys work
// without prompts, then falling back to local SSH private key files).
func SignPayload(payload []byte, signingKeySpec string) (*Signature, error) {
	signer, closer, err := resolveSSHSigner(signingKeySpec)
	if err != nil {
		return nil, err
	}
	if closer != nil {
		defer closer()
	}
	return SignPayloadWithSigner(payload, signer)
}

// SignPayloadWithSigner signs payload using an explicit ssh.Signer in the
// OpenSSH SSHSIG format under namespace "furl-commit".
func SignPayloadWithSigner(payload []byte, signer ssh.Signer) (*Signature, error) {
	if signer == nil {
		return nil, fmt.Errorf("crypto: nil ssh signer")
	}
	toSign := sshSigBlob(SSHSigNamespace, payload)
	sig, err := signer.Sign(rand.Reader, toSign)
	if err != nil {
		return nil, fmt.Errorf("crypto: ssh sign: %w", err)
	}
	pubLine := strings.TrimRight(string(ssh.MarshalAuthorizedKey(signer.PublicKey())), "\r\n")
	return &Signature{
		Format:    SSHSigFormat,
		PublicKey: pubLine,
		Signature: base64.StdEncoding.EncodeToString(ssh.Marshal(sig)),
	}, nil
}

// VerifyPayload checks sig against payload and optionally evaluates trust
// against allowed signers and expectedPrincipal (typically author email).
func VerifyPayload(payload []byte, sig *Signature, allowed []AllowedSigner, expectedPrincipal string) VerifyResult {
	if sig == nil {
		return VerifyResult{Signed: false, Reason: "unsigned commit"}
	}
	if sig.Format != SSHSigFormat {
		return VerifyResult{Signed: true, Valid: false, Reason: fmt.Sprintf("unsupported signature format %q", sig.Format)}
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(sig.PublicKey))
	if err != nil {
		return VerifyResult{Signed: true, Valid: false, Reason: fmt.Sprintf("invalid signature public key: %v", err)}
	}
	fp := ssh.FingerprintSHA256(pub)
	rawSig, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil {
		return VerifyResult{Signed: true, Valid: false, KeyFingerprint: fp, PublicKey: sig.PublicKey, Reason: fmt.Sprintf("invalid base64 signature: %v", err)}
	}
	var sshSig ssh.Signature
	if err := ssh.Unmarshal(rawSig, &sshSig); err != nil {
		return VerifyResult{Signed: true, Valid: false, KeyFingerprint: fp, PublicKey: sig.PublicKey, Reason: fmt.Sprintf("malformed ssh signature: %v", err)}
	}

	toSign := sshSigBlob(SSHSigNamespace, payload)
	if err := pub.Verify(toSign, &sshSig); err != nil {
		return VerifyResult{
			Signed:         true,
			Valid:          false,
			KeyFingerprint: fp,
			PublicKey:      sig.PublicKey,
			Reason:         "signature verification failed (payload modified or key mismatch)",
		}
	}

	res := VerifyResult{
		Signed:         true,
		Valid:          true,
		KeyFingerprint: fp,
		PublicKey:      sig.PublicKey,
	}
	if len(allowed) == 0 {
		res.Reason = "valid signature (no allowed_signers configured)"
		return res
	}
	pubWire := pub.Marshal()
	var matchedPrincipals []string
	keyMatched := false
	for _, entry := range allowed {
		if !bytes.Equal(entry.PublicKey.Marshal(), pubWire) {
			continue
		}
		keyMatched = true
		matchedPrincipals = append(matchedPrincipals, entry.Principals...)
		if expectedPrincipal != "" && principalMatches(entry.Principals, expectedPrincipal) {
			res.Trusted = true
		}
	}
	res.Principals = matchedPrincipals
	switch {
	case res.Trusted:
		res.Reason = "good trusted signature"
	case expectedPrincipal == "":
		res.Reason = "valid signature, but no expected principal was provided to evaluate trust"
	case keyMatched:
		res.Reason = fmt.Sprintf("valid signature, but key principals %v do not match author %q", matchedPrincipals, expectedPrincipal)
	default:
		res.Reason = "valid signature from untrusted key (not in allowed_signers)"
	}
	return res
}

// LoadAllowedSigners parses one or more OpenSSH allowed_signers files. Missing
// files are ignored cleanly.
func LoadAllowedSigners(paths ...string) ([]AllowedSigner, error) {
	var out []AllowedSigner
	for _, p := range paths {
		if strings.Trim(p, " \t\r\n\v\f") == "" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("crypto: read allowed_signers %s: %w", p, err)
		}
		parsed, err := ParseAllowedSigners(string(data))
		if err != nil {
			return nil, fmt.Errorf("crypto: parse allowed_signers %s: %w", p, err)
		}
		out = append(out, parsed...)
	}
	return out, nil
}

// ParseAllowedSigners parses OpenSSH allowed_signers format:
//
//	<principal1,principal2> [options] <key-type> <base64-key> [comment]
func ParseAllowedSigners(text string) ([]AllowedSigner, error) {
	var out []AllowedSigner
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.Trim(sc.Text(), " \t\r\n\v\f")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Split first whitespace-delimited field = principals list.
		idx := strings.IndexAny(line, " \t")
		if idx < 0 {
			continue
		}
		princField := line[:idx]
		rest := strings.Trim(line[idx+1:], " \t")
		// Optional options field (e.g. namespaces="git") sits before key type.
		if !looksLikeSSHKeyType(rest) {
			var optFields []string
			for i := 0; i < 16 && !looksLikeSSHKeyType(rest); i++ {
				field, keyPart := splitFirstOptionField(rest)
				if field == "" {
					break
				}
				optFields = append(optFields, field)
				next := strings.Trim(keyPart, " \t")
				if next == rest {
					break
				}
				rest = next
			}
			namespaces, hasNamespaces, validBefore, hasValidBefore, validAfter, hasValidAfter := parseAllowedSignerOptions(strings.Join(optFields, ","))
			if hasNamespaces {
				nsOK := false
				for _, ns := range namespaces {
					if ns == SSHSigNamespace {
						nsOK = true
						break
					}
				}
				if !nsOK {
					continue
				}
			}
			now := time.Now().UTC()
			if hasValidBefore && !now.Before(validBefore) {
				continue
			}
			if hasValidAfter && now.Before(validAfter) {
				continue
			}
		}
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(rest))
		if err != nil {
			return nil, fmt.Errorf("invalid public key on line %q: %w", line, err)
		}
		var principals []string
		for _, pr := range strings.Split(princField, ",") {
			if pr = strings.Trim(pr, " \t"); pr != "" {
				principals = append(principals, pr)
			}
		}
		out = append(out, AllowedSigner{
			Principals: principals,
			PublicKey:  pub,
			KeyLine:    strings.TrimRight(string(ssh.MarshalAuthorizedKey(pub)), "\r\n"),
		})
	}
	return out, sc.Err()
}

func looksLikeSSHKeyType(s string) bool {
	return strings.HasPrefix(s, "ssh-") ||
		strings.HasPrefix(s, "ecdsa-sha2-") ||
		strings.HasPrefix(s, "sk-ssh-") ||
		strings.HasPrefix(s, "sk-ecdsa-")
}

func splitFirstOptionField(s string) (field, rest string) {
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inQuote = !inQuote
		case ' ', '\t':
			if !inQuote {
				return s[:i], strings.TrimLeft(s[i:], " \t")
			}
		}
	}
	return s, ""
}

func splitQuotedCommaList(s string) []string {
	var parts []string
	start := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inQuote = !inQuote
		case ',':
			if !inQuote {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func unquoteOptionValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		if s, err := strconv.Unquote(v); err == nil {
			return s
		}
		return v[1 : len(v)-1]
	}
	return v
}

func parseAllowedSignerTime(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		"20060102Z",
		"200601021504Z",
		"20060102150405Z",
		"20060102",
		"200601021504",
		"20060102150405",
		time.RFC3339,
	} {
		if t, err := time.ParseInLocation(layout, v, time.UTC); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// maxAllowedSignerTime is used as a fail-closed valid-after value when the
// option cannot be parsed: every "now" is before it, so the key is skipped.
var maxAllowedSignerTime = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

func parseAllowedSignerOptions(opt string) (namespaces []string, hasNamespaces bool, validBefore time.Time, hasValidBefore bool, validAfter time.Time, hasValidAfter bool) {
	for _, part := range splitQuotedCommaList(opt) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = unquoteOptionValue(v)
		switch k {
		case "namespaces":
			hasNamespaces = true
			for _, ns := range strings.Split(v, ",") {
				if ns = strings.TrimSpace(ns); ns != "" {
					namespaces = append(namespaces, ns)
				}
			}
		case "valid-before":
			hasValidBefore = true
			if t, ok := parseAllowedSignerTime(v); ok {
				validBefore = t
			} else {
				// Fail closed when the expiry cannot be parsed.
				validBefore = time.Unix(0, 0)
			}
		case "valid-after":
			hasValidAfter = true
			if t, ok := parseAllowedSignerTime(v); ok {
				validAfter = t
			} else {
				// Fail closed when the start time cannot be parsed.
				validAfter = maxAllowedSignerTime
			}
		}
	}
	return namespaces, hasNamespaces, validBefore, hasValidBefore, validAfter, hasValidAfter
}

func principalMatches(principals []string, target string) bool {
	target = strings.ToLower(strings.Trim(target, " \t"))
	for _, p := range principals {
		lp := strings.ToLower(p)
		if lp == "*" || lp == target {
			return true
		}
		if ok, _ := filepath.Match(lp, target); ok {
			return true
		}
	}
	return false
}

// sshSigBlob builds the exact OpenSSH PROTOCOL.sshsig signed data payload:
//
//	byte[6] "SSHSIG"
//	string  namespace
//	string  reserved ("")
//	string  hash_algorithm ("sha512")
//	string  H(message)
func sshSigBlob(namespace string, message []byte) []byte {
	sum := sha512.Sum512(message)
	type sshSigWrapper struct {
		Namespace string
		Reserved  string
		HashAlg   string
		Hash      []byte
	}
	body := ssh.Marshal(sshSigWrapper{
		Namespace: namespace,
		Reserved:  "",
		HashAlg:   "sha512",
		Hash:      sum[:],
	})
	out := make([]byte, 6+len(body))
	copy(out, "SSHSIG")
	copy(out[6:], body)
	return out
}

func resolveSSHSigner(spec string) (ssh.Signer, func(), error) {
	spec = strings.Trim(spec, " \t\r\n\v\f")

	// Try to parse an expected public key when spec is a literal SSH pubkey or
	// points to a .pub file (or a private key with a sibling .pub file).
	var wantPub ssh.PublicKey
	var privPath string
	if spec != "" {
		if looksLikeSSHKeyType(spec) {
			pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(spec))
			if err != nil {
				return nil, nil, fmt.Errorf("crypto: parse signing public key: %w", err)
			}
			wantPub = pub
		} else {
			expanded := spec
			if strings.HasPrefix(expanded, "~/") {
				if home, err := os.UserHomeDir(); err == nil {
					expanded = filepath.Join(home, expanded[2:])
				}
			}
			if strings.HasSuffix(expanded, ".pub") {
				data, err := os.ReadFile(expanded)
				if err != nil {
					return nil, nil, fmt.Errorf("crypto: read signing public key %s: %w", expanded, err)
				}
				pub, _, _, _, err := ssh.ParseAuthorizedKey(data)
				if err != nil {
					return nil, nil, fmt.Errorf("crypto: parse signing public key %s: %w", expanded, err)
				}
				wantPub = pub
				privPath = strings.TrimSuffix(expanded, ".pub")
			} else {
				privPath = expanded
				if data, err := os.ReadFile(expanded + ".pub"); err == nil {
					if pub, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
						wantPub = pub
					}
				}
			}
		}
	}

	// 1. Try ssh-agent (SSH_AUTH_SOCK) first!
	if signer, closer, ok := signerFromAgent(wantPub); ok {
		return signer, closer, nil
	}

	// 2. Fallback to explicit private key file.
	if privPath != "" {
		s, err := loadSSHPrivateKeyFile(privPath)
		if err != nil {
			return nil, nil, err
		}
		return s, nil, nil
	}
	if wantPub != nil {
		return nil, nil, fmt.Errorf("crypto: signing key %s not found in ssh-agent and no local private key path available", ssh.FingerprintSHA256(wantPub))
	}

	// 3. Auto-discover default ~/.ssh private keys when spec is empty.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, name := range []string{"id_ed25519", "id_rsa"} {
			cand := filepath.Join(home, ".ssh", name)
			if _, err := os.Stat(cand); err == nil {
				s, err := loadSSHPrivateKeyFile(cand)
				if err == nil {
					return s, nil, nil
				}
			}
		}
	}
	return nil, nil, errors.New("crypto: no SSH signing key found (set user.signing_key, start ssh-agent, or create ~/.ssh/id_ed25519)")
}

func signerFromAgent(wantPub ssh.PublicKey) (ssh.Signer, func(), bool) {
	sock := strings.Trim(os.Getenv("SSH_AUTH_SOCK"), " \t\r\n\v\f")
	if sock == "" {
		return nil, nil, false
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, nil, false
	}
	ag := agent.NewClient(conn)
	signers, err := ag.Signers()
	if err != nil || len(signers) == 0 {
		_ = conn.Close()
		return nil, nil, false
	}
	closer := func() { _ = conn.Close() }
	if wantPub == nil {
		return signers[0], closer, true
	}
	wantWire := wantPub.Marshal()
	for _, s := range signers {
		if bytes.Equal(s.PublicKey().Marshal(), wantWire) {
			return s, closer, true
		}
	}
	_ = conn.Close()
	return nil, nil, false
}

func loadSSHPrivateKeyFile(path string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("crypto: read ssh signing key %s: %w", path, err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		var passErr *ssh.PassphraseMissingError
		if errors.As(err, &passErr) {
			return nil, fmt.Errorf("crypto: ssh signing key %s is passphrase-protected; add it to ssh-agent (`ssh-add %s`)", path, path)
		}
		return nil, fmt.Errorf("crypto: parse ssh signing key %s: %w", path, err)
	}
	return signer, nil
}
