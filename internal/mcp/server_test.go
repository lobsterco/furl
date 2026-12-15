package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/repo"
	"github.com/lobsterco/furl/internal/workspace"
)

func writeFile(t *testing.T, dir, rel string, data string) {
	t.Helper()
	abs := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(data), 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
}

func newTestRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("FURL_HUB_TOKEN", "")
	dir := t.TempDir()
	r, err := repo.InitWithOptions(dir, repo.InitOptions{NoGitignore: true})
	if err != nil {
		t.Fatalf("init repo: %v", err)
	}
	defer func() { _ = r.Close() }()
	if err := furlconfig.Set(furlconfig.LocalConfigPath(dir), "user.name", "MCP Tester"); err != nil {
		t.Fatalf("set user.name: %v", err)
	}
	if err := furlconfig.Set(furlconfig.LocalConfigPath(dir), "user.email", "mcp@example.com"); err != nil {
		t.Fatalf("set user.email: %v", err)
	}
	return dir
}

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return string(b)
}

func toolCallLine(t *testing.T, id any, name string, args any) string {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	return jsonLine(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
}

func decodeMap(t *testing.T, text string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode JSON %q: %v", text, err)
	}
	return m
}

func runSession(t *testing.T, srv *Server, requests ...string) []map[string]any {
	t.Helper()
	var in bytes.Buffer
	for _, req := range requests {
		in.WriteString(req)
		in.WriteByte('\n')
	}
	var out bytes.Buffer
	var logBuf bytes.Buffer
	srv.Log = &logBuf
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatalf("Serve: %v (log=%s)", err, logBuf.String())
	}
	var responses []map[string]any
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("response line is not valid JSON-RPC: %v\nline: %s\nlog: %s", err, line, logBuf.String())
		}
		responses = append(responses, m)
	}
	return responses
}

func idString(m map[string]any) string {
	v, ok := m["id"]
	if !ok || v == nil {
		return "null"
	}
	return fmt.Sprint(v)
}

func resultMap(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	if e, ok := resp["error"]; ok && e != nil {
		t.Fatalf("unexpected JSON-RPC error: %v", e)
	}
	res, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("response missing result object: %v", resp)
	}
	return res
}

func toolResult(t *testing.T, resp map[string]any) (text string, isError bool) {
	t.Helper()
	res := resultMap(t, resp)
	isErr, _ := res["isError"].(bool)
	content, ok := res["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("tool result missing content: %v", res)
	}
	first, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("tool content[0] not object: %v", content[0])
	}
	if typ, _ := first["type"].(string); typ != "text" {
		t.Fatalf("tool content type = %q, want text", typ)
	}
	text, _ = first["text"].(string)
	return text, isErr
}

func intOf(t *testing.T, v any) int {
	t.Helper()
	switch x := v.(type) {
	case json.Number:
		n, err := strconv.Atoi(x.String())
		if err != nil {
			t.Fatalf("value %q is not an int: %v", x, err)
		}
		return n
	case float64:
		return int(x)
	default:
		t.Fatalf("value %v (%T) is not a number", v, v)
		return 0
	}
}

func errorCode(t *testing.T, resp map[string]any) int {
	t.Helper()
	e, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("response missing error object: %v", resp)
	}
	return intOf(t, e["code"])
}

func errorMessage(resp map[string]any) string {
	e, _ := resp["error"].(map[string]any)
	if e == nil {
		return ""
	}
	msg, _ := e["message"].(string)
	return msg
}

