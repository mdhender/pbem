// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdhender/pbem/internal/apiclient"
	"github.com/mdhender/pbem/internal/auth"
)

func TestAuthenticatedAPIAndPolishEndToEnd(t *testing.T) {
	s := newSite(t)
	ctx := t.Context()

	// 1. Bootstrap admin, GM, and player.
	adminB := s.browser()
	p := adminB.post("/invitations/accept",
		"token", s.invite("api-admin@example.com", true),
		"display_name", "API Admin", "password", "password123", "confirm", "password123")
	if p.status != http.StatusOK {
		t.Fatalf("admin accept = %d", p.status)
	}

	// Update default invitation lifetime to 12 days and verify GM invite form picks it up!
	p = adminB.post("/admin/settings",
		"site_name", "PBeM Exchange", "invitation_lifetime_days", "12", "reset_lifetime_minutes", "60")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=site-settings-saved") {
		t.Fatalf("settings update = %d %s", p.status, p.path)
	}

	// Admin creates two games and assigns GM to both.
	adminB.post("/admin/games/new", "name", "Olympia G4", "slug", "olympia-g4")
	adminB.post("/admin/games/new", "name", "Westmarch", "slug", "westmarch")

	// Admin invites GM and tests one-click admin invitation reissue!
	p = adminB.post("/admin/invitations", "email", "api-gm@example.com", "days", "7")
	if p.status != http.StatusOK {
		t.Fatalf("create gm site invite = %d", p.status)
	}
	invs, err := s.auth.Invitations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var gmInvID int64
	for _, inv := range invs {
		if inv.Email == "api-gm@example.com" {
			gmInvID = inv.ID
			break
		}
	}
	p = adminB.post("/admin/invitations/reissue", "id", strings.TrimSpace(int64Str(gmInvID)))
	if p.status != http.StatusOK || !strings.Contains(p.body, "Invitation reissued") {
		t.Fatalf("admin reissue invite = %d", p.status)
	}
	reissuedGMTok := tokenOf(t, p.body)

	gmB := s.browser()
	p = gmB.post("/invitations/accept",
		"token", reissuedGMTok,
		"display_name", "API GM", "password", "password123", "confirm", "password123")
	if p.status != http.StatusOK || !strings.HasPrefix(p.path, "/dashboard") {
		t.Fatalf("gm accept reissued invite = %d %s", p.status, p.path)
	}

	adminB.post("/admin/roles/gamemasters/assign", "game_id", "1", "email", "api-gm@example.com")
	adminB.post("/admin/roles/gamemasters/assign", "game_id", "2", "email", "api-gm@example.com")

	// Verify GM invite form defaults to site setting (12 days) and supports GM reissue!
	gmInvPage := gmB.get("/gm/1/players/invite")
	if gmInvPage.status != http.StatusOK || !strings.Contains(gmInvPage.body, `value="12"`) {
		t.Fatalf("gm invite form missing default 12 days: %d", gmInvPage.status)
	}
	p = gmB.post("/gm/1/players/invite",
		"email", "api-player@example.com", "identifier", "104", "display_name", "House 104", "days", "12")
	if p.status != http.StatusOK {
		t.Fatalf("gm invite player = %d", p.status)
	}
	// Find player invitation ID and reissue via GM endpoint.
	invs, _ = s.auth.Invitations(ctx)
	var playerInvID int64
	for _, inv := range invs {
		if inv.Email == "api-player@example.com" {
			playerInvID = inv.ID
			break
		}
	}
	p = gmB.post("/gm/1/invitations/reissue", "id", int64Str(playerInvID))
	if p.status != http.StatusOK || !strings.Contains(p.body, "Invitation reissued") {
		t.Fatalf("gm reissue player invite = %d", p.status)
	}
	playerTok := tokenOf(t, p.body)

	playerB := s.browser()
	p = playerB.post("/invitations/accept",
		"token", playerTok,
		"display_name", "API Player", "password", "password123", "confirm", "password123")
	if p.status != http.StatusOK || !strings.HasPrefix(p.path, "/dashboard") {
		t.Fatalf("player accept reissued invite = %d %s", p.status, p.path)
	}

	// 2. GM creates a game-scoped API token (scoped to olympia-g4) via /account/tokens.
	tokPage := gmB.get("/account/tokens")
	if tokPage.status != http.StatusOK || !strings.Contains(tokPage.body, "Olympia G4") {
		t.Fatalf("GET /account/tokens = %d", tokPage.status)
	}
	p = gmB.post("/account/tokens", "label", "Olympia engine", "game_id", "1", "days", "30")
	if p.status != http.StatusOK || !strings.Contains(p.body, "pbem_") {
		t.Fatalf("POST /account/tokens = %d", p.status)
	}
	secret := extractAPIToken(t, p.body)

	// 3. Session cookies must NEVER authenticate /api/v1/ endpoints; missing bearer returns 401.
	noBearer := gmB.get("/api/v1/whoami")
	if noBearer.status != http.StatusUnauthorized {
		t.Fatalf("cookie-only /api/v1/whoami = %d, want 401", noBearer.status)
	}

	// 4. Exercise full automated GM turn cycle through internal/apiclient!
	client := apiclient.New(s.url, secret)

	me, err := client.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	if me.Account.Email != "api-gm@example.com" || me.Token.GameSlug != "olympia-g4" {
		t.Fatalf("WhoAmI = %+v", me)
	}

	// Scoped token sees only olympia-g4 and gets 403 on westmarch!
	games, err := client.Games(ctx)
	if err != nil {
		t.Fatalf("Games: %v", err)
	}
	if len(games) != 1 || games[0].Slug != "olympia-g4" {
		t.Fatalf("scoped Games = %+v, want only olympia-g4", games)
	}
	if _, err := client.Turns(ctx, "westmarch"); err == nil {
		t.Fatalf("scoped token accessed westmarch unexpectedly")
	} else {
		var apiErr *apiclient.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("westmarch error = %v, want 403 APIError", err)
		}
	}

	// Create Turn 1 and open it via API.
	turn1, err := client.CreateTurn(ctx, "olympia-g4", "1", "2026-12-04T18:00:00Z")
	if err != nil || turn1.State != "draft" {
		t.Fatalf("CreateTurn = %+v, %v", turn1, err)
	}
	turn1, err = client.OpenTurn(ctx, "olympia-g4", "1")
	if err != nil || turn1.State != "open" {
		t.Fatalf("OpenTurn = %+v, %v", turn1, err)
	}

	// Player uploads orders via web UI.
	p = playerB.postFiles("/games/1/orders", map[string]string{"position_id": "1", "turn_id": int64Str(turn1.ID)}, "files", []uploadFile{
		{name: "orders.txt", data: "move 104 north\n"},
	})
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=orders-uploaded") {
		t.Fatalf("player upload orders = %d %s", p.status, p.path)
	}

	// API checks turn status, locks turn, exports orders ZIP, verifies manifest & contents.
	detail, err := client.TurnDetail(ctx, "olympia-g4", "current")
	if err != nil || detail.Summary.Submitted != 1 || detail.Summary.ExpectedPositions != 1 {
		t.Fatalf("TurnDetail = %+v, %v", detail, err)
	}
	locked, err := client.LockTurn(ctx, "olympia-g4", "current")
	if err != nil || locked.State != "locked" {
		t.Fatalf("LockTurn = %+v, %v", locked, err)
	}

	ordersZip := filepath.Join(t.TempDir(), "orders.zip")
	writtenPath, n, err := client.ExportOrders(ctx, "olympia-g4", "current", ordersZip)
	if err != nil || writtenPath != ordersZip || n == 0 {
		t.Fatalf("ExportOrders = %q %d %v", writtenPath, n, err)
	}
	zr, err := zip.OpenReader(ordersZip)
	if err != nil {
		t.Fatal(err)
	}
	var gotOrder string
	var gotManifest bool
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(rc)
		_ = rc.Close()
		if strings.HasSuffix(zf.Name, "/orders/104/orders.txt") {
			gotOrder = string(raw)
		}
		if strings.HasSuffix(zf.Name, "/manifest.json") {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err == nil {
				gotManifest = true
			}
		}
	}
	_ = zr.Close()
	if gotOrder != "move 104 north\n" || !gotManifest {
		t.Fatalf("exported ZIP missing order or manifest: order=%q manifest=%v", gotOrder, gotManifest)
	}

	// Build a report ZIP: first test invalid position (422 with structured issues), then dry-run, then real import.
	badZip := writeTempZIP(t, map[string]string{"reports/999/report.txt": "bad"})
	if _, err := client.ImportReports(ctx, "olympia-g4", "current", badZip, false); err == nil {
		t.Fatalf("bad report ZIP unexpectedly succeeded")
	} else {
		var apiErr *apiclient.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity || len(apiErr.Issues) == 0 {
			t.Fatalf("bad report ZIP err = %v, want 422 with issues", err)
		}
	}

	goodZip := writeTempZIP(t, map[string]string{
		"reports/104/report.txt": "Turn 1 report for House 104\n",
		"shared/news.txt":        "Turn 1 gazette\n",
	})
	dryRes, err := client.ImportReports(ctx, "olympia-g4", "current", goodZip, true)
	if err != nil || !dryRes.DryRun || dryRes.PrivateFiles != 1 || dryRes.SharedFiles != 1 {
		t.Fatalf("dry-run ImportReports = %+v, %v", dryRes, err)
	}
	stageRes, err := client.ImportReports(ctx, "olympia-g4", "current", goodZip, false)
	if err != nil || !stageRes.Staged || stageRes.Recipients != 1 || stageRes.PrivateFiles != 1 || stageRes.SharedFiles != 1 {
		t.Fatalf("real ImportReports = %+v, %v", stageRes, err)
	}

	// Publish turn 1 and atomically open turn 2!
	pubRes, err := client.PublishTurn(ctx, "olympia-g4", "current", true)
	if err != nil || pubRes.PublishedReports != 2 || !pubRes.NextTurnOpened || pubRes.NextTurnLabel != "2" {
		t.Fatalf("PublishTurn = %+v, %v", pubRes, err)
	}

	// Archive turn 1 via API.
	arch, err := client.ArchiveTurn(ctx, "olympia-g4", "1")
	if err != nil || arch.State != "archived" {
		t.Fatalf("ArchiveTurn = %+v, %v", arch, err)
	}

	// 5. Admin API token NEVER grants implicit GM rights!
	adminSecret, _, err := s.auth.CreateAPIToken(ctx, auth.NewAPIToken{
		AccountID: 1, Label: "Admin token", Days: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	adminClient := apiclient.New(s.url, adminSecret)
	if _, err := adminClient.Turns(ctx, "olympia-g4"); err == nil {
		t.Fatalf("admin token unexpectedly accessed GM turns endpoint")
	} else {
		var apiErr *apiclient.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("admin token error = %v, want 403", err)
		}
	}

	// 6. Suspending the GM account immediately revokes their API token!
	p = adminB.post("/admin/accounts/2",
		"email", "api-gm@example.com", "display_name", "API GM", "status", "suspended")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=account-suspended") {
		t.Fatalf("suspend gm = %d %s", p.status, p.path)
	}
	if _, err := client.WhoAmI(ctx); err == nil {
		t.Fatalf("suspended account's API token still worked")
	} else {
		var apiErr *apiclient.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
			t.Fatalf("suspended token error = %v, want 401", err)
		}
	}
}

