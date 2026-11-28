// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
	"github.com/mdhender/pbem/internal/turns"
)

func buildTestZIP(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestQuotaEnforcementAcrossUploads(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	turnSvc := turns.New(f.db)

	// Set a tight 50-byte quota on the game.
	if err := f.db.Tx(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn, `UPDATE games SET quota_bytes = 50 WHERE id = ?1`, f.gameID)
	}); err != nil {
		t.Fatal(err)
	}

	// 30-byte order succeeds (30/50 used).
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 0, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader(strings.Repeat("a", 30))},
	}); err != nil {
		t.Fatalf("first upload failed: %v", err)
	}

	// Another 25-byte order exceeds quota (30+25 = 55 > 50).
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 0, []UploadInput{
		{Filename: "extra.txt", Reader: strings.NewReader(strings.Repeat("b", 25))},
	}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over-quota order upload = %v, want ErrQuotaExceeded", err)
	}

	// GM resource upload also respects quota.
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "rules.txt", Reader: strings.NewReader(strings.Repeat("r", 25))},
	}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over-quota resource upload = %v, want ErrQuotaExceeded", err)
	}

	// Lock turn and verify report staging & ZIP import preview respect quota.
	if err := turnSvc.LockTurn(ctx, f.gmID, f.gameID, f.turn1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "rep.txt", Reader: strings.NewReader(strings.Repeat("x", 25))},
	}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over-quota staged report = %v, want ErrQuotaExceeded", err)
	}

	zipData := buildTestZIP(t, map[string]string{
		"reports/104/rep.txt": strings.Repeat("z", 25),
	})
	preview, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, bytes.NewReader(zipData))
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Issues) == 0 || !strings.Contains(preview.Issues[0].Issue, "storage quota") {
		t.Fatalf("expected quota issue in preview, got %+v", preview.Issues)
	}

	// 15-byte staged report fits (30+15 = 45 <= 50), then publish and test correction quota.
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "rep.txt", Reader: strings.NewReader(strings.Repeat("x", 15))},
	}); err != nil {
		t.Fatalf("fitting staged report failed: %v", err)
	}
	if _, err := turnSvc.PublishTurn(ctx, f.gmID, f.gameID, f.turn1, false); err != nil {
		t.Fatal(err)
	}
	var reportID int64
	if err := f.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn, `SELECT id FROM files WHERE category = 'private_report' LIMIT 1`,
			func(stmt *sqlite.Stmt) error { reportID = stmt.ColumnInt64(0); return nil })
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CorrectPublishedReport(ctx, f.gmID, f.gameID, f.turn1, reportID, UploadInput{
		Filename: "rep.txt", Reader: strings.NewReader(strings.Repeat("y", 10)),
	}, "typo"); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over-quota report correction = %v, want ErrQuotaExceeded", err)
	}
}

func TestDynamicMaxUploadBytesFromSiteSettings(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Lower max_upload_bytes in site_settings to 20 bytes.
	if err := f.db.Tx(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn, `UPDATE site_settings SET max_upload_bytes = 20 WHERE id = 1`)
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.svc.EffectiveMaxFileBytes(ctx); got != 20 {
		t.Fatalf("EffectiveMaxFileBytes = %d, want 20", got)
	}

	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 0, []UploadInput{
		{Filename: "big.txt", Reader: strings.NewReader(strings.Repeat("a", 21))},
	}); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("upload 21 bytes with 20-byte setting = %v, want ErrFileTooLarge", err)
	}
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 0, []UploadInput{
		{Filename: "ok.txt", Reader: strings.NewReader(strings.Repeat("a", 20))},
	}); err != nil {
		t.Fatalf("upload 20 bytes failed: %v", err)
	}
}

