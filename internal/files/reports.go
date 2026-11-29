// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

// ReportFile is metadata for a private or shared turn report (staged or published).
type ReportFile struct {
	ID                  int64
	GameID              int64
	TurnID              int64
	PositionID          int64
	PositionIdentifier  string
	PositionDisplayName string
	Category            string // "private_report" or "shared_report"
	OriginalName        string
	ContentType         string
	SizeBytes           int64
	SHA256              string
	Version             int64
	ReplacesFileID      int64
	UploadedBy          int64
	UploadedByName      string
	CreatedAt           time.Time
	PublishedAt         time.Time
	DeletedAt           time.Time
	CorrectionReason    string
}

// IsShared reports whether the report is visible to all game members.
func (r ReportFile) IsShared() bool { return r.Category == "shared_report" }

// IsStaged reports whether the report has not yet been published.
func (r ReportFile) IsStaged() bool { return r.PublishedAt.IsZero() && r.DeletedAt.IsZero() }

// RecipientLabel returns "All game members" for shared reports or the position label.
func (r ReportFile) RecipientLabel() string {
	if r.IsShared() {
		return "All game members"
	}
	if r.PositionDisplayName != "" {
		return r.PositionIdentifier + " — " + r.PositionDisplayName
	}
	return r.PositionIdentifier
}

// ShortSHA returns the first 12 hex characters of the report's SHA-256 digest.
func (r ReportFile) ShortSHA() string {
	if len(r.SHA256) <= 12 {
		return r.SHA256
	}
	return r.SHA256[:12]
}

// ActivePosition is an active position selectable as a report recipient.
type ActivePosition struct {
	ID          int64
	Identifier  string
	DisplayName string
}

// Label returns "identifier — display name" or "identifier".
func (p ActivePosition) Label() string {
	if p.DisplayName != "" {
		return p.Identifier + " — " + p.DisplayName
	}
	return p.Identifier
}

// ImportFormView provides context for the GM report import page.
type ImportFormView struct {
	GameID           int64
	GameName         string
	GameActive       bool
	TurnID           int64
	TurnLabel        string
	TurnState        string
	ActivePositions  []ActivePosition
	StagedCount      int
	MaxFileBytes     int64
	MaxArchiveBytes  int64
}

// ImportIssue is one validation problem detected in a report ZIP archive.
type ImportIssue struct {
	Path  string `json:"path"`
	Issue string `json:"issue"`
}

// ImportPreviewGroup lists files destined for one recipient in an import preview.
type ImportPreviewGroup struct {
	Recipient  string   `json:"recipient"`
	PositionID int64    `json:"position_id,omitempty"`
	IsShared   bool     `json:"is_shared,omitempty"`
	Files      []string `json:"files"`
}

// ImportPreview describes either validation failures (Issues non-empty, nothing
// staged) or a validated pending import awaiting confirmation (Token non-empty).
type ImportPreview struct {
	GameID           int64                `json:"game_id"`
	GameName         string               `json:"game_name"`
	TurnID           int64                `json:"turn_id"`
	TurnLabel        string               `json:"turn_label"`
	Token            string               `json:"token,omitempty"`
	MatchedPositions int                  `json:"matched_positions"`
	ActivePositions  int                  `json:"active_positions"`
	PrivateFiles     int                  `json:"private_files"`
	SharedFiles      int                  `json:"shared_files"`
	TotalBytes       int64                `json:"total_bytes"`
	Groups           []ImportPreviewGroup `json:"groups,omitempty"`
	Issues           []ImportIssue        `json:"issues,omitempty"`
}

// Valid reports whether the archive passed validation with zero issues.
func (p ImportPreview) Valid() bool { return len(p.Issues) == 0 && p.Token != "" }

// ImportSummary reports the number of files staged on confirm.
type ImportSummary struct {
	PrivateFiles int
	SharedFiles  int
	Recipients   int
}

// StageResult reports the outcome of staging individual report files.
type StageResult struct {
	AddedCount    int
	ReplacedCount int
}

// StagedReportsView lists all staged (unpublished) reports for a turn.
type StagedReportsView struct {
	GameID     int64
	GameName   string
	GameActive bool
	TurnID     int64
	TurnLabel  string
	TurnState  string
	Reports    []ReportFile
	Private    int
	Shared     int
}

// TurnReportsView lists current published reports and superseded correction
// versions for a published or archived turn.
type TurnReportsView struct {
	Current    []ReportFile
	Superseded []ReportFile
}

// CorrectionView holds context for correcting a published report.
type CorrectionView struct {
	GameID       int64
	GameName     string
	GameActive   bool
	TurnID       int64
	TurnLabel    string
	TurnState    string
	Report       ReportFile
	MaxFileBytes int64
}

// PlayerReportsView holds the latest published reports visible to a player.
type PlayerReportsView struct {
	TurnID      int64
	TurnLabel   string
	TurnState   string
	PublishedAt time.Time
	Reports     []ReportFile
}

// HistoricalReport is a published report visible to a retired player.
type HistoricalReport struct {
	TurnID      int64
	TurnLabel   string
	TurnState   string
	PublishedAt time.Time
	Report      ReportFile
}

type pendingImportMeta struct {
	GameID    int64         `json:"game_id"`
	TurnID    int64         `json:"turn_id"`
	ActorID   int64         `json:"actor_id"`
	ExpiresAt int64         `json:"expires_at"`
	Preview   ImportPreview `json:"preview"`
}

type parsedArchiveEntry struct {
	zipIndex     int
	entryPath    string
	category     string // "private_report" or "shared_report"
	positionID   int64
	positionIdent string
	filename     string
	sizeBytes    int64
}

type gmTurnInfo struct {
	gameID     int64
	gameName   string
	gameActive bool
	turnID     int64
	turnLabel  string
	turnState  string
}

func requireGMTurn(conn *sqlite.Conn, actorID, gameID, turnID int64) (gmTurnInfo, error) {
	var info gmTurnInfo
	var isGM bool
	if err := store.Query(conn,
		`SELECT g.id, g.name, g.status = 'active'
		   FROM memberships m
		   JOIN games g ON g.id = m.game_id
		  WHERE m.game_id = ?1 AND m.account_id = ?2
		    AND m.role = 'gamemaster' AND m.status = 'active'`,
		func(stmt *sqlite.Stmt) error {
			info.gameID = stmt.ColumnInt64(0)
			info.gameName = stmt.ColumnText(1)
			info.gameActive = stmt.ColumnBool(2)
			isGM = true
			return nil
		}, gameID, actorID); err != nil {
		return gmTurnInfo{}, err
	}
	if !isGM {
		return gmTurnInfo{}, ErrForbidden
	}

	var found bool
	if err := store.Query(conn,
		`SELECT id, label, state FROM turns WHERE id = ?1 AND game_id = ?2`,
		func(stmt *sqlite.Stmt) error {
			info.turnID = stmt.ColumnInt64(0)
			info.turnLabel = stmt.ColumnText(1)
			info.turnState = stmt.ColumnText(2)
			found = true
			return nil
		}, turnID, gameID); err != nil {
		return gmTurnInfo{}, err
	}
	if !found {
		return gmTurnInfo{}, ErrNotFound
	}
	return info, nil
}

