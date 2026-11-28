// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package auth

import (
	"context"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// lastSeenGranularity limits how often a session's last_seen_at is written.
const lastSeenGranularity = time.Minute

// Session is one of an account's active sessions, as shown to its owner.
type Session struct {
	ID         int64
	UserAgent  string
	CreatedAt  time.Time
	LastSeenAt time.Time
	Current    bool // the session making the request
}

// createSession starts a session and returns its token.
func createSession(conn *sqlite.Conn, accountID int64, userAgent string, now time.Time) (string, error) {
	token, digest := newToken()
	if len(userAgent) > maxUserAgent {
		userAgent = userAgent[:maxUserAgent]
	}
	err := store.Exec(conn,
		`INSERT INTO sessions (token_hash, account_id, user_agent, created_at, last_seen_at, expires_at)
		 VALUES (?1, ?2, ?3, ?4, ?4, ?5)`,
		digest, accountID, userAgent, now.Unix(), now.Add(SessionLifetime).Unix())
	return token, err
}

// Login checks an email address and password and starts a session. Every
// failure, including a suspended account, is ErrInvalidCredentials.
func (s *Service) Login(ctx context.Context, email, password, userAgent string) (token string, err error) {
	email, err = normalizeEmail(email)
	if err != nil {
		passwordMatches(string(dummyHash()), password)
		return "", ErrInvalidCredentials
	}
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		acct, ok, err := findAccount(conn, "email", email)
		if err != nil {
			return err
		}
		if !ok {
			passwordMatches(string(dummyHash()), password)
			return ErrInvalidCredentials
		}
		if !passwordMatches(acct.hash, password) || !acct.active {
			return ErrInvalidCredentials
		}
		token, err = createSession(conn, acct.ID, userAgent, s.now())
		return err
	})
	return token, err
}

// Authenticate resolves a session token to its account and session ID. It
// returns ErrNotFound if the session is unknown, expired or revoked, or the
// account is suspended.
func (s *Service) Authenticate(ctx context.Context, token string) (acct Account, sessionID int64, err error) {
	if token == "" {
		return Account{}, 0, ErrNotFound
	}
	now := s.now()
	err = s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var lastSeen int64
		err := store.Query(conn,
			`SELECT s.id, s.last_seen_at, a.id, a.email, a.display_name,
			        EXISTS (SELECT 1 FROM site_roles r WHERE r.account_id = a.id AND r.role = 'administrator')
			   FROM sessions s JOIN accounts a ON a.id = s.account_id
			  WHERE s.token_hash = ?1 AND s.revoked_at IS NULL AND s.expires_at > ?2 AND a.status = 'active'`,
			func(stmt *sqlite.Stmt) error {
				sessionID, lastSeen = stmt.ColumnInt64(0), stmt.ColumnInt64(1)
				acct = Account{
					ID:          stmt.ColumnInt64(2),
					Email:       stmt.ColumnText(3),
					DisplayName: stmt.ColumnText(4),
					Admin:       stmt.ColumnBool(5),
				}
				return nil
			}, digestOf(token), now.Unix())
		if err != nil {
			return err
		}
		if sessionID == 0 {
			return ErrNotFound
		}
		if now.Sub(unix(lastSeen)) >= lastSeenGranularity {
			return store.Exec(conn, `UPDATE sessions SET last_seen_at = ?1 WHERE id = ?2`, now.Unix(), sessionID)
		}
		return nil
	})
	if err != nil {
		return Account{}, 0, err
	}
	return acct, sessionID, nil
}

// Logout ends the session with the given token. An unknown token is not an error.
func (s *Service) Logout(ctx context.Context, token string) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn,
			`UPDATE sessions SET revoked_at = ?1 WHERE token_hash = ?2 AND revoked_at IS NULL`,
			s.now().Unix(), digestOf(token))
	})
}

// Sessions lists an account's active sessions, most recently used first.
func (s *Service) Sessions(ctx context.Context, accountID, currentID int64) ([]Session, error) {
	var list []Session
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			`SELECT id, user_agent, created_at, last_seen_at FROM sessions
			  WHERE account_id = ?1 AND revoked_at IS NULL AND expires_at > ?2
			  ORDER BY last_seen_at DESC, id DESC`,
			func(stmt *sqlite.Stmt) error {
				id := stmt.ColumnInt64(0)
				list = append(list, Session{
					ID:         id,
					UserAgent:  stmt.ColumnText(1),
					CreatedAt:  unix(stmt.ColumnInt64(2)),
					LastSeenAt: unix(stmt.ColumnInt64(3)),
					Current:    id == currentID,
				})
				return nil
			}, accountID, s.now().Unix())
	})
	return list, err
}

// RevokeSession ends one of the account's sessions. A session that belongs
// to another account is left alone.
func (s *Service) RevokeSession(ctx context.Context, accountID, sessionID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn,
			`UPDATE sessions SET revoked_at = ?1 WHERE id = ?2 AND account_id = ?3 AND revoked_at IS NULL`,
			s.now().Unix(), sessionID, accountID)
	})
}

// RevokeOtherSessions ends every session of the account except keepID.
func (s *Service) RevokeOtherSessions(ctx context.Context, accountID, keepID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		return revokeSessions(conn, accountID, keepID, s.now())
	})
}

// revokeSessions ends every session of the account except keepID; pass 0 to
// end them all.
func revokeSessions(conn *sqlite.Conn, accountID, keepID int64, now time.Time) error {
	return store.Exec(conn,
		`UPDATE sessions SET revoked_at = ?1 WHERE account_id = ?2 AND id <> ?3 AND revoked_at IS NULL`,
		now.Unix(), accountID, keepID)
}
