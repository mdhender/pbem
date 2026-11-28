// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package turns

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

const turnSelect = `
	SELECT id, game_id, sequence, label, state,
	       coalesce(deadline_at, 0), created_at, coalesce(opened_at, 0),
	       coalesce(locked_at, 0), coalesce(published_at, 0), coalesce(archived_at, 0)
	  FROM turns`

func scanTurn(stmt *sqlite.Stmt) Turn {
	return Turn{
		ID:          stmt.ColumnInt64(0),
		GameID:      stmt.ColumnInt64(1),
		Sequence:    stmt.ColumnInt64(2),
		Label:       stmt.ColumnText(3),
		State:       stmt.ColumnText(4),
		DeadlineAt:  unix(stmt.ColumnInt64(5)),
		CreatedAt:   unix(stmt.ColumnInt64(6)),
		OpenedAt:    unix(stmt.ColumnInt64(7)),
		LockedAt:    unix(stmt.ColumnInt64(8)),
		PublishedAt: unix(stmt.ColumnInt64(9)),
		ArchivedAt:  unix(stmt.ColumnInt64(10)),
	}
}

func findTurn(conn *sqlite.Conn, gameID, turnID int64) (Turn, bool, error) {
	var t Turn
	var ok bool
	err := store.Query(conn, turnSelect+` WHERE id = ?1 AND game_id = ?2`,
		func(stmt *sqlite.Stmt) error {
			t = scanTurn(stmt)
			ok = true
			return nil
		}, turnID, gameID)
	return t, ok, err
}

func openTurnID(conn *sqlite.Conn, gameID int64) (int64, error) {
	var id int64
	err := store.Query(conn, `SELECT id FROM turns WHERE game_id = ?1 AND state = 'open'`,
		func(stmt *sqlite.Stmt) error { id = stmt.ColumnInt64(0); return nil }, gameID)
	return id, err
}

func nextSequence(conn *sqlite.Conn, gameID int64) (int64, error) {
	var next int64
	err := store.Query(conn, `SELECT coalesce(max(sequence), 0) + 1 FROM turns WHERE game_id = ?1`,
		func(stmt *sqlite.Stmt) error { next = stmt.ColumnInt64(0); return nil }, gameID)
	return next, err
}

func loadTurnSubmissions(conn *sqlite.Conn, gameID, turnID int64) ([]PositionSubmission, TurnSummary, error) {
	var subs []PositionSubmission
	var sum TurnSummary

	// Expected positions are active positions currently assigned to an active player.
	err := store.Query(conn,
		`SELECT p.id, p.identifier, coalesce(p.display_name, ''),
		        a.display_name, a.email,
		        (SELECT count(*) FROM files f
		          WHERE f.turn_id = ?1 AND f.position_id = p.id
		            AND f.category = 'order' AND f.deleted_at IS NULL),
		        coalesce((SELECT max(f.created_at) FROM files f
		          WHERE f.turn_id = ?1 AND f.position_id = p.id
		            AND f.category = 'order' AND f.deleted_at IS NULL), 0)
		   FROM positions p
		   JOIN position_assignments pa ON pa.position_id = p.id AND pa.ended_at IS NULL
		   JOIN memberships m ON m.id = pa.membership_id AND m.status = 'active'
		   JOIN accounts a ON a.id = m.account_id
		  WHERE p.game_id = ?2 AND p.status = 'active'
		  ORDER BY p.identifier COLLATE NOCASE ASC`,
		func(stmt *sqlite.Stmt) error {
			ps := PositionSubmission{
				PositionID:   stmt.ColumnInt64(0),
				Identifier:   stmt.ColumnText(1),
				DisplayName:  stmt.ColumnText(2),
				HolderName:   stmt.ColumnText(3),
				HolderEmail:  stmt.ColumnText(4),
				FileCount:    stmt.ColumnInt64(5),
				LastUploadAt: unix(stmt.ColumnInt64(6)),
			}
			subs = append(subs, ps)
			sum.ExpectedPositions++
			if ps.FileCount > 0 {
				sum.Submitted++
			}
			return nil
		}, turnID, gameID)
	if err != nil {
		return nil, TurnSummary{}, err
	}
	sum.Missing = sum.ExpectedPositions - sum.Submitted

	if err := store.Query(conn,
		`SELECT coalesce(sum(CASE WHEN category = 'private_report' AND published_at IS NULL THEN 1 ELSE 0 END), 0),
		        coalesce(sum(CASE WHEN category = 'shared_report' AND published_at IS NULL THEN 1 ELSE 0 END), 0),
		        count(DISTINCT CASE WHEN category = 'private_report' AND published_at IS NULL THEN position_id END),
		        coalesce(sum(CASE WHEN category IN ('private_report', 'shared_report') AND published_at IS NOT NULL THEN 1 ELSE 0 END), 0)
		   FROM files
		  WHERE turn_id = ?1 AND deleted_at IS NULL`,
		func(stmt *sqlite.Stmt) error {
			sum.StagedPrivate = stmt.ColumnInt64(0)
			sum.StagedShared = stmt.ColumnInt64(1)
			sum.StagedRecipients = stmt.ColumnInt64(2)
			sum.PublishedFiles = stmt.ColumnInt64(3)
			return nil
		}, turnID); err != nil {
		return nil, TurnSummary{}, err
	}
	return subs, sum, nil
}