func (s *Service) importsDir() string {
	return filepath.Join(s.blobs.root, ".imports")
}

func (s *Service) pruneExpiredImports(now time.Time) {
	dir := s.importsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := now.Unix()
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		metaPath := filepath.Join(dir, ent.Name())
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var meta pendingImportMeta
		if err := json.Unmarshal(raw, &meta); err != nil || meta.ExpiresAt <= cutoff {
			base := strings.TrimSuffix(ent.Name(), ".json")
			_ = os.Remove(metaPath)
			_ = os.Remove(filepath.Join(dir, base+".zip"))
		}
	}
}

func generateImportToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func validImportToken(token string) bool {
	if len(token) != 32 {
		return false
	}
	for i := range len(token) {
		c := token[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ImportForm returns the data needed for the GM report import page.
func (s *Service) ImportForm(ctx context.Context, actorID, gameID, turnID int64) (ImportFormView, error) {
	v := ImportFormView{
		MaxFileBytes:    s.maxFileBytes,
		MaxArchiveBytes: s.maxArchiveBytes,
	}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		info, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		v.GameID = info.gameID
		v.GameName = info.gameName
		v.GameActive = info.gameActive
		v.TurnID = info.turnID
		v.TurnLabel = info.turnLabel
		v.TurnState = info.turnState
		v.MaxFileBytes = s.effectiveMaxFileBytesConn(conn)

		if err := store.Query(conn,
			`SELECT id, identifier, coalesce(display_name, '')
			   FROM positions
			  WHERE game_id = ?1 AND status = 'active'
			  ORDER BY identifier COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				v.ActivePositions = append(v.ActivePositions, ActivePosition{
					ID:          stmt.ColumnInt64(0),
					Identifier:  stmt.ColumnText(1),
					DisplayName: stmt.ColumnText(2),
				})
				return nil
			}, gameID); err != nil {
			return err
		}

		return store.Query(conn,
			`SELECT count(*) FROM files
			  WHERE game_id = ?1 AND turn_id = ?2
			    AND category IN ('private_report', 'shared_report')
			    AND published_at IS NULL AND deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				v.StagedCount = int(stmt.ColumnInt64(0))
				return nil
			}, gameID, turnID)
	})
	return v, err
}

type positionLookup struct {
	id          int64
	identifier  string
	displayName string
	active      bool
}

func loadGamePositionsAndStaged(conn *sqlite.Conn, gameID, turnID int64) (map[string]positionLookup, int, map[string]struct{}, error) {
	positions := make(map[string]positionLookup)
	activeCount := 0
	if err := store.Query(conn,
		`SELECT id, identifier, coalesce(display_name, ''), status = 'active'
		   FROM positions
		  WHERE game_id = ?1`,
		func(stmt *sqlite.Stmt) error {
			pl := positionLookup{
				id:          stmt.ColumnInt64(0),
				identifier:  stmt.ColumnText(1),
				displayName: stmt.ColumnText(2),
				active:      stmt.ColumnBool(3),
			}
			positions[pl.identifier] = pl
			if pl.active {
				activeCount++
			}
			return nil
		}, gameID); err != nil {
		return nil, 0, nil, err
	}

	staged := make(map[string]struct{})
	if err := store.Query(conn,
		`SELECT category, coalesce(position_id, 0), original_name
		   FROM files
		  WHERE game_id = ?1 AND turn_id = ?2
		    AND category IN ('private_report', 'shared_report')
		    AND published_at IS NULL AND deleted_at IS NULL`,
		func(stmt *sqlite.Stmt) error {
			key := stagedDestKey(stmt.ColumnText(0), stmt.ColumnInt64(1), stmt.ColumnText(2))
			staged[key] = struct{}{}
			return nil
		}, gameID, turnID); err != nil {
		return nil, 0, nil, err
	}
	return positions, activeCount, staged, nil
}

func stagedDestKey(category string, positionID int64, filename string) string {
	return fmt.Sprintf("%s|%d|%s", category, positionID, strings.ToLower(filename))
}

func isArchiveMetadataEntry(name string) bool {
	if strings.HasPrefix(name, "__MACOSX/") || name == "__MACOSX" {
		return true
	}
	base := name
	if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
		base = name[idx+1:]
	}
	return base == ".DS_Store" || strings.EqualFold(base, "Thumbs.db")
}

