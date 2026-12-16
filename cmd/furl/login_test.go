package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestPromptDeviceBrowserLogin(t *testing.T) {
	var openedURL string
	openFn := func(rawURL, expectedBaseURL string) error {
		openedURL = rawURL
		return nil
	}

	// Interactive mode: shows one-time code, waits for Enter, then opens browser.
	var out bytes.Buffer
	promptDeviceBrowserLogin(strings.NewReader("\n"), &out, "https://hub.furl.sh/device?code=ABCD-1234", "https://hub.furl.sh", "ABCD-1234", false, true, openFn)
	got := out.String()
	for _, want := range []string{
		"! First copy your one-time code: ABCD-1234",
		"Press Enter to open https://hub.furl.sh/device?code=ABCD-1234 in your browser...",
		"Waiting for approval...",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("interactive prompt missing %q:\n%s", want, got)
		}
	}
	if openedURL != "https://hub.furl.sh/device?code=ABCD-1234" {
		t.Fatalf("openedURL = %q, want device URL", openedURL)
	}

	// --no-browser / non-interactive mode: never opens browser, still prints code + URL.
	openedURL = ""
	out.Reset()
	promptDeviceBrowserLogin(strings.NewReader(""), &out, "https://hub.furl.sh/device?code=EFGH-5678", "https://hub.furl.sh", "EFGH-5678", true, true, openFn)
	if openedURL != "" {
		t.Fatalf("noBrowser unexpectedly opened %q", openedURL)
	}
	if !strings.Contains(out.String(), "EFGH-5678") || !strings.Contains(out.String(), "https://hub.furl.sh/device?code=EFGH-5678") {
		t.Fatalf("noBrowser prompt missing code/url:\n%s", out.String())
	}
}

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
