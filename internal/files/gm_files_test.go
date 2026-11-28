// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

type zipEntry struct {
	name    string
	body    string
	symlink bool
}

func makeZIP(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.symlink {
			hdr.SetMode(os.ModeSymlink | 0o777)
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (f *fixture) lockTurn(turnID int64) {
	f.t.Helper()
	f.exec(`UPDATE turns SET state = 'locked', locked_at = ?1 WHERE id = ?2`, f.now.Unix(), turnID)
	f.exec(`UPDATE files SET present_at_lock = CASE WHEN deleted_at IS NULL THEN 1 ELSE 0 END WHERE turn_id = ?1 AND category = 'order'`, turnID)
}

func (f *fixture) publishTurn(turnID int64) {
	f.t.Helper()
	f.exec(`UPDATE turns SET state = 'published', published_at = ?1 WHERE id = ?2`, f.now.Unix(), turnID)
	f.exec(`UPDATE files SET published_at = ?1 WHERE turn_id = ?2 AND category IN ('private_report', 'shared_report') AND published_at IS NULL AND deleted_at IS NULL`, f.now.Unix(), turnID)
}

func TestBulkOrderExportZIP(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Morgan uploads v1 + notes for 104, then replaces orders.txt with v2; leaves 105 empty.
	// Casey uploads orders.txt for 106.
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader("v1 orders\n")},
		{Filename: "notes.txt", Reader: strings.NewReader("notes\n")},
	}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader("v2 orders\n")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UploadOrders(ctx, f.caseyID, f.gameID, f.pos106, f.turn1, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader("casey orders\n")},
	}); err != nil {
		t.Fatal(err)
	}
	f.lockTurn(f.turn1)

	// Non-GMs cannot preview or export.
	for _, actor := range []int64{f.adminID, f.otherGM, f.morganID} {
		if _, err := f.svc.OrderExportPreview(ctx, actor, f.gameID, f.turn1); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d preview err = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.svc.WriteOrderExportZIP(ctx, actor, f.gameID, f.turn1, io.Discard); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d export err = %v, want ErrForbidden", actor, err)
		}
	}

	preview, err := f.svc.OrderExportPreview(ctx, f.gmID, f.gameID, f.turn1)
	if err != nil {
		t.Fatal(err)
	}
	if preview.ArchiveName != "olympia-g4-turn-001-orders.zip" || !preview.LockedSet || preview.Submitted != 2 || preview.Missing != 1 || preview.FileCount != 3 {
		t.Fatalf("unexpected export preview: %+v", preview)
	}

	var buf bytes.Buffer
	if _, err := f.svc.WriteOrderExportZIP(ctx, f.gmID, f.gameID, f.turn1, &buf); err != nil {
		t.Fatal(err)
	}

	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	entries := make(map[string]string)
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		entries[zf.Name] = string(b)
	}

	if got := entries["olympia-g4-turn-001/orders/104/orders.txt"]; got != "v2 orders\n" {
		t.Errorf("104 orders.txt = %q, want v2 orders", got)
	}
	if got := entries["olympia-g4-turn-001/orders/104/notes.txt"]; got != "notes\n" {
		t.Errorf("104 notes.txt = %q, want notes", got)
	}
	if _, ok := entries["olympia-g4-turn-001/orders/105/"]; !ok {
		t.Errorf("expected empty dir olympia-g4-turn-001/orders/105/ in ZIP; got keys %v", entries)
	}
	if got := entries["olympia-g4-turn-001/orders/106/orders.txt"]; got != "casey orders\n" {
		t.Errorf("106 orders.txt = %q, want casey orders", got)
	}

	rawManifest := entries["olympia-g4-turn-001/manifest.json"]
	if rawManifest == "" {
		t.Fatal("missing manifest.json")
	}
	// Manifest must never contain account IDs or player email addresses.
	for _, forbidden := range []string{"morgan@example.com", "casey@example.com", "account_id"} {
		if strings.Contains(rawManifest, forbidden) {
			t.Errorf("manifest leaked %q:\n%s", forbidden, rawManifest)
		}
	}
	var mf ExportManifest
	if err := json.Unmarshal([]byte(rawManifest), &mf); err != nil {
		t.Fatal(err)
	}
	if mf.Game != "olympia-g4" || mf.TurnSequence != 1 || mf.TurnLabel != "17" || len(mf.Positions) != 3 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	wantSHA := sha256.Sum256([]byte("v2 orders\n"))
	if mf.Positions[0].Position != "104" || mf.Positions[0].Files[1].SHA256 != hex.EncodeToString(wantSHA[:]) {
		t.Errorf("manifest position 104 = %+v", mf.Positions[0])
	}
}

