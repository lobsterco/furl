package crypto

import (
	"crypto/ed25519"
	"crypto/rand"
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
