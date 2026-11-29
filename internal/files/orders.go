// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"context"
	"os"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

type uploadContext struct {
	gameActive       bool
	acceptLateOrders bool
	membershipID     int64
	retired          bool
	turnID           int64
	turnDeadline     time.Time
}

// checkUploadPermission verifies that actorID is an active player currently
// controlling positionID in an active game, and that an open turn is currently
// accepting orders.
func checkUploadPermission(conn *sqlite.Conn, now time.Time, actorID, gameID, positionID, expectedTurnID int64) (uploadContext, error) {
	var uc uploadContext
	err := store.Query(conn,
		`SELECT m.id, m.status, g.status, g.accept_late_orders
		   FROM memberships m
		   JOIN games g ON g.id = m.game_id
		  WHERE m.game_id = ?1 AND m.account_id = ?2 AND m.role = 'player'`,
		func(stmt *sqlite.Stmt) error {
			uc.membershipID = stmt.ColumnInt64(0)
			uc.retired = stmt.ColumnText(1) == "retired"
			uc.gameActive = stmt.ColumnText(2) == "active"
			uc.acceptLateOrders = stmt.ColumnBool(3)
			return nil
		}, gameID, actorID)
	if err != nil {
		return uploadContext{}, err
	}
	if uc.membershipID == 0 {
		return uploadContext{}, ErrForbidden
	}
	if uc.retired {
		return uploadContext{}, ErrPlayerRetired
	}
	if !uc.gameActive {
		return uploadContext{}, ErrGameArchived
	}

	var holdsPosition bool
	err = store.Query(conn,
		`SELECT 1
		   FROM position_assignments pa
		   JOIN positions p ON p.id = pa.position_id
		  WHERE pa.game_id = ?1 AND pa.position_id = ?2
		    AND pa.membership_id = ?3 AND pa.ended_at IS NULL
		    AND p.status = 'active'`,
		func(stmt *sqlite.Stmt) error { holdsPosition = true; return nil },
		gameID, positionID, uc.membershipID)
	if err != nil {
		return uploadContext{}, err
	}
	if !holdsPosition {
		return uploadContext{}, ErrPositionNotHeld
	}

	err = store.Query(conn,
		`SELECT id, coalesce(deadline_at, 0)
		   FROM turns
		  WHERE game_id = ?1 AND state = 'open'`,
		func(stmt *sqlite.Stmt) error {
			uc.turnID = stmt.ColumnInt64(0)
			uc.turnDeadline = unix(stmt.ColumnInt64(1))
			return nil
		}, gameID)
	if err != nil {
		return uploadContext{}, err
	}
	if uc.turnID == 0 {
		return uploadContext{}, ErrNoOpenTurn
	}
	if expectedTurnID > 0 && uc.turnID != expectedTurnID {
		return uploadContext{}, ErrTurnNotAccepting
	}
	if !uc.turnDeadline.IsZero() && now.After(uc.turnDeadline) && !uc.acceptLateOrders {
		return uploadContext{}, ErrDeadlinePassed
	}
	return uc, nil
}

