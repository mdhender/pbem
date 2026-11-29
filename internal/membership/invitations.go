// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package membership

import (
	"context"
	"fmt"
	"time"

	"zombiezen.com/go/sqlite"

	pbmail "github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/store"
)

// Invitation is a game-scoped invitation as seen by a gamemaster.
type Invitation struct {
	ID           int64
	Email        string
	Role         string // "player" or "gamemaster"
	PositionID   int64
	PositionCode string
	PositionName string
	CreatedAt    time.Time
	ExpiresAt    time.Time
	Status       string // "Pending", "Accepted", "Expired", or "Revoked"
}

// Pending reports whether the invitation can still be accepted.
func (inv Invitation) Pending() bool { return inv.Status == "Pending" }

// PositionLabel formats the invited position, or returns the role if none.
func (inv Invitation) PositionLabel() string {
	if inv.PositionCode == "" {
		return inv.Role
	}
	if inv.PositionName != "" {
		return inv.PositionCode + " — " + inv.PositionName
	}
	return inv.PositionCode
}

// InvitePlayerInput describes a player invitation created by a gamemaster.
type InvitePlayerInput struct {
	Email       string
	Identifier  string // game-specific position identifier, e.g. "104"
	DisplayName string // optional position display name, e.g. "Westmarch"
	Days        int    // life in days; 0 means default (7)
	SendEmail   bool   // also email the link to Email
}

// InvitePlayer creates a player invitation for gameID and returns its single-use
// acceptance link. If a position with Identifier does not exist yet, it is
// created unassigned in the same transaction; if an unassigned active position
// with that identifier already exists and has no pending invitation, it is
// reused.
//
// If SendEmail is set and the message cannot be sent, the invitation still
// exists: link is returned together with the mail error.
func (s *Service) InvitePlayer(ctx context.Context, actorID, gameID int64, in InvitePlayerInput) (link string, err error) {
	email, err := normalizeEmail(in.Email)
	if err != nil {
		return "", err
	}
	identifier, err := normalizeIdentifier(in.Identifier)
	if err != nil {
		return "", err
	}
	displayName, err := normalizePositionName(in.DisplayName)
	if err != nil {
		return "", err
	}
	if in.Days != 0 && (in.Days < 1 || in.Days > maxInvitationDays) {
		return "", ErrInvalidDays
	}

	token, digest := newToken()
	now := s.now()
	siteName := "PBeM Exchange"
	days := in.Days
	if days == 0 {
		days = defaultInvitationDays
	}
	life := time.Duration(days) * 24 * time.Hour
	var gameName, posCode, posName string

	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		if err := store.Query(conn,
			`SELECT site_name, invitation_lifetime_days FROM site_settings WHERE id = 1`,
			func(stmt *sqlite.Stmt) error {
				if n := stmt.ColumnText(0); n != "" {
					siteName = n
				}
				if in.Days == 0 {
					if d := int(stmt.ColumnInt64(1)); d >= 1 && d <= maxInvitationDays {
						life = time.Duration(d) * 24 * time.Hour
					}
				}
				return nil
			}); err != nil {
			return err
		}
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		gameName = g.Name

		var posID int64
		var posStatus, existingCode, existingName string
		if err := store.Query(conn,
			`SELECT id, identifier, coalesce(display_name, ''), status
			   FROM positions WHERE game_id = ?1 AND lower(identifier) = lower(?2)`,
			func(stmt *sqlite.Stmt) error {
				posID = stmt.ColumnInt64(0)
				existingCode = stmt.ColumnText(1)
				existingName = stmt.ColumnText(2)
				posStatus = stmt.ColumnText(3)
				return nil
			}, gameID, identifier); err != nil {
			return err
		}

		if posID != 0 {
			if posStatus != "active" {
				return ErrPositionRetired
			}
			var holder int64
			if err := store.Query(conn,
				`SELECT membership_id FROM position_assignments
				  WHERE position_id = ?1 AND ended_at IS NULL`,
				func(stmt *sqlite.Stmt) error { holder = stmt.ColumnInt64(0); return nil },
				posID); err != nil {
				return err
			}
			if holder != 0 {
				return ErrPositionTaken
			}
			var pending int64
			if err := store.Query(conn,
				`SELECT id FROM invitations
				  WHERE position_id = ?1 AND accepted_at IS NULL
				    AND revoked_at IS NULL AND expires_at > ?2
				  LIMIT 1`,
				func(stmt *sqlite.Stmt) error { pending = stmt.ColumnInt64(0); return nil },
				posID, now.Unix()); err != nil {
				return err
			}
			if pending != 0 {
				return ErrInvitationPending
			}
			posCode = existingCode
			posName = existingName
			if displayName != "" && displayName != existingName {
				if err := store.Exec(conn,
					`UPDATE positions SET display_name = ?1 WHERE id = ?2`,
					displayName, posID); err != nil {
					return err
				}
				posName = displayName
				if err := audit(conn, now, actorID, gameID, "position.update", "position", posID); err != nil {
					return err
				}
			}
		} else {
			if err := store.Exec(conn,
				`INSERT INTO positions (game_id, identifier, display_name, created_at)
				 VALUES (?1, ?2, ?3, ?4)`,
				gameID, identifier, nullableText(displayName), now.Unix()); err != nil {
				return err
			}
			posID = conn.LastInsertRowID()
			posCode = identifier
			posName = displayName
			if err := audit(conn, now, actorID, gameID, "position.create", "position", posID); err != nil {
				return err
			}
		}

		if err := store.Exec(conn,
			`INSERT INTO invitations (token_hash, email, game_id, role, position_id, invited_by, created_at, expires_at)
			 VALUES (?1, ?2, ?3, 'player', ?4, ?5, ?6, ?7)`,
			digest, email, gameID, posID, actorID, now.Unix(), now.Add(life).Unix()); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "invitation.create", "invitation", conn.LastInsertRowID())
	})
	if err != nil {
		return "", err
	}

	link = s.publicURL + "/invitations/accept?token=" + token
	if !in.SendEmail {
		return link, nil
	}

	posDesc := posCode
	if posName != "" {
		posDesc += " — " + posName
	}
	return link, s.mailer.Send(ctx, pbmail.Message{
		To:      email,
		Subject: fmt.Sprintf("You have been invited to %s on %s", gameName, siteName),
		Text: fmt.Sprintf(`You have been invited to join %s (position %s) on %s.

To accept, open this link:

%s

The link can be used once and expires on %s.
`, gameName, posDesc, siteName, link, now.Add(life).UTC().Format("January 2, 2006 at 15:04 UTC")),
	})
}

