package hub

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

var errBlockedAddress = errors.New("hub: outbound connection to private or restricted IP address is forbidden")

func isRestrictedAddr(addr netip.Addr) bool {
	a := addr.Unmap()
	if !a.IsValid() ||
		a.IsLoopback() ||
		a.IsPrivate() ||
		a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() ||
		a.IsMulticast() ||
		a.IsUnspecified() ||
		a.IsInterfaceLocalMulticast() {
		return true
	}
	// Block CGNAT (100.64.0.0/10) and benchmark/documentation ranges.
	if a.Is4() {
		b := a.As4()
		if b[0] == 100 && (b[1]&0xc0) == 64 {
			return true
		}
		if b[0] == 0 || b[0] >= 240 {
			return true
		}
	}
	return false
}

// validateExternalHTTPSURL validates a user-supplied outbound URL (such as a
// push webhook or custom BYOBS S3 endpoint), requiring https:// and rejecting
// loopback, local, and private literal addresses.
func validateExternalHTTPSURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("URL must use https://")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("URL missing host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("URL host %q is not allowed", host)
	}
	if ip, err := netip.ParseAddr(host); err == nil && isRestrictedAddr(ip) {
		return fmt.Errorf("URL IP %q is not allowed", host)
	}
	return nil
}

// newSafeHTTPClient builds an HTTP client that disables redirects and rejects
// private/loopback/link-local/metadata IPs at dial time (blocking DNS rebinding).
func newSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errBlockedAddress
			}
			addr, err := netip.ParseAddr(host)
			if err != nil || isRestrictedAddr(addr) {
				return errBlockedAddress
			}
			return nil
		},
	}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