// validateReportArchive inspects a ZIP file on disk against all security,
// layout, recipient, duplicate, and conflict rules. It enforces uncompressed
// per-file and total size limits by reading every entry stream.
func (s *Service) validateReportArchive(zipPath string, info gmTurnInfo, positions map[string]positionLookup, activeCount int, existingStaged map[string]struct{}, maxFileBytes int64) (ImportPreview, []parsedArchiveEntry, error) {
	preview := ImportPreview{
		GameID:          info.gameID,
		GameName:        info.gameName,
		TurnID:          info.turnID,
		TurnLabel:       info.turnLabel,
		ActivePositions: activeCount,
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return ImportPreview{}, nil, ErrInvalidArchive
	}
	defer func() { _ = zr.Close() }()

	if len(zr.File) > s.maxArchiveFiles {
		preview.Issues = append(preview.Issues, ImportIssue{
			Path:  "(archive)",
			Issue: fmt.Sprintf("Archive contains %d entries, exceeding the limit of %d.", len(zr.File), s.maxArchiveFiles),
		})
		return preview, nil, nil
	}

	// Pass 1: filter metadata/dirs, check path-traversal & symlinks, and detect
	// an optional single top-level wrapper folder (e.g. olympia-g4-turn-017/).
	type rawEntry struct {
		idx   int
		zf    *zip.File
		parts []string
	}
	var rawEntries []rawEntry
	for idx, zf := range zr.File {
		name := zf.Name
		if !utf8.ValidString(name) {
			preview.Issues = append(preview.Issues, ImportIssue{Path: "(invalid UTF-8)", Issue: "Path contains invalid UTF-8"})
			continue
		}
		if strings.ContainsRune(name, '\\') || strings.HasPrefix(name, "/") {
			preview.Issues = append(preview.Issues, ImportIssue{Path: name, Issue: "Path traversal or absolute path is not allowed"})
			continue
		}
		if len(name) >= 2 && name[1] == ':' {
			preview.Issues = append(preview.Issues, ImportIssue{Path: name, Issue: "Absolute drive path is not allowed"})
			continue
		}
		if isArchiveMetadataEntry(name) {
			continue
		}
		isDir := strings.HasSuffix(name, "/") || zf.FileInfo().IsDir()
		trimmed := strings.TrimSuffix(name, "/")
		if trimmed == "" {
			continue
		}
		parts := strings.Split(trimmed, "/")
		badSeg := false
		for _, seg := range parts {
			if seg == "" || seg == "." || seg == ".." {
				badSeg = true
				break
			}
			for _, r := range seg {
				if r < 0x20 || r == 0x7f {
					badSeg = true
					break
				}
			}
			if badSeg {
				break
			}
		}
		if badSeg {
			preview.Issues = append(preview.Issues, ImportIssue{Path: name, Issue: "Path contains invalid or traversal segments"})
			continue
		}
		if zf.Mode()&os.ModeSymlink != 0 {
			preview.Issues = append(preview.Issues, ImportIssue{Path: name, Issue: "Symbolic links are not allowed in archives"})
			continue
		}
		if isDir {
			continue
		}
		rawEntries = append(rawEntries, rawEntry{idx: idx, zf: zf, parts: parts})
	}

	// Determine whether every entry shares a single wrapper prefix other than
	// "reports" or "shared".
	stripWrapper := false
	if len(rawEntries) > 0 && len(rawEntries[0].parts) >= 2 {
		candidate := rawEntries[0].parts[0]
		if candidate != "reports" && candidate != "shared" {
			allMatch := true
			for _, re := range rawEntries {
				if len(re.parts) < 2 || re.parts[0] != candidate {
					allMatch = false
					break
				}
			}
			stripWrapper = allMatch
		}
	}

	// Pass 2: classify each file, check recipients/duplicates/conflicts, and
	// measure actual uncompressed bytes to prevent ZIP bombs.
	var parsed []parsedArchiveEntry
	seenDest := make(map[string]struct{})
	matchedPos := make(map[int64]struct{})
	groupFiles := make(map[int64][]string) // positionID -> filenames
	var sharedFiles []string
	var totalUncompressed int64

	for _, re := range rawEntries {
		parts := re.parts
		if stripWrapper {
			parts = parts[1:]
		}
		displayPath := strings.Join(parts, "/")

		// Optional top-level manifest.json inside a report archive is ignored.
		if len(parts) == 1 && parts[0] == "manifest.json" {
			continue
		}

		var category string
		var posLookup positionLookup
		var rawFilename string

		switch {
		case len(parts) == 3 && parts[0] == "reports":
			category = "private_report"
			posIdent := parts[1]
			rawFilename = parts[2]
			pl, ok := positions[posIdent]
			if !ok {
				preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Unknown position"})
				continue
			}
			if !pl.active {
				preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Position is retired"})
				continue
			}
			posLookup = pl
		case len(parts) > 3 && parts[0] == "reports":
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Nested subdirectories under reports/<position-id>/ are not supported"})
			continue
		case len(parts) == 2 && parts[0] == "shared":
			category = "shared_report"
			rawFilename = parts[1]
		case len(parts) > 2 && parts[0] == "shared":
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Nested subdirectories under shared/ are not supported"})
			continue
		default:
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Path must be under reports/<position-id>/ or shared/"})
			continue
		}

		cleanName, err := sanitizeFilename(rawFilename)
		if err != nil {
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Filename is not valid"})
			continue
		}

		destKey := stagedDestKey(category, posLookup.id, cleanName)
		if _, dup := seenDest[destKey]; dup {
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Duplicate destination in archive"})
			continue
		}
		seenDest[destKey] = struct{}{}

		if _, conflict := existingStaged[destKey]; conflict {
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Conflicts with an already staged report"})
			continue
		}

		// Stream-decompress up to limit+1 to verify actual uncompressed size.
		rc, err := re.zf.Open()
		if err != nil {
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Could not read archive entry"})
			continue
		}
		n, copyErr := io.Copy(io.Discard, io.LimitReader(rc, maxFileBytes+1))
		_ = rc.Close()
		if copyErr != nil {
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "Archive entry is corrupted"})
			continue
		}
		if n > maxFileBytes {
			preview.Issues = append(preview.Issues, ImportIssue{Path: displayPath, Issue: "File exceeds maximum allowed size"})
			continue
		}
		totalUncompressed += n
		if totalUncompressed > s.maxArchiveUncompressedBytes {
			preview.Issues = append(preview.Issues, ImportIssue{
				Path:  displayPath,
				Issue: "Total uncompressed archive size exceeds the allowed limit",
			})
			break
		}

		parsed = append(parsed, parsedArchiveEntry{
			zipIndex:      re.idx,
			entryPath:     displayPath,
			category:      category,
			positionID:    posLookup.id,
			positionIdent: posLookup.identifier,
			filename:      cleanName,
			sizeBytes:     n,
		})
		if category == "private_report" {
			matchedPos[posLookup.id] = struct{}{}
			preview.PrivateFiles++
			groupFiles[posLookup.id] = append(groupFiles[posLookup.id], cleanName)
		} else {
			preview.SharedFiles++
			sharedFiles = append(sharedFiles, cleanName)
		}
		preview.TotalBytes += n
	}

	if len(parsed) == 0 && len(preview.Issues) == 0 {
		preview.Issues = append(preview.Issues, ImportIssue{
			Path:  "(archive)",
			Issue: "Archive contains no report files under reports/<position-id>/ or shared/",
		})
	}

	preview.MatchedPositions = len(matchedPos)

	// Build sorted recipient groups for the preview display.
	type posSort struct {
		ident string
		id    int64
		label string
	}
	var posList []posSort
	for _, pl := range positions {
		if _, ok := matchedPos[pl.id]; !ok {
			continue
		}
		label := pl.identifier
		if pl.displayName != "" {
			label += " — " + pl.displayName
		}
		posList = append(posList, posSort{ident: pl.identifier, id: pl.id, label: label})
	}
	slices.SortFunc(posList, func(a, b posSort) int {
		return strings.Compare(strings.ToLower(a.ident), strings.ToLower(b.ident))
	})
	for _, ps := range posList {
		files := groupFiles[ps.id]
		slices.SortFunc(files, func(a, b string) int {
			return strings.Compare(strings.ToLower(a), strings.ToLower(b))
		})
		preview.Groups = append(preview.Groups, ImportPreviewGroup{
			Recipient:  ps.label,
			PositionID: ps.id,
			Files:      files,
		})
	}
	if len(sharedFiles) > 0 {
		slices.SortFunc(sharedFiles, func(a, b string) int {
			return strings.Compare(strings.ToLower(a), strings.ToLower(b))
		})
		preview.Groups = append(preview.Groups, ImportPreviewGroup{
			Recipient: "All game members",
			IsShared:  true,
			Files:     sharedFiles,
		})
	}

	return preview, parsed, nil
}

