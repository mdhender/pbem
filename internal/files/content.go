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

const (
	CategoryResource  = "resource"
	CategoryGMWorking = "gm_working"
)

// GameFile is metadata for a turn-independent game file: either a shared game
// resource (visible to game members) or a GM working file (visible only to GMs).
type GameFile struct {
	ID             int64
	GameID         int64
	Category       string // "resource" or "gm_working"
	OriginalName   string
	ContentType    string
	SizeBytes      int64
	SHA256         string
	Version        int64
	ReplacesFileID int64
	UploadedBy     int64
	UploadedByName string
	CreatedAt      time.Time
}

// ShortSHA returns the first 12 hex characters of the file's SHA-256 digest.
func (f GameFile) ShortSHA() string {
	if len(f.SHA256) <= 12 {
		return f.SHA256
	}
	return f.SHA256[:12]
}

// GMContentView holds shared resources and GM working files for /gm/{id}/content.
type GMContentView struct {
	GameID       int64
	GameName     string
	GameActive   bool
	Resources    []GameFile
	Working      []GameFile
	MaxFileBytes int64
}

// PlayerResourcesView holds shared game resources visible to a player.
type PlayerResourcesView struct {
	GameID     int64
	GameName   string
	GameActive bool
	Retired    bool
	Resources  []GameFile
}

// ContentUploadResult reports how many files were newly added vs replaced.
type ContentUploadResult struct {
	AddedCount    int
	ReplacedCount int
}

const gameFileSelect = `
	SELECT f.id, f.game_id, f.category, f.original_name, f.content_type,
	       f.size_bytes, f.sha256, f.version, coalesce(f.replaces_file_id, 0),
	       f.uploaded_by, a.display_name, f.created_at
	  FROM files f
	  JOIN accounts a ON a.id = f.uploaded_by`

func scanGameFile(stmt *sqlite.Stmt) GameFile {
	return GameFile{
		ID:             stmt.ColumnInt64(0),
		GameID:         stmt.ColumnInt64(1),
		Category:       stmt.ColumnText(2),
		OriginalName:   stmt.ColumnText(3),
		ContentType:    stmt.ColumnText(4),
		SizeBytes:      stmt.ColumnInt64(5),
		SHA256:         stmt.ColumnText(6),
		Version:        stmt.ColumnInt64(7),
		ReplacesFileID: stmt.ColumnInt64(8),
		UploadedBy:     stmt.ColumnInt64(9),
		UploadedByName: stmt.ColumnText(10),
		CreatedAt:      unix(stmt.ColumnInt64(11)),
	}
}

func requireGMGame(conn *sqlite.Conn, actorID, gameID int64) (name, slug string, active bool, err error) {
	var ok bool
	err = store.Query(conn,
		`SELECT g.name, g.slug, g.status = 'active'
		   FROM memberships m
		   JOIN games g ON g.id = m.game_id
		  WHERE m.game_id = ?1 AND m.account_id = ?2
		    AND m.role = 'gamemaster' AND m.status = 'active'`,
		func(stmt *sqlite.Stmt) error {
			name = stmt.ColumnText(0)
			slug = stmt.ColumnText(1)
			active = stmt.ColumnBool(2)
			ok = true
			return nil
		}, gameID, actorID)
	if err != nil {
		return "", "", false, err
	}
	if !ok {
		return "", "", false, ErrForbidden
	}
	return name, slug, active, nil
}