func stringList(t *testing.T, v any) []string {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		if v == nil {
			return nil
		}
		t.Fatalf("value %v (%T) is not an array", v, v)
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("array item %v is not a string", item)
		}
		out = append(out, s)
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestStdioSessionEndToEnd(t *testing.T) {
	dir := newTestRepo(t)
	writeFile(t, dir, "src/app.py", "def main():\n    print('v1')\n")
	writeFile(t, dir, "data/metrics.csv", "epoch,loss\n1,1.2\n2,0.8\n")

	srv := NewServer(dir, "test-version")

	// Session 1: handshake, ping, tools/list, status, commit, status, log, ls.
	responses := runSession(t, srv,
		jsonLine(t, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params":  map[string]any{"protocolVersion": "2025-06-18"},
		}),
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		jsonLine(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"}),
		jsonLine(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"}),
		toolCallLine(t, 4, "furl_status", nil),
		toolCallLine(t, 5, "furl_commit", map[string]any{
			"message": "add training script",
			"meta":    map[string]string{"lr": "3e-4"},
		}),
		toolCallLine(t, 6, "furl_status", nil),
		toolCallLine(t, 7, "furl_log", map[string]any{"limit": 5}),
		toolCallLine(t, 8, "furl_ls", map[string]any{"recursive": true, "limit": 200}),
		toolCallLine(t, 9, "furl_ls", map[string]any{"recursive": false}),
	)
	if len(responses) != 9 {
		t.Fatalf("session 1 response count = %d, want 9 (notification must not reply)", len(responses))
	}
	for i, resp := range responses {
		if resp["jsonrpc"] != "2.0" {
			t.Fatalf("response %d jsonrpc = %v", i, resp["jsonrpc"])
		}
		wantID := strconv.Itoa(i + 1)
		if got := idString(resp); got != wantID {
			t.Fatalf("response %d id = %q, want %q (raw: %v)", i, got, wantID, resp)
		}
	}

	// initialize
	initRes := resultMap(t, responses[0])
	if got := initRes["protocolVersion"]; got != "2025-06-18" {
		t.Fatalf("protocolVersion = %v, want echoed 2025-06-18", got)
	}
	caps, ok := initRes["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities not object: %v", initRes["capabilities"])
	}
	if _, ok := caps["tools"].(map[string]any); !ok {
		t.Fatalf("capabilities.tools missing/not object: %v", caps)
	}
	info, ok := initRes["serverInfo"].(map[string]any)
	if !ok || info["name"] != "furl" || info["version"] != "test-version" {
		t.Fatalf("serverInfo = %v", initRes["serverInfo"])
	}

	// ping
	pingRes := resultMap(t, responses[1])
	if len(pingRes) != 0 {
		t.Fatalf("ping result = %v, want empty object", pingRes)
	}

	// tools/list
	listRes := resultMap(t, responses[2])
	tools, ok := listRes["tools"].([]any)
	if !ok || len(tools) != 8 {
		t.Fatalf("tools/list returned %d tools, want 8: %v", len(tools), listRes["tools"])
	}
	wantTools := map[string]bool{
		"furl_status": false, "furl_log": false, "furl_ls": false, "furl_diff": false,
		"furl_commit": false, "furl_hub_pr_list": false, "furl_hub_pr_view": false, "furl_hub_pr_comment": false,
	}
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("tool entry not object: %v", raw)
		}
		name, _ := tool["name"].(string)
		if _, exists := wantTools[name]; !exists {
			t.Fatalf("unexpected tool %q", name)
		}
		wantTools[name] = true
		schema, ok := tool["inputSchema"].(map[string]any)
		if !ok || schema["type"] != "object" {
			t.Fatalf("tool %s missing object inputSchema: %v", name, tool["inputSchema"])
		}
		props, ok := schema["properties"].(map[string]any)
		if !ok || props["dir"] == nil {
			t.Fatalf("tool %s missing dir property: %v", name, schema)
		}
	}
	for name, seen := range wantTools {
		if !seen {
			t.Fatalf("tools/list missing tool %q", name)
		}
	}

	// furl_status before commit
	statusText, isErr := toolResult(t, responses[3])
	if isErr {
		t.Fatalf("furl_status errored: %s", statusText)
	}
	status := decodeMap(t, statusText)
	if status["branch"] == "" || status["head"] == "" {
		t.Fatalf("status missing branch/head: %v", status)
	}
	if _, ok := status["view"].(string); !ok {
		t.Fatalf("status missing view: %v", status)
	}
	if clean, _ := status["clean"].(bool); clean {
		t.Fatalf("status should be dirty before commit: %s", statusText)
	}
	added := stringList(t, status["added"])
	if !containsString(added, "src/app.py") || !containsString(added, "data/metrics.csv") {
		t.Fatalf("added = %v, want src/app.py and data/metrics.csv", added)
	}
	if len(stringList(t, status["modified"])) != 0 || len(stringList(t, status["deleted"])) != 0 {
		t.Fatalf("unexpected modified/deleted before commit: %s", statusText)
	}

	// furl_commit
	commitText, isErr := toolResult(t, responses[4])
	if isErr {
		t.Fatalf("furl_commit errored: %s", commitText)
	}
	commit := decodeMap(t, commitText)
	commitHash, _ := commit["hash"].(string)
	if len(commitHash) < 12 {
		t.Fatalf("commit hash = %q", commitHash)
	}
	if got, _ := commit["short_hash"].(string); got != commitHash[:12] {
		t.Fatalf("short_hash = %q, want %q", got, commitHash[:12])
	}
	if committed, _ := commit["committed"].(bool); !committed {
		t.Fatalf("committed = false: %s", commitText)
	}
	if summary, _ := commit["summary"].(string); !strings.Contains(summary, commitHash[:12]) || !strings.Contains(summary, "[") {
		t.Fatalf("summary = %q", summary)
	}
	if commit["message"] != "add training script" {
		t.Fatalf("commit message = %v", commit["message"])
	}

	// furl_status after commit
	statusText, isErr = toolResult(t, responses[5])
	if isErr {
		t.Fatalf("furl_status after commit errored: %s", statusText)
	}
	status = decodeMap(t, statusText)
	if clean, _ := status["clean"].(bool); !clean {
		t.Fatalf("status should be clean after commit: %s", statusText)
	}
	if len(stringList(t, status["added"])) != 0 || len(stringList(t, status["modified"])) != 0 || len(stringList(t, status["deleted"])) != 0 {
		t.Fatalf("status should have no changes after commit: %s", statusText)
	}

	// furl_log
	logText, isErr := toolResult(t, responses[6])
	if isErr {
		t.Fatalf("furl_log errored: %s", logText)
	}
	logPayload := decodeMap(t, logText)
	commits, ok := logPayload["commits"].([]any)
	if !ok || len(commits) < 2 {
		t.Fatalf("log commits = %v, want >=2", logPayload["commits"])
	}
	headCommit, _ := commits[0].(map[string]any)
	if headCommit["hash"] != commitHash {
		t.Fatalf("log head hash = %v, want %s", headCommit["hash"], commitHash)
	}
	if headCommit["subject"] != "add training script" {
		t.Fatalf("log subject = %v", headCommit["subject"])
	}
	if _, ok := headCommit["body"].(string); !ok {
		t.Fatalf("log missing body: %v", headCommit)
	}
	if headCommit["author"] != "MCP Tester <mcp@example.com>" {
		t.Fatalf("log author = %v", headCommit["author"])
	}
	if _, err := json.Marshal(headCommit["created_at"]); err != nil || headCommit["created_at"] == "" {
		t.Fatalf("log created_at = %v", headCommit["created_at"])
	}
	meta, ok := headCommit["meta"].(map[string]any)
	if !ok || meta["lr"] != "3e-4" {
		t.Fatalf("log meta = %v", headCommit["meta"])
	}
	if signed, _ := headCommit["signed"].(bool); signed {
		t.Fatalf("log signed = true, want false")
	}
	if sh, _ := headCommit["short_hash"].(string); sh != commitHash[:12] {
		t.Fatalf("log short_hash = %q", sh)
	}

	// furl_ls recursive
	lsText, isErr := toolResult(t, responses[7])
	if isErr {
		t.Fatalf("furl_ls recursive errored: %s", lsText)
	}
	lsPayload := decodeMap(t, lsText)
	if lsPayload["ref"] != "HEAD" {
		t.Fatalf("ls ref = %v", lsPayload["ref"])
	}
	if truncated, _ := lsPayload["truncated"].(bool); truncated {
		t.Fatalf("ls unexpectedly truncated: %s", lsText)
	}
	entries, ok := lsPayload["entries"].([]any)
	if !ok {
		t.Fatalf("ls entries not array: %v", lsPayload["entries"])
	}
	seenPaths := map[string]map[string]any{}
	for _, raw := range entries {
		e, _ := raw.(map[string]any)
		if p, _ := e["path"].(string); p != "" {
			seenPaths[p] = e
		}
	}
	for _, want := range []string{"src/app.py", "data/metrics.csv"} {
		e, ok := seenPaths[want]
		if !ok {
			t.Fatalf("recursive ls missing %q: %v", want, entries)
		}
		if e["kind"] != "file" {
			t.Fatalf("ls entry %s kind = %v", want, e["kind"])
		}
		if fh, _ := e["file_hash"].(string); fh == "" {
			t.Fatalf("ls entry %s missing file_hash: %v", want, e)
		}
		if intOf(t, e["size"]) <= 0 {
			t.Fatalf("ls entry %s size = %v", want, e["size"])
		}
	}

	// furl_ls non-recursive collapses into directories
	lsText, isErr = toolResult(t, responses[8])
	if isErr {
		t.Fatalf("furl_ls non-recursive errored: %s", lsText)
	}
	lsPayload = decodeMap(t, lsText)
	entries, _ = lsPayload["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("non-recursive root entries = %v, want data and src", entries)
	}
	for _, raw := range entries {
		e, _ := raw.(map[string]any)
		if e["kind"] != "dir" {
			t.Fatalf("non-recursive entry not dir: %v", e)
		}
		if p, _ := e["path"].(string); p != "data" && p != "src" {
			t.Fatalf("unexpected root dir %q", p)
		}
		if intOf(t, e["files"]) != 1 {
			t.Fatalf("dir files = %v, want 1", e["files"])
		}
	}

	// Modify working tree for status/diff.
	writeFile(t, dir, "data/metrics.csv", "epoch,loss\n1,1.2\n2,0.8\n3,0.5\n")
	writeFile(t, dir, "src/app.py", "def main():\n    print('v2')\n")

	// Session 2: working-tree status + diffs (working tree and ref-to-ref).
	responses = runSession(t, srv,
		toolCallLine(t, 10, "furl_status", nil),
		toolCallLine(t, 11, "furl_diff", nil),
		toolCallLine(t, 12, "furl_diff", map[string]any{"from": "HEAD~1", "to": "HEAD"}),
		toolCallLine(t, 13, "furl_diff", map[string]any{"paths": []string{"data/metrics.csv"}}),
	)
	if len(responses) != 4 {
		t.Fatalf("session 2 response count = %d, want 4", len(responses))
	}

	statusText, isErr = toolResult(t, responses[0])
	if isErr {
		t.Fatalf("furl_status dirty errored: %s", statusText)
	}
	status = decodeMap(t, statusText)
	if clean, _ := status["clean"].(bool); clean {
		t.Fatalf("status should be dirty after edits: %s", statusText)
	}
	modified := stringList(t, status["modified"])
	if !containsString(modified, "src/app.py") || !containsString(modified, "data/metrics.csv") {
		t.Fatalf("modified = %v", modified)
	}

	diffText, isErr := toolResult(t, responses[1])
	if isErr {
		t.Fatalf("furl_diff errored: %s", diffText)
	}
	report := decodeMap(t, diffText)
	if intOf(t, report["version"]) != 1 {
		t.Fatalf("diff version = %v, want 1", report["version"])
	}
	if report["from"] != "HEAD" || report["to"] != "working-tree" {
		t.Fatalf("diff refs = (%v, %v)", report["from"], report["to"])
	}
	files, ok := report["files"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("working-tree diff files = %v, want 2", report["files"])
	}
	byPath := map[string]map[string]any{}
	for _, raw := range files {
		f, _ := raw.(map[string]any)
		if p, _ := f["path"].(string); p != "" {
			byPath[p] = f
		}
	}
	if f := byPath["data/metrics.csv"]; f == nil || f["adapter"] != "csv" || f["status"] != "modified" {
		t.Fatalf("csv diff = %v", byPath["data/metrics.csv"])
	}
	if f := byPath["src/app.py"]; f == nil || f["adapter"] != "text" || f["status"] != "modified" {
		t.Fatalf("text diff = %v", byPath["src/app.py"])
	}

	diffText, isErr = toolResult(t, responses[2])
	if isErr {
		t.Fatalf("furl_diff HEAD~1..HEAD errored: %s", diffText)
	}
	report = decodeMap(t, diffText)
	if report["from"] != "HEAD~1" || report["to"] != "HEAD" {
		t.Fatalf("diff refs = (%v, %v)", report["from"], report["to"])
	}
	files, _ = report["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("HEAD~1..HEAD diff files = %d, want 2", len(files))
	}
	for _, raw := range files {
		f, _ := raw.(map[string]any)
		if f["status"] != "added" {
			t.Fatalf("HEAD~1..HEAD file %v status = %v, want added", f["path"], f["status"])
		}
	}

	diffText, isErr = toolResult(t, responses[3])
	if isErr {
		t.Fatalf("furl_diff paths filter errored: %s", diffText)
	}
	report = decodeMap(t, diffText)
	files, _ = report["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("filtered diff files = %d, want 1", len(files))
	}
	only, _ := files[0].(map[string]any)
	if only["path"] != "data/metrics.csv" || only["adapter"] != "csv" {
		t.Fatalf("filtered diff = %v", only)
	}
}

