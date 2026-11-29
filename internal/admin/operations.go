// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package admin

import (
	"context"
	"fmt"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

const (
	mib = int64(1 << 20)

	minUploadMB    = 1
	maxUploadMB    = 500
	minQuotaMB     = 1
	maxQuotaMB     = 1048576 // 1 TiB
	maxRetention   = 3650
	minInviteDays  = 1
	maxInviteDays  = 30
	minResetMins   = 5
	maxResetMins   = 1440
	maxSiteNameLen = 80

	defaultAuditPageSize = 50
	maxAuditPageSize     = 200
)

// SiteSettings holds the site-wide operational settings stored in site_settings.
type SiteSettings struct {
	SiteName                 string
	InvitationLifetimeDays   int
	ResetLifetimeMinutes     int
	MaxUploadBytes           int64
	DefaultGameQuotaBytes    int64
	DeletedFileRetentionDays int
	UpdatedAt                time.Time
}

// MaxUploadMB returns MaxUploadBytes rounded to whole MiB.
func (s SiteSettings) MaxUploadMB() int64 {
	if s.MaxUploadBytes <= 0 {
		return 10
	}
	return (s.MaxUploadBytes + mib - 1) / mib
}

// DefaultGameQuotaMB returns DefaultGameQuotaBytes rounded to whole MiB.
func (s SiteSettings) DefaultGameQuotaMB() int64 {
	if s.DefaultGameQuotaBytes <= 0 {
		return 5120
	}
	return (s.DefaultGameQuotaBytes + mib - 1) / mib
}

// GeneralSettingsInput carries updates for the General site settings form.
type GeneralSettingsInput struct {
	SiteName               string
	InvitationLifetimeDays int
	ResetLifetimeMinutes   int
}

// StorageSettingsInput carries updates for the Storage defaults form.
type StorageSettingsInput struct {
	MaxUploadMB              int64
	DefaultGameQuotaMB       int64
	DeletedFileRetentionDays int
}

// GameStorage summarizes one game's storage footprint and quota.
type GameStorage struct {
	GameID               int64
	GameName             string
	GameSlug             string
	GameStatus           string
	ActiveBytes          int64
	RetainedDeletedBytes int64
	TotalUsedBytes       int64
	ActiveFiles          int64
	RetainedDeletedFiles int64
	CustomQuotaBytes     int64 // 0 means using site default
	EffectiveQuotaBytes  int64
}

// Active reports whether the game is active (not archived).
func (g GameStorage) Active() bool { return g.GameStatus == "active" }

// UsesDefaultQuota reports whether the game uses the site-wide default quota.
func (g GameStorage) UsesDefaultQuota() bool { return g.CustomQuotaBytes == 0 }

// CustomQuotaMB returns the custom quota in MiB, or 0 if using the site default.
func (g GameStorage) CustomQuotaMB() int64 {
	if g.CustomQuotaBytes <= 0 {
		return 0
	}
	return (g.CustomQuotaBytes + mib - 1) / mib
}

// PercentUsed returns the percentage of EffectiveQuotaBytes currently used.
func (g GameStorage) PercentUsed() int {
	if g.EffectiveQuotaBytes <= 0 || g.TotalUsedBytes <= 0 {
		return 0
	}
	pct := int((g.TotalUsedBytes * 100) / g.EffectiveQuotaBytes)
	if pct == 0 && g.TotalUsedBytes > 0 {
		return 1
	}
	return pct
}

// NearQuota reports whether usage is at least 80% of quota.
func (g GameStorage) NearQuota() bool { return g.PercentUsed() >= 80 }

// OverQuota reports whether usage has reached or exceeded quota.
func (g GameStorage) OverQuota() bool {
	return g.EffectiveQuotaBytes > 0 && g.TotalUsedBytes >= g.EffectiveQuotaBytes
}

// StorageOverview summarizes site-wide and per-game storage usage, quotas, and
// retention purge eligibility.
type StorageOverview struct {
	Settings             SiteSettings
	TotalUsedBytes       int64
	ActiveBytes          int64
	RetainedDeletedBytes int64
	ActiveFiles          int64
	RetainedDeletedFiles int64
	EligiblePurgeFiles   int64
	EligiblePurgeBytes   int64
	Games                []GameStorage
}

func loadSiteSettings(conn *sqlite.Conn) (SiteSettings, error) {
	ss := SiteSettings{
		SiteName:                 "PBeM Exchange",
		InvitationLifetimeDays:   7,
		ResetLifetimeMinutes:     60,
		MaxUploadBytes:           10 * mib,
		DefaultGameQuotaBytes:    5120 * mib,
		DeletedFileRetentionDays: 30,
	}
	err := store.Query(conn,
		`SELECT site_name, invitation_lifetime_days, reset_lifetime_minutes,
		        max_upload_bytes, default_game_quota_bytes, deleted_file_retention_days,
		        updated_at
		   FROM site_settings WHERE id = 1`,
		func(stmt *sqlite.Stmt) error {
			ss.SiteName = stmt.ColumnText(0)
			ss.InvitationLifetimeDays = int(stmt.ColumnInt64(1))
			ss.ResetLifetimeMinutes = int(stmt.ColumnInt64(2))
			ss.MaxUploadBytes = stmt.ColumnInt64(3)
			ss.DefaultGameQuotaBytes = stmt.ColumnInt64(4)
			ss.DeletedFileRetentionDays = int(stmt.ColumnInt64(5))
			ss.UpdatedAt = unix(stmt.ColumnInt64(6))
			return nil
		})
	return ss, err
}

// SiteSettings returns the current operational settings.
func (s *Service) SiteSettings(ctx context.Context) (SiteSettings, error) {
	var ss SiteSettings
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var err error
		ss, err = loadSiteSettings(conn)
		return err
	})
	return ss, err
}

