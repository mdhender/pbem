// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package apiclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, v any) *http.Response {
	var body []byte
	if v != nil {
		body, _ = json.Marshal(v)
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func newTestClient(t *testing.T, fn roundTripFunc) *Client {
	t.Helper()
	c := New("https://pbem.example.com///", "  pbem_test_token  ")
	c.HTTP = &http.Client{Transport: fn}
	return c
}

func TestNewAndValidation(t *testing.T) {
	c := New("  https://pbem.example.com/// ", "  pbem_tok  ")
	if c.BaseURL != "https://pbem.example.com" {
		t.Errorf("BaseURL = %q, want https://pbem.example.com", c.BaseURL)
	}
	if c.Token != "pbem_tok" {
		t.Errorf("Token = %q, want pbem_tok", c.Token)
	}
	if c.HTTP == nil || c.HTTP.Timeout <= 0 {
		t.Errorf("expected default HTTP client with timeout, got %+v", c.HTTP)
	}

	ctx := t.Context()
	if _, err := New("", "pbem_tok").WhoAmI(ctx); err == nil || !strings.Contains(err.Error(), "URL") {
		t.Errorf("empty BaseURL error = %v", err)
	}
	if _, err := New("https://pbem.example.com", "").WhoAmI(ctx); err == nil || !strings.Contains(err.Error(), "token") {
		t.Errorf("empty Token error = %v", err)
	}
}

func TestAPIErrorFormatting(t *testing.T) {
	withIssues := &APIError{
		Status:  http.StatusUnprocessableEntity,
		Message: "report archive validation failed",
		Issues: []ImportIssue{
			{Path: "reports/999/report.txt", Issue: "unknown position identifier"},
			{Path: "bad.txt", Issue: "unexpected root file"},
		},
	}
	got := withIssues.Error()
	for _, want := range []string{"HTTP 422", "reports/999/report.txt", "unknown position identifier", "bad.txt"} {
		if !strings.Contains(got, want) {
			t.Errorf("APIError.Error() = %q, missing %q", got, want)
		}
	}

	msgOnly := &APIError{Status: http.StatusForbidden, Message: "forbidden"}
	if msgOnly.Error() != "forbidden (HTTP 403)" {
		t.Errorf("msgOnly.Error() = %q", msgOnly.Error())
	}

	statusOnly := &APIError{Status: http.StatusBadGateway}
	if statusOnly.Error() != "HTTP 502" {
		t.Errorf("statusOnly.Error() = %q", statusOnly.Error())
	}
}

func TestJSONEndpointsAndPathEscaping(t *testing.T) {
	ctx := t.Context()
	var lastMethod, lastPath, lastAuth, lastContentType string
	var lastBody []byte

	c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
		lastMethod = r.Method
		lastPath = r.URL.RequestURI()
		lastAuth = r.Header.Get("Authorization")
		lastContentType = r.Header.Get("Content-Type")
		if r.Body != nil {
			lastBody, _ = io.ReadAll(r.Body)
		} else {
			lastBody = nil
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/whoami":
			return jsonResponse(http.StatusOK, map[string]any{
				"version": "0.11.0",
				"account": map[string]string{"display_name": "GM", "email": "gm@example.com"},
				"token":   map[string]any{"label": "bot", "prefix": "pbem_1234", "scope": "Olympia", "game_id": 1, "game_slug": "olympia"},
			}), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/games":
			return jsonResponse(http.StatusOK, map[string]any{
				"games": []map[string]any{{"id": 1, "slug": "olympia", "name": "Olympia", "expected_positions": 4, "submitted_positions": 3}},
			}), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/games/olympia/turns":
			return jsonResponse(http.StatusOK, map[string]any{
				"game":  map[string]any{"id": 1, "slug": "olympia", "name": "Olympia"},
				"turns": []map[string]any{{"id": 10, "sequence": 1, "label": "Spring 1901", "state": "open"}},
			}), nil
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v1/games/olympia/turns/Spring%201901":
			return jsonResponse(http.StatusOK, map[string]any{
				"game":    map[string]any{"id": 1, "slug": "olympia", "name": "Olympia"},
				"turn":    map[string]any{"id": 10, "sequence": 1, "label": "Spring 1901", "state": "open"},
				"summary": map[string]any{"expected_positions": 2, "submitted": 1, "missing": 1},
				"submissions": []map[string]any{
					{"position": "104", "display_name": "Westmarch", "submitted": true, "file_count": 2},
				},
			}), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/games/olympia/turns/current":
			return jsonResponse(http.StatusOK, map[string]any{
				"turn": map[string]any{"id": 10, "label": "17", "state": "open"},
			}), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/games/olympia/turns":
			return jsonResponse(http.StatusCreated, map[string]any{
				"turn": map[string]any{"id": 11, "sequence": 2, "label": "18", "state": "draft"},
			}), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/games/olympia/turns/18/open":
			return jsonResponse(http.StatusOK, map[string]any{
				"turn": map[string]any{"id": 11, "label": "18", "state": "open"},
			}), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/games/olympia/turns/current/lock":
			return jsonResponse(http.StatusOK, map[string]any{
				"turn": map[string]any{"id": 11, "label": "18", "state": "locked"},
			}), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/games/olympia/turns/18/reopen":
			return jsonResponse(http.StatusOK, map[string]any{
				"turn": map[string]any{"id": 11, "label": "18", "state": "open"},
			}), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/games/olympia/turns/current/publish":
			return jsonResponse(http.StatusOK, map[string]any{
				"turn":              map[string]any{"id": 11, "label": "18", "state": "published"},
				"published_reports": 5,
				"next_turn_opened":  true,
				"next_turn_id":      12,
				"next_turn_label":   "19",
			}), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/games/olympia/turns/18/archive":
			return jsonResponse(http.StatusOK, map[string]any{
				"turn": map[string]any{"id": 11, "label": "18", "state": "archived"},
			}), nil
		default:
			return jsonResponse(http.StatusNotFound, map[string]string{"error": "unexpected path " + r.Method + " " + r.URL.RequestURI()}), nil
		}
	})

	who, err := c.WhoAmI(ctx)
	if err != nil || who.Version != "0.11.0" || who.Account.Email != "gm@example.com" || who.Token.GameSlug != "olympia" {
		t.Fatalf("WhoAmI = (%+v, %v)", who, err)
	}
	if lastAuth != "Bearer pbem_test_token" {
		t.Errorf("Authorization = %q, want Bearer pbem_test_token", lastAuth)
	}

	games, err := c.Games(ctx)
	if err != nil || len(games) != 1 || games[0].SubmittedPositions != 3 {
		t.Fatalf("Games = (%+v, %v)", games, err)
	}

	turnsResp, err := c.Turns(ctx, "olympia")
	if err != nil || len(turnsResp.Turns) != 1 || turnsResp.Turns[0].Label != "Spring 1901" {
		t.Fatalf("Turns = (%+v, %v)", turnsResp, err)
	}

	// Explicit turn label containing space must be URL-path-escaped.
	td, err := c.TurnDetail(ctx, "olympia", "Spring 1901")
	if err != nil || td.Turn.ID != 10 || len(td.Submissions) != 1 || td.Submissions[0].Position != "104" {
		t.Fatalf("TurnDetail(Spring 1901) = (%+v, %v)", td, err)
	}
	// Empty turn defaults to "current".
	tdCur, err := c.TurnDetail(ctx, "olympia", "")
	if err != nil || tdCur.Turn.Label != "17" {
		t.Fatalf("TurnDetail('') = (%+v, %v)", tdCur, err)
	}

	created, err := c.CreateTurn(ctx, "olympia", "18", "2026-12-11T18:00:00Z")
	if err != nil || created.ID != 11 || created.State != "draft" {
		t.Fatalf("CreateTurn = (%+v, %v)", created, err)
	}
	if lastContentType != "application/json" || !strings.Contains(string(lastBody), `"deadline_at":"2026-12-11T18:00:00Z"`) {
		t.Errorf("CreateTurn request ct=%q body=%s", lastContentType, lastBody)
	}

	opened, err := c.OpenTurn(ctx, "olympia", "18")
	if err != nil || opened.State != "open" {
		t.Fatalf("OpenTurn = (%+v, %v)", opened, err)
	}

	locked, err := c.LockTurn(ctx, "olympia", "")
	if err != nil || locked.State != "locked" || lastPath != "/api/v1/games/olympia/turns/current/lock" {
		t.Fatalf("LockTurn = (%+v, %v) path=%s", locked, err, lastPath)
	}

	reopened, err := c.ReopenTurn(ctx, "olympia", "18", "late player")
	if err != nil || reopened.State != "open" || !strings.Contains(string(lastBody), `"reason":"late player"`) {
		t.Fatalf("ReopenTurn = (%+v, %v) body=%s", reopened, err, lastBody)
	}

	pub, err := c.PublishTurn(ctx, "olympia", "", true)
	if err != nil || !pub.NextTurnOpened || pub.NextTurnLabel != "19" || pub.PublishedReports != 5 {
		t.Fatalf("PublishTurn = (%+v, %v)", pub, err)
	}
	if !strings.Contains(string(lastBody), `"open_next":true`) {
		t.Errorf("PublishTurn body = %s", lastBody)
	}

	archived, err := c.ArchiveTurn(ctx, "olympia", "18")
	if err != nil || archived.State != "archived" || lastMethod != http.MethodPost {
		t.Fatalf("ArchiveTurn = (%+v, %v)", archived, err)
	}
}

