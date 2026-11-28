// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package admin

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/store"
)

type outbox struct {
	sent []mail.Message
}

func (o *outbox) Send(_ context.Context, msg mail.Message) error {
	o.sent = append(o.sent, msg)
	return nil
}

var tokenInLink = regexp.MustCompile(`token=([A-Z0-9]+)`)

type fixture struct {
	*Service
	auth  *auth.Service
	db    *store.Store
	clock time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "pbem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := &fixture{
		db:    db,
		clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}
	f.Service = New(db)
	f.Service.now = func() time.Time { return f.clock }
	f.auth = auth.New(db, &outbox{}, "https://pbem.example.com")
	return f
}

func (f *fixture) createAccount(t *testing.T, email, name string, isAdmin bool) (auth.Account, string) {
	t.Helper()
	in := auth.NewSiteInvitation{Email: email}
	if isAdmin {
		in.SiteRole = auth.RoleAdministrator
	}
	link, err := f.auth.CreateSiteInvitation(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	m := tokenInLink.FindStringSubmatch(link)
	if m == nil {
		t.Fatalf("no token in %q", link)
	}
	sess, err := f.auth.AcceptNewAccount(t.Context(), m[1], name, "long enough", "test")
	if err != nil {
		t.Fatal(err)
	}
	acct, _, err := f.auth.Authenticate(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return acct, sess
}

func (f *fixture) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	err := f.db.Do(t.Context(), func(conn *sqlite.Conn) error {
		return store.Query(conn, query, func(stmt *sqlite.Stmt) error { n = stmt.ColumnInt64(0); return nil }, args...)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAccountsAndSuspension(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminAcct, _ := f.createAccount(t, "admin@example.com", "Admin One", true)
	playerAcct, playerSess := f.createAccount(t, "player@example.com", "Morgan", false)

	// Listing and search.
	all, err := f.Accounts(ctx, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("accounts = %+v, %v", all, err)
	}
	found, err := f.Accounts(ctx, "MORGAN")
	if err != nil || len(found) != 1 || found[0].ID != playerAcct.ID {
		t.Fatalf("search MORGAN = %+v, %v", found, err)
	}
	// Wildcards in search are treated literally.
	if wild, err := f.Accounts(ctx, "%"); err != nil || len(wild) != 0 {
		t.Errorf("search %% = %+v, %v", wild, err)
	}

	// Admin cannot suspend themselves.
	err = f.UpdateAccount(ctx, adminAcct.ID, UpdateAccountInput{
		ID: adminAcct.ID, Email: adminAcct.Email, DisplayName: adminAcct.DisplayName, Status: "suspended",
	})
	if !errors.Is(err, ErrCannotSuspendSelf) {
		t.Errorf("self-suspend: %v", err)
	}

	// Duplicate email and invalid inputs are rejected.
	if err := f.UpdateAccount(ctx, adminAcct.ID, UpdateAccountInput{
		ID: playerAcct.ID, Email: "admin@example.com", DisplayName: "Morgan", Status: "active",
	}); !errors.Is(err, ErrEmailTaken) {
		t.Errorf("duplicate email: %v", err)
	}
	if err := f.UpdateAccount(ctx, adminAcct.ID, UpdateAccountInput{
		ID: playerAcct.ID, Email: "bad", DisplayName: "Morgan", Status: "active",
	}); !errors.Is(err, ErrInvalidEmail) {
		t.Errorf("invalid email: %v", err)
	}
	if err := f.UpdateAccount(ctx, adminAcct.ID, UpdateAccountInput{
		ID: playerAcct.ID, Email: playerAcct.Email, DisplayName: "  ", Status: "active",
	}); !errors.Is(err, ErrDisplayName) {
		t.Errorf("blank name: %v", err)
	}
	if err := f.UpdateAccount(ctx, adminAcct.ID, UpdateAccountInput{
		ID: playerAcct.ID, Email: playerAcct.Email, DisplayName: "Morgan", Status: "deleted",
	}); !errors.Is(err, ErrInvalidStatus) {
		t.Errorf("invalid status: %v", err)
	}

	// Open a password reset for player, then suspend them.
	if err := f.auth.RequestPasswordReset(ctx, playerAcct.Email, adminAcct.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.UpdateAccount(ctx, adminAcct.ID, UpdateAccountInput{
		ID: playerAcct.ID, Email: "morgan@example.com", DisplayName: "Morgan le Fay", Status: "suspended",
	}); err != nil {
		t.Fatal(err)
	}

	// Suspension explicitly revokes sessions and cancels open password resets.
	if n := f.count(t, `SELECT count(*) FROM sessions WHERE account_id = ?1 AND revoked_at IS NULL`, playerAcct.ID); n != 0 {
		t.Errorf("%d unrevoked sessions remain after suspension", n)
	}
	if n := f.count(t, `SELECT count(*) FROM password_resets WHERE account_id = ?1 AND used_at IS NULL`, playerAcct.ID); n != 0 {
		t.Errorf("%d open password resets remain after suspension", n)
	}
	if _, _, err := f.auth.Authenticate(ctx, playerSess); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("authenticate while suspended: %v", err)
	}

	// Reactivating the account must NOT resurrect pre-suspension sessions.
	if err := f.UpdateAccount(ctx, adminAcct.ID, UpdateAccountInput{
		ID: playerAcct.ID, Email: "morgan@example.com", DisplayName: "Morgan le Fay", Status: "active",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.auth.Authenticate(ctx, playerSess); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("old session revived after reactivation: %v", err)
	}

	got, _, err := f.AccountByID(ctx, playerAcct.ID)
	if err != nil || got.Email != "morgan@example.com" || got.DisplayName != "Morgan le Fay" || !got.Active() {
		t.Errorf("account = %+v, %v", got, err)
	}

	// Cannot suspend the last active administrator (even by system actor 0).
	if err := f.UpdateAccount(ctx, 0, UpdateAccountInput{
		ID: adminAcct.ID, Email: adminAcct.Email, DisplayName: adminAcct.DisplayName, Status: "suspended",
	}); !errors.Is(err, ErrLastAdministrator) {
		t.Errorf("suspend last admin: %v", err)
	}
}

func TestGamesCRUD(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	adminAcct, _ := f.createAccount(t, "admin@example.com", "Admin", true)

	for _, bad := range []GameInput{
		{Name: "  ", Slug: "valid"},
		{Name: "Olympia", Slug: ""},
		{Name: "Olympia", Slug: "Olympia"},
		{Name: "Olympia", Slug: "-lead"},
		{Name: "Olympia", Slug: "trail-"},
		{Name: "Olympia", Slug: "two--hyphens"},
		{Name: "Olympia", Slug: "bad/slug"},
	} {
		if _, err := f.CreateGame(ctx, adminAcct.ID, bad); err == nil {
			t.Errorf("CreateGame(%+v) succeeded, want error", bad)
		}
	}

	id1, err := f.CreateGame(ctx, adminAcct.ID, GameInput{
		Name: "Olympia — G4", Slug: "olympia-g4", AcceptLateOrders: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateGame(ctx, adminAcct.ID, GameInput{
		Name: "Duplicate", Slug: "olympia-g4",
	}); !errors.Is(err, ErrSlugTaken) {
		t.Errorf("duplicate slug: %v", err)
	}
	id2, err := f.CreateGame(ctx, adminAcct.ID, GameInput{
		Name: "Alpha Campaign", Slug: "alpha",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Archive Alpha; active games appear first in Games().
	if err := f.UpdateGame(ctx, adminAcct.ID, id2, GameInput{
		Name: "Alpha Campaign", Slug: "alpha", Status: "archived",
	}); err != nil {
		t.Fatal(err)
	}
	list, err := f.Games(ctx)
	if err != nil || len(list) != 2 || list[0].ID != id1 || !list[0].AcceptLateOrders || list[1].ID != id2 || list[1].Active() || list[1].ArchivedAt.IsZero() {
		t.Fatalf("games = %+v, %v", list, err)
	}
	active, err := f.ActiveGames(ctx)
	if err != nil || len(active) != 1 || active[0].ID != id1 {
		t.Fatalf("active games = %+v, %v", active, err)
	}

	// Reactivate clears archived_at.
	if err := f.UpdateGame(ctx, adminAcct.ID, id2, GameInput{
		Name: "Alpha II", Slug: "alpha-2", AcceptLateOrders: true, Status: "active",
	}); err != nil {
		t.Fatal(err)
	}
	g2, _, err := f.GameByID(ctx, id2)
	if err != nil || g2.Name != "Alpha II" || g2.Slug != "alpha-2" || !g2.Active() || !g2.ArchivedAt.IsZero() || !g2.AcceptLateOrders {
		t.Errorf("reactivated game = %+v, %v", g2, err)
	}
}

func TestRoles(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	admin1, _ := f.createAccount(t, "admin1@example.com", "Admin One", true)
	user2, _ := f.createAccount(t, "user2@example.com", "User Two", false)
	user3, _ := f.createAccount(t, "user3@example.com", "User Three", false)

	// Site administrator grants and revocations.
	if err := f.GrantAdministrator(ctx, admin1.ID, "nobody@example.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("grant unknown: %v", err)
	}
	if err := f.GrantAdministrator(ctx, admin1.ID, "admin1@example.com"); !errors.Is(err, ErrAlreadyAdministrator) {
		t.Errorf("grant already admin: %v", err)
	}
	if err := f.RevokeAdministrator(ctx, admin1.ID, admin1.ID); !errors.Is(err, ErrCannotRevokeSelf) {
		t.Errorf("self revoke: %v", err)
	}
	if err := f.RevokeAdministrator(ctx, 0, admin1.ID); !errors.Is(err, ErrLastAdministrator) {
		t.Errorf("revoke last admin: %v", err)
	}
	if err := f.GrantAdministrator(ctx, admin1.ID, "USER2@example.com"); err != nil {
		t.Fatal(err)
	}
	admins, err := f.Administrators(ctx)
	if err != nil || len(admins) != 2 {
		t.Fatalf("admins = %+v, %v", admins, err)
	}
	if err := f.RevokeAdministrator(ctx, admin1.ID, user2.ID); err != nil {
		t.Fatal(err)
	}
	admins, _ = f.Administrators(ctx)
	if len(admins) != 1 || admins[0].AccountID != admin1.ID {
		t.Errorf("admins after revoke = %+v", admins)
	}

	// Suspended accounts cannot receive site or game roles.
	if err := f.UpdateAccount(ctx, admin1.ID, UpdateAccountInput{
		ID: user3.ID, Email: user3.Email, DisplayName: user3.DisplayName, Status: "suspended",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.GrantAdministrator(ctx, admin1.ID, user3.Email); !errors.Is(err, ErrAccountSuspended) {
		t.Errorf("grant admin to suspended: %v", err)
	}

	// Multiple gamemasters per game, revoke (soft-retire), and re-assign.
	gameID, err := f.CreateGame(ctx, admin1.ID, GameInput{Name: "Olympia", Slug: "olympia"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.AssignGamemaster(ctx, admin1.ID, gameID, user3.Email); !errors.Is(err, ErrAccountSuspended) {
		t.Errorf("assign suspended gm: %v", err)
	}
	if err := f.AssignGamemaster(ctx, admin1.ID, gameID, user2.Email); err != nil {
		t.Fatal(err)
	}
	if err := f.AssignGamemaster(ctx, admin1.ID, gameID, admin1.Email); err != nil {
		t.Fatal(err)
	}
	if err := f.AssignGamemaster(ctx, admin1.ID, gameID, user2.Email); !errors.Is(err, ErrAlreadyGamemaster) {
		t.Errorf("duplicate gm: %v", err)
	}
	gms, err := f.Gamemasters(ctx)
	if err != nil || len(gms) != 2 {
		t.Fatalf("gamemasters = %+v, %v", gms, err)
	}

	// Revoke user2's gamemaster role; row is retired, not deleted, and can be re-assigned.
	var user2MemID int64
	for _, gm := range gms {
		if gm.AccountID == user2.ID {
			user2MemID = gm.MembershipID
		}
	}
	if err := f.RevokeGamemaster(ctx, admin1.ID, user2MemID); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM memberships WHERE id = ?1 AND status = 'retired' AND retired_at IS NOT NULL`, user2MemID); n != 1 {
		t.Error("revoked gamemaster membership was not retired")
	}
	if err := f.AssignGamemaster(ctx, admin1.ID, gameID, user2.Email); err != nil {
		t.Errorf("re-assign retired gm: %v", err)
	}

	// Archived games reject new gamemaster assignments.
	if err := f.UpdateGame(ctx, admin1.ID, gameID, GameInput{
		Name: "Olympia", Slug: "olympia", Status: "archived",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.AssignGamemaster(ctx, admin1.ID, gameID, "nobody@example.com"); !errors.Is(err, ErrGameArchived) {
		t.Errorf("assign gm to archived game: %v", err)
	}

	// Overview summarizes counts and recent audit activity.
	ov, err := f.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Accounts != 3 || ov.ActiveAccounts != 2 || ov.SuspendedAccounts != 1 || ov.ArchivedGames != 1 || len(ov.RecentActivity) == 0 {
		t.Errorf("overview = %+v", ov)
	}
}
