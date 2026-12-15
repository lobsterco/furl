package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHubCredentialsRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("FURL_CREDENTIALS_FILE", p)
	t.Setenv("FURL_HUB_TOKEN", "")

	if err := SaveHubCredential("https://Hub.Furl.sh/", "furl_secret_123", "taylor"); err != nil {
		t.Fatalf("SaveHubCredential: %v", err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat credentials: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 perms, got %o", fi.Mode().Perm())
	}
	if got := LookupHubToken("hub.furl.sh"); got != "furl_secret_123" {
		t.Fatalf("LookupHubToken = %q, want furl_secret_123", got)
	}

	t.Setenv("FURL_HUB_TOKEN", "furl_env_override")
	if got := LookupHubToken("hub.furl.sh"); got != "furl_env_override" {
		t.Fatalf("LookupHubToken env override = %q, want furl_env_override", got)
	}
	t.Setenv("FURL_HUB_TOKEN", "")

	deleted, err := DeleteHubCredential("hub.furl.sh")
	if err != nil || !deleted {
		t.Fatalf("DeleteHubCredential = (%v, %v), want (true, nil)", deleted, err)
	}
	if got := LookupHubToken("hub.furl.sh"); got != "" {
		t.Fatalf("LookupHubToken after delete = %q, want empty", got)
	}
}

func TestHubCredentialsNotSentOverPlaintextHTTP(t *testing.T) {
	p := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("FURL_CREDENTIALS_FILE", p)
	t.Setenv("FURL_HUB_TOKEN", "")

	if err := SaveHubCredential("https://hub.furl.sh", "furl_https_secret", "taylor"); err != nil {
		t.Fatal(err)
	}
	if got := LookupHubToken("https://hub.furl.sh"); got != "furl_https_secret" {
		t.Fatalf("https lookup = %q, want token", got)
	}
	if got := LookupHubToken("hub.furl.sh"); got != "furl_https_secret" {
		t.Fatalf("host-only default https lookup = %q, want token", got)
	}
	if got := LookupHubToken("http://hub.furl.sh"); got != "" {
		t.Fatalf("https token leaked over http: %q", got)
	}

	// Loopback http is allowed for local development.
	if err := SaveHubCredential("http://127.0.0.1:8080", "local_secret", "dev"); err != nil {
		t.Fatal(err)
	}
	if got := LookupHubToken("http://127.0.0.1:8080"); got != "local_secret" {
		t.Fatalf("loopback http lookup = %q, want local_secret", got)
	}
	if got := LookupHubToken("http://localhost:8080"); got != "" {
		t.Fatalf("unrelated loopback host returned token: %q", got)
	}
}
