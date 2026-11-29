// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// HistoryTurnSummary summarizes one historical (published or archived) turn
// for a player's turn history table.
type HistoryTurnSummary struct {
	TurnID      int64
	Sequence    int64
	Label       string
	State       string
	PublishedAt time.Time
	OrderCount  int
	ReportCount int
}

// PlayerHistoryView holds a player's historical turns list for a game.
type PlayerHistoryView struct {
	GameID     int64
	GameSlug   string
	GameName   string
	GameActive bool
	Retired    bool
	Turns      []HistoryTurnSummary
}

// HistoryOrderFile is an order file shown on a player's historical turn page.
type HistoryOrderFile struct {
	OrderFile
	PositionIdentifier  string
	PositionDisplayName string
	CanHide             bool // true if active player currently holds the position
}

// PositionLabel returns "identifier — display name" or "identifier".
func (f HistoryOrderFile) PositionLabel() string {
	if f.PositionDisplayName != "" {
		return f.PositionIdentifier + " — " + f.PositionDisplayName
	}
	return f.PositionIdentifier
}

// HistoryReportFile is a report shown on a player's historical turn page.
type HistoryReportFile struct {
	ReportFile
	CanHide bool // true for private reports whose position the active player currently holds
}

// PlayerHistoryTurnView holds a player's files for one historical turn.
type PlayerHistoryTurnView struct {
	GameID       int64
	GameSlug     string
	GameName     string
	GameActive   bool
	Retired      bool
	TurnID       int64
	TurnSequence int64
	TurnLabel    string
	TurnState    string
	PublishedAt  time.Time
	Orders       []HistoryOrderFile
	Reports      []HistoryReportFile
	HiddenCount  int
}

// ArchiveManifest is written as manifest.json inside single-turn and complete
// game history ZIP archives. It uses game-specific position identifiers only,
// never account IDs or email addresses.
type ArchiveManifest struct {
	Game       string                `json:"game"`
	GameName   string                `json:"game_name"`
	Scope      string                `json:"scope"` // "player" or "gamemaster"
	ExportedAt string                `json:"exported_at"`
	Resources  []ArchiveManifestFile `json:"resources,omitempty"`
	GMWorking  []ArchiveManifestFile `json:"gm_working,omitempty"`
	Turns      []ArchiveManifestTurn `json:"turns,omitempty"`
}

// ArchiveManifestTurn is one turn inside ArchiveManifest.
type ArchiveManifestTurn struct {
	Sequence    int64                 `json:"sequence"`
	Label       string                `json:"label"`
	State       string                `json:"state"`
	PublishedAt string                `json:"published_at,omitempty"`
	Orders      []ArchiveManifestFile `json:"orders,omitempty"`
	Reports     []ArchiveManifestFile `json:"reports,omitempty"`
	Shared      []ArchiveManifestFile `json:"shared,omitempty"`
}

