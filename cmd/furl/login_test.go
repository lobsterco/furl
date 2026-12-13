package main

import "testing"

func TestValidateBrowserURL(t *testing.T) {
	base := "https://hub.furl.sh"

	if got, err := validateBrowserURL("https://hub.furl.sh/device?code=ABCD-1234", base); err != nil || got != "https://hub.furl.sh/device?code=ABCD-1234" {
		t.Fatalf("valid URL rejected: got=%q err=%v", got, err)
	}

	for _, bad := range []string{
		"",
		"file:///System/Applications/Calculator.app",
		"javascript:alert(1)",
		"smb://attacker/share/payload",
		`\\attacker\share\payload.exe`,
		"-a Calculator",
		"https://evil.example/device?code=ABCD-1234",
		"http://hub.furl.sh/device?code=ABCD-1234",
		"https://hub.furl.sh/device?code=ABCD\n1234",
	} {
		if got, err := validateBrowserURL(bad, base); err == nil {
			t.Fatalf("expected error for %q, got %q", bad, got)
		}
	}
}