// PreviewReportZIP validates an uploaded report ZIP archive for a locked turn.
// If validation fails, no files are staged and preview.Issues lists every
// problem found. If validation passes, the archive is held briefly under a
// pending import token until ConfirmReportImport or CancelReportImport is called.
func (s *Service) PreviewReportZIP(ctx context.Context, actorID, gameID, turnID int64, r io.Reader) (ImportPreview, error) {
	var info gmTurnInfo
	var positions map[string]positionLookup
	var activeCount int
	var existingStaged map[string]struct{}
	maxFileBytes := s.maxFileBytes

	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var err error
		info, err = requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		if !info.gameActive {
			return ErrGameArchived
		}
		if info.turnState != "locked" {
			return ErrTurnNotLocked
		}
		maxFileBytes = s.effectiveMaxFileBytesConn(conn)
		positions, activeCount, existingStaged, err = loadGamePositionsAndStaged(conn, gameID, turnID)
		return err
	}); err != nil {
		return ImportPreview{}, err
	}

	now := s.now().UTC()
	s.pruneExpiredImports(now)

	dir := s.importsDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return ImportPreview{}, fmt.Errorf("files: create imports dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "pending-*.zip")
	if err != nil {
		return ImportPreview{}, fmt.Errorf("files: create temp archive: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	n, err := io.Copy(tmp, io.LimitReader(r, s.maxArchiveBytes+1))
	if err != nil {
		cleanupTmp()
		return ImportPreview{}, fmt.Errorf("files: read archive: %w", err)
	}
	if n > s.maxArchiveBytes {
		cleanupTmp()
		return ImportPreview{}, ErrArchiveTooLarge
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return ImportPreview{}, err
	}

	preview, parsed, err := s.validateReportArchive(tmpPath, info, positions, activeCount, existingStaged, maxFileBytes)
	if err != nil {
		_ = os.Remove(tmpPath)
		return ImportPreview{}, err
	}
	if len(preview.Issues) == 0 {
		var incomingBytes int64
		for _, pe := range parsed {
			incomingBytes += pe.sizeBytes
		}
		if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
			return checkGameQuota(conn, gameID, incomingBytes)
		}); errors.Is(err, ErrQuotaExceeded) {
			preview.Issues = append(preview.Issues, ImportIssue{
				Path:  "(archive)",
				Issue: "Importing this archive would exceed the game's storage quota",
			})
		} else if err != nil {
			_ = os.Remove(tmpPath)
			return ImportPreview{}, err
		}
	}
	if len(preview.Issues) > 0 {
		_ = os.Remove(tmpPath)
		return preview, nil
	}

	token, err := generateImportToken()
	if err != nil {
		_ = os.Remove(tmpPath)
		return ImportPreview{}, err
	}
	preview.Token = token
	finalZip := filepath.Join(dir, token+".zip")
	if err := os.Rename(tmpPath, finalZip); err != nil {
		_ = os.Remove(tmpPath)
		return ImportPreview{}, err
	}
	meta := pendingImportMeta{
		GameID:    gameID,
		TurnID:    turnID,
		ActorID:   actorID,
		ExpiresAt: now.Add(pendingImportTTL).Unix(),
		Preview:   preview,
	}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		_ = os.Remove(finalZip)
		return ImportPreview{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, token+".json"), rawMeta, 0o640); err != nil {
		_ = os.Remove(finalZip)
		return ImportPreview{}, err
	}
	return preview, nil
}

// ConfirmReportImport atomically extracts and stages all reports from a
// previously previewed ZIP archive. If anything fails (including concurrent
// turn lock/publish changes or staging conflicts), all extracted blobs are
// removed and the database transaction rolls back.
func (s *Service) ConfirmReportImport(ctx context.Context, actorID, gameID, turnID int64, token string) (ImportSummary, error) {
	if !validImportToken(token) {
		return ImportSummary{}, ErrImportNotFound
	}
	dir := s.importsDir()
	metaPath := filepath.Join(dir, token+".json")
	zipPath := filepath.Join(dir, token+".zip")

	rawMeta, err := os.ReadFile(metaPath)
	if errors.Is(err, os.ErrNotExist) {
		return ImportSummary{}, ErrImportNotFound
	}
	if err != nil {
		return ImportSummary{}, err
	}
	var meta pendingImportMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		_ = os.Remove(metaPath)
		_ = os.Remove(zipPath)
		return ImportSummary{}, ErrImportNotFound
	}

	now := s.now().UTC()
	if meta.GameID != gameID || meta.TurnID != turnID || meta.ActorID != actorID {
		return ImportSummary{}, ErrForbidden
	}
	if meta.ExpiresAt <= now.Unix() {
		_ = os.Remove(metaPath)
		_ = os.Remove(zipPath)
		return ImportSummary{}, ErrImportNotFound
	}

	var info gmTurnInfo
	var positions map[string]positionLookup
	var activeCount int
	var existingStaged map[string]struct{}
	maxFileBytes := s.maxFileBytes
	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var err error
		info, err = requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		if !info.gameActive {
			return ErrGameArchived
		}
		if info.turnState != "locked" {
			return ErrTurnNotLocked
		}
		maxFileBytes = s.effectiveMaxFileBytesConn(conn)
		positions, activeCount, existingStaged, err = loadGamePositionsAndStaged(conn, gameID, turnID)
		return err
	}); err != nil {
		return ImportSummary{}, err
	}

	preview, parsed, err := s.validateReportArchive(zipPath, info, positions, activeCount, existingStaged, maxFileBytes)
	if err != nil {
		return ImportSummary{}, err
	}
	if len(preview.Issues) > 0 {
		return ImportSummary{}, ErrImportConflict
	}

	// Extract every validated entry into BlobStore before starting the DB tx.
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return ImportSummary{}, ErrInvalidArchive
	}
	defer func() { _ = zr.Close() }()

	written := make([]BlobMeta, 0, len(parsed))
	removeWritten := func() {
		for _, m := range written {
			_ = s.blobs.Remove(m.StorageKey)
		}
	}
	var incomingBytes int64
	for _, pe := range parsed {
		rc, err := zr.File[pe.zipIndex].Open()
		if err != nil {
			removeWritten()
			return ImportSummary{}, fmt.Errorf("files: open archive entry %s: %w", pe.entryPath, err)
		}
		bm, putErr := s.blobs.Put(rc, maxFileBytes)
		_ = rc.Close()
		if putErr != nil {
			removeWritten()
			return ImportSummary{}, putErr
		}
		incomingBytes += bm.SizeBytes
		written = append(written, bm)
	}

	var summary ImportSummary
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		txNow := s.now().UTC()
		txInfo, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		if !txInfo.gameActive {
			return ErrGameArchived
		}
		if txInfo.turnState != "locked" {
			return ErrTurnNotLocked
		}
		if err := checkGameQuota(conn, gameID, incomingBytes); err != nil {
			return err
		}
		_, _, txStaged, err := loadGamePositionsAndStaged(conn, gameID, turnID)
		if err != nil {
			return err
		}

		recipients := make(map[int64]struct{})
		for i, pe := range parsed {
			destKey := stagedDestKey(pe.category, pe.positionID, pe.filename)
			if _, conflict := txStaged[destKey]; conflict {
				return ErrImportConflict
			}

			var maxVersion int64
			if pe.category == "private_report" {
				if err := store.Query(conn,
					`SELECT coalesce(max(version), 0) FROM files
					  WHERE game_id = ?1 AND turn_id = ?2 AND position_id = ?3
					    AND category = 'private_report' AND lower(original_name) = ?4`,
					func(stmt *sqlite.Stmt) error { maxVersion = stmt.ColumnInt64(0); return nil },
					gameID, turnID, pe.positionID, strings.ToLower(pe.filename)); err != nil {
					return err
				}
			} else {
				if err := store.Query(conn,
					`SELECT coalesce(max(version), 0) FROM files
					  WHERE game_id = ?1 AND turn_id = ?2 AND position_id IS NULL
					    AND category = 'shared_report' AND lower(original_name) = ?3`,
					func(stmt *sqlite.Stmt) error { maxVersion = stmt.ColumnInt64(0); return nil },
					gameID, turnID, strings.ToLower(pe.filename)); err != nil {
					return err
				}
			}

			bm := written[i]
			if err := store.Exec(conn,
				`INSERT INTO files (
					game_id, turn_id, position_id, category, uploaded_by,
					storage_key, original_name, content_type, size_bytes, sha256,
					version, created_at
				) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12)`,
				gameID, turnID, nullableID(pe.positionID), pe.category, actorID,
				bm.StorageKey, pe.filename, bm.ContentType, bm.SizeBytes, bm.SHA256,
				maxVersion+1, txNow.Unix()); err != nil {
				return err
			}
			if pe.category == "private_report" {
				summary.PrivateFiles++
				recipients[pe.positionID] = struct{}{}
			} else {
				summary.SharedFiles++
			}
		}
		summary.Recipients = len(recipients)
		return audit(conn, txNow, actorID, gameID, "report.import", "turn", turnID, map[string]any{
			"turn_id":       turnID,
			"private_files": summary.PrivateFiles,
			"shared_files":  summary.SharedFiles,
			"recipients":    summary.Recipients,
		})
	})
	if err != nil {
		removeWritten()
		return ImportSummary{}, err
	}

	_ = os.Remove(metaPath)
	_ = os.Remove(zipPath)
	return summary, nil
}