// UploadOrders uploads one or more order files for positionID into the game's
// currently open turn. Uploading a file with the same filename (case-insensitive)
// as an active order replaces it: the previous row is soft-deleted and retained
// on disk, and the new row increments version and records replaces_file_id.
//
// If expectedTurnID > 0, the open turn must match expectedTurnID so an upload
// submitted just as a turn locks cannot land in a later turn.
func (s *Service) UploadOrders(ctx context.Context, actorID, gameID, positionID, expectedTurnID int64, uploads []UploadInput) (UploadResult, error) {
	if len(uploads) == 0 {
		return UploadResult{}, ErrNoFiles
	}
	if len(uploads) > s.maxFilesPerUpload {
		return UploadResult{}, ErrTooManyFiles
	}

	cleanNames := make([]string, len(uploads))
	seen := make(map[string]struct{}, len(uploads))
	for i, u := range uploads {
		name, err := sanitizeFilename(u.Filename)
		if err != nil {
			return UploadResult{}, err
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			return UploadResult{}, ErrDuplicateFilename
		}
		seen[key] = struct{}{}
		cleanNames[i] = name
	}

	// Fast pre-check before touching disk so unauthorized, closed, or over-quota
	// uploads do not write temporary files.
	maxFileBytes := s.maxFileBytes
	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		if _, err := checkUploadPermission(conn, s.now().UTC(), actorID, gameID, positionID, expectedTurnID); err != nil {
			return err
		}
		if err := checkGameQuota(conn, gameID, 0); err != nil {
			return err
		}
		maxFileBytes = s.effectiveMaxFileBytesConn(conn)
		return nil
	}); err != nil {
		return UploadResult{}, err
	}

	// Stream blobs to disk under generated keys. If any upload fails, clean up
	// all blobs written so far; the database has not been touched.
	written := make([]BlobMeta, 0, len(uploads))
	removeWritten := func() {
		for _, m := range written {
			_ = s.blobs.Remove(m.StorageKey)
		}
	}
	var incomingBytes int64
	for _, u := range uploads {
		meta, err := s.blobs.Put(u.Reader, maxFileBytes)
		if err != nil {
			removeWritten()
			return UploadResult{}, err
		}
		incomingBytes += meta.SizeBytes
		written = append(written, meta)
	}

	var res UploadResult
	err := s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		now := s.now().UTC()
		uc, err := checkUploadPermission(conn, now, actorID, gameID, positionID, expectedTurnID)
		if err != nil {
			return err
		}
		if err := checkGameQuota(conn, gameID, incomingBytes); err != nil {
			return err
		}
		res.TurnID = uc.turnID

		// Load existing active orders for this position & turn to check limits
		// and detect replacements.
		activeByName := make(map[string]int64)
		if err := store.Query(conn,
			`SELECT id, original_name
			   FROM files
			  WHERE game_id = ?1 AND turn_id = ?2 AND position_id = ?3
			    AND category = 'order' AND deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				activeByName[strings.ToLower(stmt.ColumnText(1))] = stmt.ColumnInt64(0)
				return nil
			}, gameID, uc.turnID, positionID); err != nil {
			return err
		}

		netAdded := 0
		for _, name := range cleanNames {
			if _, exists := activeByName[strings.ToLower(name)]; !exists {
				netAdded++
			}
		}
		if len(activeByName)+netAdded > s.maxActiveOrders {
			return ErrTooManyActiveOrders
		}

		for i, name := range cleanNames {
			meta := written[i]
			lowerName := strings.ToLower(name)
			activeID := activeByName[lowerName]

			var maxVersion int64
			if err := store.Query(conn,
				`SELECT coalesce(max(version), 0)
				   FROM files
				  WHERE game_id = ?1 AND turn_id = ?2 AND position_id = ?3
				    AND category = 'order' AND lower(original_name) = ?4`,
				func(stmt *sqlite.Stmt) error {
					maxVersion = stmt.ColumnInt64(0)
					return nil
				}, gameID, uc.turnID, positionID, lowerName); err != nil {
				return err
			}
			version := maxVersion + 1

			if activeID != 0 {
				if err := store.Exec(conn,
					`UPDATE files SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`,
					now.Unix(), activeID); err != nil {
					return err
				}
			}

			if err := store.Exec(conn,
				`INSERT INTO files (
					game_id, turn_id, position_id, category, uploaded_by,
					storage_key, original_name, content_type, size_bytes, sha256,
					version, replaces_file_id, created_at
				) VALUES (?1, ?2, ?3, 'order', ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)`,
				gameID, uc.turnID, positionID, actorID,
				meta.StorageKey, name, meta.ContentType, meta.SizeBytes, meta.SHA256,
				version, nullableID(activeID), now.Unix()); err != nil {
				return err
			}
			fileID := conn.LastInsertRowID()

			action := "order.upload"
			detail := map[string]any{
				"turn_id":     uc.turnID,
				"position_id": positionID,
				"filename":    name,
				"sha256":      meta.SHA256,
				"version":     version,
			}
			if activeID != 0 {
				action = "order.replace"
				detail["replaces_file_id"] = activeID
				res.ReplacedCount++
			} else {
				res.AddedCount++
			}
			if err := audit(conn, now, actorID, gameID, action, "file", fileID, detail); err != nil {
				return err
			}

			res.Uploaded = append(res.Uploaded, OrderFile{
				ID:             fileID,
				GameID:         gameID,
				TurnID:         uc.turnID,
				PositionID:     positionID,
				OriginalName:   name,
				ContentType:    meta.ContentType,
				SizeBytes:      meta.SizeBytes,
				SHA256:         meta.SHA256,
				Version:        version,
				ReplacesFileID: activeID,
				UploadedBy:     actorID,
				CreatedAt:      now,
			})
		}
		return nil
	})
	if err != nil {
		removeWritten()
		return UploadResult{}, err
	}
	return res, nil
}

// PlayerOrdersForTurn returns active order files for turnID grouped by
// position_id, restricted to positions currently controlled by actorID in
// gameID. Draft turns never return files.
func (s *Service) PlayerOrdersForTurn(ctx context.Context, actorID, gameID, turnID int64) (map[int64][]OrderFile, error) {
	result := make(map[int64][]OrderFile)
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var membershipID int64
		var retired bool
		if err := store.Query(conn,
			`SELECT id, status FROM memberships
			  WHERE game_id = ?1 AND account_id = ?2 AND role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				retired = stmt.ColumnText(1) == "retired"
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}
		if retired || turnID <= 0 {
			return nil
		}

		return store.Query(conn,
			`SELECT f.id, f.game_id, f.turn_id, f.position_id, f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0)
			   FROM files f
			   JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			   JOIN position_assignments pa ON pa.position_id = f.position_id
			                               AND pa.game_id = f.game_id
			                               AND pa.membership_id = ?1
			                               AND pa.ended_at IS NULL
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.game_id = ?2 AND f.turn_id = ?3
			    AND t.state <> 'draft'
			    AND f.category = 'order'
			    AND f.deleted_at IS NULL
			    AND f.hidden_at IS NULL
			  ORDER BY f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				f := scanOrderFile(stmt)
				result[f.PositionID] = append(result[f.PositionID], f)
				return nil
			}, membershipID, gameID, turnID)
	})
	return result, err
}

// PlayerHistoricalOrders returns read-only historical orders for positions
// actorID controlled when those orders were submitted, for retired player views.
func (s *Service) PlayerHistoricalOrders(ctx context.Context, actorID, gameID int64) ([]HistoricalOrder, error) {
	var list []HistoricalOrder
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var membershipID int64
		if err := store.Query(conn,
			`SELECT id FROM memberships
			  WHERE game_id = ?1 AND account_id = ?2 AND role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}

		return store.Query(conn,
			`SELECT DISTINCT f.id, f.game_id, f.turn_id, f.position_id, f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0),
			        t.label, t.sequence, t.state, p.identifier, coalesce(p.display_name, '')
			   FROM files f
			   JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			   JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
			   JOIN position_assignments pa ON pa.position_id = f.position_id
			                               AND pa.game_id = f.game_id
			                               AND pa.membership_id = ?1
			                               AND pa.assigned_at <= f.created_at
			                               AND (pa.ended_at IS NULL OR f.created_at < pa.ended_at OR (f.created_at = pa.ended_at AND f.uploaded_by = ?3))
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.game_id = ?2
			    AND t.state <> 'draft'
			    AND f.category = 'order'
			    AND f.deleted_at IS NULL
			    AND f.hidden_at IS NULL
			  ORDER BY t.sequence DESC, p.identifier COLLATE NOCASE ASC, f.original_name COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				f := scanOrderFile(stmt)
				posLabel := stmt.ColumnText(18)
				if dn := stmt.ColumnText(19); dn != "" {
					posLabel += " — " + dn
				}
				list = append(list, HistoricalOrder{
					TurnID:        f.TurnID,
					TurnLabel:     stmt.ColumnText(15),
					TurnSequence:  stmt.ColumnInt64(16),
					TurnState:     stmt.ColumnText(17),
					PositionLabel: posLabel,
					File:          f,
				})
				return nil
			}, membershipID, gameID, actorID)
	})
	return list, err
}

// PlayerOrderForDelete verifies that actorID may delete fileID in gameID and
// returns metadata for the deletion confirmation page.
func (s *Service) PlayerOrderForDelete(ctx context.Context, actorID, gameID, fileID int64) (DeleteOrderView, error) {
	var v DeleteOrderView
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		now := s.now().UTC()
		var membershipID int64
		var retired, gameActive, acceptLate bool
		var gameName string
		if err := store.Query(conn,
			`SELECT m.id, m.status, g.name, g.status, g.accept_late_orders
			   FROM memberships m
			   JOIN games g ON g.id = m.game_id
			  WHERE m.game_id = ?1 AND m.account_id = ?2 AND m.role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				retired = stmt.ColumnText(1) == "retired"
				gameName = stmt.ColumnText(2)
				gameActive = stmt.ColumnText(3) == "active"
				acceptLate = stmt.ColumnBool(4)
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}
		if retired {
			return ErrPlayerRetired
		}

		var f OrderFile
		var turnState, turnLabel, posIdent, posName string
		var deadline time.Time
		var found bool
		if err := store.Query(conn,
			`SELECT f.id, f.game_id, f.turn_id, f.position_id, f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0),
			        t.state, t.label, coalesce(t.deadline_at, 0),
			        p.identifier, coalesce(p.display_name, '')
			   FROM files f
			   JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			   JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.id = ?1 AND f.game_id = ?2
			    AND f.category = 'order' AND f.deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				f = scanOrderFile(stmt)
				turnState = stmt.ColumnText(15)
				turnLabel = stmt.ColumnText(16)
				deadline = unix(stmt.ColumnInt64(17))
				posIdent = stmt.ColumnText(18)
				posName = stmt.ColumnText(19)
				found = true
				return nil
			}, fileID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		var holds bool
		if err := store.Query(conn,
			`SELECT 1 FROM position_assignments pa
			   JOIN positions p ON p.id = pa.position_id
			  WHERE pa.game_id = ?1 AND pa.position_id = ?2
			    AND pa.membership_id = ?3 AND pa.ended_at IS NULL
			    AND p.status = 'active'`,
			func(stmt *sqlite.Stmt) error { holds = true; return nil },
			gameID, f.PositionID, membershipID); err != nil {
			return err
		}
		if !holds {
			return ErrForbidden
		}
		if !gameActive {
			return ErrGameArchived
		}
		if turnState != "open" || (!deadline.IsZero() && now.After(deadline) && !acceptLate) {
			return ErrOrderImmutable
		}

		var count int64
		if err := store.Query(conn,
			`SELECT count(*) FROM files
			  WHERE game_id = ?1 AND turn_id = ?2 AND position_id = ?3
			    AND category = 'order' AND deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error { count = stmt.ColumnInt64(0); return nil },
			gameID, f.TurnID, f.PositionID); err != nil {
			return err
		}

		posLabel := posIdent
		if posName != "" {
			posLabel += " — " + posName
		}
		v = DeleteOrderView{
			GameID:        gameID,
			GameName:      gameName,
			TurnID:        f.TurnID,
			TurnLabel:     turnLabel,
			PositionLabel: posLabel,
			File:          f,
			IsLastFile:    count <= 1,
		}
		return nil
	})
	return v, err
}

