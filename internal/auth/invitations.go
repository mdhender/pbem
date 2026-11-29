// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package auth

import (
	"context"
	"fmt"
	"time"

	"zombiezen.com/go/sqlite"

	pbmail "github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/store"
)

// RoleAdministrator is the site role an invitation may grant.
const RoleAdministrator = "administrator"

// maxInvitationDays bounds the life an inviter may choose.
const maxInvitationDays = 30

// Invitation is an invitation to the site or to a game.
type Invitation struct {
	ID        int64
	Email     string
	SiteRole  string // "administrator", or empty
	InvitedBy int64  // 0 when issued by the operator from the command line
	CreatedAt time.Time
	ExpiresAt time.Time

	// Set for a game invitation.
	GameID       int64
	GameName     string
	Role         string // "gamemaster" or "player"
	PositionID   int64
	PositionCode string // the game's identifier for the position, e.g. "104"
	PositionName string

	// Status is "Pending", "Accepted", "Expired" or "Revoked".
	Status string

	// AccountExists reports whether an account already has this email
	// address. Set by LookupInvitation only.
	AccountExists bool
}

// Scope describes what the invitation grants.
func (inv Invitation) Scope() string {
	switch {
	case inv.GameID == 0 && inv.SiteRole == RoleAdministrator:
		return "Site administrator"
	case inv.GameID == 0:
		return "Site"
	case inv.Role == "gamemaster":
		return inv.GameName + " · Gamemaster"
	case inv.PositionName != "":
		return fmt.Sprintf("%s · Player, %s — %s", inv.GameName, inv.PositionCode, inv.PositionName)
	default:
		return fmt.Sprintf("%s · Player, %s", inv.GameName, inv.PositionCode)
	}
}

// Pending reports whether the invitation can still be accepted.
func (inv Invitation) Pending() bool { return inv.Status == "Pending" }

const invitationColumns = `
	SELECT i.id, i.email, coalesce(i.site_role, ''), coalesce(i.invited_by, 0), i.created_at, i.expires_at,
	       coalesce(i.game_id, 0), coalesce(g.name, ''), coalesce(i.role, ''),
	       coalesce(i.position_id, 0), coalesce(p.identifier, ''), coalesce(p.display_name, ''),
	       i.accepted_at IS NOT NULL, i.revoked_at IS NOT NULL
	  FROM invitations i
	  LEFT JOIN games g ON g.id = i.game_id
	  LEFT JOIN positions p ON p.id = i.position_id`

func scanInvitation(stmt *sqlite.Stmt, now time.Time) Invitation {
	inv := Invitation{
		ID:           stmt.ColumnInt64(0),
		Email:        stmt.ColumnText(1),
		SiteRole:     stmt.ColumnText(2),
		InvitedBy:    stmt.ColumnInt64(3),
		CreatedAt:    unix(stmt.ColumnInt64(4)),
		ExpiresAt:    unix(stmt.ColumnInt64(5)),
		GameID:       stmt.ColumnInt64(6),
		GameName:     stmt.ColumnText(7),
		Role:         stmt.ColumnText(8),
		PositionID:   stmt.ColumnInt64(9),
		PositionCode: stmt.ColumnText(10),
		PositionName: stmt.ColumnText(11),
	}
	switch {
	case stmt.ColumnBool(13):
		inv.Status = "Revoked"
	case stmt.ColumnBool(12):
		inv.Status = "Accepted"
	case !inv.ExpiresAt.After(now):
		inv.Status = "Expired"
	default:
		inv.Status = "Pending"
	}
	return inv
}

// NewSiteInvitation describes a site invitation to create.
type NewSiteInvitation struct {
	Email     string
	SiteRole  string // RoleAdministrator, or empty
	InvitedBy int64  // the administrator creating it; 0 for the operator
	Days      int    // life in days; 0 means the default of 7
	SendEmail bool   // also email the link to Email
}