// ImportReportZIP validates a report ZIP archive for a locked turn and, unless
// dryRun is true, atomically stages all files in one operation (for API/CLI
// callers). If validation finds issues, preview.Issues is non-empty and no
// files are staged.
func (s *Service) ImportReportZIP(ctx context.Context, actorID, gameID, turnID int64, r io.Reader, dryRun bool) (ImportPreview, ImportSummary, error) {
	preview, err := s.PreviewReportZIP(ctx, actorID, gameID, turnID, r)
	if err != nil {
		return ImportPreview{}, ImportSummary{}, err
	}
	if len(preview.Issues) > 0 {
		return preview, ImportSummary{}, nil
	}
	if dryRun {
		_ = s.CancelReportImport(ctx, actorID, gameID, turnID, preview.Token)
		preview.Token = ""
		return preview, ImportSummary{}, nil
	}
	summary, err := s.ConfirmReportImport(ctx, actorID, gameID, turnID, preview.Token)
	if err != nil {
		_ = s.CancelReportImport(ctx, actorID, gameID, turnID, preview.Token)
		return preview, ImportSummary{}, err
	}
	preview.Token = ""
	return preview, summary, nil
}

// CancelReportImport discards a pending previewed ZIP import.
func (s *Service) CancelReportImport(ctx context.Context, actorID, gameID, turnID int64, token string) error {
	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		_, err := requireGMTurn(conn, actorID, gameID, turnID)
		return err
	}); err != nil {
		return err
	}
	if !validImportToken(token) {
		return nil
	}
	dir := s.importsDir()
	metaPath := filepath.Join(dir, token+".json")
	zipPath := filepath.Join(dir, token+".zip")
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		return nil
	}
	var meta pendingImportMeta
	if json.Unmarshal(rawMeta, &meta) == nil &&
		meta.GameID == gameID && meta.TurnID == turnID && meta.ActorID == actorID {
		_ = os.Remove(metaPath)
		_ = os.Remove(zipPath)
	}
	return nil
}

