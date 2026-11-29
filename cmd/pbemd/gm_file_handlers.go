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

// ---- GM bulk order export ----

func (s *server) gmExportOrders(w http.ResponseWriter, r *http.Request) {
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
	exp, err := s.fileSvc.OrderExportPreview(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-export", fmt.Sprintf("Export orders · Turn %s · %s", exp.TurnLabel, exp.GameName), view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: exp,
	})
}

func (s *server) gmExportOrdersDownload(w http.ResponseWriter, r *http.Request) {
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
	// Buffer the ZIP so a failure mid-archive never produces a truncated 200.
	var buf bytes.Buffer
	exp, err := s.fileSvc.WriteOrderExportZIP(r.Context(), signedIn(r).account.ID, gameID, turnID, &buf)
	if s.fileFail(w, r, err) {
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

// ---- GM report import (ZIP preview/confirm & individual staging) ----

func (s *server) renderGMImport(w http.ResponseWriter, r *http.Request, gameID, turnID int64, status int, errMsg string) {
	v, err := s.fileSvc.ImportForm(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, status, "gm-import", fmt.Sprintf("Import reports · Turn %s · %s", v.TurnLabel, v.GameName), view{
		Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Error: errMsg,
		Data:  v,
	})
}

func (s *server) gmImportReportsForm(w http.ResponseWriter, r *http.Request) {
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
	s.renderGMImport(w, r, gameID, turnID, http.StatusOK, "")
}

func (s *server) gmImportReportsZIP(w http.ResponseWriter, r *http.Request) {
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

	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.renderGMImport(w, r, gameID, turnID, http.StatusRequestEntityTooLarge,
				"The uploaded archive exceeds the maximum allowed size.")
			return
		}
		s.renderGMImport(w, r, gameID, turnID, http.StatusBadRequest,
			"Could not read the uploaded archive. Please try again.")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	fhs := r.MultipartForm.File["archive"]
	if len(fhs) == 0 {
		s.renderGMImport(w, r, gameID, turnID, http.StatusUnprocessableEntity,
			"Choose a ZIP archive to upload.")
		return
	}
	fh, err := fhs[0].Open()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defer func() { _ = fh.Close() }()

	preview, err := s.fileSvc.PreviewReportZIP(r.Context(), signedIn(r).account.ID, gameID, turnID, fh)
	if errors.Is(err, files.ErrArchiveTooLarge) {
		s.renderGMImport(w, r, gameID, turnID, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("The archive exceeds the maximum allowed size (%s).", formatBytes(s.fileSvc.MaxArchiveBytes())))
		return
	}
	if msg, known := userMessage(err); known {
		s.renderGMImport(w, r, gameID, turnID, http.StatusUnprocessableEntity, msg)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}

	if !preview.Valid() {
		s.render(w, r, http.StatusUnprocessableEntity, "gm-import-error",
			fmt.Sprintf("Import validation errors · Turn %s · %s", preview.TurnLabel, preview.GameName),
			view{
				Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
				Data: preview,
			})
		return
	}

	s.render(w, r, http.StatusOK, "gm-import-preview",
		fmt.Sprintf("Review report import · Turn %s · %s", preview.TurnLabel, preview.GameName),
		view{
			Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Data: preview,
		})
}

func (s *server) gmImportReportsConfirm(w http.ResponseWriter, r *http.Request) {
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
	token := r.PostFormValue("import_token")
	_, err := s.fileSvc.ConfirmReportImport(r.Context(), signedIn(r).account.ID, gameID, turnID, token)
	if msg, known := userMessage(err); known {
		s.renderGMImport(w, r, gameID, turnID, http.StatusUnprocessableEntity, msg)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d/staged?notice=reports-imported", gameID, turnID), http.StatusSeeOther)
}

func (s *server) gmImportReportsCancel(w http.ResponseWriter, r *http.Request) {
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
	token := r.PostFormValue("import_token")
	if err := s.fileSvc.CancelReportImport(r.Context(), signedIn(r).account.ID, gameID, turnID, token); s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d/import?notice=import-cancelled", gameID, turnID), http.StatusSeeOther)
}

func (s *server) gmStageReportFiles(w http.ResponseWriter, r *http.Request) {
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

	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.renderGMImport(w, r, gameID, turnID, http.StatusRequestEntityTooLarge,
				"The upload exceeds the maximum allowed size.")
			return
		}
		s.renderGMImport(w, r, gameID, turnID, http.StatusBadRequest,
			"Could not read the uploaded files. Please try again.")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	var posID int64
	if rawPos := r.FormValue("position_id"); rawPos != "" && rawPos != "shared" {
		id, err := strconv.ParseInt(rawPos, 10, 64)
		if err != nil || id <= 0 {
			s.renderGMImport(w, r, gameID, turnID, http.StatusUnprocessableEntity, "Select a valid recipient.")
			return
		}
		posID = id
	}

	fhs := r.MultipartForm.File["files"]
	if len(fhs) == 0 {
		s.renderGMImport(w, r, gameID, turnID, http.StatusUnprocessableEntity, "Choose at least one file to upload.")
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
		uploads = append(uploads, files.UploadInput{
			Filename: fh.Filename,
			Reader:   f,
		})
	}

	_, err := s.fileSvc.StageReports(r.Context(), signedIn(r).account.ID, gameID, turnID, posID, uploads)
	if errors.Is(err, files.ErrFileTooLarge) {
		s.renderGMImport(w, r, gameID, turnID, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("The file exceeds the maximum allowed size (%s).", formatBytes(s.fileSvc.EffectiveMaxFileBytes(r.Context()))))
		return
	}
	if msg, known := userMessage(err); known {
		s.renderGMImport(w, r, gameID, turnID, http.StatusUnprocessableEntity, msg)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d/staged?notice=reports-staged", gameID, turnID), http.StatusSeeOther)
}

// ---- GM staged reports ----

func (s *server) gmStagedReports(w http.ResponseWriter, r *http.Request) {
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
	v, err := s.fileSvc.StagedReports(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-staged", fmt.Sprintf("Staged reports · Turn %s · %s", v.TurnLabel, v.GameName), view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: v,
	})
}

func (s *server) gmDeleteStagedReport(w http.ResponseWriter, r *http.Request) {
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
	err := s.fileSvc.DeleteStagedReport(r.Context(), signedIn(r).account.ID, gameID, turnID, fileID)
	if msg, known := userMessage(err); known {
		v, verr := s.fileSvc.StagedReports(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.fileFail(w, r, verr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-staged", fmt.Sprintf("Staged reports · Turn %s · %s", v.TurnLabel, v.GameName), view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  v,
		})
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d/staged?notice=staged-removed", gameID, turnID), http.StatusSeeOther)
}

// ---- GM versioned report corrections ----

type correctionPageData struct {
	files.CorrectionView
	Reason string
}

func (s *server) gmCorrectReportForm(w http.ResponseWriter, r *http.Request) {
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
	cv, err := s.fileSvc.ReportForCorrection(r.Context(), signedIn(r).account.ID, gameID, turnID, fileID)
	if s.fileFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-correction", fmt.Sprintf("Correct report · Turn %s · %s", cv.TurnLabel, cv.GameName), view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: correctionPageData{CorrectionView: cv},
	})
}

