// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package apiclient provides a Go client for the PBeM Exchange /api/v1/ HTTP
// API, used by cmd/pbem and automated game-engine scripts (goals.md §11).
package apiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client calls a pbemd server's /api/v1/ endpoints using a Bearer API token.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// New returns a Client configured for baseURL and bearer token.
func New(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:   strings.TrimSpace(token),
		HTTP:    &http.Client{Timeout: 2 * time.Minute},
	}
}

// ImportIssue is one validation error reported by the server for a report ZIP.
type ImportIssue struct {
	Path  string `json:"path"`
	Issue string `json:"issue"`
}

// APIError is returned when the server answers with a non-2xx status code.
type APIError struct {
	Status  int
	Message string
	Issues  []ImportIssue
}

func (e *APIError) Error() string {
	if len(e.Issues) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "%s (HTTP %d):", e.Message, e.Status)
		for _, iss := range e.Issues {
			fmt.Fprintf(&b, "\n  - %s: %s", iss.Path, iss.Issue)
		}
		return b.String()
	}
	if e.Message != "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

type WhoAmI struct {
	Version string `json:"version"`
	Account struct {
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
	} `json:"account"`
	Token struct {
		Label    string `json:"label"`
		Prefix   string `json:"prefix"`
		Scope    string `json:"scope"`
		GameID   int64  `json:"game_id,omitempty"`
		GameSlug string `json:"game_slug,omitempty"`
	} `json:"token"`
}

type Turn struct {
	ID          int64  `json:"id"`
	GameID      int64  `json:"game_id"`
	Sequence    int64  `json:"sequence"`
	Label       string `json:"label"`
	State       string `json:"state"`
	DeadlineAt  string `json:"deadline_at,omitempty"`
	CreatedAt   string `json:"created_at"`
	OpenedAt    string `json:"opened_at,omitempty"`
	LockedAt    string `json:"locked_at,omitempty"`
	PublishedAt string `json:"published_at,omitempty"`
	ArchivedAt  string `json:"archived_at,omitempty"`
}

type GameSummary struct {
	ID                 int64  `json:"id"`
	Slug               string `json:"slug"`
	Name               string `json:"name"`
	AcceptLateOrders   bool   `json:"accept_late_orders"`
	CurrentTurn        *Turn  `json:"current_turn,omitempty"`
	ExpectedPositions  int    `json:"expected_positions"`
	SubmittedPositions int    `json:"submitted_positions"`
	StagedReports      int    `json:"staged_reports"`
}

