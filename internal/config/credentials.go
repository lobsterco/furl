package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultHubHost is the default furl Hub hostname used by `furl login`,
// `furl logout`, and `furl whoami` when no host argument is supplied.
const DefaultHubHost = "hub.furl.sh"

// HubCredential stores one saved bearer token for a furl Hub host.
type HubCredential struct {
	Token     string    `json:"token"`
	Handle    string    `json:"handle,omitempty"`
	Scheme    string    `json:"scheme,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type credentialsFile struct {
	Hosts map[string]HubCredential `json:"hosts"`
}

// CredentialsPath returns ~/.config/furl/credentials.json (or FURL_CREDENTIALS_FILE).
func CredentialsPath() string {
	if p := trimWS(os.Getenv("FURL_CREDENTIALS_FILE")); p != "" {
		return expandTilde(p)
	}
	dir := GlobalDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "credentials.json")
}

// NormalizeHubHost normalizes a user-supplied Hub host or URL (e.g.
// "https://hub.furl.sh/", "hub.furl.sh", "http://localhost:8080") into its
// lowercase host[:port] key and full base URL.
func NormalizeHubHost(raw string) (hostKey string, baseURL string, err error) {
	s := trimWS(raw)
	if s == "" {
		if env := trimWS(os.Getenv("FURL_HUB_HOST")); env != "" {
			s = env
		} else {
			s = DefaultHubHost
		}
	}
	if !strings.Contains(s, "://") {
		hostOnly := s
		if h, _, splitErr := net.SplitHostPort(s); splitErr == nil {
			hostOnly = h
		} else {
			hostOnly = strings.Trim(s, "[]")
		}
		hostOnly = strings.ToLower(hostOnly)
		if hostOnly == "localhost" || hostOnly == "127.0.0.1" || hostOnly == "::1" {
			s = "http://" + s
		} else {
			s = "https://" + s
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", fmt.Errorf("config: parse hub host %q: %w", raw, err)
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("config: invalid hub host %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", fmt.Errorf("config: unsupported hub scheme %q", u.Scheme)
	}
	hostKey = strings.ToLower(u.Host)
	baseURL = u.Scheme + "://" + u.Host
	return hostKey, baseURL, nil
}

// LookupHubToken returns the bearer token for host, preferring FURL_HUB_TOKEN
// over ~/.config/furl/credentials.json. A token saved for https:// is never
// returned for an http:// request on a non-loopback host.
func LookupHubToken(host string) string {
	if tok := trimWS(os.Getenv("FURL_HUB_TOKEN")); tok != "" {
		return tok
	}
	key, baseURL, err := NormalizeHubHost(host)
	if err != nil {
		return ""
	}
	cf, err := readCredentialsFile()
	if err != nil {
		return ""
	}
	cred := cf.Hosts[key]
	credScheme := strings.ToLower(trimWS(cred.Scheme))
	if credScheme == "" {
		credScheme = "https"
	}
	reqScheme := strings.ToLower(strings.TrimSpace(strings.SplitN(baseURL, "://", 2)[0]))
	if reqScheme == "http" && !isLoopbackHubKey(key) && credScheme != "http" {
		return ""
	}
	return trimWS(cred.Token)
}

func isLoopbackHubKey(key string) bool {
	host := key
	if h, _, err := net.SplitHostPort(key); err == nil {
		host = h
	} else {
		host = strings.Trim(key, "[]")
	}
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// SaveHubCredential persists a Hub bearer token with 0600 permissions.
func SaveHubCredential(host, token, handle string) error {
	key, baseURL, err := NormalizeHubHost(host)
	if err != nil {
		return err
	}
	token = trimWS(token)
	if token == "" {
		return fmt.Errorf("config: hub token cannot be empty")
	}
	cf, err := readCredentialsFile()
	if err != nil {
		return err
	}
	if cf.Hosts == nil {
		cf.Hosts = map[string]HubCredential{}
	}
	scheme := strings.ToLower(strings.TrimSpace(strings.SplitN(baseURL, "://", 2)[0]))
	cf.Hosts[key] = HubCredential{
		Token:     token,
		Handle:    trimWS(handle),
		Scheme:    scheme,
		UpdatedAt: time.Now().UTC(),
	}
	return writeCredentialsFile(cf)
}

// DeleteHubCredential removes the saved token for host. Returns true if an
// entry existed.
func DeleteHubCredential(host string) (bool, error) {
	key, _, err := NormalizeHubHost(host)
	if err != nil {
		return false, err
	}
	cf, err := readCredentialsFile()
	if err != nil {
		return false, err
	}
	if _, ok := cf.Hosts[key]; !ok {
		return false, nil
	}
	delete(cf.Hosts, key)
	if err := writeCredentialsFile(cf); err != nil {
		return false, err
	}
	return true, nil
}

// ListHubCredentials returns a copy of all saved Hub credentials.
func ListHubCredentials() (map[string]HubCredential, error) {
	cf, err := readCredentialsFile()
	if err != nil {
		return nil, err
	}
	out := make(map[string]HubCredential, len(cf.Hosts))
	for k, v := range cf.Hosts {
		out[k] = v
	}
	return out, nil
}

func readCredentialsFile() (credentialsFile, error) {
	p := CredentialsPath()
	if p == "" {
		return credentialsFile{Hosts: map[string]HubCredential{}}, nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return credentialsFile{Hosts: map[string]HubCredential{}}, nil
		}
		return credentialsFile{}, err
	}
	var cf credentialsFile
	if len(trimWS(string(data))) == 0 {
		return credentialsFile{Hosts: map[string]HubCredential{}}, nil
	}
	if err := json.Unmarshal(data, &cf); err != nil {
		return credentialsFile{}, fmt.Errorf("config: parse credentials %s: %w", p, err)
	}
	if cf.Hosts == nil {
		cf.Hosts = map[string]HubCredential{}
	}
	return cf, nil
}

func writeCredentialsFile(cf credentialsFile) error {
	p := CredentialsPath()
	if p == "" {
		return fmt.Errorf("config: cannot determine credentials path")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
