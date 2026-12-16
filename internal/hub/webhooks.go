package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lobsterco/furl/internal/hub/db"
	"github.com/lobsterco/furl/internal/store"
)

const (
	webhookUserAgent = "furl-hub/1.0"
	webhookTimeout   = 5 * time.Second
	eventTimeFormat  = "20060102T150405.000Z"
)

// Overridable only by same-package tests; production always uses strict SSRF
// validation and the dial-time restricted-IP HTTP client.
var (
	webhookURLValidator = validateExternalHTTPSURL
	webhookHTTPClient   = newSafeHTTPClient
)

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) defaultBaseURL() string {
	if s != nil && strings.TrimSpace(s.cfg.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(s.cfg.BaseURL), "/")
	}
	return "https://hub.furl.sh"
}

func (s *Server) emitWebhook(rp *db.Repo, eventType, action string, fields map[string]any) {
	if s == nil || s.db == nil || rp == nil {
		return
	}
	fieldsCopy := make(map[string]any, len(fields))
	for k, v := range fields {
		fieldsCopy[k] = v
	}
	payload := make(map[string]any, len(fieldsCopy)+5)
	for k, v := range fieldsCopy {
		payload[k] = v
	}
	payload["event"] = eventType
	payload["action"] = action
	payload["owner"] = rp.OwnerHandle
	payload["repo"] = rp.Name
	payload["timestamp"] = time.Now().UTC()
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	legacyTarget := strings.TrimSpace(rp.WebhookURL)
	baseURL := s.defaultBaseURL()
	go func() {
		if legacyTarget != "" {
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.sendWebhook(dctx, rp, eventType, legacyTarget, body)
			cancel()
		}
		lctx, lcancel := context.WithTimeout(context.Background(), 5*time.Second)
		integs, err := s.db.ListRepoIntegrations(lctx, rp.ID)
		lcancel()
		if err != nil {
			return
		}
		for i := range integs {
			integ := integs[i]
			if !integ.Enabled || !integrationWantsEvent(integ, eventType) {
				continue
			}
			if !integrationBranchMatches(integ.BranchFilter, fieldsCopy) {
				continue
			}
			dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			switch integ.Kind {
			case "slack":
				if slackBody, serr := buildSlackPayload(baseURL, rp, eventType, action, fieldsCopy); serr == nil {
					_ = s.sendIntegrationPayload(dctx, rp, &integ, eventType, strings.TrimSpace(integ.TargetURL), slackBody)
				}
			case "github_actions":
				if ghBody, gerr := buildGitHubDispatchPayload(baseURL, rp, eventType, action, fieldsCopy); gerr == nil {
					_ = s.sendIntegrationPayload(dctx, rp, &integ, eventType, strings.TrimSpace(integ.TargetURL), ghBody)
				}
			default:
				_ = s.sendIntegrationPayload(dctx, rp, &integ, eventType, strings.TrimSpace(integ.TargetURL), body)
			}
			cancel()
		}
	}()
}

func integrationWantsEvent(integ db.RepoIntegration, eventType string) bool {
	for _, ev := range integ.Events {
		if strings.EqualFold(strings.TrimSpace(ev), eventType) {
			return true
		}
	}
	return false
}

func integrationBranchMatches(filter string, fields map[string]any) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return true
	}
	for _, key := range []string{"branch", "head_branch", "base_branch"} {
		v, ok := fields[key]
		if !ok || v == nil {
			continue
		}
		if branch, ok := v.(string); ok && strings.TrimSpace(branch) != "" {
			if matchBranchPattern(filter, strings.TrimSpace(branch)) {
				return true
			}
		}
	}
	return false
}

func (s *Server) sendWebhook(ctx context.Context, rp *db.Repo, eventType, targetURL string, payload []byte) *db.WebhookDelivery {
	del := &db.WebhookDelivery{
		ID:          db.NewID("whd"),
		RepoID:      rp.ID,
		Kind:        "webhook",
		EventType:   eventType,
		TargetURL:   targetURL,
		PayloadJSON: string(payload),
	}
	sign := rp.WebhookSecret != ""
	return s.sendDelivery(ctx, rp, del, payload, rp.WebhookSecret, sign)
}