func TestAPIAuthRateLimit(t *testing.T) {
	s := newSite(t)
	ctx := t.Context()

	s.signUp("rl-admin@example.com", "Admin", "admin password", true)
	adminB := s.browser()
	adminB.post("/login", "email", "rl-admin@example.com", "password", "admin password").want(t, http.StatusOK, "/dashboard")
	p := adminB.post("/account/tokens", "label", "valid", "game_id", "", "days", "30")
	validToken := extractAPIToken(t, p.body)

	doReq := func(ip, authHeader string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url+"/api/v1/whoami", nil)
		if err != nil {
			t.Fatal(err)
		}
		if ip != "" {
			req.Header.Set("X-Forwarded-For", ip)
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 20 failed auth attempts from one IP hit 401; the 21st is rate-limited (429),
	// even if it carries a valid Bearer token.
	for i := range 20 {
		resp := doReq("203.0.113.10", "Bearer pbem_wrong_token")
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, resp.StatusCode)
		}
	}
	resp := doReq("203.0.113.10", "Bearer "+validToken)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("21st attempt status = %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Errorf("expected Retry-After header on 429 response")
	}

	// A different client IP is unaffected, and a successful auth resets its counter.
	resp = doReq("203.0.113.11", "Bearer pbem_wrong_token")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("other IP bad token = %d, want 401", resp.StatusCode)
	}
	resp = doReq("203.0.113.11", "Bearer "+validToken)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("other IP valid token = %d, want 200", resp.StatusCode)
	}
}

func int64Str(v int64) string {
	var buf [32]byte
	i := len(buf)
	if v == 0 {
		return "0"
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func extractAPIToken(t *testing.T, html string) string {
	t.Helper()
	idx := strings.Index(html, "pbem_")
	if idx < 0 {
		t.Fatalf("no pbem_ token found in page")
	}
	end := idx
	for end < len(html) && html[end] != '"' && html[end] != '<' && html[end] != ' ' && html[end] != '\n' {
		end++
	}
	return html[idx:end]
}

func writeTempZIP(t *testing.T, entries map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "reports.zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
