package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lobsterco/furl/internal/hub"
	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/manifest"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/store"
	"golang.org/x/crypto/ssh"
)

func testSSHPublicKey(t *testing.T, comment string) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	if comment != "" {
		key += " " + comment
	}
	return key
}

func TestBlackBoxTagCLI(t *testing.T) {
	bin := furlBinary(t)
	base := t.TempDir()
	remoteURI := "file://" + filepath.Join(base, "remote")
	dir := filepath.Join(base, "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustFurl(t, bin, dir, nil, "init", remoteURI)
	writeDemoFile(t, dir, "a.txt", "hello\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	out := mustFurl(t, bin, dir, nil, "tag")
	if !strings.Contains(out, "no local tags") {
		t.Fatalf("unexpected empty tag listing:\n%s", out)
	}
	out = mustFurl(t, bin, dir, nil, "tag", "--json")
	var tags []repo.TagInfo
	if err := json.Unmarshal([]byte(out), &tags); err != nil || len(tags) != 0 {
		t.Fatalf("tag --json empty invalid: err=%v out=%q", err, out)
	}

	out = mustFurl(t, bin, dir, nil, "tag", "create", "v1.0")
	if !strings.Contains(out, "created tag v1.0") {
		t.Fatalf("unexpected tag create output: %q", out)
	}
	// Shorthand `furl tag <name> [ref]`.
	out = mustFurl(t, bin, dir, nil, "tag", "v2")
	if !strings.Contains(out, "created tag v2") {
		t.Fatalf("unexpected shorthand tag create output: %q", out)
	}
	// Duplicate rejected unless --force.
	if _, stderr, err := runFurl(t, bin, dir, nil, "tag", "create", "v1.0"); err == nil || !strings.Contains(stderr, "already exists") {
		t.Fatalf("expected duplicate tag rejection, err=%v stderr=%s", err, stderr)
	}
	if _, _, err := runFurl(t, bin, dir, nil, "tag", "create", "bad name"); err == nil {
		t.Fatal("expected invalid tag name to fail")
	}

	writeDemoFile(t, dir, "b.txt", "world\n")
	mustFurl(t, bin, dir, nil, "commit", "second")
	out = mustFurl(t, bin, dir, nil, "tag", "create", "v1.0", "--force")
	if !strings.Contains(out, "set tag v1.0") {
		t.Fatalf("unexpected forced tag output: %q", out)
	}

	lsHuman := mustFurl(t, bin, dir, nil, "tag", "ls")
	if !strings.Contains(lsHuman, "v1.0") || !strings.Contains(lsHuman, "v2") {
		t.Fatalf("unexpected tag ls output:\n%s", lsHuman)
	}
	lsJSON := mustFurl(t, bin, dir, nil, "tag", "ls", "--json")
	if err := json.Unmarshal([]byte(lsJSON), &tags); err != nil {
		t.Fatalf("tag ls --json invalid: %v\n%s", err, lsJSON)
	}
	if len(tags) != 2 || tags[0].Name != "v1.0" || tags[1].Name != "v2" {
		t.Fatalf("unexpected tags: %+v", tags)
	}
	if tags[0].Snapshot == tags[1].Snapshot {
		t.Fatalf("expected v1.0 to move to the second commit: %+v", tags)
	}

	out = mustFurl(t, bin, dir, nil, "tag", "rm", "v2")
	if !strings.Contains(out, "deleted tag v2") {
		t.Fatalf("unexpected tag rm output: %q", out)
	}
	mustFurl(t, bin, dir, nil, "tag", "v3")
	out = mustFurl(t, bin, dir, nil, "tag", "delete", "v3")
	if !strings.Contains(out, "deleted tag v3") {
		t.Fatalf("unexpected tag delete alias output: %q", out)
	}

	// Push then list remote tags with both bare --remote and named --remote.
	mustFurl(t, bin, dir, nil, "push")
	remHuman := mustFurl(t, bin, dir, nil, "tag", "ls", "--remote")
	if !strings.Contains(remHuman, "v1.0") || strings.Contains(remHuman, "v2") {
		t.Fatalf("unexpected remote tag listing:\n%s", remHuman)
	}
	remJSON := mustFurl(t, bin, dir, nil, "tag", "ls", "--remote", "origin", "--json")
	if err := json.Unmarshal([]byte(remJSON), &tags); err != nil {
		t.Fatalf("tag ls --remote origin --json invalid: %v\n%s", err, remJSON)
	}
	if len(tags) != 1 || tags[0].Name != "v1.0" {
		t.Fatalf("unexpected remote tags: %+v", tags)
	}

	helpOut := mustFurl(t, bin, dir, nil, "tag", "--help")
	for _, want := range []string{"furl tag [ls|create|rm]", "Examples:", "-json"} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("tag --help missing %q:\n%s", want, helpOut)
		}
	}
	createHelp := mustFurl(t, bin, dir, nil, "help", "tag", "create")
	if !strings.Contains(createHelp, "furl tag create <name>") || !strings.Contains(createHelp, "-f, --force") {
		t.Fatalf("help tag create incomplete:\n%s", createHelp)
	}
	for _, helpArgs := range [][]string{{"tag", "ls", "--help"}, {"help", "tag", "ls"}} {
		help := mustFurl(t, bin, dir, nil, helpArgs...)
		if strings.ContainsRune(help, 0) {
			t.Fatalf("furl %v printed a NUL byte:\n%q", helpArgs, help)
		}
		if strings.Contains(help, "unset") {
			t.Fatalf("furl %v printed internal sentinel:\n%s", helpArgs, help)
		}
	}
}

type hubRecordedRequest struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