// StageReports stages one or more individual report files on a locked turn.
// positionID == 0 stages shared reports; positionID > 0 stages private reports
// for that active position. Uploading a filename already staged for the same
// recipient replaces the prior staged file.
func (s *Service) StageReports(ctx context.Context, actorID, gameID, turnID, positionID int64, uploads []UploadInput) (StageResult, error) {
	if len(uploads) == 0 {
		return StageResult{}, ErrNoFiles
	}
	if len(uploads) > s.maxFilesPerUpload {
		return StageResult{}, ErrTooManyFiles
	}

	cleanNames := make([]string, len(uploads))
	seen := make(map[string]struct{}, len(uploads))
	for i, u := range uploads {
		name, err := sanitizeFilename(u.Filename)
		if err != nil {
			return StageResult{}, err
		}
		k := strings.ToLower(name)
		if _, dup := seen[k]; dup {
			return StageResult{}, ErrDuplicateFilename
		}
		seen[k] = struct{}{}
		cleanNames[i] = name
	}

	category := "shared_report"
	if positionID > 0 {
		category = "private_report"
	}

	checkTarget := func(conn *sqlite.Conn) error {
		info, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		if !info.gameActive {
			return ErrGameArchived
		}
		if info.turnState != "locked" {
			return ErrTurnNotLocked
		}
		if positionID > 0 {
			var ok bool
			if err := store.Query(conn,
				`SELECT 1 FROM positions WHERE id = ?1 AND game_id = ?2 AND status = 'active'`,
				func(stmt *sqlite.Stmt) error { ok = true; return nil },
				positionID, gameID); err != nil {
				return err
			}
			if !ok {
				return ErrInvalidPosition
			}
		}
		return nil
	}

	maxFileBytes := s.maxFileBytes
	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		if err := checkTarget(conn); err != nil {
			return err
		}
		if err := checkGameQuota(conn, gameID, 0); err != nil {
			return err
		}
		maxFileBytes = s.effectiveMaxFileBytesConn(conn)
		return nil
	}); err != nil {
		return StageResult{}, err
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
			return StageResult{}, err
		}
		incomingBytes += bm.SizeBytes
		written = append(written, bm)
	}

	var res StageResult
	err := s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		if err := checkTarget(conn); err != nil {
			return err
		}
		if err := checkGameQuota(conn, gameID, incomingBytes); err != nil {
			return err
		}
		now := s.now().UTC()

		for i, name := range cleanNames {
			lower := strings.ToLower(name)
			var activeID, maxVersion int64
			if positionID > 0 {
				if err := store.Query(conn,
					`SELECT coalesce(max(CASE WHEN published_at IS NULL AND deleted_at IS NULL THEN id END), 0),
					        coalesce(max(version), 0)
					   FROM files
					  WHERE game_id = ?1 AND turn_id = ?2 AND position_id = ?3
					    AND category = 'private_report' AND lower(original_name) = ?4`,
					func(stmt *sqlite.Stmt) error {
						activeID = stmt.ColumnInt64(0)
						maxVersion = stmt.ColumnInt64(1)
						return nil
					}, gameID, turnID, positionID, lower); err != nil {
					return err
				}
			} else {
				if err := store.Query(conn,
					`SELECT coalesce(max(CASE WHEN published_at IS NULL AND deleted_at IS NULL THEN id END), 0),
					        coalesce(max(version), 0)
					   FROM files
					  WHERE game_id = ?1 AND turn_id = ?2 AND position_id IS NULL
					    AND category = 'shared_report' AND lower(original_name) = ?3`,
					func(stmt *sqlite.Stmt) error {
						activeID = stmt.ColumnInt64(0)
						maxVersion = stmt.ColumnInt64(1)
						return nil
					}, gameID, turnID, lower); err != nil {
					return err
				}
			}

			if activeID != 0 {
				if err := store.Exec(conn,
					`UPDATE files SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`,
					now.Unix(), activeID); err != nil {
					return err
				}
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
				) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13)`,
				gameID, turnID, nullableID(positionID), category, actorID,
				bm.StorageKey, name, bm.ContentType, bm.SizeBytes, bm.SHA256,
				maxVersion+1, nullableID(activeID), now.Unix()); err != nil {
				return err
			}
			fileID := conn.LastInsertRowID()
			if err := audit(conn, now, actorID, gameID, "report.stage", "file", fileID, map[string]any{
				"turn_id":     turnID,
				"position_id": positionID,
				"category":    category,
				"filename":    name,
				"sha256":      bm.SHA256,
				"version":     maxVersion + 1,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		removeWritten()
		return StageResult{}, err
	}
	return res, nil
}

// StagedReports lists all currently staged (unpublished) report files for a turn.
func (s *Service) StagedReports(ctx context.Context, actorID, gameID, turnID int64) (StagedReportsView, error) {
	var v StagedReportsView
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		info, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		v.GameID = info.gameID
		v.GameName = info.gameName
		v.GameActive = info.gameActive
		v.TurnID = info.turnID
		v.TurnLabel = info.turnLabel
		v.TurnState = info.turnState

		return store.Query(conn,
			reportSelect+`
			 WHERE f.game_id = ?1 AND f.turn_id = ?2
			   AND f.category IN ('private_report', 'shared_report')
			   AND f.published_at IS NULL AND f.deleted_at IS NULL
			 ORDER BY CASE f.category WHEN 'private_report' THEN 0 ELSE 1 END,
			          coalesce(p.identifier, '') COLLATE NOCASE ASC,
			          f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				r := scanReportFile(stmt)
				if r.IsShared() {
					v.Shared++
				} else {
					v.Private++
				}
				v.Reports = append(v.Reports, r)
				return nil
			}, gameID, turnID)
	})
	return v, err
}

// DeleteStagedReport soft-deletes one staged (unpublished) report while its
// turn is locked.
func (s *Service) DeleteStagedReport(ctx context.Context, actorID, gameID, turnID, fileID int64) error {
	return s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		info, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		if !info.gameActive {
			return ErrGameArchived
		}
		if info.turnState != "locked" {
			return ErrTurnNotLocked
		}

		var origName, category string
		var posID int64
		var found bool
		if err := store.Query(conn,
			`SELECT original_name, category, coalesce(position_id, 0)
			   FROM files
			  WHERE id = ?1 AND game_id = ?2 AND turn_id = ?3
			    AND category IN ('private_report', 'shared_report')
			    AND published_at IS NULL AND deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				origName = stmt.ColumnText(0)
				category = stmt.ColumnText(1)
				posID = stmt.ColumnInt64(2)
				found = true
				return nil
			}, fileID, gameID, turnID); err != nil {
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
		return audit(conn, now, actorID, gameID, "report.staged.delete", "file", fileID, map[string]any{
			"turn_id":     turnID,
			"position_id": posID,
			"category":    category,
			"filename":    origName,
		})
	})
}

// TurnReports lists published reports and superseded correction versions for a
// turn (for gamemasters).
func (s *Service) TurnReports(ctx context.Context, actorID, gameID, turnID int64) (TurnReportsView, error) {
	var v TurnReportsView
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		if _, err := requireGMTurn(conn, actorID, gameID, turnID); err != nil {
			return err
		}

		// Load correction reasons keyed by the newly published replacement file ID
		// AND by the superseded file ID so both can display audit context.
		reasonsByNew := make(map[int64]string)
		if err := store.Query(conn,
			`SELECT coalesce(subject_id, 0), coalesce(detail, '')
			   FROM audit_events
			  WHERE game_id = ?1 AND action = 'report.correct'`,
			func(stmt *sqlite.Stmt) error {
				var payload struct {
					Reason string `json:"reason"`
				}
				if raw := stmt.ColumnText(1); raw != "" {
					_ = json.Unmarshal([]byte(raw), &payload)
				}
				if payload.Reason != "" {
					reasonsByNew[stmt.ColumnInt64(0)] = payload.Reason
				}
				return nil
			}, gameID); err != nil {
			return err
		}

		return store.Query(conn,
			reportSelect+`
			 WHERE f.game_id = ?1 AND f.turn_id = ?2
			   AND f.category IN ('private_report', 'shared_report')
			   AND f.published_at IS NOT NULL
			 ORDER BY f.deleted_at IS NOT NULL,
			          CASE f.category WHEN 'private_report' THEN 0 ELSE 1 END,
			          coalesce(p.identifier, '') COLLATE NOCASE ASC,
			          f.original_name COLLATE NOCASE ASC, f.version DESC, f.id DESC`,
			func(stmt *sqlite.Stmt) error {
				r := scanReportFile(stmt)
				r.CorrectionReason = reasonsByNew[r.ID]
				if r.DeletedAt.IsZero() {
					v.Current = append(v.Current, r)
				} else {
					v.Superseded = append(v.Superseded, r)
				}
				return nil
			}, gameID, turnID)
	})
	return v, err
}

// ReportForCorrection loads a published report for the GM correction form.
func (s *Service) ReportForCorrection(ctx context.Context, actorID, gameID, turnID, fileID int64) (CorrectionView, error) {
	v := CorrectionView{MaxFileBytes: s.maxFileBytes}
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		info, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		v.GameID = info.gameID
		v.GameName = info.gameName
		v.GameActive = info.gameActive
		v.TurnID = info.turnID
		v.TurnLabel = info.turnLabel
		v.TurnState = info.turnState
		v.MaxFileBytes = s.effectiveMaxFileBytesConn(conn)

		var found bool
		if err := store.Query(conn,
			reportSelect+`
			 WHERE f.id = ?1 AND f.game_id = ?2 AND f.turn_id = ?3
			   AND f.category IN ('private_report', 'shared_report')
			   AND f.published_at IS NOT NULL AND f.deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				v.Report = scanReportFile(stmt)
				found = true
				return nil
			}, fileID, gameID, turnID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		return nil
	})
	return v, err
}