func loadReopenEvents(conn *sqlite.Conn, gameID, turnID int64) ([]ReopenEvent, error) {
	var events []ReopenEvent
	err := store.Query(conn,
		`SELECT e.occurred_at, coalesce(a.display_name, ''), coalesce(e.detail, '')
		   FROM audit_events e
		   LEFT JOIN accounts a ON a.id = e.actor_account_id
		  WHERE e.game_id = ?1 AND e.subject_type = 'turn' AND e.subject_id = ?2
		    AND e.action = 'turn.reopen'
		  ORDER BY e.occurred_at DESC, e.id DESC`,
		func(stmt *sqlite.Stmt) error {
			var payload struct {
				Reason string `json:"reason"`
			}
			if raw := stmt.ColumnText(2); raw != "" {
				_ = json.Unmarshal([]byte(raw), &payload)
			}
			events = append(events, ReopenEvent{
				OccurredAt: unix(stmt.ColumnInt64(0)),
				ActorName:  stmt.ColumnText(1),
				Reason:     payload.Reason,
			})
			return nil
		}, gameID, turnID)
	return events, err
}

// Dashboard returns the gamemaster's turn dashboard for gameID.
func (s *Service) Dashboard(ctx context.Context, actorID, gameID int64) (Dashboard, error) {
	d := Dashboard{Now: s.now().UTC()}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		d.Game = g

		openID, err := openTurnID(conn, gameID)
		if err != nil {
			return err
		}
		d.HasOpenTurn = openID != 0

		// Pick the most actionable turn: open -> locked -> draft -> published/archived.
		var cur Turn
		var found bool
		err = store.Query(conn,
			turnSelect+`
			 WHERE game_id = ?1
			 ORDER BY CASE state
			            WHEN 'open' THEN 0
			            WHEN 'locked' THEN 1
			            WHEN 'draft' THEN 2
			            WHEN 'published' THEN 3
			            ELSE 4
			          END,
			          CASE state WHEN 'draft' THEN sequence ELSE -sequence END
			 LIMIT 1`,
			func(stmt *sqlite.Stmt) error {
				cur = scanTurn(stmt)
				found = true
				return nil
			}, gameID)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		d.CurrentTurn = &cur
		subs, sum, err := loadTurnSubmissions(conn, gameID, cur.ID)
		if err != nil {
			return err
		}
		d.Submissions = subs
		d.Summary = sum
		return nil
	})
	return d, err
}

// Turns returns all turns for gameID, newest (highest sequence) first.
func (s *Service) Turns(ctx context.Context, actorID, gameID int64) (TurnList, error) {
	tl := TurnList{Now: s.now().UTC()}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		tl.Game = g

		openID, err := openTurnID(conn, gameID)
		if err != nil {
			return err
		}
		tl.HasOpenTurn = openID != 0

		next, err := nextSequence(conn, gameID)
		if err != nil {
			return err
		}
		tl.NextSequence = next

		return store.Query(conn, turnSelect+` WHERE game_id = ?1 ORDER BY sequence DESC`,
			func(stmt *sqlite.Stmt) error {
				tl.Turns = append(tl.Turns, scanTurn(stmt))
				return nil
			}, gameID)
	})
	return tl, err
}