func TestBlackBoxHubRepoCLI(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()

	var mu sync.Mutex
	var reqs []hubRecordedRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		reqs = append(reqs, hubRecordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos":
			name, _ := body["name"].(string)
			vis, _ := body["visibility"].(string)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rp_1", "owner": "taylor", "name": name, "visibility": vis,
				"storage_mode": "managed", "default_branch": "main",
				"remote_uri": "http://" + r.Host + "/taylor/" + name,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/reef":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rp_1", "owner": "taylor", "name": "reef",
				"description": "Reef experiments", "visibility": "private",
				"storage_mode": "managed", "default_branch": "main",
				"star_count": 3, "remote_uri": "http://" + r.Host + "/taylor/reef",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		}
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=test-token"}
	out := mustFurl(t, bin, tmp, env, "hub", "repo", "create", "reef", "--host", ts.URL,
		"--description", "Reef experiments", "--public", "--json")
	var created struct {
		ID         string `json:"id"`
		Owner      string `json:"owner"`
		Name       string `json:"name"`
		Visibility string `json:"visibility"`
		RemoteURI  string `json:"remote_uri"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("repo create --json invalid: %v\n%s", err, out)
	}
	if created.Owner != "taylor" || created.Name != "reef" || created.Visibility != "public" || created.RemoteURI != ts.URL+"/taylor/reef" {
		t.Fatalf("unexpected repo create output: %+v", created)
	}
	mu.Lock()
	createReq := reqs[len(reqs)-1]
	mu.Unlock()
	if createReq.Method != http.MethodPost || createReq.Path != "/api/v1/repos" || createReq.Auth != "Bearer test-token" {
		t.Fatalf("unexpected create request: %+v", createReq)
	}
	if createReq.Body["name"] != "reef" || createReq.Body["description"] != "Reef experiments" || createReq.Body["visibility"] != "public" {
		t.Fatalf("unexpected create body: %+v", createReq.Body)
	}

	viewHuman := mustFurl(t, bin, tmp, env, "hub", "repo", "view", "taylor/reef", "--host", ts.URL)
	for _, want := range []string{"taylor/reef", "visibility: private", "default branch: main", "description: Reef experiments", "stars: 3", "remote: " + ts.URL + "/taylor/reef"} {
		if !strings.Contains(viewHuman, want) {
			t.Fatalf("repo view human missing %q:\n%s", want, viewHuman)
		}
	}
	viewJSON := mustFurl(t, bin, tmp, env, "hub", "repo", "view", "taylor/reef", "--host", ts.URL, "--json")
	var viewed map[string]any
	if err := json.Unmarshal([]byte(viewJSON), &viewed); err != nil || viewed["id"] != "rp_1" || viewed["visibility"] != "private" {
		t.Fatalf("repo view --json invalid: err=%v out=%s", err, viewJSON)
	}
	mu.Lock()
	viewReq := reqs[len(reqs)-1]
	mu.Unlock()
	if viewReq.Method != http.MethodGet || viewReq.Path != "/api/v1/repos/taylor/reef" || viewReq.Auth != "Bearer test-token" {
		t.Fatalf("unexpected view request: %+v", viewReq)
	}

	if _, stderr, err := runFurl(t, bin, tmp, env, "hub", "repo", "view", "badformat", "--host", ts.URL); err == nil || !strings.Contains(stderr, "owner/repo") {
		t.Fatalf("expected invalid owner/repo error, err=%v stderr=%s", err, stderr)
	}
	if _, _, err := runFurl(t, bin, tmp, env, "hub", "repo", "create", "x", "--public", "--private", "--host", ts.URL); err == nil {
		t.Fatal("expected --public --private conflict error")
	}
}

func TestBlackBoxHubRepoListCLI(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()

	var mu sync.Mutex
	var reqs []hubRecordedRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		reqs = append(reqs, hubRecordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"repos": []map[string]any{
					{
						"id": "rp_1", "owner": "taylor", "name": "reef",
						"description": "Reef experiments", "visibility": "private",
						"storage_mode": "managed", "default_branch": "main",
						"remote_uri": "http://" + r.Host + "/taylor/reef",
					},
					{
						"id": "rp_2", "owner": "taylor", "name": "site",
						"description": "Public site", "visibility": "public",
						"storage_mode": "byobs", "default_branch": "main",
						"remote_uri": "http://" + r.Host + "/taylor/site",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		}
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=repo-list-token"}
	human := mustFurl(t, bin, tmp, env, "hub", "repo", "ls", "--host", ts.URL)
	for _, want := range []string{
		"taylor/reef", "private", "managed", "Reef experiments",
		"taylor/site", "public", "byobs", "Public site",
	} {
		if !strings.Contains(human, want) {
			t.Fatalf("repo ls human missing %q:\n%s", want, human)
		}
	}
	mu.Lock()
	listReq := reqs[len(reqs)-1]
	mu.Unlock()
	if listReq.Method != http.MethodGet || listReq.Path != "/api/v1/repos" || listReq.Auth != "Bearer repo-list-token" {
		t.Fatalf("unexpected repo ls request: %+v", listReq)
	}

	jsonOut := mustFurl(t, bin, tmp, env, "hub", "repo", "ls", "--host", ts.URL, "--json")
	var listed struct {
		Repos []struct {
			ID          string `json:"id"`
			Owner       string `json:"owner"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Visibility  string `json:"visibility"`
			StorageMode string `json:"storage_mode"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &listed); err != nil {
		t.Fatalf("repo ls --json invalid: %v\n%s", err, jsonOut)
	}
	if len(listed.Repos) != 2 || listed.Repos[0].Owner != "taylor" || listed.Repos[0].Name != "reef" ||
		listed.Repos[0].Visibility != "private" || listed.Repos[0].StorageMode != "managed" ||
		listed.Repos[1].Visibility != "public" || listed.Repos[1].StorageMode != "byobs" {
		t.Fatalf("unexpected repo ls --json output: %+v", listed)
	}
}

func TestBlackBoxHubKeyCLI(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pubKey := testSSHPublicKey(t, "laptop@example")
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte(pubKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	litKey := testSSHPublicKey(t, "desktop@example")

	var mu sync.Mutex
	var reqs []hubRecordedRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		reqs = append(reqs, hubRecordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"id": "key_1", "title": "laptop", "public_key": pubKey,
					"fingerprint": "SHA256:abc123", "created_at": "2026-01-02T03:04:05Z",
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/user/keys":
			title, _ := body["title"].(string)
			publicKey, _ := body["public_key"].(string)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "key_2", "title": title, "public_key": publicKey,
				"fingerprint": "SHA256:def456", "created_at": "2026-01-03T04:05:06Z",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/user/keys/key_1":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		}
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=key-token", "HOME=" + home}

	human := mustFurl(t, bin, tmp, env, "hub", "key", "ls", "--host", ts.URL)
	for _, want := range []string{"key_1", "laptop", "SHA256:abc123", "2026-01-02T03:04:05Z"} {
		if !strings.Contains(human, want) {
			t.Fatalf("key ls human missing %q:\n%s", want, human)
		}
	}
	mu.Lock()
	lsReq := reqs[len(reqs)-1]
	mu.Unlock()
	if lsReq.Method != http.MethodGet || lsReq.Path != "/api/v1/user/keys" || lsReq.Auth != "Bearer key-token" {
		t.Fatalf("unexpected key ls request: %+v", lsReq)
	}

	jsonOut := mustFurl(t, bin, tmp, env, "hub", "key", "ls", "--host", ts.URL, "--json")
	var listed struct {
		Keys []struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Fingerprint string `json:"fingerprint"`
			CreatedAt   string `json:"created_at"`
		} `json:"keys"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &listed); err != nil || len(listed.Keys) != 1 ||
		listed.Keys[0].ID != "key_1" || listed.Keys[0].Fingerprint != "SHA256:abc123" {
		t.Fatalf("key ls --json invalid: err=%v out=%s", err, jsonOut)
	}

	// Bare `furl hub key` defaults to ls.
	bare := mustFurl(t, bin, tmp, env, "hub", "key", "--host", ts.URL)
	if !strings.Contains(bare, "key_1") {
		t.Fatalf("bare hub key missing key listing:\n%s", bare)
	}

	// Add from a ~/ path (tilde expansion) with a trailing newline in the file.
	addFileOut := mustFurl(t, bin, tmp, env, "hub", "key", "add", "laptop", "~/.ssh/id_ed25519.pub", "--host", ts.URL)
	for _, want := range []string{"key_2", "laptop", "SHA256:def456"} {
		if !strings.Contains(addFileOut, want) {
			t.Fatalf("key add (file) output missing %q:\n%s", want, addFileOut)
		}
	}
	mu.Lock()
	addFileReq := reqs[len(reqs)-1]
	mu.Unlock()
	if addFileReq.Method != http.MethodPost || addFileReq.Path != "/api/v1/user/keys" || addFileReq.Auth != "Bearer key-token" {
		t.Fatalf("unexpected key add request: %+v", addFileReq)
	}
	if addFileReq.Body["title"] != "laptop" || addFileReq.Body["public_key"] != pubKey {
		t.Fatalf("unexpected key add file body: %+v", addFileReq.Body)
	}

	// Add a literal key string, using --json.
	addLitOut := mustFurl(t, bin, tmp, env, "hub", "key", "add", "desktop", litKey, "--host", ts.URL, "--json")
	var added struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal([]byte(addLitOut), &added); err != nil {
		t.Fatalf("key add --json invalid: %v\n%s", err, addLitOut)
	}
	if added.ID != "key_2" || added.Title != "desktop" || added.Fingerprint != "SHA256:def456" {
		t.Fatalf("unexpected key add --json output: %+v", added)
	}
	mu.Lock()
	addLitReq := reqs[len(reqs)-1]
	mu.Unlock()
	if addLitReq.Body["title"] != "desktop" || addLitReq.Body["public_key"] != litKey {
		t.Fatalf("unexpected key add literal body: %+v", addLitReq.Body)
	}

	// Remove a key: handles 204 No Content in both JSON and human modes.
	rmJSON := mustFurl(t, bin, tmp, env, "hub", "key", "rm", "key_1", "--host", ts.URL, "--json")
	var removed map[string]any
	if err := json.Unmarshal([]byte(rmJSON), &removed); err != nil || removed["id"] != "key_1" || removed["deleted"] != true {
		t.Fatalf("key rm --json invalid: err=%v out=%s", err, rmJSON)
	}
	mu.Lock()
	rmReq := reqs[len(reqs)-1]
	mu.Unlock()
	if rmReq.Method != http.MethodDelete || rmReq.Path != "/api/v1/user/keys/key_1" || rmReq.Auth != "Bearer key-token" {
		t.Fatalf("unexpected key rm request: %+v", rmReq)
	}
	rmHuman := mustFurl(t, bin, tmp, env, "hub", "key", "delete", "key_1", "--host", ts.URL)
	if !strings.Contains(rmHuman, "deleted SSH key key_1") {
		t.Fatalf("unexpected key delete human output: %q", rmHuman)
	}
	mu.Lock()
	delReq := reqs[len(reqs)-1]
	mu.Unlock()
	if delReq.Method != http.MethodDelete || delReq.Path != "/api/v1/user/keys/key_1" {
		t.Fatalf("unexpected key delete alias request: %+v", delReq)
	}

	if _, stderr, err := runFurl(t, bin, tmp, env, "hub", "key", "add", "onlytitle", "--host", ts.URL); err == nil || !strings.Contains(stderr, "requires <title> <pubkey-or-file>") {
		t.Fatalf("expected missing key argument error, err=%v stderr=%s", err, stderr)
	}
}

