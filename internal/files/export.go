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

// ExportManifest is written as manifest.json inside a bulk order export ZIP.
// It uses game-specific position identifiers exclusively, never account IDs.
type ExportManifest struct {
	Game         string                   `json:"game"`
	GameName     string                   `json:"game_name"`
	TurnSequence int64                    `json:"turn_sequence"`
	TurnLabel    string                   `json:"turn_label"`
	TurnState    string                   `json:"turn_state"`
	ExportedAt   string                   `json:"exported_at"`
	Positions    []ExportManifestPosition `json:"positions"`
}

// ExportManifestPosition is one position's entry in manifest.json.
type ExportManifestPosition struct {
	Position    string               `json:"position"`
	DisplayName string               `json:"display_name,omitempty"`
	Submitted   bool                 `json:"submitted"`
	Files       []ExportManifestFile `json:"files"`
}

// ExportManifestFile is one order file inside manifest.json.
type ExportManifestFile struct {
	Path       string `json:"path"`
	Filename   string `json:"filename"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
	UploadedAt string `json:"uploaded_at"`
}

// OrderExportView summarizes a turn's order export archive for the GM export
// preview screen.
type OrderExportView struct {
	GameID        int64
	GameSlug      string
	GameName      string
	TurnID        int64
	TurnSequence  int64
	TurnLabel     string
	TurnState     string
	ArchivePrefix string
	ArchiveName   string
	LockedSet     bool // true when exporting the authoritative present_at_lock set
	PositionCount int
	Submitted     int
	Missing       int
	FileCount     int
	TotalBytes    int64
	Paths         []string // preview paths inside the ZIP
}

type exportOrderRow struct {
	positionID   int64
	identifier   string
	displayName  string
	originalName string
	storageKey   string
	sizeBytes    int64
	sha256       string
	createdAt    time.Time
}

type exportPosition struct {
	id          int64
	identifier  string
	displayName string
	files       []exportOrderRow
}

type exportPlan struct {
	view      OrderExportView
	positions []exportPosition
}

func archivePrefix(slug string, seq int64) string {
	return fmt.Sprintf("%s-turn-%03d", slug, seq)
}

func (s *Service) buildOrderExportPlan(ctx context.Context, actorID, gameID, turnID int64) (exportPlan, error) {
	var plan exportPlan
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var gameSlug, gameName string
		var isGM bool
		if err := store.Query(conn,
			`SELECT g.slug, g.name
			   FROM memberships m
			   JOIN games g ON g.id = m.game_id
			  WHERE m.game_id = ?1 AND m.account_id = ?2
			    AND m.role = 'gamemaster' AND m.status = 'active'`,
			func(stmt *sqlite.Stmt) error {
				gameSlug = stmt.ColumnText(0)
				gameName = stmt.ColumnText(1)
				isGM = true
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if !isGM {
			return ErrForbidden
		}

		var seq int64
		var label, state string
		var turnFound bool
		if err := store.Query(conn,
			`SELECT sequence, label, state FROM turns WHERE id = ?1 AND game_id = ?2`,
			func(stmt *sqlite.Stmt) error {
				seq = stmt.ColumnInt64(0)
				label = stmt.ColumnText(1)
				state = stmt.ColumnText(2)
				turnFound = true
				return nil
			}, turnID, gameID); err != nil {
			return err
		}
		if !turnFound {
			return ErrNotFound
		}

		lockedSet := state == "locked" || state == "published" || state == "archived"
		prefix := archivePrefix(gameSlug, seq)

		posIndex := make(map[int64]int)
		// Start with active positions currently assigned to active players.
		if err := store.Query(conn,
			`SELECT p.id, p.identifier, coalesce(p.display_name, '')
			   FROM positions p
			   JOIN position_assignments pa ON pa.position_id = p.id AND pa.ended_at IS NULL
			   JOIN memberships m ON m.id = pa.membership_id AND m.status = 'active'
			  WHERE p.game_id = ?1 AND p.status = 'active'
			  ORDER BY p.identifier COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				p := exportPosition{
					id:          stmt.ColumnInt64(0),
					identifier:  stmt.ColumnText(1),
					displayName: stmt.ColumnText(2),
				}
				posIndex[p.id] = len(plan.positions)
				plan.positions = append(plan.positions, p)
				return nil
			}, gameID); err != nil {
			return err
		}

		// Load orders for this turn: authoritative present_at_lock set once
		// locked, or currently active orders while open.
		orderFilter := `f.deleted_at IS NULL`
		if lockedSet {
			orderFilter = `f.present_at_lock = 1`
		}
		if err := store.Query(conn,
			`SELECT p.id, p.identifier, coalesce(p.display_name, ''),
			        f.original_name, f.storage_key, f.size_bytes, f.sha256, f.created_at
			   FROM files f
			   JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
			  WHERE f.game_id = ?1 AND f.turn_id = ?2
			    AND f.category = 'order' AND `+orderFilter+`
			  ORDER BY p.identifier COLLATE NOCASE ASC, f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				row := exportOrderRow{
					positionID:   stmt.ColumnInt64(0),
					identifier:   stmt.ColumnText(1),
					displayName:  stmt.ColumnText(2),
					originalName: stmt.ColumnText(3),
					storageKey:   stmt.ColumnText(4),
					sizeBytes:    stmt.ColumnInt64(5),
					sha256:       stmt.ColumnText(6),
					createdAt:    unix(stmt.ColumnInt64(7)),
				}
				idx, ok := posIndex[row.positionID]
				if !ok {
					// A position may have been retired or unassigned after submitting.
					idx = len(plan.positions)
					posIndex[row.positionID] = idx
					plan.positions = append(plan.positions, exportPosition{
						id:          row.positionID,
						identifier:  row.identifier,
						displayName: row.displayName,
					})
				}
				plan.positions[idx].files = append(plan.positions[idx].files, row)
				return nil
			}, gameID, turnID); err != nil {
			return err
		}

		v := OrderExportView{
			GameID:        gameID,
			GameSlug:      gameSlug,
			GameName:      gameName,
			TurnID:        turnID,
			TurnSequence:  seq,
			TurnLabel:     label,
			TurnState:     state,
			ArchivePrefix: prefix,
			ArchiveName:   prefix + "-orders.zip",
			LockedSet:     lockedSet,
			PositionCount: len(plan.positions),
		}
		v.Paths = append(v.Paths, prefix+"/manifest.json")
		for _, p := range plan.positions {
			if len(p.files) == 0 {
				v.Missing++
				v.Paths = append(v.Paths, fmt.Sprintf("%s/orders/%s/", prefix, p.identifier))
				continue
			}
			v.Submitted++
			for _, f := range p.files {
				v.FileCount++
				v.TotalBytes += f.sizeBytes
				v.Paths = append(v.Paths, fmt.Sprintf("%s/orders/%s/%s", prefix, p.identifier, f.originalName))
			}
		}
		plan.view = v
		return nil
	})
	return plan, err
}

// OrderExportPreview returns the archive structure preview for a turn's order
// export.
func (s *Service) OrderExportPreview(ctx context.Context, actorID, gameID, turnID int64) (OrderExportView, error) {
	plan, err := s.buildOrderExportPlan(ctx, actorID, gameID, turnID)
	if err != nil {
		return OrderExportView{}, err
	}
	return plan.view, nil
}

// WriteOrderExportZIP verifies gamemaster access, builds the bulk order ZIP
// archive with manifest.json and per-position folders, and writes it to w.
// It validates that every referenced blob is readable before starting to write
// the ZIP stream so callers can still return an HTTP error if a blob is missing.
func (s *Service) WriteOrderExportZIP(ctx context.Context, actorID, gameID, turnID int64, w io.Writer) (OrderExportView, error) {
	plan, err := s.buildOrderExportPlan(ctx, actorID, gameID, turnID)
	if err != nil {
		return OrderExportView{}, err
	}

	// Verify all blobs are accessible before streaming any bytes to w.
	for _, p := range plan.positions {
		for _, f := range p.files {
			fh, err := s.blobs.Open(f.storageKey)
			if err != nil {
				return OrderExportView{}, fmt.Errorf("files: open order blob %s: %w", f.originalName, err)
			}
			_ = fh.Close()
		}
	}

	now := s.now().UTC()
	manifest := ExportManifest{
		Game:         plan.view.GameSlug,
		GameName:     plan.view.GameName,
		TurnSequence: plan.view.TurnSequence,
		TurnLabel:    plan.view.TurnLabel,
		TurnState:    plan.view.TurnState,
		ExportedAt:   now.Format(time.RFC3339),
		Positions:    make([]ExportManifestPosition, 0, len(plan.positions)),
	}

	zw := zip.NewWriter(w)
	prefix := plan.view.ArchivePrefix

	for _, p := range plan.positions {
		mp := ExportManifestPosition{
			Position:    p.identifier,
			DisplayName: p.displayName,
			Submitted:   len(p.files) > 0,
			Files:       make([]ExportManifestFile, 0, len(p.files)),
		}
		if len(p.files) == 0 {
			// Include an empty directory entry for positions with no orders.
			hdr := &zip.FileHeader{
				Name:     fmt.Sprintf("%s/orders/%s/", prefix, p.identifier),
				Method:   zip.Store,
				Modified: now,
			}
			hdr.SetMode(0o755)
			if _, err := zw.CreateHeader(hdr); err != nil {
				_ = zw.Close()
				return OrderExportView{}, err
			}
		} else {
			for _, f := range p.files {
				relPath := fmt.Sprintf("orders/%s/%s", p.identifier, f.originalName)
				mp.Files = append(mp.Files, ExportManifestFile{
					Path:       relPath,
					Filename:   f.originalName,
					SizeBytes:  f.sizeBytes,
					SHA256:     f.sha256,
					UploadedAt: f.createdAt.UTC().Format(time.RFC3339),
				})
				hdr := &zip.FileHeader{
					Name:     prefix + "/" + relPath,
					Method:   zip.Deflate,
					Modified: f.createdAt.UTC(),
				}
				hdr.SetMode(0o644)
				entry, err := zw.CreateHeader(hdr)
				if err != nil {
					_ = zw.Close()
					return OrderExportView{}, err
				}
				fh, err := s.blobs.Open(f.storageKey)
				if err != nil {
					_ = zw.Close()
					return OrderExportView{}, err
				}
				_, copyErr := io.Copy(entry, fh)
				_ = fh.Close()
				if copyErr != nil {
					_ = zw.Close()
					return OrderExportView{}, copyErr
				}
			}
		}
		manifest.Positions = append(manifest.Positions, mp)
	}

	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = zw.Close()
		return OrderExportView{}, err
	}
	manifestJSON = append(manifestJSON, '\n')
	hdr := &zip.FileHeader{
		Name:     prefix + "/manifest.json",
		Method:   zip.Deflate,
		Modified: now,
	}
	hdr.SetMode(0o644)
	mw, err := zw.CreateHeader(hdr)
	if err != nil {
		_ = zw.Close()
		return OrderExportView{}, err
	}
	if _, err := mw.Write(manifestJSON); err != nil {
		_ = zw.Close()
		return OrderExportView{}, err
	}
	if err := zw.Close(); err != nil {
		return OrderExportView{}, err
	}
	return plan.view, nil
}
