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

// maxOpenResets caps the unexpired reset links per account, so the form
// cannot be used to flood someone's inbox.
const maxOpenResets = 3

// ChangePassword replaces the account's password after checking the current
// one, and ends the account's other sessions.
func (s *Service) ChangePassword(ctx context.Context, accountID, keepSessionID int64, current, next string) error {
	hash, err := hashPassword(next)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		acct, ok, err := findAccount(conn, "id", accountID)
		if err != nil {
			return err
		}
		if !ok || !passwordMatches(acct.hash, current) {
			return ErrWrongPassword
		}
		now := s.now()
		if err := setPassword(conn, accountID, hash, keepSessionID, now); err != nil {
			return err
		}
		return audit(conn, now, accountID, 0, "password.change", "account", accountID)
	})
}

// setPassword stores a new hash, ends the account's sessions other than
// keepSessionID, and cancels its outstanding reset links.
func setPassword(conn *sqlite.Conn, accountID int64, hash string, keepSessionID int64, now time.Time) error {
	if err := store.Exec(conn, `UPDATE accounts SET password_hash = ?1, updated_at = ?2 WHERE id = ?3`,
		hash, now.Unix(), accountID); err != nil {
		return err
	}
	if err := revokeSessions(conn, accountID, keepSessionID, now); err != nil {
		return err
	}
	return store.Exec(conn, `UPDATE password_resets SET used_at = ?1 WHERE account_id = ?2 AND used_at IS NULL`,
		now.Unix(), accountID)
}

// RequestPasswordReset emails a reset link to the account with the given
// address, if there is an active one. initiatedBy is the administrator who
// asked, or 0 when the account holder did.
//
// Self-service requests (initiatedBy == 0) never reveal whether an account
// exists: an unknown, suspended or rate-capped address returns nil without
// sending anything. Administrator-initiated requests (initiatedBy != 0)
// return ErrInvalidEmail, ErrNotFound, ErrAccountSuspended, ErrTooManyResets
// or mail.ErrNotConfigured so the administrator can see why no email was sent.
//
// In every case the current password stays valid until the link is used, and
// the token is never returned to the caller.
func (s *Service) RequestPasswordReset(ctx context.Context, email string, initiatedBy int64) error {
	admin := initiatedBy != 0
	email, err := normalizeEmail(email)
	if err != nil {
		if admin {
			return err
		}
		return nil
	}
	if _, disabled := s.mailer.(pbmail.Disabled); disabled {
		return pbmail.ErrNotConfigured
	}
	var token, to string
	var resetID int64
	siteName := "PBeM Exchange"
	resetLife := ResetLifetime
	now := s.now()
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		if err := store.Query(conn,
			`SELECT site_name, reset_lifetime_minutes FROM site_settings WHERE id = 1`,
			func(stmt *sqlite.Stmt) error {
				if n := stmt.ColumnText(0); n != "" {
					siteName = n
				}
				if mins := stmt.ColumnInt64(1); mins >= 5 && mins <= 1440 {
					resetLife = time.Duration(mins) * time.Minute
				}
				return nil
			}); err != nil {
			return err
		}
		acct, ok, err := findAccount(conn, "email", email)
		if err != nil {
			return err
		}
		if !ok {
			if admin {
				return ErrNotFound
			}
			return nil
		}
		if !acct.active {
			if admin {
				return ErrAccountSuspended
			}
			return nil
		}
		var open int64
		if err := store.Query(conn,
			`SELECT count(*) FROM password_resets WHERE account_id = ?1 AND used_at IS NULL AND expires_at > ?2`,
			func(stmt *sqlite.Stmt) error { open = stmt.ColumnInt64(0); return nil },
			acct.ID, now.Unix()); err != nil {
			return err
		}
		if open >= maxOpenResets {
			if admin {
				return ErrTooManyResets
			}
			return nil
		}
		var digest string
		token, digest = newToken()
		to = acct.Email
		if err := store.Exec(conn,
			`INSERT INTO password_resets (token_hash, account_id, initiated_by, created_at, expires_at)
			 VALUES (?1, ?2, ?3, ?4, ?5)`,
			digest, acct.ID, nullable(initiatedBy), now.Unix(), now.Add(resetLife).Unix()); err != nil {
			return err
		}
		resetID = conn.LastInsertRowID()
		return audit(conn, now, initiatedBy, 0, "password.reset.request", "account", acct.ID)
	})
	if err != nil || token == "" {
		return err
	}
	lifeText := fmt.Sprintf("%d minutes", int(resetLife/time.Minute))
	if resetLife == time.Hour {
		lifeText = "one hour"
	}
	sendErr := s.mailer.Send(ctx, pbmail.Message{
		To:      to,
		Subject: fmt.Sprintf("Reset your %s password", siteName),
		Text: fmt.Sprintf(`A password reset was requested for your %s account.

To choose a new password, open this link within %s:

%s/password/new?token=%s

The link can be used once. Your current password keeps working until you
choose a new one. If you did not ask for this, you can ignore this message.
`, siteName, lifeText, s.publicURL, token),
	})
	if sendErr != nil {
		// Nobody received the token; retire it so a failed send does not
		// consume one of the account's open reset slots.
		_ = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
			return store.Exec(conn, `UPDATE password_resets SET used_at = ?1 WHERE id = ?2 AND used_at IS NULL`,
				s.now().Unix(), resetID)
		})
		return sendErr
	}
	return nil
}

// CheckResetToken reports whether a reset link can still be used. It returns
// ErrInvalidToken if not.
func (s *Service) CheckResetToken(ctx context.Context, token string) error {
	return s.db.Do(ctx, func(conn *sqlite.Conn) error {
		_, err := s.pendingReset(conn, token)
		return err
	})
}

// pendingReset returns the account a usable reset token belongs to.
func (s *Service) pendingReset(conn *sqlite.Conn, token string) (accountID int64, err error) {
	if token == "" {
		return 0, ErrInvalidToken
	}
	err = store.Query(conn,
		`SELECT r.account_id FROM password_resets r JOIN accounts a ON a.id = r.account_id
		  WHERE r.token_hash = ?1 AND r.used_at IS NULL AND r.expires_at > ?2 AND a.status = 'active'`,
		func(stmt *sqlite.Stmt) error { accountID = stmt.ColumnInt64(0); return nil },
		digestOf(token), s.now().Unix())
	if err == nil && accountID == 0 {
		err = ErrInvalidToken
	}
	return accountID, err
}

// CompleteReset sets a new password using a reset link. The link, and any
// other outstanding link for the account, stops working, and every session of
// the account ends.
func (s *Service) CompleteReset(ctx context.Context, token, password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		accountID, err := s.pendingReset(conn, token)
		if err != nil {
			return err
		}
		now := s.now()
		if err := setPassword(conn, accountID, hash, 0, now); err != nil {
			return err
		}
		return audit(conn, now, accountID, 0, "password.reset.complete", "account", accountID)
	})
}