func TestBlackBoxHubKeyAddRejectsLocalFailures(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"),
		[]byte("-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	reqCount := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqCount++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	env := []string{"FURL_HUB_TOKEN=key-token", "HOME=" + home}

	if _, stderr, err := runFurl(t, bin, tmp, env, "hub", "key", "add", "laptop", "~/.ssh/id_ed25519", "--host", ts.URL); err == nil ||
		!strings.Contains(stderr, "refusing to upload a private key; pass the .pub public key file instead") {
		t.Fatalf("expected private key rejection, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, tmp, env, "hub", "key", "add", "laptop", "~/missing.pub", "--host", ts.URL); err == nil ||
		!strings.Contains(stderr, "not found") {
		t.Fatalf("expected missing key file error, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, tmp, env, "hub", "key", "add", "laptop", "not-a-real-key", "--host", ts.URL); err == nil ||
		!strings.Contains(stderr, "invalid SSH public key") {
		t.Fatalf("expected invalid key error, err=%v stderr=%s", err, stderr)
	}
	// Literal long PEM private key (> PATH_MAX) must refuse cleanly without echoing secret bytes.
	longPriv := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + strings.Repeat("SECRETBYTE", 120) + "\n-----END OPENSSH PRIVATE KEY-----"
	if _, stderr, err := runFurl(t, bin, tmp, env, "hub", "key", "add", "laptop", "--host", ts.URL, "--", longPriv); err == nil ||
		!strings.Contains(stderr, "refusing to upload a private key") || strings.Contains(stderr, "SECRETBYTE") {
		t.Fatalf("expected safe literal private key refusal without secret echo, err=%v stderr=%s", err, stderr)
	}
	// Literal SSH public key with a comment ending in .pub must resolve directly (not fail as missing file).
	litPub := testSSHPublicKey(t, "laptop.pub")
	if gotKey, err := resolveHubPublicKey(litPub); err != nil || gotKey != litPub {
		t.Fatalf("resolveHubPublicKey(literal with .pub comment) = (%q, %v)", gotKey, err)
	}
	mu.Lock()
	got := reqCount
	mu.Unlock()
	if got != 0 {
		t.Fatalf("expected 0 HTTP requests on local validation failures, got %d", got)
	}
}

func TestBlackBoxHubPRCloseReopenCLI(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")

	var mu sync.Mutex
	var reqs []hubRecordedRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		reqs = append(reqs, hubRecordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		const prefix = "/api/v1/repos/taylor/reef/pulls/1/"
		switch {
		case r.Method == http.MethodPost && r.URL.Path == prefix+"close":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 1, "state": "closed", "url": "http://" + r.Host + "/taylor/reef/pull/1",
			})
		case r.Method == http.MethodPost && r.URL.Path == prefix+"reopen":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 1, "state": "open", "url": "http://" + r.Host + "/taylor/reef/pull/1",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		}
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=pr-token"}
	mustFurl(t, bin, dir, env, "remote", "add", "hub", ts.URL+"/taylor/reef")

	closeHuman := mustFurl(t, bin, dir, env, "hub", "pr", "close", "1", "--remote", "hub")
	if !strings.Contains(closeHuman, "closed pull request #1") || !strings.Contains(closeHuman, ts.URL+"/taylor/reef/pull/1") {
		t.Fatalf("unexpected hub pr close output: %q", closeHuman)
	}
	mu.Lock()
	closeReq := reqs[len(reqs)-1]
	mu.Unlock()
	if closeReq.Method != http.MethodPost || closeReq.Path != "/api/v1/repos/taylor/reef/pulls/1/close" || closeReq.Auth != "Bearer pr-token" {
		t.Fatalf("unexpected hub pr close request: %+v", closeReq)
	}

	reopenJSON := mustFurl(t, bin, dir, env, "pr", "reopen", "1", "--remote", "hub", "--json")
	var reopened struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal([]byte(reopenJSON), &reopened); err != nil || reopened.Number != 1 || reopened.State != "open" {
		t.Fatalf("pr reopen --json invalid: err=%v out=%s", err, reopenJSON)
	}
	mu.Lock()
	reopenReq := reqs[len(reqs)-1]
	mu.Unlock()
	if reopenReq.Method != http.MethodPost || reopenReq.Path != "/api/v1/repos/taylor/reef/pulls/1/reopen" || reopenReq.Auth != "Bearer pr-token" {
		t.Fatalf("unexpected pr reopen request: %+v", reopenReq)
	}

	closeJSON := mustFurl(t, bin, dir, env, "pr", "close", "1", "--remote", "hub", "--json")
	var closed struct {
		Number int    `json:"number"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal([]byte(closeJSON), &closed); err != nil || closed.Number != 1 || closed.State != "closed" {
		t.Fatalf("pr close --json invalid: err=%v out=%s", err, closeJSON)
	}
	mu.Lock()
	closeShortcutReq := reqs[len(reqs)-1]
	mu.Unlock()
	if closeShortcutReq.Method != http.MethodPost || closeShortcutReq.Path != "/api/v1/repos/taylor/reef/pulls/1/close" {
		t.Fatalf("unexpected pr close shortcut request: %+v", closeShortcutReq)
	}

	reopenHuman := mustFurl(t, bin, dir, env, "hub", "pr", "reopen", "1", "--remote", "hub")
	if !strings.Contains(reopenHuman, "reopened pull request #1") {
		t.Fatalf("unexpected hub pr reopen output: %q", reopenHuman)
	}
	mu.Lock()
	reopenShortcutReq := reqs[len(reqs)-1]
	mu.Unlock()
	if reopenShortcutReq.Method != http.MethodPost || reopenShortcutReq.Path != "/api/v1/repos/taylor/reef/pulls/1/reopen" {
		t.Fatalf("unexpected hub pr reopen shortcut request: %+v", reopenShortcutReq)
	}

	if _, stderr, err := runFurl(t, bin, dir, env, "pr", "close", "bogus", "--remote", "hub"); err == nil || !strings.Contains(stderr, "invalid pull request number") {
		t.Fatalf("expected invalid PR number error, err=%v stderr=%s", err, stderr)
	}
}

func TestBlackBoxHubRepoLifecycleAndBranchCLI(t *testing.T) {
	bin := furlBinary(t)
	tmp := t.TempDir()

	var mu sync.Mutex
	var reqs []hubRecordedRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		reqs = append(reqs, hubRecordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/taylor/reef":
			name, _ := body["name"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rp_1", "owner": "taylor", "name": name,
				"description": "", "visibility": "private", "storage_mode": "managed",
				"default_branch": "main", "remote_uri": "http://" + r.Host + "/taylor/" + name,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/taylor/reef":
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "repo": "taylor/reef"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/reef/branches":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"default_branch": "main",
				"branches": []map[string]any{
					{
						"name": "main", "snapshot": "1111111111111111111111111111111111111111",
						"updated_at": "2026-01-02T03:04:05Z", "updated_by": "taylor",
						"default": true, "protected": false,
					},
					{
						"name": "release/v1", "snapshot": "2222222222222222222222222222222222222222",
						"updated_at": "2026-01-03T03:04:05Z", "updated_by": "taylor",
						"default": false, "protected": true,
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/taylor/reef/branches":
			name, _ := body["name"].(string)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": name, "snapshot": "3333333333333333333333333333333333333333",
				"updated_at": "2026-01-04T03:04:05Z", "updated_by": "taylor",
				"default": false, "protected": false,
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/repos/taylor/reef/branches/"):
			name := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/taylor/reef/branches/")
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "branch": name})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		}
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=lifecycle-token"}
	lastReq := func() hubRecordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return reqs[len(reqs)-1]
	}
	reqCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(reqs)
	}

	// repo rename via --repo, --hub, --json.
	renameOut := mustFurl(t, bin, tmp, env, "hub", "repo", "rename", "reef-v2", "--repo", "taylor/reef", "--hub", ts.URL, "--json")
	var renamed map[string]any
	if err := json.Unmarshal([]byte(renameOut), &renamed); err != nil || renamed["name"] != "reef-v2" || renamed["owner"] != "taylor" {
		t.Fatalf("repo rename --json invalid: err=%v out=%s", err, renameOut)
	}
	req := lastReq()
	if req.Method != http.MethodPatch || req.Path != "/api/v1/repos/taylor/reef" || req.Auth != "Bearer lifecycle-token" || req.Body["name"] != "reef-v2" {
		t.Fatalf("unexpected repo rename request: %+v", req)
	}

	// repo rm must refuse without explicit -y/--yes and must not send a request.
	before := reqCount()
	if _, stderr, err := runFurl(t, bin, tmp, env, "hub", "repo", "rm", "taylor/reef", "--hub", ts.URL); err == nil || !strings.Contains(stderr, "--yes") {
		t.Fatalf("expected repo rm to require --yes, err=%v stderr=%s", err, stderr)
	}
	if reqCount() != before {
		t.Fatalf("repo rm without --yes still sent a request")
	}

	// repo rm with -y succeeds.
	rmOut := mustFurl(t, bin, tmp, env, "hub", "repo", "rm", "taylor/reef", "-y", "--hub", ts.URL, "--json")
	var removed map[string]any
	if err := json.Unmarshal([]byte(rmOut), &removed); err != nil || removed["deleted"] != true || removed["repo"] != "taylor/reef" {
		t.Fatalf("repo rm --json invalid: err=%v out=%s", err, rmOut)
	}
	req = lastReq()
	if req.Method != http.MethodDelete || req.Path != "/api/v1/repos/taylor/reef" || req.Auth != "Bearer lifecycle-token" {
		t.Fatalf("unexpected repo rm request: %+v", req)
	}

	// branch ls human output.
	lsOut := mustFurl(t, bin, tmp, env, "hub", "branch", "ls", "--repo", "taylor/reef", "--hub", ts.URL)
	for _, want := range []string{"BRANCH", "main", "release/v1", "2026-01-02T03:04:05Z", "taylor", "default", "protected"} {
		if !strings.Contains(lsOut, want) {
			t.Fatalf("branch ls human missing %q:\n%s", want, lsOut)
		}
	}
	req = lastReq()
	if req.Method != http.MethodGet || req.Path != "/api/v1/repos/taylor/reef/branches" || req.Auth != "Bearer lifecycle-token" {
		t.Fatalf("unexpected branch ls request: %+v", req)
	}

	// branch ls resolves target from a configured Hub remote (--remote).
	dir := t.TempDir()
	mustFurl(t, bin, dir, env, "init")
	mustFurl(t, bin, dir, env, "remote", "add", "hub", ts.URL+"/taylor/reef")
	lsJSON := mustFurl(t, bin, dir, env, "hub", "branch", "ls", "--remote", "hub", "--json")
	var branchList struct {
		DefaultBranch string `json:"default_branch"`
		Branches      []struct {
			Name      string `json:"name"`
			Snapshot  string `json:"snapshot"`
			Default   bool   `json:"default"`
			Protected bool   `json:"protected"`
		} `json:"branches"`
	}
	if err := json.Unmarshal([]byte(lsJSON), &branchList); err != nil || branchList.DefaultBranch != "main" || len(branchList.Branches) != 2 ||
		branchList.Branches[0].Name != "main" || !branchList.Branches[0].Default || !branchList.Branches[1].Protected {
		t.Fatalf("branch ls --remote --json invalid: err=%v out=%s", err, lsJSON)
	}

	// branch create with --from.
	createOut := mustFurl(t, bin, tmp, env, "hub", "branch", "create", "exp", "--from", "main", "--repo", "taylor/reef", "--hub", ts.URL, "--json")
	var created struct {
		Name     string `json:"name"`
		Snapshot string `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(createOut), &created); err != nil || created.Name != "exp" || created.Snapshot == "" {
		t.Fatalf("branch create --json invalid: err=%v out=%s", err, createOut)
	}
	req = lastReq()
	if req.Method != http.MethodPost || req.Path != "/api/v1/repos/taylor/reef/branches" || req.Body["name"] != "exp" || req.Body["from"] != "main" {
		t.Fatalf("unexpected branch create request: %+v", req)
	}

	// branch rm (simple and slash-containing branch names).
	rmBranchOut := mustFurl(t, bin, tmp, env, "hub", "branch", "rm", "exp", "--repo", "taylor/reef", "--hub", ts.URL, "--json")
	var deletedBranch map[string]any
	if err := json.Unmarshal([]byte(rmBranchOut), &deletedBranch); err != nil || deletedBranch["deleted"] != true || deletedBranch["branch"] != "exp" {
		t.Fatalf("branch rm --json invalid: err=%v out=%s", err, rmBranchOut)
	}
	req = lastReq()
	if req.Method != http.MethodDelete || req.Path != "/api/v1/repos/taylor/reef/branches/exp" {
		t.Fatalf("unexpected branch rm request: %+v", req)
	}
	slashOut := mustFurl(t, bin, tmp, env, "hub", "branch", "rm", "release/v1", "--repo", "taylor/reef", "--hub", ts.URL)
	if !strings.Contains(slashOut, "deleted branch release/v1") {
		t.Fatalf("unexpected slash branch rm output: %q", slashOut)
	}
	req = lastReq()
	if req.Method != http.MethodDelete || req.Path != "/api/v1/repos/taylor/reef/branches/release/v1" {
		t.Fatalf("unexpected slash branch rm request: %+v", req)
	}

	// Help surfaces the new subcommands.
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"hub", "--help"}, []string{"branch", "repo"}},
		{[]string{"hub", "repo", "--help"}, []string{"rename", "rm"}},
		{[]string{"hub", "branch", "--help"}, []string{"ls", "create", "rm"}},
		{[]string{"hub", "branch", "ls", "--help"}, []string{"furl hub branch ls", "--json"}},
		{[]string{"hub", "branch", "create", "--help"}, []string{"furl hub branch create", "--from", "--repo", "--remote", "--hub"}},
		{[]string{"hub", "branch", "rm", "--help"}, []string{"furl hub branch rm"}},
		{[]string{"hub", "repo", "rename", "--help"}, []string{"furl hub repo rename", "--repo"}},
		{[]string{"hub", "repo", "rm", "--help"}, []string{"furl hub repo rm", "--yes"}},
	} {
		helpOut := mustFurl(t, bin, tmp, nil, tc.args...)
		for _, want := range tc.want {
			if !strings.Contains(helpOut, want) {
				t.Fatalf("furl %v missing %q:\n%s", tc.args, want, helpOut)
			}
		}
	}
}

func TestBlackBoxHubHelpListsSubcommands(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()

	hubHelp := mustFurl(t, bin, dir, nil, "hub", "--help")
	for _, want := range []string{"login", "logout", "whoami", "pr", "repo", "key", "status", "diff"} {
		if !strings.Contains(hubHelp, want) {
			t.Fatalf("hub --help missing %q:\n%s", want, hubHelp)
		}
	}
	repoHelp := mustFurl(t, bin, dir, nil, "hub", "repo", "--help")
	for _, want := range []string{"ls", "create", "view"} {
		if !strings.Contains(repoHelp, want) {
			t.Fatalf("hub repo --help missing %q:\n%s", want, repoHelp)
		}
	}
	keyHelp := mustFurl(t, bin, dir, nil, "hub", "key", "--help")
	for _, want := range []string{"ls", "add", "rm"} {
		if !strings.Contains(keyHelp, want) {
			t.Fatalf("hub key --help missing %q:\n%s", want, keyHelp)
		}
	}
	prHelp := mustFurl(t, bin, dir, nil, "pr", "--help")
	for _, want := range []string{"close", "reopen"} {
		if !strings.Contains(prHelp, want) {
			t.Fatalf("pr --help missing %q:\n%s", want, prHelp)
		}
	}
	leafHelps := []struct {
		args []string
		want string
	}{
		{[]string{"hub", "repo", "ls", "--help"}, "furl hub repo ls"},
		{[]string{"hub", "key", "ls", "--help"}, "furl hub key ls"},
		{[]string{"hub", "key", "add", "--help"}, "furl hub key add"},
		{[]string{"hub", "key", "rm", "--help"}, "furl hub key rm"},
		{[]string{"pr", "close", "--help"}, "furl hub pr close"},
		{[]string{"pr", "reopen", "--help"}, "furl hub pr reopen"},
		{[]string{"help", "hub", "key", "rm"}, "furl hub key rm"},
		{[]string{"help", "pr", "reopen"}, "furl hub pr reopen"},
	}
	for _, tc := range leafHelps {
		out := mustFurl(t, bin, dir, nil, tc.args...)
		if !strings.Contains(out, tc.want) {
			t.Fatalf("furl %v missing %q:\n%s", tc.args, tc.want, out)
		}
	}
}

func TestBlackBoxHubDiffShareAlias(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "app.txt", "v1\n")
	mustFurl(t, bin, dir, nil, "commit", "base")
	writeDemoFile(t, dir, "app.txt", "v2\n")

	var mu sync.Mutex
	var method, path, auth string
	var payload map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		method, path, auth, payload = r.Method, r.URL.Path, r.Header.Get("Authorization"), body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "sh1", "url": "https://hub.example/d/sh1", "expires_at": "2027-01-01T00:00:00Z",
		})
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=share-token"}
	out := mustFurl(t, bin, dir, env, "hub", "diff", "share", "--hub", ts.URL, "--json")
	var shared struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal([]byte(out), &shared); err != nil {
		t.Fatalf("hub diff share --json invalid: %v\n%s", err, out)
	}
	if shared.ID != "sh1" || shared.URL != "https://hub.example/d/sh1" {
		t.Fatalf("unexpected hub diff share output: %+v", shared)
	}
	mu.Lock()
	gotMethod, gotPath, gotAuth, gotPayload := method, path, auth, payload
	mu.Unlock()
	if gotMethod != http.MethodPost || gotPath != "/api/v1/diffs/share" || gotAuth != "Bearer share-token" {
		t.Fatalf("unexpected hub diff share request: %s %s auth=%q", gotMethod, gotPath, gotAuth)
	}
	if gotPayload["report"] == nil {
		t.Fatalf("hub diff share payload missing report: %+v", gotPayload)
	}

	helpOut := mustFurl(t, bin, dir, nil, "help", "hub", "diff", "share")
	if !strings.Contains(helpOut, "furl hub diff share") {
		t.Fatalf("help hub diff share missing synopsis:\n%s", helpOut)
	}
}