// NextTurnInfo returns the game, the next turn sequence number, and whether a
// turn is currently open, for the Create Turn form.
func (s *Service) NextTurnInfo(ctx context.Context, actorID, gameID int64) (Game, int64, bool, error) {
	var g Game
	var next int64
	var hasOpen bool
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var err error
		g, err = requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		next, err = nextSequence(conn, gameID)
		if err != nil {
			return err
		}
		openID, err := openTurnID(conn, gameID)
		if err != nil {
			return err
		}
		hasOpen = openID != 0
		return nil
	})
	return g, next, hasOpen, err
}

// TurnByID returns the full gamemaster view of one turn.
func (s *Service) TurnByID(ctx context.Context, actorID, gameID, turnID int64) (TurnDetail, error) {
	td := TurnDetail{Now: s.now().UTC()}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		td.Game = g

		t, ok, err := findTurn(conn, gameID, turnID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		td.Turn = t

		openID, err := openTurnID(conn, gameID)
		if err != nil {
			return err
		}
		td.OpenTurnID = openID
		td.HasOpenTurn = openID != 0

		next, err := nextSequence(conn, gameID)
		if err != nil {
			return err
		}
		td.NextSequence = next

		// If this turn is locked, check whether a subsequent draft turn already exists.
		if t.State == StateLocked {
			var draft Turn
			var foundDraft bool
			if err := store.Query(conn,
				turnSelect+` WHERE game_id = ?1 AND state = 'draft' AND sequence > ?2 ORDER BY sequence ASC LIMIT 1`,
				func(stmt *sqlite.Stmt) error {
					draft = scanTurn(stmt)
					foundDraft = true
					return nil
				}, gameID, t.Sequence); err != nil {
				return err
			}
			if foundDraft {
				td.NextDraft = &draft
			}
		}

		subs, sum, err := loadTurnSubmissions(conn, gameID, t.ID)
		if err != nil {
			return err
		}
		td.Submissions = subs
		td.Summary = sum

		events, err := loadReopenEvents(conn, gameID, t.ID)
		if err != nil {
			return err
		}
		td.ReopenEvents = events
		return nil
	})
	return td, err
}

// CreateTurn creates a new turn in draft state with the next sequence number.
func (s *Service) CreateTurn(ctx context.Context, actorID, gameID int64, in TurnInput) (Turn, error) {
	label, err := normalizeLabel(in.Label)
	if err != nil {
		return Turn{}, err
	}
	var created Turn
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		seq, err := nextSequence(conn, gameID)
		if err != nil {
			return err
		}
		now := s.now().UTC()
		if err := store.Exec(conn,
			`INSERT INTO turns (game_id, sequence, label, state, deadline_at, created_at)
			 VALUES (?1, ?2, ?3, 'draft', ?4, ?5)`,
			gameID, seq, label, nullableTime(in.DeadlineAt), now.Unix()); err != nil {
			return err
		}
		id := conn.LastInsertRowID()
		created = Turn{
			ID:         id,
			GameID:     gameID,
			Sequence:   seq,
			Label:      label,
			State:      StateDraft,
			DeadlineAt: in.DeadlineAt.UTC(),
			CreatedAt:  now,
		}
		if in.DeadlineAt.IsZero() {
			created.DeadlineAt = time.Time{}
		}
		return audit(conn, now, actorID, gameID, "turn.create", "turn", id, nil)
	})
	return created, err
}

