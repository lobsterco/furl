package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// EmailMessage is one outgoing transactional email.
type EmailMessage struct {
	To      string
	Subject string
	Text    string
	HTML    string
}

// Mailer delivers transactional emails (Resend in production, LogMailer in local dev).
type Mailer interface {
	Send(ctx context.Context, msg EmailMessage) error
}

// ResendMailer delivers emails via Resend's REST API (https://api.resend.com/emails)
// with zero external SDK dependencies.
type ResendMailer struct {
	apiKey   string
	from     string
	endpoint string
	client   *http.Client
}

// NewResendMailer creates a Resend transactional email client.
func NewResendMailer(apiKey, from string) *ResendMailer {
	from = strings.TrimSpace(from)
	if from == "" {
		from = "furl Hub <noreply@furl.sh>"
	}
	return &ResendMailer{
		apiKey:   strings.TrimSpace(apiKey),
		from:     from,
		endpoint: "https://api.resend.com/emails",
		client:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (m *ResendMailer) Send(ctx context.Context, msg EmailMessage) error {
	payload, err := json.Marshal(struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		Text    string   `json:"text"`
		HTML    string   `json:"html"`
	}{
		From:    m.from,
		To:      []string{strings.TrimSpace(msg.To)},
		Subject: msg.Subject,
		Text:    msg.Text,
		HTML:    msg.HTML,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "furl-hub/1")

	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("resend: send email: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("resend: http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// LogMailer prints outgoing transactional emails to stderr for zero-config local dev.
type LogMailer struct{}

func (LogMailer) Send(_ context.Context, msg EmailMessage) error {
	log.Printf("hub mail [dev-log] to=%s subject=%q\n%s", msg.To, msg.Subject, msg.Text)
	return nil
}

var actionEmailTmpl = template.Must(template.New("email").Parse(`<!DOCTYPE html>
<html>
<body style="margin:0;padding:24px;background:#FBF7EF;color:#14213D;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;">
  <div style="max-width:520px;margin:0 auto;background:#ffffff;border:2px solid #14213D;border-radius:14px;padding:28px;">
    <div style="font-weight:800;font-size:20px;margin-bottom:14px;">hub.furl<span style="color:#FF6B4A;">.sh</span></div>
    <h1 style="margin:0 0 10px;font-size:22px;line-height:1.25;">{{.Heading}}</h1>
    <p style="margin:0 0 20px;font-size:15px;line-height:1.55;color:#273552;">{{.Intro}}</p>
    <p style="margin:0 0 22px;">
      <a href="{{.ActionURL}}" style="display:inline-block;padding:12px 20px;border-radius:10px;background:#2EC4B6;color:#14213D;font-weight:700;text-decoration:none;border:2px solid #14213D;">{{.ActionLabel}}</a>
    </p>
    <p style="margin:0 0 8px;font-size:12.5px;color:#55627A;">{{.Footer}}</p>
    <p style="margin:0;font-size:12px;color:#55627A;word-break:break-all;">Or copy this link: {{.ActionURL}}</p>
  </div>
</body>
</html>`))

type actionEmailData struct {
	Heading     string
	Intro       string
	ActionLabel string
	ActionURL   string
	Footer      string
}

func renderActionEmail(to, subject string, d actionEmailData) (EmailMessage, error) {
	var htmlBuf bytes.Buffer
	if err := actionEmailTmpl.Execute(&htmlBuf, d); err != nil {
		return EmailMessage{}, err
	}
	text := fmt.Sprintf("%s\n\n%s\n\n%s: %s\n\n%s\n", d.Heading, d.Intro, d.ActionLabel, d.ActionURL, d.Footer)
	return EmailMessage{
		To:      to,
		Subject: subject,
		Text:    text,
		HTML:    htmlBuf.String(),
	}, nil
}

func (s *Server) sendVerificationEmail(ctx context.Context, baseURL, to, handle, token string) error {
	link := strings.TrimRight(baseURL, "/") + "/verify-email?token=" + token
	msg, err := renderActionEmail(to, "Verify your email for hub.furl.sh", actionEmailData{
		Heading:     "Verify your email address",
		Intro:       fmt.Sprintf("Welcome to hub.furl.sh, @%s! Confirm your email address to activate your account.", handle),
		ActionLabel: "Verify email address →",
		ActionURL:   link,
		Footer:      "This link expires in 24 hours. If you did not create a hub.furl.sh account, you can ignore this email.",
	})
	if err != nil {
		return err
	}
	return s.mailer.Send(ctx, msg)
}

func (s *Server) sendMagicLoginEmail(ctx context.Context, baseURL, to, handle, token string) error {
	link := strings.TrimRight(baseURL, "/") + "/auth/magic?token=" + token
	msg, err := renderActionEmail(to, "Your hub.furl.sh sign-in link", actionEmailData{
		Heading:     "Sign in to hub.furl.sh",
		Intro:       fmt.Sprintf("Use this one-time magic link to sign in as @%s.", handle),
		ActionLabel: "Sign in to hub.furl.sh →",
		ActionURL:   link,
		Footer:      "This link expires in 15 minutes and can only be used once. If you did not request it, you can ignore this email.",
	})
	if err != nil {
		return err
	}
	return s.mailer.Send(ctx, msg)
}

func (s *Server) sendPasswordResetEmail(ctx context.Context, baseURL, to, handle, token string) error {
	link := strings.TrimRight(baseURL, "/") + "/reset-password?token=" + token
	msg, err := renderActionEmail(to, "Reset your hub.furl.sh password", actionEmailData{
		Heading:     "Reset your password",
		Intro:       fmt.Sprintf("We received a request to reset the password for @%s on hub.furl.sh.", handle),
		ActionLabel: "Choose a new password →",
		ActionURL:   link,
		Footer:      "This link expires in 1 hour and signs out existing sessions once used. If you did not request a reset, you can ignore this email.",
	})
	if err != nil {
		return err
	}
	return s.mailer.Send(ctx, msg)
}

func (s *Server) sendInviteEmail(ctx context.Context, baseURL, to, inviterHandle, inviteCode, note string) error {
	link := strings.TrimRight(baseURL, "/") + "/invite/" + inviteCode
	intro := fmt.Sprintf("@%s invited you to join hub.furl.sh — blob-native version control for code, datasets, and ML workspaces.", inviterHandle)
	if trimmed := strings.TrimSpace(note); trimmed != "" {
		intro += "\n\n\"" + trimmed + "\""
	}
	msg, err := renderActionEmail(to, "You're invited to hub.furl.sh", actionEmailData{
		Heading:     "You're invited to hub.furl.sh",
		Intro:       intro,
		ActionLabel: "Accept invite & join hub.furl.sh →",
		ActionURL:   link,
		Footer:      "You can sign up with GitHub or a password — whichever you prefer. If you were not expecting this invite, you can ignore this email.",
	})
	if err != nil {
		return err
	}
	return s.mailer.Send(ctx, msg)
}

func (s *Server) sendPRNotificationEmail(ctx context.Context, baseURL, to, owner, repoName string, prNum int, prTitle, actorHandle, reason, snippet, anchor string) error {
	link := fmt.Sprintf("%s/%s/%s/pull/%d%s", strings.TrimRight(baseURL, "/"), owner, repoName, prNum, anchor)
	subject := fmt.Sprintf("[%s/%s] %s (#%d)", owner, repoName, prTitle, prNum)
	intro := fmt.Sprintf("@%s %s on %s/%s #%d (%s).", actorHandle, reason, owner, repoName, prNum, prTitle)
	if trimmed := strings.TrimSpace(snippet); trimmed != "" {
		if len(trimmed) > 280 {
			trimmed = trimmed[:280] + "…"
		}
		intro += "\n\n\"" + trimmed + "\""
	}
	msg, err := renderActionEmail(to, subject, actionEmailData{
		Heading:     fmt.Sprintf("%s/%s #%d", owner, repoName, prNum),
		Intro:       intro,
		ActionLabel: "View Pull Request →",
		ActionURL:   link,
		Footer:      "You received this because you were @mentioned or authored this pull request on furl hub.",
	})
	if err != nil {
		return err
	}
	return s.mailer.Send(ctx, msg)
}