// DeleteOrder soft-deletes an active order file while its turn is open and
// accepting orders. The stored blob on disk is retained for audit history.
func (s *Service) DeleteOrder(ctx context.Context, actorID, gameID, fileID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		now := s.now().UTC()
		var membershipID int64
		var retired, gameActive, acceptLate bool
		if err := store.Query(conn,
			`SELECT m.id, m.status, g.status, g.accept_late_orders
			   FROM memberships m
			   JOIN games g ON g.id = m.game_id
			  WHERE m.game_id = ?1 AND m.account_id = ?2 AND m.role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				retired = stmt.ColumnText(1) == "retired"
				gameActive = stmt.ColumnText(2) == "active"
				acceptLate = stmt.ColumnBool(3)
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}
		if retired {
			return ErrPlayerRetired
		}

		var turnID, positionID int64
		var origName, turnState string
		var deadline time.Time
		var found bool
		if err := store.Query(conn,
			`SELECT f.turn_id, f.position_id, f.original_name, t.state, coalesce(t.deadline_at, 0)
			   FROM files f
			   JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			  WHERE f.id = ?1 AND f.game_id = ?2
			    AND f.category = 'order' AND f.deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				turnID = stmt.ColumnInt64(0)
				positionID = stmt.ColumnInt64(1)
				origName = stmt.ColumnText(2)
				turnState = stmt.ColumnText(3)
				deadline = unix(stmt.ColumnInt64(4))
				found = true
				return nil
			}, fileID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		var holds bool
		if err := store.Query(conn,
			`SELECT 1 FROM position_assignments pa
			   JOIN positions p ON p.id = pa.position_id
			  WHERE pa.game_id = ?1 AND pa.position_id = ?2
			    AND pa.membership_id = ?3 AND pa.ended_at IS NULL
			    AND p.status = 'active'`,
			func(stmt *sqlite.Stmt) error { holds = true; return nil },
			gameID, positionID, membershipID); err != nil {
			return err
		}
		if !holds {
			return ErrForbidden
		}
		if !gameActive {
			return ErrGameArchived
		}
		if turnState != "open" || (!deadline.IsZero() && now.After(deadline) && !acceptLate) {
			return ErrOrderImmutable
		}

		if err := store.Exec(conn,
			`UPDATE files SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`,
			now.Unix(), fileID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "order.delete", "file", fileID, map[string]any{
			"turn_id":     turnID,
			"position_id": positionID,
			"filename":    origName,
		})
	})
}

