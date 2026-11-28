// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package membership

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/admin"
	"github.com/mdhender/pbem/internal/auth"
	pbmail "github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/store"
)

type outbox struct {
	sent []pbmail.Message
	err  error
}

func (o *outbox) Send(_ context.Context, msg pbmail.Message) error {
	if o.err != nil {
		return o.err
	}
	o.sent = append(o.sent, msg)
	return nil
}

var tokenInLink = regexp.MustCompile(`token=([A-Z0-9]+)`)

func tokenOf(t *testing.T, text string) string {
	t.Helper()
	m := tokenInLink.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no token in %q", text)
	}
	return m[1]
}

type fixture struct {
	*Service
	db    *store.Store
	auth  *auth.Service
	admin *admin.Service
	mail  *outbox
	clock time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "pbem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	box := &outbox{}
	f := &fixture{
		db:    db,
		auth:  auth.New(db, box, "https://pbem.example.com"),
		admin: admin.New(db),
		mail:  box,
		clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}
	f.Service = New(db, box, "https://pbem.example.com/")
	f.Service.now = func() time.Time { return f.clock }
	return f
}

func (f *fixture) account(t *testing.T, email, name string, isAdmin bool) int64 {
	t.Helper()
	in := auth.NewSiteInvitation{Email: email}
	if isAdmin {
		in.SiteRole = auth.RoleAdministrator
	}
	link, err := f.auth.CreateSiteInvitation(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	session, err := f.auth.AcceptNewAccount(t.Context(), tokenOf(t, link), name, "correct horse", "test")
	if err != nil {
		t.Fatal(err)
	}
	acct, _, err := f.auth.Authenticate(t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}
	return acct.ID
}

func (f *fixture) createGame(t *testing.T, adminID int64, name, slug string, gmEmails ...string) int64 {
	t.Helper()
	gameID, err := f.admin.CreateGame(t.Context(), adminID, admin.GameInput{Name: name, Slug: slug})
	if err != nil {
		t.Fatal(err)
	}
	for _, email := range gmEmails {
		if err := f.admin.AssignGamemaster(t.Context(), adminID, gameID, email); err != nil {
			t.Fatal(err)
		}
	}
	return gameID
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

func TestAuthorizationScope(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gm1ID := f.account(t, "gm1@example.com", "GM One", false)
	gm2ID := f.account(t, "gm2@example.com", "GM Two", false)
	playerID := f.account(t, "player@example.com", "Player", false)

	game1 := f.createGame(t, adminID, "Olympia — G4", "olympia-g4", "gm1@example.com")
	game2 := f.createGame(t, adminID, "T'Nyc — Alpha", "tnyc-alpha", "gm2@example.com")

	// Site administrator, GM of another game, and non-members all get ErrForbidden.
	for _, actor := range []int64{adminID, gm2ID, playerID} {
		if _, err := f.GameForGM(ctx, actor, game1); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d GameForGM: %v, want ErrForbidden", actor, err)
		}
		if _, err := f.Roster(ctx, actor, game1); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d Roster: %v, want ErrForbidden", actor, err)
		}
		if _, err := f.CreatePosition(ctx, actor, game1, PositionInput{Identifier: "104"}); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d CreatePosition: %v, want ErrForbidden", actor, err)
		}
		if _, err := f.InvitePlayer(ctx, actor, game1, InvitePlayerInput{Email: "x@example.com", Identifier: "104"}); !errors.Is(err, ErrForbidden) {
			t.Errorf("actor %d InvitePlayer: %v, want ErrForbidden", actor, err)
		}
	}

	// Non-existent game also returns ErrForbidden so callers cannot probe game IDs.
	if _, err := f.Roster(ctx, gm1ID, 999); !errors.Is(err, ErrForbidden) {
		t.Errorf("missing game Roster: %v, want ErrForbidden", err)
	}

	// GM of game 1 cannot revoke an invitation belonging to game 2 or a site invitation.
	siteLink, err := f.auth.CreateSiteInvitation(ctx, auth.NewSiteInvitation{Email: "site@example.com", InvitedBy: adminID})
	if err != nil {
		t.Fatal(err)
	}
	g2Link, err := f.InvitePlayer(ctx, gm2ID, game2, InvitePlayerInput{Email: "p2@example.com", Identifier: "27"})
	if err != nil {
		t.Fatal(err)
	}
	_, g2Invs, err := f.Invitations(ctx, gm2ID, game2)
	if err != nil || len(g2Invs) != 1 {
		t.Fatalf("game 2 invitations = %+v, %v", g2Invs, err)
	}
	if err := f.RevokeInvitation(ctx, gm1ID, game1, g2Invs[0].ID); err != nil {
		t.Fatalf("cross-game revoke err = %v", err)
	}
	if _, err := f.auth.LookupInvitation(ctx, tokenOf(t, g2Link)); err != nil {
		t.Errorf("gm1 revoked game2 invitation: %v", err)
	}
	if err := f.RevokeInvitation(ctx, gm1ID, game1, 1); err != nil {
		t.Fatalf("site revoke err = %v", err)
	}
	if _, err := f.auth.LookupInvitation(ctx, tokenOf(t, siteLink)); err != nil {
		t.Errorf("gm1 revoked site invitation: %v", err)
	}

	// Retired GM loses GM permissions.
	gms, err := f.admin.Gamemasters(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range gms {
		if g.GameID == game1 && g.AccountID == gm1ID {
			if err := f.admin.RevokeGamemaster(ctx, adminID, g.MembershipID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.Roster(ctx, gm1ID, game1); !errors.Is(err, ErrForbidden) {
		t.Errorf("retired GM Roster: %v, want ErrForbidden", err)
	}
}

func TestGameInvitationsAndAcceptance(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gmID := f.account(t, "gm@example.com", "GM", false)
	existingID := f.account(t, "morgan@example.com", "Morgan", false)
	gameID := f.createGame(t, adminID, "Olympia — G4", "olympia-g4", "gm@example.com")

	// Validation errors.
	for _, tc := range []struct {
		name string
		in   InvitePlayerInput
		want error
	}{
		{"bad email", InvitePlayerInput{Email: "nope", Identifier: "104"}, ErrInvalidEmail},
		{"empty identifier", InvitePlayerInput{Email: "a@example.com", Identifier: "  "}, ErrInvalidIdentifier},
		{"path traversal", InvitePlayerInput{Email: "a@example.com", Identifier: "../104"}, ErrInvalidIdentifier},
		{"slash in identifier", InvitePlayerInput{Email: "a@example.com", Identifier: "104/a"}, ErrInvalidIdentifier},
		{"space in identifier", InvitePlayerInput{Email: "a@example.com", Identifier: "104 a"}, ErrInvalidIdentifier},
		{"leading hyphen", InvitePlayerInput{Email: "a@example.com", Identifier: "-104"}, ErrInvalidIdentifier},
		{"too long name", InvitePlayerInput{Email: "a@example.com", Identifier: "104", DisplayName: strings.Repeat("x", 101)}, ErrPositionName},
		{"bad days high", InvitePlayerInput{Email: "a@example.com", Identifier: "104", Days: 31}, ErrInvalidDays},
		{"bad days neg", InvitePlayerInput{Email: "a@example.com", Identifier: "104", Days: -1}, ErrInvalidDays},
	} {
		if _, err := f.InvitePlayer(ctx, gmID, gameID, tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}

	// Invite an existing account to a new position, with email enabled.
	link, err := f.InvitePlayer(ctx, gmID, gameID, InvitePlayerInput{
		Email:       "Morgan@Example.com",
		Identifier:  "104",
		DisplayName: "The Free Lords of Westmarch",
		Days:        5,
		SendEmail:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://pbem.example.com/invitations/accept?token=") {
		t.Fatalf("link = %q", link)
	}
	token := tokenOf(t, link)
	if len(f.mail.sent) != 1 || f.mail.sent[0].To != "morgan@example.com" || tokenOf(t, f.mail.sent[0].Text) != token {
		t.Fatalf("mail = %+v", f.mail.sent)
	}
	if !strings.Contains(f.mail.sent[0].Text, "Olympia — G4") || !strings.Contains(f.mail.sent[0].Text, "104 — The Free Lords of Westmarch") {
		t.Errorf("mail text = %q", f.mail.sent[0].Text)
	}
	// Plaintext token is never stored.
	if n := f.count(t, `SELECT count(*) FROM invitations WHERE token_hash = ?1`, token); n != 0 {
		t.Error("plaintext token stored in invitations")
	}

	// Duplicate pending invitation for the same position (even different case) fails.
	if _, err := f.InvitePlayer(ctx, gmID, gameID, InvitePlayerInput{Email: "other@example.com", Identifier: "104"}); !errors.Is(err, ErrInvitationPending) {
		t.Errorf("duplicate pending invite: %v, want ErrInvitationPending", err)
	}

	// Roster shows the unassigned position with its pending invitation.
	roster, err := f.Roster(ctx, gmID, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if len(roster.Positions) != 1 || roster.Positions[0].PendingInviteEmail != "morgan@example.com" || roster.Positions[0].Assigned() {
		t.Fatalf("positions = %+v", roster.Positions)
	}

	// Existing account accepts via auth.Service; no duplicate account created.
	if err := f.auth.AcceptAsAccount(ctx, token, existingID); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM accounts`); n != 3 {
		t.Errorf("accounts = %d, want 3", n)
	}

	// Inviting to an already-assigned position fails.
	if _, err := f.InvitePlayer(ctx, gmID, gameID, InvitePlayerInput{Email: "other@example.com", Identifier: "104"}); !errors.Is(err, ErrPositionTaken) {
		t.Errorf("taken position invite: %v, want ErrPositionTaken", err)
	}

	// Invite a brand-new user; mail failure still preserves the invitation and link.
	f.mail.err = errors.New("mailgun down")
	link2, err := f.InvitePlayer(ctx, gmID, gameID, InvitePlayerInput{
		Email:       "casey@example.com",
		Identifier:  "105",
		DisplayName: "Black Company",
		SendEmail:   true,
	})
	if err == nil || link2 == "" {
		t.Fatalf("mail failure: link=%q err=%v, want both", link2, err)
	}
	f.mail.err = nil

	// Revoking the pending invitation frees position 105 for a new invitation.
	_, invs, err := f.Invitations(ctx, gmID, gameID)
	if err != nil || len(invs) != 2 {
		t.Fatalf("invitations = %+v, %v", invs, err)
	}
	if invs[0].Email != "casey@example.com" || !invs[0].Pending() || invs[1].Status != "Accepted" {
		t.Fatalf("invitations = %+v", invs)
	}
	if err := f.RevokeInvitation(ctx, gmID, gameID, invs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.auth.LookupInvitation(ctx, tokenOf(t, link2)); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("revoked link lookup: %v", err)
	}

	// Re-inviting for position 105 reuses the unassigned position and preserves its display name when left blank.
	link3, err := f.InvitePlayer(ctx, gmID, gameID, InvitePlayerInput{
		Email:      "taylor@example.com",
		Identifier: "105",
	})
	if err != nil {
		t.Fatal(err)
	}
	inv3, err := f.auth.LookupInvitation(ctx, tokenOf(t, link3))
	if err != nil {
		t.Fatal(err)
	}
	if inv3.PositionCode != "105" || inv3.PositionName != "Black Company" {
		t.Errorf("reused position = %+v", inv3)
	}
	if _, err := f.auth.AcceptNewAccount(ctx, tokenOf(t, link3), "Taylor", "taylor pass", "ua"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM positions WHERE game_id = ?1`, gameID); n != 2 {
		t.Errorf("positions count = %d, want 2", n)
	}
}

func TestPositionsTransfersAndRetirement(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gmID := f.account(t, "gm@example.com", "GM", false)
	morganID := f.account(t, "morgan@example.com", "Morgan", false)
	caseyID := f.account(t, "casey@example.com", "Casey", false)
	game1 := f.createGame(t, adminID, "Olympia — G4", "olympia-g4", "gm@example.com")
	game2 := f.createGame(t, adminID, "T'Nyc — Alpha", "tnyc-alpha", "gm@example.com")

	// Create positions directly and verify case-insensitive uniqueness per game.
	pos104, err := f.CreatePosition(ctx, gmID, game1, PositionInput{Identifier: "F104", DisplayName: "Westmarch"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreatePosition(ctx, gmID, game1, PositionInput{Identifier: "f104"}); !errors.Is(err, ErrIdentifierTaken) {
		t.Errorf("case-insensitive duplicate: %v, want ErrIdentifierTaken", err)
	}
	// Same identifier is allowed in another game.
	if _, err := f.CreatePosition(ctx, gmID, game2, PositionInput{Identifier: "F104"}); err != nil {
		t.Fatalf("same identifier in game2: %v", err)
	}

	// Invite Morgan to F104 and Casey to F105 so both are active players in game1.
	l1, err := f.InvitePlayer(ctx, gmID, game1, InvitePlayerInput{Email: "morgan@example.com", Identifier: "F104"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.auth.AcceptAsAccount(ctx, tokenOf(t, l1), morganID); err != nil {
		t.Fatal(err)
	}
	l2, err := f.InvitePlayer(ctx, gmID, game1, InvitePlayerInput{Email: "casey@example.com", Identifier: "F105", DisplayName: "Black Company"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.auth.AcceptAsAccount(ctx, tokenOf(t, l2), caseyID); err != nil {
		t.Fatal(err)
	}

	roster, err := f.Roster(ctx, gmID, game1)
	if err != nil || len(roster.Players) != 2 {
		t.Fatalf("roster = %+v, %v", roster, err)
	}
	var morganMemID, caseyMemID int64
	for _, p := range roster.Players {
		switch p.AccountID {
		case morganID:
			morganMemID = p.MembershipID
		case caseyID:
			caseyMemID = p.MembershipID
		}
	}

	// Edit position identifier and display name.
	if err := f.UpdatePosition(ctx, gmID, game1, pos104, PositionInput{
		Identifier:  "104",
		DisplayName: "The Free Lords of Westmarch",
		Status:      "active",
	}); err != nil {
		t.Fatal(err)
	}
	// Duplicate identifier on update fails.
	if err := f.UpdatePosition(ctx, gmID, game1, pos104, PositionInput{Identifier: "f105", Status: "active"}); !errors.Is(err, ErrIdentifierTaken) {
		t.Errorf("update to existing identifier: %v, want ErrIdentifierTaken", err)
	}

	// Transfer position 104 from Morgan to Casey: Casey now controls two positions!
	f.clock = f.clock.Add(time.Hour)
	if err := f.AssignPosition(ctx, gmID, game1, pos104, caseyMemID); err != nil {
		t.Fatal(err)
	}
	detail, err := f.PositionByID(ctx, gmID, game1, pos104)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Position.HolderMembershipID != caseyMemID || detail.Position.Identifier != "104" {
		t.Fatalf("position = %+v", detail.Position)
	}
	if len(detail.Assignments) != 2 || !detail.Assignments[0].Current() || detail.Assignments[0].AccountID != caseyID ||
		detail.Assignments[0].AssignedBy != "GM" || detail.Assignments[1].Current() || detail.Assignments[1].AccountID != morganID ||
		detail.Assignments[1].AssignedBy != "" {
		t.Fatalf("assignments = %+v", detail.Assignments)
	}

	// Casey sees both positions on PlayerGame.
	pv, err := f.PlayerGame(ctx, caseyID, game1)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Retired || len(pv.Positions) != 2 {
		t.Fatalf("casey player view = %+v", pv)
	}

	// Retiring Casey ends ALL of Casey's current position assignments, keeping history.
	f.clock = f.clock.Add(time.Hour)
	if err := f.RetirePlayer(ctx, gmID, game1, caseyMemID); err != nil {
		t.Fatal(err)
	}
	pv, err = f.PlayerGame(ctx, caseyID, game1)
	if err != nil {
		t.Fatal(err)
	}
	if !pv.Retired || len(pv.Positions) != 0 || len(pv.HistoricalPositions) != 2 {
		t.Fatalf("retired casey player view = %+v", pv)
	}
	// Cannot assign a position to a retired player.
	if err := f.AssignPosition(ctx, gmID, game1, pos104, caseyMemID); !errors.Is(err, ErrPlayerRetired) {
		t.Errorf("assign to retired player: %v, want ErrPlayerRetired", err)
	}

	// Reactivate Casey, then suspend Casey's site account -> cannot assign to suspended account.
	if err := f.ReactivatePlayer(ctx, gmID, game1, caseyMemID); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.UpdateAccount(ctx, adminID, admin.UpdateAccountInput{
		ID:          caseyID,
		Email:       "casey@example.com",
		DisplayName: "Casey",
		Status:      "suspended",
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.AssignPosition(ctx, gmID, game1, pos104, caseyMemID); !errors.Is(err, ErrAccountSuspended) {
		t.Errorf("assign to suspended account: %v, want ErrAccountSuspended", err)
	}

	// Assign 104 back to Morgan, then unassign it.
	if err := f.AssignPosition(ctx, gmID, game1, pos104, morganMemID); err != nil {
		t.Fatal(err)
	}
	if err := f.AssignPosition(ctx, gmID, game1, pos104, 0); err != nil {
		t.Fatal(err)
	}
	detail, err = f.PositionByID(ctx, gmID, game1, pos104)
	if err != nil || detail.Position.Assigned() {
		t.Fatalf("after unassign: %+v, %v", detail.Position, err)
	}

	// Create a pending invitation for 104, then retire 104: invitation is revoked!
	l3, err := f.InvitePlayer(ctx, gmID, game1, InvitePlayerInput{Email: "new@example.com", Identifier: "104"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.UpdatePosition(ctx, gmID, game1, pos104, PositionInput{Identifier: "104", DisplayName: "Westmarch", Status: "retired"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.auth.LookupInvitation(ctx, tokenOf(t, l3)); !errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("retiring position did not revoke pending invite: %v", err)
	}
	// Cannot assign or invite to a retired position.
	if err := f.AssignPosition(ctx, gmID, game1, pos104, morganMemID); !errors.Is(err, ErrPositionRetired) {
		t.Errorf("assign retired position: %v, want ErrPositionRetired", err)
	}
	if _, err := f.InvitePlayer(ctx, gmID, game1, InvitePlayerInput{Email: "x@example.com", Identifier: "104"}); !errors.Is(err, ErrPositionRetired) {
		t.Errorf("invite to retired position: %v, want ErrPositionRetired", err)
	}

	// Non-player (GM without player role, admin) gets ErrNotMember on PlayerGame.
	if _, err := f.PlayerGame(ctx, gmID, game1); !errors.Is(err, ErrNotMember) {
		t.Errorf("GM PlayerGame: %v, want ErrNotMember", err)
	}
	if _, err := f.PlayerGame(ctx, adminID, game1); !errors.Is(err, ErrNotMember) {
		t.Errorf("admin PlayerGame: %v, want ErrNotMember", err)
	}
}

func TestArchivedGameIsReadOnly(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gmID := f.account(t, "gm@example.com", "GM", false)
	gameID := f.createGame(t, adminID, "Old Game", "old-game", "gm@example.com")
	posID, err := f.CreatePosition(ctx, gmID, gameID, PositionInput{Identifier: "101"})
	if err != nil {
		t.Fatal(err)
	}
	link, err := f.InvitePlayer(ctx, gmID, gameID, InvitePlayerInput{Email: "p@example.com", Identifier: "101"})
	if err != nil {
		t.Fatal(err)
	}

	// Archive the game.
	if err := f.admin.UpdateGame(ctx, adminID, gameID, admin.GameInput{
		Name:   "Old Game",
		Slug:   "old-game",
		Status: "archived",
	}); err != nil {
		t.Fatal(err)
	}

	// Reads still work for the GM.
	if r, err := f.Roster(ctx, gmID, gameID); err != nil || r.Game.Active() {
		t.Fatalf("archived roster = %+v, %v", r, err)
	}
	if _, err := f.PositionByID(ctx, gmID, gameID, posID); err != nil {
		t.Fatalf("archived position detail: %v", err)
	}
	if _, _, err := f.Invitations(ctx, gmID, gameID); err != nil {
		t.Fatalf("archived invitations: %v", err)
	}

	// Mutations fail with ErrGameArchived.
	if _, err := f.CreatePosition(ctx, gmID, gameID, PositionInput{Identifier: "102"}); !errors.Is(err, ErrGameArchived) {
		t.Errorf("CreatePosition archived: %v", err)
	}
	if err := f.UpdatePosition(ctx, gmID, gameID, posID, PositionInput{Identifier: "101", Status: "active"}); !errors.Is(err, ErrGameArchived) {
		t.Errorf("UpdatePosition archived: %v", err)
	}
	if err := f.AssignPosition(ctx, gmID, gameID, posID, 0); !errors.Is(err, ErrGameArchived) {
		t.Errorf("AssignPosition archived: %v", err)
	}
	if _, err := f.InvitePlayer(ctx, gmID, gameID, InvitePlayerInput{Email: "q@example.com", Identifier: "102"}); !errors.Is(err, ErrGameArchived) {
		t.Errorf("InvitePlayer archived: %v", err)
	}
	// Accepting an existing invitation into an archived game also fails cleanly.
	if _, err := f.auth.AcceptNewAccount(ctx, tokenOf(t, link), "Pat", "long enough", "ua"); !errors.Is(err, auth.ErrGameArchived) {
		t.Errorf("accept archived game invite: %v, want auth.ErrGameArchived", err)
	}
}
