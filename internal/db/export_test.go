package db

import (
	"context"
	"testing"
)

// MigrationVersions returns the embedded migrations in the order they run.
func MigrationVersions(t *testing.T) []string {
	t.Helper()
	versions := make([]string, 0, 16)
	for _, m := range embeddedMigrations(t) {
		versions = append(versions, m.version)
	}
	return versions
}

// RunFirstMigrations brings a database to the state after the first n of
// today's migrations. Releases up to v1.2.0 had another 002_pipeline.
func (p *Pool) RunFirstMigrations(t *testing.T, n int) {
	t.Helper()
	if err := p.runOn(t.Context(), embeddedMigrations(t)[:n]); err != nil {
		t.Fatalf("run the first %d migrations: %v", n, err)
	}
	p.Reset() // the pool may predate the vector types
}

// RunMigrationSQL runs a single migration that is not embedded.
func (p *Pool) RunMigrationSQL(ctx context.Context, version, sql string) error {
	return p.runOn(ctx, []migrationFile{{version: version, sql: sql}})
}

func (p *Pool) runOn(ctx context.Context, migrations []migrationFile) error {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	return runMigrations(ctx, pgxMigrationConn{Conn: conn}, migrations)
}

func embeddedMigrations(t *testing.T) []migrationFile {
	t.Helper()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	return migrations
}