// GMContent returns active shared resources and GM working files for gameID.
func (s *Service) GMContent(ctx context.Context, actorID, gameID int64) (GMContentView, error) {
	v := GMContentView{GameID: gameID, MaxFileBytes: s.maxFileBytes}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		name, _, active, err := requireGMGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		v.GameName = name
		v.GameActive = active
		v.MaxFileBytes = s.effectiveMaxFileBytesConn(conn)

		return store.Query(conn,
			gameFileSelect+`
			 WHERE f.game_id = ?1
			   AND f.category IN ('resource', 'gm_working')
			   AND f.turn_id IS NULL
			   AND f.deleted_at IS NULL
			 ORDER BY f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				gf := scanGameFile(stmt)
				if gf.Category == CategoryResource {
					v.Resources = append(v.Resources, gf)
				} else {
					v.Working = append(v.Working, gf)
				}
				return nil
			}, gameID)
	})
	return v, err
}

// UploadGameContent uploads one or more shared resources ("resource") or GM
// working files ("gm_working") to gameID. Uploading a filename that already
// exists in that category replaces the prior active version (soft-deleted and
// retained on disk).
func (s *Service) UploadGameContent(ctx context.Context, actorID, gameID int64, category string, uploads []UploadInput) (ContentUploadResult, error) {
	if category != CategoryResource && category != CategoryGMWorking {
		return ContentUploadResult{}, ErrForbidden
	}
	if len(uploads) == 0 {
		return ContentUploadResult{}, ErrNoFiles
	}
	if len(uploads) > s.maxFilesPerUpload {
		return ContentUploadResult{}, ErrTooManyFiles
	}

	cleanNames := make([]string, len(uploads))
	seen := make(map[string]struct{}, len(uploads))
	for i, u := range uploads {
		name, err := sanitizeFilename(u.Filename)
		if err != nil {
			return ContentUploadResult{}, err
		}
		k := strings.ToLower(name)
		if _, dup := seen[k]; dup {
			return ContentUploadResult{}, ErrDuplicateFilename
		}
		seen[k] = struct{}{}
		cleanNames[i] = name
	}

	check := func(conn *sqlite.Conn) error {
		_, _, active, err := requireGMGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		if !active {
			return ErrGameArchived
		}
		return nil
	}
	maxFileBytes := s.maxFileBytes
	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		if err := check(conn); err != nil {
			return err
		}
		if err := checkGameQuota(conn, gameID, 0); err != nil {
			return err
		}
		maxFileBytes = s.effectiveMaxFileBytesConn(conn)
		return nil
	}); err != nil {
		return ContentUploadResult{}, err
	}

	written := make([]BlobMeta, 0, len(uploads))
	removeWritten := func() {
		for _, m := range written {
			_ = s.blobs.Remove(m.StorageKey)
		}
	}
	var incomingBytes int64
	for _, u := range uploads {
		bm, err := s.blobs.Put(u.Reader, maxFileBytes)
		if err != nil {
			removeWritten()
			return ContentUploadResult{}, err
		}
		incomingBytes += bm.SizeBytes
		written = append(written, bm)
	}

	var res ContentUploadResult
	err := s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		if err := check(conn); err != nil {
			return err
		}
		if err := checkGameQuota(conn, gameID, incomingBytes); err != nil {
			return err
		}
		now := s.now().UTC()
		prefix := "resource"
		if category == CategoryGMWorking {
			prefix = "gm_working"
		}

		for i, name := range cleanNames {
			lower := strings.ToLower(name)
			var activeID, maxVersion int64
			if err := store.Query(conn,
				`SELECT coalesce(max(CASE WHEN deleted_at IS NULL THEN id END), 0),
				        coalesce(max(version), 0)
				   FROM files
				  WHERE game_id = ?1 AND turn_id IS NULL
				    AND category = ?2 AND lower(original_name) = ?3`,
				func(stmt *sqlite.Stmt) error {
					activeID = stmt.ColumnInt64(0)
					maxVersion = stmt.ColumnInt64(1)
					return nil
				}, gameID, category, lower); err != nil {
				return err
			}

			action := prefix + ".upload"
			if activeID != 0 {
				if err := store.Exec(conn,
					`UPDATE files SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`,
					now.Unix(), activeID); err != nil {
					return err
				}
				action = prefix + ".replace"
				res.ReplacedCount++
			} else {
				res.AddedCount++
			}

			bm := written[i]
			if err := store.Exec(conn,
				`INSERT INTO files (
					game_id, turn_id, position_id, category, uploaded_by,
					storage_key, original_name, content_type, size_bytes, sha256,
					version, replaces_file_id, created_at
				) VALUES (?1, NULL, NULL, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11)`,
				gameID, category, actorID,
				bm.StorageKey, name, bm.ContentType, bm.SizeBytes, bm.SHA256,
				maxVersion+1, nullableID(activeID), now.Unix()); err != nil {
				return err
			}
			fileID := conn.LastInsertRowID()
			if err := audit(conn, now, actorID, gameID, action, "file", fileID, map[string]any{
				"category": category,
				"filename": name,
				"sha256":   bm.SHA256,
				"version":  maxVersion + 1,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		removeWritten()
		return ContentUploadResult{}, err
	}
	return res, nil
}

// DeleteGameContent soft-deletes an active game resource or GM working file.
func (s *Service) DeleteGameContent(ctx context.Context, actorID, gameID int64, category string, fileID int64) error {
	if category != CategoryResource && category != CategoryGMWorking {
		return ErrForbidden
	}
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		_, _, active, err := requireGMGame(conn, actorID, gameID)
		if err != nil {
			return err
		}
		if !active {
			return ErrGameArchived
		}

		var origName string
		var found bool
		if err := store.Query(conn,
			`SELECT original_name FROM files
			  WHERE id = ?1 AND game_id = ?2 AND turn_id IS NULL
			    AND category = ?3 AND deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				origName = stmt.ColumnText(0)
				found = true
				return nil
			}, fileID, gameID, category); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE files SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`,
			now.Unix(), fileID); err != nil {
			return err
		}
		action := "resource.delete"
		if category == CategoryGMWorking {
			action = "gm_working.delete"
		}
		return audit(conn, now, actorID, gameID, action, "file", fileID, map[string]any{
			"category": category,
			"filename": origName,
		})
	})
}

// PlayerResources returns shared game resources visible to a player in gameID.
// Retired players see only resources uploaded on or before their retirement.
func (s *Service) PlayerResources(ctx context.Context, actorID, gameID int64) (PlayerResourcesView, error) {
	v := PlayerResourcesView{GameID: gameID}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var membershipID int64
		var retiredAt int64
		if err := store.Query(conn,
			`SELECT m.id, m.status, coalesce(m.retired_at, 0), g.name, g.status = 'active'
			   FROM memberships m
			   JOIN games g ON g.id = m.game_id
			  WHERE m.game_id = ?1 AND m.account_id = ?2 AND m.role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				v.Retired = stmt.ColumnText(1) == "retired"
				retiredAt = stmt.ColumnInt64(2)
				v.GameName = stmt.ColumnText(3)
				v.GameActive = stmt.ColumnBool(4)
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}

		return store.Query(conn,
			gameFileSelect+`
			 WHERE f.game_id = ?1
			   AND f.category = 'resource'
			   AND f.turn_id IS NULL
			   AND f.deleted_at IS NULL
			   AND (?2 = 0 OR f.created_at <= ?2)
			 ORDER BY f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				v.Resources = append(v.Resources, scanGameFile(stmt))
				return nil
			}, gameID, retiredAt)
	})
	return v, err
}

// OpenPlayerResource authorizes actorID (active or retired player of gameID)
// to download a shared game resource. GM working files are never accessible.
func (s *Service) OpenPlayerResource(ctx context.Context, actorID, gameID, fileID int64) (DownloadFile, *os.File, error) {
	var dl DownloadFile
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var membershipID int64
		var retired bool
		var retiredAt int64
		if err := store.Query(conn,
			`SELECT id, status, coalesce(retired_at, 0) FROM memberships
			  WHERE game_id = ?1 AND account_id = ?2 AND role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				retired = stmt.ColumnText(1) == "retired"
				retiredAt = stmt.ColumnInt64(2)
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}

		var storageKey string
		var createdAt int64
		var found bool
		if err := store.Query(conn,
			`SELECT f.id, f.game_id, 0, 0, f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, 0, 0, f.storage_key
			   FROM files f
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.id = ?1 AND f.game_id = ?2
			    AND f.category = 'resource'
			    AND f.turn_id IS NULL
			    AND f.deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				dl.File = scanOrderFile(stmt)
				createdAt = stmt.ColumnInt64(12)
				storageKey = stmt.ColumnText(15)
				found = true
				return nil
			}, fileID, gameID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if retired && retiredAt > 0 && createdAt > retiredAt {
			return ErrForbidden
		}
		dl.StorageKey = storageKey
		dl.SafeContentType = SafeContentType(dl.File.ContentType)
		return nil
	})
	if err != nil {
		return DownloadFile{}, nil, err
	}
	fh, err := s.blobs.Open(dl.StorageKey)
	if err != nil {
		return DownloadFile{}, nil, err
	}
	return dl, fh, nil
}