func TestErrorDecodingFallbacks(t *testing.T) {
	ctx := t.Context()

	cases := []struct {
		name    string
		resp    *http.Response
		wantMsg string
	}{
		{
			name: "plain text error",
			resp: &http.Response{
				StatusCode: http.StatusBadGateway,
				Status:     "502 Bad Gateway",
				Body:       io.NopCloser(strings.NewReader("upstream down\n")),
			},
			wantMsg: "upstream down",
		},
		{
			name: "empty body falls back to status",
			resp: &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Status:     "503 Service Unavailable",
				Body:       io.NopCloser(strings.NewReader("")),
			},
			wantMsg: "503 Service Unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
				return tc.resp, nil
			})
			_, err := c.WhoAmI(ctx)
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want *APIError", err)
			}
			if apiErr.Status != tc.resp.StatusCode || apiErr.Message != tc.wantMsg {
				t.Errorf("APIError = (%d, %q), want (%d, %q)", apiErr.Status, apiErr.Message, tc.resp.StatusCode, tc.wantMsg)
			}
		})
	}
}

func TestExportOrders(t *testing.T) {
	ctx := t.Context()
	payload := []byte("PK\x05\x06" + strings.Repeat("\x00", 18))

	t.Run("explicit outPath creates parent dirs and writes atomically", func(t *testing.T) {
		c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/v1/games/olympia/turns/current/orders.zip" {
				t.Errorf("unexpected path %s", r.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Disposition": []string{`attachment; filename="olympia-turn-017-orders.zip"`}},
				Body:       io.NopCloser(bytes.NewReader(payload)),
			}, nil
		})
		out := filepath.Join(t.TempDir(), "nested", "orders.zip")
		writtenPath, n, err := c.ExportOrders(ctx, "olympia", "", out)
		if err != nil || writtenPath != out || n != int64(len(payload)) {
			t.Fatalf("ExportOrders = (%q, %d, %v)", writtenPath, n, err)
		}
		got, err := os.ReadFile(out)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("written bytes mismatch: err=%v len=%d", err, len(got))
		}
	})

	t.Run("empty outPath sanitizes traversal Content-Disposition filename", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Disposition": []string{`attachment; filename="../../escape.zip"`}},
				Body:       io.NopCloser(bytes.NewReader(payload)),
			}, nil
		})
		writtenPath, _, err := c.ExportOrders(ctx, "olympia", "17", "")
		if err != nil {
			t.Fatal(err)
		}
		if writtenPath != "escape.zip" {
			t.Errorf("writtenPath = %q, want escape.zip (sanitized basename)", writtenPath)
		}
		if _, err := os.Stat(filepath.Join(dir, "escape.zip")); err != nil {
			t.Errorf("expected escape.zip in working directory: %v", err)
		}
	})

	t.Run("empty outPath without Content-Disposition falls back to default name", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(bytes.NewReader(payload)),
			}, nil
		})
		writtenPath, _, err := c.ExportOrders(ctx, "olympia", "17", "")
		if err != nil {
			t.Fatal(err)
		}
		if writtenPath != "olympia-turn-17-orders.zip" {
			t.Errorf("writtenPath = %q, want olympia-turn-17-orders.zip", writtenPath)
		}
	})

	t.Run("non-2xx returns APIError without creating file", func(t *testing.T) {
		c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusForbidden, map[string]string{"error": "wrong scope"}), nil
		})
		out := filepath.Join(t.TempDir(), "should-not-exist.zip")
		_, _, err := c.ExportOrders(ctx, "olympia", "17", out)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("err = %v, want 403 APIError", err)
		}
		if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
			t.Errorf("expected output file not to be created, stat err = %v", statErr)
		}
	})
}

