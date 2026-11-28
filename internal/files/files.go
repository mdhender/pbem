// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package files implements file storage and order exchange rules for players
// and gamemasters (goals.md §2, §6, §10, §12 milestone 5).
//
// File contents live on the local filesystem under generated identifiers;
// SQLite holds metadata, SHA-256 digests, versions, and soft-deletion state.
// Orders belong to the position, not to the account that uploaded them. Every
// download passes through an authorization check here.
package files

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"strings"
	"time"
	"unicode/utf8"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/cerrs"
	"github.com/mdhender/pbem/internal/store"
)

const (
	// DefaultMaxFileBytes is the default per-file upload size limit (10 MiB).
	DefaultMaxFileBytes int64 = 10 << 20

	// DefaultMaxFilesPerUpload is the maximum number of files in one upload request.
	DefaultMaxFilesPerUpload = 20

	// DefaultMaxActiveOrdersPerPosition is the maximum number of active order
	// files one position may hold for a single turn.
	DefaultMaxActiveOrdersPerPosition = 50

	// DefaultMaxArchiveBytes is the default maximum size of an uploaded report
	// ZIP archive (100 MiB).
	DefaultMaxArchiveBytes int64 = 100 << 20

	// DefaultMaxArchiveFiles is the maximum number of entries allowed in a
	// report ZIP archive.
	DefaultMaxArchiveFiles = 1000

	// DefaultMaxArchiveUncompressedBytes bounds total extracted bytes from a
	// single report ZIP archive (200 MiB) to guard against ZIP bombs.
	DefaultMaxArchiveUncompressedBytes int64 = 200 << 20

	pendingImportTTL = 30 * time.Minute

	maxFilenameLen = 255
	maxReasonLen   = 500
)

const (
	ErrNotFound              = cerrs.Error("not found")
	ErrForbidden             = cerrs.Error("you do not have access to that file")
	ErrGameArchived          = cerrs.Error("this game is archived and cannot be changed")
	ErrPlayerRetired         = cerrs.Error("retired players have read-only access and cannot change orders")
	ErrPositionNotHeld       = cerrs.Error("you do not currently control that position")
	ErrNoOpenTurn            = cerrs.Error("no turn is currently open for orders")
	ErrTurnNotAccepting      = cerrs.Error("this turn is no longer accepting orders")
	ErrDeadlinePassed        = cerrs.Error("the submission deadline has passed and this game does not accept late orders")
	ErrNoFiles               = cerrs.Error("choose at least one file to upload")
	ErrTooManyFiles          = cerrs.Error("too many files uploaded at once")
	ErrTooManyActiveOrders   = cerrs.Error("this position has reached the maximum number of order files for this turn")
	ErrInvalidFilename       = cerrs.Error("the filename is not valid")
	ErrDuplicateFilename     = cerrs.Error("cannot upload two files with the same name at once")
	ErrFileTooLarge          = cerrs.Error("the file exceeds the maximum allowed size")
	ErrOrderImmutable        = cerrs.Error("orders cannot be deleted after the turn is locked or closed")
	ErrTurnNotLocked         = cerrs.Error("reports can only be staged or modified while the turn is locked")
	ErrTurnNotPublished      = cerrs.Error("corrections can only be published for a published turn")
	ErrInvalidPosition       = cerrs.Error("select an active position in this game")
	ErrArchiveTooLarge       = cerrs.Error("the archive exceeds the maximum allowed size")
	ErrInvalidArchive        = cerrs.Error("the uploaded file is not a valid ZIP archive")
	ErrImportNotFound        = cerrs.Error("that pending import has expired or was already processed; upload the archive again")
	ErrImportConflict        = cerrs.Error("one or more files in the archive conflict with already staged reports")
	ErrReasonRequired        = cerrs.Error("a reason for the correction is required")
	ErrReasonTooLong         = cerrs.Error("the correction reason must be at most 500 characters")
	ErrFileNotHideable       = cerrs.Error("only historical orders and private reports can be hidden")
	ErrQuotaExceeded         = cerrs.Error("this upload would exceed the game's storage quota")
	ErrFilePurged            = cerrs.Error("this file's contents were removed by the storage retention policy")
)

// Service implements file storage and authorization rules. It is safe for
// concurrent use.
type Service struct {
	db                          *store.Store
	blobs                       *BlobStore
	maxFileBytes                int64
	maxFileBytesOverride        bool
	maxFilesPerUpload           int
	maxActiveOrders             int
	maxArchiveBytes             int64
	maxArchiveFiles             int
	maxArchiveUncompressedBytes int64
	now                         func() time.Time
}