func (s *Server) sendIntegrationPayload(ctx context.Context, rp *db.Repo, integ *db.RepoIntegration, eventType, targetURL string, payload []byte) *db.WebhookDelivery {
	kind := integ.Kind
	switch kind {
	case "slack", "github_actions":
	default:
		kind = "webhook"
	}
	del := &db.WebhookDelivery{
		ID:            db.NewID("whd"),
		RepoID:        rp.ID,
		IntegrationID: integ.ID,
		Kind:          kind,
		EventType:     eventType,
		TargetURL:     targetURL,
		PayloadJSON:   string(payload),
	}
	if kind == "github_actions" {
		if strings.TrimSpace(integ.SecretEnc) == "" {
			del.ErrorText = "missing GitHub token"
			if rec, rerr := s.db.RecordWebhookDelivery(ctx, *del); rerr == nil {
				return rec
			}
			return del
		}
		plain, err := OpenSecret(s.integrationSealKey(), integ.SecretEnc)
		if err != nil {
			del.ErrorText = truncateUTF8("secret decrypt failed: "+err.Error(), 512)
			if rec, rerr := s.db.RecordWebhookDelivery(ctx, *del); rerr == nil {
				return rec
			}
			return del
		}
		if strings.TrimSpace(plain) == "" {
			del.ErrorText = "missing GitHub token"
			if rec, rerr := s.db.RecordWebhookDelivery(ctx, *del); rerr == nil {
				return rec
			}
			return del
		}
		return s.sendDelivery(ctx, rp, del, payload, plain, false)
	}
	sign := kind != "slack"
	secret := ""
	if sign && strings.TrimSpace(integ.SecretEnc) != "" {
		plain, err := OpenSecret(s.integrationSealKey(), integ.SecretEnc)
		if err != nil {
			del.ErrorText = truncateUTF8("secret decrypt failed: "+err.Error(), 512)
			if rec, rerr := s.db.RecordWebhookDelivery(ctx, *del); rerr == nil {
				return rec
			}
			return del
		}
		secret = plain
	}
	return s.sendDelivery(ctx, rp, del, payload, secret, sign)
}

func (s *Server) sendDelivery(ctx context.Context, rp *db.Repo, del *db.WebhookDelivery, payload []byte, secret string, sign bool) *db.WebhookDelivery {
	start := time.Now()
	record := func() *db.WebhookDelivery {
		del.DurationMS = time.Since(start).Milliseconds()
		if rec, err := s.db.RecordWebhookDelivery(ctx, *del); err == nil {
			return rec
		}
		return del
	}
	if del.ID == "" {
		del.ID = db.NewID("whd")
	}
	if strings.TrimSpace(del.Kind) == "" {
		del.Kind = "webhook"
	}

	validator := webhookURLValidator
	if s.cfg.WebhookURLValidator != nil {
		validator = s.cfg.WebhookURLValidator
	}
	if err := validator(del.TargetURL); err != nil {
		del.ErrorText = truncateUTF8("blocked URL: "+err.Error(), 512)
		return record()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, del.TargetURL, bytes.NewReader(payload))
	if err != nil {
		del.ErrorText = truncateUTF8(err.Error(), 512)
		return record()
	}
	req.Header.Set("Content-Type", "application/json")
	if del.Kind == "github_actions" {
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", webhookUserAgent)
	} else {
		req.Header.Set("User-Agent", webhookUserAgent)
		req.Header.Set("X-Furl-Event", del.EventType)
		req.Header.Set("X-Furl-Delivery", del.ID)
		if sign && secret != "" {
			req.Header.Set("X-Furl-Signature-256", signWebhookBody(secret, payload))
		}
	}

	client := webhookHTTPClient(webhookTimeout)
	if s.cfg.WebhookHTTPClient != nil {
		client = s.cfg.WebhookHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		del.ErrorText = truncateUTF8(err.Error(), 512)
		return record()
	}
	defer func() { _ = resp.Body.Close() }()
	del.StatusCode = resp.StatusCode
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	del.ResponseExcerpt = truncateUTF8(strings.TrimSpace(string(body)), 512)
	if resp.StatusCode >= 400 {
		del.ErrorText = truncateUTF8(fmt.Sprintf("HTTP %d", resp.StatusCode), 512)
	}
	return record()
}