// UpdateGeneralSettings validates and saves general site settings.
func (s *Service) UpdateGeneralSettings(ctx context.Context, actorID int64, in GeneralSettingsInput) error {
	name := strings.Join(strings.Fields(in.SiteName), " ")
	if name == "" || len(name) > maxSiteNameLen {
		return ErrSiteName
	}
	if in.InvitationLifetimeDays < minInviteDays || in.InvitationLifetimeDays > maxInviteDays {
		return ErrInvitationDays
	}
	if in.ResetLifetimeMinutes < minResetMins || in.ResetLifetimeMinutes > maxResetMins {
		return ErrResetMinutes
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE site_settings
			    SET site_name = ?1,
			        invitation_lifetime_days = ?2,
			        reset_lifetime_minutes = ?3,
			        updated_at = ?4
			  WHERE id = 1`,
			name, in.InvitationLifetimeDays, in.ResetLifetimeMinutes, now.Unix()); err != nil {
			return err
		}
		return auditWithDetail(conn, now, actorID, 0, "settings.update", "site_settings", 1, map[string]any{
			"site_name":                name,
			"invitation_lifetime_days": in.InvitationLifetimeDays,
			"reset_lifetime_minutes":   in.ResetLifetimeMinutes,
		})
	})
}

// UpdateStorageSettings validates and saves storage limits, default quota, and
// deleted-file retention policy.
func (s *Service) UpdateStorageSettings(ctx context.Context, actorID int64, in StorageSettingsInput) error {
	if in.MaxUploadMB < minUploadMB || in.MaxUploadMB > maxUploadMB {
		return ErrMaxUploadMB
	}
	if in.DefaultGameQuotaMB < minQuotaMB || in.DefaultGameQuotaMB > maxQuotaMB {
		return ErrQuotaMB
	}
	if in.DeletedFileRetentionDays < 0 || in.DeletedFileRetentionDays > maxRetention {
		return ErrRetentionDays
	}
	maxBytes := in.MaxUploadMB * mib
	quotaBytes := in.DefaultGameQuotaMB * mib
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE site_settings
			    SET max_upload_bytes = ?1,
			        default_game_quota_bytes = ?2,
			        deleted_file_retention_days = ?3,
			        updated_at = ?4
			  WHERE id = 1`,
			maxBytes, quotaBytes, in.DeletedFileRetentionDays, now.Unix()); err != nil {
			return err
		}
		return auditWithDetail(conn, now, actorID, 0, "storage.settings.update", "site_settings", 1, map[string]any{
			"max_upload_bytes":            maxBytes,
			"default_game_quota_bytes":    quotaBytes,
			"deleted_file_retention_days": in.DeletedFileRetentionDays,
		})
	})
}

