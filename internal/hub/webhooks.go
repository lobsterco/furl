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

func (s *Server) emitWebhook(rp *db.Repo, eventType, action string, fields map[string]any) {
	if s == nil || s.db == nil || rp == nil || strings.TrimSpace(rp.WebhookURL) == "" {
		return
	}
	payload := make(map[string]any, len(fields)+5)
	for k, v := range fields {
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
	target := strings.TrimSpace(rp.WebhookURL)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.sendWebhook(ctx, rp, eventType, target, body)
	}()
}

func (s *Server) sendWebhook(ctx context.Context, rp *db.Repo, eventType, targetURL string, payload []byte) *db.WebhookDelivery {
	del := &db.WebhookDelivery{
		ID:          db.NewID("whd"),
		RepoID:      rp.ID,
		EventType:   eventType,
		TargetURL:   targetURL,
		PayloadJSON: string(payload),
	}
	start := time.Now()
	record := func() *db.WebhookDelivery {
		del.DurationMS = time.Since(start).Milliseconds()
		if rec, err := s.db.RecordWebhookDelivery(ctx, *del); err == nil {
			return rec
		}
		return del
	}

	validator := webhookURLValidator
	if s.cfg.WebhookURLValidator != nil {
		validator = s.cfg.WebhookURLValidator
	}
	if err := validator(targetURL); err != nil {
		del.ErrorText = truncateUTF8("blocked URL: "+err.Error(), 512)
		return record()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		del.ErrorText = truncateUTF8(err.Error(), 512)
		return record()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", webhookUserAgent)
	req.Header.Set("X-Furl-Event", eventType)
	req.Header.Set("X-Furl-Delivery", del.ID)
	if rp.WebhookSecret != "" {
		req.Header.Set("X-Furl-Signature-256", signWebhookBody(rp.WebhookSecret, payload))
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
	target := strings.TrimSpace(del.TargetURL)
	if target == "" {
		return nil, errors.New("delivery has no target URL")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return s.sendWebhook(ctx, rp, del.EventType, target, []byte(del.PayloadJSON)), nil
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