// OpenPlayerOrder authorizes actorID to download order fileID in gameID and
// opens its blob from disk. Access is granted if actorID is a player in gameID
// who currently controls the file's position (active player) OR who controlled
// the position when the file was created (historical read-only access).
func (s *Service) OpenPlayerOrder(ctx context.Context, actorID, gameID, fileID int64) (DownloadFile, *os.File, error) {
	var dl DownloadFile
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var membershipID int64
		var retired bool
		if err := store.Query(conn,
			`SELECT id, status FROM memberships
			  WHERE game_id = ?1 AND account_id = ?2 AND role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				retired = stmt.ColumnText(1) == "retired"
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}

		var storageKey, turnState string
		var found bool
		if err := store.Query(conn,
			`SELECT f.id, f.game_id, f.turn_id, f.position_id, f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0),
			        f.storage_key, t.state
			   FROM files f
			   JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.id = ?1 AND f.game_id = ?2
			    AND f.category = 'order'
			    AND f.deleted_at IS NULL
			    AND f.hidden_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				dl.File = scanOrderFile(stmt)
				storageKey = stmt.ColumnText(15)
				turnState = stmt.ColumnText(16)
				found = true
				return nil
			}, fileID, gameID); err != nil {
			return err
		}
		if !found || turnState == "draft" {
			return ErrNotFound
		}

		var authorized bool
		if !retired {
			if err := store.Query(conn,
				`SELECT 1 FROM position_assignments
				  WHERE game_id = ?1 AND position_id = ?2
				    AND membership_id = ?3 AND ended_at IS NULL`,
				func(stmt *sqlite.Stmt) error { authorized = true; return nil },
				gameID, dl.File.PositionID, membershipID); err != nil {
				return err
			}
		}
		if !authorized {
			endCond := `ended_at IS NULL OR ?4 < ended_at`
			if dl.File.UploadedBy == actorID {
				endCond = `ended_at IS NULL OR ?4 <= ended_at`
			}
			if err := store.Query(conn,
				`SELECT 1 FROM position_assignments
				  WHERE game_id = ?1 AND position_id = ?2
				    AND membership_id = ?3
				    AND assigned_at <= ?4
				    AND (`+endCond+`)`,
				func(stmt *sqlite.Stmt) error { authorized = true; return nil },
				gameID, dl.File.PositionID, membershipID, dl.File.CreatedAt.Unix()); err != nil {
				return err
			}
		}
		if !authorized {
			return ErrForbidden
		}

		dl.StorageKey = storageKey
		dl.SafeContentType = SafeContentType(dl.File.ContentType)
		return nil
	})
	if err != nil {
		return DownloadFile{}, nil, err
	}
	f, err := s.blobs.Open(dl.StorageKey)
	if err != nil {
		return DownloadFile{}, nil, err
	}
	return dl, f, nil
}

