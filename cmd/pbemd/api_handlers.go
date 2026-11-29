// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/store"
	"github.com/mdhender/pbem/internal/turns"
)

type apiPrincipal struct {
	account auth.Account
	token   auth.APIToken
}

type apiPrincipalKey struct{}

func apiUser(r *http.Request) *apiPrincipal {
	p, _ := r.Context().Value(apiPrincipalKey{}).(*apiPrincipal)
	return p
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		log.Printf("pbemd: api marshal: %v", err)
		http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
		return
	}
	raw = append(raw, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeAPIError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// apiAuth authenticates /api/v1/ endpoints using an Authorization: Bearer
// personal access token. Browser session cookies are never accepted here.
// Repeated failed attempts from a client IP are rate-limited.
func (s *server) apiAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if s.apiAuthFails.blocked(ip) {
			w.Header().Set("Retry-After", "900")
			writeAPIError(w, http.StatusTooManyRequests, "too many failed authentication attempts; wait a few minutes and try again")
			return
		}
		hdr := strings.TrimSpace(r.Header.Get("Authorization"))
		scheme, rawToken, ok := strings.Cut(hdr, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(rawToken) == "" {
			s.apiAuthFails.add(ip)
			w.Header().Set("WWW-Authenticate", `Bearer realm="pbem"`)
			writeAPIError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}
		acct, tok, err := s.auth.AuthenticateAPIToken(r.Context(), strings.TrimSpace(rawToken))
		if errors.Is(err, auth.ErrNotFound) {
			s.apiAuthFails.add(ip)
			w.Header().Set("WWW-Authenticate", `Bearer realm="pbem"`)
			writeAPIError(w, http.StatusUnauthorized, "invalid, expired, or revoked API token")
			return
		}
		if err != nil {
			log.Printf("pbemd: api auth: %v", err)
			writeAPIError(w, http.StatusInternalServerError, "authentication error")
			return
		}
		s.apiAuthFails.reset(ip)
		p := &apiPrincipal{account: acct, token: tok}
		r = r.WithContext(context.WithValue(r.Context(), apiPrincipalKey{}, p))
		next(w, r)
	}
}

// resolveAPIGame resolves {game} (either numeric ID or slug) and enforces both
// token game scope and active gamemaster membership.
func (s *server) resolveAPIGame(r *http.Request) (gameID int64, slug, name string, status int, errMsg string) {
	ref := strings.TrimSpace(r.PathValue("game"))
	if ref == "" {
		return 0, "", "", http.StatusNotFound, "game not found"
	}
	p := apiUser(r)

	var found bool
	var isGM bool
	err := s.db.Do(r.Context(), func(conn *sqlite.Conn) error {
		var query string
		var arg any
		if id, err := strconv.ParseInt(ref, 10, 64); err == nil && id > 0 {
			query = `SELECT id, slug, name FROM games WHERE id = ?1`
			arg = id
		} else {
			query = `SELECT id, slug, name FROM games WHERE slug = ?1`
			arg = ref
		}
		if err := store.Query(conn, query, func(stmt *sqlite.Stmt) error {
			gameID = stmt.ColumnInt64(0)
			slug = stmt.ColumnText(1)
			name = stmt.ColumnText(2)
			found = true
			return nil
		}, arg); err != nil {
			return err
		}
		if !found {
			return nil
		}
		return store.Query(conn,
			`SELECT 1 FROM memberships
			  WHERE game_id = ?1 AND account_id = ?2
			    AND role = 'gamemaster' AND status = 'active'`,
			func(stmt *sqlite.Stmt) error { isGM = true; return nil },
			gameID, p.account.ID)
	})
	if err != nil {
		log.Printf("pbemd: api resolve game %q: %v", ref, err)
		return 0, "", "", http.StatusInternalServerError, "could not look up game"
	}
	if !found {
		return 0, "", "", http.StatusNotFound, "game not found"
	}
	if p.token.GameID != 0 && p.token.GameID != gameID {
		return 0, "", "", http.StatusForbidden, "this API token is scoped to a different game"
	}
	if !isGM {
		return 0, "", "", http.StatusForbidden, "you are not an active gamemaster for this game"
	}
	return gameID, slug, name, 0, ""
}

