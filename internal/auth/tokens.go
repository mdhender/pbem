// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package auth

import (
	"context"
	"crypto/rand"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

const (
	apiTokenPrefix    = "pbem_"
	maxTokenLabelLen  = 80
	maxTokenDays      = 365
	displayPrefixLen  = 12
)

// APIToken is metadata for a personal access token used with /api/v1/.
// The secret token itself is never stored and is only returned once by
// CreateAPIToken.
type APIToken struct {
	ID         int64
	Prefix     string
	AccountID  int64
	GameID     int64 // 0 means any game the account gamemasters
	GameName   string
	GameSlug   string
	Label      string
	CreatedAt  time.Time
	LastUsedAt time.Time
	ExpiresAt  time.Time // zero means no expiry
	RevokedAt  time.Time
	Status     string // "Active", "Expired", or "Revoked"
}

// Active reports whether the token can currently authenticate API requests.
func (t APIToken) Active() bool { return t.Status == "Active" }

// Scope returns a human-readable description of which games the token can access.
func (t APIToken) Scope() string {
	if t.GameID == 0 {
		return "All managed games"
	}
	if t.GameName != "" {
		return t.GameName
	}
	return t.GameSlug
}

// ManagedGame is an active game an account gamemasters, for scoping tokens.
type ManagedGame struct {
	ID   int64
	Slug string
	Name string
}

// NewAPIToken describes a personal access token to create.
type NewAPIToken struct {
	AccountID int64
	GameID    int64  // optional: 0 for all games the account manages
	Label     string // required description, e.g. "Olympia turn runner"
	Days      int    // 0 means no expiration; 1..365 sets expiry
}

// ManagedGames lists active games where accountID is an active gamemaster.
func (s *Service) ManagedGames(ctx context.Context, accountID int64) ([]ManagedGame, error) {
	var list []ManagedGame
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			`SELECT g.id, g.slug, g.name
			   FROM memberships m
			   JOIN games g ON g.id = m.game_id
			  WHERE m.account_id = ?1 AND m.role = 'gamemaster' AND m.status = 'active'
			    AND g.status = 'active'
			  ORDER BY g.name COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, ManagedGame{
					ID:   stmt.ColumnInt64(0),
					Slug: stmt.ColumnText(1),
					Name: stmt.ColumnText(2),
				})
				return nil
			}, accountID)
	})
	return list, err
}

// CreateAPIToken creates a personal access token for accountID and returns its
// secret value once together with its metadata. Only the SHA-256 digest is
// stored in SQLite.
func (s *Service) CreateAPIToken(ctx context.Context, in NewAPIToken) (secret string, tok APIToken, err error) {
	label := strings.Join(strings.Fields(in.Label), " ")
	if label == "" || len(label) > maxTokenLabelLen {
		return "", APIToken{}, ErrTokenLabel
	}
	if in.Days < 0 || in.Days > maxTokenDays {
		return "", APIToken{}, ErrInvalidDays
	}

	secret = apiTokenPrefix + rand.Text()
	digest := digestOf(secret)
	prefix := secret
	if len(prefix) > displayPrefixLen {
		prefix = prefix[:displayPrefixLen]
	}

	now := s.now().UTC()
	var expiresAt any
	var expiresTime time.Time
	if in.Days > 0 {
		expiresTime = now.Add(time.Duration(in.Days) * 24 * time.Hour)
		expiresAt = expiresTime.Unix()
	}

	var gameName, gameSlug string
	var id int64
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		acct, ok, err := findAccount(conn, "id", in.AccountID)
		if err != nil {
			return err
		}
		if !ok || !acct.active {
			return ErrAccountSuspended
		}
		if in.GameID != 0 {
			var isGM bool
			if err := store.Query(conn,
				`SELECT g.name, g.slug
				   FROM memberships m
				   JOIN games g ON g.id = m.game_id
				  WHERE m.account_id = ?1 AND m.game_id = ?2
				    AND m.role = 'gamemaster' AND m.status = 'active'`,
				func(stmt *sqlite.Stmt) error {
					gameName = stmt.ColumnText(0)
					gameSlug = stmt.ColumnText(1)
					isGM = true
					return nil
				}, in.AccountID, in.GameID); err != nil {
				return err
			}
			if !isGM {
				return ErrTokenScope
			}
		}
		if err := store.Exec(conn,
			`INSERT INTO api_tokens (token_hash, token_prefix, account_id, game_id, label, created_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
			digest, prefix, in.AccountID, nullable(in.GameID), label, now.Unix(), expiresAt); err != nil {
			return err
		}
		id = conn.LastInsertRowID()
		return audit(conn, now, in.AccountID, in.GameID, "api_token.create", "api_token", id)
	})
	if err != nil {
		return "", APIToken{}, err
	}

	return secret, APIToken{
		ID:        id,
		Prefix:    prefix,
		AccountID: in.AccountID,
		GameID:    in.GameID,
		GameName:  gameName,
		GameSlug:  gameSlug,
		Label:     label,
		CreatedAt: now,
		ExpiresAt: expiresTime,
		Status:    "Active",
	}, nil
}

