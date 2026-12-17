package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	xhtml "golang.org/x/net/html"
)

const (
	defaultLinearAPIEndpoint = "https://api.linear.app/graphql"
	linearSyncTimeout        = 15 * time.Second
	maxLinearKeysPerPR       = 10
	maxLinearTeamKeys        = 30
)

var (
	linearWorkspaceRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	linearTeamKeyRE   = regexp.MustCompile(`^[A-Z][A-Z0-9]{0,14}$`)
	linearIssueRE     = regexp.MustCompile(`\b([A-Z][A-Z0-9]{0,14})-([0-9]+)\b`)
	linearClosingRE   = regexp.MustCompile(`\b(?i:closes|closed|close|fixes|fixed|fix|resolves|resolved|resolve)\s*:?\s*([A-Z][A-Z0-9]{0,14}-[0-9]+)\b`)
)

// --- Autolinking (XSS-safe for plain text and rendered HTML) ---

func linearAllowedTeams(cfg *db.RepoLinearIntegration) map[string]struct{} {
	if cfg == nil || len(cfg.TeamKeys) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(cfg.TeamKeys))
	for _, k := range cfg.TeamKeys {
		k = strings.ToUpper(strings.TrimSpace(k))
		if k != "" {
			allowed[k] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	return allowed
}

func linearIssueLink(slug, key string) string {
	return fmt.Sprintf(`<a class="linear-link" href="https://linear.app/%s/issue/%s" target="_blank" rel="noopener noreferrer">%s</a>`,
		html.EscapeString(slug), html.EscapeString(key), html.EscapeString(key))
}

func linkifyLinearEscaped(text string, cfg *db.RepoLinearIntegration, allowed map[string]struct{}) string {
	slug := strings.TrimSpace(cfg.WorkspaceSlug)
	if slug == "" {
		return text
	}
	return linearIssueRE.ReplaceAllStringFunc(text, func(match string) string {
		m := linearIssueRE.FindStringSubmatch(match)
		if len(m) != 3 {
			return match
		}
		team := m[1]
		if allowed != nil {
			if _, ok := allowed[team]; !ok {
				return match
			}
		}
		key := m[1] + "-" + m[2]
		return linearIssueLink(slug, key)
	})
}

// autolinkLinearPlain escapes plain text first (neutralizing raw HTML/XSS),
// then wraps configured TEAM-123 issue identifiers in Linear links.
func autolinkLinearPlain(text string, cfg *db.RepoLinearIntegration) template.HTML {
	if cfg == nil || strings.TrimSpace(cfg.WorkspaceSlug) == "" {
		return template.HTML(html.EscapeString(text))
	}
	escaped := html.EscapeString(text)
	return template.HTML(linkifyLinearEscaped(escaped, cfg, linearAllowedTeams(cfg)))
}

func linearSkipTag(name string) bool {
	return name == "a" || name == "code" || name == "pre"
}

// autolinkLinearHTML tokenizes already-rendered HTML and linkifies TEAM-123
// only in text nodes outside <a>, <code>, and <pre>, preserving all existing
// markup and escaping exactly.
func autolinkLinearHTML(rendered template.HTML, cfg *db.RepoLinearIntegration) template.HTML {
	if cfg == nil || strings.TrimSpace(cfg.WorkspaceSlug) == "" || rendered == "" {
		return rendered
	}
	allowed := linearAllowedTeams(cfg)
	z := xhtml.NewTokenizer(strings.NewReader(string(rendered)))
	var out strings.Builder
	skipDepth := 0
	for {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			if z.Err() != nil && !errors.Is(z.Err(), io.EOF) {
				return rendered
			}
			break
		}
		raw := string(z.Raw())
		switch tt {
		case xhtml.TextToken:
			if skipDepth > 0 {
				out.WriteString(raw)
			} else {
				out.WriteString(linkifyLinearEscaped(raw, cfg, allowed))
			}
		case xhtml.StartTagToken:
			tagBytes, _ := z.TagName()
			if linearSkipTag(strings.ToLower(string(tagBytes))) {
				skipDepth++
			}
			out.WriteString(raw)
		case xhtml.EndTagToken:
			tagBytes, _ := z.TagName()
			if linearSkipTag(strings.ToLower(string(tagBytes))) && skipDepth > 0 {
				skipDepth--
			}
			out.WriteString(raw)
		case xhtml.SelfClosingTagToken:
			out.WriteString(raw)
		default:
			out.WriteString(raw)
		}
	}
	return template.HTML(out.String())
}

