// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/mdhender/pbem/internal/files"
)

func (s *server) serveZIPBuffer(w http.ResponseWriter, filename string, buf *bytes.Buffer) {
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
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

// ---- Player turn history & soft hiding ----

func (s *server) playerHistory(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	hist, err := s.fileSvc.PlayerHistory(r.Context(), signedIn(r).account.ID, gameID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "player-history", "Turn history · "+hist.GameName, view{
		Tabs: playerTabs(gameID, fmt.Sprintf("/games/%d/history", gameID)),
		Data: hist,
	})
}

func (s *server) playerHistoryTurn(w http.ResponseWriter, r *http.Request) {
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
	turn, err := s.fileSvc.PlayerHistoryTurn(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "player-history-turn", fmt.Sprintf("Turn %s · %s", turn.TurnLabel, turn.GameName), view{
		Tabs: playerTabs(gameID, fmt.Sprintf("/games/%d/history", gameID)),
		Data: turn,
	})
}

func (s *server) playerHideFile(w http.ResponseWriter, r *http.Request) {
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
	fileID, ok := parseNamedID(r, "fileID")
	if !ok {
		s.notFound(w, r)
		return
	}
	_, err := s.fileSvc.HidePlayerFile(r.Context(), signedIn(r).account.ID, gameID, fileID)
	if msg, known := userMessage(err); known {
		turn, terr := s.fileSvc.PlayerHistoryTurn(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.fileFail(w, r, terr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "player-history-turn", fmt.Sprintf("Turn %s · %s", turn.TurnLabel, turn.GameName), view{
			Tabs:  playerTabs(gameID, fmt.Sprintf("/games/%d/history", gameID)),
			Error: msg,
			Data:  turn,
		})
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/games/%d/history/%d?notice=file-hidden", gameID, turnID), http.StatusSeeOther)
}

func (s *server) playerUnhideTurnFiles(w http.ResponseWriter, r *http.Request) {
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
	_, err := s.fileSvc.UnhidePlayerTurnFiles(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if msg, known := userMessage(err); known {
		turn, terr := s.fileSvc.PlayerHistoryTurn(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.fileFail(w, r, terr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "player-history-turn", fmt.Sprintf("Turn %s · %s", turn.TurnLabel, turn.GameName), view{
			Tabs:  playerTabs(gameID, fmt.Sprintf("/games/%d/history", gameID)),
			Error: msg,
			Data:  turn,
		})
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/games/%d/history/%d?notice=file-unhidden", gameID, turnID), http.StatusSeeOther)
}

// ---- Player shared game resources ----

func (s *server) playerResources(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	res, err := s.fileSvc.PlayerResources(r.Context(), signedIn(r).account.ID, gameID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "player-resources", "Game resources · "+res.GameName, view{
		Tabs: playerTabs(gameID, fmt.Sprintf("/games/%d/resources", gameID)),
		Data: res,
	})
}

func (s *server) playerDownloadResource(w http.ResponseWriter, r *http.Request) {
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
	dl, f, err := s.fileSvc.OpenPlayerResource(r.Context(), signedIn(r).account.ID, gameID, fileID)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveDownload(w, dl, f)
}

// ---- Player archive downloads ----

func (s *server) playerTurnArchiveDownload(w http.ResponseWriter, r *http.Request) {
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
	var buf bytes.Buffer
	filename, err := s.fileSvc.WritePlayerTurnArchiveZIP(r.Context(), signedIn(r).account.ID, gameID, turnID, &buf)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveZIPBuffer(w, filename, &buf)
}

func (s *server) playerHistoryArchiveDownload(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	var buf bytes.Buffer
	filename, err := s.fileSvc.WritePlayerHistoryArchiveZIP(r.Context(), signedIn(r).account.ID, gameID, &buf)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveZIPBuffer(w, filename, &buf)
}

// ---- GM content (shared resources & working files) ----

func (s *server) renderGMContent(w http.ResponseWriter, r *http.Request, gameID int64, status int, errMsg string) {
	content, err := s.fileSvc.GMContent(r.Context(), signedIn(r).account.ID, gameID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, status, "gm-content", "Content · "+content.GameName, view{
		Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/content", gameID)),
		Error: errMsg,
		Data:  content,
	})
}

func (s *server) gmContent(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	s.renderGMContent(w, r, gameID, http.StatusOK, "")
}

func (s *server) gmUploadContent(w http.ResponseWriter, r *http.Request, category, noticeAdded, noticeReplaced string) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}

	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.renderGMContent(w, r, gameID, http.StatusRequestEntityTooLarge,
				"The upload exceeds the maximum allowed size.")
			return
		}
		s.renderGMContent(w, r, gameID, http.StatusBadRequest,
			"Could not read the uploaded files. Please try again.")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	fhs := r.MultipartForm.File["files"]
	if len(fhs) == 0 {
		s.renderGMContent(w, r, gameID, http.StatusUnprocessableEntity, "Choose at least one file to upload.")
		return
	}

	opened := make([]io.Closer, 0, len(fhs))
	defer func() {
		for _, c := range opened {
			_ = c.Close()
		}
	}()

	uploads := make([]files.UploadInput, 0, len(fhs))
	for _, fh := range fhs {
		f, err := fh.Open()
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		opened = append(opened, f)
		uploads = append(uploads, files.UploadInput{Filename: fh.Filename, Reader: f})
	}

	res, err := s.fileSvc.UploadGameContent(r.Context(), signedIn(r).account.ID, gameID, category, uploads)
	if errors.Is(err, files.ErrFileTooLarge) {
		s.renderGMContent(w, r, gameID, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("The file exceeds the maximum allowed size (%s).", formatBytes(s.fileSvc.EffectiveMaxFileBytes(r.Context()))))
		return
	}
	if msg, known := userMessage(err); known {
		s.renderGMContent(w, r, gameID, http.StatusUnprocessableEntity, msg)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}

	notice := noticeAdded
	if res.ReplacedCount > 0 {
		notice = noticeReplaced
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/content?notice=%s", gameID, notice), http.StatusSeeOther)
}

func (s *server) gmUploadResources(w http.ResponseWriter, r *http.Request) {
	s.gmUploadContent(w, r, files.CategoryResource, "resource-uploaded", "resource-replaced")
}

func (s *server) gmUploadWorking(w http.ResponseWriter, r *http.Request) {
	s.gmUploadContent(w, r, files.CategoryGMWorking, "working-uploaded", "working-replaced")
}

func (s *server) gmDeleteContent(w http.ResponseWriter, r *http.Request, category, notice string) {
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
	err := s.fileSvc.DeleteGameContent(r.Context(), signedIn(r).account.ID, gameID, category, fileID)
	if msg, known := userMessage(err); known {
		s.renderGMContent(w, r, gameID, http.StatusUnprocessableEntity, msg)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/content?notice=%s", gameID, notice), http.StatusSeeOther)
}

func (s *server) gmDeleteResource(w http.ResponseWriter, r *http.Request) {
	s.gmDeleteContent(w, r, files.CategoryResource, "resource-deleted")
}

func (s *server) gmDeleteWorking(w http.ResponseWriter, r *http.Request) {
	s.gmDeleteContent(w, r, files.CategoryGMWorking, "working-deleted")
}

// ---- GM archive downloads ----

func (s *server) gmTurnArchiveDownload(w http.ResponseWriter, r *http.Request) {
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
	var buf bytes.Buffer
	filename, err := s.fileSvc.WriteGMTurnArchiveZIP(r.Context(), signedIn(r).account.ID, gameID, turnID, &buf)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveZIPBuffer(w, filename, &buf)
}

func (s *server) gmHistoryArchiveDownload(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	var buf bytes.Buffer
	filename, err := s.fileSvc.WriteGMHistoryArchiveZIP(r.Context(), signedIn(r).account.ID, gameID, &buf)
	if s.fileFail(w, r, err) {
		return
	}
	s.serveZIPBuffer(w, filename, &buf)
}
