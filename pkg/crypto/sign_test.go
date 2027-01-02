package crypto

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func TestSSHSIGSignAndVerifyWithFileAndAgent(t *testing.T) {
	if SSHSigNamespace != "furl-commit" {
		t.Fatalf("SSHSigNamespace = %q, want furl-commit", SSHSigNamespace)
	}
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
	pubLine := strings.TrimRight(string(ssh.MarshalAuthorizedKey(sshPub)), "\r\n")
	if err := os.WriteFile(pubPath, []byte(pubLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(priv, "test-sign")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	payload := []byte(`{"version":1,"manifest":"abc","author_email":"alice@furl.sh"}`)

	// 1. Sign directly via private key file (no ssh-agent).
	t.Setenv("SSH_AUTH_SOCK", "")
	sig, err := SignPayload(payload, pubPath)
	if err != nil {
		t.Fatalf("SignPayload via key file: %v", err)
	}

	allowed, err := ParseAllowedSigners("alice@furl.sh " + pubLine + "\n")
	if err != nil {
		t.Fatal(err)
	}

	// Valid + trusted for matching principal.
	vr := VerifyPayload(payload, sig, allowed, "alice@furl.sh")
	if !vr.Signed || !vr.Valid || !vr.Trusted {
		t.Fatalf("expected valid+trusted, got %+v", vr)
	}

	// Valid but untrusted when author email does not match principal.
	vrWrongPrinc := VerifyPayload(payload, sig, allowed, "mallory@furl.sh")
	if !vrWrongPrinc.Valid || vrWrongPrinc.Trusted {
		t.Fatalf("expected valid+untrusted for wrong principal, got %+v", vrWrongPrinc)
	}

	// Tampered payload must fail cryptographic verification.
	vrTampered := VerifyPayload([]byte(`{"version":1,"manifest":"tampered"}`), sig, allowed, "alice@furl.sh")
	if vrTampered.Valid || vrTampered.Trusted {
		t.Fatalf("tampered payload must fail verify, got %+v", vrTampered)
	}

	// 2. Sign via in-process ssh-agent socket using only the literal public key!
	// Use a short socket path in /tmp so macOS 104-byte Unix socket limit isn't exceeded.
	sockDir, err := os.MkdirTemp("", "furl-agent-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sockPath := filepath.Join(sockDir, "agent.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv, Comment: "alice-agent"}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_ = agent.ServeAgent(kr, conn)
			}(c)
		}
	}()

	t.Setenv("SSH_AUTH_SOCK", sockPath)
	agentSig, err := SignPayload(payload, pubLine)
	if err != nil {
		t.Fatalf("SignPayload via ssh-agent: %v", err)
	}
	vrAgent := VerifyPayload(payload, agentSig, allowed, "alice@furl.sh")
	if !vrAgent.Valid || !vrAgent.Trusted {
		t.Fatalf("agent signature verify failed: %+v", vrAgent)
	}
}

func TestParseAllowedSignersOptionsAndEmptyPrincipal(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubLine := strings.TrimRight(string(ssh.MarshalAuthorizedKey(sshPub)), "\r\n")
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"version":1,"manifest":"options-test"}`)
	sig, err := SignPayloadWithSigner(payload, signer)
	if err != nil {
		t.Fatal(err)
	}

	// A key restricted to another namespace must be skipped entirely.
	wrongNS, err := ParseAllowedSigners("alice@furl.sh namespaces=\"git\" " + pubLine + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(wrongNS) != 0 {
		t.Fatalf("namespaces=git key should be skipped, got %d entries", len(wrongNS))
	}
	if vr := VerifyPayload(payload, sig, wrongNS, "alice@furl.sh"); vr.Trusted {
		t.Fatalf("wrong-namespace key trusted: %+v", vr)
	}

	// A matching or comma-list namespace including furl-commit is accepted.
	for _, ns := range []string{"furl-commit", "git,furl-commit"} {
		allowed, err := ParseAllowedSigners("alice@furl.sh namespaces=\"" + ns + "\" " + pubLine + "\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(allowed) != 1 {
			t.Fatalf("namespaces=%s: got %d entries, want 1", ns, len(allowed))
		}
		if vr := VerifyPayload(payload, sig, allowed, "alice@furl.sh"); !vr.Valid || !vr.Trusted {
			t.Fatalf("namespaces=%s verify failed: %+v", ns, vr)
		}
	}

	// The removed furl-snapshot namespace is rejected by allowed_signers
	// namespace filters and by signature verification.
	legacyNS, err := ParseAllowedSigners("alice@furl.sh namespaces=\"furl-snapshot\" " + pubLine + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyNS) != 0 {
		t.Fatalf("namespaces=furl-snapshot key should be skipped, got %d entries", len(legacyNS))
	}
	legacyRaw, err := signer.Sign(rand.Reader, sshSigBlob("furl-snapshot", payload))
	if err != nil {
		t.Fatal(err)
	}
	legacySig := &Signature{
		Format:    SSHSigFormat,
		PublicKey: pubLine,
		Signature: base64.StdEncoding.EncodeToString(ssh.Marshal(legacyRaw)),
	}
	matching, err := ParseAllowedSigners("alice@furl.sh " + pubLine + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if vr := VerifyPayload(payload, legacySig, matching, "alice@furl.sh"); !vr.Signed || vr.Valid || vr.Trusted {
		t.Fatalf("signature under removed furl-snapshot namespace verified: %+v", vr)
	}

	// Expired valid-before keys are skipped; future ones are accepted.
	expired, err := ParseAllowedSigners("alice@furl.sh valid-before=\"20000101\" " + pubLine + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 0 {
		t.Fatalf("expired valid-before key should be skipped, got %d", len(expired))
	}
	valid, err := ParseAllowedSigners("alice@furl.sh valid-before=\"29991231\" " + pubLine + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(valid) != 1 {
		t.Fatalf("future valid-before key should be accepted, got %d", len(valid))
	}

	// OpenSSH UTC "Z" times are accepted for valid-before and valid-after.
	zCases := []struct {
		name      string
		option    string
		wantCount int
	}{
		{"future-zulu-valid-before", `valid-before="20301231Z"`, 1},
		{"expired-zulu-valid-before", `valid-before="20200101Z"`, 0},
		{"future-zulu-valid-after", `valid-after="20990101Z"`, 0},
		{"past-zulu-valid-after", `valid-after="20200101Z"`, 1},
		{"invalid-valid-after-fails-closed", `valid-after="not-a-time"`, 0},
	}
	for _, tc := range zCases {
		allowed, err := ParseAllowedSigners("alice@furl.sh " + tc.option + " " + pubLine + "\n")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(allowed) != tc.wantCount {
			t.Fatalf("%s: got %d entries, want %d", tc.name, len(allowed), tc.wantCount)
		}
	}

	// With no expected principal, a matching key must not be treated as trusted.
	wildcard, err := ParseAllowedSigners("* " + pubLine + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if vr := VerifyPayload(payload, sig, wildcard, ""); !vr.Valid || vr.Trusted {
		t.Fatalf("empty expected principal must not trust wildcard allowed signer: %+v", vr)
	}
	if vr := VerifyPayload(payload, sig, wildcard, "alice@furl.sh"); !vr.Valid || !vr.Trusted {
		t.Fatalf("wildcard principal should trust non-empty expected principal: %+v", vr)
	}
}
