package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lobsterco/furl/internal/repo"
)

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