// resolveAPITurn resolves {turn}: "current" selects the active/latest turn,
// numeric values match turn ID first then sequence, and other strings match
// turn label (case-insensitive).
func (s *server) resolveAPITurn(r *http.Request, gameID int64) (turnID int64, status int, errMsg string) {
	ref := strings.TrimSpace(r.PathValue("turn"))
	if ref == "" {
		return 0, http.StatusNotFound, "turn not found"
	}
	p := apiUser(r)

	if strings.EqualFold(ref, "current") {
		dash, err := s.turnSvc.Dashboard(r.Context(), p.account.ID, gameID)
		if err != nil {
			st, msg := s.apiTurnErr(err)
			return 0, st, msg
		}
		if dash.CurrentTurn == nil {
			return 0, http.StatusNotFound, "this game has no turns yet"
		}
		return dash.CurrentTurn.ID, 0, ""
	}

	var found bool
	err := s.db.Do(r.Context(), func(conn *sqlite.Conn) error {
		if n, err := strconv.ParseInt(ref, 10, 64); err == nil && n > 0 {
			if err := store.Query(conn,
				`SELECT id FROM turns WHERE game_id = ?1 AND id = ?2`,
				func(stmt *sqlite.Stmt) error { turnID = stmt.ColumnInt64(0); found = true; return nil },
				gameID, n); err != nil {
				return err
			}
			if found {
				return nil
			}
			if err := store.Query(conn,
				`SELECT id FROM turns WHERE game_id = ?1 AND sequence = ?2`,
				func(stmt *sqlite.Stmt) error { turnID = stmt.ColumnInt64(0); found = true; return nil },
				gameID, n); err != nil {
				return err
			}
			if found {
				return nil
			}
		}
		return store.Query(conn,
			`SELECT id FROM turns WHERE game_id = ?1 AND lower(label) = lower(?2) ORDER BY sequence DESC LIMIT 1`,
			func(stmt *sqlite.Stmt) error { turnID = stmt.ColumnInt64(0); found = true; return nil },
			gameID, ref)
	})
	if err != nil {
		log.Printf("pbemd: api resolve turn %q: %v", ref, err)
		return 0, http.StatusInternalServerError, "could not look up turn"
	}
	if !found {
		return 0, http.StatusNotFound, "turn not found"
	}
	return turnID, 0, ""
}

func (s *server) apiTurnErr(err error) (int, string) {
	switch {
	case errors.Is(err, turns.ErrForbidden), errors.Is(err, files.ErrForbidden):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, turns.ErrNotFound), errors.Is(err, files.ErrNotFound):
		return http.StatusNotFound, "not found"
	case errors.Is(err, files.ErrArchiveTooLarge), errors.Is(err, files.ErrFileTooLarge):
		return http.StatusRequestEntityTooLarge, err.Error()
	case errors.Is(err, files.ErrQuotaExceeded):
		return http.StatusUnprocessableEntity, err.Error()
	default:
		if msg, ok := userMessage(err); ok {
			return http.StatusUnprocessableEntity, msg
		}
		log.Printf("pbemd: api error: %v", err)
		return http.StatusInternalServerError, "internal server error"
	}
}

func apiTurnDTO(t turns.Turn) map[string]any {
	m := map[string]any{
		"id":         t.ID,
		"game_id":    t.GameID,
		"sequence":   t.Sequence,
		"label":      t.Label,
		"state":      t.State,
		"created_at": t.CreatedAt.UTC().Format(time.RFC3339),
	}
	if !t.DeadlineAt.IsZero() {
		m["deadline_at"] = t.DeadlineAt.UTC().Format(time.RFC3339)
	}
	if !t.OpenedAt.IsZero() {
		m["opened_at"] = t.OpenedAt.UTC().Format(time.RFC3339)
	}
	if !t.LockedAt.IsZero() {
		m["locked_at"] = t.LockedAt.UTC().Format(time.RFC3339)
	}
	if !t.PublishedAt.IsZero() {
		m["published_at"] = t.PublishedAt.UTC().Format(time.RFC3339)
	}
	if !t.ArchivedAt.IsZero() {
		m["archived_at"] = t.ArchivedAt.UTC().Format(time.RFC3339)
	}
	return m
}

