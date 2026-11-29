// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/membership"
	"github.com/mdhender/pbem/internal/turns"
)

func (s *server) fileFail(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, files.ErrForbidden) {
		s.render(w, r, http.StatusForbidden, "forbidden", "Access denied", view{})
		return true
	}
	if errors.Is(err, files.ErrNotFound) {
		s.notFound(w, r)
		return true
	}
	if errors.Is(err, files.ErrFilePurged) {
		s.fail(w, r, http.StatusGone, "This file's contents were removed by the storage retention policy.")
		return true
	}
	if err != nil {
		s.serverError(w, r, err)
		return true
	}
	return false
}

// ---- Player game page & order exchange ----

type playerPositionOrders struct {
	Position membership.PlayerPosition
	Files    []files.OrderFile
}

type playerGameData struct {
	Player            membership.PlayerGameView
	CurrentTurn       *turns.Turn
	PositionOrders    []playerPositionOrders
	LatestReports     *files.PlayerReportsView
	HistoricalOrders  []files.HistoricalOrder
	HistoricalReports []files.HistoricalReport
	AcceptingOrders   bool
	MaxFileBytes      int64
	Now               time.Time
}

func (s *server) renderPlayerGame(w http.ResponseWriter, r *http.Request, gameID int64, status int, errMsg string) {
	ctx := r.Context()
	accountID := signedIn(r).account.ID

	pv, err := s.memberSvc.PlayerGame(ctx, accountID, gameID)
	if errors.Is(err, membership.ErrNotMember) {
		s.render(w, r, http.StatusForbidden, "forbidden", "Access denied", view{})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	curTurn, err := s.turnSvc.PlayerCurrentTurn(ctx, gameID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	now := time.Now().UTC()
	data := playerGameData{
		Player:       pv,
		CurrentTurn:  curTurn,
		MaxFileBytes: files.DefaultMaxFileBytes,
		Now:          now,
	}
	if s.fileSvc != nil {
		data.MaxFileBytes = s.fileSvc.EffectiveMaxFileBytes(ctx)
	}

	if pv.Retired {
		if s.fileSvc != nil {
			hist, err := s.fileSvc.PlayerHistoricalOrders(ctx, accountID, gameID)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			data.HistoricalOrders = hist
			histReports, err := s.fileSvc.PlayerHistoricalReports(ctx, accountID, gameID)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			data.HistoricalReports = histReports
		}
	} else {
		data.AcceptingOrders = pv.Game.Active() && curTurn != nil && curTurn.AcceptingOrders(now, pv.Game.AcceptLateOrders)
		var byPos map[int64][]files.OrderFile
		if curTurn != nil && s.fileSvc != nil {
			byPos, err = s.fileSvc.PlayerOrdersForTurn(ctx, accountID, gameID, curTurn.ID)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
		}
		if s.fileSvc != nil {
			latest, err := s.fileSvc.PlayerLatestReports(ctx, accountID, gameID)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			data.LatestReports = latest
		}
		for _, pos := range pv.Positions {
			data.PositionOrders = append(data.PositionOrders, playerPositionOrders{
				Position: pos,
				Files:    byPos[pos.ID],
			})
		}
	}

	title := pv.Game.Name
	if pv.Retired {
		title += " · Retired"
	}
	s.render(w, r, status, "player-game", title, view{
		Tabs:  playerTabs(gameID, fmt.Sprintf("/games/%d", gameID)),
		Error: errMsg,
		Data:  data,
	})
}

func (s *server) playerGame(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	s.renderPlayerGame(w, r, gameID, http.StatusOK, "")
}

func (s *server) playerUploadOrders(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}

	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.renderPlayerGame(w, r, gameID, http.StatusRequestEntityTooLarge,
				"The upload exceeds the maximum allowed size. Existing files have not been changed.")
			return
		}
		s.renderPlayerGame(w, r, gameID, http.StatusBadRequest,
			"Could not read the uploaded files. Please try again.")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	posID, err := strconv.ParseInt(r.FormValue("position_id"), 10, 64)
	if err != nil || posID <= 0 {
		s.renderPlayerGame(w, r, gameID, http.StatusUnprocessableEntity, "Select a valid position.")
		return
	}
	var expectedTurnID int64
	if rawTurn := r.FormValue("turn_id"); rawTurn != "" {
		expectedTurnID, err = strconv.ParseInt(rawTurn, 10, 64)
		if err != nil || expectedTurnID <= 0 {
			s.renderPlayerGame(w, r, gameID, http.StatusUnprocessableEntity, "That turn is not valid.")
			return
		}
	}

	var headers = r.MultipartForm.File["files"]
	if len(headers) == 0 {
		s.renderPlayerGame(w, r, gameID, http.StatusUnprocessableEntity, "Choose at least one file to upload.")
		return
	}

	opened := make([]io.Closer, 0, len(headers))
	defer func() {
		for _, c := range opened {
			_ = c.Close()
		}
	}()

	uploads := make([]files.UploadInput, 0, len(headers))
	for _, fh := range headers {
		f, err := fh.Open()
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		opened = append(opened, f)
		uploads = append(uploads, files.UploadInput{
			Filename: fh.Filename,
			Reader:   f,
		})
	}

	res, err := s.fileSvc.UploadOrders(r.Context(), signedIn(r).account.ID, gameID, posID, expectedTurnID, uploads)
	if errors.Is(err, files.ErrForbidden) {
		s.render(w, r, http.StatusForbidden, "forbidden", "Access denied", view{})
		return
	}
	if errors.Is(err, files.ErrFileTooLarge) {
		msg := fmt.Sprintf("The file exceeds the maximum allowed size (%s). Existing files have not been changed.",
			formatBytes(s.fileSvc.EffectiveMaxFileBytes(r.Context())))
		s.renderPlayerGame(w, r, gameID, http.StatusRequestEntityTooLarge, msg)
		return
	}
	if msg, known := userMessage(err); known {
		s.renderPlayerGame(w, r, gameID, http.StatusUnprocessableEntity, msg)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	notice := "orders-uploaded"
	if res.ReplacedCount > 0 {
		notice = "orders-replaced"
	}
	http.Redirect(w, r, fmt.Sprintf("/games/%d?notice=%s", gameID, notice), http.StatusSeeOther)
}

func (s *server) playerDownloadOrder(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	fileID, ok := parseNamedID(r, "fileID")
	if !ok {
		s.notFound(w, r)
		return
	}
	dl, f, err := s.fileSvc.OpenPlayerOrder(r.Context(), signedIn(r).account.ID, gameID, fileID)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveDownload(w, dl, f)
}

func (s *server) playerDownloadReport(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	fileID, ok := parseNamedID(r, "fileID")
	if !ok {
		s.notFound(w, r)
		return
	}
	dl, f, err := s.fileSvc.OpenPlayerReport(r.Context(), signedIn(r).account.ID, gameID, fileID)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveDownload(w, dl, f)
}

func (s *server) playerDeleteOrderForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	fileID, ok := parseNamedID(r, "fileID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.fileSvc.PlayerOrderForDelete(r.Context(), signedIn(r).account.ID, gameID, fileID)
	if msg, known := userMessage(err); known {
		s.renderPlayerGame(w, r, gameID, http.StatusUnprocessableEntity, msg)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "player-delete-order", "Delete order file · "+detail.GameName, view{Data: detail})
}

func (s *server) playerDeleteOrder(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	fileID, ok := parseNamedID(r, "fileID")
	if !ok {
		s.notFound(w, r)
		return
	}
	err := s.fileSvc.DeleteOrder(r.Context(), signedIn(r).account.ID, gameID, fileID)
	if msg, known := userMessage(err); known {
		s.renderPlayerGame(w, r, gameID, http.StatusUnprocessableEntity, msg)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/games/%d?notice=order-deleted", gameID), http.StatusSeeOther)
}

// ---- GM submission inspection & file downloads ----

func (s *server) gmSubmissionDetail(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	posID, ok := parseNamedID(r, "posID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.fileSvc.GMPositionSubmission(r.Context(), signedIn(r).account.ID, gameID, turnID, posID)
	if s.fileFail(w, r, err) {
		return
	}
	title := fmt.Sprintf("%s · Turn %s · %s", detail.PositionLabel(), detail.TurnLabel, detail.GameName)
	s.render(w, r, http.StatusOK, "gm-submission", title, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: detail,
	})
}

func (s *server) gmDownloadFile(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	fileID, ok := parseNamedID(r, "fileID")
	if !ok {
		s.notFound(w, r)
		return
	}
	dl, f, err := s.fileSvc.OpenGMFile(r.Context(), signedIn(r).account.ID, gameID, fileID)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveDownload(w, dl, f)
}

// serveDownload streams an authorized file as an isolated attachment.
func (s *server) serveDownload(w http.ResponseWriter, dl files.DownloadFile, f *os.File) {
	defer func() { _ = f.Close() }()

	disp := mime.FormatMediaType("attachment", map[string]string{"filename": dl.File.OriginalName})
	if disp == "" {
		disp = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", dl.SafeContentType)
	h.Set("Content-Disposition", disp)
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Content-Length", strconv.FormatInt(dl.File.SizeBytes, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}
