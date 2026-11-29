// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLICommands(t *testing.T) {
	// -version works offline without URL/token.
	var out, errBuf bytes.Buffer
	if err := run(t.Context(), []string{"-version"}, &out, &errBuf); err != nil {
		t.Fatalf("-version: %v", err)
	}
	if !strings.HasPrefix(out.String(), "pbem ") {
		t.Errorf("-version output = %q", out.String())
	}

	// Mock API server to exercise CLI command parsing, auth header, and output formatting.
	var lastAuth, lastPath, lastMethod string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		lastPath = r.URL.RequestURI()
		lastMethod = r.Method
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "0.11.0-alpha",
				"account": map[string]string{"display_name": "GM", "email": "gm@example.com"},
				"token":   map[string]string{"label": "runner", "prefix": "pbem_1234567", "scope": "Olympia"},
			})
		case "/api/v1/games":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"games": []map[string]any{
					{"id": 1, "slug": "olympia", "name": "Olympia", "expected_positions": 10, "submitted_positions": 8,
						"current_turn": map[string]any{"id": 3, "label": "17", "state": "open"}},
				},
			})
		case "/api/v1/games/olympia/turns/current/orders.zip":
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", `attachment; filename="olympia-turn-017-orders.zip"`)
			_, _ = w.Write([]byte("PK\x05\x06" + strings.Repeat("\x00", 18)))
		case "/api/v1/games/olympia/turns/current/reports/import":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"dry_run": r.URL.Query().Get("dry_run") == "1",
				"staged":  r.URL.Query().Get("dry_run") != "1",
				"matched_positions": 1, "active_positions": 1,
				"recipients": 1, "private_files": 2, "shared_files": 1,
			})
		case "/api/v1/games/olympia/turns/current/publish":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"turn":              map[string]any{"id": 3, "label": "17", "state": "published"},
				"published_reports": 3,
				"next_turn_opened":  true,
				"next_turn_label":   "18",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer ts.Close()

	baseArgs := []string{"-url", ts.URL, "-token", "pbem_secret"}

	// whoami
	out.Reset()
	if err := run(t.Context(), append(append([]string{}, baseArgs...), "whoami"), &out, &errBuf); err != nil {
		t.Fatalf("whoami: %v", err)
	}
	if lastAuth != "Bearer pbem_secret" || !strings.Contains(out.String(), "gm@example.com") {
		t.Errorf("whoami auth=%q out=%q", lastAuth, out.String())
	}

	// games -json
	out.Reset()
	if err := run(t.Context(), append(append([]string{}, baseArgs...), "-json", "games"), &out, &errBuf); err != nil {
		t.Fatalf("games -json: %v", err)
	}
	if !strings.Contains(out.String(), `"slug": "olympia"`) {
		t.Errorf("games -json = %q", out.String())
	}

	// orders export
	ordersOut := filepath.Join(t.TempDir(), "orders.zip")
	out.Reset()
	if err := run(t.Context(), append(append([]string{}, baseArgs...), "orders", "export", "olympia", "-out", ordersOut), &out, &errBuf); err != nil {
		t.Fatalf("orders export: %v", err)
	}
	if st, err := os.Stat(ordersOut); err != nil || st.Size() == 0 {
		t.Errorf("orders export file = %v, %v", st, err)
	}

	// reports import -dry-run
	repFile := filepath.Join(t.TempDir(), "rep.zip")
	if err := os.WriteFile(repFile, []byte("zipbytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run(t.Context(), append(append([]string{}, baseArgs...), "reports", "import", "olympia", "-file", repFile, "-dry-run"), &out, &errBuf); err != nil {
		t.Fatalf("reports import -dry-run: %v", err)
	}
	if lastMethod != http.MethodPost || !strings.Contains(lastPath, "dry_run=1") || !strings.Contains(out.String(), "dry run ok") {
		t.Errorf("dry-run: method=%s path=%s out=%q", lastMethod, lastPath, out.String())
	}

	// turn publish -open-next
	out.Reset()
	if err := run(t.Context(), append(append([]string{}, baseArgs...), "turn", "publish", "olympia", "-open-next"), &out, &errBuf); err != nil {
		t.Fatalf("turn publish: %v", err)
	}
	if !strings.Contains(out.String(), "opened turn 18") {
		t.Errorf("turn publish out = %q", out.String())
	}
}
