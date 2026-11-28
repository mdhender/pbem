// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package admin

import (
	"context"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// Administrator is a holder of the site administrator role.
type Administrator struct {
	AccountID   int64
	Email       string
	DisplayName string
	Status      string // "active" or "suspended"
	GrantedAt   time.Time
}

// Gamemaster is an active gamemaster membership for a game.
type Gamemaster struct {
	MembershipID  int64
	GameID        int64
	GameName      string
	GameStatus    string
	AccountID     int64
	Email         string
	DisplayName   string
	AccountStatus string
	CreatedAt     time.Time
}

const gamemasterSelect = `
	SELECT m.id, g.id, g.name, g.status, a.id, a.email, a.display_name, a.status, m.created_at
	  FROM memberships m
	  JOIN games g ON g.id = m.game_id
	  JOIN accounts a ON a.id = m.account_id`

func scanGamemaster(stmt *sqlite.Stmt) Gamemaster {
	return Gamemaster{
		MembershipID:  stmt.ColumnInt64(0),
		GameID:        stmt.ColumnInt64(1),
		GameName:      stmt.ColumnText(2),
		GameStatus:    stmt.ColumnText(3),
		AccountID:     stmt.ColumnInt64(4),
		Email:         stmt.ColumnText(5),
		DisplayName:   stmt.ColumnText(6),
		AccountStatus: stmt.ColumnText(7),
		CreatedAt:     unix(stmt.ColumnInt64(8)),
	}
}

// Administrators lists all accounts with the site administrator role.
func (s *Service) Administrators(ctx context.Context) ([]Administrator, error) {
	var list []Administrator
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			`SELECT a.id, a.email, a.display_name, a.status, r.granted_at
			   FROM site_roles r JOIN accounts a ON a.id = r.account_id
			  WHERE r.role = 'administrator'
			  ORDER BY a.email COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, Administrator{
					AccountID:   stmt.ColumnInt64(0),
					Email:       stmt.ColumnText(1),
					DisplayName: stmt.ColumnText(2),
					Status:      stmt.ColumnText(3),
					GrantedAt:   unix(stmt.ColumnInt64(4)),
				})
				return nil
			})
	})
	return list, err
}

// GrantAdministrator grants the site administrator role to the active account
// with the given email address.
func (s *Service) GrantAdministrator(ctx context.Context, actorID int64, email string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var acct Account
		var found bool
		if err := store.Query(conn, accountSelect+` WHERE a.email = ?1`,
			func(stmt *sqlite.Stmt) error {
				acct = scanAccount(stmt)
				found = true
				return nil
			}, email); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if !acct.Active() {
			return ErrAccountSuspended
		}
		if acct.Admin {
			return ErrAlreadyAdministrator
		}
		now := s.now()
		if err := store.Exec(conn,
			`INSERT INTO site_roles (account_id, role, granted_by, granted_at)
			 VALUES (?1, 'administrator', ?2, ?3)`,
			acct.ID, nullable(actorID), now.Unix()); err != nil {
			return err
		}
		return audit(conn, now, actorID, 0, "role.admin.grant", "account", acct.ID)
	})
}

// RevokeAdministrator removes the site administrator role from targetID. An
// administrator cannot revoke their own role or remove the last active
// administrator.
func (s *Service) RevokeAdministrator(ctx context.Context, actorID, targetID int64) error {
	if targetID == actorID {
		return ErrCannotRevokeSelf
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var acct Account
		var found bool
		if err := store.Query(conn, accountSelect+` WHERE a.id = ?1`,
			func(stmt *sqlite.Stmt) error {
				acct = scanAccount(stmt)
				found = true
				return nil
			}, targetID); err != nil {
			return err
		}
		if !found || !acct.Admin {
			return ErrNotFound
		}
		if acct.Active() {
			activeAdmins, err := countActiveAdmins(conn)
			if err != nil {
				return err
			}
			if activeAdmins <= 1 {
				return ErrLastAdministrator
			}
		}
		if err := store.Exec(conn,
			`DELETE FROM site_roles WHERE account_id = ?1 AND role = 'administrator'`,
			targetID); err != nil {
			return err
		}
		return audit(conn, s.now(), actorID, 0, "role.admin.revoke", "account", targetID)
	})
}

// Gamemasters lists all active gamemaster assignments across all games.
func (s *Service) Gamemasters(ctx context.Context) ([]Gamemaster, error) {
	var list []Gamemaster
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			gamemasterSelect+` WHERE m.role = 'gamemaster' AND m.status = 'active'
			  ORDER BY g.name COLLATE NOCASE ASC, a.email COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, scanGamemaster(stmt))
				return nil
			})
	})
	return list, err
}

// AssignGamemaster assigns the active account with email as a gamemaster of
// gameID. A game may have multiple gamemasters, and an account may hold both
// player and gamemaster roles in the same game.
func (s *Service) AssignGamemaster(ctx context.Context, actorID, gameID int64, email string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var gameStatus string
		if err := store.Query(conn, `SELECT status FROM games WHERE id = ?1`,
			func(stmt *sqlite.Stmt) error { gameStatus = stmt.ColumnText(0); return nil },
			gameID); err != nil {
			return err
		}
		if gameStatus == "" {
			return ErrNotFound
		}
		if gameStatus != "active" {
			return ErrGameArchived
		}

		var acctID int64
		var acctStatus string
		if err := store.Query(conn, `SELECT id, status FROM accounts WHERE email = ?1`,
			func(stmt *sqlite.Stmt) error {
				acctID = stmt.ColumnInt64(0)
				acctStatus = stmt.ColumnText(1)
				return nil
			}, email); err != nil {
			return err
		}
		if acctID == 0 {
			return ErrNotFound
		}
		if acctStatus != "active" {
			return ErrAccountSuspended
		}

		var existingStatus string
		if err := store.Query(conn,
			`SELECT status FROM memberships WHERE game_id = ?1 AND account_id = ?2 AND role = 'gamemaster'`,
			func(stmt *sqlite.Stmt) error { existingStatus = stmt.ColumnText(0); return nil },
			gameID, acctID); err != nil {
			return err
		}
		if existingStatus == "active" {
			return ErrAlreadyGamemaster
		}

		now := s.now()
		if err := store.Exec(conn,
			`INSERT INTO memberships (game_id, account_id, role, created_at)
			 VALUES (?1, ?2, 'gamemaster', ?3)
			 ON CONFLICT (game_id, account_id, role) DO UPDATE SET status = 'active', retired_at = NULL`,
			gameID, acctID, now.Unix()); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "role.gm.assign", "account", acctID)
	})
}

// RevokeGamemaster retires an active gamemaster membership, preserving history.
func (s *Service) RevokeGamemaster(ctx context.Context, actorID, membershipID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var gameID, acctID int64
		if err := store.Query(conn,
			`SELECT game_id, account_id FROM memberships
			  WHERE id = ?1 AND role = 'gamemaster' AND status = 'active'`,
			func(stmt *sqlite.Stmt) error {
				gameID = stmt.ColumnInt64(0)
				acctID = stmt.ColumnInt64(1)
				return nil
			}, membershipID); err != nil {
			return err
		}
		if gameID == 0 {
			return ErrNotFound
		}
		now := s.now()
		if err := store.Exec(conn,
			`UPDATE memberships SET status = 'retired', retired_at = ?1 WHERE id = ?2`,
			now.Unix(), membershipID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "role.gm.revoke", "account", acctID)
	})
}
