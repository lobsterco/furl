// Package mcp implements a pure-Go Model Context Protocol (MCP) server that
// speaks newline-delimited JSON-RPC 2.0 over stdio. Diagnostics are written
// only to the server's log writer (stderr by default), never stdout.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// DefaultProtocolVersion is returned by initialize when the client does
	// not send a protocolVersion.
	DefaultProtocolVersion = "2024-11-05"
	// MaxScanTokenSize bounds a single newline-delimited JSON-RPC message.
	MaxScanTokenSize = 4 << 20

	maxToolOutputBytes = 1 << 20
	maxHubRespBytes    = 4 << 20

	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
	rpcInternalError  = -32603
)

// Server is a stdio MCP server backed by a furl working directory.
type Server struct {
	// Dir is the default repository / working directory for tools whose
	// arguments omit dir.
	Dir string
	// Version is reported in initialize.serverInfo.version.
	Version string
	// HTTPClient is used for Hub API requests. When nil, a client with a 30s
	// timeout is created per request.
	HTTPClient *http.Client
	// Log receives diagnostics (stderr by default). It is never stdout.
	Log io.Writer
}

// NewServer constructs a stdio MCP server rooted at dir.
func NewServer(dir, version string) *Server {
	if strings.TrimSpace(version) == "" {
		version = "0.1.0-dev"
	}
	return &Server{
		Dir:     dir,
		Version: version,
		Log:     os.Stderr,
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErrorBody   `json:"error,omitempty"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      serverInfo     `json:"serverInfo"`
}

type scanEvent struct {
	line []byte
	err  error
	done bool
}

// Serve reads newline-delimited JSON-RPC requests from in and writes responses
// to out until in reaches EOF or ctx is cancelled. Reading happens in a
// separate goroutine so cancellation is observed even while idle on an open
// pipe (e.g. SIGTERM on a quiet stdio session).
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if s.Log == nil {
		s.Log = os.Stderr
	}
	events := make(chan scanEvent)
	go func() {
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 0, 64*1024), MaxScanTokenSize)
		for scanner.Scan() {
			line := append([]byte(nil), scanner.Bytes()...)
			select {
			case events <- scanEvent{line: line}:
			case <-ctx.Done():
				return
			}
		}
		ev := scanEvent{err: scanner.Err(), done: true}
		select {
		case events <- ev:
		case <-ctx.Done():
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-events:
			if err := ctx.Err(); err != nil {
				return nil
			}
			if ev.done {
				if ev.err != nil {
					s.logf("furl mcp: input read error: %v", ev.err)
					return fmt.Errorf("mcp: read input: %w", ev.err)
				}
				return nil
			}
			line := bytes.TrimSpace(ev.line)
			if len(line) == 0 {
				continue
			}
			resp := s.handleMessage(ctx, line)
			if len(resp) == 0 {
				continue
			}
			resp = append(resp, '\n')
			if _, err := out.Write(resp); err != nil {
				return err
			}
		}
	}
}

func (s *Server) handleMessage(ctx context.Context, line []byte) []byte {
	if !json.Valid(line) {
		return errorResponse(json.RawMessage("null"), rpcParseError, "parse error: invalid JSON")
	}
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return errorResponse(json.RawMessage("null"), rpcInvalidRequest, "invalid request: "+err.Error())
	}
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		return errorResponse(id, rpcInvalidRequest, fmt.Sprintf("invalid request: unsupported jsonrpc %q", req.JSONRPC))
	}
	if strings.TrimSpace(req.Method) == "" {
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		return errorResponse(id, rpcInvalidRequest, "invalid request: missing method")
	}
	// Notifications carry no id and never receive a response.
	if len(req.ID) == 0 {
		return nil
	}

	result, rpcErr := s.dispatch(ctx, req.Method, req.Params)
	if rpcErr != nil {
		return errorResponse(req.ID, rpcErr.Code, rpcErr.Message)
	}
	return resultResponse(req.ID, result)
}

func (s *Server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, *rpcErrorBody) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(params) > 0 && string(bytes.TrimSpace(params)) != "null" {
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, &rpcErrorBody{Code: rpcInvalidParams, Message: "invalid params: " + err.Error()}
			}
		}
		version := strings.TrimSpace(p.ProtocolVersion)
		if version == "" {
			version = DefaultProtocolVersion
		}
		return initializeResult{
			ProtocolVersion: version,
			Capabilities: map[string]any{
				"tools": map[string]any{},
			},
			ServerInfo: serverInfo{Name: "furl", Version: s.Version},
		}, nil
	case "ping":
		return json.RawMessage(`{}`), nil
	case "notifications/initialized":
		return json.RawMessage(`{}`), nil
	case "tools/list":
		return toolsListResult{Tools: toolDefinitions()}, nil
	case "tools/call":
		return s.handleToolsCall(ctx, params)
	default:
		return nil, &rpcErrorBody{Code: rpcMethodNotFound, Message: "method not found: " + method}
	}
}

func (s *Server) handleToolsCall(ctx context.Context, params json.RawMessage) (any, *rpcErrorBody) {
	if len(params) == 0 || string(bytes.TrimSpace(params)) == "null" {
		return nil, &rpcErrorBody{Code: rpcInvalidParams, Message: "invalid params: tools/call requires name and arguments"}
	}
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcErrorBody{Code: rpcInvalidParams, Message: "invalid params: " + err.Error()}
	}
	if strings.TrimSpace(p.Name) == "" {
		return nil, &rpcErrorBody{Code: rpcInvalidParams, Message: "invalid params: missing tool name"}
	}
	return s.callTool(ctx, p.Name, p.Arguments), nil
}

func resultResponse(id json.RawMessage, result any) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	data, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
	if err != nil {
		return errorResponse(id, rpcInternalError, "internal error: "+err.Error())
	}
	return data
}

func errorResponse(id json.RawMessage, code int, msg string) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	data, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcErrorBody{Code: code, Message: msg},
	})
	if err != nil {
		// Last-resort literal response; marshaling plain strings/ints cannot fail.
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal error"}}`)
	}
	return data
}

func (s *Server) logf(format string, args ...any) {
	if s.Log == nil {
		return
	}
	_, _ = fmt.Fprintf(s.Log, format+"\n", args...)
}

func (s *Server) httpClient() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}
