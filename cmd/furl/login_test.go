package main

import (
	"bytes"
	"context"
	"io"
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
	if err := promptDeviceBrowserLogin(context.Background(), strings.NewReader("\n"), &out, "https://hub.furl.sh/device?code=ABCD-1234", "https://hub.furl.sh", "ABCD-1234", false, true, openFn); err != nil {
		t.Fatalf("interactive prompt error: %v", err)
	}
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

	// Ctrl-D (EOF) cancels cleanly without launching browser.
	openedURL = ""
	out.Reset()
	if err := promptDeviceBrowserLogin(context.Background(), strings.NewReader(""), &out, "https://hub.furl.sh/device?code=EOF1-2345", "https://hub.furl.sh", "EOF1-2345", false, true, openFn); err == nil {
		t.Fatal("expected error on EOF")
	}
	if openedURL != "" {
		t.Fatalf("EOF unexpectedly opened %q", openedURL)
	}

	// Ctrl-C (context cancellation) unblocks immediately without launching browser.
	openedURL = ""
	out.Reset()
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := promptDeviceBrowserLogin(ctx, pr, &out, "https://hub.furl.sh/device?code=INT1-2345", "https://hub.furl.sh", "INT1-2345", false, true, openFn); err == nil {
		t.Fatal("expected error on cancelled ctx")
	}
	if openedURL != "" {
		t.Fatalf("cancelled ctx unexpectedly opened %q", openedURL)
	}

	// --no-browser / non-interactive mode: never opens browser, still prints code + URL.
	openedURL = ""
	out.Reset()
	if err := promptDeviceBrowserLogin(context.Background(), strings.NewReader(""), &out, "https://hub.furl.sh/device?code=EFGH-5678", "https://hub.furl.sh", "EFGH-5678", true, true, openFn); err != nil {
		t.Fatalf("noBrowser prompt error: %v", err)
	}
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
