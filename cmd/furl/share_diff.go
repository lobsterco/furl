package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/pkg/diff"
)

const (
	shareMaxJSONBytes  = 8 << 20
	shareMaxAssets     = 64
	shareMaxAssetBytes = 2 << 20
	shareMinTTL        = time.Hour
	shareMaxTTL        = 30 * 24 * time.Hour
	shareDefaultTTL    = shareMaxTTL
)

type shareDiffAssetPayload struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	DataBase64  string `json:"data_base64"`
}

type shareDiffUploadPayload struct {
	Title  string                  `json:"title,omitempty"`
	TTL    string                  `json:"ttl,omitempty"`
	Report diff.Report             `json:"report"`
	Assets []shareDiffAssetPayload `json:"assets,omitempty"`
}

type shareDiffResponse struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	OGImage   string `json:"og_image"`
	ExpiresAt string `json:"expires_at"`
}

type shareDiffOptions struct {
	Hub        string
	TTL        string
	ScratchDir string
	RepoDir    string
	AsJSON     bool
}

func parseShareTTLOption(raw string) (time.Duration, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return shareDefaultTTL, nil
	}
	var d time.Duration
	if len(s) > 1 && (strings.HasSuffix(s, "d") || strings.HasSuffix(s, "w")) {
		unit := 24 * time.Hour
		if strings.HasSuffix(s, "w") {
			unit = 7 * 24 * time.Hour
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-1]), 64)
		if err != nil {
			return 0, fmt.Errorf("invalid --ttl %q", raw)
		}
		d = time.Duration(n * float64(unit))
	} else {
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("invalid --ttl %q (examples: 24h, 7d, 30d)", raw)
		}
		d = parsed
	}
	if d < shareMinTTL {
		return 0, fmt.Errorf("--ttl must be at least 1h")
	}
	if d > shareMaxTTL {
		return 0, fmt.Errorf("--ttl must be at most 30d")
	}
	return d, nil
}

func sharePathWithinDir(dir, file string) bool {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(file) == "" {
		return false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	absFile, err := filepath.Abs(file)
	if err != nil {
		return false
	}
	contains := func(root, target string) bool {
		rel, relErr := filepath.Rel(root, target)
		if relErr != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
			return false
		}
		return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if !contains(absDir, absFile) {
		return false
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return false
	}
	realFile, err := filepath.EvalSymlinks(absFile)
	if err != nil {
		return false
	}
	return contains(realDir, realFile)
}

func cliShareImageType(filePath string, data []byte) (contentType, ext string, ok bool) {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".png":
		if bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
			return "image/png", ".png", true
		}
	case ".jpg", ".jpeg":
		if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
			return "image/jpeg", ".jpg", true
		}
	case ".webp":
		if len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
			return "image/webp", ".webp", true
		}
	}
	return "", "", false
}

