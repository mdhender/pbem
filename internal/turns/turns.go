// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package turns implements gamemaster-scoped turn creation, configuration,
// lifecycle transitions (draft -> open -> locked -> published -> archived,
// plus audited reopen), and turn dashboards (goals.md §3, §4, §12 milestone 4).
//
// Roles are scoped: only an active gamemaster of a game may manage its turns.
// Site administrators do not implicitly get gamemaster permissions. Players
// never see draft turns.
package turns

import (
	"encoding/json"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/cerrs"
	"github.com/mdhender/pbem/internal/store"
)

const (
	StateDraft     = "draft"
	StateOpen      = "open"
	StateLocked    = "locked"
	StatePublished = "published"
	StateArchived  = "archived"
)

const (
	ErrNotFound             = cerrs.Error("not found")
	ErrForbidden            = cerrs.Error("you are not a gamemaster for this game")
	ErrGameArchived         = cerrs.Error("this game is archived and cannot be changed")
	ErrInvalidLabel         = cerrs.Error("a turn label is required and must be at most 64 characters")
	ErrTurnAlreadyOpen      = cerrs.Error("another turn is already open for this game")
	ErrInvalidTransition    = cerrs.Error("that turn cannot change to the requested state")
	ErrTurnNotEditable      = cerrs.Error("only draft and open turns can be edited")
	ErrReopenReasonRequired = cerrs.Error("a reason for reopening the turn is required")
	ErrReopenReasonTooLong  = cerrs.Error("the reopen reason must be at most 500 characters")
)

const (
	maxLabelLen        = 64
	maxReopenReasonLen = 500
)

// Service implements turn lifecycle rules. It is safe for concurrent use.
type Service struct {
	db  *store.Store
	now func() time.Time
}

// New returns a turns Service backed by db.
func New(db *store.Store) *Service {
	return &Service{db: db, now: time.Now}
}

// Game is a game's summary for turn management pages.
type Game struct {
	ID               int64
	Slug             string
	Name             string
	Status           string // "active" or "archived"
	AcceptLateOrders bool
}

// Active reports whether the game is active (not archived).
func (g Game) Active() bool { return g.Status == "active" }

// Turn is one turn of a game.
type Turn struct {
	ID          int64
	GameID      int64
	Sequence    int64
	Label       string
	State       string
	DeadlineAt  time.Time
	CreatedAt   time.Time
	OpenedAt    time.Time
	LockedAt    time.Time
	PublishedAt time.Time
	ArchivedAt  time.Time
}

func (t Turn) IsDraft() bool     { return t.State == StateDraft }
func (t Turn) IsOpen() bool      { return t.State == StateOpen }
func (t Turn) IsLocked() bool    { return t.State == StateLocked }
func (t Turn) IsPublished() bool { return t.State == StatePublished }
func (t Turn) IsArchived() bool  { return t.State == StateArchived }

// Editable reports whether a gamemaster may edit the turn's label and deadline.
func (t Turn) Editable() bool { return t.State == StateDraft || t.State == StateOpen }

// HasDeadline reports whether the turn has a submission deadline set.
func (t Turn) HasDeadline() bool { return !t.DeadlineAt.IsZero() }

// PastDeadline reports whether now is strictly after the turn's deadline.
func (t Turn) PastDeadline(now time.Time) bool {
	return !t.DeadlineAt.IsZero() && now.After(t.DeadlineAt)
}

// AcceptingOrders reports whether orders are currently accepted for this turn
// given the game's late-order policy.
func (t Turn) AcceptingOrders(now time.Time, acceptLate bool) bool {
	if t.State != StateOpen {
		return false
	}
	return t.DeadlineAt.IsZero() || !now.After(t.DeadlineAt) || acceptLate
}

// StateLabel returns a human-readable label for the turn's lifecycle state.
func (t Turn) StateLabel() string {
	switch t.State {
	case StateDraft:
		return "Draft"
	case StateOpen:
		return "Open"
	case StateLocked:
		return "Locked"
	case StatePublished:
		return "Published"
	case StateArchived:
		return "Archived"
	default:
		return t.State
	}
}

// TurnInput describes a turn's editable fields.
type TurnInput struct {
	Label      string
	DeadlineAt time.Time // zero means no deadline
}

// PositionSubmission summarizes one active assigned position's order status for a turn.
type PositionSubmission struct {
	PositionID   int64
	Identifier   string
	DisplayName  string
	HolderName   string
	HolderEmail  string
	FileCount    int64
	LastUploadAt time.Time
}

// Label returns "identifier — display name" or "identifier".
func (p PositionSubmission) Label() string {
	if p.DisplayName != "" {
		return p.Identifier + " — " + p.DisplayName
	}
	return p.Identifier
}

// Submitted reports whether the position has at least one order file for the turn.
func (p PositionSubmission) Submitted() bool { return p.FileCount > 0 }

// TurnSummary holds counts for a turn's submissions and reports.
type TurnSummary struct {
	ExpectedPositions int64
	Submitted         int64
	Missing           int64
	StagedPrivate     int64
	StagedShared      int64
	StagedRecipients  int64
	PublishedFiles    int64
}

// StagedTotal returns the total number of staged report files awaiting publication.
func (s TurnSummary) StagedTotal() int64 { return s.StagedPrivate + s.StagedShared }

// ReopenEvent is one audited turn.reopen entry for a turn.
type ReopenEvent struct {
	OccurredAt time.Time
	ActorName  string
	Reason     string
}

// Dashboard is the gamemaster's turn dashboard for a game.
type Dashboard struct {
	Game        Game
	CurrentTurn *Turn
	HasOpenTurn bool
	Summary     TurnSummary
	Submissions []PositionSubmission
	Now         time.Time
}

// TurnList is the list of all turns in a game.
type TurnList struct {
	Game         Game
	Turns        []Turn
	HasOpenTurn  bool
	NextSequence int64
	Now          time.Time
}

// TurnDetail is the full view of one turn for a gamemaster.
type TurnDetail struct {
	Game         Game
	Turn         Turn
	HasOpenTurn  bool
	OpenTurnID   int64
	NextDraft    *Turn
	NextSequence int64
	Summary      TurnSummary
	Submissions  []PositionSubmission
	ReopenEvents []ReopenEvent
	Now          time.Time
}

// PublishResult reports the published turn and any next turn opened atomically.
type PublishResult struct {
	PublishedTurn Turn
	OpenedTurn    *Turn
}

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

func normalizeLabel(label string) (string, error) {
	label = strings.Join(strings.Fields(label), " ")
	if label == "" || len(label) > maxLabelLen {
		return "", ErrInvalidLabel
	}
	return label, nil
}

func normalizeReason(reason string) (string, error) {
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		return "", ErrReopenReasonRequired
	}
	if len(reason) > maxReopenReasonLen {
		return "", ErrReopenReasonTooLong
	}
	return reason, nil
}

func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Unix()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func unix(seconds int64) time.Time {
	if seconds == 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

func audit(conn *sqlite.Conn, now time.Time, actor, gameID int64, action, subjectType string, subjectID int64, detail any) error {
	var detailJSON any
	if detail != nil {
		raw, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		detailJSON = string(raw)
	}
	return store.Exec(conn,
		`INSERT INTO audit_events (occurred_at, actor_account_id, game_id, action, subject_type, subject_id, detail)
		 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
		now.Unix(), nullableID(actor), nullableID(gameID), action, subjectType, nullableID(subjectID), detailJSON)
}