func TestRetentionPurgeProtectsLockedOrdersAndPublishedReports(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	turnSvc := turns.New(f.db)

	// 1. Upload v1 order, then replace with v2 (v1 is soft-deleted, not present_at_lock).
	res1, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 0, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader("replaced draft orders")},
	})
	if err != nil {
		t.Fatal(err)
	}
	v1ID := res1.Uploaded[0].ID

	res2, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 0, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader("final locked orders")},
	})
	if err != nil {
		t.Fatal(err)
	}
	v2ID := res2.Uploaded[0].ID

	// Upload a resource and delete it (eligible after retention).
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "old-rules.txt", Reader: strings.NewReader("old rules")},
	}); err != nil {
		t.Fatal(err)
	}
	gc, err := f.svc.GMContent(ctx, f.gmID, f.gameID)
	if err != nil {
		t.Fatal(err)
	}
	resFileID := gc.Resources[0].ID
	if err := f.svc.DeleteGameContent(ctx, f.gmID, f.gameID, CategoryResource, resFileID); err != nil {
		t.Fatal(err)
	}

	// Lock turn (marks v2 present_at_lock = 1), stage & publish a report, then correct it
	// so the original published report has deleted_at != NULL AND published_at != NULL.
	if err := turnSvc.LockTurn(ctx, f.gmID, f.gameID, f.turn1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "report.txt", Reader: strings.NewReader("published v1")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := turnSvc.PublishTurn(ctx, f.gmID, f.gameID, f.turn1, false); err != nil {
		t.Fatal(err)
	}
	var pubV1ID int64
	if err := f.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn, `SELECT id FROM files WHERE category = 'private_report' LIMIT 1`,
			func(stmt *sqlite.Stmt) error { pubV1ID = stmt.ColumnInt64(0); return nil })
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CorrectPublishedReport(ctx, f.gmID, f.gameID, f.turn1, pubV1ID, UploadInput{
		Filename: "report.txt", Reader: strings.NewReader("published v2"),
	}, "fix typo"); err != nil {
		t.Fatal(err)
	}

	keyOf := func(id int64) string {
		var k string
		_ = f.db.Do(ctx, func(conn *sqlite.Conn) error {
			return store.Query(conn, `SELECT storage_key FROM files WHERE id = ?1`,
				func(stmt *sqlite.Stmt) error { k = stmt.ColumnText(0); return nil }, id)
		})
		return k
	}
	v1Key := keyOf(v1ID)
	resKey := keyOf(resFileID)

	// Before 30 days pass, nothing is eligible.
	dry, err := f.svc.PurgeDeletedFiles(ctx, f.gmID, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.PurgedFiles != 0 {
		t.Fatalf("dry run before retention = %+v, want 0", dry)
	}

	// Advance clock 31 days: v1 order + deleted resource are eligible;
	// v2 (present_at_lock) and pubV1 (published report version) must NOT be purged!
	f.now = f.now.Add(31 * 24 * time.Hour)

	dry, err = f.svc.PurgeDeletedFiles(ctx, f.gmID, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.PurgedFiles != 2 || dry.ReclaimedBytes != int64(len("replaced draft orders")+len("old rules")) {
		t.Fatalf("dry run after 31 days = %+v", dry)
	}

	pr, err := f.svc.PurgeDeletedFiles(ctx, f.gmID, false)
	if err != nil {
		t.Fatal(err)
	}
	if pr.PurgedFiles != 2 || pr.ReclaimedBytes != dry.ReclaimedBytes {
		t.Fatalf("purge result = %+v", pr)
	}

	// Purged blobs are gone from disk; OpenGMFile returns ErrFilePurged.
	if _, err := f.svc.blobs.Open(v1Key); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("v1 blob still exists: %v", err)
	}
	if _, err := f.svc.blobs.Open(resKey); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("deleted resource blob still exists: %v", err)
	}
	if _, _, err := f.svc.OpenGMFile(ctx, f.gmID, f.gameID, v1ID); !errors.Is(err, ErrFilePurged) {
		t.Errorf("OpenGMFile(purged) = %v, want ErrFilePurged", err)
	}

	// Protected blobs (locked order + superseded published report version) remain readable.
	for _, tc := range []struct {
		name string
		id   int64
		want string
	}{
		{"locked order", v2ID, "final locked orders"},
		{"published v1 report", pubV1ID, "published v1"},
	} {
		_, fh, err := f.svc.OpenGMFile(ctx, f.gmID, f.gameID, tc.id)
		if err != nil {
			t.Fatalf("OpenGMFile(%s): %v", tc.name, err)
		}
		raw, _ := io.ReadAll(fh)
		_ = fh.Close()
		if string(raw) != tc.want {
			t.Errorf("%s content = %q, want %q", tc.name, string(raw), tc.want)
		}
	}

	// GMPositionSubmission marks v1 as Purged.
	sub, err := f.svc.GMPositionSubmission(ctx, f.gmID, f.gameID, f.turn1, f.pos104)
	if err != nil {
		t.Fatal(err)
	}
	if len(sub.Previous) != 1 || !sub.Previous[0].Purged() {
		t.Errorf("GMPositionSubmission Previous = %+v, want Purged=true", sub.Previous)
	}

	// Running purge again is a no-op.
	pr2, err := f.svc.PurgeDeletedFiles(ctx, f.gmID, false)
	if err != nil || pr2.PurgedFiles != 0 {
		t.Fatalf("second purge = %+v, %v", pr2, err)
	}
}
