// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package turns

import (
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
	"github.com/mdhender/pbem/internal/membership"
	"github.com/mdhender/pbem/internal/store"
)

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
	db      *store.Store
	auth    *auth.Service
	admin   *admin.Service
	members *membership.Service
	clock   time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "pbem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	f := &fixture{
		db:      db,
		auth:    auth.New(db, pbmail.Disabled{}, "https://pbem.example.com"),
		admin:   admin.New(db),
		members: membership.New(db, pbmail.Disabled{}, "https://pbem.example.com"),
		clock:   time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}
	f.Service = New(db)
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

func (f *fixture) addPlayer(t *testing.T, gmID, gameID int64, email, name, identifier string) (accountID, posID int64) {
	t.Helper()
	accountID = f.account(t, email, name, false)
	link, err := f.members.InvitePlayer(t.Context(), gmID, gameID, membership.InvitePlayerInput{
		Email:      email,
		Identifier: identifier,
		Days:       7,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.auth.AcceptAsAccount(t.Context(), tokenOf(t, link), accountID); err != nil {
		t.Fatal(err)
	}
	roster, err := f.members.Roster(t.Context(), gmID, gameID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range roster.Positions {
		if p.Identifier == identifier {
			return accountID, p.ID
		}
	}
	t.Fatalf("position %q not found", identifier)
	return 0, 0
}

func (f *fixture) insertFile(t *testing.T, gameID, turnID, posID int64, category string, uploadedBy int64, key string, deleted bool) int64 {
	t.Helper()
	var id int64
	err := f.db.Tx(t.Context(), func(conn *sqlite.Conn) error {
		var del any
		if deleted {
			del = f.clock.Unix()
		}
		if err := store.Exec(conn,
			`INSERT INTO files (game_id, turn_id, position_id, category, uploaded_by, storage_key,
			                    original_name, content_type, size_bytes, sha256, created_at, deleted_at)
			 VALUES (?1, ?2, ?3, ?4, ?5, ?6, 'file.txt', 'text/plain', 10, ?7, ?8, ?9)`,
			gameID, nullableID(turnID), nullableID(posID), category, uploadedBy, key,
			strings.Repeat("a", 64), f.clock.Unix(), del); err != nil {
			return err
		}
		id = conn.LastInsertRowID()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) queryInt(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.db.Do(t.Context(), func(conn *sqlite.Conn) error {
		return store.Query(conn, query, func(stmt *sqlite.Stmt) error { n = stmt.ColumnInt64(0); return nil }, args...)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestScopedAuthorization(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gm1 := f.account(t, "gm1@example.com", "GM One", false)
	gm2 := f.account(t, "gm2@example.com", "GM Two", false)
	game1 := f.createGame(t, adminID, "Olympia — G4", "olympia-g4", "gm1@example.com")
	_ = f.createGame(t, adminID, "T'Nyc — Alpha", "tnyc-alpha", "gm2@example.com")
	playerID, _ := f.addPlayer(t, gm1, game1, "player@example.com", "Morgan", "104")

	turn1, err := f.CreateTurn(ctx, gm1, game1, TurnInput{Label: "1"})
	if err != nil {
		t.Fatal(err)
	}

	// Site admin without GM membership, GM of another game, and players are all refused.
	for _, actor := range []int64{adminID, gm2, playerID} {
		if _, err := f.Dashboard(ctx, actor, game1); !errors.Is(err, ErrForbidden) {
			t.Errorf("Dashboard(%d) = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.Turns(ctx, actor, game1); !errors.Is(err, ErrForbidden) {
			t.Errorf("Turns(%d) = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.TurnByID(ctx, actor, game1, turn1.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("TurnByID(%d) = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.CreateTurn(ctx, actor, game1, TurnInput{Label: "2"}); !errors.Is(err, ErrForbidden) {
			t.Errorf("CreateTurn(%d) = %v, want ErrForbidden", actor, err)
		}
		if err := f.UpdateTurn(ctx, actor, game1, turn1.ID, TurnInput{Label: "X"}); !errors.Is(err, ErrForbidden) {
			t.Errorf("UpdateTurn(%d) = %v, want ErrForbidden", actor, err)
		}
		if err := f.OpenTurn(ctx, actor, game1, turn1.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("OpenTurn(%d) = %v, want ErrForbidden", actor, err)
		}
		if err := f.LockTurn(ctx, actor, game1, turn1.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("LockTurn(%d) = %v, want ErrForbidden", actor, err)
		}
		if err := f.ReopenTurn(ctx, actor, game1, turn1.ID, "reason"); !errors.Is(err, ErrForbidden) {
			t.Errorf("ReopenTurn(%d) = %v, want ErrForbidden", actor, err)
		}
		if _, err := f.PublishTurn(ctx, actor, game1, turn1.ID, false); !errors.Is(err, ErrForbidden) {
			t.Errorf("PublishTurn(%d) = %v, want ErrForbidden", actor, err)
		}
		if err := f.ArchiveTurn(ctx, actor, game1, turn1.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("ArchiveTurn(%d) = %v, want ErrForbidden", actor, err)
		}
		if err := f.UpdateGameSettings(ctx, actor, game1, true); !errors.Is(err, ErrForbidden) {
			t.Errorf("UpdateGameSettings(%d) = %v, want ErrForbidden", actor, err)
		}
	}

	// Non-existent game ID also returns ErrForbidden to avoid probing.
	if _, err := f.Dashboard(ctx, gm1, 999); !errors.Is(err, ErrForbidden) {
		t.Errorf("Dashboard unknown game = %v, want ErrForbidden", err)
	}
	// Non-existent turn ID inside GM's own game returns ErrNotFound.
	if _, err := f.TurnByID(ctx, gm1, game1, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("TurnByID unknown turn = %v, want ErrNotFound", err)
	}
}

func TestTurnLifecycleAndFiles(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gmID := f.account(t, "gm@example.com", "GM", false)
	gameID := f.createGame(t, adminID, "Olympia — G4", "olympia-g4", "gm@example.com")
	p1Acct, p1Pos := f.addPlayer(t, gmID, gameID, "morgan@example.com", "Morgan", "104")
	_, p2Pos := f.addPlayer(t, gmID, gameID, "casey@example.com", "Casey", "105")

	// Empty game has no current turn.
	dash, err := f.Dashboard(ctx, gmID, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if dash.CurrentTurn != nil {
		t.Fatalf("expected nil CurrentTurn on empty game, got %+v", dash.CurrentTurn)
	}
	if cur, err := f.PlayerCurrentTurn(ctx, gameID); err != nil || cur != nil {
		t.Fatalf("PlayerCurrentTurn = %v, %v; want nil, nil", cur, err)
	}

	// Label validation.
	if _, err := f.CreateTurn(ctx, gmID, gameID, TurnInput{Label: "   "}); !errors.Is(err, ErrInvalidLabel) {
		t.Errorf("blank label = %v, want ErrInvalidLabel", err)
	}
	if _, err := f.CreateTurn(ctx, gmID, gameID, TurnInput{Label: strings.Repeat("x", 65)}); !errors.Is(err, ErrInvalidLabel) {
		t.Errorf("overlong label = %v, want ErrInvalidLabel", err)
	}

	// Create draft turn 1 with custom label and deadline.
	deadline := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	t1, err := f.CreateTurn(ctx, gmID, gameID, TurnInput{Label: "  Spring   1901 ", DeadlineAt: deadline})
	if err != nil {
		t.Fatal(err)
	}
	if t1.Sequence != 1 || t1.Label != "Spring 1901" || t1.State != StateDraft || !t1.DeadlineAt.Equal(deadline) {
		t.Fatalf("unexpected created turn: %+v", t1)
	}

	// Draft turns are invisible to players, visible to GM.
	if cur, err := f.PlayerCurrentTurn(ctx, gameID); err != nil || cur != nil {
		t.Fatalf("PlayerCurrentTurn saw draft turn: %+v, err=%v", cur, err)
	}
	dash, err = f.Dashboard(ctx, gmID, gameID)
	if err != nil || dash.CurrentTurn == nil || dash.CurrentTurn.ID != t1.ID {
		t.Fatalf("GM dashboard did not see draft turn: %+v, err=%v", dash, err)
	}

	// Invalid transitions from draft.
	if err := f.LockTurn(ctx, gmID, gameID, t1.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("lock draft = %v, want ErrInvalidTransition", err)
	}
	if err := f.ReopenTurn(ctx, gmID, gameID, t1.ID, "oops"); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("reopen draft = %v, want ErrInvalidTransition", err)
	}
	if _, err := f.PublishTurn(ctx, gmID, gameID, t1.ID, false); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("publish draft = %v, want ErrInvalidTransition", err)
	}
	if err := f.ArchiveTurn(ctx, gmID, gameID, t1.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("archive draft = %v, want ErrInvalidTransition", err)
	}

	// Edit draft turn.
	if err := f.UpdateTurn(ctx, gmID, gameID, t1.ID, TurnInput{Label: "1", DeadlineAt: deadline}); err != nil {
		t.Fatal(err)
	}

	// Open turn 1.
	f.clock = f.clock.Add(time.Hour)
	if err := f.OpenTurn(ctx, gmID, gameID, t1.ID); err != nil {
		t.Fatal(err)
	}

	// Player now sees open turn 1.
	cur, err := f.PlayerCurrentTurn(ctx, gameID)
	if err != nil || cur == nil || cur.ID != t1.ID || cur.State != StateOpen {
		t.Fatalf("PlayerCurrentTurn = %+v, %v; want open turn 1", cur, err)
	}

	// Create draft turn 2; cannot open while turn 1 is open.
	t2, err := f.CreateTurn(ctx, gmID, gameID, TurnInput{Label: "2"})
	if err != nil {
		t.Fatal(err)
	}
	if t2.Sequence != 2 {
		t.Fatalf("t2.Sequence = %d, want 2", t2.Sequence)
	}
	if err := f.OpenTurn(ctx, gmID, gameID, t2.ID); !errors.Is(err, ErrTurnAlreadyOpen) {
		t.Errorf("open second turn = %v, want ErrTurnAlreadyOpen", err)
	}

	// Edit open turn deadline.
	newDeadline := deadline.Add(24 * time.Hour)
	if err := f.UpdateTurn(ctx, gmID, gameID, t1.ID, TurnInput{Label: "1", DeadlineAt: newDeadline}); err != nil {
		t.Fatal(err)
	}

	// Simulate an active order file and a soft-deleted order file for position 104.
	liveOrderID := f.insertFile(t, gameID, t1.ID, p1Pos, "order", p1Acct, "k-live", false)
	delOrderID := f.insertFile(t, gameID, t1.ID, p1Pos, "order", p1Acct, "k-del", true)

	// Dashboard reflects 2 expected, 1 submitted, 1 missing.
	dash, err = f.Dashboard(ctx, gmID, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if dash.Summary.ExpectedPositions != 2 || dash.Summary.Submitted != 1 || dash.Summary.Missing != 1 {
		t.Fatalf("unexpected summary: %+v", dash.Summary)
	}

	// Lock turn 1: marks live order present_at_lock=1, deleted order present_at_lock=0.
	f.clock = f.clock.Add(time.Hour)
	if err := f.LockTurn(ctx, gmID, gameID, t1.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.queryInt(t, `SELECT present_at_lock FROM files WHERE id = ?1`, liveOrderID); got != 1 {
		t.Errorf("live order present_at_lock = %d, want 1", got)
	}
	if got := f.queryInt(t, `SELECT present_at_lock FROM files WHERE id = ?1`, delOrderID); got != 0 {
		t.Errorf("deleted order present_at_lock = %d, want 0", got)
	}

	// Locked turn is not editable.
	if err := f.UpdateTurn(ctx, gmID, gameID, t1.ID, TurnInput{Label: "1x"}); !errors.Is(err, ErrTurnNotEditable) {
		t.Errorf("edit locked turn = %v, want ErrTurnNotEditable", err)
	}

	// Reopen requires a non-empty reason <= 500 chars.
	if err := f.ReopenTurn(ctx, gmID, gameID, t1.ID, "   "); !errors.Is(err, ErrReopenReasonRequired) {
		t.Errorf("blank reopen reason = %v, want ErrReopenReasonRequired", err)
	}
	if err := f.ReopenTurn(ctx, gmID, gameID, t1.ID, strings.Repeat("r", 501)); !errors.Is(err, ErrReopenReasonTooLong) {
		t.Errorf("long reopen reason = %v, want ErrReopenReasonTooLong", err)
	}

	// Reopen turn 1: resets present_at_lock and records audited reason.
	f.clock = f.clock.Add(time.Hour)
	if err := f.ReopenTurn(ctx, gmID, gameID, t1.ID, "Player 105 had a late fix"); err != nil {
		t.Fatal(err)
	}
	if got := f.queryInt(t, `SELECT present_at_lock FROM files WHERE id = ?1`, liveOrderID); got != 0 {
		t.Errorf("reopened order present_at_lock = %d, want 0", got)
	}
	detail, err := f.TurnByID(ctx, gmID, gameID, t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !detail.Turn.IsOpen() || !detail.Turn.LockedAt.IsZero() {
		t.Fatalf("reopened turn state/locked_at wrong: %+v", detail.Turn)
	}
	if len(detail.ReopenEvents) != 1 || detail.ReopenEvents[0].Reason != "Player 105 had a late fix" || detail.ReopenEvents[0].ActorName != "GM" {
		t.Fatalf("unexpected reopen events: %+v", detail.ReopenEvents)
	}

	// Re-lock turn 1.
	f.clock = f.clock.Add(time.Hour)
	if err := f.LockTurn(ctx, gmID, gameID, t1.ID); err != nil {
		t.Fatal(err)
	}

	// Stage private + shared + deleted reports on turn 1.
	priv1 := f.insertFile(t, gameID, t1.ID, p1Pos, "private_report", gmID, "rep-1", false)
	priv2 := f.insertFile(t, gameID, t1.ID, p2Pos, "private_report", gmID, "rep-2", false)
	shared := f.insertFile(t, gameID, t1.ID, 0, "shared_report", gmID, "rep-shared", false)
	delRep := f.insertFile(t, gameID, t1.ID, p1Pos, "private_report", gmID, "rep-del", true)

	detail, err = f.TurnByID(ctx, gmID, gameID, t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Summary.StagedPrivate != 2 || detail.Summary.StagedShared != 1 || detail.Summary.StagedRecipients != 2 {
		t.Fatalf("unexpected staged report summary: %+v", detail.Summary)
	}
	if detail.NextDraft == nil || detail.NextDraft.ID != t2.ID {
		t.Fatalf("expected NextDraft = turn 2, got %+v", detail.NextDraft)
	}

	// Publish turn 1 with openNext=true: atomically publishes reports AND opens draft turn 2!
	f.clock = f.clock.Add(time.Hour)
	pubRes, err := f.PublishTurn(ctx, gmID, gameID, t1.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !pubRes.PublishedTurn.IsPublished() || pubRes.OpenedTurn == nil || pubRes.OpenedTurn.ID != t2.ID {
		t.Fatalf("unexpected publish result: %+v", pubRes)
	}
	for _, fid := range []int64{priv1, priv2, shared} {
		if got := f.queryInt(t, `SELECT coalesce(published_at, 0) FROM files WHERE id = ?1`, fid); got == 0 {
			t.Errorf("report file %d was not published", fid)
		}
	}
	if got := f.queryInt(t, `SELECT coalesce(published_at, 0) FROM files WHERE id = ?1`, delRep); got != 0 {
		t.Errorf("deleted staged report was unexpectedly published")
	}

	// Archive published turn 1.
	f.clock = f.clock.Add(time.Hour)
	if err := f.ArchiveTurn(ctx, gmID, gameID, t1.ID); err != nil {
		t.Fatal(err)
	}
	detail, err = f.TurnByID(ctx, gmID, gameID, t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !detail.Turn.IsArchived() || detail.Turn.ArchivedAt.IsZero() {
		t.Fatalf("turn 1 not archived: %+v", detail.Turn)
	}

	// Lock turn 2 and publish with openNext=true when no draft exists -> creates and opens Turn 3!
	if err := f.LockTurn(ctx, gmID, gameID, t2.ID); err != nil {
		t.Fatal(err)
	}
	pubRes2, err := f.PublishTurn(ctx, gmID, gameID, t2.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if pubRes2.OpenedTurn == nil || pubRes2.OpenedTurn.Sequence != 3 || pubRes2.OpenedTurn.Label != "3" || !pubRes2.OpenedTurn.IsOpen() {
		t.Fatalf("expected auto-created open turn 3, got %+v", pubRes2.OpenedTurn)
	}

	// Turns list is newest first: 3, 2, 1.
	list, err := f.Turns(ctx, gmID, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Turns) != 3 || list.Turns[0].Sequence != 3 || list.Turns[1].Sequence != 2 || list.Turns[2].Sequence != 1 {
		t.Fatalf("unexpected turns list order: %+v", list.Turns)
	}
}

func TestOpenTurnBlocksReopenAndPublishOpenNext(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gmID := f.account(t, "gm@example.com", "GM", false)
	gameID := f.createGame(t, adminID, "Olympia", "olympia", "gm@example.com")

	t1, err := f.CreateTurn(ctx, gmID, gameID, TurnInput{Label: "1"})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := f.CreateTurn(ctx, gmID, gameID, TurnInput{Label: "2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.OpenTurn(ctx, gmID, gameID, t1.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.LockTurn(ctx, gmID, gameID, t1.ID); err != nil {
		t.Fatal(err)
	}
	// Open turn 2 while turn 1 is still locked.
	if err := f.OpenTurn(ctx, gmID, gameID, t2.ID); err != nil {
		t.Fatal(err)
	}

	// Reopening turn 1 fails because turn 2 is already open.
	if err := f.ReopenTurn(ctx, gmID, gameID, t1.ID, "late fix"); !errors.Is(err, ErrTurnAlreadyOpen) {
		t.Errorf("reopen while another turn open = %v, want ErrTurnAlreadyOpen", err)
	}

	// Publishing turn 1 with openNext=true fails atomically because turn 2 is already open.
	if _, err := f.PublishTurn(ctx, gmID, gameID, t1.ID, true); !errors.Is(err, ErrTurnAlreadyOpen) {
		t.Errorf("publish(openNext=true) while another turn open = %v, want ErrTurnAlreadyOpen", err)
	}
	detail, err := f.TurnByID(ctx, gmID, gameID, t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !detail.Turn.IsLocked() {
		t.Fatalf("turn 1 should remain locked after failed publish(openNext=true), got %s", detail.Turn.State)
	}

	// Publishing turn 1 with openNext=false succeeds even while turn 2 is open.
	if _, err := f.PublishTurn(ctx, gmID, gameID, t1.ID, false); err != nil {
		t.Fatalf("publish(openNext=false) = %v, want nil", err)
	}
}

func TestDeadlinesSettingsAndArchivedGame(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	adminID := f.account(t, "admin@example.com", "Admin", true)
	gmID := f.account(t, "gm@example.com", "GM", false)
	gameID := f.createGame(t, adminID, "Olympia", "olympia", "gm@example.com")

	deadline := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	openTurn := Turn{State: StateOpen, DeadlineAt: deadline}
	if !openTurn.AcceptingOrders(deadline.Add(-time.Minute), false) {
		t.Error("should accept orders before deadline")
	}
	if !openTurn.AcceptingOrders(deadline, false) {
		t.Error("should accept orders at exact deadline")
	}
	if openTurn.AcceptingOrders(deadline.Add(time.Second), false) {
		t.Error("should reject late orders when acceptLate is false")
	}
	if !openTurn.AcceptingOrders(deadline.Add(time.Second), true) {
		t.Error("should accept late orders when acceptLate is true")
	}
	lockedTurn := Turn{State: StateLocked, DeadlineAt: deadline}
	if lockedTurn.AcceptingOrders(deadline.Add(-time.Hour), true) {
		t.Error("locked turn must never accept orders")
	}

	// GM toggles late-order setting.
	if err := f.UpdateGameSettings(ctx, gmID, gameID, true); err != nil {
		t.Fatal(err)
	}
	g, err := f.GameSettings(ctx, gmID, gameID)
	if err != nil || !g.AcceptLateOrders {
		t.Fatalf("GameSettings = %+v, %v; want AcceptLateOrders=true", g, err)
	}

	// Archive game: mutations are rejected.
	if err := f.admin.UpdateGame(ctx, adminID, gameID, admin.GameInput{
		Name: "Olympia", Slug: "olympia", Status: "archived", AcceptLateOrders: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateTurn(ctx, gmID, gameID, TurnInput{Label: "1"}); !errors.Is(err, ErrGameArchived) {
		t.Errorf("CreateTurn on archived game = %v, want ErrGameArchived", err)
	}
	if err := f.UpdateGameSettings(ctx, gmID, gameID, false); !errors.Is(err, ErrGameArchived) {
		t.Errorf("UpdateGameSettings on archived game = %v, want ErrGameArchived", err)
	}
}