// APITokens lists accountID's personal access tokens, newest first.
func (s *Service) APITokens(ctx context.Context, accountID int64) ([]APIToken, error) {
	var list []APIToken
	now := s.now().UTC()
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			`SELECT t.id, t.token_prefix, t.account_id, coalesce(t.game_id, 0),
			        coalesce(g.name, ''), coalesce(g.slug, ''), t.label,
			        t.created_at, coalesce(t.last_used_at, 0),
			        coalesce(t.expires_at, 0), coalesce(t.revoked_at, 0)
			   FROM api_tokens t
			   LEFT JOIN games g ON g.id = t.game_id
			  WHERE t.account_id = ?1
			  ORDER BY t.created_at DESC, t.id DESC`,
			func(stmt *sqlite.Stmt) error {
				list = append(list, scanAPIToken(stmt, now))
				return nil
			}, accountID)
	})
	return list, err
}

func scanAPIToken(stmt *sqlite.Stmt, now time.Time) APIToken {
	tok := APIToken{
		ID:         stmt.ColumnInt64(0),
		Prefix:     stmt.ColumnText(1),
		AccountID:  stmt.ColumnInt64(2),
		GameID:     stmt.ColumnInt64(3),
		GameName:   stmt.ColumnText(4),
		GameSlug:   stmt.ColumnText(5),
		Label:      stmt.ColumnText(6),
		CreatedAt:  unix(stmt.ColumnInt64(7)),
		LastUsedAt: unix(stmt.ColumnInt64(8)),
		ExpiresAt:  unix(stmt.ColumnInt64(9)),
		RevokedAt:  unix(stmt.ColumnInt64(10)),
	}
	switch {
	case !tok.RevokedAt.IsZero():
		tok.Status = "Revoked"
	case !tok.ExpiresAt.IsZero() && !tok.ExpiresAt.After(now):
		tok.Status = "Expired"
	default:
		tok.Status = "Active"
	}
	return tok
}

// RevokeAPIToken revokes one of accountID's API tokens. Tokens belonging to
// another account are ignored.
func (s *Service) RevokeAPIToken(ctx context.Context, accountID, tokenID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		now := s.now().UTC()
		var gameID int64
		var found bool
		if err := store.Query(conn,
			`SELECT coalesce(game_id, 0) FROM api_tokens
			  WHERE id = ?1 AND account_id = ?2 AND revoked_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				gameID = stmt.ColumnInt64(0)
				found = true
				return nil
			}, tokenID, accountID); err != nil {
			return err
		}
		if !found {
			return nil
		}
		if err := store.Exec(conn,
			`UPDATE api_tokens SET revoked_at = ?1 WHERE id = ?2 AND account_id = ?3 AND revoked_at IS NULL`,
			now.Unix(), tokenID, accountID); err != nil {
			return err
		}
		return audit(conn, now, accountID, gameID, "api_token.revoke", "api_token", tokenID)
	})
}

// AuthenticateAPIToken validates a Bearer API token and returns its owning
// active account and token metadata, or ErrNotFound if unknown, expired,
// revoked, or belonging to a suspended account.
func (s *Service) AuthenticateAPIToken(ctx context.Context, rawToken string) (Account, APIToken, error) {
	if !strings.HasPrefix(rawToken, apiTokenPrefix) {
		return Account{}, APIToken{}, ErrNotFound
	}
	now := s.now().UTC()
	var acct Account
	var tok APIToken
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		err := store.Query(conn,
			`SELECT t.id, t.token_prefix, t.account_id, coalesce(t.game_id, 0),
			        coalesce(g.name, ''), coalesce(g.slug, ''), t.label,
			        t.created_at, coalesce(t.last_used_at, 0),
			        coalesce(t.expires_at, 0), coalesce(t.revoked_at, 0),
			        a.id, a.email, a.display_name,
			        EXISTS (SELECT 1 FROM site_roles r WHERE r.account_id = a.id AND r.role = 'administrator')
			   FROM api_tokens t
			   JOIN accounts a ON a.id = t.account_id
			   LEFT JOIN games g ON g.id = t.game_id
			  WHERE t.token_hash = ?1
			    AND t.revoked_at IS NULL
			    AND (t.expires_at IS NULL OR t.expires_at > ?2)
			    AND a.status = 'active'`,
			func(stmt *sqlite.Stmt) error {
				tok = scanAPIToken(stmt, now)
				acct = Account{
					ID:          stmt.ColumnInt64(11),
					Email:       stmt.ColumnText(12),
					DisplayName: stmt.ColumnText(13),
					Admin:       stmt.ColumnBool(14),
				}
				return nil
			}, digestOf(rawToken), now.Unix())
		if err != nil {
			return err
		}
		if tok.ID == 0 {
			return ErrNotFound
		}
		if tok.LastUsedAt.IsZero() || now.Sub(tok.LastUsedAt) >= lastSeenGranularity {
			return store.Exec(conn, `UPDATE api_tokens SET last_used_at = ?1 WHERE id = ?2`, now.Unix(), tok.ID)
		}
		return nil
	})
	if err != nil {
		return Account{}, APIToken{}, err
	}
	return acct, tok, nil
}
