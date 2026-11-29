// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package auth implements accounts, sessions, invitations and password
// resets (goals.md §5).
//
// Three kinds of secret token exist: session tokens, invitation tokens and
// password-reset tokens. Each is returned to its holder exactly once, and only
// its SHA-256 digest is stored, so nobody with access to the database or the
// administration pages can recover one.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/cerrs"
	pbmail "github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/store"
)

const (
	ErrInvalidCredentials = cerrs.Error("the email address or password is incorrect")
	ErrInvalidToken       = cerrs.Error("the link is invalid, has expired, or was already used")
	ErrPasswordLength     = cerrs.Error("the password must be between 8 and 72 characters")
	ErrWrongPassword      = cerrs.Error("the current password is incorrect")
	ErrInvalidEmail       = cerrs.Error("the email address is not valid")
	ErrDisplayName        = cerrs.Error("a display name is required")
	ErrAccountExists      = cerrs.Error("an account with that email address already exists")
	ErrAccountSuspended   = cerrs.Error("a suspended account cannot reset its password")
	ErrTooManyResets      = cerrs.Error("this account already has the maximum number of active password reset links")
	ErrPositionTaken      = cerrs.Error("the position in this invitation is already controlled by another player")
	ErrPositionRetired    = cerrs.Error("the position in this invitation has been retired")
	ErrGameArchived       = cerrs.Error("the game in this invitation has been archived")
	ErrInvitationAccepted = cerrs.Error("an accepted invitation cannot be reissued")
	ErrTokenLabel         = cerrs.Error("a token label is required (at most 80 characters)")
	ErrTokenScope         = cerrs.Error("you can only scope an API token to a game you gamemaster")
	ErrInvalidDays        = cerrs.Error("expiration must be between 0 and 365 days")
	ErrNotFound           = cerrs.Error("not found")
)

const (
	// SessionLifetime is how long a session lasts from sign-in. It does not
	// slide: a session ends 30 days after it began.
	SessionLifetime = 30 * 24 * time.Hour

	// InvitationLifetime is the default life of an invitation.
	InvitationLifetime = 7 * 24 * time.Hour

	// ResetLifetime is the life of a password-reset link.
	ResetLifetime = time.Hour

	minPasswordBytes = 8
	maxPasswordBytes = 72 // bcrypt ignores input beyond 72 bytes

	maxDisplayName = 80
	maxUserAgent   = 200

	// passwordCost is bcrypt's minimum. This is a deliberate, accepted risk:
	// the site's data is not high value. Do not raise it without asking.
	passwordCost = bcrypt.MinCost
)

// Service is the authentication service. It is safe for concurrent use.
type Service struct {
	db        *store.Store
	mailer    pbmail.Mailer
	publicURL string // no trailing slash
	now       func() time.Time
}

// New returns a Service. Links in email are built from publicURL.
func New(db *store.Store, mailer pbmail.Mailer, publicURL string) *Service {
	return &Service{
		db:        db,
		mailer:    mailer,
		publicURL: strings.TrimRight(publicURL, "/"),
		now:       time.Now,
	}
}

// Account is a signed-in identity.
type Account struct {
	ID          int64
	Email       string
	DisplayName string
	Admin       bool // holds the site administrator role
}

// newToken returns a fresh secret token and the digest to store for it.
func newToken() (token, digest string) {
	token = rand.Text()
	return token, digestOf(token)
}

func digestOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func hashPassword(password string) (string, error) {
	if len(password) < minPasswordBytes || len(password) > maxPasswordBytes {
		return "", ErrPasswordLength
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), passwordCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// dummyHash is compared against when no account matches, so that a failed
// sign-in costs the same whether or not the email address is known.
var dummyHash = sync.OnceValue(func() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte("no such account"), passwordCost)
	if err != nil {
		panic(err)
	}
	return hash
})

func passwordMatches(hash, password string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// normalizeEmail returns the bare, lower-cased address, or ErrInvalidEmail.
func normalizeEmail(email string) (string, error) {
	email = strings.TrimSpace(email)
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 {
		return "", ErrInvalidEmail
	}
	return strings.ToLower(email), nil
}

func normalizeDisplayName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || len(name) > maxDisplayName {
		return "", ErrDisplayName
	}
	return name, nil
}