func TestReportZIPImportValidationPreviewAndConfirm(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	validZIP := makeZIP(t, []zipEntry{
		{name: "olympia-g4-turn-017/reports/104/report.txt", body: "faction 104 report"},
		{name: "olympia-g4-turn-017/reports/104/map.txt", body: "faction 104 map"},
		{name: "olympia-g4-turn-017/reports/106/report.txt", body: "faction 106 report"},
		{name: "olympia-g4-turn-017/shared/newsletter.txt", body: "world news"},
		{name: "olympia-g4-turn-017/manifest.json", body: "{}"},
		{name: "__MACOSX/._junk", body: "mac"},
		{name: "olympia-g4-turn-017/.DS_Store", body: "mac"},
	})

	// Open turn rejects report import.
	if _, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, bytes.NewReader(validZIP)); !errors.Is(err, ErrTurnNotLocked) {
		t.Fatalf("open turn preview err = %v, want ErrTurnNotLocked", err)
	}
	f.lockTurn(f.turn1)

	// Non-GMs rejected.
	for _, actor := range []int64{f.adminID, f.otherGM, f.morganID} {
		if _, err := f.svc.PreviewReportZIP(ctx, actor, f.gameID, f.turn1, bytes.NewReader(validZIP)); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d preview err = %v, want ErrForbidden", actor, err)
		}
	}

	// Corrupt ZIP returns ErrInvalidArchive.
	if _, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, strings.NewReader("not a zip")); !errors.Is(err, ErrInvalidArchive) {
		t.Errorf("corrupt zip err = %v, want ErrInvalidArchive", err)
	}

	// Retire position 105 to test retired position rejection.
	f.exec(`UPDATE positions SET status = 'retired' WHERE id = ?1`, f.pos105)

	// Comprehensive invalid archive: path traversal, unknown pos, retired pos,
	// nested dirs, stray file, duplicate destination, symlink.
	badZIP := makeZIP(t, []zipEntry{
		{name: "../escape.txt", body: "bad"},
		{name: "/abs.txt", body: "bad"},
		{name: `reports\104\win.txt`, body: "bad"},
		{name: "reports/999/report.txt", body: "unknown"},
		{name: "reports/105/report.txt", body: "retired"},
		{name: "reports/104/sub/nested.txt", body: "nested"},
		{name: "shared/sub/nested.txt", body: "nested"},
		{name: "stray.txt", body: "stray"},
		{name: "reports/104/report.txt", body: "a"},
		{name: "reports/104/REPORT.TXT", body: "b"},
		{name: "reports/104/link.txt", body: "/etc/passwd", symlink: true},
	})
	badPreview, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, bytes.NewReader(badZIP))
	if err != nil {
		t.Fatal(err)
	}
	if badPreview.Valid() || len(badPreview.Issues) < 10 {
		t.Fatalf("expected >= 10 validation issues, got valid=%v issues=%+v", badPreview.Valid(), badPreview.Issues)
	}
	if n := countFilesOnDisk(t, f.filesDir); n != 0 {
		t.Errorf("files leaked on disk after rejected ZIP: %d", n)
	}

	// Archive limits: uncompressed size limit catches ZIP bombs.
	f.svc.SetMaxArchiveLimits(10<<20, 100, 30)
	bombZIP := makeZIP(t, []zipEntry{
		{name: "reports/104/big.txt", body: strings.Repeat("A", 100)},
	})
	bombPreview, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, bytes.NewReader(bombZIP))
	if err != nil {
		t.Fatal(err)
	}
	if bombPreview.Valid() || len(bombPreview.Issues) == 0 {
		t.Fatalf("expected uncompressed limit issue, got %+v", bombPreview)
	}
	f.svc.SetMaxArchiveLimits(DefaultMaxArchiveBytes, DefaultMaxArchiveFiles, DefaultMaxArchiveUncompressedBytes)

	// Valid ZIP preview -> nothing staged yet -> cancel cleans up pending files.
	p1, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, bytes.NewReader(validZIP))
	if err != nil {
		t.Fatal(err)
	}
	if !p1.Valid() || p1.MatchedPositions != 2 || p1.PrivateFiles != 3 || p1.SharedFiles != 1 {
		t.Fatalf("unexpected valid preview: %+v", p1)
	}
	stagedBefore, err := f.svc.StagedReports(ctx, f.gmID, f.gameID, f.turn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(stagedBefore.Reports) != 0 {
		t.Fatalf("expected 0 staged reports before confirm, got %d", len(stagedBefore.Reports))
	}
	if err := f.svc.CancelReportImport(ctx, f.gmID, f.gameID, f.turn1, p1.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ConfirmReportImport(ctx, f.gmID, f.gameID, f.turn1, p1.Token); !errors.Is(err, ErrImportNotFound) {
		t.Errorf("confirm after cancel = %v, want ErrImportNotFound", err)
	}

	// Re-preview and confirm import!
	p2, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, bytes.NewReader(validZIP))
	if err != nil || !p2.Valid() {
		t.Fatalf("re-preview failed: %v %+v", err, p2)
	}
	summary, err := f.svc.ConfirmReportImport(ctx, f.gmID, f.gameID, f.turn1, p2.Token)
	if err != nil {
		t.Fatal(err)
	}
	if summary.PrivateFiles != 3 || summary.SharedFiles != 1 || summary.Recipients != 2 {
		t.Fatalf("confirm summary = %+v", summary)
	}

	// Confirming same token twice fails cleanly.
	if _, err := f.svc.ConfirmReportImport(ctx, f.gmID, f.gameID, f.turn1, p2.Token); !errors.Is(err, ErrImportNotFound) {
		t.Errorf("second confirm = %v, want ErrImportNotFound", err)
	}

	// Re-importing the same ZIP now detects conflicts with already staged reports.
	conflictPreview, err := f.svc.PreviewReportZIP(ctx, f.gmID, f.gameID, f.turn1, bytes.NewReader(validZIP))
	if err != nil {
		t.Fatal(err)
	}
	if conflictPreview.Valid() || len(conflictPreview.Issues) != 4 {
		t.Fatalf("expected 4 conflict issues, got %+v", conflictPreview.Issues)
	}
}

