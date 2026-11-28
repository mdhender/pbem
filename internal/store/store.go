// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package store owns the SQLite database: opening it, migrating it, and
// handing out connections.
package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"slices"

	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitemigration"
	"zombiezen.com/go/sqlite/sqlitex"
)

// appID is written to the database header so that pbemd refuses to open a
// database that belongs to another application. It must never change.
const appID int32 = 0x7062656d // "pbem"

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Store is a pool of connections to a migrated database. It is safe for
// concurrent use.
type Store struct {
	pool *sqlitex.Pool
}

// Open opens the database at path, creating it if necessary, and applies any
// migrations that have not run yet. The database uses write-ahead logging.
func Open(ctx context.Context, path string) (*Store, error) {
	schema, err := loadSchema()
	if err != nil {
		return nil, err
	}
	pool, err := sqlitex.NewPool(path, sqlitex.PoolOptions{PrepareConn: prepareConn})
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	s := &Store{pool: pool}

	conn, err := s.Take(ctx)
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	err = sqlitemigration.Migrate(ctx, conn, schema)
	s.Put(conn)
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("store: migrate %s: %w", path, err)
	}
	return s, nil
}

// prepareConn runs once for each new connection. Foreign-key enforcement is
// per-connection in SQLite and is off by default.
//
// The pragmas run one at a time, not as a script: ExecuteScript wraps its
// statements in a savepoint, and foreign_keys is silently ignored inside one.
func prepareConn(conn *sqlite.Conn) error {
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA synchronous = NORMAL",
	} {
		if err := sqlitex.ExecuteTransient(conn, pragma, nil); err != nil {
			return fmt.Errorf("%s: %w", pragma, err)
		}
	}
	return nil
}

// loadSchema reads the embedded migrations in filename order. Migrations are
// append-only: a file that has shipped must never be edited or reordered.
func loadSchema() (sqlitemigration.Schema, error) {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return sqlitemigration.Schema{}, err
	}
	slices.Sort(names)
	schema := sqlitemigration.Schema{AppID: appID}
	for _, name := range names {
		script, err := migrationFiles.ReadFile(name)
		if err != nil {
			return sqlitemigration.Schema{}, err
		}
		schema.Migrations = append(schema.Migrations, string(script))
	}
	return schema, nil
}

// Close closes every connection. All connections must have been returned.
func (s *Store) Close() error {
	return s.pool.Close()
}

// Take borrows a connection, waiting until one is free or ctx is done. The
// connection is interrupted when ctx is done. Return it with Put.
func (s *Store) Take(ctx context.Context) (*sqlite.Conn, error) {
	return s.pool.Take(ctx)
}

// Put returns a connection borrowed with Take.
func (s *Store) Put(conn *sqlite.Conn) {
	s.pool.Put(conn)
}

// Ping reports whether the database answers a query.
func (s *Store) Ping(ctx context.Context) error {
	conn, err := s.Take(ctx)
	if err != nil {
		return err
	}
	defer s.Put(conn)
	return sqlitex.Execute(conn, "SELECT 1", nil)
}

// Do runs fn with a connection, outside any transaction. Use it for reads.
func (s *Store) Do(ctx context.Context, fn func(conn *sqlite.Conn) error) error {
	conn, err := s.Take(ctx)
	if err != nil {
		return err
	}
	defer s.Put(conn)
	return fn(conn)
}

// Tx runs fn in a write transaction, which commits if fn returns nil and
// rolls back otherwise.
func (s *Store) Tx(ctx context.Context, fn func(conn *sqlite.Conn) error) (err error) {
	conn, err := s.Take(ctx)
	if err != nil {
		return err
	}
	defer s.Put(conn)
	end, err := sqlitex.ImmediateTransaction(conn)
	if err != nil {
		return err
	}
	defer end(&err)
	return fn(conn)
}

// Exec runs a statement that returns no rows. Arguments bind to ?1, ?2, ...;
// a nil argument binds NULL.
func Exec(conn *sqlite.Conn, query string, args ...any) error {
	return sqlitex.Execute(conn, query, &sqlitex.ExecOptions{Args: args})
}

// Query runs a statement and calls row for each result row.
func Query(conn *sqlite.Conn, query string, row func(stmt *sqlite.Stmt) error, args ...any) error {
	return sqlitex.Execute(conn, query, &sqlitex.ExecOptions{Args: args, ResultFunc: row})
}
