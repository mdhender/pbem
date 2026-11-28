// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package admin

import (
	"context"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// Game is a game's administrative metadata.
type Game struct {
	ID               int64
	Slug             string
	Name             string
	Status           string // "active" or "archived"
	AcceptLateOrders bool
	QuotaBytes       int64 // 0 means use site default
	CreatedAt        time.Time
	ArchivedAt       time.Time
	GamemasterCount  int64
}

// Active reports whether the game is active (not archived).
func (g Game) Active() bool { return g.Status == "active" }

const gameSelect = `
	SELECT g.id, g.slug, g.name, g.status, g.accept_late_orders, coalesce(g.quota_bytes, 0),
	       g.created_at, coalesce(g.archived_at, 0),
	       (SELECT count(*) FROM memberships m
	         WHERE m.game_id = g.id AND m.role = 'gamemaster' AND m.status = 'active')
	  FROM games g`

func scanGame(stmt *sqlite.Stmt) Game {
	return Game{
		ID:               stmt.ColumnInt64(0),
		Slug:             stmt.ColumnText(1),
		Name:             stmt.ColumnText(2),
		Status:           stmt.ColumnText(3),
		AcceptLateOrders: stmt.ColumnBool(4),
		QuotaBytes:       stmt.ColumnInt64(5),
		CreatedAt:        unix(stmt.ColumnInt64(6)),
		ArchivedAt:       unix(stmt.ColumnInt64(7)),
		GamemasterCount:  stmt.ColumnInt64(8),
	}
}

// Games lists all games, active first, then alphabetically by name.
func (s *Service) Games(ctx context.Context) ([]Game, error) {
	var list []Game
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			gameSelect+` ORDER BY CASE g.status WHEN 'active' THEN 0 ELSE 1 END, g.name COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, scanGame(stmt))
				return nil
			})
	})
	return list, err
}

// ActiveGames lists active games alphabetically by name.
func (s *Service) ActiveGames(ctx context.Context) ([]Game, error) {
	var list []Game
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			gameSelect+` WHERE g.status = 'active' ORDER BY g.name COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, scanGame(stmt))
				return nil
			})
	})
	return list, err
}

// GameByID returns one game and its active gamemasters, or ErrNotFound.
func (s *Service) GameByID(ctx context.Context, id int64) (Game, []Gamemaster, error) {
	var game Game
	var gms []Gamemaster
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var found bool
		if err := store.Query(conn, gameSelect+` WHERE g.id = ?1`,
			func(stmt *sqlite.Stmt) error {
				game = scanGame(stmt)
				found = true
				return nil
			}, id); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		return store.Query(conn,
			gamemasterSelect+` WHERE m.game_id = ?1 AND m.role = 'gamemaster' AND m.status = 'active'
			  ORDER BY a.email COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				gms = append(gms, scanGamemaster(stmt))
				return nil
			}, id)
	})
	return game, gms, err
}

// GameInput describes a game to create or update.
type GameInput struct {
	Name             string
	Slug             string
	AcceptLateOrders bool
	Status           string // "active" or "archived" (used on update)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CreateGame creates a new active game and returns its ID.
func (s *Service) CreateGame(ctx context.Context, actorID int64, in GameInput) (int64, error) {
	name, err := normalizeGameName(in.Name)
	if err != nil {
		return 0, err
	}
	slug, err := normalizeSlug(in.Slug)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var exists int64
		if err := store.Query(conn, `SELECT id FROM games WHERE slug = ?1`,
			func(stmt *sqlite.Stmt) error { exists = stmt.ColumnInt64(0); return nil },
			slug); err != nil {
			return err
		}
		if exists != 0 {
			return ErrSlugTaken
		}
		now := s.now()
		if err := store.Exec(conn,
			`INSERT INTO games (slug, name, accept_late_orders, created_at)
			 VALUES (?1, ?2, ?3, ?4)`,
			slug, name, boolInt(in.AcceptLateOrders), now.Unix()); err != nil {
			return err
		}
		id = conn.LastInsertRowID()
		return audit(conn, now, actorID, id, "game.create", "game", id)
	})
	return id, err
}

// UpdateGame updates a game's name, slug, late-order policy and status.
func (s *Service) UpdateGame(ctx context.Context, actorID, gameID int64, in GameInput) error {
	name, err := normalizeGameName(in.Name)
	if err != nil {
		return err
	}
	slug, err := normalizeSlug(in.Slug)
	if err != nil {
		return err
	}
	if in.Status != "active" && in.Status != "archived" {
		return ErrInvalidStatus
	}

	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var cur Game
		var found bool
		if err := store.Query(conn, gameSelect+` WHERE g.id = ?1`,
			func(stmt *sqlite.Stmt) error {
				cur = scanGame(stmt)
				found = true
				return nil
			}, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		var conflict int64
		if err := store.Query(conn, `SELECT id FROM games WHERE slug = ?1 AND id <> ?2`,
			func(stmt *sqlite.Stmt) error { conflict = stmt.ColumnInt64(0); return nil },
			slug, gameID); err != nil {
			return err
		}
		if conflict != 0 {
			return ErrSlugTaken
		}

		now := s.now()
		var archivedAt any
		switch {
		case in.Status == "archived" && cur.Status == "active":
			archivedAt = now.Unix()
		case in.Status == "archived":
			archivedAt = cur.ArchivedAt.Unix()
		default:
			archivedAt = nil
		}

		if err := store.Exec(conn,
			`UPDATE games SET slug = ?1, name = ?2, status = ?3, accept_late_orders = ?4, archived_at = ?5
			  WHERE id = ?6`,
			slug, name, in.Status, boolInt(in.AcceptLateOrders), archivedAt, gameID); err != nil {
			return err
		}

		if cur.Status == "active" && in.Status == "archived" {
			if err := audit(conn, now, actorID, gameID, "game.archive", "game", gameID); err != nil {
				return err
			}
		} else if cur.Status == "archived" && in.Status == "active" {
			if err := audit(conn, now, actorID, gameID, "game.reactivate", "game", gameID); err != nil {
				return err
			}
		}
		if cur.Name != name || cur.Slug != slug || cur.AcceptLateOrders != in.AcceptLateOrders {
			if err := audit(conn, now, actorID, gameID, "game.update", "game", gameID); err != nil {
				return err
			}
		}
		return nil
	})
}
