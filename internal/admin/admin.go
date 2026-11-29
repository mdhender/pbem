// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package admin implements site administration: accounts, games and role
// assignments (goals.md §8, §12 milestone 2).
//
// Site administrators manage accounts, games and roles. Administration grants
// no gamemaster rights and never reads private game files or passwords.
package admin

import (
	"context"
	"encoding/json"
	"net/mail"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/cerrs"
	"github.com/mdhender/pbem/internal/store"
)

const (
	ErrNotFound             = cerrs.Error("not found")
	ErrInvalidEmail         = cerrs.Error("the email address is not valid")
	ErrDisplayName          = cerrs.Error("a display name is required")
	ErrEmailTaken           = cerrs.Error("an account with that email address already exists")
	ErrInvalidStatus        = cerrs.Error("the status is not valid")
	ErrCannotSuspendSelf    = cerrs.Error("you cannot suspend your own account")
	ErrCannotRevokeSelf     = cerrs.Error("you cannot revoke your own administrator role")
	ErrLastAdministrator    = cerrs.Error("cannot remove or suspend the last active administrator")
	ErrAccountSuspended     = cerrs.Error("cannot assign a role to a suspended account")
	ErrAlreadyAdministrator = cerrs.Error("that account is already a site administrator")
	ErrGameName             = cerrs.Error("a game name is required")
	ErrInvalidSlug          = cerrs.Error("the slug must use lowercase letters, digits and hyphens")
	ErrSlugTaken            = cerrs.Error("a game with that slug already exists")
	ErrGameArchived         = cerrs.Error("cannot assign a gamemaster to an archived game")
	ErrAlreadyGamemaster    = cerrs.Error("that account is already a gamemaster for this game")
	ErrSiteName             = cerrs.Error("a site name is required (at most 80 characters)")
	ErrInvitationDays       = cerrs.Error("invitation lifetime must be between 1 and 30 days")
	ErrResetMinutes         = cerrs.Error("password reset lifetime must be between 5 and 1440 minutes")
	ErrMaxUploadMB          = cerrs.Error("maximum upload size must be between 1 and 500 MB")
	ErrQuotaMB              = cerrs.Error("game quota must be between 1 and 1048576 MB")
	ErrRetentionDays        = cerrs.Error("deleted-file retention must be between 0 and 3650 days")
)

const (
	maxDisplayName = 80
	maxGameName    = 100
	maxSlugLen     = 64
)

// Service implements site administration rules. It is safe for concurrent use.
type Service struct {
	db  *store.Store
	now func() time.Time
}

// New returns an administration Service backed by db.
func New(db *store.Store) *Service {
	return &Service{db: db, now: time.Now}
}

// Overview summarizes site state for the administration landing page.
type Overview struct {
	Accounts           int64
	ActiveAccounts     int64
	SuspendedAccounts  int64
	ActiveGames        int64
	ArchivedGames      int64
	PendingInvitations int64
	StorageUsedBytes   int64
	StoredFiles        int64
	RecentActivity     []Activity
}

// Activity is a recent row from audit_events.
type Activity struct {
	ID         int64
	OccurredAt time.Time
	ActorName  string
	ActorEmail string
	GameName   string
	Action     string
}

var actionLabels = map[string]string{
	"account.create":          "Account created",
	"account.update":          "Account updated",
	"account.suspend":         "Account suspended",
	"account.reactivate":      "Account reactivated",
	"game.create":             "Game created",
	"game.update":             "Game updated",
	"game.archive":            "Game archived",
	"game.reactivate":         "Game reactivated",
	"role.admin.grant":        "Administrator granted",
	"role.admin.revoke":       "Administrator revoked",
	"role.gm.assign":          "Gamemaster assigned",
	"role.gm.revoke":          "Gamemaster revoked",
	"invitation.create":       "Invitation created",
	"invitation.accept":       "Invitation accepted",
	"invitation.revoke":       "Invitation revoked",
	"invitation.reissue":      "Invitation reissued",
	"api_token.create":        "API token created",
	"api_token.revoke":        "API token revoked",
	"password.change":         "Password changed",
	"password.reset.request":  "Password reset requested",
	"password.reset.complete": "Password reset completed",
	"position.create":         "Position created",
	"position.update":         "Position updated",
	"position.retire":         "Position retired",
	"position.reactivate":     "Position reactivated",
	"position.assign":         "Position assigned",
	"position.unassign":       "Position unassigned",
	"membership.retire":       "Player retired",
	"membership.reactivate":   "Player reactivated",
	"turn.create":             "Turn created",
	"turn.update":             "Turn updated",
	"turn.open":               "Turn opened",
	"turn.lock":               "Turn locked",
	"turn.reopen":             "Turn reopened",
	"turn.publish":            "Turn published",
	"turn.archive":            "Turn archived",
	"game.settings.update":    "Game settings updated",
	"order.upload":            "Order uploaded",
	"order.replace":           "Order replaced",
	"order.delete":            "Order deleted",
	"report.import":           "Reports imported",
	"report.stage":            "Report staged",
	"report.staged.delete":    "Staged report removed",
	"report.correct":          "Published report corrected",
	"resource.upload":         "Game resource uploaded",
	"resource.replace":        "Game resource replaced",
	"resource.delete":         "Game resource removed",
	"gm_working.upload":       "GM working file uploaded",
	"gm_working.replace":      "GM working file replaced",
	"gm_working.delete":       "GM working file removed",
	"file.hide":               "File hidden by player",
	"file.unhide":             "File restored by player",
	"settings.update":         "Site settings updated",
	"storage.settings.update": "Storage defaults updated",
	"storage.quota.update":    "Game quota updated",
	"storage.purge":           "Deleted files purged",
	"backup.create":           "Backup created",
}