func TestStagePublishPlayerAccessAndCorrections(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.lockTurn(f.turn1)

	// Stage individual private reports for 104 and 106, plus shared HTML report.
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "report.txt", Reader: strings.NewReader("104 v1")},
	}); err != nil {
		t.Fatal(err)
	}
	// Replace staged report.txt for 104 before publication.
	resRep, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "report.txt", Reader: strings.NewReader("104 v2 staged")},
	})
	if err != nil || resRep.ReplacedCount != 1 {
		t.Fatalf("replace staged = (%+v, %v)", resRep, err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos106, []UploadInput{
		{Filename: "report.txt", Reader: strings.NewReader("106 secret")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, 0, []UploadInput{
		{Filename: "newsletter.html", Reader: strings.NewReader("<html><body><script>x()</script></body></html>")},
		{Filename: "extra.txt", Reader: strings.NewReader("to remove")},
	}); err != nil {
		t.Fatal(err)
	}

	staged, err := f.svc.StagedReports(ctx, f.gmID, f.gameID, f.turn1)
	if err != nil {
		t.Fatal(err)
	}
	if staged.Private != 2 || staged.Shared != 2 {
		t.Fatalf("staged counts = (%d, %d), want (2, 2)", staged.Private, staged.Shared)
	}
	// Find IDs and delete extra.txt while staged.
	var report104ID, report106ID, sharedHTMLID, extraID int64
	for _, r := range staged.Reports {
		switch {
		case r.PositionID == f.pos104:
			report104ID = r.ID
		case r.PositionID == f.pos106:
			report106ID = r.ID
		case r.OriginalName == "newsletter.html":
			sharedHTMLID = r.ID
		case r.OriginalName == "extra.txt":
			extraID = r.ID
		}
	}
	if err := f.svc.DeleteStagedReport(ctx, f.gmID, f.gameID, f.turn1, extraID); err != nil {
		t.Fatal(err)
	}

	// Before publish: players CANNOT see or download any staged report!
	if latest, err := f.svc.PlayerLatestReports(ctx, f.morganID, f.gameID); err != nil || latest != nil {
		t.Fatalf("staged leaked to PlayerLatestReports: (%+v, %v)", latest, err)
	}
	if _, _, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, report104ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("staged download err = %v, want ErrNotFound", err)
	}
	// Cannot publish a correction before turn is published.
	if _, err := f.svc.CorrectPublishedReport(ctx, f.gmID, f.gameID, f.turn1, report104ID,
		UploadInput{Filename: "fix.txt", Reader: strings.NewReader("fix")}, "oops"); !errors.Is(err, ErrTurnNotPublished) {
		t.Errorf("correct locked turn err = %v, want ErrTurnNotPublished", err)
	}

	// Publish turn atomically!
	f.now = f.now.Add(5 * time.Minute)
	f.publishTurn(f.turn1)

	// Morgan sees 104 report + shared newsletter (not 106's report, not deleted extra.txt).
	mLatest, err := f.svc.PlayerLatestReports(ctx, f.morganID, f.gameID)
	if err != nil || mLatest == nil || len(mLatest.Reports) != 2 {
		t.Fatalf("Morgan latest reports = (%+v, %v)", mLatest, err)
	}
	// Casey cannot download 104's private report; Morgan cannot download 106's private report;
	// Admin and other GM cannot download any report.
	if _, _, err := f.svc.OpenPlayerReport(ctx, f.caseyID, f.gameID, report104ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("Casey downloading 104 report = %v, want ErrForbidden", err)
	}
	if _, _, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, report106ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("Morgan downloading 106 report = %v, want ErrForbidden", err)
	}
	for _, actor := range []int64{f.adminID, f.otherGM} {
		if _, _, err := f.svc.OpenPlayerReport(ctx, actor, f.gameID, sharedHTMLID); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d downloading shared report = %v, want ErrForbidden", actor, err)
		}
	}

	// Shared HTML report is downgraded to application/octet-stream.
	dlHTML, fh, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, sharedHTMLID)
	if err != nil {
		t.Fatal(err)
	}
	_ = fh.Close()
	if dlHTML.SafeContentType != "application/octet-stream" {
		t.Errorf("HTML report SafeContentType = %q, want application/octet-stream", dlHTML.SafeContentType)
	}

	// Versioned correction after publication: requires reason, keeps original filename, increments version.
	if _, err := f.svc.CorrectPublishedReport(ctx, f.gmID, f.gameID, f.turn1, report104ID,
		UploadInput{Filename: "anything.txt", Reader: strings.NewReader("104 corrected")}, "   "); !errors.Is(err, ErrReasonRequired) {
		t.Errorf("empty reason err = %v, want ErrReasonRequired", err)
	}
	f.now = f.now.Add(2 * time.Minute)
	corrected, err := f.svc.CorrectPublishedReport(ctx, f.gmID, f.gameID, f.turn1, report104ID,
		UploadInput{Filename: "fixed-upload.txt", Reader: strings.NewReader("104 corrected")}, "Fixed gold total")
	if err != nil {
		t.Fatal(err)
	}
	if corrected.OriginalName != "report.txt" || corrected.Version != 3 || corrected.ReplacesFileID != report104ID {
		t.Fatalf("unexpected corrected report: %+v", corrected)
	}

	// Morgan now gets corrected report and cannot download superseded report104ID.
	if _, _, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, report104ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("superseded report player download = %v, want ErrNotFound", err)
	}
	_, fh2, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, corrected.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotBody, _ := io.ReadAll(fh2)
	_ = fh2.Close()
	if string(gotBody) != "104 corrected" {
		t.Errorf("corrected body = %q", gotBody)
	}

	// GM sees current + superseded versions with correction reason, and can still download old version.
	turnReps, err := f.svc.TurnReports(ctx, f.gmID, f.gameID, f.turn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(turnReps.Current) != 3 || len(turnReps.Superseded) != 1 {
		t.Fatalf("TurnReports current=%d superseded=%d, want 3 and 1", len(turnReps.Current), len(turnReps.Superseded))
	}
	foundReason := false
	for _, r := range turnReps.Current {
		if r.ID == corrected.ID && r.CorrectionReason == "Fixed gold total" {
			foundReason = true
		}
	}
	if !foundReason {
		t.Errorf("correction reason not attached to corrected report: %+v", turnReps.Current)
	}

	// Retire Morgan at T_retire; publish Turn 2 afterwards -> Morgan keeps Turn 1 reports,
	// cannot access Turn 2 shared or private reports published after retirement.
	f.now = f.now.Add(5 * time.Minute)
	f.exec(`UPDATE position_assignments SET ended_at = ?1 WHERE membership_id = ?2 AND ended_at IS NULL`, f.now.Unix(), f.morganMemID)
	f.exec(`UPDATE memberships SET status = 'retired', retired_at = ?1 WHERE id = ?2`, f.now.Unix(), f.morganMemID)

	// Reassign position 104 to Casey and publish Turn 2.
	f.exec(`INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (1, 1, 4, ?1)`, f.now.Unix())
	f.now = f.now.Add(5 * time.Minute)
	f.exec(`INSERT INTO turns (id, game_id, sequence, label, state, created_at, opened_at, locked_at) VALUES (2, 1, 2, '18', 'locked', ?1, ?1, ?1)`, f.now.Unix())
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, 2, f.pos104, []UploadInput{
		{Filename: "t18.txt", Reader: strings.NewReader("new owner only")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, 2, 0, []UploadInput{
		{Filename: "t18-shared.txt", Reader: strings.NewReader("after retirement")},
	}); err != nil {
		t.Fatal(err)
	}
	f.publishTurn(2)

	t2Reps, err := f.svc.TurnReports(ctx, f.gmID, f.gameID, 2)
	if err != nil || len(t2Reps.Current) != 2 {
		t.Fatalf("t2Reps = (%+v, %v)", t2Reps, err)
	}
	// Morgan (retired) still sees Turn 1 reports, NOT Turn 2 reports.
	histReps, err := f.svc.PlayerHistoricalReports(ctx, f.morganID, f.gameID)
	if err != nil {
		t.Fatal(err)
	}
	if len(histReps) != 2 {
		t.Fatalf("retired Morgan historical reports = %d, want 2 (Turn 1 only): %+v", len(histReps), histReps)
	}
	for _, r := range t2Reps.Current {
		if _, _, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, r.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("retired Morgan downloaded post-retirement report %s: err=%v, want ErrForbidden", r.OriginalName, err)
		}
	}
	// Casey (new controller of 104) can download BOTH Turn 1's 104 report (follows position) and Turn 2's 104 report!
	_, fhOld, err := f.svc.OpenPlayerReport(ctx, f.caseyID, f.gameID, corrected.ID)
	if err != nil {
		t.Fatalf("Casey downloading inherited position 104 report: %v", err)
	}
	_ = fhOld.Close()
}