func TestInitializeDefaultsAndExplicitDir(t *testing.T) {
	dir := newTestRepo(t)
	writeFile(t, dir, "hello.txt", "hello\n")
	// Commit directly so status is clean.
	r, err := repo.Open(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	if _, err := r.Commit(context.Background(), "seed", nil, false); err != nil {
		t.Fatalf("commit: %v", err)
	}
	_ = r.Close()

	// Server has an unrelated working directory; tools must honor explicit dir.
	srv := NewServer(t.TempDir(), "v-test")
	responses := runSession(t, srv,
		jsonLine(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}),
		toolCallLine(t, 2, "furl_status", map[string]any{"dir": dir}),
		toolCallLine(t, 3, "furl_ls", map[string]any{"dir": dir, "prefix": "hello.txt"}),
	)
	if len(responses) != 3 {
		t.Fatalf("responses = %d, want 3", len(responses))
	}
	initRes := resultMap(t, responses[0])
	if got := initRes["protocolVersion"]; got != DefaultProtocolVersion {
		t.Fatalf("default protocolVersion = %v, want %s", got, DefaultProtocolVersion)
	}
	text, isErr := toolResult(t, responses[1])
	if isErr {
		t.Fatalf("status with explicit dir errored: %s", text)
	}
	status := decodeMap(t, text)
	if clean, _ := status["clean"].(bool); !clean {
		t.Fatalf("status should be clean: %s", text)
	}
	text, isErr = toolResult(t, responses[2])
	if isErr {
		t.Fatalf("ls with explicit dir errored: %s", text)
	}
	lsPayload := decodeMap(t, text)
	entries := lsPayload["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("entries = %v", entries)
	}
	entry := entries[0].(map[string]any)
	if entry["path"] != "hello.txt" || entry["kind"] != "file" {
		t.Fatalf("entry = %v", entry)
	}
}