type GameRef struct {
	ID   int64  `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type TurnsResponse struct {
	Game  GameRef `json:"game"`
	Turns []Turn  `json:"turns"`
}

type SubmissionStatus struct {
	Position    string `json:"position"`
	DisplayName string `json:"display_name,omitempty"`
	Submitted   bool   `json:"submitted"`
	FileCount   int    `json:"file_count"`
}

type TurnSummary struct {
	ExpectedPositions int `json:"expected_positions"`
	Submitted         int `json:"submitted"`
	Missing           int `json:"missing"`
	StagedPrivate     int `json:"staged_private"`
	StagedShared      int `json:"staged_shared"`
	PublishedFiles    int `json:"published_files"`
}

type TurnDetailResponse struct {
	Game        GameRef            `json:"game"`
	Turn        Turn               `json:"turn"`
	Summary     TurnSummary        `json:"summary"`
	Submissions []SubmissionStatus `json:"submissions"`
}

type PublishResponse struct {
	Turn             Turn   `json:"turn"`
	PublishedReports int    `json:"published_reports"`
	NextTurnOpened   bool   `json:"next_turn_opened"`
	NextTurnID       int64  `json:"next_turn_id,omitempty"`
	NextTurnLabel    string `json:"next_turn_label,omitempty"`
}

type ImportReportsResponse struct {
	DryRun           bool `json:"dry_run"`
	Staged           bool `json:"staged,omitempty"`
	MatchedPositions int  `json:"matched_positions,omitempty"`
	ActivePositions  int  `json:"active_positions,omitempty"`
	Recipients       int  `json:"recipients,omitempty"`
	PrivateFiles     int  `json:"private_files"`
	SharedFiles      int  `json:"shared_files"`
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Request, error) {
	if c.BaseURL == "" {
		return nil, errors.New("apiclient: server URL is required")
	}
	if c.Token == "" {
		return nil, errors.New("apiclient: API token is required")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req, nil
}

func decodeError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var payload struct {
		Error  string        `json:"error"`
		Issues []ImportIssue `json:"issues"`
	}
	_ = json.Unmarshal(body, &payload)
	msg := payload.Error
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if msg == "" {
		msg = resp.Status
	}
	return &APIError{Status: resp.StatusCode, Message: msg, Issues: payload.Issues}
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	var ct string
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
		ct = "application/json"
	}
	req, err := c.newRequest(ctx, method, path, body, ct)
	if err != nil {
		return err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) WhoAmI(ctx context.Context) (WhoAmI, error) {
	var out WhoAmI
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/whoami", nil, &out)
	return out, err
}

func (c *Client) Games(ctx context.Context) ([]GameSummary, error) {
	var out struct {
		Games []GameSummary `json:"games"`
	}
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/games", nil, &out)
	return out.Games, err
}

func (c *Client) Turns(ctx context.Context, game string) (TurnsResponse, error) {
	var out TurnsResponse
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns"
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) TurnDetail(ctx context.Context, game, turn string) (TurnDetailResponse, error) {
	if turn == "" {
		turn = "current"
	}
	var out TurnDetailResponse
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn)
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) CreateTurn(ctx context.Context, game, label, deadlineRFC3339 string) (Turn, error) {
	var out struct {
		Turn Turn `json:"turn"`
	}
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns"
	err := c.doJSON(ctx, http.MethodPost, path, map[string]string{
		"label":       label,
		"deadline_at": deadlineRFC3339,
	}, &out)
	return out.Turn, err
}

func (c *Client) OpenTurn(ctx context.Context, game, turn string) (Turn, error) {
	var out struct {
		Turn Turn `json:"turn"`
	}
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn) + "/open"
	err := c.doJSON(ctx, http.MethodPost, path, nil, &out)
	return out.Turn, err
}

func (c *Client) LockTurn(ctx context.Context, game, turn string) (Turn, error) {
	if turn == "" {
		turn = "current"
	}
	var out struct {
		Turn Turn `json:"turn"`
	}
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn) + "/lock"
	err := c.doJSON(ctx, http.MethodPost, path, nil, &out)
	return out.Turn, err
}

func (c *Client) ReopenTurn(ctx context.Context, game, turn, reason string) (Turn, error) {
	var out struct {
		Turn Turn `json:"turn"`
	}
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn) + "/reopen"
	err := c.doJSON(ctx, http.MethodPost, path, map[string]string{"reason": reason}, &out)
	return out.Turn, err
}

func (c *Client) PublishTurn(ctx context.Context, game, turn string, openNext bool) (PublishResponse, error) {
	if turn == "" {
		turn = "current"
	}
	var out PublishResponse
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn) + "/publish"
	err := c.doJSON(ctx, http.MethodPost, path, map[string]bool{"open_next": openNext}, &out)
	return out, err
}

func (c *Client) ArchiveTurn(ctx context.Context, game, turn string) (Turn, error) {
	var out struct {
		Turn Turn `json:"turn"`
	}
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn) + "/archive"
	err := c.doJSON(ctx, http.MethodPost, path, nil, &out)
	return out.Turn, err
}

// ExportOrders downloads the bulk order ZIP archive for game/turn and writes it
// atomically to outPath. If outPath is empty, it uses the server's suggested
// filename in the current working directory. It returns the written path and byte count.
func (c *Client) ExportOrders(ctx context.Context, game, turn, outPath string) (string, int64, error) {
	if turn == "" {
		turn = "current"
	}
	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn) + "/orders.zip"
	req, err := c.newRequest(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Accept", "application/zip, application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, decodeError(resp)
	}

	target := outPath
	if target == "" {
		if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
			target = filepath.Base(params["filename"])
		}
		if target == "" || target == "." || target == "/" {
			target = fmt.Sprintf("%s-turn-%s-orders.zip", game, turn)
		}
	}

	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(dir, ".pbem-orders-*.tmp")
	if err != nil {
		return "", 0, err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	n, err := io.Copy(tmp, resp.Body)
	if err != nil {
		cleanup()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, err
	}
	return target, n, nil
}

// ImportReports uploads a report ZIP archive to a locked turn. When dryRun is
// true, the server validates the archive without staging any files.
func (c *Client) ImportReports(ctx context.Context, game, turn, archivePath string, dryRun bool) (ImportReportsResponse, error) {
	if turn == "" {
		turn = "current"
	}
	fh, err := os.Open(archivePath)
	if err != nil {
		return ImportReportsResponse{}, err
	}
	defer func() { _ = fh.Close() }()

	path := "/api/v1/games/" + url.PathEscape(game) + "/turns/" + url.PathEscape(turn) + "/reports/import"
	if dryRun {
		path += "?dry_run=1"
	}
	req, err := c.newRequest(ctx, http.MethodPost, path, fh, "application/zip")
	if err != nil {
		return ImportReportsResponse{}, err
	}
	if st, err := fh.Stat(); err == nil {
		req.ContentLength = st.Size()
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return ImportReportsResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ImportReportsResponse{}, decodeError(resp)
	}
	var out ImportReportsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return ImportReportsResponse{}, err
	}
	return out, nil
}