// New returns a files Service backed by db and storing file contents under
// filesDir.
func New(db *store.Store, filesDir string) *Service {
	return &Service{
		db:                          db,
		blobs:                       NewBlobStore(filesDir),
		maxFileBytes:                DefaultMaxFileBytes,
		maxFilesPerUpload:           DefaultMaxFilesPerUpload,
		maxActiveOrders:             DefaultMaxActiveOrdersPerPosition,
		maxArchiveBytes:             DefaultMaxArchiveBytes,
		maxArchiveFiles:             DefaultMaxArchiveFiles,
		maxArchiveUncompressedBytes: DefaultMaxArchiveUncompressedBytes,
		now:                         time.Now,
	}
}

// MaxFileBytes returns the configured per-file upload limit in bytes.
func (s *Service) MaxFileBytes() int64 { return s.maxFileBytes }

// MaxFilesPerUpload returns the maximum number of files allowed in one upload.
func (s *Service) MaxFilesPerUpload() int { return s.maxFilesPerUpload }

// MaxArchiveBytes returns the maximum size of an uploaded ZIP report archive.
func (s *Service) MaxArchiveBytes() int64 { return s.maxArchiveBytes }

// MaxRequestBytes returns a safe upper bound for multipart upload request
// bodies, leaving room for multipart headers and boundaries.
func (s *Service) MaxRequestBytes() int64 {
	return s.maxFileBytes*int64(s.maxFilesPerUpload) + (1 << 20)
}

// MaxArchiveRequestBytes returns a safe upper bound for ZIP archive uploads.
func (s *Service) MaxArchiveRequestBytes() int64 {
	return s.maxArchiveBytes + (1 << 20)
}

// EffectiveMaxFileBytes returns the per-file upload limit from site_settings
// unless explicitly overridden via SetMaxFileBytes.
func (s *Service) EffectiveMaxFileBytes(ctx context.Context) int64 {
	if s.maxFileBytesOverride {
		return s.maxFileBytes
	}
	limit := s.maxFileBytes
	_ = s.db.Do(ctx, func(conn *sqlite.Conn) error {
		limit = s.effectiveMaxFileBytesConn(conn)
		return nil
	})
	return limit
}

func (s *Service) effectiveMaxFileBytesConn(conn *sqlite.Conn) int64 {
	if s.maxFileBytesOverride {
		return s.maxFileBytes
	}
	limit := s.maxFileBytes
	_ = store.Query(conn, `SELECT max_upload_bytes FROM site_settings WHERE id = 1`,
		func(stmt *sqlite.Stmt) error {
			if n := stmt.ColumnInt64(0); n > 0 {
				limit = n
			}
			return nil
		})
	return limit
}

// EffectiveMaxRequestBytes returns a safe upper bound for multipart upload
// request bodies using the active site upload limit.
func (s *Service) EffectiveMaxRequestBytes(ctx context.Context) int64 {
	return s.EffectiveMaxFileBytes(ctx)*int64(s.maxFilesPerUpload) + (1 << 20)
}

// SetMaxFileBytes overrides the per-file size limit (primarily for tests or
// configuration). Non-positive values are ignored.
func (s *Service) SetMaxFileBytes(n int64) {
	if n > 0 {
		s.maxFileBytes = n
		s.maxFileBytesOverride = true
	}
}

// SetMaxArchiveLimits overrides ZIP archive limits (primarily for tests).
func (s *Service) SetMaxArchiveLimits(maxArchiveBytes int64, maxFiles int, maxUncompressedBytes int64) {
	if maxArchiveBytes > 0 {
		s.maxArchiveBytes = maxArchiveBytes
	}
	if maxFiles > 0 {
		s.maxArchiveFiles = maxFiles
	}
	if maxUncompressedBytes > 0 {
		s.maxArchiveUncompressedBytes = maxUncompressedBytes
	}
}

// OrderFile is metadata for one player order file.
type OrderFile struct {
	ID             int64
	GameID         int64
	TurnID         int64
	PositionID     int64
	OriginalName   string
	ContentType    string
	SizeBytes      int64
	SHA256         string
	Version        int64
	ReplacesFileID int64
	UploadedBy     int64
	UploadedByName string
	CreatedAt      time.Time
	PresentAtLock  bool
	DeletedAt      time.Time
	PurgedAt       time.Time
}