// Label returns a human-readable description of the event.
func (a Activity) Label() string {
	if label, ok := actionLabels[a.Action]; ok {
		return label
	}
	return a.Action
}

// Actor returns the actor's display name, falling back to "System".
func (a Activity) Actor() string {
	if a.ActorName != "" {
		return a.ActorName
	}
	return "System"
}

// Overview returns counts and recent audit events for /admin.
func (s *Service) Overview(ctx context.Context) (Overview, error) {
	var ov Overview
	now := s.now().Unix()
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		if err := store.Query(conn,
			`SELECT count(*),
			        coalesce(sum(CASE WHEN status = 'active' THEN 1 ELSE 0 END), 0),
			        coalesce(sum(CASE WHEN status = 'suspended' THEN 1 ELSE 0 END), 0)
			   FROM accounts`,
			func(stmt *sqlite.Stmt) error {
				ov.Accounts = stmt.ColumnInt64(0)
				ov.ActiveAccounts = stmt.ColumnInt64(1)
				ov.SuspendedAccounts = stmt.ColumnInt64(2)
				return nil
			}); err != nil {
			return err
		}
		if err := store.Query(conn,
			`SELECT coalesce(sum(CASE WHEN status = 'active' THEN 1 ELSE 0 END), 0),
			        coalesce(sum(CASE WHEN status = 'archived' THEN 1 ELSE 0 END), 0)
			   FROM games`,
			func(stmt *sqlite.Stmt) error {
				ov.ActiveGames = stmt.ColumnInt64(0)
				ov.ArchivedGames = stmt.ColumnInt64(1)
				return nil
			}); err != nil {
			return err
		}
		if err := store.Query(conn,
			`SELECT count(*) FROM invitations
			  WHERE accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ?1`,
			func(stmt *sqlite.Stmt) error {
				ov.PendingInvitations = stmt.ColumnInt64(0)
				return nil
			}, now); err != nil {
			return err
		}
		if err := store.Query(conn,
			`SELECT coalesce(sum(size_bytes), 0), count(*)
			   FROM files
			  WHERE purged_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				ov.StorageUsedBytes = stmt.ColumnInt64(0)
				ov.StoredFiles = stmt.ColumnInt64(1)
				return nil
			}); err != nil {
			return err
		}
		return store.Query(conn,
			`SELECT e.id, e.occurred_at, coalesce(a.display_name, ''), coalesce(a.email, ''),
			        coalesce(g.name, ''), e.action
			   FROM audit_events e
			   LEFT JOIN accounts a ON a.id = e.actor_account_id
			   LEFT JOIN games g ON g.id = e.game_id
			  ORDER BY e.occurred_at DESC, e.id DESC
			  LIMIT 15`,
			func(stmt *sqlite.Stmt) error {
				ov.RecentActivity = append(ov.RecentActivity, Activity{
					ID:         stmt.ColumnInt64(0),
					OccurredAt: unix(stmt.ColumnInt64(1)),
					ActorName:  stmt.ColumnText(2),
					ActorEmail: stmt.ColumnText(3),
					GameName:   stmt.ColumnText(4),
					Action:     stmt.ColumnText(5),
				})
				return nil
			})
	})
	return ov, err
}

func normalizeEmail(email string) (string, error) {
	email = strings.TrimSpace(email)
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 {
		return "", ErrInvalidEmail
	}
	return strings.ToLower(email), nil
}

func normalizeDisplayName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || len(name) > maxDisplayName {
		return "", ErrDisplayName
	}
	return name, nil
}

func normalizeGameName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || len(name) > maxGameName {
		return "", ErrGameName
	}
	return name, nil
}

func normalizeSlug(slug string) (string, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" || len(slug) > maxSlugLen {
		return "", ErrInvalidSlug
	}
	prevHyphen := true
	for i := range len(slug) {
		c := slug[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			prevHyphen = false
		case c == '-' && !prevHyphen && i < len(slug)-1:
			prevHyphen = true
		default:
			return "", ErrInvalidSlug
		}
	}
	return slug, nil
}

func nullable(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func unix(seconds int64) time.Time {
	if seconds == 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

func audit(conn *sqlite.Conn, now time.Time, actor, gameID int64, action, subjectType string, subjectID int64) error {
	return auditWithDetail(conn, now, actor, gameID, action, subjectType, subjectID, nil)
}

func auditWithDetail(conn *sqlite.Conn, now time.Time, actor, gameID int64, action, subjectType string, subjectID int64, detail any) error {
	var detailJSON any
	if detail != nil {
		raw, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		detailJSON = string(raw)
	}
	return store.Exec(conn,
		`INSERT INTO audit_events (occurred_at, actor_account_id, game_id, action, subject_type, subject_id, detail)
		 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
		now.Unix(), nullable(actor), nullable(gameID), action, subjectType, nullable(subjectID), detailJSON)
}

func countActiveAdmins(conn *sqlite.Conn) (int64, error) {
	var n int64
	err := store.Query(conn,
		`SELECT count(*) FROM site_roles r JOIN accounts a ON a.id = r.account_id
		  WHERE r.role = 'administrator' AND a.status = 'active'`,
		func(stmt *sqlite.Stmt) error { n = stmt.ColumnInt64(0); return nil })
	return n, err
}