// UpdateGameQuota sets a per-game storage quota in MiB, or clears the override
// (using the site default) when quotaMB == 0.
func (s *Service) UpdateGameQuota(ctx context.Context, actorID, gameID, quotaMB int64) error {
	if quotaMB < 0 || quotaMB > maxQuotaMB {
		return ErrQuotaMB
	}
	var quotaBytes any
	var detailQuota int64
	if quotaMB > 0 {
		detailQuota = quotaMB * mib
		quotaBytes = detailQuota
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var exists bool
		if err := store.Query(conn, `SELECT 1 FROM games WHERE id = ?1`,
			func(stmt *sqlite.Stmt) error { exists = true; return nil }, gameID); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		now := s.now().UTC()
		if err := store.Exec(conn, `UPDATE games SET quota_bytes = ?1 WHERE id = ?2`, quotaBytes, gameID); err != nil {
			return err
		}
		detail := map[string]any{"use_default": quotaMB == 0}
		if detailQuota > 0 {
			detail["quota_bytes"] = detailQuota
		}
		return auditWithDetail(conn, now, actorID, gameID, "storage.quota.update", "game", gameID, detail)
	})
}

// StorageOverview computes site-wide and per-game storage usage and retention
// purge eligibility.
func (s *Service) StorageOverview(ctx context.Context) (StorageOverview, error) {
	var ov StorageOverview
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		ss, err := loadSiteSettings(conn)
		if err != nil {
			return err
		}
		ov.Settings = ss

		cutoff := s.now().UTC().Add(-time.Duration(ss.DeletedFileRetentionDays) * 24 * time.Hour).Unix()
		if err := store.Query(conn,
			`SELECT count(*), coalesce(sum(size_bytes), 0)
			   FROM files
			  WHERE deleted_at IS NOT NULL
			    AND deleted_at <= ?1
			    AND purged_at IS NULL
			    AND present_at_lock = 0
			    AND published_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				ov.EligiblePurgeFiles = stmt.ColumnInt64(0)
				ov.EligiblePurgeBytes = stmt.ColumnInt64(1)
				return nil
			}, cutoff); err != nil {
			return err
		}

		return store.Query(conn,
			`SELECT g.id, g.name, g.slug, g.status, coalesce(g.quota_bytes, 0),
			        coalesce(sum(CASE WHEN f.id IS NOT NULL AND f.deleted_at IS NULL AND f.purged_at IS NULL THEN f.size_bytes ELSE 0 END), 0),
			        coalesce(sum(CASE WHEN f.id IS NOT NULL AND f.deleted_at IS NOT NULL AND f.purged_at IS NULL THEN f.size_bytes ELSE 0 END), 0),
			        coalesce(sum(CASE WHEN f.id IS NOT NULL AND f.deleted_at IS NULL AND f.purged_at IS NULL THEN 1 ELSE 0 END), 0),
			        coalesce(sum(CASE WHEN f.id IS NOT NULL AND f.deleted_at IS NOT NULL AND f.purged_at IS NULL THEN 1 ELSE 0 END), 0)
			   FROM games g
			   LEFT JOIN files f ON f.game_id = g.id
			  GROUP BY g.id
			  ORDER BY (coalesce(sum(CASE WHEN f.id IS NOT NULL AND f.purged_at IS NULL THEN f.size_bytes ELSE 0 END), 0)) DESC,
			           g.name COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				gs := GameStorage{
					GameID:               stmt.ColumnInt64(0),
					GameName:             stmt.ColumnText(1),
					GameSlug:             stmt.ColumnText(2),
					GameStatus:           stmt.ColumnText(3),
					CustomQuotaBytes:     stmt.ColumnInt64(4),
					ActiveBytes:          stmt.ColumnInt64(5),
					RetainedDeletedBytes: stmt.ColumnInt64(6),
					ActiveFiles:          stmt.ColumnInt64(7),
					RetainedDeletedFiles: stmt.ColumnInt64(8),
				}
				gs.TotalUsedBytes = gs.ActiveBytes + gs.RetainedDeletedBytes
				if gs.CustomQuotaBytes > 0 {
					gs.EffectiveQuotaBytes = gs.CustomQuotaBytes
				} else {
					gs.EffectiveQuotaBytes = ss.DefaultGameQuotaBytes
				}
				ov.ActiveBytes += gs.ActiveBytes
				ov.RetainedDeletedBytes += gs.RetainedDeletedBytes
				ov.TotalUsedBytes += gs.TotalUsedBytes
				ov.ActiveFiles += gs.ActiveFiles
				ov.RetainedDeletedFiles += gs.RetainedDeletedFiles
				ov.Games = append(ov.Games, gs)
				return nil
			})
	})
	return ov, err
}

// ---- Audit log ----

// AuditEvent is one row from audit_events with joined actor and game labels.
type AuditEvent struct {
	ID             int64
	OccurredAt     time.Time
	ActorAccountID int64
	ActorName      string
	ActorEmail     string
	GameID         int64
	GameSlug       string
	GameName       string
	Action         string
	SubjectType    string
	SubjectID      int64
	Detail         string
}

