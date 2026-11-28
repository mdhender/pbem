// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package membership

import (
	"context"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// Position is a faction, colony, character, or other slot controlled by a
// player in a game.
type Position struct {
	ID                 int64
	GameID             int64
	Identifier         string
	DisplayName        string
	Status             string // "active" or "retired"
	CreatedAt          time.Time
	RetiredAt          time.Time
	HolderMembershipID int64
	HolderAccountID    int64
	HolderName         string
	HolderEmail        string
	HolderSuspended    bool
	PendingInviteID    int64
	PendingInviteEmail string
}

// Active reports whether the position is active (not retired).
func (p Position) Active() bool { return p.Status == "active" }

// Assigned reports whether a player currently controls the position.
func (p Position) Assigned() bool { return p.HolderMembershipID != 0 }

// Label returns "identifier — display name" when a display name is set, or
// just "identifier".
func (p Position) Label() string {
	if p.DisplayName != "" {
		return p.Identifier + " — " + p.DisplayName
	}
	return p.Identifier
}

// Assignment is one row of a position's ownership history.
type Assignment struct {
	ID           int64
	MembershipID int64
	AccountID    int64
	PlayerName   string
	PlayerEmail  string
	AssignedBy   string // empty when accepted via invitation
	AssignedAt   time.Time
	EndedAt      time.Time
}

// Current reports whether this assignment is still active.
func (a Assignment) Current() bool { return a.EndedAt.IsZero() }

// PositionInput describes a position to create or update.
type PositionInput struct {
	Identifier  string
	DisplayName string
	Status      string // "active" or "retired" (used on update)
}

const positionSelect = `
	SELECT p.id, p.game_id, p.identifier, coalesce(p.display_name, ''), p.status,
	       p.created_at, coalesce(p.retired_at, 0),
	       coalesce(pa.membership_id, 0), coalesce(a.id, 0),
	       coalesce(a.display_name, ''), coalesce(a.email, ''),
	       coalesce(a.status = 'suspended', 0),
	       coalesce((SELECT i.id FROM invitations i
	                  WHERE i.position_id = p.id AND i.accepted_at IS NULL
	                    AND i.revoked_at IS NULL AND i.expires_at > ?1
	                  ORDER BY i.created_at DESC, i.id DESC LIMIT 1), 0),
	       coalesce((SELECT i.email FROM invitations i
	                  WHERE i.position_id = p.id AND i.accepted_at IS NULL
	                    AND i.revoked_at IS NULL AND i.expires_at > ?1
	                  ORDER BY i.created_at DESC, i.id DESC LIMIT 1), '')
	  FROM positions p
	  LEFT JOIN position_assignments pa ON pa.position_id = p.id AND pa.ended_at IS NULL
	  LEFT JOIN memberships m ON m.id = pa.membership_id
	  LEFT JOIN accounts a ON a.id = m.account_id`

func scanPosition(stmt *sqlite.Stmt) Position {
	return Position{
		ID:                 stmt.ColumnInt64(0),
		GameID:             stmt.ColumnInt64(1),
		Identifier:         stmt.ColumnText(2),
		DisplayName:        stmt.ColumnText(3),
		Status:             stmt.ColumnText(4),
		CreatedAt:          unix(stmt.ColumnInt64(5)),
		RetiredAt:          unix(stmt.ColumnInt64(6)),
		HolderMembershipID: stmt.ColumnInt64(7),
		HolderAccountID:    stmt.ColumnInt64(8),
		HolderName:         stmt.ColumnText(9),
		HolderEmail:        stmt.ColumnText(10),
		HolderSuspended:    stmt.ColumnBool(11),
		PendingInviteID:    stmt.ColumnInt64(12),
		PendingInviteEmail: stmt.ColumnText(13),
	}
}

// CreatePosition creates a new unassigned active position in gameID.
func (s *Service) CreatePosition(ctx context.Context, actorID, gameID int64, in PositionInput) (int64, error) {
	identifier, err := normalizeIdentifier(in.Identifier)
	if err != nil {
		return 0, err
	}
	displayName, err := normalizePositionName(in.DisplayName)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		var exists int64
		if err := store.Query(conn,
			`SELECT id FROM positions WHERE game_id = ?1 AND lower(identifier) = lower(?2)`,
			func(stmt *sqlite.Stmt) error { exists = stmt.ColumnInt64(0); return nil },
			gameID, identifier); err != nil {
			return err
		}
		if exists != 0 {
			return ErrIdentifierTaken
		}
		now := s.now()
		if err := store.Exec(conn,
			`INSERT INTO positions (game_id, identifier, display_name, created_at)
			 VALUES (?1, ?2, ?3, ?4)`,
			gameID, identifier, nullableText(displayName), now.Unix()); err != nil {
			return err
		}
		id = conn.LastInsertRowID()
		return audit(conn, now, actorID, gameID, "position.create", "position", id)
	})
	return id, err
}

