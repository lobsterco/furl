package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
)

func cmdLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	tokenFlag := fs.String("token", "", "personal access token (skips interactive flow)")
	usernameFlag := fs.String("username", "", "username or email for password login")
	passwordFlag := fs.String("password", "", "password (avoid on shared shells; prompts if omitted)")
	tokenName := fs.String("name", "", "label for the minted CLI token")
	noBrowser := fs.Bool("no-browser", false, "do not automatically open the verification URL in your browser")
	fs.Usage = func() {
		fmt.Print(`usage: furl hub login [host] [--token <tok> | --username <handle> [--password <pw>]]

Authenticate the furl CLI with a furl Hub instance (default: hub.furl.sh).
Without --token or --username, starts a browser device-code login flow.
`)
		fs.PrintDefaults()
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	rawHost := ""
	if len(pos) > 0 {
		rawHost = pos[0]
	}
	hostKey, baseURL, err := furlconfig.NormalizeHubHost(rawHost)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &http.Client{Timeout: 30 * time.Second}

	// Mode 1: explicit personal access token.
	if tok := strings.TrimSpace(*tokenFlag); tok != "" {
		handle, err := fetchHubWhoami(ctx, client, baseURL, tok)
		if err != nil {
			return fmt.Errorf("login: verify token against %s: %w", baseURL, err)
		}
		if err := furlconfig.SaveHubCredential(baseURL, tok, handle); err != nil {
			return err
		}
		fmt.Printf("logged in to %s as %s\n", hostKey, handle)
		return nil
	}

	// Mode 2: direct username + password login.
	if user := strings.TrimSpace(*usernameFlag); user != "" {
		pw := *passwordFlag
		if pw == "" {
			fmt.Fprintf(os.Stderr, "Password for %s@%s: ", user, hostKey)
			if isTerminal(os.Stdin) {
				line, rerr := readTerminalPassword(os.Stdin)
				fmt.Fprintln(os.Stderr)
				if rerr != nil {
					return rerr
				}
				pw = line
			} else {
				line, rerr := bufio.NewReader(os.Stdin).ReadString('\n')
				if rerr != nil && rerr != io.EOF {
					return rerr
				}
				pw = strings.TrimRight(line, "\r\n")
			}
		}
		if pw == "" {
			return fmt.Errorf("login: password cannot be empty")
		}
		label := strings.TrimSpace(*tokenName)
		if label == "" {
			if hn, _ := os.Hostname(); hn != "" {
				label = "furl-cli (" + hn + ")"
			} else {
				label = "furl-cli"
			}
		}
		tok, handle, err := loginHubPassword(ctx, client, baseURL, user, pw, label)
		if err != nil {
			return err
		}
		if err := furlconfig.SaveHubCredential(baseURL, tok, handle); err != nil {
			return err
		}
		fmt.Printf("logged in to %s as %s\n", hostKey, handle)
		return nil
	}

	// Mode 3: interactive browser device-code flow.
	startResp, err := startHubDeviceFlow(ctx, client, baseURL)
	if err != nil {
		return err
	}
	verifyURL := startResp.VerificationURIComplete
	if verifyURL == "" {
		verifyURL = startResp.VerificationURI
		if strings.HasPrefix(verifyURL, "/") {
			verifyURL = baseURL + verifyURL
		}
		if startResp.UserCode != "" {
			sep := "?"
			if strings.Contains(verifyURL, "?") {
				sep = "&"
			}
			verifyURL += sep + "code=" + url.QueryEscape(startResp.UserCode)
		}
	} else if strings.HasPrefix(verifyURL, "/") {
		verifyURL = baseURL + verifyURL
	}

	if err := promptDeviceBrowserLogin(ctx, os.Stdin, os.Stdout, verifyURL, baseURL, startResp.UserCode, *noBrowser, isTerminal(os.Stdin), openBrowserForBase); err != nil {
		return err
	}

	interval := time.Duration(startResp.Interval) * time.Second
	if interval <= 0 {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(time.Duration(startResp.ExpiresIn) * time.Second)
	if startResp.ExpiresIn <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("login: device code expired; run `furl login` again")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		tok, handle, pending, err := pollHubDeviceFlow(ctx, client, baseURL, startResp.DeviceCode)
		if err != nil {
			return err
		}
		if pending {
			continue
		}
		if err := furlconfig.SaveHubCredential(baseURL, tok, handle); err != nil {
			return err
		}
		fmt.Printf("logged in to %s as %s\n", hostKey, handle)
		return nil
	}
}

