package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type updateTarEntry struct {
	name     string
	body     []byte
	mode     int64
	typeflag byte
	linkname string
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeUpdateTarball(t *testing.T, entries ...updateTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o755
		}
		typeflag := e.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Typeflag: typeflag,
			Linkname: e.linkname,
		}
		if typeflag != tar.TypeReg && typeflag != tar.TypeRegA {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", e.name, err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("write tar body %s: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func makeReleaseScript(tag string) []byte {
	return []byte("#!/bin/sh\necho \"furl " + tag + "\"\n")
}

func writeReleaseScript(t *testing.T, dir, tag string) string {
	t.Helper()
	p := filepath.Join(dir, "furl")
	if err := os.WriteFile(p, makeReleaseScript(tag), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return p
}

type updateMirror struct {
	server       *httptest.Server
	apiURL       string
	downloadBase string
	tag          string
	tarball      []byte

	metaTag       string
	checksumsBody []byte
	assetBody     []byte

	mu              sync.Mutex
	apiRequests     int
	checksumRequest int
	assetRequests   int
	seenUA          string
	seenAccept      string
}

func newUpdateMirror(t *testing.T, tag string, tarball []byte) *updateMirror {
	t.Helper()
	m := &updateMirror{tag: tag, tarball: tarball, metaTag: tag}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	m.apiURL = m.server.URL + "/releases/latest"
	m.downloadBase = m.server.URL + "/download"
	return m
}

func (m *updateMirror) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	asset, err := updateAssetName(m.tag, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	switch {
	case r.URL.Path == "/releases/latest":
		m.apiRequests++
		m.seenUA = r.Header.Get("User-Agent")
		m.seenAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"tag_name":%q}`, m.metaTag)
	case strings.HasPrefix(r.URL.Path, "/download/"):
		rest := strings.TrimPrefix(r.URL.Path, "/download/")
		parts := strings.Split(rest, "/")
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		switch parts[1] {
		case "checksums.txt":
			m.checksumRequest++
			body := m.checksumsBody
			if body == nil {
				body = []byte(sha256HexBytes(m.tarball) + "  " + asset + "\n")
			}
			_, _ = w.Write(body)
		case asset:
			m.assetRequests++
			body := m.assetBody
			if body == nil {
				body = m.tarball
			}
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func (m *updateMirror) counts() (api, checksums, asset int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.apiRequests, m.checksumRequest, m.assetRequests
}

func (m *updateMirror) headers() (ua, accept string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seenUA, m.seenAccept
}

func testUpdateConfig(m *updateMirror, exePath, current string) updateConfig {
	return updateConfig{
		apiURL:         m.apiURL,
		downloadBase:   m.downloadBase,
		currentVersion: current,
		exePath:        exePath,
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		client:         m.server.Client(),
	}
}

func TestUpdateCheckAvailableAndUpToDate(t *testing.T) {
	tag := "v0.4.0"
	asset, err := updateAssetName(tag, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	goodTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: makeReleaseScript(tag)})

	t.Run("human available", func(t *testing.T) {
		m := newUpdateMirror(t, tag, goodTar)
		dir := t.TempDir()
		exe := writeReleaseScript(t, dir, "v0.3.0")
		var out bytes.Buffer
		err := executeUpdate(updateOptions{check: true}, testUpdateConfig(m, exe, "v0.3.0"), &out)
		if err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		msg := out.String()
		if !strings.Contains(msg, "update available") || !strings.Contains(msg, "v0.3.0") || !strings.Contains(msg, asset) {
			t.Fatalf("unexpected output: %q", msg)
		}
		api, checksums, downloads := m.counts()
		if api != 1 || checksums != 0 || downloads != 0 {
			t.Fatalf("request counts api=%d checksums=%d asset=%d", api, checksums, downloads)
		}
		ua, accept := m.headers()
		if ua != "furl/v0.3.0" {
			t.Fatalf("User-Agent = %q", ua)
		}
		if accept != "application/vnd.github+json" {
			t.Fatalf("Accept = %q", accept)
		}
		if got, _ := os.ReadFile(exe); !bytes.Equal(got, makeReleaseScript("v0.3.0")) {
			t.Fatalf("binary changed during --check: %q", got)
		}
	})

	t.Run("json available", func(t *testing.T) {
		m := newUpdateMirror(t, tag, goodTar)
		exe := writeReleaseScript(t, t.TempDir(), "v0.3.0")
		var out bytes.Buffer
		if err := executeUpdate(updateOptions{check: true, json: true}, testUpdateConfig(m, exe, "v0.3.0"), &out); err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		var res updateResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("json: %v\n%s", err, out.String())
		}
		if res.CurrentVersion != "v0.3.0" || res.LatestVersion != tag {
			t.Fatalf("versions = %+v", res)
		}
		if res.Updated || res.UpToDate {
			t.Fatalf("flags = %+v", res)
		}
		if res.Asset != asset || res.SHA256 != "" {
			t.Fatalf("asset/sha = %+v", res)
		}
		resolvedExe, err := filepath.EvalSymlinks(exe)
		if err != nil {
			t.Fatal(err)
		}
		if res.BinaryPath != resolvedExe {
			t.Fatalf("binary_path = %q, want %q", res.BinaryPath, resolvedExe)
		}
		if _, checksums, downloads := m.counts(); checksums != 0 || downloads != 0 {
			t.Fatalf("check must not download checksums=%d asset=%d", checksums, downloads)
		}
	})

	t.Run("human up to date", func(t *testing.T) {
		m := newUpdateMirror(t, tag, goodTar)
		exe := writeReleaseScript(t, t.TempDir(), tag)
		var out bytes.Buffer
		if err := executeUpdate(updateOptions{check: true}, testUpdateConfig(m, exe, tag), &out); err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		if !strings.Contains(out.String(), "up to date") {
			t.Fatalf("unexpected output: %q", out.String())
		}
		if _, checksums, downloads := m.counts(); checksums != 0 || downloads != 0 {
			t.Fatalf("check must not download checksums=%d asset=%d", checksums, downloads)
		}
	})

	t.Run("json up to date", func(t *testing.T) {
		m := newUpdateMirror(t, tag, goodTar)
		exe := writeReleaseScript(t, t.TempDir(), tag)
		var out bytes.Buffer
		if err := executeUpdate(updateOptions{check: true, json: true}, testUpdateConfig(m, exe, tag), &out); err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		var res updateResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("json: %v\n%s", err, out.String())
		}
		if !res.UpToDate || res.Updated {
			t.Fatalf("flags = %+v", res)
		}
		if res.CurrentVersion != tag || res.LatestVersion != tag {
			t.Fatalf("versions = %+v", res)
		}
	})
}

func TestUpdateInstallAtomicReplaceAndSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ on windows")
	}
	tag := "v0.4.0"
	newScript := makeReleaseScript(tag)
	goodTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: newScript})
	asset, err := updateAssetName(tag, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("json install through symlink", func(t *testing.T) {
		m := newUpdateMirror(t, tag, goodTar)
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		realExe := writeReleaseScript(t, realDir, "v0.3.0")
		linkPath := filepath.Join(binDir, "furl")
		if err := os.Symlink(realExe, linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		var out bytes.Buffer
		cfg := testUpdateConfig(m, linkPath, "v0.3.0")
		if err := executeUpdate(updateOptions{json: true}, cfg, &out); err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		var res updateResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("json: %v\n%s", err, out.String())
		}
		resolvedReal, err := filepath.EvalSymlinks(realExe)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Updated || res.UpToDate {
			t.Fatalf("flags = %+v", res)
		}
		if res.CurrentVersion != "v0.3.0" || res.LatestVersion != tag {
			t.Fatalf("versions = %+v", res)
		}
		if res.Asset != asset {
			t.Fatalf("asset = %q", res.Asset)
		}
		if res.SHA256 != sha256HexBytes(goodTar) {
			t.Fatalf("sha256 = %q, want %q", res.SHA256, sha256HexBytes(goodTar))
		}
		if res.BinaryPath != resolvedReal {
			t.Fatalf("binary_path = %q, want %q", res.BinaryPath, resolvedReal)
		}

		// The symlink must still exist and resolve to the replaced target.
		fi, err := os.Lstat(linkPath)
		if err != nil {
			t.Fatalf("lstat link: %v", err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink was replaced by a regular file at %s", linkPath)
		}
		gotBytes, err := os.ReadFile(realExe)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotBytes, newScript) {
			t.Fatalf("real executable contents = %q, want %q", gotBytes, newScript)
		}
		info, err := os.Stat(realExe)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("installed binary is not executable: %v", info.Mode())
		}

		cmdOut, err := exec.Command(linkPath, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("execute updated binary: %v: %s", err, cmdOut)
		}
		if !strings.Contains(string(cmdOut), "furl v0.4.0") {
			t.Fatalf("updated binary output = %q", cmdOut)
		}

		entries, err := os.ReadDir(realDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "furl" {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("leftover files in executable dir: %v", names)
		}
		if api, checksums, downloads := m.counts(); api != 1 || checksums != 1 || downloads != 1 {
			t.Fatalf("request counts api=%d checksums=%d asset=%d", api, checksums, downloads)
		}
	})

	t.Run("human install", func(t *testing.T) {
		m := newUpdateMirror(t, tag, goodTar)
		exe := writeReleaseScript(t, t.TempDir(), "v0.3.0")
		var out bytes.Buffer
		if err := executeUpdate(updateOptions{}, testUpdateConfig(m, exe, "v0.3.0"), &out); err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		if !strings.Contains(out.String(), "updated furl v0.3.0 -> v0.4.0") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})
}

func TestUpdateTamperedTarballLeavesExistingBinaryUntouched(t *testing.T) {
	tag := "v0.4.0"
	goodTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: makeReleaseScript(tag)})
	m := newUpdateMirror(t, tag, goodTar)
	tampered := append([]byte(nil), goodTar...)
	tampered[len(tampered)/2] ^= 0xff
	m.assetBody = tampered

	dir := t.TempDir()
	exe := writeReleaseScript(t, dir, "v0.3.0")
	before, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err = executeUpdate(updateOptions{}, testUpdateConfig(m, exe, "v0.3.0"), &out)
	if err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("error = %v", err)
	}
	after, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("existing binary changed after tampered tarball: before=%q after=%q", before, after)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("leftover temp files after failure: %v", names)
	}
	if _, _, downloads := m.counts(); downloads != 1 {
		t.Fatalf("expected one tarball download, got %d", downloads)
	}
}

func TestUpdateMissingAssetInChecksums(t *testing.T) {
	tag := "v0.4.0"
	goodTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: makeReleaseScript(tag)})
	m := newUpdateMirror(t, tag, goodTar)
	m.checksumsBody = []byte(sha256HexBytes(goodTar) + "  furl_0.4.0_someother_arch.tar.gz\n")

	dir := t.TempDir()
	exe := writeReleaseScript(t, dir, "v0.3.0")
	before, _ := os.ReadFile(exe)

	var out bytes.Buffer
	err := executeUpdate(updateOptions{}, testUpdateConfig(m, exe, "v0.3.0"), &out)
	if err == nil {
		t.Fatal("expected missing asset error")
	}
	if !strings.Contains(err.Error(), "checksums.txt") || !strings.Contains(err.Error(), "does not contain an entry") {
		t.Fatalf("error = %v", err)
	}
	after, _ := os.ReadFile(exe)
	if !bytes.Equal(before, after) {
		t.Fatal("existing binary changed when checksums entry was missing")
	}
	if _, _, downloads := m.counts(); downloads != 0 {
		t.Fatalf("tarball should not download when checksums entry is missing, got %d", downloads)
	}
}

func TestUpdateInvalidVersionTag(t *testing.T) {
	invalid := []string{
		"",
		"../evil",
		"v1.2",
		"1.2",
		"v1.2.3/evil",
		"v1.2.3+build",
		"latest",
		"v1.2.3-",
	}
	for _, raw := range invalid {
		if _, err := parseUpdateArgs([]string{"--version", raw}); err == nil {
			t.Fatalf("expected error for --version %q", raw)
		}
	}
	valid := map[string]string{
		"0.4.0":        "v0.4.0",
		"v0.4.0":       "v0.4.0",
		"v0.4.0-rc.1":  "v0.4.0-rc.1",
		"0.4.0-beta.2": "v0.4.0-beta.2",
	}
	for raw, want := range valid {
		opts, err := parseUpdateArgs([]string{"--version", raw})
		if err != nil {
			t.Fatalf("parse --version %q: %v", raw, err)
		}
		if opts.version != want {
			t.Fatalf("--version %q normalized to %q, want %q", raw, opts.version, want)
		}
	}
	if _, err := parseUpdateArgs([]string{"extra"}); err == nil {
		t.Fatal("expected error for positional argument")
	}
}

func TestUpdateForceReinstallsSameVersion(t *testing.T) {
	tag := "v0.4.0"
	newTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: makeReleaseScript(tag)})

	t.Run("without force skips download", func(t *testing.T) {
		m := newUpdateMirror(t, tag, newTar)
		exe := writeReleaseScript(t, t.TempDir(), tag)
		var out bytes.Buffer
		if err := executeUpdate(updateOptions{version: tag}, testUpdateConfig(m, exe, tag), &out); err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		if !strings.Contains(out.String(), "up to date") {
			t.Fatalf("unexpected output: %q", out.String())
		}
		api, checksums, downloads := m.counts()
		if api != 0 || checksums != 0 || downloads != 0 {
			t.Fatalf("request counts api=%d checksums=%d asset=%d", api, checksums, downloads)
		}
	})

	t.Run("with force reinstalls", func(t *testing.T) {
		m := newUpdateMirror(t, tag, newTar)
		dir := t.TempDir()
		exe := writeReleaseScript(t, dir, tag)
		var out bytes.Buffer
		opts := updateOptions{version: tag, force: true, json: true}
		if err := executeUpdate(opts, testUpdateConfig(m, exe, tag), &out); err != nil {
			t.Fatalf("executeUpdate: %v", err)
		}
		var res updateResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("json: %v\n%s", err, out.String())
		}
		if !res.Updated || res.UpToDate {
			t.Fatalf("flags = %+v", res)
		}
		if res.SHA256 != sha256HexBytes(newTar) {
			t.Fatalf("sha256 = %q", res.SHA256)
		}
		api, checksums, downloads := m.counts()
		if api != 0 || checksums != 1 || downloads != 1 {
			t.Fatalf("request counts api=%d checksums=%d asset=%d", api, checksums, downloads)
		}
		// Force reinstall human output
		m2 := newUpdateMirror(t, tag, newTar)
		exe2 := writeReleaseScript(t, t.TempDir(), tag)
		var out2 bytes.Buffer
		if err := executeUpdate(updateOptions{version: tag, force: true}, testUpdateConfig(m2, exe2, tag), &out2); err != nil {
			t.Fatalf("executeUpdate human: %v", err)
		}
		if !strings.Contains(out2.String(), "reinstalled furl v0.4.0") {
			t.Fatalf("unexpected output: %q", out2.String())
		}
	})
}

func TestUpdateDevVersionEligible(t *testing.T) {
	tag := "v0.4.0"
	goodTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: makeReleaseScript(tag)})
	for _, current := range []string{"dev", "0.1.0-dev", ""} {
		t.Run("current_"+current, func(t *testing.T) {
			m := newUpdateMirror(t, tag, goodTar)
			exe := writeReleaseScript(t, t.TempDir(), current+"old")
			var out bytes.Buffer
			if err := executeUpdate(updateOptions{check: true}, testUpdateConfig(m, exe, current), &out); err != nil {
				t.Fatalf("executeUpdate: %v", err)
			}
			if !strings.Contains(out.String(), "update available") {
				t.Fatalf("dev build should be eligible for update, got %q", out.String())
			}
		})
	}
}

func TestUpdateVersionComparison(t *testing.T) {
	cases := []struct {
		current, target string
		same            bool
	}{
		{"v0.4.0", "v0.4.0", true},
		{"0.4.0", "v0.4.0", true},
		{"v0.3.0", "v0.4.0", false},
		{"dev", "v0.4.0", false},
		{"0.1.0-dev", "v0.1.0", false},
		{"0.1.0-dev.5", "v0.1.0", false},
		{"v0.1.0-dev", "v0.1.0-dev", false},
		{"", "v0.4.0", false},
	}
	for _, tc := range cases {
		if got := sameUpdateVersion(tc.current, tc.target); got != tc.same {
			t.Fatalf("sameUpdateVersion(%q, %q) = %v, want %v", tc.current, tc.target, got, tc.same)
		}
	}
}

func TestUpdateUnsupportedPlatform(t *testing.T) {
	exe := writeReleaseScript(t, t.TempDir(), "v0.3.0")
	base := updateConfig{
		apiURL:       defaultUpdateAPIURL,
		downloadBase: defaultUpdateDownloadBase,
		exePath:      exe,
	}
	t.Run("os", func(t *testing.T) {
		cfg := base
		cfg.currentVersion = "v0.3.0"
		cfg.goos = "windows"
		cfg.goarch = "amd64"
		err := executeUpdate(updateOptions{version: "v0.4.0", check: true}, cfg, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "unsupported OS") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("arch", func(t *testing.T) {
		cfg := base
		cfg.currentVersion = "v0.3.0"
		cfg.goos = "linux"
		cfg.goarch = "riscv64"
		err := executeUpdate(updateOptions{version: "v0.4.0", check: true}, cfg, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "unsupported architecture") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestUpdateRejectsUnsafeArchiveEntries(t *testing.T) {
	tag := "v0.4.0"
	exeTag := "v0.3.0"
	furlEntry := updateTarEntry{name: "furl", body: makeReleaseScript(tag)}

	cases := []struct {
		name    string
		entries []updateTarEntry
		wantErr string
	}{
		{
			name: "path traversal",
			entries: []updateTarEntry{
				{name: "../evil", body: []byte("pwn")},
				furlEntry,
			},
			wantErr: "unsafe path traversal",
		},
		{
			name: "absolute path",
			entries: []updateTarEntry{
				{name: "/tmp/furl", body: makeReleaseScript(tag)},
			},
			wantErr: "unsafe absolute path",
		},
		{
			name: "symlink furl",
			entries: []updateTarEntry{
				{name: "furl", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			},
			wantErr: "not a regular file",
		},
		{
			name: "hardlink non-furl",
			entries: []updateTarEntry{
				{name: "evil", typeflag: tar.TypeLink, linkname: "furl"},
				furlEntry,
			},
			wantErr: "not a regular file",
		},
		{
			name: "symlink non-furl",
			entries: []updateTarEntry{
				{name: "evil", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
				furlEntry,
			},
			wantErr: "not a regular file",
		},
		{
			name: "duplicate furl entries",
			entries: []updateTarEntry{
				furlEntry,
				{name: "./furl", body: makeReleaseScript(tag)},
			},
			wantErr: "more than one furl entry",
		},
		{
			name: "missing furl",
			entries: []updateTarEntry{
				{name: "README.md", body: []byte("hi")},
			},
			wantErr: "does not contain a furl binary",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			badTar := makeUpdateTarball(t, tc.entries...)
			m := newUpdateMirror(t, tag, badTar)
			dir := t.TempDir()
			exe := writeReleaseScript(t, dir, exeTag)
			before, err := os.ReadFile(exe)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = executeUpdate(updateOptions{}, testUpdateConfig(m, exe, exeTag), &out)
			if err == nil {
				t.Fatal("expected archive rejection error")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
			after, err := os.ReadFile(exe)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("existing binary changed after unsafe archive")
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Fatalf("leftover temp files: %v", names)
			}
		})
	}
}

func TestUpdateRejectsOversizedDecompressedArchive(t *testing.T) {
	tag := "v0.4.0"
	maxBytes := int64(1 << 20)
	junk := bytes.Repeat([]byte("a"), int(maxBytes+(4<<20)+16))
	bomb := makeUpdateTarball(t,
		updateTarEntry{name: "junk", body: junk},
		updateTarEntry{name: "furl", body: makeReleaseScript(tag)},
	)
	dir := t.TempDir()
	tarPath := filepath.Join(dir, "bomb.tar.gz")
	if err := os.WriteFile(tarPath, bomb, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := extractUpdateBinary(tarPath, dir, maxBytes)
	if err == nil {
		t.Fatal("expected decompressed size limit error")
	}
	if !strings.Contains(err.Error(), "decompressed size exceeds") {
		t.Fatalf("error = %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "bomb.tar.gz" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("leftover temp files after bomb: %v", names)
	}
}

func TestUpdateRedirects(t *testing.T) {
	t.Run("https to http downgrade rejected", func(t *testing.T) {
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"tag_name":"v0.4.0"}`))
		}))
		t.Cleanup(plain.Close)
		tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+"/latest", http.StatusFound)
		}))
		t.Cleanup(tlsServer.Close)
		cfg := updateConfig{
			apiURL:         tlsServer.URL + "/latest",
			downloadBase:   tlsServer.URL + "/download",
			currentVersion: "v0.3.0",
			exePath:        writeReleaseScript(t, t.TempDir(), "v0.3.0"),
			goos:           runtime.GOOS,
			goarch:         runtime.GOARCH,
			client:         tlsServer.Client(),
		}
		_, err := fetchLatestUpdateTag(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), "downgrade") {
			t.Fatalf("error = %v, want redirect downgrade rejection", err)
		}
	})

	t.Run("local http to non-local http redirect rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.com/releases/latest", http.StatusFound)
		}))
		t.Cleanup(server.Close)
		cfg := updateConfig{
			apiURL:         server.URL + "/latest",
			downloadBase:   server.URL + "/download",
			currentVersion: "v0.3.0",
			exePath:        writeReleaseScript(t, t.TempDir(), "v0.3.0"),
			goos:           runtime.GOOS,
			goarch:         runtime.GOARCH,
			client:         server.Client(),
		}
		_, err := fetchLatestUpdateTag(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), "must use https") {
			t.Fatalf("error = %v, want non-local http rejection", err)
		}
	})

	t.Run("local http to local http redirect allowed", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/final/latest", http.StatusFound)
		})
		mux.HandleFunc("/final/latest", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"tag_name":"v0.4.0"}`))
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		cfg := updateConfig{
			apiURL:         server.URL + "/latest",
			downloadBase:   server.URL + "/download",
			currentVersion: "v0.3.0",
			exePath:        writeReleaseScript(t, t.TempDir(), "v0.3.0"),
			goos:           runtime.GOOS,
			goarch:         runtime.GOARCH,
			client:         server.Client(),
		}
		tag, err := fetchLatestUpdateTag(context.Background(), cfg)
		if err != nil {
			t.Fatalf("fetchLatestUpdateTag: %v", err)
		}
		if tag != "v0.4.0" {
			t.Fatalf("tag = %q, want v0.4.0", tag)
		}
	})

	t.Run("https to https redirect allowed", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/final/latest", http.StatusFound)
		})
		mux.HandleFunc("/final/latest", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"tag_name":"v0.4.0"}`))
		})
		server := httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)
		cfg := updateConfig{
			apiURL:         server.URL + "/latest",
			downloadBase:   server.URL + "/download",
			currentVersion: "v0.3.0",
			exePath:        writeReleaseScript(t, t.TempDir(), "v0.3.0"),
			goos:           runtime.GOOS,
			goarch:         runtime.GOARCH,
			client:         server.Client(),
		}
		tag, err := fetchLatestUpdateTag(context.Background(), cfg)
		if err != nil {
			t.Fatalf("fetchLatestUpdateTag: %v", err)
		}
		if tag != "v0.4.0" {
			t.Fatalf("tag = %q, want v0.4.0", tag)
		}
	})
}

