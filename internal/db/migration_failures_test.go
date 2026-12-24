package db

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errInjectedDB = errors.New("injected database failure")

// failingMigrationConn is a fakeMigrationConn on which chosen operations fail.
// An operation is SQL text that contains the given fragment, or a transaction
// call: "begin", "commit" or "rollback".
type failingMigrationConn struct {
	*fakeMigrationConn
	failures map[string]error
}

func (f *failingMigrationConn) failure(operation string) error {
	for fragment, err := range f.failures {
		if strings.Contains(operation, fragment) {
			return err
		}
	}
	return nil
}

func (f *failingMigrationConn) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	if err := f.failure(sql); err != nil {
		return pgconn.CommandTag{}, err
	}
	return f.fakeMigrationConn.Exec(ctx, sql, arguments...)
}

func (f *failingMigrationConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := f.failure(sql); err != nil {
		return fakeRow{err: err}
	}
	return f.fakeMigrationConn.QueryRow(ctx, sql, args...)
}

func (f *failingMigrationConn) Begin(ctx context.Context) (migrationTx, error) {
	if err := f.failure("begin"); err != nil {
		return nil, err
	}
	tx, err := f.fakeMigrationConn.Begin(ctx)
	return &failingMigrationTx{migrationTx: tx, conn: f}, err
}

type failingMigrationTx struct {
	migrationTx
	conn *failingMigrationConn
}

func (t *failingMigrationTx) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	if err := t.conn.failure(sql); err != nil {
		return pgconn.CommandTag{}, err
	}
	return t.migrationTx.Exec(ctx, sql, arguments...)
}

func (t *failingMigrationTx) Commit(ctx context.Context) error {
	if err := t.conn.failure("commit"); err != nil {
		return err
	}
	return t.migrationTx.Commit(ctx)
}

func (t *failingMigrationTx) Rollback(ctx context.Context) error {
	if err := t.conn.failure("rollback"); err != nil {
		return err
	}
	return t.migrationTx.Rollback(ctx)
}

// Whichever statement fails, the run must stop there with the cause, leave
// nothing recorded that was not committed, and not keep the lock.
func TestRunMigrations_StopsAtFailedStatement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		legacy        bool // an untracked database that already has 001_schema
		fail          string
		wantErr       string
		wantRollbacks int
	}{
		{name: "tracking table", fail: "CREATE TABLE IF NOT EXISTS schema_migrations", wantErr: "create schema_migrations"},
		{name: "existing schema check", fail: "table_name = 'source'", wantErr: "check existing schema"},
		{name: "tracked count", legacy: true, fail: "SELECT count(*)", wantErr: "count tracked migrations"},
		{name: "legacy probe", legacy: true, fail: "table_name = 'raw_document'", wantErr: "probe legacy migration 002_pipeline"},
		{name: "backfill begin", legacy: true, fail: "begin", wantErr: "begin legacy backfill"},
		{
			name: "backfill insert", legacy: true, fail: "INSERT INTO schema_migrations",
			wantErr: "mark legacy migration 001_schema", wantRollbacks: 1,
		},
		{name: "backfill commit", legacy: true, fail: "commit", wantErr: "commit legacy backfill", wantRollbacks: 1},
		{name: "applied check", fail: "WHERE version = $1", wantErr: "check migration 001_schema"},
		{name: "migration begin", fail: "begin", wantErr: "begin migration 001_schema"},
		{
			name: "migration record", fail: "INSERT INTO schema_migrations",
			wantErr: "record migration 001_schema", wantRollbacks: 1,
		},
		{name: "migration commit", fail: "commit", wantErr: "commit migration 001_schema", wantRollbacks: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conn := &failingMigrationConn{newFakeMigrationConn(), map[string]error{tt.fail: errInjectedDB}}
			if tt.legacy {
				conn.existingSource = true
				conn.probeResults["001_schema"] = true
			}

			err := runMigrations(t.Context(), conn, sampleMigrations())
			if !errors.Is(err, errInjectedDB) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("runMigrations() error = %v, want %q wrapping the cause", err, tt.wantErr)
			}
			if len(conn.tracked) != 0 || len(conn.executedSQLVersions) != 0 {
				t.Errorf("recorded %v and executed %v, want neither", conn.tracked, conn.executedSQLVersions)
			}
			if conn.rolledBackTxs != tt.wantRollbacks {
				t.Errorf("rolled back %d transactions, want %d", conn.rolledBackTxs, tt.wantRollbacks)
			}
			if last := conn.events[len(conn.events)-1]; last != "unlock" {
				t.Errorf("last operation = %q, want the lock released", last)
			}
		})
	}
}

