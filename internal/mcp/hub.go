package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	furlconfig "github.com/lobsterco/furl/internal/config"
	"github.com/lobsterco/furl/internal/workspace"
	"github.com/lobsterco/furl/pkg/repo"
	"github.com/lobsterco/furl/pkg/store"
)

const hubRequestTimeout = 30 * time.Second

type hubClient struct {
	baseURL string
	owner   string
	repo    string
	token   string
	http    *http.Client
}

func (c *hubClient) apiURL(path string) string {
	return fmt.Sprintf("%s/api/v1/repos/%s/%s%s", c.baseURL, url.PathEscape(c.owner), url.PathEscape(c.repo), path)
}

func (c *hubClient) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, hubRequestTimeout)
	defer cancel()

	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(cctx, method, c.apiURL(path), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	client := c.http
	if client == nil {
		client = &http.Client{Timeout: hubRequestTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHubRespBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(data))
		var er struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &er) == nil && er.Error != "" {
			msg = er.Error
		}
		if msg == "" {
			msg = resp.Status
		}
		err = fmt.Errorf("hub returned %s: %s", resp.Status, msg)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			err = fmt.Errorf("%w (run `furl hub login` to authenticate)", err)
		}
		return nil, err
	}
	return data, nil
}

func lookupHubRemote(r *repo.Repo, name string) (workspace.RemoteConfig, string, bool) {
	if strings.TrimSpace(name) != "" {
		c, canonical, found := r.Cfg.LookupRemote(name)
		return c, canonical, found
	}
	if c, canonical, found := r.Cfg.LookupRemote(""); found && store.IsHubURI(c.URI) {
		return c, canonical, true
	}
	var names []string
	for n := range r.Cfg.Remotes {
		names = append(names, n)
	}
	sort.Strings(names)
	var remoteCfg workspace.RemoteConfig
	resolved := ""
	for _, n := range names {
		c := r.Cfg.Remotes[n]
		if store.IsHubURI(c.URI) {
			if resolved != "" {
				return workspace.RemoteConfig{}, "", false
			}
			remoteCfg = c
			resolved = n
		}
	}
	if resolved == "" {
		return workspace.RemoteConfig{}, "", false
	}
	return remoteCfg, resolved, true
}

func (s *Server) resolveHubClient(dir, remote, explicitURL string) (*hubClient, error) {
	var ref store.HubRef
	if trimmed := strings.TrimSpace(explicitURL); trimmed != "" {
		parsed, err := store.ParseHubURI(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid hub url %q: %w (want https://<host>/<owner>/<repo>)", explicitURL, err)
		}
		ref = parsed
	} else {
		r, err := s.openRepo(dir)
		if err != nil {
			return nil, err
		}
		defer func() { _ = r.Close() }()
		if r.Cfg == nil {
			return nil, fmt.Errorf("no repository configuration loaded")
		}
		rc, _, ok := lookupHubRemote(r, remote)
		if !ok {
			if strings.TrimSpace(remote) != "" {
				return nil, fmt.Errorf("unknown remote %q (run `furl remote` to list remotes)", remote)
			}
			var hubNames []string
			for n, c := range r.Cfg.Remotes {
				if store.IsHubURI(c.URI) {
					hubNames = append(hubNames, n)
				}
			}
			if len(hubNames) > 1 {
				sort.Strings(hubNames)
				return nil, fmt.Errorf("multiple Hub remotes configured (%s); pass --remote <name>", strings.Join(hubNames, ", "))
			}
			if def, defName, found := r.Cfg.LookupRemote(""); found && def.URI != "" {
				return nil, fmt.Errorf("pull requests require a furl Hub remote (remote %q points to %s); for raw buckets use `furl merge <branch>` or `furl diff --share`", defName, def.URI)
			}
			return nil, fmt.Errorf("no remote configured (run `furl remote add origin <hub-url>`)")
		}
		if !store.IsHubURI(rc.URI) {
			nameLabel := strings.TrimSpace(remote)
			if nameLabel == "" {
				nameLabel = "default"
			}
			return nil, fmt.Errorf("pull requests require a furl Hub remote (remote %q points to %s); for raw buckets use `furl merge <branch>` or `furl diff --share`", nameLabel, rc.URI)
		}
		parsed, err := store.ParseHubURI(rc.URI)
		if err != nil {
			return nil, err
		}
		ref = parsed
	}
	if ref.Owner == "." || ref.Owner == ".." || ref.Repo == "." || ref.Repo == ".." {
		return nil, fmt.Errorf("invalid hub url: owner (%q) and repo (%q) must not be %q or %q", ref.Owner, ref.Repo, ".", "..")
	}
	return &hubClient{
		baseURL: ref.BaseURL,
		owner:   ref.Owner,
		repo:    ref.Repo,
		token:   furlconfig.LookupHubToken(ref.BaseURL),
		http:    s.httpClient(),
	}, nil
}

func (s *Server) toolPRList(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir    string `json:"dir"`
		State  string `json:"state"`
		Remote string `json:"remote"`
		URL    string `json:"url"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	state := strings.TrimSpace(args.State)
	if state == "" {
		state = "open"
	}
	switch state {
	case "open", "merged", "closed", "all":
	default:
		return toolError("invalid state %q (want open, merged, closed, or all)", state)
	}
	client, err := s.resolveHubClient(args.Dir, args.Remote, args.URL)
	if err != nil {
		return toolError("%v", err)
	}
	data, err := client.do(ctx, http.MethodGet, "/pulls?state="+url.QueryEscape(state), nil)
	if err != nil {
		return toolError("%v", err)
	}
	return prettyJSONResult(data)
}

func (s *Server) toolPRView(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir    string `json:"dir"`
		Number *int   `json:"number"`
		Remote string `json:"remote"`
		URL    string `json:"url"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	if args.Number == nil {
		return toolError(`parameter "number" is required`)
	}
	if *args.Number <= 0 {
		return toolError(`parameter "number" must be a positive integer (got %d)`, *args.Number)
	}
	client, err := s.resolveHubClient(args.Dir, args.Remote, args.URL)
	if err != nil {
		return toolError("%v", err)
	}
	data, err := client.do(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", *args.Number), nil)
	if err != nil {
		return toolError("%v", err)
	}
	return prettyJSONResult(data)
}

func (s *Server) toolPRComment(ctx context.Context, rawArgs json.RawMessage) ToolResult {
	var args struct {
		Dir    string `json:"dir"`
		Number *int   `json:"number"`
		Body   string `json:"body"`
		Remote string `json:"remote"`
		URL    string `json:"url"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return toolError("%v", err)
	}
	if args.Number == nil {
		return toolError(`parameter "number" is required`)
	}
	if *args.Number <= 0 {
		return toolError(`parameter "number" must be a positive integer (got %d)`, *args.Number)
	}
	body := strings.TrimSpace(args.Body)
	if body == "" {
		return toolError(`parameter "body" is required`)
	}
	client, err := s.resolveHubClient(args.Dir, args.Remote, args.URL)
	if err != nil {
		return toolError("%v", err)
	}
	data, err := client.do(ctx, http.MethodPost, fmt.Sprintf("/pulls/%d/comments", *args.Number), map[string]string{
		"body": body,
	})
	if err != nil {
		return toolError("%v", err)
	}
	return prettyJSONResult(data)
}
