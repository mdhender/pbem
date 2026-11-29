// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package auth

import (
	"errors"
	"strings"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"

	"github.com/mdhender/pbem/internal/store"
)

func (f *fixture) makeAcct(t *testing.T, email string, isAdmin bool) Account {
	t.Helper()
	sess := f.account(t, email, "password123", isAdmin)
	acct, _, err := f.Authenticate(t.Context(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return acct
}

func TestAPITokensLifecycleScopeAndExpiry(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	gm := f.makeAcct(t, "gm@example.com", false)
	other := f.makeAcct(t, "other@example.com", false)

	// Create two games; gm manages game 1 only.
	if err := f.db.Tx(ctx, func(conn *sqlite.Conn) error {
		if err := store.Exec(conn, `INSERT INTO games (id, slug, name, created_at) VALUES (1, 'olympia', 'Olympia', 0), (2, 'tnyc', 'T''Nyc', 0)`); err != nil {
			return err
		}
		return store.Exec(conn, `INSERT INTO memberships (game_id, account_id, role, created_at) VALUES (1, ?1, 'gamemaster', 0)`, gm.ID)
	}); err != nil {
		t.Fatal(err)
	}

	// Validation: blank label, invalid days, unowned game scope.
	if _, _, err := f.CreateAPIToken(ctx, NewAPIToken{AccountID: gm.ID, Label: "   ", Days: 30}); !errors.Is(err, ErrTokenLabel) {
		t.Errorf("blank label = %v, want ErrTokenLabel", err)
	}
	if _, _, err := f.CreateAPIToken(ctx, NewAPIToken{AccountID: gm.ID, Label: "runner", Days: 400}); !errors.Is(err, ErrInvalidDays) {
		t.Errorf("400 days = %v, want ErrInvalidDays", err)
	}
	if _, _, err := f.CreateAPIToken(ctx, NewAPIToken{AccountID: gm.ID, GameID: 2, Label: "runner", Days: 30}); !errors.Is(err, ErrTokenScope) {
		t.Errorf("unowned game scope = %v, want ErrTokenScope", err)
	}

	// Create game-scoped token with 10-day expiry.
	secret, tok, err := f.CreateAPIToken(ctx, NewAPIToken{
		AccountID: gm.ID, GameID: 1, Label: "Olympia runner", Days: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "pbem_") || tok.GameSlug != "olympia" || tok.Status != "Active" {
		t.Fatalf("created token = %q %+v", secret, tok)
	}

	// Only SHA-256 digest is stored, never the secret.
	var storedHash string
	if err := f.db.Do(ctx, func(conn *sqlite.Conn) error {
		return store.Query(conn, `SELECT token_hash FROM api_tokens WHERE id = ?1`,
			func(stmt *sqlite.Stmt) error { storedHash = stmt.ColumnText(0); return nil }, tok.ID)
	}); err != nil {
		t.Fatal(err)
	}
	if storedHash == secret || len(storedHash) != 64 {
		t.Errorf("stored token_hash looks wrong: %q", storedHash)
	}

	// Authenticate succeeds and updates last_used_at.
	acct, authTok, err := f.AuthenticateAPIToken(ctx, secret)
	if err != nil || acct.ID != gm.ID || authTok.ID != tok.ID || authTok.GameID != 1 {
		t.Fatalf("AuthenticateAPIToken = %+v %+v %v", acct, authTok, err)
	}

	// Another user cannot revoke gm's token.
	if err := f.RevokeAPIToken(ctx, other.ID, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.AuthenticateAPIToken(ctx, secret); err != nil {
		t.Fatalf("other user revoked gm's token: %v", err)
	}

	// Expiration stops authentication.
	f.clock = f.clock.Add(11 * 24 * time.Hour)
	if _, _, err := f.AuthenticateAPIToken(ctx, secret); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired token auth = %v, want ErrNotFound", err)
	}
	f.clock = f.clock.Add(-11 * 24 * time.Hour)

	// Revocation stops authentication immediately.
	if err := f.RevokeAPIToken(ctx, gm.ID, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.AuthenticateAPIToken(ctx, secret); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked token auth = %v, want ErrNotFound", err)
	}
}

func TestDashboardPriorityAndInvitationReissue(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	admin := f.makeAcct(t, "admin@example.com", true)
	player := f.makeAcct(t, "player@example.com", false)

	// Set up 3 games:
	// - "Alpha" (archived) -> priority 3
	// - "Beta" (active player, open turn, orders submitted) -> priority 1
	// - "Zeta" (active player, open turn, NO orders submitted) -> priority 0 (needs attention!)
	if err := f.db.Tx(ctx, func(conn *sqlite.Conn) error {
		sha := strings.Repeat("a", 64)
		for _, stmt := range []string{
			`INSERT INTO games (id, slug, name, status, created_at) VALUES
			 (1, 'alpha', 'Alpha', 'archived', 0),
			 (2, 'beta', 'Beta', 'active', 0),
			 (3, 'zeta', 'Zeta', 'active', 0)`,
			`INSERT INTO memberships (id, game_id, account_id, role, created_at) VALUES
			 (1, 1, 2, 'player', 0),
			 (2, 2, 2, 'player', 0),
			 (3, 3, 2, 'player', 0)`,
			`INSERT INTO positions (id, game_id, identifier, created_at) VALUES
			 (1, 2, '104', 0),
			 (2, 3, '204', 0)`,
			`INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES
			 (2, 1, 2, 0),
			 (3, 2, 3, 0)`,
			`INSERT INTO turns (id, game_id, sequence, label, state, created_at) VALUES
			 (1, 2, 1, '1', 'open', 0),
			 (2, 3, 1, '1', 'open', 0)`,
			`INSERT INTO files (game_id, turn_id, position_id, category, uploaded_by, storage_key, original_name, content_type, size_bytes, sha256, created_at) VALUES
			 (2, 1, 1, 'order', 2, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'ord.txt', 'text/plain', 5, '` + sha + `', 0)`,
		} {
			if err := store.Exec(conn, stmt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	mems, err := f.Memberships(ctx, player.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mems) != 3 || mems[0].GameName != "Zeta" || mems[1].GameName != "Beta" || mems[2].GameName != "Alpha" {
		t.Fatalf("dashboard ordering = [%s, %s, %s], want [Zeta, Beta, Alpha]",
			mems[0].GameName, mems[1].GameName, mems[2].GameName)
	}
	if !mems[0].NeedsAttention() || mems[1].NeedsAttention() || mems[2].NeedsAttention() {
		t.Errorf("NeedsAttention flags = [%v, %v, %v]", mems[0].NeedsAttention(), mems[1].NeedsAttention(), mems[2].NeedsAttention())
	}

	// Invitation reissue revokes old pending invitation and yields a working new link.
	oldLink, err := f.CreateSiteInvitation(ctx, NewSiteInvitation{Email: "newbie@example.com", InvitedBy: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	oldTok := oldLink[strings.LastIndex(oldLink, "=")+1:]
	invs, err := f.Invitations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newLink, err := f.ReissueInvitation(ctx, invs[0].ID, admin.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	newTok := newLink[strings.LastIndex(newLink, "=")+1:]
	if newTok == oldTok {
		t.Fatalf("reissued token matched old token")
	}
	if _, err := f.LookupInvitation(ctx, oldTok); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("old token still valid after reissue: %v", err)
	}
	if inv, err := f.LookupInvitation(ctx, newTok); err != nil || inv.Email != "newbie@example.com" {
		t.Errorf("new token lookup = %+v, %v", inv, err)
	}
}