// ArchiveManifestFile is one file entry inside ArchiveManifest.
type ArchiveManifestFile struct {
	Path        string `json:"path"`
	Position    string `json:"position,omitempty"`
	Filename    string `json:"filename"`
	Version     int64  `json:"version,omitempty"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	CreatedAt   string `json:"created_at"`
	PublishedAt string `json:"published_at,omitempty"`
}

type playerMembershipInfo struct {
	accountID    int64
	membershipID int64
	retired      bool
	retiredAt    int64
	gameSlug     string
	gameName     string
	gameActive   bool
}

func requirePlayerGame(conn *sqlite.Conn, actorID, gameID int64) (playerMembershipInfo, error) {
	pm := playerMembershipInfo{accountID: actorID}
	err := store.Query(conn,
		`SELECT m.id, m.status, coalesce(m.retired_at, 0), g.slug, g.name, g.status = 'active'
		   FROM memberships m
		   JOIN games g ON g.id = m.game_id
		  WHERE m.game_id = ?1 AND m.account_id = ?2 AND m.role = 'player'`,
		func(stmt *sqlite.Stmt) error {
			pm.membershipID = stmt.ColumnInt64(0)
			pm.retired = stmt.ColumnText(1) == "retired"
			pm.retiredAt = stmt.ColumnInt64(2)
			pm.gameSlug = stmt.ColumnText(3)
			pm.gameName = stmt.ColumnText(4)
			pm.gameActive = stmt.ColumnBool(5)
			return nil
		}, gameID, actorID)
	if err != nil {
		return playerMembershipInfo{}, err
	}
	if pm.membershipID == 0 {
		return playerMembershipInfo{}, ErrForbidden
	}
	return pm, nil
}

// loadPlayerCurrentPositions returns the set of position IDs currently held by
// membershipID (empty if retired).
func loadPlayerCurrentPositions(conn *sqlite.Conn, gameID, membershipID int64, retired bool) (map[int64]bool, error) {
	held := make(map[int64]bool)
	if retired {
		return held, nil
	}
	err := store.Query(conn,
		`SELECT position_id FROM position_assignments
		  WHERE game_id = ?1 AND membership_id = ?2 AND ended_at IS NULL`,
		func(stmt *sqlite.Stmt) error {
			held[stmt.ColumnInt64(0)] = true
			return nil
		}, gameID, membershipID)
	return held, err
}

// PlayerHistory returns the list of historical (published/archived) turns
// accessible to actorID in gameID, with visible order and report counts.
func (s *Service) PlayerHistory(ctx context.Context, actorID, gameID int64) (PlayerHistoryView, error) {
	v := PlayerHistoryView{GameID: gameID}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		pm, err := requirePlayerGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		v.GameSlug = pm.gameSlug
		v.GameName = pm.gameName
		v.GameActive = pm.gameActive
		v.Retired = pm.retired

		// Active players see all published/archived turns. Retired players see
		// only turns published on or before retirement (or turns where they
		// hold historical orders/reports from their tenure).
		var retiredFlag int
		if pm.retired {
			retiredFlag = 1
		}
		return store.Query(conn,
			`SELECT t.id, t.sequence, t.label, t.state, coalesce(t.published_at, 0),
			        (SELECT count(DISTINCT f.id)
			           FROM files f
			           JOIN position_assignments pa ON pa.position_id = f.position_id
			                                       AND pa.game_id = f.game_id
			                                       AND pa.membership_id = ?2
			          WHERE f.game_id = t.game_id AND f.turn_id = t.id
			            AND f.category = 'order'
			            AND f.deleted_at IS NULL AND f.hidden_at IS NULL
			            AND ((?3 = 0 AND pa.ended_at IS NULL)
			                 OR (pa.assigned_at <= f.created_at AND (pa.ended_at IS NULL OR f.created_at < pa.ended_at OR (f.created_at = pa.ended_at AND f.uploaded_by = ?5))))),
			        (SELECT count(DISTINCT f.id)
			           FROM files f
			          WHERE f.game_id = t.game_id AND f.turn_id = t.id
			            AND f.category IN ('private_report', 'shared_report')
			            AND f.published_at IS NOT NULL
			            AND f.deleted_at IS NULL AND f.hidden_at IS NULL
			            AND (
			                (f.category = 'shared_report' AND (?3 = 0 OR ?4 = 0 OR coalesce(t.published_at, f.published_at) <= ?4))
			                OR (f.category = 'private_report' AND EXISTS (
			                    SELECT 1 FROM position_assignments pa
			                     WHERE pa.game_id = f.game_id
			                       AND pa.position_id = f.position_id
			                       AND pa.membership_id = ?2
			                       AND ((?3 = 0 AND pa.ended_at IS NULL)
			                            OR (pa.assigned_at <= coalesce(t.published_at, f.published_at) AND (pa.ended_at IS NULL OR coalesce(t.published_at, f.published_at) <= pa.ended_at)))
			                ))
			            ))
			   FROM turns t
			  WHERE t.game_id = ?1
			    AND t.state IN ('published', 'archived')
			    AND (?3 = 0 OR ?4 = 0 OR coalesce(t.published_at, 0) <= ?4)
			  ORDER BY t.sequence DESC`,
			func(stmt *sqlite.Stmt) error {
				v.Turns = append(v.Turns, HistoryTurnSummary{
					TurnID:      stmt.ColumnInt64(0),
					Sequence:    stmt.ColumnInt64(1),
					Label:       stmt.ColumnText(2),
					State:       stmt.ColumnText(3),
					PublishedAt: unix(stmt.ColumnInt64(4)),
					OrderCount:  int(stmt.ColumnInt64(5)),
					ReportCount: int(stmt.ColumnInt64(6)),
				})
				return nil
			}, gameID, pm.membershipID, retiredFlag, pm.retiredAt, pm.accountID)
	})
	return v, err
}

// PlayerHistoryTurn returns one historical (published/archived) turn's orders
// and published reports accessible to actorID in gameID.
func (s *Service) PlayerHistoryTurn(ctx context.Context, actorID, gameID, turnID int64) (PlayerHistoryTurnView, error) {
	v := PlayerHistoryTurnView{GameID: gameID}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		pm, err := requirePlayerGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		v.GameSlug = pm.gameSlug
		v.GameName = pm.gameName
		v.GameActive = pm.gameActive
		v.Retired = pm.retired

		var turnFound bool
		var pubUnix int64
		if err := store.Query(conn,
			`SELECT id, sequence, label, state, coalesce(published_at, 0)
			   FROM turns
			  WHERE id = ?1 AND game_id = ?2 AND state IN ('published', 'archived')`,
			func(stmt *sqlite.Stmt) error {
				v.TurnID = stmt.ColumnInt64(0)
				v.TurnSequence = stmt.ColumnInt64(1)
				v.TurnLabel = stmt.ColumnText(2)
				v.TurnState = stmt.ColumnText(3)
				pubUnix = stmt.ColumnInt64(4)
				v.PublishedAt = unix(pubUnix)
				turnFound = true
				return nil
			}, turnID, gameID); err != nil {
			return err
		}
		if !turnFound {
			return ErrNotFound
		}
		if pm.retired && pm.retiredAt > 0 && pubUnix > pm.retiredAt {
			return ErrForbidden
		}

		held, err := loadPlayerCurrentPositions(conn, gameID, pm.membershipID, pm.retired)
		if err != nil {
			return err
		}
		retiredFlag := 0
		if pm.retired {
			retiredFlag = 1
		}

		if err := store.Query(conn,
			`SELECT DISTINCT f.id, f.game_id, f.turn_id, f.position_id, f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0),
			        p.identifier, coalesce(p.display_name, '')
			   FROM files f
			   JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
			   JOIN position_assignments pa ON pa.position_id = f.position_id
			                               AND pa.game_id = f.game_id
			                               AND pa.membership_id = ?1
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.game_id = ?2 AND f.turn_id = ?3
			    AND f.category = 'order'
			    AND f.deleted_at IS NULL AND f.hidden_at IS NULL
			    AND ((?4 = 0 AND pa.ended_at IS NULL)
			         OR (pa.assigned_at <= f.created_at AND (pa.ended_at IS NULL OR f.created_at < pa.ended_at OR (f.created_at = pa.ended_at AND f.uploaded_by = ?5))))
			  ORDER BY p.identifier COLLATE NOCASE ASC, f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				of := scanOrderFile(stmt)
				v.Orders = append(v.Orders, HistoryOrderFile{
					OrderFile:           of,
					PositionIdentifier:  stmt.ColumnText(15),
					PositionDisplayName: stmt.ColumnText(16),
					CanHide:             held[of.PositionID],
				})
				return nil
			}, pm.membershipID, gameID, turnID, retiredFlag, pm.accountID); err != nil {
			return err
		}

		if err := store.Query(conn,
			reportSelect+`
			 WHERE f.game_id = ?1 AND f.turn_id = ?2
			   AND f.category IN ('private_report', 'shared_report')
			   AND f.published_at IS NOT NULL
			   AND f.deleted_at IS NULL AND f.hidden_at IS NULL
			   AND (
			       (f.category = 'shared_report' AND (?4 = 0 OR ?5 = 0 OR coalesce(nullif(?6, 0), f.published_at) <= ?5))
			       OR (f.category = 'private_report' AND EXISTS (
			           SELECT 1 FROM position_assignments pa
			            WHERE pa.game_id = f.game_id
			              AND pa.position_id = f.position_id
			              AND pa.membership_id = ?3
			              AND ((?4 = 0 AND pa.ended_at IS NULL)
			                   OR (pa.assigned_at <= coalesce(nullif(?6, 0), f.published_at) AND (pa.ended_at IS NULL OR coalesce(nullif(?6, 0), f.published_at) <= pa.ended_at)))
			       ))
			   )
			 ORDER BY CASE f.category WHEN 'private_report' THEN 0 ELSE 1 END,
			          coalesce(p.identifier, '') COLLATE NOCASE ASC,
			          f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				rf := scanReportFile(stmt)
				v.Reports = append(v.Reports, HistoryReportFile{
					ReportFile: rf,
					CanHide:    !rf.IsShared() && held[rf.PositionID],
				})
				return nil
			}, gameID, turnID, pm.membershipID, retiredFlag, pm.retiredAt, pubUnix); err != nil {
			return err
		}

		if !pm.retired {
			if err := store.Query(conn,
				`SELECT count(DISTINCT f.id)
				   FROM files f
				   JOIN position_assignments pa ON pa.position_id = f.position_id
				                               AND pa.game_id = f.game_id
				                               AND pa.membership_id = ?1
				                               AND pa.ended_at IS NULL
				  WHERE f.game_id = ?2 AND f.turn_id = ?3
				    AND f.category IN ('order', 'private_report')
				    AND f.deleted_at IS NULL AND f.hidden_at IS NOT NULL`,
				func(stmt *sqlite.Stmt) error {
					v.HiddenCount = int(stmt.ColumnInt64(0))
					return nil
				}, pm.membershipID, gameID, turnID); err != nil {
				return err
			}
		}
		return nil
	})
	return v, err
}

// HidePlayerFile soft-hides a historical order or published private report from
// the position's player listing without affecting the gamemaster's historical
// record.
func (s *Service) HidePlayerFile(ctx context.Context, actorID, gameID, fileID int64) (turnID int64, err error) {
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		pm, err := requirePlayerGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		if pm.retired {
			return ErrPlayerRetired
		}

		var category, turnState, origName string
		var posID, pubAt int64
		var found bool
		if err := store.Query(conn,
			`SELECT f.category, coalesce(f.turn_id, 0), coalesce(f.position_id, 0),
			        f.original_name, coalesce(f.published_at, 0), coalesce(t.state, '')
			   FROM files f
			   LEFT JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			  WHERE f.id = ?1 AND f.game_id = ?2
			    AND f.deleted_at IS NULL AND f.hidden_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				category = stmt.ColumnText(0)
				turnID = stmt.ColumnInt64(1)
				posID = stmt.ColumnInt64(2)
				origName = stmt.ColumnText(3)
				pubAt = stmt.ColumnInt64(4)
				turnState = stmt.ColumnText(5)
				found = true
				return nil
			}, fileID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		if (category != "order" && category != "private_report") ||
			(turnState != "published" && turnState != "archived") ||
			(category == "private_report" && pubAt == 0) {
			return ErrFileNotHideable
		}

		var holds bool
		if err := store.Query(conn,
			`SELECT 1 FROM position_assignments
			  WHERE game_id = ?1 AND position_id = ?2
			    AND membership_id = ?3 AND ended_at IS NULL`,
			func(stmt *sqlite.Stmt) error { holds = true; return nil },
			gameID, posID, pm.membershipID); err != nil {
			return err
		}
		if !holds {
			return ErrForbidden
		}

		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE files SET hidden_at = ?1 WHERE id = ?2 AND hidden_at IS NULL`,
			now.Unix(), fileID); err != nil {
			return err
		}
		return audit(conn, now, actorID, gameID, "file.hide", "file", fileID, map[string]any{
			"turn_id":     turnID,
			"position_id": posID,
			"category":    category,
			"filename":    origName,
		})
	})
	return turnID, err
}

// UnhidePlayerTurnFiles restores all previously hidden orders and private
// reports for turnID belonging to positions actorID currently controls.
func (s *Service) UnhidePlayerTurnFiles(ctx context.Context, actorID, gameID, turnID int64) (int, error) {
	var count int
	err := s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		pm, err := requirePlayerGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		if pm.retired {
			return ErrPlayerRetired
		}

		var fileIDs []int64
		if err := store.Query(conn,
			`SELECT DISTINCT f.id
			   FROM files f
			   JOIN position_assignments pa ON pa.position_id = f.position_id
			                               AND pa.game_id = f.game_id
			                               AND pa.membership_id = ?1
			                               AND pa.ended_at IS NULL
			  WHERE f.game_id = ?2 AND f.turn_id = ?3
			    AND f.category IN ('order', 'private_report')
			    AND f.deleted_at IS NULL AND f.hidden_at IS NOT NULL`,
			func(stmt *sqlite.Stmt) error {
				fileIDs = append(fileIDs, stmt.ColumnInt64(0))
				return nil
			}, pm.membershipID, gameID, turnID); err != nil {
			return err
		}
		if len(fileIDs) == 0 {
			return nil
		}

		now := s.now().UTC()
		for _, id := range fileIDs {
			if err := store.Exec(conn,
				`UPDATE files SET hidden_at = NULL WHERE id = ?1 AND hidden_at IS NOT NULL`, id); err != nil {
				return err
			}
			if err := audit(conn, now, actorID, gameID, "file.unhide", "file", id, map[string]any{
				"turn_id": turnID,
			}); err != nil {
				return err
			}
		}
		count = len(fileIDs)
		return nil
	})
	return count, err
}

// ---- ZIP archive builders (player & gamemaster) ----

type archiveBlobItem struct {
	zipPath    string
	storageKey string
	modTime    time.Time
}

func (s *Service) writeArchiveZIP(w io.Writer, prefix string, manifest ArchiveManifest, items []archiveBlobItem) error {
	// Pre-flight check that every blob exists before streaming any ZIP bytes.
	for _, it := range items {
		fh, err := s.blobs.Open(it.storageKey)
		if err != nil {
			return fmt.Errorf("files: open archive blob %s: %w", it.zipPath, err)
		}
		_ = fh.Close()
	}

	zw := zip.NewWriter(w)
	for _, it := range items {
		hdr := &zip.FileHeader{
			Name:     it.zipPath,
			Method:   zip.Deflate,
			Modified: it.modTime.UTC(),
		}
		hdr.SetMode(0o644)
		entry, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return err
		}
		fh, err := s.blobs.Open(it.storageKey)
		if err != nil {
			_ = zw.Close()
			return err
		}
		_, copyErr := io.Copy(entry, fh)
		_ = fh.Close()
		if copyErr != nil {
			_ = zw.Close()
			return copyErr
		}
	}

	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = zw.Close()
		return err
	}
	rawManifest = append(rawManifest, '\n')
	hdr := &zip.FileHeader{
		Name:     prefix + "/manifest.json",
		Method:   zip.Deflate,
		Modified: s.now().UTC(),
	}
	hdr.SetMode(0o644)
	mw, err := zw.CreateHeader(hdr)
	if err != nil {
		_ = zw.Close()
		return err
	}
	if _, err := mw.Write(rawManifest); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

type archiveTurnRow struct {
	id          int64
	sequence    int64
	label       string
	state       string
	publishedAt time.Time
}

func collectPlayerTurnArchive(conn *sqlite.Conn, pm playerMembershipInfo, gameID int64, turn archiveTurnRow, baseDir string) (ArchiveManifestTurn, []archiveBlobItem, error) {
	mt := ArchiveManifestTurn{
		Sequence: turn.sequence,
		Label:    turn.label,
		State:    turn.state,
	}
	if !turn.publishedAt.IsZero() {
		mt.PublishedAt = turn.publishedAt.UTC().Format(time.RFC3339)
	}
	retiredFlag := 0
	if pm.retired {
		retiredFlag = 1
	}

	var items []archiveBlobItem

	// Accessible orders for this turn.
	if err := store.Query(conn,
		`SELECT DISTINCT f.id, p.identifier, f.original_name, f.storage_key,
		        f.size_bytes, f.sha256, f.version, f.created_at
		   FROM files f
		   JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
		   JOIN position_assignments pa ON pa.position_id = f.position_id
		                               AND pa.game_id = f.game_id
		                               AND pa.membership_id = ?1
		  WHERE f.game_id = ?2 AND f.turn_id = ?3
		    AND f.category = 'order'
		    AND f.deleted_at IS NULL AND f.hidden_at IS NULL
		    AND ((?4 = 0 AND pa.ended_at IS NULL)
		         OR (pa.assigned_at <= f.created_at AND (pa.ended_at IS NULL OR f.created_at < pa.ended_at OR (f.created_at = pa.ended_at AND f.uploaded_by = ?5))))
		  ORDER BY p.identifier COLLATE NOCASE ASC, f.original_name COLLATE NOCASE ASC, f.id ASC`,
		func(stmt *sqlite.Stmt) error {
			posIdent := stmt.ColumnText(1)
			name := stmt.ColumnText(2)
			key := stmt.ColumnText(3)
			size := stmt.ColumnInt64(4)
			sum := stmt.ColumnText(5)
			ver := stmt.ColumnInt64(6)
			created := unix(stmt.ColumnInt64(7))
			relPath := fmt.Sprintf("orders/%s/%s", posIdent, name)
			mt.Orders = append(mt.Orders, ArchiveManifestFile{
				Path:      relPath,
				Position:  posIdent,
				Filename:  name,
				Version:   ver,
				SizeBytes: size,
				SHA256:    sum,
				CreatedAt: created.UTC().Format(time.RFC3339),
			})
			items = append(items, archiveBlobItem{
				zipPath:    baseDir + "/" + relPath,
				storageKey: key,
				modTime:    created,
			})
			return nil
		}, pm.membershipID, gameID, turn.id, retiredFlag, pm.accountID); err != nil {
		return ArchiveManifestTurn{}, nil, err
	}

	var turnPubUnix int64
	if !turn.publishedAt.IsZero() {
		turnPubUnix = turn.publishedAt.Unix()
	}

	// Accessible published private & shared reports for this turn.
	if err := store.Query(conn,
		`SELECT DISTINCT f.id, f.category, coalesce(p.identifier, ''), f.original_name,
		        f.storage_key, f.size_bytes, f.sha256, f.version,
		        f.created_at, coalesce(f.published_at, 0)
		   FROM files f
		   LEFT JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
		  WHERE f.game_id = ?1 AND f.turn_id = ?2
		    AND f.category IN ('private_report', 'shared_report')
		    AND f.published_at IS NOT NULL
		    AND f.deleted_at IS NULL AND f.hidden_at IS NULL
		    AND (
		        (f.category = 'shared_report' AND (?4 = 0 OR ?5 = 0 OR coalesce(nullif(?6, 0), f.published_at) <= ?5))
		        OR (f.category = 'private_report' AND EXISTS (
		            SELECT 1 FROM position_assignments pa
		             WHERE pa.game_id = f.game_id
		               AND pa.position_id = f.position_id
		               AND pa.membership_id = ?3
		               AND ((?4 = 0 AND pa.ended_at IS NULL)
		                    OR (pa.assigned_at <= coalesce(nullif(?6, 0), f.published_at) AND (pa.ended_at IS NULL OR coalesce(nullif(?6, 0), f.published_at) <= pa.ended_at)))
		        ))
		    )
		  ORDER BY CASE f.category WHEN 'private_report' THEN 0 ELSE 1 END,
		           coalesce(p.identifier, '') COLLATE NOCASE ASC,
		           f.original_name COLLATE NOCASE ASC, f.id ASC`,
		func(stmt *sqlite.Stmt) error {
			cat := stmt.ColumnText(1)
			posIdent := stmt.ColumnText(2)
			name := stmt.ColumnText(3)
			key := stmt.ColumnText(4)
			size := stmt.ColumnInt64(5)
			sum := stmt.ColumnText(6)
			ver := stmt.ColumnInt64(7)
			created := unix(stmt.ColumnInt64(8))
			pub := unix(stmt.ColumnInt64(9))
			var relPath string
			if cat == "private_report" {
				relPath = fmt.Sprintf("reports/%s/%s", posIdent, name)
			} else {
				relPath = fmt.Sprintf("shared/%s", name)
			}
			mf := ArchiveManifestFile{
				Path:        relPath,
				Position:    posIdent,
				Filename:    name,
				Version:     ver,
				SizeBytes:   size,
				SHA256:      sum,
				CreatedAt:   created.UTC().Format(time.RFC3339),
				PublishedAt: pub.UTC().Format(time.RFC3339),
			}
			if cat == "private_report" {
				mt.Reports = append(mt.Reports, mf)
			} else {
				mt.Shared = append(mt.Shared, mf)
			}
			items = append(items, archiveBlobItem{
				zipPath:    baseDir + "/" + relPath,
				storageKey: key,
				modTime:    pub,
			})
			return nil
		}, gameID, turn.id, pm.membershipID, retiredFlag, pm.retiredAt, turnPubUnix); err != nil {
		return ArchiveManifestTurn{}, nil, err
	}

	return mt, items, nil
}

// WritePlayerTurnArchiveZIP builds a single-turn ZIP archive containing only
// the historical orders and published reports actorID is authorized to access.
func (s *Service) WritePlayerTurnArchiveZIP(ctx context.Context, actorID, gameID, turnID int64, w io.Writer) (string, error) {
	var prefix, filename string
	var manifest ArchiveManifest
	var items []archiveBlobItem

	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		pm, err := requirePlayerGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		var turn archiveTurnRow
		var pubUnix int64
		var found bool
		if err := store.Query(conn,
			`SELECT id, sequence, label, state, coalesce(published_at, 0)
			   FROM turns
			  WHERE id = ?1 AND game_id = ?2 AND state IN ('published', 'archived')`,
			func(stmt *sqlite.Stmt) error {
				turn = archiveTurnRow{
					id:          stmt.ColumnInt64(0),
					sequence:    stmt.ColumnInt64(1),
					label:       stmt.ColumnText(2),
					state:       stmt.ColumnText(3),
					publishedAt: unix(stmt.ColumnInt64(4)),
				}
				pubUnix = stmt.ColumnInt64(4)
				found = true
				return nil
			}, turnID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if pm.retired && pm.retiredAt > 0 && pubUnix > pm.retiredAt {
			return ErrForbidden
		}

		prefix = archivePrefix(pm.gameSlug, turn.sequence)
		filename = prefix + ".zip"
		mt, turnItems, err := collectPlayerTurnArchive(conn, pm, gameID, turn, prefix)
		if err != nil {
			return err
		}
		items = turnItems
		manifest = ArchiveManifest{
			Game:       pm.gameSlug,
			GameName:   pm.gameName,
			Scope:      "player",
			ExportedAt: s.now().UTC().Format(time.RFC3339),
			Turns:      []ArchiveManifestTurn{mt},
		}
		return nil
	}); err != nil {
		return "", err
	}

	if err := s.writeArchiveZIP(w, prefix, manifest, items); err != nil {
		return "", err
	}
	return filename, nil
}

// WritePlayerHistoryArchiveZIP builds a complete ZIP archive of every
// historical turn and game resource accessible to actorID in gameID.
func (s *Service) WritePlayerHistoryArchiveZIP(ctx context.Context, actorID, gameID int64, w io.Writer) (string, error) {
	var prefix, filename string
	var manifest ArchiveManifest
	var items []archiveBlobItem

	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		pm, err := requirePlayerGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		prefix = pm.gameSlug + "-history"
		filename = prefix + ".zip"
		manifest = ArchiveManifest{
			Game:       pm.gameSlug,
			GameName:   pm.gameName,
			Scope:      "player",
			ExportedAt: s.now().UTC().Format(time.RFC3339),
		}

		// Accessible shared resources.
		if err := store.Query(conn,
			`SELECT original_name, storage_key, size_bytes, sha256, version, created_at
			   FROM files
			  WHERE game_id = ?1 AND category = 'resource' AND turn_id IS NULL
			    AND deleted_at IS NULL
			    AND (?2 = 0 OR created_at <= ?2)
			  ORDER BY original_name COLLATE NOCASE ASC, id ASC`,
			func(stmt *sqlite.Stmt) error {
				name := stmt.ColumnText(0)
				key := stmt.ColumnText(1)
				size := stmt.ColumnInt64(2)
				sum := stmt.ColumnText(3)
				ver := stmt.ColumnInt64(4)
				created := unix(stmt.ColumnInt64(5))
				relPath := "resources/" + name
				manifest.Resources = append(manifest.Resources, ArchiveManifestFile{
					Path:      relPath,
					Filename:  name,
					Version:   ver,
					SizeBytes: size,
					SHA256:    sum,
					CreatedAt: created.UTC().Format(time.RFC3339),
				})
				items = append(items, archiveBlobItem{
					zipPath:    prefix + "/" + relPath,
					storageKey: key,
					modTime:    created,
				})
				return nil
			}, gameID, pm.retiredAt); err != nil {
			return err
		}

		retiredFlag := 0
		if pm.retired {
			retiredFlag = 1
		}
		var turnRows []archiveTurnRow
		if err := store.Query(conn,
			`SELECT id, sequence, label, state, coalesce(published_at, 0)
			   FROM turns
			  WHERE game_id = ?1 AND state IN ('published', 'archived')
			    AND (?2 = 0 OR ?3 = 0 OR coalesce(published_at, 0) <= ?3)
			  ORDER BY sequence ASC`,
			func(stmt *sqlite.Stmt) error {
				turnRows = append(turnRows, archiveTurnRow{
					id:          stmt.ColumnInt64(0),
					sequence:    stmt.ColumnInt64(1),
					label:       stmt.ColumnText(2),
					state:       stmt.ColumnText(3),
					publishedAt: unix(stmt.ColumnInt64(4)),
				})
				return nil
			}, gameID, retiredFlag, pm.retiredAt); err != nil {
			return err
		}

		for _, turn := range turnRows {
			turnDir := fmt.Sprintf("turn-%03d", turn.sequence)
			mt, turnItems, err := collectPlayerTurnArchive(conn, pm, gameID, turn, prefix+"/"+turnDir)
			if err != nil {
				return err
			}
			for i := range mt.Orders {
				mt.Orders[i].Path = turnDir + "/" + mt.Orders[i].Path
			}
			for i := range mt.Reports {
				mt.Reports[i].Path = turnDir + "/" + mt.Reports[i].Path
			}
			for i := range mt.Shared {
				mt.Shared[i].Path = turnDir + "/" + mt.Shared[i].Path
			}
			manifest.Turns = append(manifest.Turns, mt)
			items = append(items, turnItems...)
		}
		return nil
	}); err != nil {
		return "", err
	}

	if err := s.writeArchiveZIP(w, prefix, manifest, items); err != nil {
		return "", err
	}
	return filename, nil
}

func collectGMTurnArchive(conn *sqlite.Conn, gameID int64, turn archiveTurnRow, baseDir string) (ArchiveManifestTurn, []archiveBlobItem, error) {
	mt := ArchiveManifestTurn{
		Sequence: turn.sequence,
		Label:    turn.label,
		State:    turn.state,
	}
	if !turn.publishedAt.IsZero() {
		mt.PublishedAt = turn.publishedAt.UTC().Format(time.RFC3339)
	}
	var items []archiveBlobItem

	// Authoritative present_at_lock orders once locked; active orders while open.
	// GM archives ignore player hidden_at so the authoritative record is intact.
	orderFilter := `f.deleted_at IS NULL`
	if turn.state == "locked" || turn.state == "published" || turn.state == "archived" {
		orderFilter = `f.present_at_lock = 1`
	}
	if err := store.Query(conn,
		`SELECT p.identifier, f.original_name, f.storage_key,
		        f.size_bytes, f.sha256, f.version, f.created_at
		   FROM files f
		   JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
		  WHERE f.game_id = ?1 AND f.turn_id = ?2
		    AND f.category = 'order' AND `+orderFilter+`
		  ORDER BY p.identifier COLLATE NOCASE ASC, f.original_name COLLATE NOCASE ASC, f.id ASC`,
		func(stmt *sqlite.Stmt) error {
			posIdent := stmt.ColumnText(0)
			name := stmt.ColumnText(1)
			key := stmt.ColumnText(2)
			size := stmt.ColumnInt64(3)
			sum := stmt.ColumnText(4)
			ver := stmt.ColumnInt64(5)
			created := unix(stmt.ColumnInt64(6))
			relPath := fmt.Sprintf("orders/%s/%s", posIdent, name)
			mt.Orders = append(mt.Orders, ArchiveManifestFile{
				Path:      relPath,
				Position:  posIdent,
				Filename:  name,
				Version:   ver,
				SizeBytes: size,
				SHA256:    sum,
				CreatedAt: created.UTC().Format(time.RFC3339),
			})
			items = append(items, archiveBlobItem{
				zipPath:    baseDir + "/" + relPath,
				storageKey: key,
				modTime:    created,
			})
			return nil
		}, gameID, turn.id); err != nil {
		return ArchiveManifestTurn{}, nil, err
	}

	// Current published private & shared reports (ignoring player hidden_at).
	if err := store.Query(conn,
		`SELECT f.category, coalesce(p.identifier, ''), f.original_name,
		        f.storage_key, f.size_bytes, f.sha256, f.version,
		        f.created_at, coalesce(f.published_at, 0)
		   FROM files f
		   LEFT JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
		  WHERE f.game_id = ?1 AND f.turn_id = ?2
		    AND f.category IN ('private_report', 'shared_report')
		    AND f.published_at IS NOT NULL AND f.deleted_at IS NULL
		  ORDER BY CASE f.category WHEN 'private_report' THEN 0 ELSE 1 END,
		           coalesce(p.identifier, '') COLLATE NOCASE ASC,
		           f.original_name COLLATE NOCASE ASC, f.id ASC`,
		func(stmt *sqlite.Stmt) error {
			cat := stmt.ColumnText(0)
			posIdent := stmt.ColumnText(1)
			name := stmt.ColumnText(2)
			key := stmt.ColumnText(3)
			size := stmt.ColumnInt64(4)
			sum := stmt.ColumnText(5)
			ver := stmt.ColumnInt64(6)
			created := unix(stmt.ColumnInt64(7))
			pub := unix(stmt.ColumnInt64(8))
			var relPath string
			if cat == "private_report" {
				relPath = fmt.Sprintf("reports/%s/%s", posIdent, name)
			} else {
				relPath = fmt.Sprintf("shared/%s", name)
			}
			mf := ArchiveManifestFile{
				Path:        relPath,
				Position:    posIdent,
				Filename:    name,
				Version:     ver,
				SizeBytes:   size,
				SHA256:      sum,
				CreatedAt:   created.UTC().Format(time.RFC3339),
				PublishedAt: pub.UTC().Format(time.RFC3339),
			}
			if cat == "private_report" {
				mt.Reports = append(mt.Reports, mf)
			} else {
				mt.Shared = append(mt.Shared, mf)
			}
			items = append(items, archiveBlobItem{
				zipPath:    baseDir + "/" + relPath,
				storageKey: key,
				modTime:    pub,
			})
			return nil
		}, gameID, turn.id); err != nil {
		return ArchiveManifestTurn{}, nil, err
	}

	return mt, items, nil
}

// WriteGMTurnArchiveZIP builds a single-turn ZIP archive for a gamemaster
// containing all positions' orders, private reports, and shared reports.
func (s *Service) WriteGMTurnArchiveZIP(ctx context.Context, actorID, gameID, turnID int64, w io.Writer) (string, error) {
	var prefix, filename string
	var manifest ArchiveManifest
	var items []archiveBlobItem

	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		gameName, gameSlug, _, err := requireGMGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		var turn archiveTurnRow
		var found bool
		if err := store.Query(conn,
			`SELECT id, sequence, label, state, coalesce(published_at, 0)
			   FROM turns WHERE id = ?1 AND game_id = ?2`,
			func(stmt *sqlite.Stmt) error {
				turn = archiveTurnRow{
					id:          stmt.ColumnInt64(0),
					sequence:    stmt.ColumnInt64(1),
					label:       stmt.ColumnText(2),
					state:       stmt.ColumnText(3),
					publishedAt: unix(stmt.ColumnInt64(4)),
				}
				found = true
				return nil
			}, turnID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		prefix = archivePrefix(gameSlug, turn.sequence)
		filename = prefix + ".zip"
		mt, turnItems, err := collectGMTurnArchive(conn, gameID, turn, prefix)
		if err != nil {
			return err
		}
		items = turnItems
		manifest = ArchiveManifest{
			Game:       gameSlug,
			GameName:   gameName,
			Scope:      "gamemaster",
			ExportedAt: s.now().UTC().Format(time.RFC3339),
			Turns:      []ArchiveManifestTurn{mt},
		}
		return nil
	}); err != nil {
		return "", err
	}

	if err := s.writeArchiveZIP(w, prefix, manifest, items); err != nil {
		return "", err
	}
	return filename, nil
}

// WriteGMHistoryArchiveZIP builds a complete game history ZIP archive for a
// gamemaster, including resources, GM working files, and every non-draft turn.
func (s *Service) WriteGMHistoryArchiveZIP(ctx context.Context, actorID, gameID int64, w io.Writer) (string, error) {
	var prefix, filename string
	var manifest ArchiveManifest
	var items []archiveBlobItem

	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		gameName, gameSlug, _, err := requireGMGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		prefix = gameSlug + "-history"
		filename = gameSlug + "-game-history.zip"
		manifest = ArchiveManifest{
			Game:       gameSlug,
			GameName:   gameName,
			Scope:      "gamemaster",
			ExportedAt: s.now().UTC().Format(time.RFC3339),
		}

		if err := store.Query(conn,
			`SELECT category, original_name, storage_key, size_bytes, sha256, version, created_at
			   FROM files
			  WHERE game_id = ?1 AND turn_id IS NULL
			    AND category IN ('resource', 'gm_working')
			    AND deleted_at IS NULL
			  ORDER BY category ASC, original_name COLLATE NOCASE ASC, id ASC`,
			func(stmt *sqlite.Stmt) error {
				cat := stmt.ColumnText(0)
				name := stmt.ColumnText(1)
				key := stmt.ColumnText(2)
				size := stmt.ColumnInt64(3)
				sum := stmt.ColumnText(4)
				ver := stmt.ColumnInt64(5)
				created := unix(stmt.ColumnInt64(6))
				dir := "resources"
				if cat == CategoryGMWorking {
					dir = "gm_working"
				}
				relPath := dir + "/" + name
				mf := ArchiveManifestFile{
					Path:      relPath,
					Filename:  name,
					Version:   ver,
					SizeBytes: size,
					SHA256:    sum,
					CreatedAt: created.UTC().Format(time.RFC3339),
				}
				if cat == CategoryResource {
					manifest.Resources = append(manifest.Resources, mf)
				} else {
					manifest.GMWorking = append(manifest.GMWorking, mf)
				}
				items = append(items, archiveBlobItem{
					zipPath:    prefix + "/" + relPath,
					storageKey: key,
					modTime:    created,
				})
				return nil
			}, gameID); err != nil {
			return err
		}

		var turnRows []archiveTurnRow
		if err := store.Query(conn,
			`SELECT id, sequence, label, state, coalesce(published_at, 0)
			   FROM turns
			  WHERE game_id = ?1 AND state <> 'draft'
			  ORDER BY sequence ASC`,
			func(stmt *sqlite.Stmt) error {
				turnRows = append(turnRows, archiveTurnRow{
					id:          stmt.ColumnInt64(0),
					sequence:    stmt.ColumnInt64(1),
					label:       stmt.ColumnText(2),
					state:       stmt.ColumnText(3),
					publishedAt: unix(stmt.ColumnInt64(4)),
				})
				return nil
			}, gameID); err != nil {
			return err
		}

		for _, turn := range turnRows {
			turnDir := fmt.Sprintf("turn-%03d", turn.sequence)
			mt, turnItems, err := collectGMTurnArchive(conn, gameID, turn, prefix+"/"+turnDir)
			if err != nil {
				return err
			}
			for i := range mt.Orders {
				mt.Orders[i].Path = turnDir + "/" + mt.Orders[i].Path
			}
			for i := range mt.Reports {
				mt.Reports[i].Path = turnDir + "/" + mt.Reports[i].Path
			}
			for i := range mt.Shared {
				mt.Shared[i].Path = turnDir + "/" + mt.Shared[i].Path
			}
			manifest.Turns = append(manifest.Turns, mt)
			items = append(items, turnItems...)
		}
		return nil
	}); err != nil {
		return "", err
	}

	if err := s.writeArchiveZIP(w, prefix, manifest, items); err != nil {
		return "", err
	}
	return filename, nil
}