// Invitations lists invitations for gameID, newest first.
func (s *Service) Invitations(ctx context.Context, actorID, gameID int64) (Game, []Invitation, error) {
	var g Game
	var list []Invitation
	now := s.now()
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var err error
		g, err = requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		return store.Query(conn,
			`SELECT i.id, i.email, coalesce(i.role, ''), coalesce(i.position_id, 0),
			        coalesce(p.identifier, ''), coalesce(p.display_name, ''),
			        i.created_at, i.expires_at,
			        i.accepted_at IS NOT NULL, i.revoked_at IS NOT NULL
			   FROM invitations i
			   LEFT JOIN positions p ON p.id = i.position_id
			  WHERE i.game_id = ?1
			  ORDER BY i.created_at DESC, i.id DESC
			  LIMIT 200`,
			func(stmt *sqlite.Stmt) error {
				inv := Invitation{
					ID:           stmt.ColumnInt64(0),
					Email:        stmt.ColumnText(1),
					Role:         stmt.ColumnText(2),
					PositionID:   stmt.ColumnInt64(3),
					PositionCode: stmt.ColumnText(4),
					PositionName: stmt.ColumnText(5),
					CreatedAt:    unix(stmt.ColumnInt64(6)),
					ExpiresAt:    unix(stmt.ColumnInt64(7)),
				}
				switch {
				case stmt.ColumnBool(9):
					inv.Status = "Revoked"
				case stmt.ColumnBool(8):
					inv.Status = "Accepted"
				case !inv.ExpiresAt.After(now):
					inv.Status = "Expired"
				default:
					inv.Status = "Pending"
				}
				list = append(list, inv)
				return nil
			}, gameID)
	})
	return g, list, err
}

// RevokeInvitation cancels a pending invitation belonging to gameID. Revoking
// an invitation that is not pending or does not belong to gameID does nothing.
func (s *Service) RevokeInvitation(ctx context.Context, actorID, gameID, invitationID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		if _, err := requireGM(conn, gameID, actorID); err != nil {
			return err
		}
		now := s.now()
		if err := store.Exec(conn,
			`UPDATE invitations SET revoked_at = ?1
			  WHERE id = ?2 AND game_id = ?3
			    AND revoked_at IS NULL AND accepted_at IS NULL AND expires_at > ?1`,
			now.Unix(), invitationID, gameID); err != nil {
			return err
		}
		if conn.Changes() == 0 {
			return nil
		}
		return audit(conn, now, actorID, gameID, "invitation.revoke", "invitation", invitationID)
	})
}