// --- Linear GraphQL client ---

func (s *Server) linearEndpoint() string {
	if v := strings.TrimSpace(s.cfg.LinearAPIEndpoint); v != "" {
		return v
	}
	return defaultLinearAPIEndpoint
}

func (s *Server) linearHTTPClient() *http.Client {
	if s.cfg.LinearHTTPClient != nil {
		return s.cfg.LinearHTTPClient
	}
	return newSafeHTTPClient(8 * time.Second)
}

func (s *Server) linearGraphQL(ctx context.Context, apiKey, query string, variables map[string]any, out any) error {
	bodyMap := map[string]any{"query": query}
	if variables != nil {
		bodyMap["variables"] = variables
	}
	body, err := json.Marshal(bodyMap)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.linearEndpoint(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", webhookUserAgent)
	req.Header.Set("Authorization", strings.TrimSpace(apiKey))
	resp, err := s.linearHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("linear API HTTP %d: %s", resp.StatusCode, truncateUTF8(strings.TrimSpace(string(raw)), 240))
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("linear API response parse failed: %w", err)
	}
	if len(env.Errors) > 0 {
		msgs := make([]string, 0, len(env.Errors))
		for _, e := range env.Errors {
			if strings.TrimSpace(e.Message) != "" {
				msgs = append(msgs, strings.TrimSpace(e.Message))
			}
		}
		if len(msgs) > 0 {
			return fmt.Errorf("linear API error: %s", strings.Join(msgs, "; "))
		}
		return errors.New("linear API error")
	}
	if out != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("linear API data parse failed: %w", err)
		}
	}
	return nil
}

