// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mdhender/pbem/internal/admin"
)

// ---- Storage, quotas, and retention ----

type storageData struct {
	Overview            admin.StorageOverview
	MaxUploadInput      string
	DefaultQuotaInput   string
	RetentionDaysInput  string
	PurgeMessage        string
}

func (s *server) showStorage(w http.ResponseWriter, r *http.Request, status int, errMsg string, form *storageData) {
	ov, err := s.adminSvc.StorageOverview(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data := storageData{
		Overview:           ov,
		MaxUploadInput:     strconv.FormatInt(ov.Settings.MaxUploadMB(), 10),
		DefaultQuotaInput:  strconv.FormatInt(ov.Settings.DefaultGameQuotaMB(), 10),
		RetentionDaysInput: strconv.Itoa(ov.Settings.DeletedFileRetentionDays),
	}
	if form != nil {
		if form.MaxUploadInput != "" {
			data.MaxUploadInput = form.MaxUploadInput
		}
		if form.DefaultQuotaInput != "" {
			data.DefaultQuotaInput = form.DefaultQuotaInput
		}
		if form.RetentionDaysInput != "" {
			data.RetentionDaysInput = form.RetentionDaysInput
		}
	}
	s.render(w, r, status, "admin-storage", "Storage and retention", view{
		Tabs:  adminTabs("/admin/storage"),
		Error: errMsg,
		Data:  data,
	})
}

func (s *server) adminStorage(w http.ResponseWriter, r *http.Request) {
	s.showStorage(w, r, http.StatusOK, "", nil)
}

func (s *server) adminStorageDefaults(w http.ResponseWriter, r *http.Request) {
	rawUpload := strings.TrimSpace(r.PostFormValue("max_upload_mb"))
	rawQuota := strings.TrimSpace(r.PostFormValue("default_game_quota_mb"))
	rawRetention := strings.TrimSpace(r.PostFormValue("deleted_file_retention_days"))

	form := &storageData{
		MaxUploadInput:     rawUpload,
		DefaultQuotaInput:  rawQuota,
		RetentionDaysInput: rawRetention,
	}

	uploadMB, err1 := strconv.ParseInt(rawUpload, 10, 64)
	quotaMB, err2 := strconv.ParseInt(rawQuota, 10, 64)
	retentionDays, err3 := strconv.Atoi(rawRetention)
	if err1 != nil {
		s.showStorage(w, r, http.StatusUnprocessableEntity, "Maximum upload size must be a whole number of MB.", form)
		return
	}
	if err2 != nil {
		s.showStorage(w, r, http.StatusUnprocessableEntity, "Default game quota must be a whole number of MB.", form)
		return
	}
	if err3 != nil {
		s.showStorage(w, r, http.StatusUnprocessableEntity, "Deleted-file retention must be a whole number of days.", form)
		return
	}

	err := s.adminSvc.UpdateStorageSettings(r.Context(), signedIn(r).account.ID, admin.StorageSettingsInput{
		MaxUploadMB:              uploadMB,
		DefaultGameQuotaMB:       quotaMB,
		DeletedFileRetentionDays: retentionDays,
	})
	if msg, ok := userMessage(err); ok {
		s.showStorage(w, r, http.StatusUnprocessableEntity, msg, form)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/storage?notice=storage-defaults-saved", http.StatusSeeOther)
}

func (s *server) adminGameQuota(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	raw := strings.TrimSpace(r.PostFormValue("quota_mb"))
	var quotaMB int64
	if raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 {
			s.showStorage(w, r, http.StatusUnprocessableEntity, "Game quota must be a positive whole number of MB, or left blank to use the site default.", nil)
			return
		}
		quotaMB = v
	}
	err := s.adminSvc.UpdateGameQuota(r.Context(), signedIn(r).account.ID, gameID, quotaMB)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if msg, ok := userMessage(err); ok {
		s.showStorage(w, r, http.StatusUnprocessableEntity, msg, nil)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/storage?notice=game-quota-saved", http.StatusSeeOther)
}

func (s *server) adminStoragePurge(w http.ResponseWriter, r *http.Request) {
	if s.fileSvc == nil {
		s.fail(w, r, http.StatusServiceUnavailable, "File storage is not configured.")
		return
	}
	res, err := s.fileSvc.PurgeDeletedFiles(r.Context(), signedIn(r).account.ID, false)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if res.PurgedFiles == 0 {
		http.Redirect(w, r, "/admin/storage?notice=storage-nothing-to-purge", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/storage?notice=storage-purged", http.StatusSeeOther)
}

// ---- Audit log ----

type auditData struct {
	Page         admin.AuditPage
	Query        string
	Action       string
	GameID       int64
	Games        []admin.Game
	ActionGroups []admin.AuditActionGroup
	PrevURL      string
	NextURL      string
	ExportCSVURL string
	ExportJSONURL string
}

func parseAuditFilter(r *http.Request) admin.AuditFilter {
	q := r.URL.Query()
	var gameID int64
	if raw := q.Get("game"); raw != "" {
		gameID, _ = strconv.ParseInt(raw, 10, 64)
		if gameID < 0 {
			gameID = 0
		}
	}
	page := 1
	if raw := q.Get("page"); raw != "" {
		if p, err := strconv.Atoi(raw); err == nil && p > 0 {
			page = p
		}
	}
	return admin.AuditFilter{
		Query:  strings.TrimSpace(q.Get("q")),
		Action: strings.TrimSpace(q.Get("action")),
		GameID: gameID,
		Page:   page,
	}
}

func auditURL(base string, f admin.AuditFilter, page int, format string) string {
	vals := url.Values{}
	if f.Query != "" {
		vals.Set("q", f.Query)
	}
	if f.Action != "" {
		vals.Set("action", f.Action)
	}
	if f.GameID > 0 {
		vals.Set("game", strconv.FormatInt(f.GameID, 10))
	}
	if page > 1 {
		vals.Set("page", strconv.Itoa(page))
	}
	if format != "" {
		vals.Set("format", format)
	}
	if encoded := vals.Encode(); encoded != "" {
		return base + "?" + encoded
	}
	return base
}

func (s *server) adminAudit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := parseAuditFilter(r)

	page, err := s.adminSvc.AuditEvents(ctx, f)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	games, err := s.adminSvc.Games(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	data := auditData{
		Page:          page,
		Query:         f.Query,
		Action:        f.Action,
		GameID:        f.GameID,
		Games:         games,
		ActionGroups:  admin.AuditActionGroups(),
		ExportCSVURL:  auditURL("/admin/audit/export", f, 0, "csv"),
		ExportJSONURL: auditURL("/admin/audit/export", f, 0, "json"),
	}
	if page.HasPrev {
		data.PrevURL = auditURL("/admin/audit", f, page.Page-1, "")
	}
	if page.HasNext {
		data.NextURL = auditURL("/admin/audit", f, page.Page+1, "")
	}

	s.render(w, r, http.StatusOK, "admin-audit", "Audit log", view{
		Tabs: adminTabs("/admin/audit"),
		Data: data,
	})
}

func (s *server) adminAuditExport(w http.ResponseWriter, r *http.Request) {
	f := parseAuditFilter(r)
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "csv"
	}

	switch format {
	case "json":
		type exportRow struct {
			ID             int64     `json:"id"`
			OccurredAt     time.Time `json:"occurred_at"`
			ActorAccountID int64     `json:"actor_account_id,omitempty"`
			ActorName      string    `json:"actor_name"`
			ActorEmail     string    `json:"actor_email,omitempty"`
			GameID         int64     `json:"game_id,omitempty"`
			GameSlug       string    `json:"game_slug,omitempty"`
			GameName       string    `json:"game_name,omitempty"`
			Action         string    `json:"action"`
			Label          string    `json:"label"`
			SubjectType    string    `json:"subject_type,omitempty"`
			SubjectID      int64     `json:"subject_id,omitempty"`
			Target         string    `json:"target"`
			Detail         any       `json:"detail,omitempty"`
		}
		var rows []exportRow
		if err := s.adminSvc.ExportAuditEvents(r.Context(), f, func(e admin.AuditEvent) error {
			var detail any
			if e.Detail != "" {
				var raw json.RawMessage = []byte(e.Detail)
				detail = raw
			}
			rows = append(rows, exportRow{
				ID:             e.ID,
				OccurredAt:     e.OccurredAt,
				ActorAccountID: e.ActorAccountID,
				ActorName:      e.Actor(),
				ActorEmail:     e.ActorEmail,
				GameID:         e.GameID,
				GameSlug:       e.GameSlug,
				GameName:       e.GameName,
				Action:         e.Action,
				Label:          e.Label(),
				SubjectType:    e.SubjectType,
				SubjectID:      e.SubjectID,
				Target:         e.Target(),
				Detail:         detail,
			})
			return nil
		}); err != nil {
			s.serverError(w, r, err)
			return
		}
		if rows == nil {
			rows = []exportRow{}
		}
		raw, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		raw = append(raw, '\n')
		h := w.Header()
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Content-Disposition", `attachment; filename="pbem-audit-log.json"`)
		h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		h.Set("Content-Length", strconv.Itoa(len(raw)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)

	case "csv":
		var buf bytes.Buffer
		cw := csv.NewWriter(&buf)
		_ = cw.Write([]string{
			"id", "occurred_at", "actor_account_id", "actor_name", "actor_email",
			"game_id", "game_slug", "game_name", "action", "event",
			"subject_type", "subject_id", "target", "detail",
		})
		if err := s.adminSvc.ExportAuditEvents(r.Context(), f, func(e admin.AuditEvent) error {
			actorID := ""
			if e.ActorAccountID > 0 {
				actorID = strconv.FormatInt(e.ActorAccountID, 10)
			}
			gameID := ""
			if e.GameID > 0 {
				gameID = strconv.FormatInt(e.GameID, 10)
			}
			subjID := ""
			if e.SubjectID > 0 {
				subjID = strconv.FormatInt(e.SubjectID, 10)
			}
			return cw.Write([]string{
				strconv.FormatInt(e.ID, 10),
				e.OccurredAt.UTC().Format(time.RFC3339),
				actorID,
				e.Actor(),
				e.ActorEmail,
				gameID,
				e.GameSlug,
				e.GameName,
				e.Action,
				e.Label(),
				e.SubjectType,
				subjID,
				e.Target(),
				e.Detail,
			})
		}); err != nil {
			s.serverError(w, r, err)
			return
		}
		cw.Flush()
		if err := cw.Error(); err != nil {
			s.serverError(w, r, err)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/csv; charset=utf-8")
		h.Set("Content-Disposition", `attachment; filename="pbem-audit-log.csv"`)
		h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		h.Set("Content-Length", strconv.Itoa(buf.Len()))
		w.WriteHeader(http.StatusOK)
		_, _ = buf.WriteTo(w)

	default:
		s.fail(w, r, http.StatusBadRequest, fmt.Sprintf("Unsupported export format %q.", format))
	}
}

// ---- Site settings ----

type emailInfo struct {
	Enabled       bool
	Domain        string
	From          string
	APIBase       string
	SandboxActive bool
}

type settingsData struct {
	SiteName               string
	InvitationLifetimeDays string
	ResetLifetimeMinutes   string
	Email                  emailInfo
	PublicURL              string
}

func (s *server) showSettings(w http.ResponseWriter, r *http.Request, status int, errMsg string, form *settingsData) {
	ss, err := s.adminSvc.SiteSettings(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data := settingsData{
		SiteName:               ss.SiteName,
		InvitationLifetimeDays: strconv.Itoa(ss.InvitationLifetimeDays),
		ResetLifetimeMinutes:   strconv.Itoa(ss.ResetLifetimeMinutes),
		Email:                  s.emailInfo,
		PublicURL:              s.publicURL,
	}
	if form != nil {
		data.SiteName = form.SiteName
		data.InvitationLifetimeDays = form.InvitationLifetimeDays
		data.ResetLifetimeMinutes = form.ResetLifetimeMinutes
	}
	s.render(w, r, status, "admin-settings", "Site settings", view{
		Tabs:  adminTabs("/admin/settings"),
		Error: errMsg,
		Data:  data,
	})
}

func (s *server) adminSettings(w http.ResponseWriter, r *http.Request) {
	s.showSettings(w, r, http.StatusOK, "", nil)
}

func (s *server) adminSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	rawName := r.PostFormValue("site_name")
	rawInvite := strings.TrimSpace(r.PostFormValue("invitation_lifetime_days"))
	rawReset := strings.TrimSpace(r.PostFormValue("reset_lifetime_minutes"))

	form := &settingsData{
		SiteName:               rawName,
		InvitationLifetimeDays: rawInvite,
		ResetLifetimeMinutes:   rawReset,
	}

	inviteDays, err1 := strconv.Atoi(rawInvite)
	resetMins, err2 := strconv.Atoi(rawReset)
	if err1 != nil {
		s.showSettings(w, r, http.StatusUnprocessableEntity, "Invitation lifetime must be a whole number of days.", form)
		return
	}
	if err2 != nil {
		s.showSettings(w, r, http.StatusUnprocessableEntity, "Password reset lifetime must be a whole number of minutes.", form)
		return
	}

	err := s.adminSvc.UpdateGeneralSettings(r.Context(), signedIn(r).account.ID, admin.GeneralSettingsInput{
		SiteName:               rawName,
		InvitationLifetimeDays: inviteDays,
		ResetLifetimeMinutes:   resetMins,
	})
	if msg, ok := userMessage(err); ok {
		s.showSettings(w, r, http.StatusUnprocessableEntity, msg, form)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/settings?notice=site-settings-saved", http.StatusSeeOther)
}