// PositionDetail returns a position, its ownership history, and the game's
// active players (for assigning or transferring control).
type PositionDetail struct {
	Game          Game
	Position      Position
	Assignments   []Assignment
	ActivePlayers []Player
}

// PositionByID returns details for positionID within gameID.
func (s *Service) PositionByID(ctx context.Context, actorID, gameID, positionID int64) (PositionDetail, error) {
	var detail PositionDetail
	now := s.now().Unix()
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		detail.Game = g

		var found bool
		if err := store.Query(conn,
			positionSelect+` WHERE p.game_id = ?2 AND p.id = ?3`,
			func(stmt *sqlite.Stmt) error {
				detail.Position = scanPosition(stmt)
				found = true
				return nil
			}, now, gameID, positionID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		if err := store.Query(conn,
			`SELECT pa.id, pa.membership_id, a.id, a.display_name, a.email,
			        coalesce(by.display_name, ''), pa.assigned_at, coalesce(pa.ended_at, 0)
			   FROM position_assignments pa
			   JOIN memberships m ON m.id = pa.membership_id
			   JOIN accounts a ON a.id = m.account_id
			   LEFT JOIN accounts by ON by.id = pa.assigned_by
			  WHERE pa.game_id = ?1 AND pa.position_id = ?2
			  ORDER BY pa.assigned_at DESC, pa.id DESC`,
			func(stmt *sqlite.Stmt) error {
				detail.Assignments = append(detail.Assignments, Assignment{
					ID:           stmt.ColumnInt64(0),
					MembershipID: stmt.ColumnInt64(1),
					AccountID:    stmt.ColumnInt64(2),
					PlayerName:   stmt.ColumnText(3),
					PlayerEmail:  stmt.ColumnText(4),
					AssignedBy:   stmt.ColumnText(5),
					AssignedAt:   unix(stmt.ColumnInt64(6)),
					EndedAt:      unix(stmt.ColumnInt64(7)),
				})
				return nil
			}, gameID, positionID); err != nil {
			return err
		}

		return store.Query(conn,
			`SELECT m.id, a.id, a.display_name, a.email, m.status, a.status,
			        m.created_at, coalesce(m.retired_at, 0)
			   FROM memberships m
			   JOIN accounts a ON a.id = m.account_id
			  WHERE m.game_id = ?1 AND m.role = 'player' AND m.status = 'active' AND a.status = 'active'
			  ORDER BY a.display_name COLLATE NOCASE ASC, a.email COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				detail.ActivePlayers = append(detail.ActivePlayers, Player{
					MembershipID:  stmt.ColumnInt64(0),
					AccountID:     stmt.ColumnInt64(1),
					DisplayName:   stmt.ColumnText(2),
					Email:         stmt.ColumnText(3),
					Status:        stmt.ColumnText(4),
					AccountActive: stmt.ColumnText(5) == "active",
					CreatedAt:     unix(stmt.ColumnInt64(6)),
					RetiredAt:     unix(stmt.ColumnInt64(7)),
				})
				return nil
			}, gameID)
	})
	return detail, err
}

// UpdatePosition edits a position's identifier, display name, and status.
// Retiring a position ends its current assignment and revokes any pending
// invitations for it in the same transaction.
func (s *Service) UpdatePosition(ctx context.Context, actorID, gameID, positionID int64, in PositionInput) error {
	identifier, err := normalizeIdentifier(in.Identifier)
	if err != nil {
		return err
	}
	displayName, err := normalizePositionName(in.DisplayName)
	if err != nil {
		return err
	}
	if in.Status != "active" && in.Status != "retired" {
		return ErrInvalidStatus
	}

	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}

		var curIdentifier, curName, curStatus string
		var curRetiredAt int64
		var found bool
		if err := store.Query(conn,
			`SELECT identifier, coalesce(display_name, ''), status, coalesce(retired_at, 0)
			   FROM positions WHERE game_id = ?1 AND id = ?2`,
			func(stmt *sqlite.Stmt) error {
				curIdentifier = stmt.ColumnText(0)
				curName = stmt.ColumnText(1)
				curStatus = stmt.ColumnText(2)
				curRetiredAt = stmt.ColumnInt64(3)
				found = true
				return nil
			}, gameID, positionID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		var conflict int64
		if err := store.Query(conn,
			`SELECT id FROM positions WHERE game_id = ?1 AND lower(identifier) = lower(?2) AND id <> ?3`,
			func(stmt *sqlite.Stmt) error { conflict = stmt.ColumnInt64(0); return nil },
			gameID, identifier, positionID); err != nil {
			return err
		}
		if conflict != 0 {
			return ErrIdentifierTaken
		}

		now := s.now()
		var retiredAt any
		switch {
		case in.Status == "retired" && curStatus == "active":
			retiredAt = now.Unix()
		case in.Status == "retired":
			retiredAt = curRetiredAt
		default:
			retiredAt = nil
		}

		if err := store.Exec(conn,
			`UPDATE positions SET identifier = ?1, display_name = ?2, status = ?3, retired_at = ?4
			  WHERE id = ?5 AND game_id = ?6`,
			identifier, nullableText(displayName), in.Status, retiredAt, positionID, gameID); err != nil {
			return err
		}

		if curStatus == "active" && in.Status == "retired" {
			if err := store.Exec(conn,
				`UPDATE position_assignments SET ended_at = ?1
				  WHERE position_id = ?2 AND ended_at IS NULL`,
				now.Unix(), positionID); err != nil {
				return err
			}
			if err := store.Exec(conn,
				`UPDATE invitations SET revoked_at = ?1
				  WHERE position_id = ?2 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ?1`,
				now.Unix(), positionID); err != nil {
				return err
			}
			if err := audit(conn, now, actorID, gameID, "position.retire", "position", positionID); err != nil {
				return err
			}
		} else if curStatus == "retired" && in.Status == "active" {
			if err := audit(conn, now, actorID, gameID, "position.reactivate", "position", positionID); err != nil {
				return err
			}
		}

		if curIdentifier != identifier || curName != displayName {
			if err := audit(conn, now, actorID, gameID, "position.update", "position", positionID); err != nil {
				return err
			}
		}
		return nil
	})
}

// AssignPosition assigns or transfers an active position to membershipID, or
// unassigns it when membershipID is 0. Assigning a position ends any previous
// assignment, revokes any pending invitations for the position, and records a
// new row in position_assignments so ownership history is preserved.
func (s *Service) AssignPosition(ctx context.Context, actorID, gameID, positionID, membershipID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}

		var posStatus string
		if err := store.Query(conn,
			`SELECT status FROM positions WHERE game_id = ?1 AND id = ?2`,
			func(stmt *sqlite.Stmt) error { posStatus = stmt.ColumnText(0); return nil },
			gameID, positionID); err != nil {
			return err
		}
		if posStatus == "" {
			return ErrNotFound
		}
		if posStatus != "active" {
			return ErrPositionRetired
		}

		var currentHolder int64
		if err := store.Query(conn,
			`SELECT membership_id FROM position_assignments WHERE position_id = ?1 AND ended_at IS NULL`,
			func(stmt *sqlite.Stmt) error { currentHolder = stmt.ColumnInt64(0); return nil },
			positionID); err != nil {
			return err
		}

		now := s.now()
		if membershipID == 0 {
			if currentHolder == 0 {
				return nil
			}
			if err := store.Exec(conn,
				`UPDATE position_assignments SET ended_at = ?1
				  WHERE position_id = ?2 AND ended_at IS NULL`,
				now.Unix(), positionID); err != nil {
				return err
			}
			return audit(conn, now, actorID, gameID, "position.unassign", "position", positionID)
		}

		var memberStatus, accountStatus string
		if err := store.Query(conn,
			`SELECT m.status, a.status
			   FROM memberships m
			   JOIN accounts a ON a.id = m.account_id
			  WHERE m.id = ?1 AND m.game_id = ?2 AND m.role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				memberStatus = stmt.ColumnText(0)
				accountStatus = stmt.ColumnText(1)
				return nil
			}, membershipID, gameID); err != nil {
			return err
		}
		if memberStatus == "" {
			return ErrNotFound
		}
		if memberStatus != "active" {
			return ErrPlayerRetired
		}
		if accountStatus != "active" {
			return ErrAccountSuspended
		}

		if currentHolder == membershipID {
			return nil
		}
		if currentHolder != 0 {
			if err := store.Exec(conn,
				`UPDATE position_assignments SET ended_at = ?1
				  WHERE position_id = ?2 AND ended_at IS NULL`,
				now.Unix(), positionID); err != nil {
				return err
			}
		}
		// Any pending invitation for this position is superseded by direct assignment.
		if err := store.Exec(conn,
			`UPDATE invitations SET revoked_at = ?1
			  WHERE position_id = ?2 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ?1`,
			now.Unix(), positionID); err != nil {
			return err
		}
		if err := store.Exec(conn,
			`INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_by, assigned_at)
			 VALUES (?1, ?2, ?3, ?4, ?5)`,
			gameID, positionID, membershipID, actorID, now.Unix()); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "position.assign", "position", positionID)
	})
}
