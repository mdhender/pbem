// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/admin"
	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/membership"
	"github.com/mdhender/pbem/internal/store"
	"github.com/mdhender/pbem/internal/turns"
)

func TestCreateVerifyRestoreAndPrune(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dbPath := filepath.Join(root, "pbem.db")
	filesDir := filepath.Join(root, "files")

	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	authSvc := auth.New(db, mail.Disabled{}, "https://pbem.example.com")
	adminSvc := admin.New(db)
	memberSvc := membership.New(db, mail.Disabled{}, "https://pbem.example.com")
	turnSvc := turns.New(db)
	fileSvc := files.New(db, filesDir)

	// Bootstrap admin + game + GM + turn + resource.
	link, err := authSvc.CreateSiteInvitation(ctx, auth.NewSiteInvitation{
		Email: "admin@example.com", SiteRole: auth.RoleAdministrator,
	})
	if err != nil {
		t.Fatal(err)
	}
	tok := link[strings.LastIndex(link, "=")+1:]
	sess, err := authSvc.AcceptNewAccount(ctx, tok, "Admin", "password123", "test")
	if err != nil {
		t.Fatal(err)
	}
	acct, _, err := authSvc.Authenticate(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}

	gameID, err := adminSvc.CreateGame(ctx, acct.ID, admin.GameInput{Name: "Olympia", Slug: "olympia"})
	if err != nil {
		t.Fatal(err)
	}
	if err := adminSvc.AssignGamemaster(ctx, acct.ID, gameID, acct.Email); err != nil {
		t.Fatal(err)
	}
	_, err = turnSvc.CreateTurn(ctx, acct.ID, gameID, turns.TurnInput{Label: "1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = memberSvc.CreatePosition(ctx, acct.ID, gameID, membership.PositionInput{Identifier: "104", DisplayName: "Westmarch"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fileSvc.UploadGameContent(ctx, acct.ID, gameID, files.CategoryResource, []files.UploadInput{
		{Filename: "rules.txt", Reader: strings.NewReader("Official game rules v1")},
	}); err != nil {
		t.Fatal(err)
	}
	// Upload a second resource, soft-delete it, and purge it (with 0-day retention) so
	// we verify purged files are excluded cleanly from backups.
	if _, err := fileSvc.UploadGameContent(ctx, acct.ID, gameID, files.CategoryResource, []files.UploadInput{
		{Filename: "obsolete.txt", Reader: strings.NewReader("to be purged")},
	}); err != nil {
		t.Fatal(err)
	}
	content, err := fileSvc.GMContent(ctx, acct.ID, gameID)
	if err != nil {
		t.Fatal(err)
	}
	for _, gf := range content.Resources {
		if gf.OriginalName == "obsolete.txt" {
			if err := fileSvc.DeleteGameContent(ctx, acct.ID, gameID, files.CategoryResource, gf.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := adminSvc.UpdateStorageSettings(ctx, acct.ID, admin.StorageSettingsInput{
		MaxUploadMB: 10, DefaultGameQuotaMB: 100, DeletedFileRetentionDays: 0,
	}); err != nil {
		t.Fatal(err)
	}
	pr, err := fileSvc.PurgeDeletedFiles(ctx, acct.ID, false)
	if err != nil || pr.PurgedFiles != 1 {
		t.Fatalf("purge = %+v, %v", pr, err)
	}

	// Create backup while DB is open.
	backupDir := filepath.Join(root, "backups")
	outPath := filepath.Join(backupDir, DefaultArchiveName(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)))
	m, err := Create(ctx, db, filesDir, outPath, "0.10.0-alpha")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if m.FileCount != 1 || m.DatabaseBytes == 0 || m.DatabaseSHA256 == "" {
		t.Fatalf("unexpected manifest: %+v", m)
	}

	// Audit event recorded on live DB.
	var auditCount int64
	if err := db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn, `SELECT count(*) FROM audit_events WHERE action = 'backup.create'`,
			func(stmt *sqlite.Stmt) error { auditCount = stmt.ColumnInt64(0); return nil })
	}); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Errorf("backup.create audit count = %d, want 1", auditCount)
	}

	// Verify succeeds.
	vm, err := Verify(ctx, outPath)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if vm.DatabaseSHA256 != m.DatabaseSHA256 || vm.FileCount != 1 {
		t.Fatalf("verified manifest mismatch: %+v vs %+v", vm, m)
	}

	// Restore to a fresh location.
	restoreRoot := t.TempDir()
	restoreDB := filepath.Join(restoreRoot, "pbem.db")
	restoreFiles := filepath.Join(restoreRoot, "files")
	if _, err := Restore(ctx, outPath, restoreDB, restoreFiles, false); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Refuses to overwrite without -force.
	if _, err := Restore(ctx, outPath, restoreDB, restoreFiles, false); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("Restore without force = %v, want ErrTargetExists", err)
	}
	// Overwrites cleanly with -force.
	if _, err := Restore(ctx, outPath, restoreDB, restoreFiles, true); err != nil {
		t.Fatalf("Restore with force: %v", err)
	}

	// Open restored DB and download the restored resource via files.Service.
	rdb, err := store.Open(ctx, restoreDB)
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer func() { _ = rdb.Close() }()
	rfiles := files.New(rdb, restoreFiles)
	rc, err := rfiles.GMContent(ctx, acct.ID, gameID)
	if err != nil || len(rc.Resources) != 1 || rc.Resources[0].OriginalName != "rules.txt" {
		t.Fatalf("restored resources = %+v, %v", rc, err)
	}
	_, fh, err := rfiles.OpenGMFile(ctx, acct.ID, gameID, rc.Resources[0].ID)
	if err != nil {
		t.Fatalf("open restored resource: %v", err)
	}
	raw, _ := io.ReadAll(fh)
	_ = fh.Close()
	if string(raw) != "Official game rules v1" {
		t.Fatalf("restored file content = %q", string(raw))
	}

	// Corrupted blob in archive is detected by Verify.
	corruptPath := filepath.Join(backupDir, "corrupt.tar.gz")
	tamperBlobInArchive(t, outPath, corruptPath)
	if _, err := Verify(ctx, corruptPath); !errors.Is(err, ErrInvalidBackup) {
		t.Fatalf("Verify(corrupt) = %v, want ErrInvalidBackup", err)
	}

	// Prune retains only the newest N timestamped archives and ignores unrelated files.
	for _, name := range []string{
		"pbem-backup-20261202-030000Z.tar.gz",
		"pbem-backup-20261203-030000Z.tar.gz",
		"pbem-backup-20261204-030000Z.tar.gz",
	} {
		if err := os.WriteFile(filepath.Join(backupDir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := Prune(backupDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 || removed[0] != "pbem-backup-20261201-030000Z.tar.gz" || removed[1] != "pbem-backup-20261202-030000Z.tar.gz" {
		t.Errorf("Prune removed = %v", removed)
	}
	// Unrelated file is untouched.
	if _, err := os.Stat(corruptPath); err != nil {
		t.Errorf("Prune deleted unrelated file: %v", err)
	}
}

func tamperBlobInArchive(t *testing.T, srcPath, dstPath string) {
	t.Helper()
	in, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	gr, err := gzip.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gr.Close() }()

	out, err := os.Create(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	gw := gzip.NewWriter(out)
	tw := tar.NewWriter(gw)
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(hdr.Name, "files/") && len(data) > 0 {
			data[0] ^= 0xff
		}
		hdr.Size = int64(len(data))
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}