func (s *server) gmCorrectReport(w http.ResponseWriter, r *http.Request) {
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

	again := func(status int, msg, reason string) {
		cv, cerr := s.fileSvc.ReportForCorrection(r.Context(), signedIn(r).account.ID, gameID, turnID, fileID)
		if s.fileFail(w, r, cerr) {
			return
		}
		s.render(w, r, status, "gm-correction", fmt.Sprintf("Correct report · Turn %s · %s", cv.TurnLabel, cv.GameName), view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  correctionPageData{CorrectionView: cv, Reason: reason},
		})
	}

	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			again(http.StatusRequestEntityTooLarge, "The replacement file exceeds the maximum allowed size.", "")
			return
		}
		again(http.StatusBadRequest, "Could not read the uploaded file. Please try again.", "")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	reason := r.FormValue("reason")
	fhs := r.MultipartForm.File["file"]
	if len(fhs) == 0 {
		again(http.StatusUnprocessableEntity, "Choose a replacement file to upload.", reason)
		return
	}
	fh, err := fhs[0].Open()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defer func() { _ = fh.Close() }()

	_, err = s.fileSvc.CorrectPublishedReport(r.Context(), signedIn(r).account.ID, gameID, turnID, fileID,
		files.UploadInput{Filename: fhs[0].Filename, Reader: fh}, reason)
	if errors.Is(err, files.ErrFileTooLarge) {
		again(http.StatusRequestEntityTooLarge,
			fmt.Sprintf("The replacement file exceeds the maximum allowed size (%s).", formatBytes(s.fileSvc.EffectiveMaxFileBytes(r.Context()))),
			reason)
		return
	}
	if msg, known := userMessage(err); known {
		again(http.StatusUnprocessableEntity, msg, reason)
		return
	}
	if s.fileFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d?notice=report-corrected", gameID, turnID), http.StatusSeeOther)
}