// nullable binds 0 as NULL, for optional foreign keys.
func nullable(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func unix(seconds int64) time.Time {
	if seconds == 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

// audit records a significant action. actor 0 means the system or operator.
func audit(conn *sqlite.Conn, now time.Time, actor, gameID int64, action, subjectType string, subjectID int64) error {
	return store.Exec(conn,
		`INSERT INTO audit_events (occurred_at, actor_account_id, game_id, action, subject_type, subject_id)
		 VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
		now.Unix(), nullable(actor), nullable(gameID), action, subjectType, nullable(subjectID))
}

// accountRow is an account as stored, including what Account leaves out.
type accountRow struct {
	Account
	hash   string
	active bool
}

// findAccount looks an account up by "id" or "email". ok is false if none.
func findAccount(conn *sqlite.Conn, column string, value any) (row accountRow, ok bool, err error) {
	err = store.Query(conn,
		`SELECT a.id, a.email, a.display_name, a.password_hash, a.status,
		        EXISTS (SELECT 1 FROM site_roles r WHERE r.account_id = a.id AND r.role = 'administrator')
		   FROM accounts a WHERE a.`+column+` = ?1`,
		func(stmt *sqlite.Stmt) error {
			row = accountRow{
				Account: Account{
					ID:          stmt.ColumnInt64(0),
					Email:       stmt.ColumnText(1),
					DisplayName: stmt.ColumnText(2),
					Admin:       stmt.ColumnBool(5),
				},
				hash:   stmt.ColumnText(3),
				active: stmt.ColumnText(4) == "active",
			}
			ok = true
			return nil
		}, value)
	return row, ok, err
}

// UpdateDisplayName changes the name an account is shown under.
func (s *Service) UpdateDisplayName(ctx context.Context, accountID int64, name string) error {
	name, err := normalizeDisplayName(name)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn, `UPDATE accounts SET display_name = ?1, updated_at = ?2 WHERE id = ?3`,
			name, s.now().Unix(), accountID)
	})
}

// Membership is one of an account's roles in a game, for the My Games page.
type Membership struct {
	GameID             int64
	GameName           string
	GameArchived       bool
	AcceptLateOrders   bool
	Role               string    // "gamemaster" or "player"
	Retired            bool      // read-only access to history
	Positions          []string  // current positions, as "identifier" or "identifier — name"
	CurrentTurnID      int64     // ID of the current visible turn, if any
	CurrentTurnLabel   string    // display label of the current visible turn, if any
	CurrentTurnState   string    // "draft" (GM only), "open", "locked", "published", "archived"
	CurrentDeadline    time.Time // UTC deadline of the current visible turn, if set
	OrdersSubmitted       int       // player: active controlled positions with >= 1 order on current turn
	LatestReportTurnLabel string    // player: label of latest published turn with visible reports, if any
	ExpectedPositions     int       // gamemaster: active assigned positions in the game
	SubmittedPositions    int       // gamemaster: active assigned positions with >= 1 order on current turn
}

// NeedsAttention reports whether this game currently requires action from the
// user (missing orders on an open turn, or a locked turn awaiting GM processing).
func (m Membership) NeedsAttention() bool {
	if m.GameArchived || m.Retired {
		return false
	}
	if m.Role == "player" && m.CurrentTurnState == "open" && len(m.Positions) > 0 && m.OrdersSubmitted < len(m.Positions) {
		return true
	}
	if m.Role == "gamemaster" && m.CurrentTurnState == "locked" {
		return true
	}
	return false
}

func (m Membership) dashboardPriority() int {
	if m.GameArchived || m.Retired {
		return 3
	}
	if m.NeedsAttention() {
		return 0
	}
	if m.CurrentTurnState == "open" || m.CurrentTurnState == "locked" || m.CurrentTurnState == "draft" || m.LatestReportTurnLabel != "" {
		return 1
	}
	return 2
}

// Memberships lists an account's games, ordered with games requiring attention
// first and archived/retired games last.
func (s *Service) Memberships(ctx context.Context, accountID int64) ([]Membership, error) {
	var list []Membership
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var ids []int64
		err := store.Query(conn,
			`SELECT m.id, g.id, g.name, g.status = 'archived', g.accept_late_orders, m.role, m.status
			   FROM memberships m JOIN games g ON g.id = m.game_id
			  WHERE m.account_id = ?1
			  ORDER BY g.name COLLATE NOCASE, m.role`,
			func(stmt *sqlite.Stmt) error {
				ids = append(ids, stmt.ColumnInt64(0))
				list = append(list, Membership{
					GameID:           stmt.ColumnInt64(1),
					GameName:         stmt.ColumnText(2),
					GameArchived:     stmt.ColumnBool(3),
					AcceptLateOrders: stmt.ColumnBool(4),
					Role:             stmt.ColumnText(5),
					Retired:          stmt.ColumnText(6) == "retired",
				})
				return nil
			}, accountID)
		if err != nil {
			return err
		}
		for i, id := range ids {
			err := store.Query(conn,
				`SELECT p.identifier, coalesce(p.display_name, '')
				   FROM position_assignments pa JOIN positions p ON p.id = pa.position_id
				  WHERE pa.membership_id = ?1 AND pa.ended_at IS NULL
				  ORDER BY p.identifier`,
				func(stmt *sqlite.Stmt) error {
					label := stmt.ColumnText(0)
					if name := stmt.ColumnText(1); name != "" {
						label += " — " + name
					}
					list[i].Positions = append(list[i].Positions, label)
					return nil
				}, id)
			if err != nil {
				return err
			}

			// Draft turns are visible only to active gamemasters, never to players.
			turnQuery := `SELECT id, label, state, coalesce(deadline_at, 0)
			                FROM turns
			               WHERE game_id = ?1 AND state <> 'draft'
			               ORDER BY CASE state
			                          WHEN 'open' THEN 0
			                          WHEN 'locked' THEN 1
			                          WHEN 'published' THEN 2
			                          ELSE 3
			                        END,
			                        sequence DESC
			               LIMIT 1`
			if list[i].Role == "gamemaster" && !list[i].Retired {
				turnQuery = `SELECT id, label, state, coalesce(deadline_at, 0)
				               FROM turns
				              WHERE game_id = ?1
				              ORDER BY CASE state
				                         WHEN 'open' THEN 0
				                         WHEN 'locked' THEN 1
				                         WHEN 'draft' THEN 2
				                         WHEN 'published' THEN 3
				                         ELSE 4
				                       END,
				                       CASE state WHEN 'draft' THEN sequence ELSE -sequence END
				              LIMIT 1`
			}
			if err := store.Query(conn, turnQuery,
				func(stmt *sqlite.Stmt) error {
					list[i].CurrentTurnID = stmt.ColumnInt64(0)
					list[i].CurrentTurnLabel = stmt.ColumnText(1)
					list[i].CurrentTurnState = stmt.ColumnText(2)
					list[i].CurrentDeadline = unix(stmt.ColumnInt64(3))
					return nil
				}, list[i].GameID); err != nil {
				return err
			}

			if list[i].CurrentTurnID != 0 && !list[i].Retired && (list[i].CurrentTurnState == "open" || list[i].CurrentTurnState == "locked") {
				switch list[i].Role {
				case "player":
					if err := store.Query(conn,
						`SELECT count(DISTINCT pa.position_id)
						   FROM position_assignments pa
						   JOIN positions p ON p.id = pa.position_id AND p.status = 'active'
						   JOIN files f ON f.position_id = pa.position_id
						               AND f.turn_id = ?1
						               AND f.game_id = pa.game_id
						               AND f.category = 'order'
						               AND f.deleted_at IS NULL
						  WHERE pa.membership_id = ?2 AND pa.ended_at IS NULL`,
						func(stmt *sqlite.Stmt) error {
							list[i].OrdersSubmitted = int(stmt.ColumnInt64(0))
							return nil
						}, list[i].CurrentTurnID, id); err != nil {
						return err
					}
				case "gamemaster":
					if err := store.Query(conn,
						`SELECT count(*),
						        coalesce(sum(CASE WHEN EXISTS (
						            SELECT 1 FROM files f
						             WHERE f.turn_id = ?1 AND f.position_id = p.id
						               AND f.category = 'order' AND f.deleted_at IS NULL
						        ) THEN 1 ELSE 0 END), 0)
						   FROM positions p
						   JOIN position_assignments pa ON pa.position_id = p.id AND pa.ended_at IS NULL
						   JOIN memberships m ON m.id = pa.membership_id AND m.status = 'active'
						  WHERE p.game_id = ?2 AND p.status = 'active'`,
						func(stmt *sqlite.Stmt) error {
							list[i].ExpectedPositions = int(stmt.ColumnInt64(0))
							list[i].SubmittedPositions = int(stmt.ColumnInt64(1))
							return nil
						}, list[i].CurrentTurnID, list[i].GameID); err != nil {
						return err
					}
				}
			}

			if list[i].Role == "player" && !list[i].Retired {
				if err := store.Query(conn,
					`SELECT t.label
					   FROM turns t
					  WHERE t.game_id = ?1
					    AND t.state IN ('published', 'archived')
					    AND EXISTS (
					        SELECT 1 FROM files f
					         WHERE f.turn_id = t.id AND f.game_id = t.game_id
					           AND f.published_at IS NOT NULL
					           AND f.deleted_at IS NULL
					           AND f.hidden_at IS NULL
					           AND (
					               f.category = 'shared_report'
					               OR (f.category = 'private_report' AND EXISTS (
					                   SELECT 1 FROM position_assignments pa
					                    WHERE pa.game_id = f.game_id
					                      AND pa.position_id = f.position_id
					                      AND pa.membership_id = ?2
					                      AND pa.ended_at IS NULL
					               ))
					           )
					    )
					  ORDER BY t.sequence DESC
					  LIMIT 1`,
					func(stmt *sqlite.Stmt) error {
						list[i].LatestReportTurnLabel = stmt.ColumnText(0)
						return nil
					}, list[i].GameID, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(list, func(a, b Membership) int {
		if pa, pb := a.dashboardPriority(), b.dashboardPriority(); pa != pb {
			if pa < pb {
				return -1
			}
			return 1
		}
		if c := strings.Compare(strings.ToLower(a.GameName), strings.ToLower(b.GameName)); c != 0 {
			return c
		}
		return strings.Compare(a.Role, b.Role)
	})
	return list, nil
}