// Label returns a human-readable description of the event's action.
func (e AuditEvent) Label() string {
	if label, ok := actionLabels[e.Action]; ok {
		return label
	}
	return e.Action
}

// Actor returns the actor's display name, falling back to "System".
func (e AuditEvent) Actor() string {
	if e.ActorName != "" {
		return e.ActorName
	}
	return "System"
}

// Target returns a concise, safe description of what the event acted on.
func (e AuditEvent) Target() string {
	switch e.SubjectType {
	case "game":
		if e.GameName != "" {
			return e.GameName
		}
		if e.SubjectID > 0 {
			return fmt.Sprintf("Game #%d", e.SubjectID)
		}
	case "account":
		if e.SubjectID > 0 {
			return fmt.Sprintf("Account #%d", e.SubjectID)
		}
	case "turn":
		if e.GameName != "" && e.SubjectID > 0 {
			return fmt.Sprintf("%s · Turn #%d", e.GameName, e.SubjectID)
		}
		if e.SubjectID > 0 {
			return fmt.Sprintf("Turn #%d", e.SubjectID)
		}
	case "position":
		if e.GameName != "" && e.SubjectID > 0 {
			return fmt.Sprintf("%s · Position #%d", e.GameName, e.SubjectID)
		}
	case "membership":
		if e.GameName != "" && e.SubjectID > 0 {
			return fmt.Sprintf("%s · Membership #%d", e.GameName, e.SubjectID)
		}
	case "file":
		if e.GameName != "" && e.SubjectID > 0 {
			return fmt.Sprintf("%s · File #%d", e.GameName, e.SubjectID)
		}
	case "invitation":
		if e.GameName != "" && e.SubjectID > 0 {
			return fmt.Sprintf("%s · Invitation #%d", e.GameName, e.SubjectID)
		}
		if e.SubjectID > 0 {
			return fmt.Sprintf("Invitation #%d", e.SubjectID)
		}
	case "site_settings":
		return "Site settings"
	case "storage":
		return "Site storage"
	case "backup":
		return "Site backup"
	}
	if e.GameName != "" {
		if e.SubjectType != "" && e.SubjectID > 0 {
			return fmt.Sprintf("%s · %s #%d", e.GameName, e.SubjectType, e.SubjectID)
		}
		return e.GameName
	}
	if e.SubjectType != "" && e.SubjectID > 0 {
		return fmt.Sprintf("%s #%d", e.SubjectType, e.SubjectID)
	}
	return "—"
}

// AuditFilter controls filtering and pagination for AuditEvents.
type AuditFilter struct {
	Query    string // substring match on actor, game, action, subject_type
	Action   string // exact action or prefix ending with "." (e.g. "turn.")
	GameID   int64
	Page     int
	PageSize int
}

// AuditPage is a paginated slice of audit events.
type AuditPage struct {
	Events   []AuditEvent
	Total    int64
	Page     int
	PageSize int
	HasPrev  bool
	HasNext  bool
}

// AuditActionGroup is one option in the audit log category filter.
type AuditActionGroup struct {
	Prefix string
	Label  string
}

// AuditActionGroups returns the selectable action categories for filtering.
func AuditActionGroups() []AuditActionGroup {
	return []AuditActionGroup{
		{Prefix: "account.", Label: "Accounts"},
		{Prefix: "game.", Label: "Games"},
		{Prefix: "role.", Label: "Roles"},
		{Prefix: "invitation.", Label: "Invitations"},
		{Prefix: "api_token.", Label: "API tokens"},
		{Prefix: "password.", Label: "Passwords"},
		{Prefix: "membership.", Label: "Memberships"},
		{Prefix: "position.", Label: "Positions"},
		{Prefix: "turn.", Label: "Turns"},
		{Prefix: "order.", Label: "Orders"},
		{Prefix: "report.", Label: "Reports"},
		{Prefix: "resource.", Label: "Game resources"},
		{Prefix: "gm_working.", Label: "GM working files"},
		{Prefix: "file.", Label: "Player file visibility"},
		{Prefix: "settings.", Label: "Site settings"},
		{Prefix: "storage.", Label: "Storage & retention"},
		{Prefix: "backup.", Label: "Backups"},
	}
}

