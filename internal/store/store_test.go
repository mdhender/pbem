// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "pbem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func takeTest(t *testing.T, s *Store) *sqlite.Conn {
	t.Helper()
	conn, err := s.Take(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Put(conn) })
	return conn
}

func TestOpenCreatesSchema(t *testing.T) {
	s := openTest(t)
	conn := takeTest(t, s)

	var got []string
	err := sqlitex.Execute(conn,
		`SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`,
		&sqlitex.ExecOptions{ResultFunc: func(stmt *sqlite.Stmt) error {
			got = append(got, stmt.ColumnText(0))
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"accounts", "api_tokens", "audit_events", "files", "games", "invitations",
		"memberships", "password_resets", "position_assignments", "positions",
		"sessions", "site_roles", "site_settings", "turns",
	}
	if !slices.Equal(got, want) {
		t.Errorf("tables = %v, want %v", got, want)
	}
}

func TestOpenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pbem.db")
	for range 2 {
		s, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestConstraints checks the rules the schema itself enforces. The cases run
// in order and share one database, so later cases see earlier inserts.
func TestConstraints(t *testing.T) {
	s := openTest(t)
	conn := takeTest(t, s)

	setup := `
		INSERT INTO accounts (id, email, display_name, password_hash, created_at, updated_at)
		VALUES (1, 'gm@example.com', 'GM', 'x', 0, 0), (2, 'p@example.com', 'P', 'x', 0, 0), (3, 'q@example.com', 'Q', 'x', 0, 0);
		INSERT INTO games (id, slug, name, created_at) VALUES (1, 'olympia-g4', 'Olympia G4', 0), (2, 'tnyc-alpha', 'T''Nyc Alpha', 0);
		INSERT INTO memberships (id, game_id, account_id, role, created_at)
		VALUES (1, 1, 1, 'gamemaster', 0), (2, 1, 2, 'player', 0), (3, 1, 3, 'player', 0), (4, 2, 2, 'player', 0);
		INSERT INTO positions (id, game_id, identifier, created_at)
		VALUES (1, 1, '104', 0), (2, 1, '105', 0), (3, 1, '106', 0), (4, 2, '27', 0);
		INSERT INTO position_assignments (id, game_id, position_id, membership_id, assigned_at) VALUES (1, 1, 1, 2, 0);
		INSERT INTO turns (id, game_id, sequence, label, state, created_at) VALUES (1, 1, 1, '1', 'open', 0), (2, 2, 1, '1', 'draft', 0);
	`
	if err := sqlitex.ExecuteScript(conn, setup, nil); err != nil {
		t.Fatal(err)
	}

	sha := strings.Repeat("0", 64)
	file := func(key, cols, vals string) string {
		return `INSERT INTO files (game_id, uploaded_by, storage_key, original_name, content_type, size_bytes, sha256, created_at, ` + cols + `)
			VALUES (1, 2, '` + key + `', 'f.txt', 'text/plain', 1, '` + sha + `', 0, ` + vals + `)`
	}

	for _, tc := range []struct {
		name string
		stmt string
		ok   bool
	}{
		{"account is both gm and player", `INSERT INTO memberships (game_id, account_id, role, created_at) VALUES (1, 1, 'player', 0)`, true},
		{"duplicate membership", `INSERT INTO memberships (game_id, account_id, role, created_at) VALUES (1, 2, 'player', 0)`, false},
		{"membership in missing game", `INSERT INTO memberships (game_id, account_id, role, created_at) VALUES (99, 1, 'gamemaster', 0)`, false},
		{"email differs only by case", `INSERT INTO accounts (email, display_name, password_hash, created_at, updated_at) VALUES ('GM@Example.com', 'x', 'x', 0, 0)`, false},

		{"duplicate position identifier", `INSERT INTO positions (game_id, identifier, created_at) VALUES (1, '104', 0)`, false},
		{"same identifier in another game", `INSERT INTO positions (game_id, identifier, created_at) VALUES (2, '104', 0)`, true},
		{"second position for one member", `INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (1, 2, 2, 0)`, true},
		{"position already assigned", `INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (1, 1, 3, 0)`, false},
		{"assign to a gamemaster", `INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (1, 3, 1, 0)`, false},
		{"assign to a member of another game", `INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (1, 3, 4, 0)`, false},
		{"end the assignment", `UPDATE position_assignments SET ended_at = 10 WHERE id = 1`, true},
		{"transfer to another member", `INSERT INTO position_assignments (game_id, position_id, membership_id, assigned_at) VALUES (1, 1, 3, 10)`, true},

		{"second open turn", `INSERT INTO turns (game_id, sequence, label, state, created_at) VALUES (1, 2, '2', 'open', 0)`, false},
		{"second draft turn", `INSERT INTO turns (game_id, sequence, label, state, created_at) VALUES (1, 3, '3', 'draft', 0)`, true},
		{"unknown turn state", `INSERT INTO turns (game_id, sequence, label, state, created_at) VALUES (1, 4, '4', 'closed', 0)`, false},

		{"order", file("k1", "turn_id, position_id, category", "1, 1, 'order'"), true},
		{"order without position", file("k2", "turn_id, category", "1, 'order'"), false},
		{"order without turn", file("k3", "position_id, category", "1, 'order'"), false},
		{"order for another game's position", file("k4", "turn_id, position_id, category", "1, 4, 'order'"), false},
		{"order for another game's turn", file("k5", "turn_id, position_id, category", "2, 1, 'order'"), false},
		{"shared report with a position", file("k6", "turn_id, position_id, category", "1, 1, 'shared_report'"), false},
		{"resource", file("k7", "category", "'resource'"), true},
		{"resource with a turn", file("k8", "turn_id, category", "1, 'resource'"), false},

		{"site invitation", `INSERT INTO invitations (token_hash, email, invited_by, created_at, expires_at) VALUES ('h1', 'a@example.com', 1, 0, 1)`, true},
		{"player invitation", `INSERT INTO invitations (token_hash, email, game_id, role, position_id, invited_by, created_at, expires_at) VALUES ('h2', 'a@example.com', 1, 'player', 3, 1, 0, 1)`, true},
		{"player invitation without position", `INSERT INTO invitations (token_hash, email, game_id, role, invited_by, created_at, expires_at) VALUES ('h3', 'a@example.com', 1, 'player', 1, 0, 1)`, false},
		{"player invitation for another game's position", `INSERT INTO invitations (token_hash, email, game_id, role, position_id, invited_by, created_at, expires_at) VALUES ('h4', 'a@example.com', 1, 'player', 4, 1, 0, 1)`, false},
		{"gamemaster invitation with a position", `INSERT INTO invitations (token_hash, email, game_id, role, position_id, invited_by, created_at, expires_at) VALUES ('h5', 'a@example.com', 1, 'gamemaster', 3, 1, 0, 1)`, false},
		{"audit detail is not json", `INSERT INTO audit_events (occurred_at, action, detail) VALUES (0, 'x', 'not json')`, false},
		{"purged file without deleted_at", file("k9", "category, purged_at", "'resource', 100"), false},
		{"purged file with deleted_at", file("k10", "category, deleted_at, purged_at", "'resource', 50, 100"), true},
		{"game with zero quota", `INSERT INTO games (slug, name, quota_bytes, created_at) VALUES ('zero-q', 'Zero', 0, 0)`, false},
		{"game with positive quota", `INSERT INTO games (slug, name, quota_bytes, created_at) VALUES ('pos-q', 'Pos', 1024, 0)`, true},
		{"second site_settings row", `INSERT INTO site_settings (id) VALUES (2)`, false},
		{"invalid invitation lifetime", `UPDATE site_settings SET invitation_lifetime_days = 0 WHERE id = 1`, false},
		{"api token for account", `INSERT INTO api_tokens (token_hash, token_prefix, account_id, label, created_at) VALUES ('t1', 'pbem_abcdefg', 1, 'runner', 0)`, true},
		{"duplicate api token hash", `INSERT INTO api_tokens (token_hash, token_prefix, account_id, label, created_at) VALUES ('t1', 'pbem_abcdefg', 1, 'dup', 0)`, false},
		{"api token for missing game", `INSERT INTO api_tokens (token_hash, token_prefix, account_id, game_id, label, created_at) VALUES ('t2', 'pbem_1234567', 1, 99, 'bad', 0)`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := sqlitex.Execute(conn, tc.stmt, nil)
			if tc.ok && err != nil {
				t.Errorf("rejected: %v", err)
			}
			if !tc.ok && err == nil {
				t.Error("accepted, want a constraint error")
			}
		})
	}
}