// CorrectPublishedReport publishes a versioned replacement for an existing
// published report on a published turn. The previous version is soft-deleted
// and retained on disk, and the reason is recorded in audit_events.
func (s *Service) CorrectPublishedReport(ctx context.Context, actorID, gameID, turnID, fileID int64, upload UploadInput, reason string) (ReportFile, error) {
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		return ReportFile{}, ErrReasonRequired
	}
	if len(reason) > maxReasonLen {
		return ReportFile{}, ErrReasonTooLong
	}
	if upload.Reader == nil {
		return ReportFile{}, ErrNoFiles
	}

	// Pre-check permissions and target report before writing to disk.
	maxFileBytes := s.maxFileBytes
	if err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		info, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		if !info.gameActive {
			return ErrGameArchived
		}
		if info.turnState != "published" {
			return ErrTurnNotPublished
		}
		var found bool
		if err := store.Query(conn,
			`SELECT 1 FROM files
			  WHERE id = ?1 AND game_id = ?2 AND turn_id = ?3
			    AND category IN ('private_report', 'shared_report')
			    AND published_at IS NOT NULL AND deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				found = true
				return nil
			}, fileID, gameID, turnID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if err := checkGameQuota(conn, gameID, 0); err != nil {
			return err
		}
		maxFileBytes = s.effectiveMaxFileBytesConn(conn)
		return nil
	}); err != nil {
		return ReportFile{}, err
	}

	bm, err := s.blobs.Put(upload.Reader, maxFileBytes)
	if err != nil {
		return ReportFile{}, err
	}

	var created ReportFile
	err = s.db.Tx(ctx, func(conn *sqlite.Conn) error {
		info, err := requireGMTurn(conn, actorID, gameID, turnID)
		if err != nil {
			return err
		}
		if !info.gameActive {
			return ErrGameArchived
		}
		if info.turnState != "published" {
			return ErrTurnNotPublished
		}
		if err := checkGameQuota(conn, gameID, bm.SizeBytes); err != nil {
			return err
		}
		var cur ReportFile
		var found bool
		if err := store.Query(conn,
			reportSelect+`
			 WHERE f.id = ?1 AND f.game_id = ?2 AND f.turn_id = ?3
			   AND f.category IN ('private_report', 'shared_report')
			   AND f.published_at IS NOT NULL AND f.deleted_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				cur = scanReportFile(stmt)
				found = true
				return nil
			}, fileID, gameID, turnID); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}

		now := s.now().UTC()
		if err := store.Exec(conn,
			`UPDATE files SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`,
			now.Unix(), cur.ID); err != nil {
			return err
		}

		nextVer := cur.Version + 1
		if err := store.Exec(conn,
			`INSERT INTO files (
				game_id, turn_id, position_id, category, uploaded_by,
				storage_key, original_name, content_type, size_bytes, sha256,
				version, replaces_file_id, created_at, published_at
			) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?13)`,
			gameID, turnID, nullableID(cur.PositionID), cur.Category, actorID,
			bm.StorageKey, cur.OriginalName, bm.ContentType, bm.SizeBytes, bm.SHA256,
			nextVer, cur.ID, now.Unix()); err != nil {
			return err
		}
		newID := conn.LastInsertRowID()

		if err := audit(conn, now, actorID, gameID, "report.correct", "file", newID, map[string]any{
			"turn_id":          turnID,
			"position_id":      cur.PositionID,
			"category":         cur.Category,
			"filename":         cur.OriginalName,
			"replaces_file_id": cur.ID,
			"version":          nextVer,
			"sha256":           bm.SHA256,
			"reason":           reason,
		}); err != nil {
			return err
		}

		created = cur
		created.ID = newID
		created.ContentType = bm.ContentType
		created.SizeBytes = bm.SizeBytes
		created.SHA256 = bm.SHA256
		created.Version = nextVer
		created.ReplacesFileID = cur.ID
		created.UploadedBy = actorID
		created.CreatedAt = now
		created.PublishedAt = now
		created.CorrectionReason = reason
		return nil
	})
	if err != nil {
		_ = s.blobs.Remove(bm.StorageKey)
		return ReportFile{}, err
	}
	return created, nil
}