func cmdLogout(args []string) error {
	fs := flag.NewFlagSet("logout", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Print("usage: furl hub logout [host]\n\nRemove saved credentials for a furl Hub host (default: hub.furl.sh).\n")
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	rawHost := ""
	if len(pos) > 0 {
		rawHost = pos[0]
	}
	hostKey, _, err := furlconfig.NormalizeHubHost(rawHost)
	if err != nil {
		return err
	}
	removed, err := furlconfig.DeleteHubCredential(hostKey)
	if err != nil {
		return err
	}
	if !removed {
		fmt.Printf("not logged in to %s\n", hostKey)
		return nil
	}
	fmt.Printf("logged out of %s\n", hostKey)
	return nil
}

func cmdWhoami(args []string) error {
	fs := flag.NewFlagSet("whoami", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	fs.Usage = func() {
		fmt.Print("usage: furl hub whoami [host] [--json]\n\nVerify and display the authenticated furl Hub user.\n")
		fs.PrintDefaults()
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	rawHost := ""
	if len(pos) > 0 {
		rawHost = pos[0]
	}
	hostKey, baseURL, err := furlconfig.NormalizeHubHost(rawHost)
	if err != nil {
		return err
	}
	tok := furlconfig.LookupHubToken(baseURL)
	if tok == "" {
		return fmt.Errorf("not logged in to %s (run `furl login %s`)", hostKey, hostKey)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &http.Client{Timeout: 15 * time.Second}
	handle, err := fetchHubWhoami(ctx, client, baseURL, tok)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]string{"host": hostKey, "handle": handle})
	}
	fmt.Printf("%s (%s)\n", handle, hostKey)
	return nil
}

func fetchHubWhoami(ctx context.Context, client *http.Client, baseURL, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/whoami", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("hub returned %s: %s", resp.Status, readShortErr(resp.Body))
	}
	var out struct {
		Handle string `json:"handle"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.Handle == "" {
		return "", fmt.Errorf("hub returned empty user handle")
	}
	return out.Handle, nil
}

func loginHubPassword(ctx context.Context, client *http.Client, baseURL, username, password, tokenName string) (string, string, error) {
	body, err := json.Marshal(map[string]string{
		"username":   username,
		"password":   password,
		"token_name": tokenName,
	})
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("login failed (%s): %s", resp.Status, readShortErr(resp.Body))
	}
	var out struct {
		Token  string `json:"token"`
		Handle string `json:"handle"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", err
	}
	if out.Token == "" {
		return "", "", fmt.Errorf("login failed: hub returned empty token")
	}
	return out.Token, out.Handle, nil
}

type hubDeviceStartResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

func validateBrowserURL(rawURL, expectedBaseURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", fmt.Errorf("empty URL")
	}
	for _, r := range rawURL {
		if r <= 0x20 || r == 0x7f {
			return "", fmt.Errorf("URL contains whitespace or control characters")
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("unsupported browser URL scheme %q", u.Scheme)
	}
	if strings.TrimSpace(expectedBaseURL) != "" {
		base, err := url.Parse(strings.TrimSpace(expectedBaseURL))
		if err != nil || !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
			return "", fmt.Errorf("verification URL origin %s://%s does not match Hub %s", u.Scheme, u.Host, expectedBaseURL)
		}
	}
	return u.String(), nil
}

// promptDeviceBrowserLogin guides the user through the browser device-code
// flow. In an interactive terminal (without --no-browser), it matches `gh auth`
// UX: displays the one-time code first and waits for Enter before opening the
// browser so the user can see/copy the code without losing focus. Pressing
// Ctrl-C (ctx cancellation) or Ctrl-D (EOF) aborts cleanly without launching
// the browser.
func promptDeviceBrowserLogin(
	ctx context.Context,
	in io.Reader,
	out io.Writer,
	verifyURL, baseURL, userCode string,
	noBrowser, interactive bool,
	openFn func(rawURL, expectedBaseURL string) error,
) error {
	if !noBrowser && interactive {
		fmt.Fprintf(out, "\n! First copy your one-time code: %s\n", userCode)
		fmt.Fprintf(out, "Press Enter to open %s in your browser... ", verifyURL)
		type readRes struct {
			line string
			err  error
		}
		ch := make(chan readRes, 1)
		go func() {
			line, err := bufio.NewReader(in).ReadString('\n')
			ch <- readRes{line: line, err: err}
		}()
		select {
		case <-ctx.Done():
			fmt.Fprintln(out)
			return ctx.Err()
		case res := <-ch:
			if res.err != nil && res.line == "" {
				fmt.Fprintln(out)
				return fmt.Errorf("login: cancelled")
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if openFn != nil && openFn(verifyURL, baseURL) == nil {
			fmt.Fprintln(out, "Waiting for approval...")
			return nil
		}
		fmt.Fprintf(out, "Could not open browser automatically. Open %s in your browser.\nWaiting for approval...\n", verifyURL)
		return nil
	}
	fmt.Fprintf(out, "\n! First copy your one-time code: %s\nOpen %s in your browser to approve.\n\nWaiting for approval...\n", userCode, verifyURL)
	return nil
}

func openBrowserForBase(rawURL, expectedBaseURL string) error {
	safeURL, err := validateBrowserURL(rawURL, expectedBaseURL)
	if err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", safeURL)
	case "linux":
		cmd = exec.Command("xdg-open", safeURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", safeURL)
	default:
		return fmt.Errorf("unsupported platform %s", runtime.GOOS)
	}
	return cmd.Start()
}

func startHubDeviceFlow(ctx context.Context, client *http.Client, baseURL string) (hubDeviceStartResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/auth/device/start", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return hubDeviceStartResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return hubDeviceStartResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return hubDeviceStartResponse{}, fmt.Errorf("device login failed (%s): %s", resp.Status, readShortErr(resp.Body))
	}
	var out hubDeviceStartResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return hubDeviceStartResponse{}, err
	}
	return out, nil
}

func pollHubDeviceFlow(ctx context.Context, client *http.Client, baseURL, deviceCode string) (token, handle string, pending bool, err error) {
	body, err := json.Marshal(map[string]string{"device_code": deviceCode})
	if err != nil {
		return "", "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/auth/device/poll", bytes.NewReader(body))
	if err != nil {
		return "", "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", false, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Status string `json:"status"`
		Token  string `json:"token"`
		Handle string `json:"handle"`
		Error  string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode == http.StatusAccepted || out.Status == "authorization_pending" {
		return "", "", true, nil
	}
	if resp.StatusCode != http.StatusOK {
		msg := out.Error
		if msg == "" {
			msg = resp.Status
		}
		return "", "", false, fmt.Errorf("device login failed: %s", msg)
	}
	return out.Token, out.Handle, false, nil
}

func readShortErr(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 4096))
	var er struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &er) == nil && er.Error != "" {
		return er.Error
	}
	return strings.TrimSpace(string(b))
}