// GMPositionSubmission returns the gamemaster view of one position's order
// files for a turn, including both current files and replaced/deleted versions.
func (s *Service) GMPositionSubmission(ctx context.Context, actorID, gameID, turnID, posID int64) (GMSubmissionView, error) {
	var v GMSubmissionView
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var ok bool
		if err := store.Query(conn,
			`SELECT g.id, g.name, g.status = 'active'
			   FROM memberships m
			   JOIN games g ON g.id = m.game_id
			  WHERE m.game_id = ?1 AND m.account_id = ?2
			    AND m.role = 'gamemaster' AND m.status = 'active'`,
			func(stmt *sqlite.Stmt) error {
				v.GameID = stmt.ColumnInt64(0)
				v.GameName = stmt.ColumnText(1)
				v.GameActive = stmt.ColumnBool(2)
				ok = true
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if !ok {
			return ErrForbidden
		}

		var turnFound bool
		if err := store.Query(conn,
			`SELECT id, label, sequence, state FROM turns WHERE id = ?1 AND game_id = ?2`,
			func(stmt *sqlite.Stmt) error {
				v.TurnID = stmt.ColumnInt64(0)
				v.TurnLabel = stmt.ColumnText(1)
				v.TurnSequence = stmt.ColumnInt64(2)
				v.TurnState = stmt.ColumnText(3)
				turnFound = true
				return nil
			}, turnID, gameID); err != nil {
			return err
		}
		if !turnFound {
			return ErrNotFound
		}

		var posFound bool
		if err := store.Query(conn,
			`SELECT p.id, p.identifier, coalesce(p.display_name, ''),
			        coalesce(a.display_name, ''), coalesce(a.email, '')
			   FROM positions p
			   LEFT JOIN position_assignments pa ON pa.position_id = p.id AND pa.ended_at IS NULL
			   LEFT JOIN memberships m ON m.id = pa.membership_id
			   LEFT JOIN accounts a ON a.id = m.account_id
			  WHERE p.id = ?1 AND p.game_id = ?2`,
			func(stmt *sqlite.Stmt) error {
				v.PositionID = stmt.ColumnInt64(0)
				v.PositionIdentifier = stmt.ColumnText(1)
				v.PositionDisplayName = stmt.ColumnText(2)
				v.HolderName = stmt.ColumnText(3)
				v.HolderEmail = stmt.ColumnText(4)
				posFound = true
				return nil
			}, posID, gameID); err != nil {
			return err
		}
		if !posFound {
			return ErrNotFound
		}

		return store.Query(conn,
			`SELECT f.id, f.game_id, f.turn_id, f.position_id, f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0),
			        coalesce(f.purged_at, 0)
			   FROM files f
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.game_id = ?1 AND f.turn_id = ?2 AND f.position_id = ?3
			    AND f.category = 'order'
			  ORDER BY f.deleted_at IS NOT NULL, f.original_name COLLATE NOCASE ASC, f.created_at DESC, f.id DESC`,
			func(stmt *sqlite.Stmt) error {
				f := scanOrderFile(stmt)
				f.PurgedAt = unix(stmt.ColumnInt64(15))
				if f.Deleted() {
					v.Previous = append(v.Previous, f)
				} else {
					v.Current = append(v.Current, f)
				}
				return nil
			}, gameID, turnID, posID)
	})
	return v, err
}

