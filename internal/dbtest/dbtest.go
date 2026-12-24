// Package dbtest gives integration tests a real Postgres database of their own.
//
// The tests need a server with the pgvector extension, and a user that may
// create databases. FF_TEST_DATABASE_URL points to it; `make test-integration`
// starts a throwaway container. Without the variable the tests are skipped, but
// they fail if CI is set: a job that skips them all looks just as green.
package dbtest

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"ff-engine/internal/db"
)

const urlVar = "FF_TEST_DATABASE_URL"

// Empty creates a database without any tables and returns a pool on it. The
// database is dropped when the test ends.
func Empty(t *testing.T) *db.Pool {
	t.Helper()
	server := os.Getenv(urlVar)
	if server == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is not set, and CI must not skip the tests that need Postgres", urlVar)
		}
		t.Skipf("%s is not set: skipping a test that needs Postgres", urlVar)
	}
	dsn, err := url.Parse(server)
	if err != nil {
		t.Fatalf("%s is not a valid URL", urlVar) // the error would show the password
	}

	name := "fftest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn.Path = "/" + name
	cfg, err := pgx.ParseConfig(dsn.String())
	if err != nil {
		t.Fatalf("%s must be a postgres:// URL: %v", urlVar, err)
	}
	if cfg.Database != name { // the test would run in that database, not in its own
		t.Fatalf("%s must name its database in the path, not in a parameter", urlVar)
	}

	execOnServer(t, server, "CREATE DATABASE "+name)
	t.Cleanup(func() { execOnServer(t, server, "DROP DATABASE "+name+" WITH (FORCE)") })
	return Connect(t, dsn.String())
}

// Migrated is Empty with all migrations applied.
func Migrated(t *testing.T) *db.Pool {
	t.Helper()
	pool := Empty(t)
	if err := pool.RunMigrations(t.Context()); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	return pool
}

// Connect opens a pool on dsn that is closed when the test ends.
func Connect(t *testing.T, dsn string) *db.Pool {
	t.Helper()
	pool, err := db.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Exec runs one statement and fails the test if that is not possible.
func Exec(t *testing.T, pool *db.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%v\nin: %s", err, sql)
	}
}

// Rows returns the rows of a query that selects a single value.
func Rows[T any](t *testing.T, pool *db.Pool, sql string, args ...any) []T {
	t.Helper()
	rows, err := pool.Query(t.Context(), sql, args...)
	if err != nil {
		t.Fatalf("%v\nin: %s", err, sql)
	}
	values, err := pgx.CollectRows(rows, pgx.RowTo[T])
	if err != nil {
		t.Fatalf("%v\nin: %s", err, sql)
	}
	return values
}

// Vector returns a 768-dimensional embedding, in Postgres's text form, that
// starts with the given values and is zero after them.
func Vector(values ...string) string {
	const dimensions = 768
	return "[" + strings.Join(values, ",") + strings.Repeat(",0", dimensions-len(values)) + "]"
}

// execOnServer runs a statement outside the test's own database. It does not
// use the test's context, which is already canceled during cleanup.
func execOnServer(t *testing.T, server, sql string) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	conn, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatalf("connect to the test server: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Logf("close connection: %v", err)
		}
	}()
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}
