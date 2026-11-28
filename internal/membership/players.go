// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package membership

import (
	"context"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// Player is a player membership in a game.
type Player struct {
	MembershipID  int64
	AccountID     int64
	DisplayName   string
	Email         string
	Status        string // "active" or "retired"
	AccountActive bool
	CreatedAt     time.Time
	RetiredAt     time.Time
	Positions     []string // currently controlled positions ("identifier" or "identifier — name")
}

// Active reports whether the player membership is active (not retired).
func (p Player) Active() bool { return p.Status == "active" }

// Roster is the gamemaster's view of a game's positions and players.
type Roster struct {
	Game      Game
	Positions []Position
	Players   []Player
}

// Roster returns all positions and player memberships in gameID.
func (s *Service) Roster(ctx context.Context, actorID, gameID int64) (Roster, error) {
	var r Roster
	now := s.now().Unix()
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		r.Game = g

		if err := store.Query(conn,
			positionSelect+`
			 WHERE p.game_id = ?2
			 ORDER BY CASE p.status WHEN 'active' THEN 0 ELSE 1 END, p.identifier COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				r.Positions = append(r.Positions, scanPosition(stmt))
				return nil
			}, now, gameID); err != nil {
			return err
		}

		byMembership := make(map[int64]int)
		if err := store.Query(conn,
			`SELECT m.id, a.id, a.display_name, a.email, m.status, a.status,
			        m.created_at, coalesce(m.retired_at, 0)
			   FROM memberships m
			   JOIN accounts a ON a.id = m.account_id
			  WHERE m.game_id = ?1 AND m.role = 'player'
			  ORDER BY CASE m.status WHEN 'active' THEN 0 ELSE 1 END,
			           a.display_name COLLATE NOCASE ASC, a.email COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				p := Player{
					MembershipID:  stmt.ColumnInt64(0),
					AccountID:     stmt.ColumnInt64(1),
					DisplayName:   stmt.ColumnText(2),
					Email:         stmt.ColumnText(3),
					Status:        stmt.ColumnText(4),
					AccountActive: stmt.ColumnText(5) == "active",
					CreatedAt:     unix(stmt.ColumnInt64(6)),
					RetiredAt:     unix(stmt.ColumnInt64(7)),
				}
				byMembership[p.MembershipID] = len(r.Players)
				r.Players = append(r.Players, p)
				return nil
			}, gameID); err != nil {
			return err
		}

		for _, pos := range r.Positions {
			if pos.HolderMembershipID == 0 {
				continue
			}
			if idx, ok := byMembership[pos.HolderMembershipID]; ok {
				r.Players[idx].Positions = append(r.Players[idx].Positions, pos.Label())
			}
		}
		return nil
	})
	return r, err
}

// RetirePlayer retires a player membership in gameID and ends all of their
// current position assignments. Their membership and historical assignments
// remain so they retain read-only access to their history.
func (s *Service) RetirePlayer(ctx context.Context, actorID, gameID, membershipID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}

		var status string
		if err := store.Query(conn,
			`SELECT status FROM memberships WHERE id = ?1 AND game_id = ?2 AND role = 'player'`,
			func(stmt *sqlite.Stmt) error { status = stmt.ColumnText(0); return nil },
			membershipID, gameID); err != nil {
			return err
		}
		if status == "" {
			return ErrNotFound
		}
		if status == "retired" {
			return nil
		}

		now := s.now()
		if err := store.Exec(conn,
			`UPDATE position_assignments SET ended_at = ?1
			  WHERE membership_id = ?2 AND ended_at IS NULL`,
			now.Unix(), membershipID); err != nil {
			return err
		}
		if err := store.Exec(conn,
			`UPDATE memberships SET status = 'retired', retired_at = ?1
			  WHERE id = ?2 AND game_id = ?3`,
			now.Unix(), membershipID, gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "membership.retire", "membership", membershipID)
	})
}

// ReactivatePlayer restores a retired player membership to active status.
// Positions are not automatically reassigned; the gamemaster assigns them
// explicitly.
func (s *Service) ReactivatePlayer(ctx context.Context, actorID, gameID, membershipID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}

		var status string
		if err := store.Query(conn,
			`SELECT status FROM memberships WHERE id = ?1 AND game_id = ?2 AND role = 'player'`,
			func(stmt *sqlite.Stmt) error { status = stmt.ColumnText(0); return nil },
			membershipID, gameID); err != nil {
			return err
		}
		if status == "" {
			return ErrNotFound
		}
		if status == "active" {
			return nil
		}

		now := s.now()
		if err := store.Exec(conn,
			`UPDATE memberships SET status = 'active', retired_at = NULL
			  WHERE id = ?1 AND game_id = ?2`,
			membershipID, gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "membership.reactivate", "membership", membershipID)
	})
}

// PlayerPosition is a position held (currently or historically) by a player.
type PlayerPosition struct {
	ID          int64
	Identifier  string
	DisplayName string
	AssignedAt  time.Time
	EndedAt     time.Time
}

// Label returns "identifier — display name" or "identifier".
func (p PlayerPosition) Label() string {
	if p.DisplayName != "" {
		return p.Identifier + " — " + p.DisplayName
	}
	return p.Identifier
}

// PlayerGameView is a player's view of one of their games.
type PlayerGameView struct {
	Game                Game
	Retired             bool
	RetiredAt           time.Time
	Positions           []PlayerPosition
	HistoricalPositions []PlayerPosition
}

// PlayerGame returns the player's view of gameID, or ErrNotMember if accountID
// has no player membership in gameID.
func (s *Service) PlayerGame(ctx context.Context, accountID, gameID int64) (PlayerGameView, error) {
	var v PlayerGameView
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var membershipID int64
		if err := store.Query(conn,
			`SELECT m.id, m.status, coalesce(m.retired_at, 0),
			        g.id, g.slug, g.name, g.status, g.accept_late_orders
			   FROM memberships m
			   JOIN games g ON g.id = m.game_id
			  WHERE m.game_id = ?1 AND m.account_id = ?2 AND m.role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				v.Retired = stmt.ColumnText(1) == "retired"
				v.RetiredAt = unix(stmt.ColumnInt64(2))
				v.Game = Game{
					ID:               stmt.ColumnInt64(3),
					Slug:             stmt.ColumnText(4),
					Name:             stmt.ColumnText(5),
					Status:           stmt.ColumnText(6),
					AcceptLateOrders: stmt.ColumnBool(7),
				}
				return nil
			}, gameID, accountID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrNotMember
		}

		return store.Query(conn,
			`SELECT p.id, p.identifier, coalesce(p.display_name, ''), pa.assigned_at, coalesce(pa.ended_at, 0)
			   FROM position_assignments pa
			   JOIN positions p ON p.id = pa.position_id
			  WHERE pa.membership_id = ?1
			  ORDER BY pa.ended_at IS NOT NULL, p.identifier COLLATE NOCASE ASC, pa.assigned_at DESC`,
			func(stmt *sqlite.Stmt) error {
				pp := PlayerPosition{
					ID:          stmt.ColumnInt64(0),
					Identifier:  stmt.ColumnText(1),
					DisplayName: stmt.ColumnText(2),
					AssignedAt:  unix(stmt.ColumnInt64(3)),
					EndedAt:     unix(stmt.ColumnInt64(4)),
				}
				if pp.EndedAt.IsZero() {
					v.Positions = append(v.Positions, pp)
				} else {
					v.HistoricalPositions = append(v.HistoricalPositions, pp)
				}
				return nil
			}, membershipID)
	})
	return v, err
}
