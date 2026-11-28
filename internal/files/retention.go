// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"context"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// PurgeResult summarizes one retention-policy purge run.
type PurgeResult struct {
	PurgedFiles    int64
	ReclaimedBytes int64
	RetentionDays  int
	DryRun         bool
}

// PurgeDeletedFiles removes disk contents for soft-deleted files older than
// site_settings.deleted_file_retention_days and marks them purged in SQLite.
//
// Authoritative game history is never purged: orders marked present_at_lock = 1
// and published report versions (published_at IS NOT NULL) are always retained.
// Metadata rows remain in SQLite for auditability with purged_at set.
func (s *Service) PurgeDeletedFiles(ctx context.Context, actorID int64, dryRun bool) (PurgeResult, error) {
	type candidate struct {
		id         int64
		storageKey string
		sizeBytes  int64
	}

	now := s.now().UTC()
	var res PurgeResult
	res.DryRun = dryRun

	if dryRun {
		err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
			res.RetentionDays = 30
			if err := store.Query(conn, `SELECT deleted_file_retention_days FROM site_settings WHERE id = 1`,
				func(stmt *sqlite.Stmt) error {
					res.RetentionDays = int(stmt.ColumnInt64(0))
					return nil
				}); err != nil {
				return err
			}
			cutoff := now.Add(-time.Duration(res.RetentionDays) * 24 * time.Hour).Unix()
			return store.Query(conn,
				`SELECT count(*), coalesce(sum(size_bytes), 0)
				   FROM files
				  WHERE deleted_at IS NOT NULL
				    AND deleted_at <= ?1
				    AND purged_at IS NULL
				    AND present_at_lock = 0
				    AND published_at IS NULL`,
				func(stmt *sqlite.Stmt) error {
					res.PurgedFiles = stmt.ColumnInt64(0)
					res.ReclaimedBytes = stmt.ColumnInt64(1)
					return nil
				}, cutoff)
		})
		return res, err
	}

	var purged []candidate
	err := s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		res.RetentionDays = 30
		if err := store.Query(conn, `SELECT deleted_file_retention_days FROM site_settings WHERE id = 1`,
			func(stmt *sqlite.Stmt) error {
				res.RetentionDays = int(stmt.ColumnInt64(0))
				return nil
			}); err != nil {
			return err
		}
		cutoff := now.Add(-time.Duration(res.RetentionDays) * 24 * time.Hour).Unix()
		if err := store.Query(conn,
			`SELECT id, storage_key, size_bytes
			   FROM files
			  WHERE deleted_at IS NOT NULL
			    AND deleted_at <= ?1
			    AND purged_at IS NULL
			    AND present_at_lock = 0
			    AND published_at IS NULL
			  ORDER BY id ASC`,
			func(stmt *sqlite.Stmt) error {
				purged = append(purged, candidate{
					id:         stmt.ColumnInt64(0),
					storageKey: stmt.ColumnText(1),
					sizeBytes:  stmt.ColumnInt64(2),
				})
				return nil
			}, cutoff); err != nil {
			return err
		}
		if len(purged) == 0 {
			return nil
		}
		for _, c := range purged {
			if err := store.Exec(conn,
				`UPDATE files SET purged_at = ?1 WHERE id = ?2 AND purged_at IS NULL`,
				now.Unix(), c.id); err != nil {
				return err
			}
			res.PurgedFiles++
			res.ReclaimedBytes += c.sizeBytes
		}
		return audit(conn, now, actorID, 0, "storage.purge", "storage", 0, map[string]any{
			"purged_files":    res.PurgedFiles,
			"reclaimed_bytes": res.ReclaimedBytes,
			"retention_days":  res.RetentionDays,
		})
	})
	if err != nil {
		return PurgeResult{}, err
	}

	// Remove blobs from disk only after the DB transaction commits so a crash
	// can never leave a non-purged DB row pointing at a missing file.
	for _, c := range purged {
		_ = s.blobs.Remove(c.storageKey)
	}
	s.pruneExpiredImports(now)
	return res, nil
}