func TestUpdateFailedSmokeCheckLeavesExistingBinaryUntouched(t *testing.T) {
	tag := "v0.4.0"
	goodTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: makeReleaseScript(tag)})
	m := newUpdateMirror(t, tag, goodTar)
	dir := t.TempDir()
	exe := writeReleaseScript(t, dir, "v0.3.0")
	before, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testUpdateConfig(m, exe, "v0.3.0")
	cfg.smokeCheck = func(binPath, tag string) error {
		return errors.New("smoke boom")
	}
	var out bytes.Buffer
	err = executeUpdate(updateOptions{}, cfg, &out)
	if err == nil || !strings.Contains(err.Error(), "smoke boom") {
		t.Fatalf("error = %v", err)
	}
	after, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("existing binary changed after smoke check failure")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "furl" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("leftover temp files after smoke failure: %v", names)
	}
}

func TestUpdateReadOnlyExecutableDirHint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("read-only directory permissions differ on windows")
	}
	tag := "v0.4.0"
	goodTar := makeUpdateTarball(t, updateTarEntry{name: "furl", body: makeReleaseScript(tag)})
	m := newUpdateMirror(t, tag, goodTar)

	dir := t.TempDir()
	exe := writeReleaseScript(t, dir, "v0.3.0")
	before, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	probe, err := os.CreateTemp(dir, "probe-*")
	if err == nil {
		probe.Close()
		_ = os.Remove(probe.Name())
		t.Skip("directory is still writable (likely running as root)")
	}

	var out bytes.Buffer
	err = executeUpdate(updateOptions{}, testUpdateConfig(m, exe, "v0.3.0"), &out)
	if err == nil {
		t.Fatal("expected permission error")
	}
	if !strings.Contains(err.Error(), "cannot write to ") ||
		!strings.Contains(err.Error(), "try 'sudo furl update' or reinstall to ~/.local/bin") {
		t.Fatalf("error = %v", err)
	}
	after, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("existing binary changed after permission failure")
	}
}