// ShortSHA returns the first 12 hex characters of the file's SHA-256 digest.
func (f OrderFile) ShortSHA() string {
	if len(f.SHA256) <= 12 {
		return f.SHA256
	}
	return f.SHA256[:12]
}

// Deleted reports whether the file has been soft-deleted (removed or replaced).
func (f OrderFile) Deleted() bool { return !f.DeletedAt.IsZero() }

// Purged reports whether the file's disk contents were removed by retention purge.
func (f OrderFile) Purged() bool { return !f.PurgedAt.IsZero() }

// UploadInput is one uploaded file stream and its client-supplied filename.
type UploadInput struct {
	Filename string
	Reader   io.Reader
}

// UploadResult describes the outcome of an order upload batch.
type UploadResult struct {
	TurnID        int64
	Uploaded      []OrderFile
	AddedCount    int
	ReplacedCount int
}

// DownloadFile describes a file authorized for download.
type DownloadFile struct {
	File            OrderFile
	StorageKey      string
	SafeContentType string
}

// DeleteOrderView holds context for the order deletion confirmation page.
type DeleteOrderView struct {
	GameID        int64
	GameName      string
	TurnID        int64
	TurnLabel     string
	PositionLabel string
	File          OrderFile
	IsLastFile    bool
}

// HistoricalOrder is a read-only order record visible to a retired player.
type HistoricalOrder struct {
	TurnID        int64
	TurnLabel     string
	TurnSequence  int64
	TurnState     string
	PositionLabel string
	File          OrderFile
}

// GMSubmissionView is the gamemaster's view of one position's orders for a turn,
// separating current orders from replaced/deleted previous versions.
type GMSubmissionView struct {
	GameID              int64
	GameName            string
	GameActive          bool
	TurnID              int64
	TurnLabel           string
	TurnSequence        int64
	TurnState           string
	PositionID          int64
	PositionIdentifier  string
	PositionDisplayName string
	HolderName          string
	HolderEmail         string
	Current             []OrderFile
	Previous            []OrderFile
}

// PositionLabel returns "identifier — display name" or "identifier".
func (v GMSubmissionView) PositionLabel() string {
	if v.PositionDisplayName != "" {
		return v.PositionIdentifier + " — " + v.PositionDisplayName
	}
	return v.PositionIdentifier
}

// SafeContentType returns a Content-Type suitable for attachment downloads.
// Active web content types (HTML, XHTML, SVG, XML, JavaScript) are downgraded
// to application/octet-stream so they can never execute in the site's origin.
func SafeContentType(stored string) string {
	mediaType, _, err := mime.ParseMediaType(stored)
	if err != nil || mediaType == "" {
		return "application/octet-stream"
	}
	switch strings.ToLower(mediaType) {
	case "text/html",
		"application/xhtml+xml",
		"image/svg+xml",
		"text/xml",
		"application/xml",
		"text/javascript",
		"application/javascript",
		"application/x-javascript",
		"application/ecmascript":
		return "application/octet-stream"
	default:
		return stored
	}
}

// sanitizeFilename strips any client path components (POSIX or Windows) and
// validates that the remaining filename is safe for display and archive use.
func sanitizeFilename(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidFilename
	}
	name := raw
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	if strings.TrimSpace(name) == "" || name == "." || name == ".." || len(name) > maxFilenameLen {
		return "", ErrInvalidFilename
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return "", ErrInvalidFilename
		}
	}
	return name, nil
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

func checkGameQuota(conn *sqlite.Conn, gameID, incomingBytes int64) error {
	var quotaBytes, usedBytes int64
	if err := store.Query(conn,
		`SELECT coalesce(g.quota_bytes, ss.default_game_quota_bytes),
		        coalesce((SELECT sum(f.size_bytes) FROM files f WHERE f.game_id = g.id AND f.purged_at IS NULL), 0)
		   FROM games g
		   JOIN site_settings ss ON ss.id = 1
		  WHERE g.id = ?1`,
		func(stmt *sqlite.Stmt) error {
			quotaBytes = stmt.ColumnInt64(0)
			usedBytes = stmt.ColumnInt64(1)
			return nil
		}, gameID); err != nil {
		return err
	}
	if quotaBytes <= 0 {
		return nil
	}
	if incomingBytes == 0 {
		if usedBytes >= quotaBytes {
			return ErrQuotaExceeded
		}
		return nil
	}
	if usedBytes+incomingBytes > quotaBytes {
		return ErrQuotaExceeded
	}
	return nil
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
