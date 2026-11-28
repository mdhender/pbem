// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package backup implements consistent, verified backups and restores of the
// SQLite database and local blob store (goals.md §10, §12 milestone 8).
//
// Consistency is achieved by snapshotting the live WAL database via SQLite's
// VACUUM INTO, then querying the snapshot itself for every non-purged blob
// storage key. Because stored blobs are immutable once written, the resulting
// archive contains a point-in-time consistent database and the exact set of
// blobs it references, each verified against its recorded SHA-256 digest.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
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

	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"

	"github.com/mdhender/pbem/internal/cerrs"
	"github.com/mdhender/pbem/internal/store"
)

const (
	// FormatVersion is the backup archive format version.
	FormatVersion = 1

	// BackupFilePrefix and BackupFileSuffix identify generated backup archives
	// in a backup directory.
	BackupFilePrefix = "pbem-backup-"
	BackupFileSuffix = ".tar.gz"

	ErrInvalidBackup = cerrs.Error("backup archive is invalid or corrupted")
	ErrTargetExists  = cerrs.Error("restore target already exists; pass -force to overwrite")
)

// Manifest describes the contents and integrity checksums of a backup archive.
type Manifest struct {
	FormatVersion  int            `json:"format_version"`
	CreatedAt      time.Time      `json:"created_at"`
	AppVersion     string         `json:"app_version"`
	DatabaseBytes  int64          `json:"database_bytes"`
	DatabaseSHA256 string         `json:"database_sha256"`
	FileCount      int            `json:"file_count"`
	TotalFileBytes int64          `json:"total_file_bytes"`
	Files          []ManifestFile `json:"files"`
}