func TestImportReports(t *testing.T) {
	ctx := t.Context()
	archivePath := filepath.Join(t.TempDir(), "reports.zip")
	archiveBytes := []byte("PK\x05\x06" + strings.Repeat("\x00", 18))
	if err := os.WriteFile(archivePath, archiveBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("dry run sends query param and zip body", func(t *testing.T) {
		var gotURI, gotCT string
		var gotLen int64
		var gotBody []byte
		c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
			gotURI = r.URL.RequestURI()
			gotCT = r.Header.Get("Content-Type")
			gotLen = r.ContentLength
			gotBody, _ = io.ReadAll(r.Body)
			return jsonResponse(http.StatusOK, map[string]any{
				"dry_run":           true,
				"matched_positions": 2,
				"active_positions":  2,
				"private_files":     4,
				"shared_files":      1,
			}), nil
		})
		res, err := c.ImportReports(ctx, "olympia", "", archivePath, true)
		if err != nil || !res.DryRun || res.MatchedPositions != 2 || res.PrivateFiles != 4 {
			t.Fatalf("ImportReports(dryRun=true) = (%+v, %v)", res, err)
		}
		if gotURI != "/api/v1/games/olympia/turns/current/reports/import?dry_run=1" {
			t.Errorf("URI = %q", gotURI)
		}
		if gotCT != "application/zip" || gotLen != int64(len(archiveBytes)) || !bytes.Equal(gotBody, archiveBytes) {
			t.Errorf("upload ct=%q len=%d bodyLen=%d", gotCT, gotLen, len(gotBody))
		}
	})

	t.Run("validation failure decodes issues into APIError", func(t *testing.T) {
		c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnprocessableEntity, map[string]any{
				"error": "report archive validation failed",
				"issues": []map[string]string{
					{"path": "reports/999/report.txt", "issue": "unknown position"},
				},
			}), nil
		})
		_, err := c.ImportReports(ctx, "olympia", "17", archivePath, false)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity || len(apiErr.Issues) != 1 {
			t.Fatalf("err = %v, want 422 APIError with 1 issue", err)
		}
	})

	t.Run("missing archive file returns error", func(t *testing.T) {
		c := newTestClient(t, func(r *http.Request) (*http.Response, error) {
			t.Fatal("should not have sent HTTP request for missing file")
			return nil, nil
		})
		if _, err := c.ImportReports(ctx, "olympia", "17", filepath.Join(t.TempDir(), "missing.zip"), false); err == nil {
			t.Fatal("expected error for missing archive file")
		}
	})
}