type linearDiscovery struct {
	Viewer struct {
		Organization struct {
			URLKey string `json:"urlKey"`
			Name   string `json:"name"`
		} `json:"organization"`
	} `json:"viewer"`
	Teams struct {
		Nodes []struct {
			Key  string `json:"key"`
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"teams"`
}

const linearDiscoverQuery = `query ViewerAndTeams { viewer { organization { urlKey name } } teams(first: 50) { nodes { key name } } }`

func (s *Server) discoverLinear(ctx context.Context, apiKey string) (*linearDiscovery, error) {
	var disc linearDiscovery
	if err := s.linearGraphQL(ctx, apiKey, linearDiscoverQuery, nil, &disc); err != nil {
		return nil, err
	}
	return &disc, nil
}

// --- Config validation / parsing ---

func parseLinearTeamKeys(raw string) ([]string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	seen := map[string]struct{}{}
	var out []string
	for _, f := range fields {
		key := strings.ToUpper(strings.TrimSpace(f))
		if key == "" {
			continue
		}
		if !linearTeamKeyRE.MatchString(key) {
			return nil, fmt.Errorf("invalid Linear team key %q", f)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	if len(out) > maxLinearTeamKeys {
		return nil, fmt.Errorf("too many Linear team keys (max %d)", maxLinearTeamKeys)
	}
	return out, nil
}

func linearFormToggle(r *http.Request, name string) bool {
	v := strings.ToLower(strings.TrimSpace(r.FormValue(name)))
	return v == "on" || v == "true" || v == "1" || v == "yes"
}

type linearSaveInput struct {
	WorkspaceSlug     string
	TeamKeysRaw       string
	TeamKeysList      []string
	APIKey            string
	ClearAPIKey       bool
	TogglesSpecified  bool
	AutoAttachPR      bool
	TransitionOnOpen  bool
	TransitionOnMerge bool
	OnlyClosingWords  bool
}

type maskedLinearIntegration struct {
	Configured        bool       `json:"configured"`
	WorkspaceSlug     string     `json:"workspace_slug,omitempty"`
	TeamKeys          []string   `json:"team_keys,omitempty"`
	HasAPIKey         bool       `json:"has_api_key"`
	AutoAttachPR      bool       `json:"auto_attach_pr"`
	TransitionOnOpen  bool       `json:"transition_on_open"`
	TransitionOnMerge bool       `json:"transition_on_merge"`
	OnlyClosingWords  bool       `json:"only_closing_words"`
	LastSyncStatus    string     `json:"last_sync_status,omitempty"`
	LastSyncAt        *time.Time `json:"last_sync_at,omitempty"`
}

func maskLinearIntegration(cfg *db.RepoLinearIntegration) maskedLinearIntegration {
	if cfg == nil {
		return maskedLinearIntegration{Configured: false}
	}
	teams := cfg.TeamKeys
	if teams == nil {
		teams = []string{}
	}
	return maskedLinearIntegration{
		Configured:        true,
		WorkspaceSlug:     cfg.WorkspaceSlug,
		TeamKeys:          teams,
		HasAPIKey:         strings.TrimSpace(cfg.APIKeyEnc) != "",
		AutoAttachPR:      cfg.AutoAttachPR,
		TransitionOnOpen:  cfg.TransitionOnOpen,
		TransitionOnMerge: cfg.TransitionOnMerge,
		OnlyClosingWords:  cfg.OnlyClosingWords,
		LastSyncStatus:    cfg.LastSyncStatus,
		LastSyncAt:        cfg.LastSyncAt,
	}
}

func (s *Server) saveLinearIntegration(ctx context.Context, repoID string, in linearSaveInput) (*db.RepoLinearIntegration, error) {
	workspace := strings.TrimSpace(in.WorkspaceSlug)
	teamRaw := strings.TrimSpace(in.TeamKeysRaw)
	if teamRaw == "" && len(in.TeamKeysList) > 0 {
		teamRaw = strings.Join(in.TeamKeysList, ",")
	}
	apiKeyInput := strings.TrimSpace(in.APIKey)

	if workspace != "" && !linearWorkspaceRE.MatchString(workspace) {
		return nil, fmt.Errorf("Invalid Linear workspace slug")
	}
	teamKeys, err := parseLinearTeamKeys(teamRaw)
	if err != nil {
		return nil, err
	}

	existing, gerr := s.db.GetRepoLinearIntegration(ctx, repoID)
	if gerr != nil && !errors.Is(gerr, db.ErrNotFound) {
		return nil, fmt.Errorf("Could not load Linear integration")
	}
	if errors.Is(gerr, db.ErrNotFound) {
		existing = nil
	}

	enc := ""
	plainKey := ""
	hasKey := false
	if apiKeyInput != "" {
		plainKey = apiKeyInput
		hasKey = true
	} else if !in.ClearAPIKey && existing != nil && strings.TrimSpace(existing.APIKeyEnc) != "" {
		dec, derr := OpenSecret(s.integrationSealKey(), existing.APIKeyEnc)
		if derr != nil {
			return nil, fmt.Errorf("Could not decrypt stored Linear API key")
		}
		plainKey = dec
		hasKey = true
		enc = existing.APIKeyEnc
	}

	needVerify := false
	if hasKey {
		if apiKeyInput != "" {
			needVerify = true
		} else if workspace == "" || teamRaw == "" {
			needVerify = true
		}
	}
	if needVerify {
		vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		disc, derr := s.discoverLinear(vctx, plainKey)
		if derr != nil {
			return nil, fmt.Errorf("Linear API key verification failed: %w", derr)
		}
		if workspace == "" {
			workspace = strings.TrimSpace(disc.Viewer.Organization.URLKey)
		}
		if teamRaw == "" && len(teamKeys) == 0 {
			seen := map[string]struct{}{}
			for _, node := range disc.Teams.Nodes {
				k := strings.ToUpper(strings.TrimSpace(node.Key))
				if k == "" || !linearTeamKeyRE.MatchString(k) {
					continue
				}
				if _, dup := seen[k]; dup {
					continue
				}
				seen[k] = struct{}{}
				teamKeys = append(teamKeys, k)
				if len(teamKeys) >= maxLinearTeamKeys {
					break
				}
			}
		}
	}

	if in.ClearAPIKey && existing != nil {
		if workspace == "" {
			workspace = strings.TrimSpace(existing.WorkspaceSlug)
		}
		if teamRaw == "" && len(teamKeys) == 0 {
			teamKeys = append([]string(nil), existing.TeamKeys...)
		}
	}

	if workspace != "" && !linearWorkspaceRE.MatchString(workspace) {
		return nil, fmt.Errorf("Invalid Linear workspace slug")
	}
	if workspace == "" {
		return nil, fmt.Errorf("Linear workspace slug is required")
	}
	if len(teamKeys) == 0 {
		return nil, fmt.Errorf("At least one Linear team key is required")
	}

	if apiKeyInput != "" {
		sealed, serr := SealSecret(s.integrationSealKey(), plainKey)
		if serr != nil {
			return nil, fmt.Errorf("Could not seal Linear API key")
		}
		enc = sealed
	}
	if in.ClearAPIKey && apiKeyInput == "" {
		enc = ""
	}

	autoAttach := true
	transitionOpen := true
	transitionMerge := true
	onlyClosing := false
	if in.TogglesSpecified {
		autoAttach = in.AutoAttachPR
		transitionOpen = in.TransitionOnOpen
		transitionMerge = in.TransitionOnMerge
		onlyClosing = in.OnlyClosingWords
	}

	cfg := db.RepoLinearIntegration{
		RepoID:            repoID,
		WorkspaceSlug:     workspace,
		TeamKeys:          teamKeys,
		APIKeyEnc:         enc,
		AutoAttachPR:      autoAttach,
		TransitionOnOpen:  transitionOpen,
		TransitionOnMerge: transitionMerge,
		OnlyClosingWords:  onlyClosing,
	}
	saved, uerr := s.db.UpsertRepoLinearIntegration(ctx, cfg)
	if uerr != nil {
		return nil, fmt.Errorf("Could not save Linear integration")
	}
	return saved, nil
}

func (s *Server) handleRepoLinearSave(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	_ = r.ParseForm()

	hasAnyToggle := r.PostForm.Has("toggles_present") || r.PostForm.Has("auto_attach_pr") || r.PostForm.Has("transition_on_open") ||
		r.PostForm.Has("transition_on_merge") || r.PostForm.Has("only_closing_words")
	_, err := s.saveLinearIntegration(r.Context(), rp.ID, linearSaveInput{
		WorkspaceSlug:     r.FormValue("workspace_slug"),
		TeamKeysRaw:       r.FormValue("team_keys"),
		APIKey:            r.FormValue("api_key"),
		ClearAPIKey:       linearFormToggle(r, "clear_api_key"),
		TogglesSpecified:  hasAnyToggle,
		AutoAttachPR:      linearFormToggle(r, "auto_attach_pr"),
		TransitionOnOpen:  linearFormToggle(r, "transition_on_open"),
		TransitionOnMerge: linearFormToggle(r, "transition_on_merge"),
		OnlyClosingWords:  linearFormToggle(r, "only_closing_words"),
	})
	if err != nil {
		s.redirectSettings(w, r, rp, "err", err.Error())
		return
	}
	s.redirectSettings(w, r, rp, "msg", "Linear integration saved")
}

func (s *Server) handleRepoLinearDelete(w http.ResponseWriter, r *http.Request) {
	if !s.verifySameOrigin(r) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	rp, _, _, ok := s.lookupRepoWeb(w, r, "admin")
	if !ok {
		return
	}
	if err := s.db.DeleteRepoLinearIntegration(r.Context(), rp.ID); err != nil {
		s.redirectSettings(w, r, rp, "err", "Could not remove Linear integration")
		return
	}
	s.redirectSettings(w, r, rp, "msg", "Linear integration removed")
}

// --- Linear Integration JSON API (admin-only) ---

func (s *Server) handleAPIGetLinear(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	cfg, err := s.db.GetRepoLinearIntegration(r.Context(), rp.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusOK, maskLinearIntegration(nil))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "could not load Linear integration")
		return
	}
	writeJSON(w, http.StatusOK, maskLinearIntegration(cfg))
}

func (s *Server) handleAPIUpsertLinear(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	var body struct {
		WorkspaceSlug     string   `json:"workspace_slug"`
		TeamKeys          []string `json:"team_keys"`
		APIKey            string   `json:"api_key"`
		ClearAPIKey       bool     `json:"clear_api_key"`
		AutoAttachPR      *bool    `json:"auto_attach_pr"`
		TransitionOnOpen  *bool    `json:"transition_on_open"`
		TransitionOnMerge *bool    `json:"transition_on_merge"`
		OnlyClosingWords  *bool    `json:"only_closing_words"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	autoAttach := true
	transitionOpen := true
	transitionMerge := true
	onlyClosing := false
	togglesSpecified := body.AutoAttachPR != nil || body.TransitionOnOpen != nil || body.TransitionOnMerge != nil || body.OnlyClosingWords != nil
	if body.AutoAttachPR != nil {
		autoAttach = *body.AutoAttachPR
	}
	if body.TransitionOnOpen != nil {
		transitionOpen = *body.TransitionOnOpen
	}
	if body.TransitionOnMerge != nil {
		transitionMerge = *body.TransitionOnMerge
	}
	if body.OnlyClosingWords != nil {
		onlyClosing = *body.OnlyClosingWords
	}
	saved, err := s.saveLinearIntegration(r.Context(), rp.ID, linearSaveInput{
		WorkspaceSlug:     body.WorkspaceSlug,
		TeamKeysList:      body.TeamKeys,
		APIKey:            body.APIKey,
		ClearAPIKey:       body.ClearAPIKey,
		TogglesSpecified:  togglesSpecified,
		AutoAttachPR:      autoAttach,
		TransitionOnOpen:  transitionOpen,
		TransitionOnMerge: transitionMerge,
		OnlyClosingWords:  onlyClosing,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, maskLinearIntegration(saved))
}

func (s *Server) handleAPIDeleteLinear(w http.ResponseWriter, r *http.Request) {
	rp, _, _, ok := s.lookupRepoAuth(w, r, "admin")
	if !ok {
		return
	}
	if err := s.db.DeleteRepoLinearIntegration(r.Context(), rp.ID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not remove Linear integration")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) linearConfigForRepo(ctx context.Context, repoID string) *db.RepoLinearIntegration {
	if s == nil || s.db == nil {
		return nil
	}
	cfg, err := s.db.GetRepoLinearIntegration(ctx, repoID)
	if err != nil || cfg == nil {
		return nil
	}
	return cfg
}

// --- Live outbound Linear PR sync ---

func extractLinearIssueKeys(pr *db.PullRequest, allowedTeams map[string]struct{}) ([]string, map[string]bool) {
	closing := map[string]bool{}
	if pr == nil || len(allowedTeams) == 0 {
		return nil, closing
	}
	teamAllowed := func(key string) bool {
		prefix, _, ok := strings.Cut(key, "-")
		if !ok {
			return false
		}
		_, allowed := allowedTeams[prefix]
		return allowed
	}
	seen := map[string]struct{}{}
	var keys []string
	addKey := func(k string) {
		if k == "" || !teamAllowed(k) || len(keys) >= maxLinearKeysPerPR {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	// Prioritize explicit closing references so they are never evicted by
	// maxLinearKeysPerPR when a PR body mentions many other tickets.
	for _, text := range []string{pr.Title, pr.Body} {
		for _, m := range linearClosingRE.FindAllStringSubmatch(text, -1) {
			if len(m) < 2 {
				continue
			}
			key := m[1]
			if !teamAllowed(key) {
				continue
			}
			closing[key] = true
			addKey(key)
		}
	}
	for _, text := range []string{pr.Title, pr.Body, pr.HeadBranch} {
		for _, m := range linearIssueRE.FindAllString(text, -1) {
			addKey(m)
		}
	}
	return keys, closing
}

type linearIssueState struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type linearTeamState struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Position float64 `json:"position"`
}

type linearIssueInfo struct {
	ID         string           `json:"id"`
	Identifier string           `json:"identifier"`
	State      linearIssueState `json:"state"`
	Team       struct {
		States struct {
			Nodes []linearTeamState `json:"nodes"`
		} `json:"states"`
	} `json:"team"`
}

const linearIssueQuery = `query IssueByIdentifier($id: String!) {
  issue(id: $id) {
    id
    identifier
    state { id name type }
    team { states { nodes { id name type position } } }
  }
}`

const linearAttachmentCreateMutation = `mutation AttachmentCreate($input: AttachmentCreateInput!) {
  attachmentCreate(input: $input) { success }
}`

const linearIssueUpdateMutation = `mutation IssueUpdate($id: String!, $input: IssueUpdateInput!) {
  issueUpdate(id: $id, input: $input) { success }
}`

func (s *Server) ciSummaryForSnapshot(ctx context.Context, repoID, snapshot string) string {
	if strings.TrimSpace(snapshot) == "" {
		return ""
	}
	statuses, err := s.db.ListCommitStatuses(ctx, repoID, snapshot)
	if err != nil || len(statuses) == 0 {
		return ""
	}
	parts := make([]string, 0, len(statuses))
	for i, st := range statuses {
		if i >= 4 {
			parts = append(parts, fmt.Sprintf("+%d more", len(statuses)-i))
			break
		}
		parts = append(parts, fmt.Sprintf("%s: %s", st.Context, st.State))
	}
	return "CI " + strings.Join(parts, ", ")
}

func (s *Server) linearIssueUpdate(ctx context.Context, apiKey, issueID, stateID string) error {
	input := map[string]any{"stateId": stateID}
	var out map[string]any
	return s.linearGraphQL(ctx, apiKey, linearIssueUpdateMutation, map[string]any{
		"id":    issueID,
		"input": input,
	}, &out)
}

func (s *Server) syncLinearIssue(ctx context.Context, rp *db.Repo, pr *db.PullRequest, cfg *db.RepoLinearIntegration, apiKey, key, event string, isClosing bool, ciSummary string) error {
	var data struct {
		Issue *linearIssueInfo `json:"issue"`
	}
	if err := s.linearGraphQL(ctx, apiKey, linearIssueQuery, map[string]any{"id": key}, &data); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if data.Issue == nil {
		return fmt.Errorf("%s: issue not found", key)
	}
	issue := data.Issue
	base := s.defaultBaseURL()
	prURL := fmt.Sprintf("%s/%s/%s/pull/%d", base, url.PathEscape(rp.OwnerHandle), url.PathEscape(rp.Name), pr.Number)

	if cfg.AutoAttachPR {
		subtitle := fmt.Sprintf("%s/%s · %s · %s → %s", rp.OwnerHandle, rp.Name, pr.State, pr.HeadBranch, pr.BaseBranch)
		if ciSummary != "" {
			subtitle += " · " + ciSummary
		}
		issueID := issue.ID
		if strings.TrimSpace(issueID) == "" {
			issueID = key
		}
		input := map[string]any{
			"issueId":  issueID,
			"url":      prURL,
			"title":    fmt.Sprintf("PR #%d · %s", pr.Number, pr.Title),
			"subtitle": subtitle,
			"iconUrl":  fmt.Sprintf("%s/static/favicon-32x32.png", base),
		}
		var out map[string]any
		if err := s.linearGraphQL(ctx, apiKey, linearAttachmentCreateMutation, map[string]any{"input": input}, &out); err != nil {
			return fmt.Errorf("%s: attachmentCreate: %w", key, err)
		}
	}

	issueID := issue.ID
	if strings.TrimSpace(issueID) == "" {
		issueID = key
	}

	if event == "opened" && cfg.TransitionOnOpen {
		stateType := strings.ToLower(strings.TrimSpace(issue.State.Type))
		if (stateType == "backlog" || stateType == "unstarted" || stateType == "started") &&
			!strings.EqualFold(strings.TrimSpace(issue.State.Name), "in review") {
			for _, st := range issue.Team.States.Nodes {
				if strings.EqualFold(strings.TrimSpace(st.Name), "In Review") {
					if err := s.linearIssueUpdate(ctx, apiKey, issueID, st.ID); err != nil {
						return fmt.Errorf("%s: issueUpdate: %w", key, err)
					}
					break
				}
			}
		}
	}

	if event == "merged" && cfg.TransitionOnMerge && (!cfg.OnlyClosingWords || isClosing) {
		stateType := strings.ToLower(strings.TrimSpace(issue.State.Type))
		if stateType != "completed" && stateType != "canceled" {
			var target *linearTeamState
			var completed []linearTeamState
			for i := range issue.Team.States.Nodes {
				st := issue.Team.States.Nodes[i]
				if !strings.EqualFold(strings.TrimSpace(st.Type), "completed") {
					continue
				}
				completed = append(completed, st)
				if strings.EqualFold(strings.TrimSpace(st.Name), "Done") {
					cp := st
					target = &cp
				}
			}
			if target == nil && len(completed) > 0 {
				sort.SliceStable(completed, func(i, j int) bool {
					return completed[i].Position < completed[j].Position
				})
				cp := completed[0]
				target = &cp
			}
			if target != nil {
				if err := s.linearIssueUpdate(ctx, apiKey, issueID, target.ID); err != nil {
					return fmt.Errorf("%s: issueUpdate: %w", key, err)
				}
			}
		}
	}
	return nil
}

func (s *Server) syncPRToLinear(ctx context.Context, rp *db.Repo, pr *db.PullRequest, event string) error {
	if s == nil || s.db == nil || rp == nil || pr == nil {
		return nil
	}
	cfg, err := s.db.GetRepoLinearIntegration(ctx, rp.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if cfg == nil || strings.TrimSpace(cfg.APIKeyEnc) == "" {
		return nil
	}
	keys, closing := extractLinearIssueKeys(pr, linearAllowedTeams(cfg))
	if len(keys) == 0 {
		_ = s.db.UpdateLinearSyncStatus(ctx, rp.ID, "No linked issues")
		return nil
	}
	apiKey, err := OpenSecret(s.integrationSealKey(), cfg.APIKeyEnc)
	if err != nil {
		_ = s.db.UpdateLinearSyncStatus(ctx, rp.ID, "Sync failed: API key decrypt failed")
		return err
	}
	ciSummary := s.ciSummaryForSnapshot(ctx, rp.ID, pr.HeadSnapshot)
	var firstErr error
	synced := 0
	for _, key := range keys {
		if err := s.syncLinearIssue(ctx, rp, pr, cfg, apiKey, key, event, closing[key], ciSummary); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		synced++
	}
	status := fmt.Sprintf("Synced %d issue(s)", synced)
	if firstErr != nil {
		status = "Sync failed: " + firstErr.Error()
	}
	_ = s.db.UpdateLinearSyncStatus(ctx, rp.ID, status)
	return firstErr
}

func (s *Server) emitPRLinearSync(rp *db.Repo, pr *db.PullRequest, event string) {
	if s == nil || s.db == nil || rp == nil || pr == nil {
		return
	}
	rpCopy := *rp
	prCopy := *pr
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), linearSyncTimeout)
		defer cancel()
		_ = s.syncPRToLinear(ctx, &rpCopy, &prCopy, event)
	}()
}