func (s *server) apiWhoAmI(w http.ResponseWriter, r *http.Request) {
	p := apiUser(r)
	resp := map[string]any{
		"version": s.version,
		"account": map[string]any{
			"display_name": p.account.DisplayName,
			"email":        p.account.Email,
		},
		"token": map[string]any{
			"label":  p.token.Label,
			"prefix": p.token.Prefix,
			"scope":  p.token.Scope(),
		},
	}
	if p.token.GameID != 0 {
		resp["token"].(map[string]any)["game_id"] = p.token.GameID
		resp["token"].(map[string]any)["game_slug"] = p.token.GameSlug
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) apiGames(w http.ResponseWriter, r *http.Request) {
	p := apiUser(r)
	games, err := s.auth.ManagedGames(r.Context(), p.account.ID)
	if err != nil {
		log.Printf("pbemd: api games: %v", err)
		writeAPIError(w, http.StatusInternalServerError, "could not list games")
		return
	}
	out := make([]map[string]any, 0, len(games))
	for _, g := range games {
		if p.token.GameID != 0 && p.token.GameID != g.ID {
			continue
		}
		item := map[string]any{
			"id":   g.ID,
			"slug": g.Slug,
			"name": g.Name,
		}
		if dash, err := s.turnSvc.Dashboard(r.Context(), p.account.ID, g.ID); err == nil {
			item["accept_late_orders"] = dash.Game.AcceptLateOrders
			if dash.CurrentTurn != nil {
				item["current_turn"] = apiTurnDTO(*dash.CurrentTurn)
				item["expected_positions"] = dash.Summary.ExpectedPositions
				item["submitted_positions"] = dash.Summary.Submitted
				item["staged_reports"] = dash.Summary.StagedTotal()
			}
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"games": out})
}

func (s *server) apiTurns(w http.ResponseWriter, r *http.Request) {
	gameID, slug, name, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	list, err := s.turnSvc.Turns(r.Context(), apiUser(r).account.ID, gameID)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	out := make([]map[string]any, 0, len(list.Turns))
	for _, t := range list.Turns {
		out = append(out, apiTurnDTO(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"game":  map[string]any{"id": gameID, "slug": slug, "name": name},
		"turns": out,
	})
}

func (s *server) apiTurnCreate(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	var req struct {
		Label      string `json:"label"`
		DeadlineAt string `json:"deadline_at"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	in := turns.TurnInput{Label: req.Label}
	if strings.TrimSpace(req.DeadlineAt) != "" {
		dl, err := time.Parse(time.RFC3339, strings.TrimSpace(req.DeadlineAt))
		if err != nil {
			writeAPIError(w, http.StatusUnprocessableEntity, "deadline_at must be an RFC3339 timestamp (e.g. 2026-12-04T18:00:00Z)")
			return
		}
		in.DeadlineAt = dl.UTC()
	}
	created, err := s.turnSvc.CreateTurn(r.Context(), apiUser(r).account.ID, gameID, in)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"turn": apiTurnDTO(created)})
}

func (s *server) apiTurnDetail(w http.ResponseWriter, r *http.Request) {
	gameID, slug, name, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), apiUser(r).account.ID, gameID, turnID)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	subs := make([]map[string]any, 0, len(detail.Submissions))
	for _, sub := range detail.Submissions {
		subs = append(subs, map[string]any{
			"position":     sub.Identifier,
			"display_name": sub.DisplayName,
			"submitted":    sub.Submitted(),
			"file_count":   sub.FileCount,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"game": map[string]any{"id": gameID, "slug": slug, "name": name},
		"turn": apiTurnDTO(detail.Turn),
		"summary": map[string]any{
			"expected_positions": detail.Summary.ExpectedPositions,
			"submitted":          detail.Summary.Submitted,
			"missing":            detail.Summary.Missing,
			"staged_private":     detail.Summary.StagedPrivate,
			"staged_shared":      detail.Summary.StagedShared,
			"published_files":    detail.Summary.PublishedFiles,
		},
		"submissions": subs,
	})
}

func (s *server) apiTurnOpen(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	if err := s.turnSvc.OpenTurn(r.Context(), apiUser(r).account.ID, gameID, turnID); err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), apiUser(r).account.ID, gameID, turnID)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"turn": apiTurnDTO(detail.Turn)})
}

func (s *server) apiTurnLock(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	if err := s.turnSvc.LockTurn(r.Context(), apiUser(r).account.ID, gameID, turnID); err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), apiUser(r).account.ID, gameID, turnID)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"turn": apiTurnDTO(detail.Turn)})
}

func (s *server) apiTurnReopen(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := s.turnSvc.ReopenTurn(r.Context(), apiUser(r).account.ID, gameID, turnID, req.Reason); err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), apiUser(r).account.ID, gameID, turnID)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"turn": apiTurnDTO(detail.Turn)})
}

func (s *server) apiTurnPublish(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	var req struct {
		OpenNext bool `json:"open_next"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	res, err := s.turnSvc.PublishTurn(r.Context(), apiUser(r).account.ID, gameID, turnID, req.OpenNext)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), apiUser(r).account.ID, gameID, turnID)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	resp := map[string]any{
		"turn":              apiTurnDTO(res.PublishedTurn),
		"published_reports": detail.Summary.PublishedFiles,
		"next_turn_opened":  res.OpenedTurn != nil,
	}
	if res.OpenedTurn != nil {
		resp["next_turn_id"] = res.OpenedTurn.ID
		resp["next_turn_label"] = res.OpenedTurn.Label
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) apiTurnArchive(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	if err := s.turnSvc.ArchiveTurn(r.Context(), apiUser(r).account.ID, gameID, turnID); err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), apiUser(r).account.ID, gameID, turnID)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"turn": apiTurnDTO(detail.Turn)})
}