// OpenGMFile authorizes an active gamemaster of gameID to download any file
// belonging to gameID (including replaced/soft-deleted order versions for
// auditability).
func (s *Service) OpenGMFile(ctx context.Context, actorID, gameID, fileID int64) (DownloadFile, *os.File, error) {
	var dl DownloadFile
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var isGM bool
		if err := store.Query(conn,
			`SELECT 1 FROM memberships
			  WHERE game_id = ?1 AND account_id = ?2
			    AND role = 'gamemaster' AND status = 'active'`,
			func(stmt *sqlite.Stmt) error { isGM = true; return nil },
			gameID, actorID); err != nil {
			return err
		}
		if !isGM {
			return ErrForbidden
		}

		var storageKey string
		var purgedAt int64
		var found bool
		if err := store.Query(conn,
			`SELECT f.id, f.game_id, coalesce(f.turn_id, 0), coalesce(f.position_id, 0),
			        f.original_name, f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0),
			        f.storage_key, coalesce(f.purged_at, 0)
			   FROM files f
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.id = ?1 AND f.game_id = ?2`,
			func(stmt *sqlite.Stmt) error {
				dl.File = scanOrderFile(stmt)
				storageKey = stmt.ColumnText(15)
				purgedAt = stmt.ColumnInt64(16)
				found = true
				return nil
			}, fileID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if purgedAt != 0 {
			return ErrFilePurged
		}
		dl.StorageKey = storageKey
		dl.SafeContentType = SafeContentType(dl.File.ContentType)
		return nil
	})
	if err != nil {
		return DownloadFile{}, nil, err
	}
	f, err := s.blobs.Open(dl.StorageKey)
	if err != nil {
		return DownloadFile{}, nil, err
	}
	return dl, f, nil
}

func scanOrderFile(stmt *sqlite.Stmt) OrderFile {
	return OrderFile{
		ID:             stmt.ColumnInt64(0),
		GameID:         stmt.ColumnInt64(1),
		TurnID:         stmt.ColumnInt64(2),
		PositionID:     stmt.ColumnInt64(3),
		OriginalName:   stmt.ColumnText(4),
		ContentType:    stmt.ColumnText(5),
		SizeBytes:      stmt.ColumnInt64(6),
		SHA256:         stmt.ColumnText(7),
		Version:        stmt.ColumnInt64(8),
		ReplacesFileID: stmt.ColumnInt64(9),
		UploadedBy:     stmt.ColumnInt64(10),
		UploadedByName: stmt.ColumnText(11),
		CreatedAt:      unix(stmt.ColumnInt64(12)),
		PresentAtLock:  stmt.ColumnBool(13),
		DeletedAt:      unix(stmt.ColumnInt64(14)),
	}
}