// UpdateTurn updates the label and deadline of a draft or open turn.
func (s *Service) UpdateTurn(ctx context.Context, actorID, gameID, turnID int64, in TurnInput) error {
	label, err := normalizeLabel(in.Label)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		t, ok, err := findTurn(conn, gameID, turnID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if !t.Editable() {
			return ErrTurnNotEditable
		}
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE turns SET label = ?1, deadline_at = ?2 WHERE id = ?3 AND game_id = ?4`,
			label, nullableTime(in.DeadlineAt), turnID, gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "turn.update", "turn", turnID, nil)
	})
}

// OpenTurn transitions a draft turn to open. Only one turn per game may be open
// at a time.
func (s *Service) OpenTurn(ctx context.Context, actorID, gameID, turnID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		t, ok, err := findTurn(conn, gameID, turnID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if t.State != StateDraft {
			return ErrInvalidTransition
		}
		openID, err := openTurnID(conn, gameID)
		if err != nil {
			return err
		}
		if openID != 0 {
			return ErrTurnAlreadyOpen
		}
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE turns SET state = 'open', opened_at = ?1 WHERE id = ?2 AND game_id = ?3`,
			now.Unix(), turnID, gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "turn.open", "turn", turnID, nil)
	})
}

// LockTurn transitions an open turn to locked, freezing player orders and
// marking the authoritative set of orders present at lock.
func (s *Service) LockTurn(ctx context.Context, actorID, gameID, turnID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		t, ok, err := findTurn(conn, gameID, turnID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if t.State != StateOpen {
			return ErrInvalidTransition
		}
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE turns SET state = 'locked', locked_at = ?1 WHERE id = ?2 AND game_id = ?3`,
			now.Unix(), turnID, gameID); err != nil {
			return err
		}
		if err := store.Exec(conn,
			`UPDATE files
			    SET present_at_lock = CASE WHEN deleted_at IS NULL THEN 1 ELSE 0 END
			  WHERE turn_id = ?1 AND game_id = ?2 AND category = 'order'`,
			turnID, gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "turn.lock", "turn", turnID, nil)
	})
}

// ReopenTurn transitions a locked turn back to open and records the reason in
// the audit log. Fails with ErrTurnAlreadyOpen if another turn is already open.
func (s *Service) ReopenTurn(ctx context.Context, actorID, gameID, turnID int64, reason string) error {
	reason, err := normalizeReason(reason)
	if err != nil {
		return err
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		t, ok, err := findTurn(conn, gameID, turnID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if t.State != StateLocked {
			return ErrInvalidTransition
		}
		openID, err := openTurnID(conn, gameID)
		if err != nil {
			return err
		}
		if openID != 0 {
			return ErrTurnAlreadyOpen
		}
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE turns SET state = 'open', locked_at = NULL WHERE id = ?1 AND game_id = ?2`,
			turnID, gameID); err != nil {
			return err
		}
		if err := store.Exec(conn,
			`UPDATE files SET present_at_lock = 0
			  WHERE turn_id = ?1 AND game_id = ?2 AND category = 'order'`,
			turnID, gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "turn.reopen", "turn", turnID, map[string]string{"reason": reason})
	})
}