func (s *server) apiExportOrders(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	var buf bytes.Buffer
	exp, err := s.fileSvc.WriteOrderExportZIP(r.Context(), apiUser(r).account.ID, gameID, turnID, &buf)
	if err != nil {
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": exp.ArchiveName})
	if disp == "" {
		disp = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", disp)
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = buf.WriteTo(w)
}

func (s *server) apiImportReports(w http.ResponseWriter, r *http.Request) {
	gameID, _, _, status, errMsg := s.resolveAPIGame(r)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}
	turnID, status, errMsg := s.resolveAPITurn(r, gameID)
	if status != 0 {
		writeAPIError(w, status, errMsg)
		return
	}

	dryRun := r.URL.Query().Get("dry_run") == "1" || strings.EqualFold(r.URL.Query().Get("dry_run"), "true")

	var reader io.Reader = r.Body
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeAPIError(w, http.StatusRequestEntityTooLarge, "archive exceeds the maximum allowed size")
				return
			}
			writeAPIError(w, http.StatusBadRequest, "could not read multipart upload")
			return
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		fh, _, err := r.FormFile("archive")
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "missing multipart field 'archive'")
			return
		}
		defer func() { _ = fh.Close() }()
		reader = fh
	}

	preview, summary, err := s.fileSvc.ImportReportZIP(r.Context(), apiUser(r).account.ID, gameID, turnID, reader, dryRun)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "archive exceeds the maximum allowed size")
			return
		}
		st, msg := s.apiTurnErr(err)
		writeAPIError(w, st, msg)
		return
	}
	if len(preview.Issues) > 0 {
		issues := make([]map[string]string, 0, len(preview.Issues))
		for _, iss := range preview.Issues {
			issues = append(issues, map[string]string{"path": iss.Path, "issue": iss.Issue})
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":  "report archive validation failed",
			"issues": issues,
		})
		return
	}
	if dryRun {
		writeJSON(w, http.StatusOK, map[string]any{
			"dry_run":           true,
			"matched_positions": preview.MatchedPositions,
			"active_positions":  preview.ActivePositions,
			"private_files":     preview.PrivateFiles,
			"shared_files":      preview.SharedFiles,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dry_run":       false,
		"staged":        true,
		"recipients":    summary.Recipients,
		"private_files": summary.PrivateFiles,
		"shared_files":  summary.SharedFiles,
	})
}