func buildShareDiffPayload(report *diff.Report, scratchDir, repoDir string) (diff.Report, []shareDiffAssetPayload, error) {
	out := diff.Report{Version: 1, From: report.From, To: report.To, Files: make([]diff.FileDiff, len(report.Files))}
	var assets []shareDiffAssetPayload
	seen := map[string]string{}

	encodePath := func(raw, allowedRepoRel string) (string, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return "", nil
		}
		allowed := sharePathWithinDir(scratchDir, raw)
		if !allowed && repoDir != "" && allowedRepoRel != "" {
			expected := filepath.Join(repoDir, filepath.FromSlash(allowedRepoRel))
			if cleanRaw, err1 := filepath.Abs(raw); err1 == nil {
				if cleanExp, err2 := filepath.Abs(expected); err2 == nil && cleanRaw == cleanExp && sharePathWithinDir(repoDir, raw) {
					allowed = true
				}
			}
		}
		if !allowed {
			return "", nil
		}
		if existing, ok := seen[raw]; ok {
			return existing, nil
		}
		fi, err := os.Lstat(raw)
		if err != nil || !fi.Mode().IsRegular() {
			return "", nil
		}
		f, err := os.Open(raw)
		if err != nil {
			return "", nil
		}
		data, readErr := io.ReadAll(io.LimitReader(f, shareMaxAssetBytes+1))
		_ = f.Close()
		if readErr != nil || len(data) == 0 || len(data) > shareMaxAssetBytes {
			return "", nil
		}
		contentType, ext, ok := cliShareImageType(raw, data)
		if !ok {
			return "", nil
		}
		if len(assets) >= shareMaxAssets {
			return "", fmt.Errorf("share: too many image assets (max %d)", shareMaxAssets)
		}
		name := fmt.Sprintf("asset-%d%s", len(assets)+1, ext)
		assets = append(assets, shareDiffAssetPayload{
			Name:        name,
			ContentType: contentType,
			DataBase64:  base64.StdEncoding.EncodeToString(data),
		})
		seen[raw] = name
		return name, nil
	}

	for i, f := range report.Files {
		fc := f
		if len(f.Sections) > 0 {
			fc.Sections = make([]diff.Section, len(f.Sections))
			for j, sec := range f.Sections {
				sc := sec
				oldName, err := encodePath(sc.OldFile, "")
				if err != nil {
					return out, nil, err
				}
				newName, err := encodePath(sc.NewFile, f.Path)
				if err != nil {
					return out, nil, err
				}
				diffName, err := encodePath(sc.DiffFile, "")
				if err != nil {
					return out, nil, err
				}
				sc.OldFile = oldName
				sc.NewFile = newName
				sc.DiffFile = diffName
				fc.Sections[j] = sc
			}
		}
		out.Files[i] = fc
	}
	return out, assets, nil
}

func shareDiffReport(report *diff.Report, opts shareDiffOptions) error {
	ttl, err := parseShareTTLOption(opts.TTL)
	if err != nil {
		return fmt.Errorf("share: %w", err)
	}

	rawHub := strings.TrimSpace(opts.Hub)
	if rawHub == "" {
		rawHub = strings.TrimSpace(os.Getenv("FURL_HUB_URL"))
	}
	_, baseURL, err := furlconfig.NormalizeHubHost(rawHub)
	if err != nil {
		return fmt.Errorf("share: %w", err)
	}

	sharedReport, assets, err := buildShareDiffPayload(report, opts.ScratchDir, opts.RepoDir)
	if err != nil {
		return err
	}
	title := "Shared furl diff"
	if report.From != "" || report.To != "" {
		title = fmt.Sprintf("furl diff %s -> %s", report.From, report.To)
	}
	payload := shareDiffUploadPayload{
		Title:  title,
		TTL:    ttl.String(),
		Report: sharedReport,
		Assets: assets,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("share: encode payload: %w", err)
	}
	if len(body) > shareMaxJSONBytes {
		return fmt.Errorf("share: diff payload exceeds 8 MiB limit")
	}

	ctx, cancel := context.WithTimeout(commandContext(), 60*time.Second)
	defer cancel()
	endpoint := strings.TrimRight(baseURL, "/") + "/api/v1/diffs/share"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("share: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if tok := furlconfig.LookupHubToken(baseURL); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("share: upload to %s: %w", baseURL, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errOut struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(respBody))
		if json.Unmarshal(respBody, &errOut) == nil && strings.TrimSpace(errOut.Error) != "" {
			msg = strings.TrimSpace(errOut.Error)
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("share: %w", withHubAuthHint(resp.StatusCode, fmt.Errorf("hub returned %s: %s", resp.Status, msg)))
	}
	var out shareDiffResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return fmt.Errorf("share: invalid response from hub: %w", err)
	}
	if strings.TrimSpace(out.URL) == "" {
		return fmt.Errorf("share: hub response missing url")
	}
	if opts.AsJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	fmt.Fprintln(os.Stdout, out.URL)
	return nil
}
