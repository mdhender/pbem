// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package files

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func readZIPMap(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	out := make(map[string]string, len(zr.File))
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[zf.Name] = string(b)
	}
	return out
}

func TestGameResourcesAndGMWorkingFiles(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Non-GMs cannot access or mutate GM content.
	for _, actor := range []int64{f.adminID, f.otherGM, f.morganID} {
		if _, err := f.svc.GMContent(ctx, actor, f.gameID); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d GMContent = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.svc.UploadGameContent(ctx, actor, f.gameID, CategoryResource, []UploadInput{
			{Filename: "rules.txt", Reader: strings.NewReader("x")},
		}); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d UploadGameContent = %v, want ErrForbidden", actor, err)
		}
	}

	// GM uploads shared resources and private working files.
	res1, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "rules.txt", Reader: strings.NewReader("rules v1")},
		{Filename: "map.html", Reader: strings.NewReader("<html><script>x()</script></html>")},
	})
	if err != nil || res1.AddedCount != 2 || res1.ReplacedCount != 0 {
		t.Fatalf("upload resources = (%+v, %v)", res1, err)
	}
	f.now = f.now.Add(time.Minute)
	// Replace rules.txt case-insensitively -> version 2.
	res2, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "RULES.TXT", Reader: strings.NewReader("rules v2")},
	})
	if err != nil || res2.ReplacedCount != 1 {
		t.Fatalf("replace resource = (%+v, %v)", res2, err)
	}
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryGMWorking, []UploadInput{
		{Filename: "engine-notes.txt", Reader: strings.NewReader("gm secret")},
	}); err != nil {
		t.Fatal(err)
	}

	content, err := f.svc.GMContent(ctx, f.gmID, f.gameID)
	if err != nil {
		t.Fatal(err)
	}
	if len(content.Resources) != 2 || len(content.Working) != 1 {
		t.Fatalf("GMContent resources=%d working=%d, want 2 and 1", len(content.Resources), len(content.Working))
	}
	workingID := content.Working[0].ID
	var rulesID, mapID int64
	for _, r := range content.Resources {
		if r.OriginalName == "RULES.TXT" {
			rulesID = r.ID
			if r.Version != 2 {
				t.Errorf("RULES.TXT version = %d, want 2", r.Version)
			}
		} else if r.OriginalName == "map.html" {
			mapID = r.ID
		}
	}

	// Players see shared resources, never GM working files; HTML resource downgraded.
	pRes, err := f.svc.PlayerResources(ctx, f.morganID, f.gameID)
	if err != nil || len(pRes.Resources) != 2 {
		t.Fatalf("PlayerResources = (%+v, %v)", pRes, err)
	}
	dlMap, fh, err := f.svc.OpenPlayerResource(ctx, f.morganID, f.gameID, mapID)
	if err != nil {
		t.Fatal(err)
	}
	_ = fh.Close()
	if dlMap.SafeContentType != "application/octet-stream" {
		t.Errorf("HTML resource SafeContentType = %q, want application/octet-stream", dlMap.SafeContentType)
	}
	if _, _, err := f.svc.OpenPlayerResource(ctx, f.morganID, f.gameID, workingID); !errors.Is(err, ErrNotFound) {
		t.Errorf("player opening GM working file = %v, want ErrNotFound", err)
	}
	for _, actor := range []int64{f.adminID, f.otherGM} {
		if _, err := f.svc.PlayerResources(ctx, actor, f.gameID); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d PlayerResources = %v, want ErrForbidden", actor, err)
		}
		if _, _, err := f.svc.OpenPlayerResource(ctx, actor, f.gameID, rulesID); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d OpenPlayerResource = %v, want ErrForbidden", actor, err)
		}
	}

	// Retire Morgan, then upload a new resource -> retired Morgan cannot see or download it.
	f.now = f.now.Add(time.Minute)
	f.exec(`UPDATE position_assignments SET ended_at = ?1 WHERE membership_id = ?2 AND ended_at IS NULL`, f.now.Unix(), f.morganMemID)
	f.exec(`UPDATE memberships SET status = 'retired', retired_at = ?1 WHERE id = ?2`, f.now.Unix(), f.morganMemID)
	f.now = f.now.Add(time.Minute)
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "after-retire.txt", Reader: strings.NewReader("new")},
	}); err != nil {
		t.Fatal(err)
	}
	contentAfter, _ := f.svc.GMContent(ctx, f.gmID, f.gameID)
	var postRetireID int64
	for _, r := range contentAfter.Resources {
		if r.OriginalName == "after-retire.txt" {
			postRetireID = r.ID
		}
	}
	retiredRes, err := f.svc.PlayerResources(ctx, f.morganID, f.gameID)
	if err != nil || len(retiredRes.Resources) != 2 {
		t.Fatalf("retired PlayerResources = (%+v, %v), want 2 pre-retirement resources", retiredRes, err)
	}
	if _, _, err := f.svc.OpenPlayerResource(ctx, f.morganID, f.gameID, postRetireID); !errors.Is(err, ErrForbidden) {
		t.Errorf("retired player opening post-retirement resource = %v, want ErrForbidden", err)
	}

	// GM deletes working file and verifies archived game blocks mutations.
	if err := f.svc.DeleteGameContent(ctx, f.gmID, f.gameID, CategoryGMWorking, workingID); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE games SET status = 'archived' WHERE id = ?1`, f.gameID)
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "nope.txt", Reader: strings.NewReader("x")},
	}); !errors.Is(err, ErrGameArchived) {
		t.Errorf("archived game resource upload = %v, want ErrGameArchived", err)
	}
}

func TestPlayerHistoryHidingAndArchives(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Add a pre-retirement resource and GM working file.
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "rules.txt", Reader: strings.NewReader("game rules")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryGMWorking, []UploadInput{
		{Filename: "engine.cfg", Reader: strings.NewReader("gm-only config")},
	}); err != nil {
		t.Fatal(err)
	}

	// Turn 1: Morgan (104) and Casey (106) upload orders; GM locks, stages reports, publishes Turn 1.
	mOrd, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "orders-17.txt", Reader: strings.NewReader("morgan t17 orders")},
	})
	if err != nil {
		t.Fatal(err)
	}
	morganOrderID := mOrd.Uploaded[0].ID
	if _, err := f.svc.UploadOrders(ctx, f.caseyID, f.gameID, f.pos106, f.turn1, []UploadInput{
		{Filename: "orders-17.txt", Reader: strings.NewReader("casey t17 orders")},
	}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	f.lockTurn(f.turn1)

	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "report-17.txt", Reader: strings.NewReader("morgan t17 report")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos106, []UploadInput{
		{Filename: "report-17.txt", Reader: strings.NewReader("casey t17 report")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, 0, []UploadInput{
		{Filename: "newsletter-17.txt", Reader: strings.NewReader("t17 news")},
	}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	f.publishTurn(f.turn1)

	// Open Turn 2 (must not appear in published history).
	f.exec(`INSERT INTO turns (id, game_id, sequence, label, state, created_at, opened_at) VALUES (2, 1, 2, '18', 'open', ?1, ?1)`, f.now.Unix())
	t2Ord, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, 2, []UploadInput{
		{Filename: "open-orders.txt", Reader: strings.NewReader("open")},
	})
	if err != nil {
		t.Fatal(err)
	}

	hist, err := f.svc.PlayerHistory(ctx, f.morganID, f.gameID)
	if err != nil || len(hist.Turns) != 1 || hist.Turns[0].OrderCount != 1 || hist.Turns[0].ReportCount != 2 {
		t.Fatalf("PlayerHistory = (%+v, %v)", hist, err)
	}
	if _, err := f.svc.PlayerHistoryTurn(ctx, f.morganID, f.gameID, 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("open turn in PlayerHistoryTurn = %v, want ErrNotFound", err)
	}

	ht, err := f.svc.PlayerHistoryTurn(ctx, f.morganID, f.gameID, f.turn1)
	if err != nil || len(ht.Orders) != 1 || len(ht.Reports) != 2 {
		t.Fatalf("PlayerHistoryTurn = (%+v, %v)", ht, err)
	}
	var morganRepID, sharedRepID int64
	for _, r := range ht.Reports {
		if r.IsShared() {
			sharedRepID = r.ID
			if r.CanHide {
				t.Errorf("shared report should not be hideable")
			}
		} else {
			morganRepID = r.ID
			if !r.CanHide {
				t.Errorf("private report should be hideable by holder")
			}
		}
	}

	// Cannot hide shared reports or open-turn orders; Casey cannot hide Morgan's files.
	if _, err := f.svc.HidePlayerFile(ctx, f.morganID, f.gameID, sharedRepID); !errors.Is(err, ErrFileNotHideable) {
		t.Errorf("hide shared report = %v, want ErrFileNotHideable", err)
	}
	if _, err := f.svc.HidePlayerFile(ctx, f.morganID, f.gameID, t2Ord.Uploaded[0].ID); !errors.Is(err, ErrFileNotHideable) {
		t.Errorf("hide open order = %v, want ErrFileNotHideable", err)
	}
	if _, err := f.svc.HidePlayerFile(ctx, f.caseyID, f.gameID, morganRepID); !errors.Is(err, ErrForbidden) {
		t.Errorf("Casey hiding Morgan's report = %v, want ErrForbidden", err)
	}

	// Morgan hides own order and private report -> hidden from player, intact for GM!
	if _, err := f.svc.HidePlayerFile(ctx, f.morganID, f.gameID, morganOrderID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.HidePlayerFile(ctx, f.morganID, f.gameID, morganRepID); err != nil {
		t.Fatal(err)
	}
	htHidden, err := f.svc.PlayerHistoryTurn(ctx, f.morganID, f.gameID, f.turn1)
	if err != nil || len(htHidden.Orders) != 0 || len(htHidden.Reports) != 1 || htHidden.HiddenCount != 2 {
		t.Fatalf("after hide PlayerHistoryTurn = (%+v, %v)", htHidden, err)
	}

	// GM turn archive STILL contains Morgan's hidden order & private report AND Casey's files!
	var gmTurnBuf bytes.Buffer
	gmTurnFile, err := f.svc.WriteGMTurnArchiveZIP(ctx, f.gmID, f.gameID, f.turn1, &gmTurnBuf)
	if err != nil {
		t.Fatal(err)
	}
	if gmTurnFile != "olympia-g4-turn-001.zip" {
		t.Errorf("gmTurnFile = %q", gmTurnFile)
	}
	gmTurnEntries := readZIPMap(t, gmTurnBuf.Bytes())
	for _, want := range []string{
		"olympia-g4-turn-001/orders/104/orders-17.txt",
		"olympia-g4-turn-001/orders/106/orders-17.txt",
		"olympia-g4-turn-001/reports/104/report-17.txt",
		"olympia-g4-turn-001/reports/106/report-17.txt",
		"olympia-g4-turn-001/shared/newsletter-17.txt",
		"olympia-g4-turn-001/manifest.json",
	} {
		if _, ok := gmTurnEntries[want]; !ok {
			t.Errorf("GM turn archive missing %q", want)
		}
	}

	// Restore hidden files for Morgan, then verify player turn archive & complete history archive.
	restored, err := f.svc.UnhidePlayerTurnFiles(ctx, f.morganID, f.gameID, f.turn1)
	if err != nil || restored != 2 {
		t.Fatalf("UnhidePlayerTurnFiles = (%d, %v), want 2", restored, err)
	}

	var pTurnBuf bytes.Buffer
	if _, err := f.svc.WritePlayerTurnArchiveZIP(ctx, f.morganID, f.gameID, f.turn1, &pTurnBuf); err != nil {
		t.Fatal(err)
	}
	pTurnEntries := readZIPMap(t, pTurnBuf.Bytes())
	if pTurnEntries["olympia-g4-turn-001/orders/104/orders-17.txt"] != "morgan t17 orders" ||
		pTurnEntries["olympia-g4-turn-001/reports/104/report-17.txt"] != "morgan t17 report" ||
		pTurnEntries["olympia-g4-turn-001/shared/newsletter-17.txt"] != "t17 news" {
		t.Errorf("unexpected player turn archive entries: %+v", pTurnEntries)
	}
	if _, leaked := pTurnEntries["olympia-g4-turn-001/reports/106/report-17.txt"]; leaked {
		t.Error("player turn archive leaked Casey's private report")
	}
	if _, leaked := pTurnEntries["olympia-g4-turn-001/orders/106/orders-17.txt"]; leaked {
		t.Error("player turn archive leaked Casey's orders")
	}
	if strings.Contains(pTurnEntries["olympia-g4-turn-001/manifest.json"], "morgan@example.com") {
		t.Error("player archive manifest leaked player email")
	}

	// Retire Morgan, publish Turn 2 with a new resource -> Morgan's complete history excludes Turn 2 & GM working files.
	f.now = f.now.Add(2 * time.Minute)
	f.exec(`UPDATE position_assignments SET ended_at = ?1 WHERE membership_id = ?2 AND ended_at IS NULL`, f.now.Unix(), f.morganMemID)
	f.exec(`UPDATE memberships SET status = 'retired', retired_at = ?1 WHERE id = ?2`, f.now.Unix(), f.morganMemID)
	f.now = f.now.Add(2 * time.Minute)
	if _, err := f.svc.UploadGameContent(ctx, f.gmID, f.gameID, CategoryResource, []UploadInput{
		{Filename: "rules-v2.txt", Reader: strings.NewReader("post-retire rules")},
	}); err != nil {
		t.Fatal(err)
	}
	f.lockTurn(2)
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, 2, 0, []UploadInput{
		{Filename: "newsletter-18.txt", Reader: strings.NewReader("t18 news")},
	}); err != nil {
		t.Fatal(err)
	}
	f.publishTurn(2)

	var pHistBuf bytes.Buffer
	if _, err := f.svc.WritePlayerHistoryArchiveZIP(ctx, f.morganID, f.gameID, &pHistBuf); err != nil {
		t.Fatal(err)
	}
	pHistEntries := readZIPMap(t, pHistBuf.Bytes())
	if _, ok := pHistEntries["olympia-g4-history/resources/rules.txt"]; !ok {
		t.Error("retired player history missing pre-retirement resource")
	}
	if _, ok := pHistEntries["olympia-g4-history/turn-001/reports/104/report-17.txt"]; !ok {
		t.Error("retired player history missing Turn 1 report")
	}
	for _, forbidden := range []string{
		"olympia-g4-history/gm_working/engine.cfg",
		"olympia-g4-history/resources/rules-v2.txt",
		"olympia-g4-history/turn-002/shared/newsletter-18.txt",
		"olympia-g4-history/turn-001/reports/106/report-17.txt",
	} {
		if _, leaked := pHistEntries[forbidden]; leaked {
			t.Errorf("retired player history leaked %q", forbidden)
		}
	}

	// GM complete history includes resources, gm_working, and both Turn 1 and Turn 2.
	var gmHistBuf bytes.Buffer
	gmHistFile, err := f.svc.WriteGMHistoryArchiveZIP(ctx, f.gmID, f.gameID, &gmHistBuf)
	if err != nil {
		t.Fatal(err)
	}
	if gmHistFile != "olympia-g4-game-history.zip" {
		t.Errorf("gmHistFile = %q", gmHistFile)
	}
	gmHistEntries := readZIPMap(t, gmHistBuf.Bytes())
	for _, want := range []string{
		"olympia-g4-history/manifest.json",
		"olympia-g4-history/resources/rules.txt",
		"olympia-g4-history/resources/rules-v2.txt",
		"olympia-g4-history/gm_working/engine.cfg",
		"olympia-g4-history/turn-001/orders/104/orders-17.txt",
		"olympia-g4-history/turn-001/reports/106/report-17.txt",
		"olympia-g4-history/turn-002/shared/newsletter-18.txt",
	} {
		if _, ok := gmHistEntries[want]; !ok {
			t.Errorf("GM history archive missing %q", want)
		}
	}
	var gmManifest ArchiveManifest
	if err := json.Unmarshal([]byte(gmHistEntries["olympia-g4-history/manifest.json"]), &gmManifest); err != nil {
		t.Fatal(err)
	}
	if gmManifest.Scope != "gamemaster" || len(gmManifest.Turns) != 2 {
		t.Errorf("unexpected GM history manifest: %+v", gmManifest)
	}

	// Non-GMs and site admins are denied GM archives; admins/other GMs denied player archives.
	for _, actor := range []int64{f.adminID, f.otherGM, f.morganID} {
		if _, err := f.svc.WriteGMTurnArchiveZIP(ctx, actor, f.gameID, f.turn1, io.Discard); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d WriteGMTurnArchiveZIP = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.svc.WriteGMHistoryArchiveZIP(ctx, actor, f.gameID, io.Discard); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d WriteGMHistoryArchiveZIP = %v, want ErrForbidden", actor, err)
		}
	}
	for _, actor := range []int64{f.adminID, f.otherGM} {
		if _, err := f.svc.WritePlayerHistoryArchiveZIP(ctx, actor, f.gameID, io.Discard); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d WritePlayerHistoryArchiveZIP = %v, want ErrForbidden", actor, err)
		}
	}
}

func TestMidTurnPositionTransferAndSameSecondIsolation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Morgan holds 104 and uploads orders while Turn 1 is open.
	mRes, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "orders.txt", Reader: strings.NewReader("morgan orders")},
	})
	if err != nil {
		t.Fatal(err)
	}
	morganOrderID := mRes.Uploaded[0].ID

	// GM transfers Position 104 from Morgan to Casey mid-turn at the exact same
	// second, and Casey immediately uploads a new order in the same second.
	f.exec(`UPDATE position_assignments SET ended_at = ?1 WHERE position_id = ?2 AND ended_at IS NULL`, f.now.Unix(), f.pos104)
	f.exec(`INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (?1, ?2, ?3, ?4)`,
		f.gameID, f.pos104, f.caseyMemID, f.now.Unix())

	// Morgan immediately loses write/delete control of Position 104.
	if _, err := f.svc.UploadOrders(ctx, f.morganID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "late.txt", Reader: strings.NewReader("nope")},
	}); !errors.Is(err, ErrPositionNotHeld) {
		t.Errorf("former holder UploadOrders = %v, want ErrPositionNotHeld", err)
	}
	if err := f.svc.DeleteOrder(ctx, f.morganID, f.gameID, morganOrderID); !errors.Is(err, ErrForbidden) {
		t.Errorf("former holder DeleteOrder = %v, want ErrForbidden", err)
	}

	// Casey (new holder) can view Morgan's existing order on Position 104 and
	// upload additional orders during the same second.
	byPos, err := f.svc.PlayerOrdersForTurn(ctx, f.caseyID, f.gameID, f.turn1)
	if err != nil || len(byPos[f.pos104]) != 1 {
		t.Fatalf("new holder PlayerOrdersForTurn = (%+v, %v), want 1 order for 104", byPos[f.pos104], err)
	}
	cRes, err := f.svc.UploadOrders(ctx, f.caseyID, f.gameID, f.pos104, f.turn1, []UploadInput{
		{Filename: "casey-orders.txt", Reader: strings.NewReader("casey orders")},
	})
	if err != nil {
		t.Fatal(err)
	}
	caseyOrderID := cRes.Uploaded[0].ID

	// Morgan can still read their own order from their tenure, but MUST NOT see
	// or download Casey's same-second order on Position 104.
	if _, fh, err := f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, morganOrderID); err != nil {
		t.Errorf("former holder reading own tenure order: %v", err)
	} else {
		_ = fh.Close()
	}
	if _, _, err := f.svc.OpenPlayerOrder(ctx, f.morganID, f.gameID, caseyOrderID); !errors.Is(err, ErrForbidden) {
		t.Errorf("former holder reading new holder same-second order = %v, want ErrForbidden", err)
	}

	// Lock & publish Turn 1 after the transfer -> private report for 104 goes
	// to Casey, not Morgan.
	f.now = f.now.Add(time.Minute)
	f.lockTurn(f.turn1)
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "report.txt", Reader: strings.NewReader("turn 1 report for 104")},
	}); err != nil {
		t.Fatal(err)
	}
	stagedView, err := f.svc.StagedReports(ctx, f.gmID, f.gameID, f.turn1)
	if err != nil || len(stagedView.Reports) != 1 {
		t.Fatalf("StagedReports = (%+v, %v)", stagedView, err)
	}
	repID := stagedView.Reports[0].ID
	f.now = f.now.Add(time.Minute)
	f.publishTurn(f.turn1)

	if _, fh, err := f.svc.OpenPlayerReport(ctx, f.caseyID, f.gameID, repID); err != nil {
		t.Errorf("new holder OpenPlayerReport: %v", err)
	} else {
		_ = fh.Close()
	}
	if _, _, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, repID); !errors.Is(err, ErrForbidden) {
		t.Errorf("former holder OpenPlayerReport after transfer = %v, want ErrForbidden", err)
	}
	mHist, err := f.svc.PlayerHistoryTurn(ctx, f.morganID, f.gameID, f.turn1)
	if err != nil {
		t.Fatal(err)
	}
	if len(mHist.Orders) != 1 || mHist.Orders[0].ID != morganOrderID {
		t.Errorf("former holder Turn 1 history orders = %+v, want only morgan's order", mHist.Orders)
	}
	if len(mHist.Reports) != 0 {
		t.Errorf("former holder Turn 1 history reports = %+v, want none", mHist.Reports)
	}
}

func TestRetiredPlayerSeesCorrectionsToPreRetirementTurn(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	// Publish Turn 1 with private and shared reports while Morgan holds 104.
	f.lockTurn(f.turn1)
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, f.pos104, []UploadInput{
		{Filename: "report.txt", Reader: strings.NewReader("v1 private")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.StageReports(ctx, f.gmID, f.gameID, f.turn1, 0, []UploadInput{
		{Filename: "news.txt", Reader: strings.NewReader("v1 shared")},
	}); err != nil {
		t.Fatal(err)
	}
	stagedView, err := f.svc.StagedReports(ctx, f.gmID, f.gameID, f.turn1)
	if err != nil || len(stagedView.Reports) != 2 {
		t.Fatalf("StagedReports = (%+v, %v)", stagedView, err)
	}
	var privV1ID, sharedV1ID int64
	for _, r := range stagedView.Reports {
		if r.IsShared() {
			sharedV1ID = r.ID
		} else {
			privV1ID = r.ID
		}
	}
	f.now = f.now.Add(time.Minute)
	f.publishTurn(f.turn1)

	// Retire Morgan after Turn 1 is published.
	f.now = f.now.Add(time.Minute)
	f.exec(`UPDATE position_assignments SET ended_at = ?1 WHERE membership_id = ?2 AND ended_at IS NULL`, f.now.Unix(), f.morganMemID)
	f.exec(`UPDATE memberships SET status = 'retired', retired_at = ?1 WHERE id = ?2`, f.now.Unix(), f.morganMemID)

	// GM publishes versioned corrections to Turn 1 AFTER Morgan's retirement.
	f.now = f.now.Add(time.Hour)
	privV2, err := f.svc.CorrectPublishedReport(ctx, f.gmID, f.gameID, f.turn1, privV1ID,
		UploadInput{Filename: "report.txt", Reader: strings.NewReader("v2 private corrected")}, "fix combat bug")
	if err != nil {
		t.Fatal(err)
	}
	sharedV2, err := f.svc.CorrectPublishedReport(ctx, f.gmID, f.gameID, f.turn1, sharedV1ID,
		UploadInput{Filename: "news.txt", Reader: strings.NewReader("v2 shared corrected")}, "fix typo")
	if err != nil {
		t.Fatal(err)
	}

	// Retired Morgan still sees and can download both corrected reports for Turn 1.
	hist, err := f.svc.PlayerHistory(ctx, f.morganID, f.gameID)
	if err != nil || len(hist.Turns) != 1 || hist.Turns[0].ReportCount != 2 {
		t.Fatalf("retired PlayerHistory after correction = (%+v, %v), want 1 turn with 2 reports", hist, err)
	}
	ht, err := f.svc.PlayerHistoryTurn(ctx, f.morganID, f.gameID, f.turn1)
	if err != nil || len(ht.Reports) != 2 {
		t.Fatalf("retired PlayerHistoryTurn after correction = (%+v, %v), want 2 reports", ht, err)
	}
	histReps, err := f.svc.PlayerHistoricalReports(ctx, f.morganID, f.gameID)
	if err != nil || len(histReps) != 2 {
		t.Fatalf("retired PlayerHistoricalReports after correction = (%+v, %v), want 2 reports", histReps, err)
	}
	for _, id := range []int64{privV2.ID, sharedV2.ID} {
		dl, fh, err := f.svc.OpenPlayerReport(ctx, f.morganID, f.gameID, id)
		if err != nil {
			t.Errorf("retired OpenPlayerReport(%d) = %v", id, err)
			continue
		}
		_ = fh.Close()
		if dl.File.Version != 2 {
			t.Errorf("report %d version = %d, want 2", id, dl.File.Version)
		}
	}
	var zipBuf bytes.Buffer
	if _, err := f.svc.WritePlayerHistoryArchiveZIP(ctx, f.morganID, f.gameID, &zipBuf); err != nil {
		t.Fatal(err)
	}
	entries := readZIPMap(t, zipBuf.Bytes())
	if got := entries["olympia-g4-history/turn-001/reports/104/report.txt"]; got != "v2 private corrected" {
		t.Errorf("archive private report = %q, want v2 private corrected", got)
	}
	if got := entries["olympia-g4-history/turn-001/shared/news.txt"]; got != "v2 shared corrected" {
		t.Errorf("archive shared report = %q, want v2 shared corrected", got)
	}

	// Retired Morgan still cannot hide/unhide files.
	if _, err := f.svc.HidePlayerFile(ctx, f.morganID, f.gameID, privV2.ID); !errors.Is(err, ErrPlayerRetired) {
		t.Errorf("retired HidePlayerFile = %v, want ErrPlayerRetired", err)
	}
	if _, err := f.svc.UnhidePlayerTurnFiles(ctx, f.morganID, f.gameID, f.turn1); !errors.Is(err, ErrPlayerRetired) {
		t.Errorf("retired UnhidePlayerTurnFiles = %v, want ErrPlayerRetired", err)
	}
}