func TestBlackBoxHubStatusCLI(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "app.txt", "v1\n")
	mustFurl(t, bin, dir, nil, "commit", "base")

	logJSON := mustFurl(t, bin, dir, nil, "log", "-n", "1", "--json")
	var logs []struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal([]byte(logJSON), &logs); err != nil || len(logs) != 1 || len(logs[0].Hash) != 64 {
		t.Fatalf("could not read HEAD hash: err=%v out=%s", err, logJSON)
	}
	head := logs[0].Hash

	var mu sync.Mutex
	var reqs []hubRecordedRequest
	statusPath := func(r *http.Request) (string, bool) {
		prefix := "/api/v1/repos/taylor/reef/statuses/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			return "", false
		}
		return strings.TrimPrefix(r.URL.Path, prefix), true
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		reqs = append(reqs, hubRecordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		snap, ok := statusPath(r)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
			return
		}
		switch r.Method {
		case http.MethodPost:
			ctxName, _ := body["context"].(string)
			state, _ := body["state"].(string)
			desc, _ := body["description"].(string)
			target, _ := body["target_url"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"snapshot": snap,
				"status": map[string]any{
					"snapshot": snap, "context": ctxName, "state": state,
					"description": desc, "target_url": target,
				},
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []map[string]any{{
					"SnapshotHash": snap, "Context": "ci/unit", "State": "success",
					"Description": "all green", "TargetURL": "https://ci.example/1",
				}},
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=status-token"}
	mustFurl(t, bin, dir, env, "remote", "add", "hub", ts.URL+"/taylor/reef")

	out := mustFurl(t, bin, dir, env, "hub", "status", "set", "ci/unit", "success",
		"--description", "all green", "--url", "https://ci.example/1", "--remote", "hub", "--json")
	if !strings.Contains(out, head) || !strings.Contains(out, "ci/unit") || !strings.Contains(out, "success") {
		t.Fatalf("unexpected status set output: %s", out)
	}
	mu.Lock()
	setReq := reqs[len(reqs)-1]
	mu.Unlock()
	if setReq.Method != http.MethodPost || setReq.Path != "/api/v1/repos/taylor/reef/statuses/"+head || setReq.Auth != "Bearer status-token" {
		t.Fatalf("unexpected status set request: %+v", setReq)
	}
	if setReq.Body["context"] != "ci/unit" || setReq.Body["state"] != "success" ||
		setReq.Body["description"] != "all green" || setReq.Body["target_url"] != "https://ci.example/1" {
		t.Fatalf("unexpected status set body: %+v", setReq.Body)
	}

	lsJSON := mustFurl(t, bin, dir, env, "hub", "status", "ls", "--remote", "hub", "--json")
	var listed struct {
		Statuses []map[string]any `json:"statuses"`
	}
	if err := json.Unmarshal([]byte(lsJSON), &listed); err != nil || len(listed.Statuses) != 1 {
		t.Fatalf("status ls --json invalid: err=%v out=%s", err, lsJSON)
	}
	mu.Lock()
	lsReq := reqs[len(reqs)-1]
	mu.Unlock()
	if lsReq.Method != http.MethodGet || lsReq.Path != "/api/v1/repos/taylor/reef/statuses/"+head || lsReq.Auth != "Bearer status-token" {
		t.Fatalf("unexpected status ls request: %+v", lsReq)
	}

	lsHuman := mustFurl(t, bin, dir, env, "hub", "status", "ls", "main", "--remote", "hub")
	for _, want := range []string{"ci/unit", "success", "all green", "https://ci.example/1"} {
		if !strings.Contains(lsHuman, want) {
			t.Fatalf("status ls human missing %q:\n%s", want, lsHuman)
		}
	}

	if _, stderr, err := runFurl(t, bin, dir, env, "hub", "status", "set", "ci", "bogus", "--remote", "hub"); err == nil || !strings.Contains(stderr, "invalid state") {
		t.Fatalf("expected invalid state error, err=%v stderr=%s", err, stderr)
	}
}

func TestBlackBoxCatCLI(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")
	writeDemoFile(t, dir, "src/a.txt", "v1\n")
	writeDemoFile(t, dir, "data/big.bin", "remote-bytes\n")
	mustFurl(t, bin, dir, nil, "commit", "first")
	firstHash := mustFurl(t, bin, dir, nil, "tag", "v1")
	if !strings.Contains(firstHash, "v1") {
		t.Fatalf("unexpected tag output: %q", firstHash)
	}
	writeDemoFile(t, dir, "src/a.txt", "v2\n")
	mustFurl(t, bin, dir, nil, "commit", "second")

	if out := mustFurl(t, bin, dir, nil, "cat", "src/a.txt"); out != "v2\n" {
		t.Fatalf("cat HEAD = %q, want %q", out, "v2\n")
	}
	if out := mustFurl(t, bin, dir, nil, "cat", "src/a.txt", "--ref", "v1"); out != "v1\n" {
		t.Fatalf("cat --ref v1 = %q, want %q", out, "v1\n")
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "cat", "missing.txt"); err == nil || !strings.Contains(stderr, "not found") {
		t.Fatalf("cat missing path err=%v stderr=%s", err, stderr)
	}
	helpOut := mustFurl(t, bin, dir, nil, "cat", "--help")
	if !strings.Contains(helpOut, "furl cat <path>") || !strings.Contains(helpOut, "--ref") {
		t.Fatalf("cat --help incomplete:\n%s", helpOut)
	}

	// Cat a path evicted from disk without re-materializing it.
	mustFurl(t, bin, dir, nil, "evict", "data/big.bin")
	if _, err := os.Stat(filepath.Join(dir, "data", "big.bin")); !os.IsNotExist(err) {
		t.Fatalf("expected data/big.bin evicted, stat err=%v", err)
	}
	if out := mustFurl(t, bin, dir, nil, "cat", "data/big.bin"); out != "remote-bytes\n" {
		t.Fatalf("cat evicted file = %q, want %q", out, "remote-bytes\n")
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "big.bin")); !os.IsNotExist(err) {
		t.Fatalf("cat must not materialize evicted file, stat err=%v", err)
	}
}

