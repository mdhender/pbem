// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMailgunSend(t *testing.T) {
	var got url.Values
	var gotPath, gotUser, gotKey string
	status := http.StatusOK
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUser, gotKey, _ = r.BasicAuth()
		_ = r.ParseForm()
		got = r.PostForm
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"detail"}`))
	}))
	defer api.Close()

	msg := Message{To: "player@example.com", Subject: "Hello", Text: "body"}
	m := &Mailgun{Domain: "mg.example.com", APIKey: "key", From: "pbem <pbem@example.com>", APIBase: api.URL + "/"}

	if err := m.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v3/mg.example.com/messages" || gotUser != "api" || gotKey != "key" {
		t.Errorf("path %q, auth %q:%q", gotPath, gotUser, gotKey)
	}
	if got.Get("to") != msg.To || got.Get("subject") != "Hello" || got.Get("text") != "body" || got.Get("from") != m.From {
		t.Errorf("form = %v", got)
	}

	m.SandboxTo = "sandbox@example.com"
	if err := m.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if got.Get("to") != "sandbox@example.com" || got.Get("subject") != "[to player@example.com] Hello" {
		t.Errorf("sandbox form = %v", got)
	}

	status = http.StatusUnauthorized
	err := m.Send(t.Context(), msg)
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "key") {
		t.Errorf("err = %v, want a 401 that does not include the API key", err)
	}
}

func TestDisabled(t *testing.T) {
	if err := (Disabled{}).Send(t.Context(), Message{}); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("err = %v", err)
	}
}