func buildAuditWhere(f AuditFilter) (string, []any) {
	var conds []string
	var args []any
	add := func(val any) string {
		args = append(args, val)
		return fmt.Sprintf("?%d", len(args))
	}

	if f.GameID > 0 {
		conds = append(conds, "e.game_id = "+add(f.GameID))
	}
	if act := strings.TrimSpace(f.Action); act != "" {
		if strings.HasSuffix(act, ".") {
			pat := likeEscaper.Replace(act) + "%"
			conds = append(conds, `e.action LIKE `+add(pat)+` ESCAPE '\'`)
		} else {
			conds = append(conds, "e.action = "+add(act))
		}
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		pat := "%" + likeEscaper.Replace(q) + "%"
		p := add(pat)
		conds = append(conds, fmt.Sprintf(
			`(coalesce(a.display_name, '') LIKE %s ESCAPE '\'
			  OR coalesce(a.email, '') LIKE %s ESCAPE '\'
			  OR coalesce(g.name, '') LIKE %s ESCAPE '\'
			  OR coalesce(g.slug, '') LIKE %s ESCAPE '\'
			  OR e.action LIKE %s ESCAPE '\'
			  OR coalesce(e.subject_type, '') LIKE %s ESCAPE '\')`,
			p, p, p, p, p, p))
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

const auditFrom = `
	FROM audit_events e
	LEFT JOIN accounts a ON a.id = e.actor_account_id
	LEFT JOIN games g ON g.id = e.game_id`

const auditSelectCols = `
	SELECT e.id, e.occurred_at,
	       coalesce(e.actor_account_id, 0), coalesce(a.display_name, ''), coalesce(a.email, ''),
	       coalesce(e.game_id, 0), coalesce(g.slug, ''), coalesce(g.name, ''),
	       e.action, coalesce(e.subject_type, ''), coalesce(e.subject_id, 0),
	       coalesce(e.detail, '')`

func scanAuditEvent(stmt *sqlite.Stmt) AuditEvent {
	return AuditEvent{
		ID:             stmt.ColumnInt64(0),
		OccurredAt:     unix(stmt.ColumnInt64(1)),
		ActorAccountID: stmt.ColumnInt64(2),
		ActorName:      stmt.ColumnText(3),
		ActorEmail:     stmt.ColumnText(4),
		GameID:         stmt.ColumnInt64(5),
		GameSlug:       stmt.ColumnText(6),
		GameName:       stmt.ColumnText(7),
		Action:         stmt.ColumnText(8),
		SubjectType:    stmt.ColumnText(9),
		SubjectID:      stmt.ColumnInt64(10),
		Detail:         stmt.ColumnText(11),
	}
}

// AuditEvents returns a filtered, paginated page of audit events, newest first.
func (s *Service) AuditEvents(ctx context.Context, f AuditFilter) (AuditPage, error) {
	page := f.Page
	if page < 1 {
		page = 1
	}
	size := f.PageSize
	if size <= 0 {
		size = defaultAuditPageSize
	}
	if size > maxAuditPageSize {
		size = maxAuditPageSize
	}

	where, args := buildAuditWhere(f)
	res := AuditPage{Page: page, PageSize: size}

	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		if err := store.Query(conn, `SELECT count(*) `+auditFrom+where,
			func(stmt *sqlite.Stmt) error {
				res.Total = stmt.ColumnInt64(0)
				return nil
			}, args...); err != nil {
			return err
		}

		offset := int64((page - 1) * size)
		qArgs := append(append([]any(nil), args...), size, offset)
		limParam := fmt.Sprintf("?%d", len(args)+1)
		offParam := fmt.Sprintf("?%d", len(args)+2)

		return store.Query(conn,
			auditSelectCols+auditFrom+where+
				` ORDER BY e.occurred_at DESC, e.id DESC LIMIT `+limParam+` OFFSET `+offParam,
			func(stmt *sqlite.Stmt) error {
				res.Events = append(res.Events, scanAuditEvent(stmt))
				return nil
			}, qArgs...)
	})
	if err != nil {
		return AuditPage{}, err
	}
	res.HasPrev = page > 1
	res.HasNext = int64(page*size) < res.Total
	return res, nil
}

// ExportAuditEvents streams all matching audit events (newest first) to fn.
func (s *Service) ExportAuditEvents(ctx context.Context, f AuditFilter, fn func(AuditEvent) error) error {
	where, args := buildAuditWhere(f)
	return s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			auditSelectCols+auditFrom+where+` ORDER BY e.occurred_at DESC, e.id DESC`,
			func(stmt *sqlite.Stmt) error {
				return fn(scanAuditEvent(stmt))
			}, args...)
	})
}