// Without the lock another session may be migrating, so nothing may run. There
// is no lock to release either.
func TestRunMigrations_DoesNothingWhenLockQueryFails(t *testing.T) {
	t.Parallel()

	conn := &failingMigrationConn{newFakeMigrationConn(), map[string]error{"pg_try_advisory_lock": errInjectedDB}}
	if err := runMigrations(t.Context(), conn, sampleMigrations()); !errors.Is(err, errInjectedDB) {
		t.Fatalf("runMigrations() error = %v, want %v", err, errInjectedDB)
	}
	if len(conn.events) != 0 {
		t.Errorf("operations = %v, want none", conn.events)
	}
}

// A migration without a probe cannot be detected, so it has to run even if it
// is the only one and the database is otherwise a legacy one.
func TestRunMigrations_LegacyDatabaseWithNothingDetected(t *testing.T) {
	t.Parallel()

	const version = "009_cleanup_hamming_and_fp_note_check"
	conn := newFakeMigrationConn()
	conn.existingSource = true
	if err := runMigrations(t.Context(), conn, []migrationFile{{version: version, sql: "-- MIGRATION:" + version}}); err != nil {
		t.Fatalf("runMigrations() error = %v", err)
	}
	if !slices.Equal(conn.executedSQLVersions, []string{version}) || conn.committedTxs != 1 {
		t.Errorf("executed %v in %d transactions, want only %s in one", conn.executedSQLVersions, conn.committedTxs, version)
	}
}

// Cleanup trouble is logged, never returned: it must not hide why a migration
// failed, nor fail a run that succeeded. A closed connection is not trouble,
// because the server cleans up when the session ends.
//
//nolint:paralleltest // replaces the default logger
func TestRunMigrations_CleanupFailures(t *testing.T) {
	const (
		unlockWarning   = "release migration lock failed"
		rollbackWarning = "rollback transaction failed"
	)
	for _, tt := range []struct {
		name     string
		failures map[string]error
		wantErr  error
		wantLogs []string
	}{
		{name: "unlock fails", failures: map[string]error{"pg_advisory_unlock": errInjectedDB}, wantLogs: []string{unlockWarning}},
		{name: "unlock on closed connection", failures: map[string]error{"pg_advisory_unlock": pgconn.ErrConnClosed}},
		{
			name:     "rollback fails",
			failures: map[string]error{"MIGRATION:001": errSimulatedMigrationFailure, "rollback": errInjectedDB},
			wantErr:  errSimulatedMigrationFailure, wantLogs: []string{rollbackWarning},
		},
		{
			name:     "rollback on closed connection",
			failures: map[string]error{"MIGRATION:001": errSimulatedMigrationFailure, "rollback": pgconn.ErrConnClosed},
			wantErr:  errSimulatedMigrationFailure,
		},
		{name: "rollback after commit", failures: map[string]error{"rollback": pgx.ErrTxClosed}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureDBLogs(t)
			conn := &failingMigrationConn{newFakeMigrationConn(), maps.Clone(tt.failures)}

			if err := runMigrations(t.Context(), conn, sampleMigrations()); !errors.Is(err, tt.wantErr) {
				t.Errorf("runMigrations() error = %v, want %v", err, tt.wantErr)
			}
			for _, warning := range []string{unlockWarning, rollbackWarning} {
				if got, want := strings.Contains(logs.String(), warning), slices.Contains(tt.wantLogs, warning); got != want {
					t.Errorf("logged %q = %v, want %v; log:\n%s", warning, got, want, logs)
				}
			}
		})
	}
}

// captureDBLogs collects the default logger's output for the rest of the test.
// The test must not be parallel.
func captureDBLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}
