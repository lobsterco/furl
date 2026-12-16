package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	defaultUpdateAPIURL       = "https://api.github.com/repos/lobsterco/furl/releases/latest"
	defaultUpdateDownloadBase = "https://github.com/lobsterco/furl/releases/download"

	updateMetadataTimeout = 30 * time.Second
	updateDownloadTimeout = 5 * time.Minute
	updateSmokeTimeout    = 15 * time.Second

	maxUpdateMetadataBytes = 1 << 20   // 1 MiB
	maxUpdateTarballBytes  = 128 << 20 // 128 MiB
	maxUpdateBinaryBytes   = 128 << 20 // 128 MiB
)

var updateTagRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$`)

type updateOptions struct {
	check   bool
	version string
	force   bool
	json    bool
}

type updateConfig struct {
	apiURL         string
	downloadBase   string
	currentVersion string
	exePath        string
	goos           string
	goarch         string
	client         *http.Client
	smokeCheck     func(binPath, tag string) error
}

type updateResult struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	Updated        bool   `json:"updated"`
	UpToDate       bool   `json:"up_to_date"`
	BinaryPath     string `json:"binary_path"`
	Asset          string `json:"asset"`
	SHA256         string `json:"sha256"`
}

func defaultUpdateConfig() (updateConfig, error) {
	apiURL := strings.TrimSpace(os.Getenv("FURL_UPDATE_API_URL"))
	if apiURL == "" {
		apiURL = defaultUpdateAPIURL
	}
	downloadBase := strings.TrimSpace(os.Getenv("FURL_UPDATE_DOWNLOAD_BASE"))
	if downloadBase == "" {
		downloadBase = defaultUpdateDownloadBase
	}
	if err := validateUpdateURL(apiURL); err != nil {
		return updateConfig{}, fmt.Errorf("invalid update API URL: %w", err)
	}
	if err := validateUpdateURL(downloadBase); err != nil {
		return updateConfig{}, fmt.Errorf("invalid update download base URL: %w", err)
	}
	return updateConfig{
		apiURL:         apiURL,
		downloadBase:   downloadBase,
		currentVersion: version,
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
	}, nil
}

func validateUpdateURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		if u.Hostname() == "" {
			return fmt.Errorf("%q is missing a host", raw)
		}
		return nil
	}
	if u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return nil
		}
		return fmt.Errorf("%q must use https:// (plain http is only allowed for localhost test mirrors)", raw)
	}
	if u.Scheme == "" {
		return fmt.Errorf("%q must be an absolute URL", raw)
	}
	return fmt.Errorf("%q must use https://", raw)
}

func parseUpdateArgs(args []string) (updateOptions, error) {
	fs := newFlagSet("update")
	check := fs.Bool("check", false, "check for a newer release without downloading or replacing the binary")
	ver := fs.String("version", "", "install a specific release tag (e.g. v0.4.0)")
	force := fs.Bool("force", false, "reinstall even if the current version matches the target tag")
	asJSON := fs.Bool("json", false, "emit structured JSON")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return updateOptions{}, err
	}
	if len(pos) > 0 {
		return updateOptions{}, fmt.Errorf("update takes no positional arguments (got %q)", pos[0])
	}
	opts := updateOptions{check: *check, force: *force, json: *asJSON}
	versionSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "version" {
			versionSet = true
		}
	})
	if versionSet {
		tag, err := normalizeUpdateTag(*ver)
		if err != nil {
			return updateOptions{}, err
		}
		opts.version = tag
	}
	return opts, nil
}

func normalizeUpdateTag(raw string) (string, error) {
	tag := strings.TrimSpace(raw)
	if tag == "" {
		return "", fmt.Errorf("invalid version tag %q (want e.g. v0.4.0)", raw)
	}
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if !updateTagRe.MatchString(tag) {
		return "", fmt.Errorf("invalid version tag %q (want e.g. v0.4.0)", raw)
	}
	return tag, nil
}

func sameUpdateVersion(current, target string) bool {
	cur := strings.TrimSpace(current)
	if cur == "" || cur == "dev" || strings.Contains(cur, "-dev") {
		return false
	}
	if cur == target {
		return true
	}
	if !strings.HasPrefix(cur, "v") {
		cur = "v" + cur
	}
	return cur == target
}

func updateAssetName(tag, goos, goarch string) (string, error) {
	switch goos {
	case "darwin", "linux":
	default:
		return "", fmt.Errorf("unsupported OS %q (furl releases support darwin and linux)", goos)
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", fmt.Errorf("unsupported architecture %q (furl releases support amd64 and arm64)", goarch)
	}
	return fmt.Sprintf("furl_%s_%s_%s.tar.gz", strings.TrimPrefix(tag, "v"), goos, goarch), nil
}

func cmdUpdate(args []string) error {
	opts, err := parseUpdateArgs(args)
	if err != nil {
		return err
	}
	cfg, err := defaultUpdateConfig()
	if err != nil {
		return err
	}
	return executeUpdate(opts, cfg, os.Stdout)
}

func executeUpdate(opts updateOptions, cfg updateConfig, out io.Writer) error {
	if err := validateUpdateURL(cfg.downloadBase); err != nil {
		return fmt.Errorf("invalid update download base URL: %w", err)
	}
	if opts.version == "" {
		if err := validateUpdateURL(cfg.apiURL); err != nil {
			return fmt.Errorf("invalid update API URL: %w", err)
		}
	}

	exePath, err := resolveUpdateExecutable(cfg.exePath)
	if err != nil {
		return err
	}

	current := cfg.currentVersion
	if current == "" {
		current = version
	}
	goos := cfg.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := cfg.goarch
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	target := opts.version
	if target == "" {
		latest, err := fetchLatestUpdateTag(context.Background(), cfg)
		if err != nil {
			return err
		}
		target = latest
	}

	asset, err := updateAssetName(target, goos, goarch)
	if err != nil {
		return err
	}

	res := updateResult{
		CurrentVersion: current,
		LatestVersion:  target,
		BinaryPath:     exePath,
		Asset:          asset,
	}
	same := sameUpdateVersion(current, target)
	res.UpToDate = same

	if opts.check || (same && !opts.force) {
		return writeUpdateResult(out, opts.json, res)
	}

	checksumsURL := joinUpdateDownloadURL(cfg.downloadBase, target, "checksums.txt")
	checksumData, err := httpGetUpdateBytes(context.Background(), cfg, checksumsURL, updateMetadataTimeout, "", maxUpdateMetadataBytes)
	if err != nil {
		return err
	}
	expectedHex, err := parseUpdateChecksums(checksumData, asset)
	if err != nil {
		return err
	}

	assetURL := joinUpdateDownloadURL(cfg.downloadBase, target, asset)
	tarPath, actualHex, err := downloadUpdateTarball(context.Background(), cfg, assetURL, maxUpdateTarballBytes)
	if err != nil {
		return err
	}
	defer os.Remove(tarPath)

	if err := verifyUpdateDigest(expectedHex, actualHex); err != nil {
		return fmt.Errorf("%s: %w", asset, err)
	}

	tmpBinary, err := extractUpdateBinary(tarPath, filepath.Dir(exePath), maxUpdateBinaryBytes)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpBinary)
		}
	}()

	if err := os.Chmod(tmpBinary, 0o755); err != nil {
		return fmt.Errorf("chmod downloaded binary: %w", err)
	}
	smoke := cfg.smokeCheck
	if smoke == nil {
		smoke = defaultUpdateSmokeCheck
	}
	if err := smoke(tmpBinary, target); err != nil {
		return err
	}
	if err := os.Rename(tmpBinary, exePath); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("replace %s: try 'sudo furl update' or reinstall to ~/.local/bin: %w", exePath, err)
		}
		return fmt.Errorf("replace %s: %w", exePath, err)
	}
	committed = true

	res.Updated = true
	res.UpToDate = false
	res.SHA256 = actualHex
	return writeUpdateResult(out, opts.json, res)
}

func resolveUpdateExecutable(configured string) (string, error) {
	p := configured
	if p == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("locate current executable: %w", err)
		}
		p = exe
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve executable path %s: %w", abs, err)
	}
	return resolved, nil
}

func newUpdateHTTPClient(base *http.Client) *http.Client {
	c := &http.Client{}
	if base != nil {
		*c = *base
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if err := validateUpdateURL(req.URL.String()); err != nil {
			return fmt.Errorf("refusing redirect: %w", err)
		}
		for _, prior := range via {
			if prior.URL != nil && strings.EqualFold(prior.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing redirect downgrade from https to %s", req.URL.Scheme)
			}
		}
		return nil
	}
	return c
}

func (cfg updateConfig) httpClient() *http.Client {
	if cfg.client != nil {
		return newUpdateHTTPClient(cfg.client)
	}
	return newUpdateHTTPClient(http.DefaultClient)
}

type releaseMetadata struct {
	TagName string `json:"tag_name"`
}

func fetchLatestUpdateTag(ctx context.Context, cfg updateConfig) (string, error) {
	body, err := httpGetUpdateBytes(ctx, cfg, cfg.apiURL, updateMetadataTimeout, "application/vnd.github+json", maxUpdateMetadataBytes)
	if err != nil {
		return "", err
	}
	var meta releaseMetadata
	if err := json.Unmarshal(body, &meta); err != nil {
		return "", fmt.Errorf("parse release metadata: %w", err)
	}
	if strings.TrimSpace(meta.TagName) == "" {
		return "", fmt.Errorf("release metadata is missing tag_name")
	}
	tag, err := normalizeUpdateTag(meta.TagName)
	if err != nil {
		return "", fmt.Errorf("release metadata has invalid tag %q", meta.TagName)
	}
	return tag, nil
}

func joinUpdateDownloadURL(base, tag, name string) string {
	return strings.TrimRight(base, "/") + "/" + url.PathEscape(tag) + "/" + url.PathEscape(name)
}

func httpGetUpdateBytes(ctx context.Context, cfg updateConfig, rawURL string, timeout time.Duration, accept string, limit int64) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	cur := cfg.currentVersion
	if cur == "" {
		cur = version
	}
	req.Header.Set("User-Agent", "furl/"+cur)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := cfg.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: unexpected status %s", rawURL, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", rawURL, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("fetch %s: response exceeds %d byte limit", rawURL, limit)
	}
	return data, nil
}

func parseUpdateChecksums(data []byte, asset string) (string, error) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		digest := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name != asset {
			continue
		}
		if len(digest) != 64 {
			return "", fmt.Errorf("checksums.txt entry for %s has invalid sha256 digest", asset)
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return "", fmt.Errorf("checksums.txt entry for %s has invalid sha256 digest", asset)
		}
		return digest, nil
	}
	return "", fmt.Errorf("checksums.txt does not contain an entry for %s", asset)
}

func downloadUpdateTarball(ctx context.Context, cfg updateConfig, rawURL string, limit int64) (string, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, updateDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	cur := cfg.currentVersion
	if cur == "" {
		cur = version
	}
	req.Header.Set("User-Agent", "furl/"+cur)
	resp, err := cfg.httpClient().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download %s: unexpected status %s", rawURL, resp.Status)
	}
	f, err := os.CreateTemp("", "furl-update-download-*")
	if err != nil {
		return "", "", fmt.Errorf("create download temp file: %w", err)
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", "", fmt.Errorf("download %s: %w", rawURL, err)
	}
	if n > limit {
		return "", "", fmt.Errorf("download %s: tarball exceeds %d byte limit", rawURL, limit)
	}
	if err := f.Close(); err != nil {
		return "", "", fmt.Errorf("close download temp file: %w", err)
	}
	cleanup = false
	return tmpPath, hex.EncodeToString(h.Sum(nil)), nil
}

func verifyUpdateDigest(expectedHex, actualHex string) error {
	expected, err := hex.DecodeString(strings.ToLower(expectedHex))
	if err != nil || len(expected) != sha256.Size {
		return fmt.Errorf("invalid expected sha256 digest %q", expectedHex)
	}
	actual, err := hex.DecodeString(strings.ToLower(actualHex))
	if err != nil || len(actual) != sha256.Size {
		return fmt.Errorf("invalid computed sha256 digest %q", actualHex)
	}
	if subtle.ConstantTimeCompare(expected, actual) != 1 {
		return fmt.Errorf("checksum mismatch: expected %s, got %s", strings.ToLower(expectedHex), strings.ToLower(actualHex))
	}
	return nil
}

func validateUpdateArchiveEntry(name string) error {
	if name == "" {
		return fmt.Errorf("archive contains an entry with an empty name")
	}
	n := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(n, "/") {
		return fmt.Errorf("archive contains an unsafe absolute path %q", name)
	}
	if len(n) >= 2 && n[1] == ':' {
		return fmt.Errorf("archive contains an unsafe path %q", name)
	}
	for _, part := range strings.Split(n, "/") {
		if part == ".." {
			return fmt.Errorf("archive contains an unsafe path traversal %q", name)
		}
	}
	return nil
}

func extractUpdateBinary(tarPath, exeDir string, maxBytes int64) (string, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return "", fmt.Errorf("open downloaded tarball: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("open gzip stream: %w", err)
	}
	defer gz.Close()
	maxDecompressed := maxBytes + (4 << 20)
	limitedGZ := &io.LimitedReader{R: gz, N: maxDecompressed + 1}
	tr := tar.NewReader(limitedGZ)

	tmpPath := ""
	var out *os.File
	ok := false
	defer func() {
		if !ok {
			if out != nil {
				_ = out.Close()
			}
			if tmpPath != "" {
				_ = os.Remove(tmpPath)
			}
		}
	}()

	found := false
	for {
		hdr, rerr := tr.Next()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if limitedGZ.N == 0 {
				return "", fmt.Errorf("archive decompressed size exceeds %d byte limit", maxDecompressed)
			}
			return "", fmt.Errorf("read tarball: %w", rerr)
		}
		if err := validateUpdateArchiveEntry(hdr.Name); err != nil {
			return "", err
		}
		switch hdr.Typeflag {
		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return "", fmt.Errorf("archive entry %q is not a regular file (unsafe type %q)", hdr.Name, hdr.Typeflag)
		}
		normalized := strings.ReplaceAll(hdr.Name, "\\", "/")
		clean := path.Clean(strings.TrimPrefix(normalized, "./"))
		if clean != "furl" {
			continue
		}
		if found {
			return "", fmt.Errorf("archive contains more than one furl entry")
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return "", fmt.Errorf("archive entry %q is not a regular file", hdr.Name)
		}
		if hdr.Size < 0 || hdr.Size > maxBytes {
			return "", fmt.Errorf("archive entry %q is %d bytes (limit %d)", hdr.Name, hdr.Size, maxBytes)
		}
		tmp, cerr := os.CreateTemp(exeDir, ".furl-update-*")
		if cerr != nil {
			if errors.Is(cerr, os.ErrPermission) {
				return "", fmt.Errorf("cannot write to %s: try 'sudo furl update' or reinstall to ~/.local/bin: %w", exeDir, cerr)
			}
			return "", fmt.Errorf("create temp binary in %s: %w", exeDir, cerr)
		}
		tmpPath = tmp.Name()
		out = tmp
		n, cerr := io.Copy(out, io.LimitReader(tr, maxBytes+1))
		if cerr != nil {
			return "", fmt.Errorf("extract binary: %w", cerr)
		}
		if n > maxBytes {
			return "", fmt.Errorf("archive entry %q exceeds %d byte limit", hdr.Name, maxBytes)
		}
		if n != hdr.Size {
			return "", fmt.Errorf("archive entry %q is truncated (%d of %d bytes)", hdr.Name, n, hdr.Size)
		}
		if cerr := out.Sync(); cerr != nil {
			return "", fmt.Errorf("sync downloaded binary: %w", cerr)
		}
		if cerr := out.Close(); cerr != nil {
			out = nil
			return "", fmt.Errorf("close downloaded binary: %w", cerr)
		}
		out = nil
		found = true
	}
	if limitedGZ.N == 0 {
		return "", fmt.Errorf("archive decompressed size exceeds %d byte limit", maxDecompressed)
	}
	if !found {
		return "", fmt.Errorf("archive does not contain a furl binary")
	}
	ok = true
	return tmpPath, nil
}

func defaultUpdateSmokeCheck(binPath, tag string) error {
	ctx, cancel := context.WithTimeout(context.Background(), updateSmokeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, binPath, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("downloaded binary failed smoke check: %v: %s", err, strings.TrimSpace(string(out)))
	}
	got := strings.TrimSpace(string(out))
	if got != "furl "+tag {
		return fmt.Errorf("downloaded binary printed unexpected version %q (want furl %s)", got, tag)
	}
	return nil
}

func writeUpdateResult(out io.Writer, asJSON bool, res updateResult) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	switch {
	case res.UpToDate:
		fmt.Fprintf(out, "furl %s is up to date\n", res.CurrentVersion)
	case res.Updated:
		if sameUpdateVersion(res.CurrentVersion, res.LatestVersion) {
			fmt.Fprintf(out, "reinstalled furl %s (%s)\n", res.LatestVersion, res.BinaryPath)
		} else {
			fmt.Fprintf(out, "updated furl %s -> %s (%s)\n", res.CurrentVersion, res.LatestVersion, res.BinaryPath)
		}
	default:
		fmt.Fprintf(out, "update available: %s -> %s (%s)\n", res.CurrentVersion, res.LatestVersion, res.Asset)
	}
	return nil
}