// ReissueInvitation creates a fresh single-use invitation for the same email
// and position as an existing non-accepted game invitation. If the original
// invitation is still pending, it is revoked atomically.
func (s *Service) ReissueInvitation(ctx context.Context, actorID, gameID, invitationID int64, sendEmail bool) (link string, err error) {
	token, digest := newToken()
	now := s.now()
	siteName := "PBeM Exchange"
	life := time.Duration(defaultInvitationDays) * 24 * time.Hour
	var email, gameName, posCode, posName string

	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		gameName = g.Name

		if err := store.Query(conn,
			`SELECT site_name, invitation_lifetime_days FROM site_settings WHERE id = 1`,
			func(stmt *sqlite.Stmt) error {
				if n := stmt.ColumnText(0); n != "" {
					siteName = n
				}
				if d := int(stmt.ColumnInt64(1)); d >= 1 && d <= maxInvitationDays {
					life = time.Duration(d) * 24 * time.Hour
				}
				return nil
			}); err != nil {
			return err
		}

		var role string
		var posID int64
		var accepted bool
		var found bool
		if err := store.Query(conn,
			`SELECT email, coalesce(role, ''), coalesce(position_id, 0), accepted_at IS NOT NULL
			   FROM invitations
			  WHERE id = ?1 AND game_id = ?2`,
			func(stmt *sqlite.Stmt) error {
				email = stmt.ColumnText(0)
				role = stmt.ColumnText(1)
				posID = stmt.ColumnInt64(2)
				accepted = stmt.ColumnBool(3)
				found = true
				return nil
			}, invitationID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if accepted {
			return ErrInvitationAccepted
		}

		if posID != 0 {
			var posStatus string
			if err := store.Query(conn,
				`SELECT identifier, coalesce(display_name, ''), status
				   FROM positions WHERE id = ?1 AND game_id = ?2`,
				func(stmt *sqlite.Stmt) error {
					posCode = stmt.ColumnText(0)
					posName = stmt.ColumnText(1)
					posStatus = stmt.ColumnText(2)
					return nil
				}, posID, gameID); err != nil {
				return err
			}
			if posStatus != "active" {
				return ErrPositionRetired
			}
			var holder int64
			if err := store.Query(conn,
				`SELECT membership_id FROM position_assignments WHERE position_id = ?1 AND ended_at IS NULL`,
				func(stmt *sqlite.Stmt) error { holder = stmt.ColumnInt64(0); return nil },
				posID); err != nil {
				return err
			}
			if holder != 0 {
				return ErrPositionTaken
			}
			var otherPending int64
			if err := store.Query(conn,
				`SELECT count(*) FROM invitations
				  WHERE position_id = ?1 AND id <> ?2 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ?3`,
				func(stmt *sqlite.Stmt) error { otherPending = stmt.ColumnInt64(0); return nil },
				posID, invitationID, now.Unix()); err != nil {
				return err
			}
			if otherPending > 0 {
				return ErrInvitationPending
			}
		}

		if err := store.Exec(conn,
			`UPDATE invitations SET revoked_at = ?1
			  WHERE id = ?2 AND game_id = ?3 AND revoked_at IS NULL AND accepted_at IS NULL`,
			now.Unix(), invitationID, gameID); err != nil {
			return err
		}

		var posArg any
		if posID != 0 {
			posArg = posID
		}
		if err := store.Exec(conn,
			`INSERT INTO invitations (token_hash, email, game_id, role, position_id, invited_by, created_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)`,
			digest, email, gameID, role, posArg, actorID, now.Unix(), now.Add(life).Unix()); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "invitation.reissue", "invitation", conn.LastInsertRowID())
	})
	if err != nil {
		return "", err
	}

	link = s.publicURL + "/invitations/accept?token=" + token
	if !sendEmail {
		return link, nil
	}

	posDesc := posCode
	if posName != "" {
		posDesc += " — " + posName
	}
	return link, s.mailer.Send(ctx, pbmail.Message{
		To:      email,
		Subject: fmt.Sprintf("You have been invited to %s on %s", gameName, siteName),
		Text: fmt.Sprintf(`You have been invited to join %s (position %s) on %s.

To accept, open this link:

%s

The link can be used once and expires on %s.
`, gameName, posDesc, siteName, link, now.Add(life).UTC().Format("January 2, 2006 at 15:04 UTC")),
	})
}