func TestUpdateURLValidation(t *testing.T) {
	good := []string{
		defaultUpdateAPIURL,
		defaultUpdateDownloadBase,
		"https://mirror.example.com/furl",
		"http://127.0.0.1:8080/download",
		"http://localhost:9000/releases",
	}
	for _, u := range good {
		if err := validateUpdateURL(u); err != nil {
			t.Fatalf("validateUpdateURL(%q) = %v", u, err)
		}
	}
	bad := []string{
		"",
		"http://example.com/releases",
		"ftp://example.com/furl",
		"/relative/path",
		"https://",
		"https://:443/furl",
	}
	for _, u := range bad {
		if err := validateUpdateURL(u); err == nil {
			t.Fatalf("validateUpdateURL(%q) should fail", u)
		}
	}

	t.Setenv("FURL_UPDATE_API_URL", "http://example.com/releases/latest")
	if _, err := defaultUpdateConfig(); err == nil {
		t.Fatal("defaultUpdateConfig should reject non-local http override")
	}
	t.Setenv("FURL_UPDATE_API_URL", "http://127.0.0.1:1234/releases/latest")
	t.Setenv("FURL_UPDATE_DOWNLOAD_BASE", "http://localhost:1234/download")
	cfg, err := defaultUpdateConfig()
	if err != nil {
		t.Fatalf("defaultUpdateConfig local overrides: %v", err)
	}
	if cfg.apiURL != "http://127.0.0.1:1234/releases/latest" || cfg.downloadBase != "http://localhost:1234/download" {
		t.Fatalf("config overrides not applied: %+v", cfg)
	}
}