func (s *Server) replayWebhook(ctx context.Context, rp *db.Repo, del *db.WebhookDelivery) (*db.WebhookDelivery, error) {
	if del == nil {
		return nil, errors.New("delivery not found")
	}
	if strings.TrimSpace(del.PayloadJSON) == "" {
		return nil, errors.New("delivery has no stored payload")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// GitHub Actions deliveries carry an encrypted PAT and must only ever replay
	// through their live integration record; never fall back to legacy HMAC
	// signing or an unauthenticated POST.
	if del.Kind == "github_actions" {
		if strings.TrimSpace(del.IntegrationID) == "" {
			return nil, errors.New("integration for this delivery no longer exists")
		}
		integ, err := s.db.GetRepoIntegration(ctx, rp.ID, del.IntegrationID)
		if err != nil || integ == nil || integ.Kind != "github_actions" {
			return nil, errors.New("integration for this delivery no longer exists")
		}
		target := strings.TrimSpace(integ.TargetURL)
		if target == "" {
			return nil, errors.New("integration has no target URL")
		}
		return s.sendIntegrationPayload(ctx, rp, integ, del.EventType, target, []byte(del.PayloadJSON)), nil
	}
	target := strings.TrimSpace(del.TargetURL)
	if target == "" {
		return nil, errors.New("delivery has no target URL")
	}
	if strings.TrimSpace(del.IntegrationID) != "" {
		integ, err := s.db.GetRepoIntegration(ctx, rp.ID, del.IntegrationID)
		if err != nil || integ == nil {
			return nil, errors.New("integration for this delivery no longer exists")
		}
		return s.sendIntegrationPayload(ctx, rp, integ, del.EventType, target, []byte(del.PayloadJSON)), nil
	}
	payload := []byte(del.PayloadJSON)
	if del.Kind == "slack" {
		newDel := &db.WebhookDelivery{
			ID:          db.NewID("whd"),
			RepoID:      rp.ID,
			Kind:        "slack",
			EventType:   del.EventType,
			TargetURL:   target,
			PayloadJSON: del.PayloadJSON,
		}
		return s.sendDelivery(ctx, rp, newDel, payload, "", false), nil
	}
	// Only sign with the legacy repo WebhookSecret when replaying a delivery
	// targeting the configured legacy webhook URL (never a deleted integration).
	secret := ""
	sign := false
	if legacy := strings.TrimSpace(rp.WebhookURL); legacy != "" && target == legacy {
		secret = rp.WebhookSecret
		sign = true
	}
	newDel := &db.WebhookDelivery{
		ID:          db.NewID("whd"),
		RepoID:      rp.ID,
		Kind:        "webhook",
		EventType:   del.EventType,
		TargetURL:   target,
		PayloadJSON: del.PayloadJSON,
	}
	return s.sendDelivery(ctx, rp, newDel, payload, secret, sign), nil
}

type hubPushEvent struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Branch    string    `json:"branch"`
	Before    string    `json:"before,omitempty"`
	After     string    `json:"after"`
	Author    string    `json:"author,omitempty"`
	Message   string    `json:"message,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

func newHubEventID(ts time.Time) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return ts.UTC().Format(eventTimeFormat) + "_" + hex.EncodeToString(b[:])
}

// writeWebPushEvent appends a canonical events/<id>.json object to the repo's
// blob store so `furl watch` observes Hub web/API merges exactly like CLI pushes.
func (s *Server) writeWebPushEvent(ctx context.Context, st store.Store, branch, before, after, author, message string) error {
	if st == nil || strings.TrimSpace(branch) == "" || strings.TrimSpace(after) == "" {
		return nil
	}
	now := time.Now().UTC()
	ev := hubPushEvent{
		Version:   1,
		ID:        newHubEventID(now),
		Type:      "push",
		Branch:    branch,
		Before:    before,
		After:     after,
		Author:    author,
		Message:   message,
		Timestamp: now,
	}
	plain, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	key := "events/" + ev.ID + ".json"
	if _, err := st.PutIfAbsent(ctx, key, bytes.NewReader(plain)); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		return err
	}
	return nil
}
