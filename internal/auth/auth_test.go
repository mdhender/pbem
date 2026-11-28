// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package auth

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	pbmail "github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/store"
)

// outbox is a Mailer that keeps what it is asked to send.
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

// lastToken returns the token in the most recent message.
func (o *outbox) lastToken(t *testing.T) string {
	t.Helper()
	if len(o.sent) == 0 {
		t.Fatal("no mail was sent")
	}
	return tokenOf(t, o.sent[len(o.sent)-1].Text)
}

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
	f := &fixture{db: db, mail: &outbox{}, clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	f.Service = New(db, f.mail, "https://pbem.example.com/")
	f.Service.now = func() time.Time { return f.clock }
	return f
}

// account creates an account through a site invitation and returns its
// session token.
func (f *fixture) account(t *testing.T, email, password string, admin bool) string {
	t.Helper()
	in := NewSiteInvitation{Email: email}
	if admin {
		in.SiteRole = RoleAdministrator
	}
	link, err := f.CreateSiteInvitation(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	session, err := f.AcceptNewAccount(t.Context(), tokenOf(t, link), "Name of "+email, password, "test")
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func (f *fixture) exec(t *testing.T, script string) {
	t.Helper()
	err := f.db.Tx(t.Context(), func(conn *sqlite.Conn) error {
		for stmt := range strings.SplitSeq(script, ";") {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if err := store.Exec(conn, stmt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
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

func TestInvitationCreatesAccount(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	link, err := f.CreateSiteInvitation(ctx, NewSiteInvitation{Email: " Admin@Example.com ", SiteRole: RoleAdministrator, SendEmail: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://pbem.example.com/invitations/accept?token=") {
		t.Errorf("link = %q", link)
	}
	token := tokenOf(t, link)
	if got := f.mail.lastToken(t); got != token {
		t.Errorf("emailed token %q, returned token %q", got, token)
	}
	if f.mail.sent[0].To != "admin@example.com" {
		t.Errorf("mailed to %q", f.mail.sent[0].To)
	}
	if n := f.count(t, `SELECT count(*) FROM invitations WHERE token_hash = ?1`, token); n != 0 {
		t.Error("the token itself is stored")
	}

	inv, err := f.LookupInvitation(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Email != "admin@example.com" || inv.AccountExists || inv.Scope() != "Site administrator" {
		t.Errorf("invitation = %+v", inv)
	}

	if _, err := f.AcceptNewAccount(ctx, token, "Morgan", "short", "ua"); !errors.Is(err, ErrPasswordLength) {
		t.Errorf("short password: %v", err)
	}
	if _, err := f.AcceptNewAccount(ctx, token, "  ", "long enough", "ua"); !errors.Is(err, ErrDisplayName) {
		t.Errorf("blank name: %v", err)
	}
	session, err := f.AcceptNewAccount(ctx, token, " Morgan  le Fay ", "long enough", "ua")
	if err != nil {
		t.Fatal(err)
	}
	acct, _, err := f.Authenticate(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "admin@example.com" || acct.DisplayName != "Morgan le Fay" || !acct.Admin {
		t.Errorf("account = %+v", acct)
	}

	// The link is single use.
	if _, err := f.LookupInvitation(ctx, token); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("lookup after use: %v", err)
	}
	if _, err := f.AcceptNewAccount(ctx, token, "Again", "long enough", "ua"); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("accept after use: %v", err)
	}
}

func TestInvitationExpiresAndRevokes(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	link, err := f.CreateSiteInvitation(ctx, NewSiteInvitation{Email: "a@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(InvitationLifetime - time.Second)
	if _, err := f.LookupInvitation(ctx, tokenOf(t, link)); err != nil {
		t.Errorf("just before expiry: %v", err)
	}
	f.clock = f.clock.Add(time.Second)
	if _, err := f.LookupInvitation(ctx, tokenOf(t, link)); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("at expiry: %v", err)
	}

	link, err = f.CreateSiteInvitation(ctx, NewSiteInvitation{Email: "b@example.com", Days: 2})
	if err != nil {
		t.Fatal(err)
	}
	list, err := f.Invitations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Email != "b@example.com" || list[0].Status != "Pending" || list[1].Status != "Expired" {
		t.Fatalf("invitations = %+v", list)
	}
	if err := f.RevokeInvitation(ctx, list[0].ID, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.LookupInvitation(ctx, tokenOf(t, link)); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("after revoke: %v", err)
	}

	for _, in := range []NewSiteInvitation{
		{Email: "not an address"},
		{Email: "Name <a@example.com>"},
		{Email: "a@example.com", Days: 31},
		{Email: "a@example.com", SiteRole: "owner"},
	} {
		if _, err := f.CreateSiteInvitation(ctx, in); err == nil {
			t.Errorf("%+v: accepted", in)
		}
	}
}

func TestInvitationMailFailureKeepsLink(t *testing.T) {
	f := newFixture(t)
	f.mail.err = errors.New("smtp is down")
	link, err := f.CreateSiteInvitation(t.Context(), NewSiteInvitation{Email: "a@example.com", SendEmail: true})
	if err == nil || link == "" {
		t.Fatalf("link %q, err %v; want both", link, err)
	}
	if _, err := f.LookupInvitation(t.Context(), tokenOf(t, link)); err != nil {
		t.Errorf("link does not work: %v", err)
	}
}

// TestGameInvitation covers accepting a game invitation with an existing
// account: it adds a membership and a position, and no second account.
func TestGameInvitation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	gm := f.account(t, "gm@example.com", "gm password", false)
	player := f.account(t, "player@example.com", "player password", false)
	gmAcct, _, _ := f.Authenticate(ctx, gm)
	playerAcct, _, _ := f.Authenticate(ctx, player)

	f.exec(t, `
		INSERT INTO games (id, slug, name, created_at) VALUES (1, 'olympia-g4', 'Olympia — G4', 0);
		INSERT INTO positions (id, game_id, identifier, display_name, created_at) VALUES (1, 1, '104', 'Westmarch', 0);
		INSERT INTO invitations (token_hash, email, game_id, role, position_id, invited_by, created_at, expires_at)
		VALUES ('`+digestOf("PLAYERTOKEN")+`', 'player@example.com', 1, 'player', 1, 1, 0, 9999999999);
		INSERT INTO invitations (token_hash, email, game_id, role, position_id, invited_by, created_at, expires_at)
		VALUES ('`+digestOf("RIVALTOKEN")+`', 'gm@example.com', 1, 'player', 1, 1, 0, 9999999999)
	`)

	inv, err := f.LookupInvitation(ctx, "PLAYERTOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if !inv.AccountExists || inv.Scope() != "Olympia — G4 · Player, 104 — Westmarch" {
		t.Errorf("invitation = %+v, scope %q", inv, inv.Scope())
	}

	if _, err := f.AcceptNewAccount(ctx, "PLAYERTOKEN", "Dup", "long enough", "ua"); !errors.Is(err, ErrAccountExists) {
		t.Errorf("new account for a known address: %v", err)
	}
	if _, err := f.AcceptWithPassword(ctx, "PLAYERTOKEN", "wrong password", "ua"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("wrong password: %v", err)
	}
	session, err := f.AcceptWithPassword(ctx, "PLAYERTOKEN", "player password", "ua")
	if err != nil {
		t.Fatal(err)
	}
	if acct, _, err := f.Authenticate(ctx, session); err != nil || acct.ID != playerAcct.ID {
		t.Errorf("signed in as %+v, %v", acct, err)
	}
	if n := f.count(t, `SELECT count(*) FROM accounts`); n != 2 {
		t.Errorf("%d accounts, want 2", n)
	}

	list, err := f.Memberships(ctx, playerAcct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].GameName != "Olympia — G4" || list[0].Role != "player" ||
		len(list[0].Positions) != 1 || list[0].Positions[0] != "104 — Westmarch" {
		t.Errorf("memberships = %+v", list)
	}

	// The position is now controlled; a second invitation to it fails whole.
	if err := f.AcceptAsAccount(ctx, "RIVALTOKEN", gmAcct.ID); !errors.Is(err, ErrPositionTaken) {
		t.Errorf("taken position: %v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM memberships WHERE account_id = ?1`, gmAcct.ID); n != 0 {
		t.Error("a failed acceptance left a membership behind")
	}
	if _, err := f.LookupInvitation(ctx, "RIVALTOKEN"); err != nil {
		t.Errorf("a failed acceptance used the invitation: %v", err)
	}
}

func TestLoginAndSessions(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	first := f.account(t, "p@example.com", "correct horse", false)

	for _, tc := range []struct{ email, password string }{
		{"p@example.com", "wrong horse"},
		{"nobody@example.com", "correct horse"},
		{"not an address", "correct horse"},
		{"p@example.com", ""},
	} {
		if _, err := f.Login(ctx, tc.email, tc.password, "ua"); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("login %q/%q: %v", tc.email, tc.password, err)
		}
	}

	second, err := f.Login(ctx, "P@Example.COM", "correct horse", strings.Repeat("x", 500))
	if err != nil {
		t.Fatal(err)
	}
	acct, secondID, err := f.Authenticate(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	list, err := f.Sessions(ctx, acct.ID, secondID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || !list[0].Current || list[1].Current || len(list[0].UserAgent) != maxUserAgent {
		t.Fatalf("sessions = %+v", list)
	}

	// Another account cannot revoke this account's session.
	other := f.account(t, "q@example.com", "another horse", false)
	otherAcct, _, _ := f.Authenticate(ctx, other)
	if err := f.RevokeSession(ctx, otherAcct.ID, secondID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Authenticate(ctx, second); err != nil {
		t.Errorf("session revoked by another account: %v", err)
	}

	if err := f.RevokeOtherSessions(ctx, acct.ID, secondID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Authenticate(ctx, first); !errors.Is(err, ErrNotFound) {
		t.Errorf("first session after revoke-others: %v", err)
	}
	if err := f.Logout(ctx, second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Authenticate(ctx, second); !errors.Is(err, ErrNotFound) {
		t.Errorf("after logout: %v", err)
	}

	// Sessions expire, and suspension ends them at once.
	third, _ := f.Login(ctx, "p@example.com", "correct horse", "ua")
	f.exec(t, `UPDATE accounts SET status = 'suspended' WHERE email = 'p@example.com'`)
	if _, _, err := f.Authenticate(ctx, third); !errors.Is(err, ErrNotFound) {
		t.Errorf("suspended account's session: %v", err)
	}
	if _, err := f.Login(ctx, "p@example.com", "correct horse", "ua"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("suspended login: %v", err)
	}
	f.clock = f.clock.Add(SessionLifetime)
	if _, _, err := f.Authenticate(ctx, other); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired session: %v", err)
	}
}

func TestChangePassword(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	old := f.account(t, "p@example.com", "first password", false)
	current, _ := f.Login(ctx, "p@example.com", "first password", "ua")
	acct, currentID, _ := f.Authenticate(ctx, current)

	if err := f.ChangePassword(ctx, acct.ID, currentID, "wrong", "second password"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("wrong current password: %v", err)
	}
	if err := f.ChangePassword(ctx, acct.ID, currentID, "first password", "short"); !errors.Is(err, ErrPasswordLength) {
		t.Errorf("short new password: %v", err)
	}
	if err := f.ChangePassword(ctx, acct.ID, currentID, "first password", "second password"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Authenticate(ctx, current); err != nil {
		t.Errorf("the session that changed the password ended: %v", err)
	}
	if _, _, err := f.Authenticate(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Errorf("another session survived: %v", err)
	}
	if _, err := f.Login(ctx, "p@example.com", "first password", "ua"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("old password still works: %v", err)
	}
	if _, err := f.Login(ctx, "p@example.com", "second password", "ua"); err != nil {
		t.Errorf("new password: %v", err)
	}

	if err := f.UpdateDisplayName(ctx, acct.ID, "New Name"); err != nil {
		t.Fatal(err)
	}
	if acct, _, _ := f.Authenticate(ctx, current); acct.DisplayName != "New Name" {
		t.Errorf("display name = %q", acct.DisplayName)
	}
}

func TestPasswordReset(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	session := f.account(t, "p@example.com", "first password", false)

	// Unknown and malformed addresses send nothing and report nothing.
	for _, email := range []string{"nobody@example.com", "garbage", ""} {
		if err := f.RequestPasswordReset(ctx, email, 0); err != nil {
			t.Errorf("%q: %v", email, err)
		}
	}
	if len(f.mail.sent) != 0 {
		t.Fatalf("mail sent for unknown addresses: %+v", f.mail.sent)
	}

	if err := f.RequestPasswordReset(ctx, "P@example.com", 0); err != nil {
		t.Fatal(err)
	}
	firstToken := f.mail.lastToken(t)
	if !strings.Contains(f.mail.sent[0].Text, "https://pbem.example.com/password/new?token="+firstToken) {
		t.Errorf("mail text = %q", f.mail.sent[0].Text)
	}

	// Asking for a reset changes nothing by itself.
	if _, err := f.Login(ctx, "p@example.com", "first password", "ua"); err != nil {
		t.Errorf("password stopped working on request: %v", err)
	}
	if _, _, err := f.Authenticate(ctx, session); err != nil {
		t.Errorf("session ended on request: %v", err)
	}

	// Requests are capped while links are outstanding.
	for range 5 {
		if err := f.RequestPasswordReset(ctx, "p@example.com", 0); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.mail.sent) != maxOpenResets {
		t.Errorf("%d reset mails, want %d", len(f.mail.sent), maxOpenResets)
	}
	secondToken := f.mail.lastToken(t)

	if err := f.CheckResetToken(ctx, firstToken); err != nil {
		t.Fatal(err)
	}
	if err := f.CompleteReset(ctx, firstToken, "short"); !errors.Is(err, ErrPasswordLength) {
		t.Errorf("short password: %v", err)
	}
	if err := f.CompleteReset(ctx, "NOTATOKEN", "second password"); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("bad token: %v", err)
	}
	if err := f.CompleteReset(ctx, firstToken, "second password"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Login(ctx, "p@example.com", "second password", "ua"); err != nil {
		t.Errorf("new password: %v", err)
	}
	if _, _, err := f.Authenticate(ctx, session); !errors.Is(err, ErrNotFound) {
		t.Errorf("old session survived the reset: %v", err)
	}
	// The used link and the other outstanding link are both dead.
	for _, token := range []string{firstToken, secondToken} {
		if err := f.CheckResetToken(ctx, token); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("token still valid after reset: %v", err)
		}
	}

	// A link lasts one hour.
	if err := f.RequestPasswordReset(ctx, "p@example.com", 0); err != nil {
		t.Fatal(err)
	}
	token := f.mail.lastToken(t)
	f.clock = f.clock.Add(ResetLifetime)
	if err := f.CompleteReset(ctx, token, "third password"); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("expired link: %v", err)
	}
}

func TestAdminPasswordReset(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	adminSess := f.account(t, "admin@example.com", "admin password", true)
	adminAcct, _, _ := f.Authenticate(ctx, adminSess)
	f.account(t, "p@example.com", "first password", false)

	if err := f.RequestPasswordReset(ctx, "not-an-email", adminAcct.ID); !errors.Is(err, ErrInvalidEmail) {
		t.Errorf("invalid email: %v", err)
	}
	if err := f.RequestPasswordReset(ctx, "nobody@example.com", adminAcct.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown account: %v", err)
	}

	// Mail failure returns the error and retires the unsent token.
	f.mail.err = errors.New("smtp down")
	if err := f.RequestPasswordReset(ctx, "p@example.com", adminAcct.ID); err == nil {
		t.Fatal("expected mail error")
	}
	if n := f.count(t, `SELECT count(*) FROM password_resets WHERE used_at IS NULL`); n != 0 {
		t.Errorf("%d open resets left after mail failure, want 0", n)
	}
	f.mail.err = nil

	// Active account receives up to maxOpenResets links, then reports ErrTooManyResets.
	for range maxOpenResets {
		if err := f.RequestPasswordReset(ctx, "p@example.com", adminAcct.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.RequestPasswordReset(ctx, "p@example.com", adminAcct.ID); !errors.Is(err, ErrTooManyResets) {
		t.Errorf("over cap: %v", err)
	}
	// Current password still works.
	if _, err := f.Login(ctx, "p@example.com", "first password", "ua"); err != nil {
		t.Errorf("password stopped working after admin reset request: %v", err)
	}

	// Suspended account reports ErrAccountSuspended.
	f.exec(t, `UPDATE accounts SET status = 'suspended' WHERE email = 'p@example.com'`)
	if err := f.RequestPasswordReset(ctx, "p@example.com", adminAcct.ID); !errors.Is(err, ErrAccountSuspended) {
		t.Errorf("suspended account: %v", err)
	}

	// Disabled mailer reports mail.ErrNotConfigured without inserting a row.
	before := f.count(t, `SELECT count(*) FROM password_resets`)
	disabledSvc := New(f.db, pbmail.Disabled{}, "https://pbem.example.com")
	if err := disabledSvc.RequestPasswordReset(ctx, "admin@example.com", adminAcct.ID); !errors.Is(err, pbmail.ErrNotConfigured) {
		t.Errorf("disabled mailer: %v", err)
	}
	if after := f.count(t, `SELECT count(*) FROM password_resets`); after != before {
		t.Errorf("disabled mailer inserted %d rows", after-before)
	}
}
