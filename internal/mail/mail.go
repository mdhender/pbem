// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mail sends the site's transactional email: invitations and
// password resets, and nothing else.
package mail

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mdhender/pbem/internal/cerrs"
)

// ErrNotConfigured is returned by Disabled for every message.
const ErrNotConfigured = cerrs.Error("mail: not configured")

// Message is a plain-text email.
type Message struct {
	To      string
	Subject string
	Text    string
}

// Mailer delivers a message.
type Mailer interface {
	Send(ctx context.Context, msg Message) error
}

// Disabled is the Mailer used when no mail service is configured. It sends
// nothing and never logs a message, because message bodies carry tokens.
type Disabled struct{}

// Send returns ErrNotConfigured.
func (Disabled) Send(context.Context, Message) error { return ErrNotConfigured }

// Mailgun sends through the Mailgun HTTP API.
type Mailgun struct {
	Domain string
	APIKey string
	From   string

	// APIBase is the API origin. Empty means the US region; EU accounts use
	// https://api.eu.mailgun.net.
	APIBase string

	// SandboxTo, when set, is the only address mail is ever sent to. Every
	// message is redirected to it, with the intended recipient in the subject.
	// A Mailgun sandbox domain delivers only to authorized recipients.
	SandboxTo string

	// Client is the HTTP client. Nil means a client with a 15 second timeout.
	Client *http.Client
}

const defaultMailgunBase = "https://api.mailgun.net"

var defaultClient = &http.Client{Timeout: 15 * time.Second}

// Send posts the message to Mailgun.
func (m *Mailgun) Send(ctx context.Context, msg Message) error {
	to, subject := msg.To, msg.Subject
	if m.SandboxTo != "" {
		to, subject = m.SandboxTo, fmt.Sprintf("[to %s] %s", msg.To, msg.Subject)
	}
	form := url.Values{
		"from":    {m.From},
		"to":      {to},
		"subject": {subject},
		"text":    {msg.Text},
	}
	base := strings.TrimRight(m.APIBase, "/")
	if base == "" {
		base = defaultMailgunBase
	}
	endpoint := base + "/v3/" + url.PathEscape(m.Domain) + "/messages"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("api", m.APIKey)

	client := m.Client
	if client == nil {
		client = defaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("mail: mailgun returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