// ManifestFile records one non-purged blob included in the backup archive.
type ManifestFile struct {
	StorageKey string `json:"storage_key"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
}

// DefaultArchiveName returns a UTC timestamped backup filename.
func DefaultArchiveName(now time.Time) string {
	return BackupFilePrefix + now.UTC().Format("20060102-150405Z") + BackupFileSuffix
}

func validStorageKey(key string) bool {
	if len(key) < 32 || len(key) > 64 {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func blobPath(filesDir, key string) string {
	return filepath.Join(filesDir, key[:2], key)
}

func archiveBlobName(key string) string {
	return "files/" + key[:2] + "/" + key
}

// Create writes a consistent, verified .tar.gz backup of db and filesDir to
// outPath, and records a backup.create event in audit_events.
func Create(ctx context.Context, db *store.Store, filesDir, outPath, appVersion string) (Manifest, error) {
	now := time.Now().UTC()

	tmpDir, err := os.MkdirTemp("", "pbem-backup-*")
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// 1. Consistent single-file SQLite snapshot via VACUUM INTO.
	snapPath := filepath.Join(tmpDir, "pbem.db")
	if err := db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn, `VACUUM INTO ?1`, snapPath)
	}); err != nil {
		return Manifest{}, fmt.Errorf("backup: snapshot database: %w", err)
	}

	// 2. Query the snapshot itself for every non-purged blob it references.
	snapFiles, err := queryReferencedFiles(snapPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: read snapshot metadata: %w", err)
	}

	dbSize, dbSHA, err := hashFile(snapPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: hash snapshot database: %w", err)
	}

	manifest := Manifest{
		FormatVersion:  FormatVersion,
		CreatedAt:      now,
		AppVersion:     appVersion,
		DatabaseBytes:  dbSize,
		DatabaseSHA256: dbSHA,
		FileCount:      len(snapFiles),
		Files:          snapFiles,
	}
	for _, f := range snapFiles {
		manifest.TotalFileBytes += f.SizeBytes
	}

	// 3. Stream pbem.db, every verified blob, and manifest.json into a temp
	// archive next to outPath, then rename atomically into place.
	outDir := filepath.Dir(outPath)
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return Manifest{}, fmt.Errorf("backup: create output dir: %w", err)
	}
	tmpOut, err := os.CreateTemp(outDir, ".pbem-backup-*.tmp")
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: create temp archive: %w", err)
	}
	tmpOutPath := tmpOut.Name()
	cleanup := func() {
		_ = tmpOut.Close()
		_ = os.Remove(tmpOutPath)
	}

	gw := gzip.NewWriter(tmpOut)
	tw := tar.NewWriter(gw)

	if err := writeTarFile(tw, "pbem.db", snapPath, dbSize, dbSHA, now); err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: write database: %w", err)
	}

	for _, mf := range snapFiles {
		if !validStorageKey(mf.StorageKey) {
			cleanup()
			return Manifest{}, fmt.Errorf("backup: invalid storage key %q in database", mf.StorageKey)
		}
		src := blobPath(filesDir, mf.StorageKey)
		if err := writeTarFile(tw, archiveBlobName(mf.StorageKey), src, mf.SizeBytes, mf.SHA256, now); err != nil {
			cleanup()
			return Manifest{}, fmt.Errorf("backup: write blob %s: %w", mf.StorageKey, err)
		}
	}

	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: marshal manifest: %w", err)
	}
	rawManifest = append(rawManifest, '\n')
	if err := tw.WriteHeader(&tar.Header{
		Name:    "manifest.json",
		Mode:    0o640,
		Size:    int64(len(rawManifest)),
		ModTime: now,
	}); err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: write manifest header: %w", err)
	}
	if _, err := tw.Write(rawManifest); err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: write manifest: %w", err)
	}

	if err := tw.Close(); err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: close tar: %w", err)
	}
	if err := gw.Close(); err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: close gzip: %w", err)
	}
	if err := tmpOut.Chmod(0o600); err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: chmod archive: %w", err)
	}
	if err := tmpOut.Sync(); err != nil {
		cleanup()
		return Manifest{}, fmt.Errorf("backup: sync archive: %w", err)
	}
	if err := tmpOut.Close(); err != nil {
		_ = os.Remove(tmpOutPath)
		return Manifest{}, fmt.Errorf("backup: close archive: %w", err)
	}
	if err := os.Rename(tmpOutPath, outPath); err != nil {
		_ = os.Remove(tmpOutPath)
		return Manifest{}, fmt.Errorf("backup: move archive into place: %w", err)
	}

	// Record backup creation in audit_events (best-effort on live DB).
	detail, _ := json.Marshal(map[string]any{
		"archive":          filepath.Base(outPath),
		"database_bytes":   manifest.DatabaseBytes,
		"file_count":       manifest.FileCount,
		"total_file_bytes": manifest.TotalFileBytes,
	})
	_ = db.Tx(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn,
			`INSERT INTO audit_events (occurred_at, actor_account_id, game_id, action, subject_type, subject_id, detail)
			 VALUES (?1, NULL, NULL, 'backup.create', 'backup', NULL, ?2)`,
			now.Unix(), string(detail))
	})

	return manifest, nil
}

// Verify inspects archivePath, verifies manifest.json, database SHA-256 and
// SQLite integrity_check, and verifies every blob referenced by the snapshot
// database is present in the archive with matching size and SHA-256 digest.
func Verify(ctx context.Context, archivePath string) (Manifest, error) {
	tmpDir, err := os.MkdirTemp("", "pbem-verify-*")
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	return verifyAndExtract(ctx, archivePath, tmpDir, false)
}

// Restore verifies archivePath and extracts its database and blob files to
// dbPath and filesDir. Unless force is true, it refuses to overwrite an
// existing database file or non-empty files directory.
func Restore(ctx context.Context, archivePath, dbPath, filesDir string, force bool) (Manifest, error) {
	if !force {
		if _, err := os.Stat(dbPath); err == nil {
			return Manifest{}, ErrTargetExists
		} else if !errors.Is(err, os.ErrNotExist) {
			return Manifest{}, err
		}
		if entries, err := os.ReadDir(filesDir); err == nil && len(entries) > 0 {
			return Manifest{}, ErrTargetExists
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Manifest{}, err
		}
	}

	tmpDir, err := os.MkdirTemp("", "pbem-restore-*")
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	manifest, err := verifyAndExtract(ctx, archivePath, tmpDir, true)
	if err != nil {
		return Manifest{}, err
	}

	// Place database atomically.
	dbDir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		return Manifest{}, fmt.Errorf("backup: create db dir: %w", err)
	}
	if err := copyFileAtomic(filepath.Join(tmpDir, "pbem.db"), dbPath, 0o640); err != nil {
		return Manifest{}, fmt.Errorf("backup: install database: %w", err)
	}
	if force {
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
	}

	// Place every verified blob into filesDir.
	if err := os.MkdirAll(filesDir, 0o750); err != nil {
		return Manifest{}, fmt.Errorf("backup: create files dir: %w", err)
	}
	for _, mf := range manifest.Files {
		src := filepath.Join(tmpDir, "files", mf.StorageKey[:2], mf.StorageKey)
		dst := blobPath(filesDir, mf.StorageKey)
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return Manifest{}, fmt.Errorf("backup: create shard dir: %w", err)
		}
		if err := copyFileAtomic(src, dst, 0o640); err != nil {
			return Manifest{}, fmt.Errorf("backup: install blob %s: %w", mf.StorageKey, err)
		}
	}

	return manifest, nil
}

// Prune removes the oldest pbem-backup-*.tar.gz files in dir, keeping at most
// keep archives. It returns the basenames of removed files.
func Prune(dir string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var backups []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, BackupFilePrefix) && strings.HasSuffix(name, BackupFileSuffix) {
			backups = append(backups, name)
		}
	}
	slices.Sort(backups)
	if len(backups) <= keep {
		return nil, nil
	}
	toRemove := backups[:len(backups)-keep]
	var removed []string
	for _, name := range toRemove {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return removed, err
		}
		removed = append(removed, name)
	}
	return removed, nil
}

func verifyAndExtract(ctx context.Context, archivePath, tmpDir string, extractBlobs bool) (Manifest, error) {
	fh, err := os.Open(archivePath)
	if err != nil {
		return Manifest{}, err
	}
	defer func() { _ = fh.Close() }()

	gr, err := gzip.NewReader(fh)
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: not a valid gzip stream: %v", ErrInvalidBackup, err)
	}
	defer func() { _ = gr.Close() }()

	tr := tar.NewReader(gr)
	type seenBlob struct {
		size int64
		sha  string
	}
	blobs := make(map[string]seenBlob)
	var hasDB, hasManifest bool
	var gotDBSize int64
	var gotDBSHA string
	var manifest Manifest

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("%w: read tar: %v", ErrInvalidBackup, err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return Manifest{}, fmt.Errorf("%w: unexpected non-regular entry %q", ErrInvalidBackup, hdr.Name)
		}
		name := hdr.Name
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.ContainsRune(name, '\\') {
			return Manifest{}, fmt.Errorf("%w: unsafe path %q", ErrInvalidBackup, name)
		}

		switch {
		case name == "pbem.db":
			if hasDB {
				return Manifest{}, fmt.Errorf("%w: duplicate pbem.db entry", ErrInvalidBackup)
			}
			hasDB = true
			dst := filepath.Join(tmpDir, "pbem.db")
			n, sha, err := streamToFileAndHash(tr, dst, 0o600)
			if err != nil {
				return Manifest{}, fmt.Errorf("%w: extract pbem.db: %v", ErrInvalidBackup, err)
			}
			gotDBSize, gotDBSHA = n, sha

		case name == "manifest.json":
			if hasManifest {
				return Manifest{}, fmt.Errorf("%w: duplicate manifest.json entry", ErrInvalidBackup)
			}
			hasManifest = true
			raw, err := io.ReadAll(io.LimitReader(tr, 32<<20))
			if err != nil {
				return Manifest{}, fmt.Errorf("%w: read manifest.json: %v", ErrInvalidBackup, err)
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				return Manifest{}, fmt.Errorf("%w: parse manifest.json: %v", ErrInvalidBackup, err)
			}

		case strings.HasPrefix(name, "files/"):
			parts := strings.Split(name, "/")
			if len(parts) != 3 || !validStorageKey(parts[2]) || parts[1] != parts[2][:2] {
				return Manifest{}, fmt.Errorf("%w: invalid blob path %q", ErrInvalidBackup, name)
			}
			key := parts[2]
			if _, dup := blobs[key]; dup {
				return Manifest{}, fmt.Errorf("%w: duplicate blob %s", ErrInvalidBackup, key)
			}
			var n int64
			var sha string
			if extractBlobs {
				dst := filepath.Join(tmpDir, "files", key[:2], key)
				if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
					return Manifest{}, err
				}
				n, sha, err = streamToFileAndHash(tr, dst, 0o600)
			} else {
				n, sha, err = hashStream(tr)
			}
			if err != nil {
				return Manifest{}, fmt.Errorf("%w: read blob %s: %v", ErrInvalidBackup, key, err)
			}
			blobs[key] = seenBlob{size: n, sha: sha}

		default:
			return Manifest{}, fmt.Errorf("%w: unexpected entry %q", ErrInvalidBackup, name)
		}
	}

	if !hasDB || !hasManifest {
		return Manifest{}, fmt.Errorf("%w: missing pbem.db or manifest.json", ErrInvalidBackup)
	}
	if manifest.FormatVersion != FormatVersion {
		return Manifest{}, fmt.Errorf("%w: unsupported format version %d", ErrInvalidBackup, manifest.FormatVersion)
	}
	if gotDBSize != manifest.DatabaseBytes || gotDBSHA != manifest.DatabaseSHA256 {
		return Manifest{}, fmt.Errorf("%w: pbem.db checksum or size mismatch", ErrInvalidBackup)
	}

	// Verify SQLite integrity and cross-check every non-purged blob row.
	snapPath := filepath.Join(tmpDir, "pbem.db")
	if err := checkSQLiteIntegrity(ctx, snapPath); err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrInvalidBackup, err)
	}
	dbFiles, err := queryReferencedFiles(snapPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: read database files table: %v", ErrInvalidBackup, err)
	}
	if len(dbFiles) != len(blobs) || len(dbFiles) != manifest.FileCount || len(dbFiles) != len(manifest.Files) {
		return Manifest{}, fmt.Errorf("%w: file count mismatch (db=%d archive=%d manifest=%d)",
			ErrInvalidBackup, len(dbFiles), len(blobs), manifest.FileCount)
	}
	for i, df := range dbFiles {
		mf := manifest.Files[i]
		if df != mf {
			return Manifest{}, fmt.Errorf("%w: manifest mismatch for blob %s", ErrInvalidBackup, df.StorageKey)
		}
		sb, ok := blobs[df.StorageKey]
		if !ok {
			return Manifest{}, fmt.Errorf("%w: missing blob %s", ErrInvalidBackup, df.StorageKey)
		}
		if sb.size != df.SizeBytes || sb.sha != df.SHA256 {
			return Manifest{}, fmt.Errorf("%w: checksum or size mismatch for blob %s", ErrInvalidBackup, df.StorageKey)
		}
	}

	return manifest, nil
}

func queryReferencedFiles(dbPath string) ([]ManifestFile, error) {
	conn, err := sqlite.OpenConn(dbPath, sqlite.OpenReadOnly)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	var list []ManifestFile
	err = sqlitex.Execute(conn,
		`SELECT storage_key, size_bytes, sha256
		   FROM files
		  WHERE purged_at IS NULL
		  ORDER BY id ASC`,
		&sqlitex.ExecOptions{ResultFunc: func(stmt *sqlite.Stmt) error {
			list = append(list, ManifestFile{
				StorageKey: stmt.ColumnText(0),
				SizeBytes:  stmt.ColumnInt64(1),
				SHA256:     stmt.ColumnText(2),
			})
			return nil
		}})
	return list, err
}

func checkSQLiteIntegrity(ctx context.Context, dbPath string) error {
	conn, err := sqlite.OpenConn(dbPath, sqlite.OpenReadOnly)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	conn.SetInterrupt(ctx.Done())

	var results []string
	if err := sqlitex.Execute(conn, `PRAGMA integrity_check`, &sqlitex.ExecOptions{
		ResultFunc: func(stmt *sqlite.Stmt) error {
			results = append(results, stmt.ColumnText(0))
			return nil
		},
	}); err != nil {
		return err
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("sqlite integrity_check failed: %v", results)
	}
	return nil
}

func writeTarFile(tw *tar.Writer, tarName, srcPath string, wantSize int64, wantSHA string, modTime time.Time) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != wantSize {
		return fmt.Errorf("size mismatch on disk: got %d, want %d", st.Size(), wantSize)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:    tarName,
		Mode:    0o640,
		Size:    wantSize,
		ModTime: modTime,
	}); err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(tw, io.TeeReader(f, h))
	if err != nil {
		return err
	}
	if n != wantSize {
		return fmt.Errorf("short write: wrote %d, want %d", n, wantSize)
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != wantSHA {
		return fmt.Errorf("sha256 mismatch on disk: got %s, want %s", gotSHA, wantSHA)
	}
	return nil
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = f.Close() }()
	return hashStream(f)
}

func hashStream(r io.Reader) (int64, string, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func streamToFileAndHash(r io.Reader, dst string, mode os.FileMode) (int64, string, error) {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(f, io.TeeReader(r, h))
	if err != nil {
		_ = f.Close()
		return 0, "", err
	}
	if err := f.Close(); err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".restore-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := io.Copy(tmp, in); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