func TestBlackBoxLogRefAndPathCLI(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")

	headHash := func() string {
		raw := mustFurl(t, bin, dir, nil, "log", "-n", "1", "--json")
		var entries []repo.LogEntry
		if err := json.Unmarshal([]byte(raw), &entries); err != nil || len(entries) != 1 {
			t.Fatalf("log -n 1 --json invalid: err=%v out=%s", err, raw)
		}
		return entries[0].Hash
	}

	writeDemoFile(t, dir, "a.txt", "a1\n")
	writeDemoFile(t, dir, "src/b.go", "b1\n")
	writeDemoFile(t, dir, "deleted.txt", "d1\n")
	writeDemoFile(t, dir, "main", "m1\n")
	mustFurl(t, bin, dir, nil, "commit", "first")
	firstHash := headHash()

	if err := os.Remove(filepath.Join(dir, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	writeDemoFile(t, dir, "other.txt", "o1\n")
	mustFurl(t, bin, dir, nil, "commit", "second")
	secondHash := headHash()

	writeDemoFile(t, dir, "a.txt", "a2\n")
	writeDemoFile(t, dir, "main", "m2\n")
	mustFurl(t, bin, dir, nil, "commit", "third")

	logMessages := func(args ...string) []string {
		out := mustFurl(t, bin, dir, nil, append([]string{"log", "--json"}, args...)...)
		var entries []repo.LogEntry
		if err := json.Unmarshal([]byte(out), &entries); err != nil {
			t.Fatalf("furl log %v --json invalid: %v\n%s", args, err, out)
		}
		var msgs []string
		for _, e := range entries {
			msgs = append(msgs, e.Message)
		}
		return msgs
	}

	if got := strings.Join(logMessages("main", "--path", "a.txt"), ","); got != "third,first" {
		t.Fatalf("log main --path a.txt = %q, want %q", got, "third,first")
	}
	if got := strings.Join(logMessages("--path", "a.txt"), ","); got != "third,first" {
		t.Fatalf("log --path a.txt = %q, want %q", got, "third,first")
	}
	if got := strings.Join(logMessages("a.txt"), ","); got != "third,first" {
		t.Fatalf("log positional path = %q, want %q", got, "third,first")
	}
	if got := strings.Join(logMessages("--", "src/b.go"), ","); got != "first" {
		t.Fatalf("log -- src/b.go = %q, want %q", got, "first")
	}
	// Explicit `-- <path>` must handle a file deleted before HEAD.
	if got := strings.Join(logMessages("--", "deleted.txt"), ","); got != "second,first" {
		t.Fatalf("log -- deleted.txt = %q, want %q", got, "second,first")
	}
	// Explicit `-- <path>` must treat a name colliding with branch `main` as a path.
	if got := strings.Join(logMessages("--", "main"), ","); got != "third,first" {
		t.Fatalf("log -- main = %q, want %q", got, "third,first")
	}
	// `.` at repo root means the whole repository, not an unknown ref.
	if got := strings.Join(logMessages("."), ","); got != "third,second,first,initial commit" {
		t.Fatalf("log . = %q, want %q", got, "third,second,first,initial commit")
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "log", "--", "a.txt", "src/b.go"); err == nil || !strings.Contains(stderr, "only one path") {
		t.Fatalf("expected multiple -- path error, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "log", "--path", "a.txt", "--", "src/b.go"); err == nil || !strings.Contains(stderr, "--path") {
		t.Fatalf("expected --path + -- path error, err=%v stderr=%s", err, stderr)
	}
	if got := strings.Join(logMessages(secondHash[:12]), ","); got != "second,first,initial commit" {
		t.Fatalf("log <hash> = %q, want %q", got, "second,first,initial commit")
	}
	if got := strings.Join(logMessages(secondHash[:12], "a.txt"), ","); got != "first" {
		t.Fatalf("log <hash> a.txt = %q, want %q", got, "first")
	}
	if got := strings.Join(logMessages(firstHash[:12]), ","); got != "first,initial commit" {
		t.Fatalf("log <first hash> = %q, want %q", got, "first,initial commit")
	}

	human := mustFurl(t, bin, dir, nil, "log", "main", "--path", "a.txt")
	if !strings.Contains(human, "third") || !strings.Contains(human, "first") || strings.Contains(human, "second") {
		t.Fatalf("human log main --path a.txt unexpected:\n%s", human)
	}

	if _, stderr, err := runFurl(t, bin, dir, nil, "log", "main", "a.txt", "--path", "a.txt"); err == nil || !strings.Contains(stderr, "--path") {
		t.Fatalf("expected --path + 2 positional error, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "log", "nonexistent-ref-or-path"); err == nil || !strings.Contains(stderr, "unknown ref") {
		t.Fatalf("expected unknown ref error, err=%v stderr=%s", err, stderr)
	}
}

func TestBlackBoxHubPRReviewCLI(t *testing.T) {
	bin := furlBinary(t)
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init")

	var mu sync.Mutex
	var reqs []hubRecordedRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		mu.Lock()
		reqs = append(reqs, hubRecordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Body:   body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		const reviewsPath = "/api/v1/repos/taylor/reef/pulls/1/reviews"
		if r.URL.Path != reviewsPath {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
			return
		}
		switch r.Method {
		case http.MethodPost:
			state, _ := body["state"].(string)
			text, _ := body["body"].(string)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "rv_1", "pr_id": "pr_1", "reviewer": "taylor",
				"state": state, "body": text, "created_at": "2026-01-01T00:00:00Z",
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"reviews": []map[string]any{{
					"id": "rv_1", "pr_id": "pr_1", "reviewer": "taylor",
					"state": "approved", "body": "looks good", "created_at": "2026-01-01T00:00:00Z",
				}},
				"summary": map[string]any{"approved_count": 1, "changes_requested_count": 0},
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	env := []string{"FURL_HUB_TOKEN=review-token"}
	mustFurl(t, bin, dir, env, "remote", "add", "hub", ts.URL+"/taylor/reef")

	approveOut := mustFurl(t, bin, dir, env, "hub", "pr", "review", "1", "--approve", "-m", "looks good", "--remote", "hub")
	if !strings.Contains(approveOut, "approved pull request #1") {
		t.Fatalf("unexpected hub pr review output: %q", approveOut)
	}
	mu.Lock()
	approveReq := reqs[len(reqs)-1]
	mu.Unlock()
	if approveReq.Method != http.MethodPost || approveReq.Path != "/api/v1/repos/taylor/reef/pulls/1/reviews" || approveReq.Auth != "Bearer review-token" {
		t.Fatalf("unexpected review request: %+v", approveReq)
	}
	if approveReq.Body["state"] != "approved" || approveReq.Body["body"] != "looks good" {
		t.Fatalf("unexpected review body: %+v", approveReq.Body)
	}

	reqChangesJSON := mustFurl(t, bin, dir, env, "pr", "review", "1", "--request-changes", "-m", "fix tests", "--remote", "hub", "--json")
	var reviewResp struct {
		State string `json:"state"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal([]byte(reqChangesJSON), &reviewResp); err != nil || reviewResp.State != "changes_requested" || reviewResp.Body != "fix tests" {
		t.Fatalf("pr review --json invalid: err=%v out=%s", err, reqChangesJSON)
	}
	mu.Lock()
	rcReq := reqs[len(reqs)-1]
	mu.Unlock()
	if rcReq.Body["state"] != "changes_requested" || rcReq.Body["body"] != "fix tests" {
		t.Fatalf("unexpected request-changes body: %+v", rcReq.Body)
	}

	commentOut := mustFurl(t, bin, dir, env, "pr", "review", "1", "--comment", "-m", "question", "--remote", "hub")
	if !strings.Contains(commentOut, "commented on pull request #1") {
		t.Fatalf("unexpected pr review --comment output: %q", commentOut)
	}
	mu.Lock()
	commentReq := reqs[len(reqs)-1]
	mu.Unlock()
	if commentReq.Body["state"] != "commented" || commentReq.Body["body"] != "question" {
		t.Fatalf("unexpected comment review body: %+v", commentReq.Body)
	}

	if _, stderr, err := runFurl(t, bin, dir, env, "pr", "review", "1", "--remote", "hub"); err == nil || !strings.Contains(stderr, "exactly one") {
		t.Fatalf("expected missing verdict error, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, env, "pr", "review", "1", "--approve", "--comment", "-m", "x", "--remote", "hub"); err == nil || !strings.Contains(stderr, "exactly one") {
		t.Fatalf("expected conflicting verdict error, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, env, "pr", "review", "1", "--comment", "--remote", "hub"); err == nil || !strings.Contains(stderr, "message") {
		t.Fatalf("expected empty comment body error, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, env, "pr", "review", "bogus", "--approve", "--remote", "hub"); err == nil || !strings.Contains(stderr, "invalid pull request number") {
		t.Fatalf("expected invalid PR number error, err=%v stderr=%s", err, stderr)
	}

	reviewsHuman := mustFurl(t, bin, dir, env, "pr", "reviews", "1", "--remote", "hub")
	for _, want := range []string{"approved by taylor", "looks good", "summary: 1 approved, 0 changes requested"} {
		if !strings.Contains(reviewsHuman, want) {
			t.Fatalf("pr reviews human missing %q:\n%s", want, reviewsHuman)
		}
	}
	mu.Lock()
	listReq := reqs[len(reqs)-1]
	mu.Unlock()
	if listReq.Method != http.MethodGet || listReq.Path != "/api/v1/repos/taylor/reef/pulls/1/reviews" {
		t.Fatalf("unexpected reviews list request: %+v", listReq)
	}

	reviewsJSON := mustFurl(t, bin, dir, env, "hub", "pr", "reviews", "1", "--remote", "hub", "--json")
	var listed struct {
		Reviews []map[string]any `json:"reviews"`
		Summary map[string]any   `json:"summary"`
	}
	if err := json.Unmarshal([]byte(reviewsJSON), &listed); err != nil || len(listed.Reviews) != 1 {
		t.Fatalf("pr reviews --json invalid: err=%v out=%s", err, reviewsJSON)
	}
	if listed.Summary["approved_count"] != float64(1) {
		t.Fatalf("unexpected reviews summary: %+v", listed.Summary)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"pr", "--help"}, "review"},
		{[]string{"pr", "review", "--help"}, "furl hub pr review"},
		{[]string{"pr", "reviews", "--help"}, "furl hub pr reviews"},
		{[]string{"help", "pr", "review"}, "furl hub pr review"},
	} {
		out := mustFurl(t, bin, dir, nil, tc.args...)
		if !strings.Contains(out, tc.want) {
			t.Fatalf("furl %v missing %q:\n%s", tc.args, tc.want, out)
		}
	}
}

func TestBlackBoxStackCLI(t *testing.T) {
	bin := furlBinary(t)
	ctx := context.Background()

	pg := db.OpenTestDB(t)
	blobRoot, err := store.NewLocalFS(filepath.Join(t.TempDir(), "stack-cli-blobs"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}
	srv, err := hub.New(hub.Config{
		DB:           pg,
		ManagedStore: blobRoot,
		SecretKey:    []byte("blackbox-stack-cli-secret-key-32b!!"),
		InviteOnly:   true,
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	pwHash, _ := hub.HashPassword("password1234")
	admin, err := pg.CreateUser(ctx, db.CreateUserParams{
		Handle: "taylor", Email: "taylor@example.com", EmailVerified: true, PasswordHash: pwHash, IsAdmin: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rp, err := pg.CreateRepo(ctx, db.Repo{
		OwnerID: admin.ID, Name: "stackrepo", Visibility: "private", StorageMode: "managed",
	})
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	tok, prefix, hash := hub.NewAPIToken()
	if _, err := pg.CreateAPIToken(ctx, db.APIToken{
		UserID: admin.ID, Name: "blackbox-stack", TokenPrefix: prefix, TokenHash: hash, Scopes: "repo:write",
	}); err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	t.Setenv("FURL_HUB_TOKEN", tok)

	remoteURI := ts.URL + "/taylor/stackrepo"
	dir := t.TempDir()
	mustFurl(t, bin, dir, nil, "init", remoteURI)
	writeDemoFile(t, dir, "README.md", "# Stack CLI\n")
	mustFurl(t, bin, dir, nil, "commit", "initial")
	mustFurl(t, bin, dir, nil, "push")

	// Fork feat/schema from main (records parent=main).
	schemaDir := strings.TrimSpace(mustFurl(t, bin, dir, nil, "branch", "fork", "feat/schema"))
	writeDemoFile(t, schemaDir, "schema.sql", "create table v1;\n")
	mustFurl(t, bin, schemaDir, nil, "commit", "add schema")
	// Fork feat/ingest from feat/schema, feat/eval from feat/ingest.
	ingestDir := strings.TrimSpace(mustFurl(t, bin, dir, nil, "branch", "fork", "feat/ingest", "--from", "feat/schema"))
	writeDemoFile(t, ingestDir, "ingest.py", "def load(): pass\n")
	mustFurl(t, bin, ingestDir, nil, "commit", "add ingest")
	evalDir := strings.TrimSpace(mustFurl(t, bin, dir, nil, "branch", "fork", "feat/eval", "--from", "feat/ingest"))
	writeDemoFile(t, evalDir, "eval.py", "print('eval')\n")
	mustFurl(t, bin, evalDir, nil, "commit", "add eval")

	// stack.json lives inside .furl and is not tracked by commits.
	if _, err := os.Stat(filepath.Join(dir, ".furl", "stack.json")); err != nil {
		t.Fatalf("stack.json missing: %v", err)
	}

	// `furl stack ls --json` shows the full tree with recorded parents.
	lsOut := mustFurl(t, bin, dir, nil, "stack", "ls", "--json")
	var nodes []repo.StackNode
	if err := json.Unmarshal([]byte(lsOut), &nodes); err != nil {
		t.Fatalf("stack ls --json invalid: %v\n%s", err, lsOut)
	}
	parents := map[string]string{}
	for _, n := range nodes {
		if n.Parent != "" {
			parents[n.Branch] = n.Parent
		}
	}
	if parents["feat/schema"] != "main" || parents["feat/ingest"] != "feat/schema" || parents["feat/eval"] != "feat/ingest" {
		t.Fatalf("recorded stack parents = %v", parents)
	}
	lsHuman := mustFurl(t, bin, dir, nil, "stack", "ls")
	if !strings.Contains(lsHuman, "* main") || !strings.Contains(lsHuman, "feat/ingest") {
		t.Fatalf("stack ls human output unexpected:\n%s", lsHuman)
	}

	// `furl stack parent` inspect, cycle-safe set, unset, restore.
	parentOut := strings.TrimSpace(mustFurl(t, bin, dir, nil, "stack", "parent", "feat/ingest"))
	if parentOut != "feat/ingest -> feat/schema" {
		t.Fatalf("stack parent output = %q", parentOut)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "stack", "parent", "feat/ingest", "--set", "feat/ingest"); err == nil || !strings.Contains(stderr, "own parent") {
		t.Fatalf("expected self-parent rejection, err=%v stderr=%s", err, stderr)
	}
	if _, stderr, err := runFurl(t, bin, dir, nil, "stack", "parent", "feat/schema", "--set", "feat/eval"); err == nil || !strings.Contains(stderr, "cycle") {
		t.Fatalf("expected cycle rejection, err=%v stderr=%s", err, stderr)
	}
	mustFurl(t, bin, dir, nil, "stack", "parent", "feat/ingest", "--unset")
	if got := strings.TrimSpace(mustFurl(t, bin, dir, nil, "stack", "parent", "feat/ingest")); !strings.Contains(got, "no tracked parent") {
		t.Fatalf("expected cleared parent, got %q", got)
	}
	mustFurl(t, bin, dir, nil, "stack", "parent", "feat/ingest", "--set", "feat/schema")

	// `furl pr create` auto-selects the local stack parent as --base.
	mustFurl(t, bin, schemaDir, nil, "push")
	pr1Out := mustFurl(t, bin, schemaDir, nil, "pr", "create", "--title", "Add schema", "--json")
	var created struct {
		Number     int    `json:"number"`
		BaseBranch string `json:"base_branch"`
	}
	if err := json.Unmarshal([]byte(pr1Out), &created); err != nil {
		t.Fatalf("pr create #1 json: %v\n%s", err, pr1Out)
	}
	if created.Number != 1 || created.BaseBranch != "main" {
		t.Fatalf("PR #1 = %+v, want #1 base main", created)
	}
	mustFurl(t, bin, ingestDir, nil, "push")
	pr2Out := mustFurl(t, bin, ingestDir, nil, "pr", "create", "--title", "Add ingest", "--json")
	if err := json.Unmarshal([]byte(pr2Out), &created); err != nil {
		t.Fatalf("pr create #2 json: %v\n%s", err, pr2Out)
	}
	if created.Number != 2 || created.BaseBranch != "feat/schema" {
		t.Fatalf("PR #2 = %+v, want #2 base feat/schema (from local stack)", created)
	}
	// `furl pr edit 2 --base main` retargets via PATCH.
	editOut := mustFurl(t, bin, ingestDir, nil, "pr", "edit", "2", "--base", "main", "--json")
	var edited struct {
		Number     int    `json:"number"`
		BaseBranch string `json:"base_branch"`
	}
	if err := json.Unmarshal([]byte(editOut), &edited); err != nil {
		t.Fatalf("pr edit json: %v\n%s", err, editOut)
	}
	if edited.Number != 2 || edited.BaseBranch != "main" {
		t.Fatalf("pr edit #2 = %+v, want base main", edited)
	}
	pr2DB, err := pg.GetPullRequestByNumber(ctx, rp.ID, 2)
	if err != nil || pr2DB.BaseBranch != "main" {
		t.Fatalf("PR #2 after edit = (%+v, %v), want base main", pr2DB, err)
	}

	// Advance feat/schema, then `furl stack sync` merges forward bottom-up.
	writeDemoFile(t, schemaDir, "schema.sql", "create table v1;\ncreate index idx on v1(id);\n")
	mustFurl(t, bin, schemaDir, nil, "commit", "schema review fix")
	syncOut := mustFurl(t, bin, dir, nil, "stack", "sync", "--json")
	var syncRes struct {
		Synced []struct {
			Branch string `json:"branch"`
			Parent string `json:"parent"`
		} `json:"synced"`
	}
	if err := json.Unmarshal([]byte(syncOut), &syncRes); err != nil {
		t.Fatalf("stack sync json: %v\n%s", err, syncOut)
	}
	if len(syncRes.Synced) != 2 || syncRes.Synced[0].Branch != "feat/ingest" || syncRes.Synced[1].Branch != "feat/eval" {
		t.Fatalf("stack sync result = %+v, want ingest then eval", syncRes)
	}
	lsAfter := mustFurl(t, bin, dir, nil, "stack", "ls", "--json")
	if err := json.Unmarshal([]byte(lsAfter), &nodes); err != nil {
		t.Fatalf("stack ls after sync invalid: %v", err)
	}
	for _, n := range nodes {
		if n.Branch == "feat/ingest" || n.Branch == "feat/eval" {
			if n.NeedsSync {
				t.Fatalf("branch %s still needs sync after stack sync", n.Branch)
			}
		}
	}

	// `furl stack submit --yes --json` pushes all branches and ensures PRs
	// targeting each local parent (retargeting #2 back to feat/schema, creating #3).
	submitOut := mustFurl(t, bin, dir, nil, "stack", "submit", "--yes", "--json")
	var submitRes struct {
		Stack []struct {
			Number int    `json:"number"`
			Branch string `json:"branch"`
			Parent string `json:"parent"`
			URL    string `json:"url"`
			Action string `json:"action"`
		} `json:"stack"`
	}
	if err := json.Unmarshal([]byte(submitOut), &submitRes); err != nil {
		t.Fatalf("stack submit json: %v\n%s", err, submitOut)
	}
	if len(submitRes.Stack) != 3 {
		t.Fatalf("submit stack entries = %+v, want 3", submitRes.Stack)
	}
	submitByBranch := map[string]int{}
	for _, e := range submitRes.Stack {
		submitByBranch[e.Branch] = e.Number
		if !strings.Contains(e.URL, fmt.Sprintf("/taylor/stackrepo/pull/%d", e.Number)) {
			t.Fatalf("submit URL unexpected: %+v", e)
		}
	}
	if submitByBranch["feat/schema"] != 1 || submitByBranch["feat/ingest"] != 2 || submitByBranch["feat/eval"] != 3 {
		t.Fatalf("submit branch PR map = %v", submitByBranch)
	}
	pr2Final, _ := pg.GetPullRequestByNumber(ctx, rp.ID, 2)
	if pr2Final.BaseBranch != "feat/schema" {
		t.Fatalf("stack submit did not retarget PR #2 back to feat/schema: %q", pr2Final.BaseBranch)
	}
	pr3, err := pg.GetPullRequestByNumber(ctx, rp.ID, 3)
	if err != nil || pr3.BaseBranch != "feat/ingest" || pr3.HeadBranch != "feat/eval" {
		t.Fatalf("stack submit PR #3 = (%+v, %v), want feat/eval -> feat/ingest", pr3, err)
	}

	// Omitting --remote still pushes to the Hub remote when the default remote
	// (origin) is a raw bucket.
	mustFurl(t, bin, dir, nil, "remote", "rename", "origin", "hub")
	rawBucketDir := filepath.Join(t.TempDir(), "raw-origin")
	mustFurl(t, bin, dir, nil, "remote", "add", "origin", "file://"+rawBucketDir, "--default")
	extraDir := strings.TrimSpace(mustFurl(t, bin, dir, nil, "branch", "fork", "feat/extra", "--from", "main"))
	writeDemoFile(t, extraDir, "extra.txt", "extra\n")
	mustFurl(t, bin, extraDir, nil, "commit", "add extra")
	mustFurl(t, bin, extraDir, nil, "stack", "submit", "--yes", "--json")
	repoSt, err := store.SubStore(blobRoot, rp.StoragePrefix)
	if err != nil {
		t.Fatalf("SubStore: %v", err)
	}
	extraRef, _, err := manifest.ReadRef(ctx, repoSt, "feat/extra")
	if err != nil || extraRef.Snapshot == "" {
		t.Fatalf("stack submit without --remote did not push feat/extra to Hub remote: ref=%+v err=%v", extraRef, err)
	}
	rawSt, err := store.NewLocalFS(rawBucketDir)
	if err != nil {
		t.Fatalf("NewLocalFS(raw origin): %v", err)
	}
	if _, _, rerr := manifest.ReadRef(ctx, rawSt, "feat/extra"); rerr == nil {
		t.Fatalf("stack submit pushed feat/extra to raw bucket default remote instead of Hub remote")
	}

	// Help topics exist for stack and pr edit.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"stack", "--help"}, "furl stack"},
		{[]string{"stack", "sync", "--help"}, "furl stack sync"},
		{[]string{"pr", "edit", "--help"}, "furl hub pr edit"},
	} {
		out := mustFurl(t, bin, dir, nil, tc.args...)
		if !strings.Contains(out, tc.want) {
			t.Fatalf("furl %v missing %q:\n%s", tc.args, tc.want, out)
		}
	}
}