// PlayerLatestReports returns the latest published/archived turn's reports
// visible to an active player in gameID (shared reports + private reports for
// their currently controlled positions), or nil if no published reports exist.
func (s *Service) PlayerLatestReports(ctx context.Context, actorID, gameID int64) (*PlayerReportsView, error) {
	var out *PlayerReportsView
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
		if retired {
			return nil
		}

		// Find the most recent published/archived turn that has at least one
		// published report visible to this player.
		var view PlayerReportsView
		var found bool
		if err := store.Query(conn,
			`SELECT t.id, t.label, t.state, coalesce(t.published_at, 0)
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
				view = PlayerReportsView{
					TurnID:      stmt.ColumnInt64(0),
					TurnLabel:   stmt.ColumnText(1),
					TurnState:   stmt.ColumnText(2),
					PublishedAt: unix(stmt.ColumnInt64(3)),
				}
				found = true
				return nil
			}, gameID, membershipID); err != nil {
			return err
		}
		if !found {
			return nil
		}

		if err := store.Query(conn,
			reportSelect+`
			 WHERE f.game_id = ?1 AND f.turn_id = ?2
			   AND f.published_at IS NOT NULL
			   AND f.deleted_at IS NULL
			   AND f.hidden_at IS NULL
			   AND (
			       f.category = 'shared_report'
			       OR (f.category = 'private_report' AND EXISTS (
			           SELECT 1 FROM position_assignments pa
			            WHERE pa.game_id = f.game_id
			              AND pa.position_id = f.position_id
			              AND pa.membership_id = ?3
			              AND pa.ended_at IS NULL
			       ))
			   )
			 ORDER BY CASE f.category WHEN 'private_report' THEN 0 ELSE 1 END,
			          coalesce(p.identifier, '') COLLATE NOCASE ASC,
			          f.original_name COLLATE NOCASE ASC, f.id ASC`,
			func(stmt *sqlite.Stmt) error {
				view.Reports = append(view.Reports, scanReportFile(stmt))
				return nil
			}, gameID, view.TurnID, membershipID); err != nil {
			return err
		}
		out = &view
		return nil
	})
	return out, err
}

// PlayerHistoricalReports returns read-only published reports visible to a
// retired player from before their retirement.
func (s *Service) PlayerHistoricalReports(ctx context.Context, actorID, gameID int64) ([]HistoricalReport, error) {
	var list []HistoricalReport
	err := s.db.Do(ctx, func(conn *sqlite.Conn) error {
		var membershipID int64
		var retiredAt int64
		if err := store.Query(conn,
			`SELECT id, coalesce(retired_at, 0) FROM memberships
			  WHERE game_id = ?1 AND account_id = ?2 AND role = 'player'`,
			func(stmt *sqlite.Stmt) error {
				membershipID = stmt.ColumnInt64(0)
				retiredAt = stmt.ColumnInt64(1)
				return nil
			}, gameID, actorID); err != nil {
			return err
		}
		if membershipID == 0 {
			return ErrForbidden
		}

		return store.Query(conn,
			`SELECT DISTINCT f.id, f.game_id, f.turn_id, coalesce(f.position_id, 0),
			        coalesce(p.identifier, ''), coalesce(p.display_name, ''),
			        f.category, f.original_name, f.content_type, f.size_bytes,
			        f.sha256, f.version, coalesce(f.replaces_file_id, 0),
			        f.uploaded_by, a.display_name, f.created_at,
			        coalesce(f.published_at, 0), coalesce(f.deleted_at, 0),
			        t.label, t.state, coalesce(t.published_at, 0), t.sequence
			   FROM files f
			   JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			   JOIN accounts a ON a.id = f.uploaded_by
			   LEFT JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id
			  WHERE f.game_id = ?1
			    AND t.state IN ('published', 'archived')
			    AND f.published_at IS NOT NULL
			    AND f.deleted_at IS NULL
			    AND f.hidden_at IS NULL
			    AND (
			        (f.category = 'shared_report' AND (?3 = 0 OR coalesce(t.published_at, f.published_at) <= ?3))
			        OR (f.category = 'private_report' AND EXISTS (
			            SELECT 1 FROM position_assignments pa
			             WHERE pa.game_id = f.game_id
			               AND pa.position_id = f.position_id
			               AND pa.membership_id = ?2
			               AND pa.assigned_at <= coalesce(t.published_at, f.published_at)
			               AND (pa.ended_at IS NULL OR coalesce(t.published_at, f.published_at) <= pa.ended_at)
			        ))
			    )
			  ORDER BY t.sequence DESC,
			           CASE f.category WHEN 'private_report' THEN 0 ELSE 1 END,
			           coalesce(p.identifier, '') COLLATE NOCASE ASC,
			           f.original_name COLLATE NOCASE ASC`,
			func(stmt *sqlite.Stmt) error {
				r := scanReportFile(stmt)
				list = append(list, HistoricalReport{
					TurnID:      r.TurnID,
					TurnLabel:   stmt.ColumnText(18),
					TurnState:   stmt.ColumnText(19),
					PublishedAt: unix(stmt.ColumnInt64(20)),
					Report:      r,
				})
				return nil
			}, gameID, membershipID, retiredAt)
	})
	return list, err
}

// OpenPlayerReport authorizes actorID to download published report fileID in
// gameID and opens its blob from disk. Staged (unpublished) reports are never
// returned to players.
func (s *Service) OpenPlayerReport(ctx context.Context, actorID, gameID, fileID int64) (DownloadFile, *os.File, error) {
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

		var category, storageKey, turnState string
		var publishedAt int64
		var found bool
		if err := store.Query(conn,
			`SELECT f.id, f.game_id, f.turn_id, coalesce(f.position_id, 0), f.original_name,
			        f.content_type, f.size_bytes, f.sha256, f.version,
			        coalesce(f.replaces_file_id, 0), f.uploaded_by, a.display_name,
			        f.created_at, f.present_at_lock, coalesce(f.deleted_at, 0),
			        f.category, f.storage_key, coalesce(t.published_at, f.published_at, 0), t.state
			   FROM files f
			   JOIN turns t ON t.id = f.turn_id AND t.game_id = f.game_id
			   JOIN accounts a ON a.id = f.uploaded_by
			  WHERE f.id = ?1 AND f.game_id = ?2
			    AND f.category IN ('private_report', 'shared_report')
			    AND f.published_at IS NOT NULL
			    AND f.deleted_at IS NULL
			    AND f.hidden_at IS NULL`,
			func(stmt *sqlite.Stmt) error {
				dl.File = scanOrderFile(stmt)
				category = stmt.ColumnText(15)
				storageKey = stmt.ColumnText(16)
				publishedAt = stmt.ColumnInt64(17)
				turnState = stmt.ColumnText(18)
				found = true
				return nil
			}, fileID, gameID); err != nil {
			return err
		}
		if !found || (turnState != "published" && turnState != "archived") {
			return ErrNotFound
		}

		var authorized bool
		switch category {
		case "shared_report":
			if !retired || retiredAt == 0 || publishedAt <= retiredAt {
				authorized = true
			}
		case "private_report":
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
				if err := store.Query(conn,
					`SELECT 1 FROM position_assignments
					  WHERE game_id = ?1 AND position_id = ?2
					    AND membership_id = ?3
					    AND assigned_at <= ?4
					    AND (ended_at IS NULL OR ?4 <= ended_at)`,
					func(stmt *sqlite.Stmt) error { authorized = true; return nil },
					gameID, dl.File.PositionID, membershipID, publishedAt); err != nil {
					return err
				}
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
	fh, err := s.blobs.Open(dl.StorageKey)
	if err != nil {
		return DownloadFile{}, nil, err
	}
	return dl, fh, nil
}

const reportSelect = `
	SELECT f.id, f.game_id, f.turn_id, coalesce(f.position_id, 0),
	       coalesce(p.identifier, ''), coalesce(p.display_name, ''),
	       f.category, f.original_name, f.content_type, f.size_bytes,
	       f.sha256, f.version, coalesce(f.replaces_file_id, 0),
	       f.uploaded_by, a.display_name, f.created_at,
	       coalesce(f.published_at, 0), coalesce(f.deleted_at, 0)
	  FROM files f
	  JOIN accounts a ON a.id = f.uploaded_by
	  LEFT JOIN positions p ON p.id = f.position_id AND p.game_id = f.game_id`

func scanReportFile(stmt *sqlite.Stmt) ReportFile {
	return ReportFile{
		ID:                  stmt.ColumnInt64(0),
		GameID:              stmt.ColumnInt64(1),
		TurnID:              stmt.ColumnInt64(2),
		PositionID:          stmt.ColumnInt64(3),
		PositionIdentifier:  stmt.ColumnText(4),
		PositionDisplayName: stmt.ColumnText(5),
		Category:            stmt.ColumnText(6),
		OriginalName:        stmt.ColumnText(7),
		ContentType:         stmt.ColumnText(8),
		SizeBytes:           stmt.ColumnInt64(9),
		SHA256:              stmt.ColumnText(10),
		Version:             stmt.ColumnInt64(11),
		ReplacesFileID:      stmt.ColumnInt64(12),
		UploadedBy:          stmt.ColumnInt64(13),
		UploadedByName:      stmt.ColumnText(14),
		CreatedAt:           unix(stmt.ColumnInt64(15)),
		PublishedAt:         unix(stmt.ColumnInt64(16)),
		DeletedAt:           unix(stmt.ColumnInt64(17)),
	}
}
