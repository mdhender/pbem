// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package admin

import (
	"context"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// Account is a site account as seen by an administrator. It never carries a
// password hash or token.
type Account struct {
	ID          int64
	Email       string
	DisplayName string
	Status      string // "active" or "suspended"
	Admin       bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Active reports whether the account can sign in.
func (a Account) Active() bool { return a.Status == "active" }

// AccountMembership is one of an account's game memberships.
type AccountMembership struct {
	GameID   int64
	GameName string
	Role     string // "gamemaster" or "player"
	Status   string // "active" or "retired"
}

const accountSelect = `
	SELECT a.id, a.email, a.display_name, a.status,
	       EXISTS (SELECT 1 FROM site_roles r WHERE r.account_id = a.id AND r.role = 'administrator'),
	       a.created_at, a.updated_at
	  FROM accounts a`

func scanAccount(stmt *sqlite.Stmt) Account {
	return Account{
		ID:          stmt.ColumnInt64(0),
		Email:       stmt.ColumnText(1),
		DisplayName: stmt.ColumnText(2),
		Status:      stmt.ColumnText(3),
		Admin:       stmt.ColumnBool(4),
		CreatedAt:   unix(stmt.ColumnInt64(5)),
		UpdatedAt:   unix(stmt.ColumnInt64(6)),
	}
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// Accounts lists site accounts, optionally filtered by a case-insensitive
// substring match on email or display name.
func (s *Service) Accounts(ctx context.Context, search string) ([]Account, error) {
	var list []Account
	search = strings.TrimSpace(search)
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		if search == "" {
			return store.Query(conn,
				accountSelect+` ORDER BY a.email COLLATE NOCASE ASC LIMIT 500`,
				func(stmt *sqlite.Stmt) error {
					list = append(list, scanAccount(stmt))
					return nil
				})
		}
		pattern := "%" + likeEscaper.Replace(strings.ToLower(search)) + "%"
		return store.Query(conn,
			accountSelect+`
			 WHERE lower(a.email) LIKE ?1 ESCAPE '\' OR lower(a.display_name) LIKE ?1 ESCAPE '\'
			 ORDER BY a.email COLLATE NOCASE ASC LIMIT 500`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, scanAccount(stmt))
				return nil
			}, pattern)
	})
	return list, err
}

// AccountByID returns one account and its game memberships, or ErrNotFound.
func (s *Service) AccountByID(ctx context.Context, id int64) (Account, []AccountMembership, error) {
	var acct Account
	var memberships []AccountMembership
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var found bool
		if err := store.Query(conn, accountSelect+` WHERE a.id = ?1`,
			func(stmt *sqlite.Stmt) error {
				acct = scanAccount(stmt)
				found = true
				return nil
			}, id); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		return store.Query(conn,
			`SELECT m.game_id, g.name, m.role, m.status
			   FROM memberships m JOIN games g ON g.id = m.game_id
			  WHERE m.account_id = ?1
			  ORDER BY g.name COLLATE NOCASE ASC, m.role`,
			func(stmt *sqlite.Stmt) error {
				memberships = append(memberships, AccountMembership{
					GameID:   stmt.ColumnInt64(0),
					GameName: stmt.ColumnText(1),
					Role:     stmt.ColumnText(2),
					Status:   stmt.ColumnText(3),
				})
				return nil
			}, id)
	})
	return acct, memberships, err
}

// UpdateAccountInput describes changes an administrator makes to an account.
type UpdateAccountInput struct {
	ID          int64
	Email       string
	DisplayName string
	Status      string // "active" or "suspended"
}

// UpdateAccount updates an account's email, display name and status.
// Suspending an account revokes all of its active sessions and cancels any
// open password reset links in the same transaction.
func (s *Service) UpdateAccount(ctx context.Context, actorID int64, in UpdateAccountInput) error {
	email, err := normalizeEmail(in.Email)
	if err != nil {
		return err
	}
	displayName, err := normalizeDisplayName(in.DisplayName)
	if err != nil {
		return err
	}
	if in.Status != "active" && in.Status != "suspended" {
		return ErrInvalidStatus
	}

	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		var cur Account
		var found bool
		if err := store.Query(conn, accountSelect+` WHERE a.id = ?1`,
			func(stmt *sqlite.Stmt) error {
				cur = scanAccount(stmt)
				found = true
				return nil
			}, in.ID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		// Ensure the email is not already used by another account.
		var conflict int64
		if err := store.Query(conn, `SELECT id FROM accounts WHERE email = ?1 AND id <> ?2`,
			func(stmt *sqlite.Stmt) error { conflict = stmt.ColumnInt64(0); return nil },
			email, in.ID); err != nil {
			return err
		}
		if conflict != 0 {
			return ErrEmailTaken
		}

		suspending := cur.Status == "active" && in.Status == "suspended"
		reactivating := cur.Status == "suspended" && in.Status == "active"
		if suspending {
			if in.ID == actorID {
				return ErrCannotSuspendSelf
			}
			if cur.Admin {
				activeAdmins, err := countActiveAdmins(conn)
				if err != nil {
					return err
				}
				if activeAdmins <= 1 {
					return ErrLastAdministrator
				}
			}
		}

		now := s.now()
		if err := store.Exec(conn,
			`UPDATE accounts SET email = ?1, display_name = ?2, status = ?3, updated_at = ?4 WHERE id = ?5`,
			email, displayName, in.Status, now.Unix(), in.ID); err != nil {
			return err
		}

		if suspending {
			if err := store.Exec(conn,
				`UPDATE sessions SET revoked_at = ?1 WHERE account_id = ?2 AND revoked_at IS NULL`,
				now.Unix(), in.ID); err != nil {
				return err
			}
			if err := store.Exec(conn,
				`UPDATE api_tokens SET revoked_at = ?1 WHERE account_id = ?2 AND revoked_at IS NULL`,
				now.Unix(), in.ID); err != nil {
				return err
			}
			if err := store.Exec(conn,
				`UPDATE password_resets SET used_at = ?1 WHERE account_id = ?2 AND used_at IS NULL`,
				now.Unix(), in.ID); err != nil {
				return err
			}
			if err := audit(conn, now, actorID, 0, "account.suspend", "account", in.ID); err != nil {
				return err
			}
		} else if reactivating {
			if err := audit(conn, now, actorID, 0, "account.reactivate", "account", in.ID); err != nil {
				return err
			}
		}

		if cur.Email != email || cur.DisplayName != displayName {
			if err := audit(conn, now, actorID, 0, "account.update", "account", in.ID); err != nil {
				return err
			}
		}
		return nil
	})
}
