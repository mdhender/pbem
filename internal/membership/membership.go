// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package membership implements gamemaster-scoped game membership, player
// positions, position assignments, and game invitations (goals.md §5, §9,
// §12 milestone 3).
//
// Roles are scoped: only an active gamemaster of a game may manage that game's
// positions, players, and invitations. Site administrators do not implicitly get
// gamemaster permissions.
package membership

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/mail"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/cerrs"
	pbmail "github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/store"
)

const (
	ErrNotFound          = cerrs.Error("not found")
	ErrForbidden         = cerrs.Error("you are not a gamemaster for this game")
	ErrNotMember         = cerrs.Error("you are not a member of this game")
	ErrGameArchived      = cerrs.Error("this game is archived and cannot be changed")
	ErrInvalidEmail      = cerrs.Error("the email address is not valid")
	ErrInvalidDays       = cerrs.Error("an invitation lasts between 1 and 30 days")
	ErrInvalidIdentifier = cerrs.Error("the position identifier must start with a letter or digit and use only letters, digits, hyphens and underscores")
	ErrPositionName      = cerrs.Error("the position display name must be at most 100 characters")
	ErrIdentifierTaken   = cerrs.Error("a position with that identifier already exists in this game")
	ErrPositionTaken     = cerrs.Error("that position is already controlled by a player")
	ErrPositionRetired   = cerrs.Error("that position is retired")
	ErrInvitationPending  = cerrs.Error("there is already a pending invitation for that position")
	ErrInvitationAccepted = cerrs.Error("an accepted invitation cannot be reissued")
	ErrInvalidStatus      = cerrs.Error("the status is not valid")
	ErrPlayerRetired     = cerrs.Error("cannot assign a position to a retired player")
	ErrAccountSuspended  = cerrs.Error("cannot assign a position to a suspended account")
)

const (
	defaultInvitationDays = 7
	maxInvitationDays     = 30
	maxIdentifierLen      = 64
	maxPositionNameLen    = 100
)

// Service implements game membership rules. It is safe for concurrent use.
type Service struct {
	db        *store.Store
	mailer    pbmail.Mailer
	publicURL string // no trailing slash
	now       func() time.Time
}

// New returns a membership Service. Links in invitation emails are built from
// publicURL.
func New(db *store.Store, mailer pbmail.Mailer, publicURL string) *Service {
	return &Service{
		db:        db,
		mailer:    mailer,
		publicURL: strings.TrimRight(publicURL, "/"),
		now:       time.Now,
	}
}

// Game is a game's summary for gamemaster and player pages.
type Game struct {
	ID               int64
	Slug             string
	Name             string
	Status           string // "active" or "archived"
	AcceptLateOrders bool
}

// Active reports whether the game is active (not archived).
func (g Game) Active() bool { return g.Status == "active" }

// requireGM verifies that actorID is an active gamemaster of gameID and
// returns the game. Non-gamemasters (including site administrators without a
// gamemaster membership) receive ErrForbidden, even when gameID does not exist,
// so unauthorized accounts cannot probe game IDs.
func requireGM(conn *sqlite.Conn, gameID, actorID int64) (Game, error) {
	var g Game
	var ok bool
	err := store.Query(conn,
		`SELECT g.id, g.slug, g.name, g.status, g.accept_late_orders
		   FROM memberships m
		   JOIN games g ON g.id = m.game_id
		  WHERE m.game_id = ?1 AND m.account_id = ?2
		    AND m.role = 'gamemaster' AND m.status = 'active'`,
		func(stmt *sqlite.Stmt) error {
			g = Game{
				ID:               stmt.ColumnInt64(0),
				Slug:             stmt.ColumnText(1),
				Name:             stmt.ColumnText(2),
				Status:           stmt.ColumnText(3),
				AcceptLateOrders: stmt.ColumnBool(4),
			}
			ok = true
			return nil
		}, gameID, actorID)
	if err != nil {
		return Game{}, err
	}
	if !ok {
		return Game{}, ErrForbidden
	}
	return g, nil
}

// GameForGM returns gameID if actorID is an active gamemaster for it, or
// ErrForbidden otherwise.
func (s *Service) GameForGM(ctx context.Context, actorID, gameID int64) (Game, error) {
	var g Game
	err := s.db.Do(ctx, func(conn *sqlite.Conn) (err error) {
		g, err = requireGM(conn, gameID, actorID)
		return err
	})
	return g, err
}

func newToken() (token, digest string) {
	token = rand.Text()
	sum := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(sum[:])
}

func normalizeEmail(email string) (string, error) {
	email = strings.TrimSpace(email)
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || len(email) > 254 {
		return "", ErrInvalidEmail
	}
	return strings.ToLower(email), nil
}

// normalizeIdentifier validates a game-specific position identifier.
// Identifiers become directory names in export/import ZIP archives, so they
// must start with an ASCII letter or digit and use only letters, digits,
// hyphens and underscores.
func normalizeIdentifier(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > maxIdentifierLen {
		return "", ErrInvalidIdentifier
	}
	for i := range len(id) {
		c := id[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 && !isAlnum {
			return "", ErrInvalidIdentifier
		}
		if !isAlnum && c != '-' && c != '_' {
			return "", ErrInvalidIdentifier
		}
	}
	return id, nil
}

func normalizePositionName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if len(name) > maxPositionNameLen {
		return "", ErrPositionName
	}
	return name, nil
}

func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableID(id int64) any {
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

func audit(conn *sqlite.Conn, now time.Time, actor, gameID int64, action, subjectType string, subjectID int64) error {
	return store.Exec(conn,
		`INSERT INTO audit_events (occurred_at, actor_account_id, game_id, action, subject_type, subject_id)
		 VALUES (?1, ?2, ?3, ?4, ?5, ?6)`,
		now.Unix(), nullableID(actor), nullableID(gameID), action, subjectType, nullableID(subjectID))
}