func TestUpdateChecksumsParsing(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	asset := "furl_0.4.0_darwin_arm64.tar.gz"
	body := []byte("# comment\r\n" + digest + "  " + asset + "\r\n")
	got, err := parseUpdateChecksums(body, asset)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got != digest {
		t.Fatalf("digest = %q", got)
	}
	body = []byte(digest + " *" + asset + "\n")
	if got, err := parseUpdateChecksums(body, asset); err != nil || got != digest {
		t.Fatalf("binary mode parse = %q, %v", got, err)
	}
	body = []byte(digest + "  other.tar.gz\n")
	if _, err := parseUpdateChecksums(body, asset); err == nil || !strings.Contains(err.Error(), "does not contain an entry") {
		t.Fatalf("missing entry error = %v", err)
	}
	body = []byte("notahexdigest  " + asset + "\n")
	if _, err := parseUpdateChecksums(body, asset); err == nil {
		t.Fatal("expected invalid digest error")
	}
	body = []byte(digest + "  " + asset + " extra\n")
	if _, err := parseUpdateChecksums(body, asset); err == nil || !strings.Contains(err.Error(), "does not contain an entry") {
		t.Fatalf("three-field line should be skipped, error = %v", err)
	}
}

func TestUpdateHelpRegistered(t *testing.T) {
	if err := run([]string{"help", "update"}); err != nil {
		t.Fatalf("furl help update: %v", err)
	}
	if _, err := parseUpdateArgs([]string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("parseUpdateArgs --help = %v, want flag.ErrHelp", err)
	}
}