// CreateSiteInvitation creates an invitation to join the site and returns the
// link that accepts it. The link is not stored and cannot be shown again; the
// caller passes it to the invitee, by email or any other channel.
//
// If SendEmail is set and the message cannot be sent, the invitation still
// exists: link is returned together with the mail error.
func (s *Service) CreateSiteInvitation(ctx context.Context, in NewSiteInvitation) (link string, err error) {
	email, err := normalizeEmail(in.Email)
	if err != nil {
		return "", err
	}
	if in.SiteRole != "" && in.SiteRole != RoleAdministrator {
		return "", fmt.Errorf("auth: unknown site role %q", in.SiteRole)
	}
	if in.Days != 0 && (in.Days < 1 || in.Days > maxInvitationDays) {
		return "", fmt.Errorf("auth: an invitation lasts between 1 and %d days", maxInvitationDays)
	}

	token, digest := newToken()
	now := s.now()
	siteName := "PBeM Exchange"
	life := InvitationLifetime
	if in.Days != 0 {
		life = time.Duration(in.Days) * 24 * time.Hour
	}
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		if err := store.Query(conn,
			`SELECT site_name, invitation_lifetime_days FROM site_settings WHERE id = 1`,
			func(stmt *sqlite.Stmt) error {
				if n := stmt.ColumnText(0); n != "" {
					siteName = n
				}
				if in.Days == 0 {
					if d := stmt.ColumnInt64(1); d >= 1 && d <= maxInvitationDays {
						life = time.Duration(d) * 24 * time.Hour
					}
				}
				return nil
			}); err != nil {
			return err
		}
		var siteRole any
		if in.SiteRole != "" {
			siteRole = in.SiteRole
		}
		if err := store.Exec(conn,
			`INSERT INTO invitations (token_hash, email, site_role, invited_by, created_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
			digest, email, siteRole, nullable(in.InvitedBy), now.Unix(), now.Add(life).Unix()); err != nil {
			return err
		}
		return audit(conn, now, in.InvitedBy, 0, "invitation.create", "invitation", conn.LastInsertRowID())
	})
	if err != nil {
		return "", err
	}
	link = s.publicURL + "/invitations/accept?token=" + token
	if !in.SendEmail {
		return link, nil
	}
	return link, s.mailer.Send(ctx, pbmail.Message{
		To:      email,
		Subject: fmt.Sprintf("You have been invited to %s", siteName),
		Text: fmt.Sprintf(`You have been invited to %s, a file exchange for play-by-email games.

To accept, open this link:

%s

The link can be used once and expires on %s.
`, siteName, link, now.Add(life).UTC().Format("January 2, 2006 at 15:04 UTC")),
	})
}

// Invitations lists the most recent invitations, newest first.
func (s *Service) Invitations(ctx context.Context) ([]Invitation, error) {
	var list []Invitation
	now := s.now()
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn, invitationColumns+` ORDER BY i.created_at DESC, i.id DESC LIMIT 200`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, scanInvitation(stmt, now))
				return nil
			})
	})
	return list, err
}

// RevokeInvitation cancels a pending invitation. Revoking one that is not
// pending does nothing.
func (s *Service) RevokeInvitation(ctx context.Context, id, revokedBy int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		now := s.now()
		if err := store.Exec(conn,
			`UPDATE invitations SET revoked_at = ?1
			  WHERE id = ?2 AND revoked_at IS NULL AND accepted_at IS NULL AND expires_at > ?1`,
			now.Unix(), id); err != nil {
			return err
		}
		if conn.Changes() == 0 {
			return nil
		}
		return audit(conn, now, revokedBy, 0, "invitation.revoke", "invitation", id)
	})
}

// ReissueInvitation creates a fresh single-use invitation with the same email
// and scope as an existing non-accepted invitation. If the original invitation
// is still pending, it is revoked atomically. The new link is shown once.
func (s *Service) ReissueInvitation(ctx context.Context, id, actorID int64, sendEmail bool) (link string, err error) {
	token, digest := newToken()
	now := s.now()
	siteName := "PBeM Exchange"
	life := InvitationLifetime
	var orig Invitation
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var found bool
		if err := store.Query(conn, invitationColumns+` WHERE i.id = ?1`,
			func(stmt *sqlite.Stmt) error {
				orig = scanInvitation(stmt, now)
				found = true
				return nil
			}, id); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if orig.Status == "Accepted" {
			return ErrInvitationAccepted
		}
		if err := store.Query(conn,
			`SELECT site_name, invitation_lifetime_days FROM site_settings WHERE id = 1`,
			func(stmt *sqlite.Stmt) error {
				if n := stmt.ColumnText(0); n != "" {
					siteName = n
				}
				if d := stmt.ColumnInt64(1); d >= 1 && d <= maxInvitationDays {
					life = time.Duration(d) * 24 * time.Hour
				}
				return nil
			}); err != nil {
			return err
		}
		if orig.GameID != 0 {
			var gameStatus string
			if err := store.Query(conn, `SELECT status FROM games WHERE id = ?1`,
				func(stmt *sqlite.Stmt) error { gameStatus = stmt.ColumnText(0); return nil },
				orig.GameID); err != nil {
				return err
			}
			if gameStatus != "active" {
				return ErrGameArchived
			}
		}
		if orig.PositionID != 0 {
			var posStatus string
			if err := store.Query(conn, `SELECT status FROM positions WHERE id = ?1`,
				func(stmt *sqlite.Stmt) error { posStatus = stmt.ColumnText(0); return nil },
				orig.PositionID); err != nil {
				return err
			}
			if posStatus != "active" {
				return ErrPositionRetired
			}
			var holder int64
			if err := store.Query(conn,
				`SELECT membership_id FROM position_assignments WHERE position_id = ?1 AND ended_at IS NULL`,
				func(stmt *sqlite.Stmt) error { holder = stmt.ColumnInt64(0); return nil },
				orig.PositionID); err != nil {
				return err
			}
			if holder != 0 {
				return ErrPositionTaken
			}
		}
		if err := store.Exec(conn,
			`UPDATE invitations SET revoked_at = ?1
			  WHERE id = ?2 AND revoked_at IS NULL AND accepted_at IS NULL`,
			now.Unix(), orig.ID); err != nil {
			return err
		}
		var role, siteRole any
		if orig.Role != "" {
			role = orig.Role
		}
		if orig.SiteRole != "" {
			siteRole = orig.SiteRole
		}
		if err := store.Exec(conn,
			`INSERT INTO invitations (token_hash, email, game_id, role, position_id, site_role, invited_by, created_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)`,
			digest, orig.Email, nullable(orig.GameID), role, nullable(orig.PositionID),
			siteRole, nullable(actorID), now.Unix(), now.Add(life).Unix()); err != nil {
			return err
		}
		return audit(conn, now, actorID, orig.GameID, "invitation.reissue", "invitation", conn.LastInsertRowID())
	})
	if err != nil {
		return "", err
	}
	link = s.publicURL + "/invitations/accept?token=" + token
	if !sendEmail {
		return link, nil
	}
	subject := fmt.Sprintf("You have been invited to %s", siteName)
	body := fmt.Sprintf(`You have been invited to %s, a file exchange for play-by-email games.

To accept, open this link:

%s

The link can be used once and expires on %s.
`, siteName, link, now.Add(life).UTC().Format("January 2, 2006 at 15:04 UTC"))
	if orig.GameID != 0 {
		subject = fmt.Sprintf("You have been invited to %s on %s", orig.GameName, siteName)
		body = fmt.Sprintf(`You have been invited to join %s (%s) on %s.

To accept, open this link:

%s

The link can be used once and expires on %s.
`, orig.GameName, orig.Scope(), siteName, link, now.Add(life).UTC().Format("January 2, 2006 at 15:04 UTC"))
	}
	return link, s.mailer.Send(ctx, pbmail.Message{To: orig.Email, Subject: subject, Text: body})
}

// LookupInvitation returns the pending invitation a link refers to, or
// ErrInvalidToken if the link is unknown, used, revoked or expired.
func (s *Service) LookupInvitation(ctx context.Context, token string) (Invitation, error) {
	var inv Invitation
	err := s.db.Do(ctx, func(conn *sqlite.Conn) (err error) {
		if inv, err = s.pendingInvitation(conn, token); err != nil {
			return err
		}
		_, inv.AccountExists, err = findAccount(conn, "email", inv.Email)
		return err
	})
	return inv, err
}

func (s *Service) pendingInvitation(conn *sqlite.Conn, token string) (inv Invitation, err error) {
	if token == "" {
		return Invitation{}, ErrInvalidToken
	}
	now := s.now()
	err = store.Query(conn, invitationColumns+` WHERE i.token_hash = ?1`,
		func(stmt *sqlite.Stmt) error {
			inv = scanInvitation(stmt, now)
			return nil
		}, digestOf(token))
	if err != nil {
		return Invitation{}, err
	}
	if !inv.Pending() {
		return Invitation{}, ErrInvalidToken
	}
	return inv, nil
}

// AcceptAsAccount accepts an invitation for an account that is already signed
// in. No account is created; the invitation's grants are added to accountID.
func (s *Service) AcceptAsAccount(ctx context.Context, token string, accountID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		inv, err := s.pendingInvitation(conn, token)
		if err != nil {
			return err
		}
		return applyInvitation(conn, inv, accountID, s.now())
	})
}

// AcceptWithPassword accepts an invitation for the existing account that has
// the invited email address, proving ownership with its password, and signs
// that account in. No duplicate account is created.
func (s *Service) AcceptWithPassword(ctx context.Context, token, password, userAgent string) (session string, err error) {
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		inv, err := s.pendingInvitation(conn, token)
		if err != nil {
			return err
		}
		acct, ok, err := findAccount(conn, "email", inv.Email)
		if err != nil {
			return err
		}
		if !ok || !passwordMatches(acct.hash, password) || !acct.active {
			return ErrInvalidCredentials
		}
		now := s.now()
		if err := applyInvitation(conn, inv, acct.ID, now); err != nil {
			return err
		}
		session, err = createSession(conn, acct.ID, userAgent, now)
		return err
	})
	return session, err
}

// AcceptNewAccount accepts an invitation by creating the account it invites,
// and signs the new account in. The account's email address is the invited
// one. It returns ErrAccountExists if that address already has an account.
func (s *Service) AcceptNewAccount(ctx context.Context, token, displayName, password, userAgent string) (session string, err error) {
	displayName, err = normalizeDisplayName(displayName)
	if err != nil {
		return "", err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return "", err
	}
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		inv, err := s.pendingInvitation(conn, token)
		if err != nil {
			return err
		}
		if _, exists, err := findAccount(conn, "email", inv.Email); err != nil {
			return err
		} else if exists {
			return ErrAccountExists
		}
		now := s.now()
		if err := store.Exec(conn,
			`INSERT INTO accounts (email, display_name, password_hash, created_at, updated_at)
			 VALUES (?1, ?2, ?3, ?4, ?4)`,
			inv.Email, displayName, hash, now.Unix()); err != nil {
			return err
		}
		accountID := conn.LastInsertRowID()
		if err := audit(conn, now, accountID, 0, "account.create", "account", accountID); err != nil {
			return err
		}
		if err := applyInvitation(conn, inv, accountID, now); err != nil {
			return err
		}
		session, err = createSession(conn, accountID, userAgent, now)
		return err
	})
	return session, err
}

// applyInvitation marks the invitation accepted and gives accountID what it
// grants: a site role, a game membership, and control of a position.
func applyInvitation(conn *sqlite.Conn, inv Invitation, accountID int64, now time.Time) error {
	if err := store.Exec(conn, `UPDATE invitations SET accepted_at = ?1, accepted_by = ?2 WHERE id = ?3`,
		now.Unix(), accountID, inv.ID); err != nil {
		return err
	}
	if inv.SiteRole != "" {
		if err := store.Exec(conn,
			`INSERT INTO site_roles (account_id, role, granted_by, granted_at) VALUES (?1, ?2, ?3, ?4)
			 ON CONFLICT DO NOTHING`,
			accountID, inv.SiteRole, nullable(inv.InvitedBy), now.Unix()); err != nil {
			return err
		}
	}
	if inv.GameID != 0 {
		var gameStatus string
		if err := store.Query(conn, `SELECT status FROM games WHERE id = ?1`,
			func(stmt *sqlite.Stmt) error { gameStatus = stmt.ColumnText(0); return nil },
			inv.GameID); err != nil {
			return err
		}
		if gameStatus != "active" {
			return ErrGameArchived
		}
		if inv.PositionID != 0 {
			var posStatus string
			if err := store.Query(conn, `SELECT status FROM positions WHERE id = ?1`,
				func(stmt *sqlite.Stmt) error { posStatus = stmt.ColumnText(0); return nil },
				inv.PositionID); err != nil {
				return err
			}
			if posStatus != "active" {
				return ErrPositionRetired
			}
		}
		// An existing membership is reused, and reactivated if it was retired.
		if err := store.Exec(conn,
			`INSERT INTO memberships (game_id, account_id, role, created_at) VALUES (?1, ?2, ?3, ?4)
			 ON CONFLICT (game_id, account_id, role) DO UPDATE SET status = 'active', retired_at = NULL`,
			inv.GameID, accountID, inv.Role, now.Unix()); err != nil {
			return err
		}
		if inv.PositionID != 0 {
			var membershipID, holder int64
			if err := store.Query(conn,
				`SELECT id FROM memberships WHERE game_id = ?1 AND account_id = ?2 AND role = ?3`,
				func(stmt *sqlite.Stmt) error { membershipID = stmt.ColumnInt64(0); return nil },
				inv.GameID, accountID, inv.Role); err != nil {
				return err
			}
			if err := store.Query(conn,
				`SELECT membership_id FROM position_assignments WHERE position_id = ?1 AND ended_at IS NULL`,
				func(stmt *sqlite.Stmt) error { holder = stmt.ColumnInt64(0); return nil },
				inv.PositionID); err != nil {
				return err
			}
			switch holder {
			case membershipID: // already theirs
			case 0:
				if err := store.Exec(conn,
					`INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at)
					 VALUES (?1, ?2, ?3, ?4)`,
					inv.GameID, inv.PositionID, membershipID, now.Unix()); err != nil {
					return err
				}
			default:
				return ErrPositionTaken
			}
		}
	}
	return audit(conn, now, accountID, inv.GameID, "invitation.accept", "invitation", inv.ID)
}