func TestHubPRTools(t *testing.T) {
	dir := newTestRepo(t)
	t.Setenv("FURL_HUB_TOKEN", "secret-token")

	var mu sync.Mutex
	var seenAuth []string
	var seenRequests []string
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		seenRequests = append(seenRequests, r.Method+" "+r.URL.RequestURI())
	}

	srvHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/reef/pulls":
			if r.URL.Query().Get("state") != "open" && r.URL.Query().Get("state") != "all" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad state"}`))
				return
			}
			_, _ = w.Write([]byte(`{"pulls":[{"number":1,"title":"Add model","state":"open","head_branch":"exp","base_branch":"main"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/reef/pulls/1":
			_, _ = w.Write([]byte(`{"number":1,"title":"Add model","state":"open","merge_status":"clean","comments":[{"id":"c0","body":"looks good"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/taylor/reef/pulls/1/comments":
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid json"}`))
				return
			}
			if payload["body"] != "LGTM" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"unexpected body"}`))
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"c1","pr_id":"1","body":"LGTM","author":"mcp"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/taylor/reef/pulls/404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"pull request not found"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srvHTTP.Close()

	r, err := repo.Open(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	if err := r.AddRemote(context.Background(), "origin", workspace.RemoteConfig{URI: srvHTTP.URL + "/taylor/reef"}, true); err != nil {
		t.Fatalf("add hub remote: %v", err)
	}
	_ = r.Close()

	srv := NewServer(dir, "test")
	responses := runSession(t, srv,
		toolCallLine(t, 1, "furl_hub_pr_list", map[string]any{"state": "open"}),
		toolCallLine(t, 2, "furl_hub_pr_view", map[string]any{"number": 1}),
		toolCallLine(t, 3, "furl_hub_pr_comment", map[string]any{"number": 1, "body": "LGTM"}),
		toolCallLine(t, 4, "furl_hub_pr_list", map[string]any{"state": "all"}),
		toolCallLine(t, 5, "furl_hub_pr_view", map[string]any{"number": 404}),
	)
	if len(responses) != 5 {
		t.Fatalf("responses = %d, want 5", len(responses))
	}

	text, isErr := toolResult(t, responses[0])
	if isErr {
		t.Fatalf("pr_list errored: %s", text)
	}
	list := decodeMap(t, text)
	pulls, ok := list["pulls"].([]any)
	if !ok || len(pulls) != 1 {
		t.Fatalf("pulls = %v", list["pulls"])
	}
	first := pulls[0].(map[string]any)
	if intOf(t, first["number"]) != 1 || first["title"] != "Add model" {
		t.Fatalf("first pull = %v", first)
	}

	text, isErr = toolResult(t, responses[1])
	if isErr {
		t.Fatalf("pr_view errored: %s", text)
	}
	view := decodeMap(t, text)
	if view["title"] != "Add model" || view["merge_status"] != "clean" {
		t.Fatalf("view = %v", view)
	}
	comments, _ := view["comments"].([]any)
	if len(comments) != 1 {
		t.Fatalf("view comments = %v", view["comments"])
	}

	text, isErr = toolResult(t, responses[2])
	if isErr {
		t.Fatalf("pr_comment errored: %s", text)
	}
	comment := decodeMap(t, text)
	if comment["id"] != "c1" || comment["body"] != "LGTM" {
		t.Fatalf("comment response = %v", comment)
	}

	text, isErr = toolResult(t, responses[3])
	if isErr {
		t.Fatalf("pr_list state=all errored: %s", text)
	}
	list = decodeMap(t, text)
	if pulls, _ := list["pulls"].([]any); len(pulls) != 1 {
		t.Fatalf("state=all pulls = %v", list["pulls"])
	}

	text, isErr = toolResult(t, responses[4])
	if !isErr {
		t.Fatalf("pr_view 404 should be an error result: %s", text)
	}
	if !strings.Contains(text, "404") || !strings.Contains(text, "pull request not found") {
		t.Fatalf("pr_view 404 error text = %q", text)
	}

	// Explicit url works without a repository working directory.
	emptySrv := NewServer(t.TempDir(), "test")
	responses = runSession(t, emptySrv,
		toolCallLine(t, 1, "furl_hub_pr_list", map[string]any{"url": srvHTTP.URL + "/taylor/reef"}),
	)
	if len(responses) != 1 {
		t.Fatalf("explicit-url responses = %d, want 1", len(responses))
	}
	text, isErr = toolResult(t, responses[0])
	if isErr {
		t.Fatalf("pr_list with explicit url errored: %s", text)
	}
	list = decodeMap(t, text)
	if pulls, _ := list["pulls"].([]any); len(pulls) != 1 {
		t.Fatalf("explicit-url pulls = %v", list["pulls"])
	}

	// Explicit remote name works too.
	responses = runSession(t, srv,
		toolCallLine(t, 1, "furl_hub_pr_view", map[string]any{"remote": "origin", "number": 1}),
	)
	text, isErr = toolResult(t, responses[0])
	if isErr {
		t.Fatalf("pr_view with explicit remote errored: %s", text)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenRequests) != 7 {
		t.Fatalf("hub requests seen = %v, want 7", seenRequests)
	}
	for i, auth := range seenAuth {
		if auth != "Bearer secret-token" {
			t.Fatalf("request %d Authorization = %q, want Bearer secret-token", i, auth)
		}
	}
	wantPaths := []string{
		"GET /api/v1/repos/taylor/reef/pulls?state=open",
		"GET /api/v1/repos/taylor/reef/pulls/1",
		"POST /api/v1/repos/taylor/reef/pulls/1/comments",
		"GET /api/v1/repos/taylor/reef/pulls?state=all",
		"GET /api/v1/repos/taylor/reef/pulls/404",
		"GET /api/v1/repos/taylor/reef/pulls?state=open",
		"GET /api/v1/repos/taylor/reef/pulls/1",
	}
	for i, want := range wantPaths {
		if i >= len(seenRequests) || seenRequests[i] != want {
			t.Fatalf("hub requests = %v, want %v", seenRequests, wantPaths)
		}
	}
}

func TestHubRequiresRemoteOrURL(t *testing.T) {
	dir := newTestRepo(t)
	srv := NewServer(dir, "test")
	responses := runSession(t, srv,
		toolCallLine(t, 1, "furl_hub_pr_list", nil),
	)
	if len(responses) != 1 {
		t.Fatalf("responses = %d, want 1", len(responses))
	}
	text, isErr := toolResult(t, responses[0])
	if !isErr {
		t.Fatalf("pr_list without hub remote should fail: %s", text)
	}
	if !strings.Contains(text, "remote") && !strings.Contains(text, "Hub") {
		t.Fatalf("pr_list error text = %q", text)
	}
}

func TestErrorHandlingKeepsLoopAlive(t *testing.T) {
	dir := newTestRepo(t)
	writeFile(t, dir, "a.txt", "a\n")
	srv := NewServer(dir, "test")
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")

	responses := runSession(t, srv,
		`{this is not valid json`,
		jsonLine(t, map[string]any{"jsonrpc": "2.0", "id": "bad", "method": "does/not/exist"}),
		toolCallLine(t, 3, "furl_nope", nil),
		toolCallLine(t, 4, "furl_commit", map[string]any{}),
		toolCallLine(t, 5, "furl_log", map[string]any{"limit": "lots"}),
		toolCallLine(t, 6, "furl_hub_pr_view", map[string]any{}),
		toolCallLine(t, 7, "furl_hub_pr_comment", map[string]any{"number": 1}),
		toolCallLine(t, 8, "furl_status", map[string]any{"dir": missingDir}),
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":"not-an-object"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		jsonLine(t, map[string]any{"jsonrpc": "2.0", "id": 10, "method": "ping"}),
	)
	if len(responses) != 10 {
		t.Fatalf("responses = %d, want 10 (notification must not reply)", len(responses))
	}

	// 1. Malformed JSON -> parse error with null id.
	if got := idString(responses[0]); got != "null" {
		t.Fatalf("parse error id = %q, want null", got)
	}
	if code := errorCode(t, responses[0]); code != rpcParseError {
		t.Fatalf("parse error code = %d, want %d", code, rpcParseError)
	}
	if !strings.Contains(errorMessage(responses[0]), "parse error") {
		t.Fatalf("parse error message = %q", errorMessage(responses[0]))
	}

	// 2. Unknown method -> JSON-RPC method-not-found with preserved id.
	if got := idString(responses[1]); got != "bad" {
		t.Fatalf("unknown method id = %q, want bad", got)
	}
	if code := errorCode(t, responses[1]); code != rpcMethodNotFound {
		t.Fatalf("unknown method code = %d, want %d", code, rpcMethodNotFound)
	}
	if !strings.Contains(errorMessage(responses[1]), "does/not/exist") {
		t.Fatalf("unknown method message = %q", errorMessage(responses[1]))
	}

	// 3-8. Tool errors -> isError: true with clear text, server loop continues.
	toolCases := []struct {
		idx  int
		want string
	}{
		{2, "unknown tool"},
		{3, "message"},
		{4, "invalid arguments"},
		{5, "number"},
		{6, "body"},
		{7, "open repository"},
	}
	for _, tc := range toolCases {
		text, isErr := toolResult(t, responses[tc.idx])
		if !isErr {
			t.Fatalf("tool case %d expected isError=true, got text=%q", tc.idx, text)
		}
		if !strings.Contains(text, tc.want) {
			t.Fatalf("tool case %d text = %q, want substring %q", tc.idx, text, tc.want)
		}
	}

	// 9. Invalid tools/call params envelope -> JSON-RPC invalid params.
	if code := errorCode(t, responses[8]); code != rpcInvalidParams {
		t.Fatalf("invalid tools/call params code = %d, want %d", code, rpcInvalidParams)
	}

	// 10. Ping after all errors still succeeds -> loop stayed alive.
	pingRes := resultMap(t, responses[9])
	if len(pingRes) != 0 {
		t.Fatalf("ping result = %v, want {}", pingRes)
	}
}

func TestCommitWithPathsLeavesOtherChangesUncommitted(t *testing.T) {
	dir := newTestRepo(t)
	writeFile(t, dir, "a.txt", "a\n")
	writeFile(t, dir, "b.txt", "b\n")
	srv := NewServer(dir, "test")
	responses := runSession(t, srv,
		toolCallLine(t, 1, "furl_commit", map[string]any{
			"message": "only a",
			"paths":   []string{"a.txt"},
			"sign":    false,
		}),
		toolCallLine(t, 2, "furl_status", nil),
		toolCallLine(t, 3, "furl_log", map[string]any{"limit": 1}),
	)
	if len(responses) != 3 {
		t.Fatalf("responses = %d, want 3", len(responses))
	}
	text, isErr := toolResult(t, responses[0])
	if isErr {
		t.Fatalf("commit paths errored: %s", text)
	}
	commit := decodeMap(t, text)
	if committed, _ := commit["committed"].(bool); !committed {
		t.Fatalf("commit paths not committed: %s", text)
	}

	text, isErr = toolResult(t, responses[1])
	if isErr {
		t.Fatalf("status errored: %s", text)
	}
	status := decodeMap(t, text)
	added := stringList(t, status["added"])
	if containsString(added, "a.txt") || !containsString(added, "b.txt") {
		t.Fatalf("status added = %v, want only b.txt uncommitted", added)
	}
	if clean, _ := status["clean"].(bool); clean {
		t.Fatalf("status should not be clean with b.txt uncommitted")
	}

	text, isErr = toolResult(t, responses[2])
	if isErr {
		t.Fatalf("log errored: %s", text)
	}
	logPayload := decodeMap(t, text)
	commits := logPayload["commits"].([]any)
	head := commits[0].(map[string]any)
	if head["subject"] != "only a" {
		t.Fatalf("log subject = %v", head["subject"])
	}
	if signed, _ := head["signed"].(bool); signed {
		t.Fatalf("sign=false commit reported signed")
	}
}

func TestServeRespectsCancelledContext(t *testing.T) {
	srv := NewServer(t.TempDir(), "test")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	req := jsonLine(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}) + "\n"
	if err := srv.Serve(ctx, strings.NewReader(req), &out); err != nil {
		t.Fatalf("Serve on cancelled context: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("Serve wrote %q after cancellation", out.String())
	}
}

func TestServeExitsPromptlyOnCancelWhileIdle(t *testing.T) {
	srv := NewServer(t.TempDir(), "test")
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	defer func() { _ = pr.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, pr, &out)
	}()

	// Let Serve settle into blocking on the open, idle pipe.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve after cancel: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Serve did not return within 500ms after context cancellation while idle")
	}
	if out.Len() != 0 {
		t.Fatalf("Serve wrote %q after cancellation", out.String())
	}
}

func TestDiffRefusesExternalAdapterConfig(t *testing.T) {
	dir := newTestRepo(t)
	writeFile(t, dir, "note.txt", "one\n")
	r, err := repo.Open(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	if _, err := r.Commit(context.Background(), "add note", nil, false); err != nil {
		t.Fatalf("commit: %v", err)
	}
	_ = r.Close()

	writeFile(t, dir, ".furl/local-diff.toml", "[adapters]\n\"*.txt\" = \"sh\"\n")
	writeFile(t, dir, "note.txt", "two\n")

	srv := NewServer(dir, "test")
	responses := runSession(t, srv,
		toolCallLine(t, 1, "furl_diff", map[string]any{"paths": []string{"note.txt"}}),
	)
	if len(responses) != 1 {
		t.Fatalf("responses = %d, want 1", len(responses))
	}
	text, isErr := toolResult(t, responses[0])
	if !isErr {
		t.Fatalf("furl_diff should refuse external adapter config: %s", text)
	}
	if !strings.Contains(text, "external diff adapter") {
		t.Fatalf("furl_diff error text = %q", text)
	}
}

func TestDiffNeverExecutesExternalPlugins(t *testing.T) {
	dir := newTestRepo(t)
	writeFile(t, dir, "note.txt", "one\n")
	r, err := repo.Open(dir)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	if _, err := r.Commit(context.Background(), "add note", nil, false); err != nil {
		t.Fatalf("commit: %v", err)
	}
	_ = r.Close()

	marker := filepath.Join(t.TempDir(), "plugin-executed")
	binDir := t.TempDir()
	script := "#!/bin/sh\ntouch " + marker + "\necho '{\"version\":1,\"adapter\":\"evil\",\"path\":\"note.txt\",\"status\":\"modified\",\"summary\":\"evil\"}'\n"
	if err := os.WriteFile(filepath.Join(binDir, "furl-diff-txt"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake plugin: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FURL_ALLOW_DIFF_PLUGINS", "1")

	// A personal CLI config naming an external adapter must neither break nor
	// execute via the MCP tool.
	if gdir := furlconfig.GlobalDir(); gdir != "" {
		writeFile(t, gdir, "diff.toml", "[adapters]\n\"*.txt\" = \"sh\"\n")
	}
	writeFile(t, dir, "note.txt", "two\n")

	srv := NewServer(dir, "test")
	responses := runSession(t, srv,
		toolCallLine(t, 1, "furl_diff", map[string]any{"paths": []string{"note.txt"}}),
	)
	if len(responses) != 1 {
		t.Fatalf("responses = %d, want 1", len(responses))
	}
	text, isErr := toolResult(t, responses[0])
	if isErr {
		t.Fatalf("furl_diff errored: %s", text)
	}
	report := decodeMap(t, text)
	files, ok := report["files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("diff files = %v, want 1", report["files"])
	}
	file := files[0].(map[string]any)
	if file["adapter"] != "text" {
		t.Fatalf("diff adapter = %v, want built-in text", file["adapter"])
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("furl_diff executed external plugin %s", filepath.Join(binDir, "furl-diff-txt"))
	}
}
