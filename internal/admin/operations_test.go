// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package admin

import (
	"errors"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

func TestSiteSettingsAndStorageDefaults(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminAcct, _ := f.createAccount(t, "admin@example.com", "Admin One", true)

	// Defaults match the schema.
	ss, err := f.SiteSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ss.SiteName != "PBeM Exchange" || ss.InvitationLifetimeDays != 7 || ss.ResetLifetimeMinutes != 60 {
		t.Fatalf("default general settings = %+v", ss)
	}
	if ss.MaxUploadMB() != 10 || ss.DefaultGameQuotaMB() != 5120 || ss.DeletedFileRetentionDays != 30 {
		t.Fatalf("default storage settings = %+v", ss)
	}

	// Validation errors.
	if err := f.UpdateGeneralSettings(ctx, adminAcct.ID, GeneralSettingsInput{
		SiteName: "   ", InvitationLifetimeDays: 7, ResetLifetimeMinutes: 60,
	}); !errors.Is(err, ErrSiteName) {
		t.Errorf("blank site name = %v, want ErrSiteName", err)
	}
	if err := f.UpdateGeneralSettings(ctx, adminAcct.ID, GeneralSettingsInput{
		SiteName: "Guild Exchange", InvitationLifetimeDays: 0, ResetLifetimeMinutes: 60,
	}); !errors.Is(err, ErrInvitationDays) {
		t.Errorf("0 invite days = %v, want ErrInvitationDays", err)
	}
	if err := f.UpdateGeneralSettings(ctx, adminAcct.ID, GeneralSettingsInput{
		SiteName: "Guild Exchange", InvitationLifetimeDays: 7, ResetLifetimeMinutes: 2,
	}); !errors.Is(err, ErrResetMinutes) {
		t.Errorf("2 reset mins = %v, want ErrResetMinutes", err)
	}
	if err := f.UpdateStorageSettings(ctx, adminAcct.ID, StorageSettingsInput{
		MaxUploadMB: 0, DefaultGameQuotaMB: 100, DeletedFileRetentionDays: 30,
	}); !errors.Is(err, ErrMaxUploadMB) {
		t.Errorf("0 max upload = %v, want ErrMaxUploadMB", err)
	}
	if err := f.UpdateStorageSettings(ctx, adminAcct.ID, StorageSettingsInput{
		MaxUploadMB: 10, DefaultGameQuotaMB: 0, DeletedFileRetentionDays: 30,
	}); !errors.Is(err, ErrQuotaMB) {
		t.Errorf("0 quota = %v, want ErrQuotaMB", err)
	}
	if err := f.UpdateStorageSettings(ctx, adminAcct.ID, StorageSettingsInput{
		MaxUploadMB: 10, DefaultGameQuotaMB: 100, DeletedFileRetentionDays: -1,
	}); !errors.Is(err, ErrRetentionDays) {
		t.Errorf("-1 retention = %v, want ErrRetentionDays", err)
	}

	// Save valid settings.
	if err := f.UpdateGeneralSettings(ctx, adminAcct.ID, GeneralSettingsInput{
		SiteName: "Guild Post Office", InvitationLifetimeDays: 14, ResetLifetimeMinutes: 45,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.UpdateStorageSettings(ctx, adminAcct.ID, StorageSettingsInput{
		MaxUploadMB: 25, DefaultGameQuotaMB: 2048, DeletedFileRetentionDays: 14,
	}); err != nil {
		t.Fatal(err)
	}

	ss, err = f.SiteSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ss.SiteName != "Guild Post Office" || ss.InvitationLifetimeDays != 14 || ss.ResetLifetimeMinutes != 45 {
		t.Errorf("updated general settings = %+v", ss)
	}
	if ss.MaxUploadMB() != 25 || ss.DefaultGameQuotaMB() != 2048 || ss.DeletedFileRetentionDays != 14 {
		t.Errorf("updated storage settings = %+v", ss)
	}
}

func TestStorageOverviewAndGameQuota(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminAcct, _ := f.createAccount(t, "admin@example.com", "Admin One", true)
	g1, err := f.CreateGame(ctx, adminAcct.ID, GameInput{Name: "Olympia", Slug: "olympia"})
	if err != nil {
		t.Fatal(err)
	}
	g2, err := f.CreateGame(ctx, adminAcct.ID, GameInput{Name: "T'Nyc", Slug: "tnyc"})
	if err != nil {
		t.Fatal(err)
	}

	// Insert active, soft-deleted (old), soft-deleted (recent), and purged files.
	oldDeleted := f.clock.Add(-40 * 24 * time.Hour).Unix()
	recentDeleted := f.clock.Add(-5 * 24 * time.Hour).Unix()
	now := f.clock.Unix()
	sha := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	if err := f.db.Tx(ctx, func(conn *sqlite.Conn) error {
		stmts := []string{
			`INSERT INTO files (game_id, category, uploaded_by, storage_key, original_name, content_type, size_bytes, sha256, created_at)
			 VALUES (?1, 'resource', ?2, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'a.txt', 'text/plain', 1000, '` + sha + `', ?3)`,
			`INSERT INTO files (game_id, category, uploaded_by, storage_key, original_name, content_type, size_bytes, sha256, created_at, deleted_at)
			 VALUES (?1, 'resource', ?2, 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 'b.txt', 'text/plain', 500, '` + sha + `', ?3, ?4)`,
			`INSERT INTO files (game_id, category, uploaded_by, storage_key, original_name, content_type, size_bytes, sha256, created_at, deleted_at)
			 VALUES (?1, 'resource', ?2, 'cccccccccccccccccccccccccccccccccccccccccccc', 'c.txt', 'text/plain', 250, '` + sha + `', ?3, ?4)`,
			`INSERT INTO files (game_id, category, uploaded_by, storage_key, original_name, content_type, size_bytes, sha256, created_at, deleted_at, purged_at)
			 VALUES (?1, 'resource', ?2, 'dddddddddddddddddddddddddddddddddddddddddddd', 'd.txt', 'text/plain', 9999, '` + sha + `', ?3, ?4, ?3)`,
		}
		if err := store.Exec(conn, stmts[0], g1, adminAcct.ID, now); err != nil {
			return err
		}
		if err := store.Exec(conn, stmts[1], g1, adminAcct.ID, oldDeleted, oldDeleted); err != nil {
			return err
		}
		if err := store.Exec(conn, stmts[2], g1, adminAcct.ID, recentDeleted, recentDeleted); err != nil {
			return err
		}
		return store.Exec(conn, stmts[3], g1, adminAcct.ID, oldDeleted, oldDeleted)
	}); err != nil {
		t.Fatal(err)
	}

	// Custom quota override on g1, default on g2.
	if err := f.UpdateGameQuota(ctx, adminAcct.ID, g1, 250); err != nil {
		t.Fatal(err)
	}
	if err := f.UpdateGameQuota(ctx, adminAcct.ID, 9999, 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing game quota = %v, want ErrNotFound", err)
	}

	ov, err := f.StorageOverview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ov.TotalUsedBytes != 1750 || ov.ActiveBytes != 1000 || ov.RetainedDeletedBytes != 750 {
		t.Errorf("totals = used:%d active:%d retained:%d", ov.TotalUsedBytes, ov.ActiveBytes, ov.RetainedDeletedBytes)
	}
	if ov.EligiblePurgeFiles != 1 || ov.EligiblePurgeBytes != 500 {
		t.Errorf("eligible purge = %d files / %d bytes", ov.EligiblePurgeFiles, ov.EligiblePurgeBytes)
	}
	if len(ov.Games) != 2 || ov.Games[0].GameID != g1 || ov.Games[0].CustomQuotaMB() != 250 || ov.Games[1].GameID != g2 || !ov.Games[1].UsesDefaultQuota() {
		t.Errorf("games = %+v", ov.Games)
	}

	// Clearing custom quota restores default.
	if err := f.UpdateGameQuota(ctx, adminAcct.ID, g1, 0); err != nil {
		t.Fatal(err)
	}
	ov, err = f.StorageOverview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ov.Games[0].UsesDefaultQuota() {
		t.Errorf("expected default quota after reset, got %+v", ov.Games[0])
	}
}

func TestAuditFilteringPaginationAndExport(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminAcct, _ := f.createAccount(t, "admin@example.com", "Admin One", true)
	g1, err := f.CreateGame(ctx, adminAcct.ID, GameInput{Name: "Olympia", Slug: "olympia"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.CreateGame(ctx, adminAcct.ID, GameInput{Name: "Westmarch", Slug: "westmarch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.UpdateGeneralSettings(ctx, adminAcct.ID, GeneralSettingsInput{
		SiteName: "PBeM Exchange", InvitationLifetimeDays: 7, ResetLifetimeMinutes: 60,
	}); err != nil {
		t.Fatal(err)
	}

	// Filter by action prefix.
	page, err := f.AuditEvents(ctx, AuditFilter{Action: "game.", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Events) != 2 {
		t.Fatalf("game.* filter = total %d len %d", page.Total, len(page.Events))
	}

	// Filter by game.
	page, err = f.AuditEvents(ctx, AuditFilter{GameID: g1, Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Events[0].GameName != "Olympia" {
		t.Fatalf("game filter = %+v", page)
	}

	// Filter by text query.
	page, err = f.AuditEvents(ctx, AuditFilter{Query: "westmarch", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Events[0].GameSlug != "westmarch" {
		t.Fatalf("query filter = %+v", page)
	}

	// Pagination.
	p1, err := f.AuditEvents(ctx, AuditFilter{Page: 1, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !p1.HasNext || p1.HasPrev || len(p1.Events) != 2 {
		t.Fatalf("page 1 = %+v", p1)
	}
	p2, err := f.AuditEvents(ctx, AuditFilter{Page: 2, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !p2.HasPrev || len(p2.Events) == 0 {
		t.Fatalf("page 2 = %+v", p2)
	}

	// Export streams all matching rows.
	var exported []AuditEvent
	if err := f.ExportAuditEvents(ctx, AuditFilter{Action: "settings."}, func(e AuditEvent) error {
		exported = append(exported, e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(exported) != 1 || exported[0].Action != "settings.update" {
		t.Fatalf("exported = %+v", exported)
	}
}