// PublishTurn atomically transitions a locked turn to published and releases
// all staged reports for the turn. If openNext is true, it also opens the next
// draft turn (or creates and opens the next sequential turn if no later draft
// exists) within the same transaction.
func (s *Service) PublishTurn(ctx context.Context, actorID, gameID, turnID int64, openNext bool) (PublishResult, error) {
	var res PublishResult
	err := s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		t, ok, err := findTurn(conn, gameID, turnID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if t.State != StateLocked {
			return ErrInvalidTransition
		}
		if openNext {
			openID, err := openTurnID(conn, gameID)
			if err != nil {
				return err
			}
			if openID != 0 {
				return ErrTurnAlreadyOpen
			}
		}

		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE turns SET state = 'published', published_at = ?1 WHERE id = ?2 AND game_id = ?3`,
			now.Unix(), turnID, gameID); err != nil {
			return err
		}
		if err := store.Exec(conn,
			`UPDATE files SET published_at = ?1
			  WHERE turn_id = ?2 AND game_id = ?3
			    AND category IN ('private_report', 'shared_report')
			    AND published_at IS NULL AND deleted_at IS NULL`,
			now.Unix(), turnID, gameID); err != nil {
			return err
		}
		if err := audit(conn, now, actorID, gameID, "turn.publish", "turn", turnID, nil); err != nil {
			return err
		}
		t.State = StatePublished
		t.PublishedAt = now
		res.PublishedTurn = t

		if !openNext {
			return nil
		}

		// Find the earliest draft turn after this one; if none exists, create one.
		var next Turn
		var foundDraft bool
		if err := store.Query(conn,
			turnSelect+` WHERE game_id = ?1 AND state = 'draft' AND sequence > ?2 ORDER BY sequence ASC LIMIT 1`,
			func(stmt *sqlite.Stmt) error {
				next = scanTurn(stmt)
				foundDraft = true
				return nil
			}, gameID, t.Sequence); err != nil {
			return err
		}
		if foundDraft {
			if err := store.Exec(conn,
				`UPDATE turns SET state = 'open', opened_at = ?1 WHERE id = ?2 AND game_id = ?3`,
				now.Unix(), next.ID, gameID); err != nil {
				return err
			}
			if err := audit(conn, now, actorID, gameID, "turn.open", "turn", next.ID, nil); err != nil {
				return err
			}
			next.State = StateOpen
			next.OpenedAt = now
			res.OpenedTurn = &next
			return nil
		}

		seq, err := nextSequence(conn, gameID)
		if err != nil {
			return err
		}
		label := strconv.FormatInt(seq, 10)
		if err := store.Exec(conn,
			`INSERT INTO turns (game_id, sequence, label, state, created_at, opened_at)
			 VALUES (?1, ?2, ?3, 'open', ?4, ?4)`,
			gameID, seq, label, now.Unix()); err != nil {
			return err
		}
		newID := conn.LastInsertRowID()
		if err := audit(conn, now, actorID, gameID, "turn.create", "turn", newID, nil); err != nil {
			return err
		}
		if err := audit(conn, now, actorID, gameID, "turn.open", "turn", newID, nil); err != nil {
			return err
		}
		created := Turn{
			ID:        newID,
			GameID:    gameID,
			Sequence:  seq,
			Label:     label,
			State:     StateOpen,
			CreatedAt: now,
			OpenedAt:  now,
		}
		res.OpenedTurn = &created
		return nil
	})
	return res, err
}

// ArchiveTurn transitions a published turn to archived (read-only history).
func (s *Service) ArchiveTurn(ctx context.Context, actorID, gameID, turnID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		t, ok, err := findTurn(conn, gameID, turnID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if t.State != StatePublished {
			return ErrInvalidTransition
		}
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE turns SET state = 'archived', archived_at = ?1 WHERE id = ?2 AND game_id = ?3`,
			now.Unix(), turnID, gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "turn.archive", "turn", turnID, nil)
	})
}

// GameSettings returns a game's gamemaster-configurable settings.
func (s *Service) GameSettings(ctx context.Context, actorID, gameID int64) (Game, error) {
	var g Game
	err := s.db.Do(ctx, func(conn *sqlite.Conn) (err error) {
		g, err = requireGM(conn, gameID, actorID)
		return err
	})
	return g, err
}

// UpdateGameSettings updates gamemaster-configurable turn settings for gameID
// (currently whether late orders are accepted after the deadline until lock).
func (s *Service) UpdateGameSettings(ctx context.Context, actorID, gameID int64, acceptLateOrders bool) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		g, err := requireGM(conn, gameID, actorID)
		if err != nil {
			return err
		}
		if !g.Active() {
			return ErrGameArchived
		}
		if g.AcceptLateOrders == acceptLateOrders {
			return nil
		}
		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE games SET accept_late_orders = ?1 WHERE id = ?2`,
			boolInt(acceptLateOrders), gameID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "game.settings.update", "game", gameID,
			map[string]bool{"accept_late_orders": acceptLateOrders})
	})
}

// PlayerCurrentTurn returns the current non-draft turn for a game (open, else
// latest locked, else latest published, else latest archived), or nil if none
// exists. Draft turns are never returned.
func (s *Service) PlayerCurrentTurn(ctx context.Context, gameID int64) (*Turn, error) {
	var t *Turn
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn,
			turnSelect+`
			 WHERE game_id = ?1 AND state <> 'draft'
			 ORDER BY CASE state
			            WHEN 'open' THEN 0
			            WHEN 'locked' THEN 1
			            WHEN 'published' THEN 2
			            ELSE 3
			          END,
			          sequence DESC
			 LIMIT 1`,
			func(stmt *sqlite.Stmt) error {
				row := scanTurn(stmt)
				t = &row
				return nil
			}, gameID)
	})
	return t, err
}
