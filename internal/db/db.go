package db

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var errInvalidDSN = errors.New("parse dsn")

// Pool is the global pgx connection pool.
type Pool struct {
	*pgxpool.Pool
}

// connectRetryWindow bounds how long New waits for Postgres to accept
// connections. The daemon is rolled alongside its database (and both restart
// together on a node reboot), so a cold start can find Postgres still replaying
// WAL; without this the daemon exits and lets the kubelet restart it, which is
// what crash-looped it on the 2026-12-20 reboot.
const connectRetryWindow = 90 * time.Second

// New creates a new connection pool with pgvector types registered.
func New(ctx context.Context, dsn string) (*Pool, error) {
	return newWithRetryWindow(ctx, dsn, connectRetryWindow)
}

// newWithRetryWindow is New with an explicit retry window, so tests can bound it.
func newWithRetryWindow(ctx context.Context, dsn string, retryWindow time.Duration) (*Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", errInvalidDSN, parseFailure(err))
	}
	cfg.AfterConnect = registerVectorTypes
	cfg.MaxConns = 20
	instrumentPool(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := waitForPostgres(ctx, pool, retryWindow); err != nil {
		pool.Close()
		return nil, err
	}
	slog.Info("database connected", "server", connectionAttrs(cfg.ConnConfig))
	return &Pool{pool}, nil
}

// registerVectorTypes registers the pgvector types on a new connection. On a
// brand-new database they do not exist until 001_schema creates the extension,
// so a connection without them is let through for RunMigrations to use.
func registerVectorTypes(ctx context.Context, conn *pgx.Conn) error {
	var installed bool
	if err := conn.QueryRow(ctx, `SELECT to_regtype('vector') IS NOT NULL`).Scan(&installed); err != nil {
		return fmt.Errorf("check vector type: %w", err)
	}
	if !installed {
		return nil
	}
	if err := pgxvec.RegisterTypes(ctx, conn); err != nil {
		return fmt.Errorf("register vector types: %w", err)
	}
	return nil
}

// waitForPostgres pings the pool until Postgres answers or retryWindow elapses.
func waitForPostgres(ctx context.Context, pool *pgxpool.Pool, retryWindow time.Duration) error {
	const (
		pingTimeout = 5 * time.Second
		maxBackoff  = 10 * time.Second
	)

	backoff := 500 * time.Millisecond
	deadline := time.Now().Add(retryWindow)

	for {
		pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		err := pool.Ping(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().Add(backoff).After(deadline) {
			return fmt.Errorf("ping db: %w", err)
		}

		slog.Warn("database not ready — retrying", "err", err, "backoff", backoff)

		select {
		case <-ctx.Done():
			return fmt.Errorf("ping db: %w", ctx.Err())
		case <-time.After(backoff):
		}

		backoff = min(backoff*2, maxBackoff)
	}
}

func instrumentPool(cfg *pgxpool.Config) {
	cfg.ConnConfig.Tracer = otelpgx.NewTracer()
}

const (
	// migrationLockID is a fixed Postgres advisory lock key for serializing
	// schema migrations across concurrent startups (e.g. rolling deploys or
	// backfill-trades running while the daemon boots).
	migrationLockID int64 = 0x66665f6d69677261 // "ff_migra"

	// lockCleanupTimeout bounds how long advisory-lock release and transaction
	// rollbacks wait when cleaning up after a migration or canceled context.
	lockCleanupTimeout = 5 * time.Second
)

type migrationFile struct {
	version string
	sql     string
}

type migrationTx interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type migrationConn interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (migrationTx, error)
}

type pgxMigrationConn struct {
	*pgxpool.Conn
}

func (c pgxMigrationConn) Begin(ctx context.Context) (migrationTx, error) {
	tx, err := c.Conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin migration tx: %w", err)
	}
	return tx, nil
}

// legacyMigrationProbes maps pre-tracking migration versions to a read-only
// Postgres boolean query that detects whether that migration's schema changes
// are already present on a database predating schema_migrations tracking. It
// looks in the schemas on the search path, as the daemon's own queries do.
// 007_rechunk_oversized changes only data, so it counts as applied once 008 is.
// Migrations without an entry here are never marked applied by legacy backfill.
var legacyMigrationProbes = map[string]string{
	"001_schema": `SELECT EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'source'
	)`,
	// raw_document alone is not enough: later migrations also need uuid_v7().
	"002_pipeline": `SELECT to_regprocedure('uuid_v7()') IS NOT NULL AND EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'raw_document'
	)`,
	"003_leaguemates": `SELECT EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'league_manager'
	)`,
	"004_leaguemates_tier2": `SELECT EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'leaguemate_transaction'
	)`,
	"005_leaguemates_tier3": `SELECT EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'leaguemate_signal'
	)`,
	"006_news_chunks": `SELECT EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'news_chunk'
	) AND EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'news_item' AND column_name = 'chunked_content_hash'
	)`,
	"007_rechunk_oversized": `SELECT EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'news_chunk'
	) AND NOT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'news_item' AND column_name = 'embedding'
	)`,
	"008_drop_news_item_embedding": `SELECT EXISTS (
		SELECT 1 FROM information_schema.tables
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'news_item'
	) AND NOT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'news_item' AND column_name = 'embedding'
	)`,
}

// RunMigrations applies any pending embedded SQL migrations. It acquires a
// session-scoped Postgres advisory lock on a dedicated connection to serialize
// concurrent startups, detects already-present pre-tracking migrations per
// schema object on legacy databases, and executes each pending migration and
// its schema_migrations insert inside a single transaction.
func (p *Pool) RunMigrations(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}

	conn, err := p.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	if err := runMigrations(ctx, pgxMigrationConn{Conn: conn}, migrations); err != nil {
		return err
	}

	if _, ok := conn.Conn().TypeMap().TypeForName("vector"); ok {
		return nil
	}
	// The pool connected before the vector extension existed. It must exist by
	// now; reconnect so that every connection has its types.
	if err := pgxvec.RegisterTypes(ctx, conn.Conn()); err != nil {
		return fmt.Errorf("register vector types: %w", err)
	}
	p.Reset()
	return nil
}

func loadMigrations() ([]migrationFile, error) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return nil, fmt.Errorf("read migrations dir: %w", err)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})

	migrations := make([]migrationFile, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		data, err := migrationsFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", e.Name(), err)
		}
		migrations = append(migrations, migrationFile{
			version: strings.TrimSuffix(e.Name(), ".sql"),
			sql:     string(data),
		})
	}
	return migrations, nil
}

// acquireMigrationLock takes the migration lock, however long another session
// holds it. It polls rather than block in pg_advisory_lock, so that the wait
// shows in the log and a process killed while waiting leaves no backend queued
// for the lock.
func acquireMigrationLock(ctx context.Context, conn migrationConn) error {
	const maxBackoff = 10 * time.Second

	backoff := 500 * time.Millisecond
	for {
		var acquired bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, migrationLockID).Scan(&acquired); err != nil {
			return fmt.Errorf("acquire migration lock: %w", err)
		}
		if acquired {
			return nil
		}

		slog.Warn("another session holds the migration lock — retrying", "backoff", backoff)

		select {
		case <-ctx.Done():
			return fmt.Errorf("acquire migration lock: %w", ctx.Err())
		case <-time.After(backoff):
		}

		backoff = min(backoff*2, maxBackoff)
	}
}

func runMigrations(ctx context.Context, conn migrationConn, migrations []migrationFile) error {
	if err := acquireMigrationLock(ctx, conn); err != nil {
		return err
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockCleanupTimeout)
		defer cancel()
		_, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, migrationLockID)
		// Nothing can be sent on a closed connection. The server drops the lock
		// when it ends the session.
		if err != nil && !errors.Is(err, pgconn.ErrConnClosed) {
			slog.Warn("release migration lock failed", "err", err)
		}
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	needsBackfill, err := shouldBackfillLegacy(ctx, conn)
	if err != nil {
		return err
	}
	if needsBackfill {
		if err := backfillLegacyMigrations(ctx, conn, migrations); err != nil {
			return err
		}
	}

	for _, m := range migrations {
		var already bool
		if err := conn.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`,
			m.version,
		).Scan(&already); err != nil {
			return fmt.Errorf("check migration %s: %w", m.version, err)
		}
		if already {
			continue
		}

		slog.Info("applying migration", "version", m.version)
		if err := applyMigration(ctx, conn, m); err != nil {
			return err
		}
	}

	slog.Info("migrations complete")
	return nil
}

func shouldBackfillLegacy(ctx context.Context, conn migrationConn) (bool, error) {
	var existingSource bool
	if err := conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = ANY (current_schemas(false)) AND table_name = 'source'
		)
	`).Scan(&existingSource); err != nil {
		return false, fmt.Errorf("check existing schema: %w", err)
	}
	if !existingSource {
		return false, nil
	}

	var trackedCount int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&trackedCount); err != nil {
		return false, fmt.Errorf("count tracked migrations: %w", err)
	}
	return trackedCount == 0, nil
}

func backfillLegacyMigrations(ctx context.Context, conn migrationConn, migrations []migrationFile) error {
	var detected []string
	for _, m := range migrations {
		probe, ok := legacyMigrationProbes[m.version]
		if !ok {
			continue
		}
		var present bool
		if err := conn.QueryRow(ctx, probe).Scan(&present); err != nil {
			return fmt.Errorf("probe legacy migration %s: %w", m.version, err)
		}
		if present {
			detected = append(detected, m.version)
		}
	}
	if len(detected) == 0 {
		return nil
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin legacy backfill: %w", err)
	}
	defer rollbackTx(ctx, tx, "legacy-backfill")

	for _, version := range detected {
		if _, err := tx.Exec(ctx, `
			INSERT INTO schema_migrations (version) VALUES ($1)
			ON CONFLICT (version) DO NOTHING
		`, version); err != nil {
			return fmt.Errorf("mark legacy migration %s: %w", version, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit legacy backfill: %w", err)
	}

	slog.Info("existing database detected — backfilled pre-tracking migrations",
		"count", len(detected),
		"versions", detected,
	)
	return nil
}

func applyMigration(ctx context.Context, conn migrationConn, m migrationFile) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", m.version, err)
	}
	defer rollbackTx(ctx, tx, m.version)

	if _, err := tx.Exec(ctx, m.sql); err != nil {
		return fmt.Errorf("apply migration %s: %w", m.version, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING`, m.version); err != nil {
		return fmt.Errorf("record migration %s: %w", m.version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration %s: %w", m.version, err)
	}
	return nil
}

func rollbackTx(ctx context.Context, tx migrationTx, label string) {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockCleanupTimeout)
	defer cancel()
	err := tx.Rollback(rollbackCtx)
	// On a closed connection the server rolls back when it ends the session.
	if err != nil && !errors.Is(err, pgx.ErrTxClosed) && !errors.Is(err, pgconn.ErrConnClosed) {
		slog.Warn("rollback transaction failed", "migration", label, "err", err)
	}
}

// connectionAttrs names the server for the log. It is built from the parsed
// settings: masking the password in the DSN text means recognizing every way to
// write one.
func connectionAttrs(cfg *pgx.ConnConfig) slog.Value {
	return slog.GroupValue(
		slog.String("host", cfg.Host),
		slog.Uint64("port", uint64(cfg.Port)),
		slog.String("database", cfg.Database),
		slog.String("user", cfg.User),
	)
}

// parseFailure returns the reason why pgx could not parse a DSN, without any
// value from the DSN, which can be a piece of the password. pgx's text is
// "cannot parse `<dsn>`: <reason>: <value> (<cause>)". The DSN in it is only
// masked as far as pgx recognizes the password, and the cause can quote it again.
func parseFailure(err error) string {
	const unknown = "cannot parse it"
	parseErr, ok := errors.AsType[*pgconn.ParseConfigError](err)
	if !ok {
		return unknown
	}
	msg := parseErr.Error()
	if cause := parseErr.Unwrap(); cause != nil {
		msg = strings.TrimSuffix(msg, " ("+cause.Error()+")")
	}
	// An error for the same DSN without a reason is the part before the reason.
	reason, ok := strings.CutPrefix(msg, pgconn.NewParseConfigError(parseErr.ConnString, "", nil).Error())
	if !ok {
		return unknown
	}
	reason, _, _ = strings.Cut(reason, ": ")
	return reason
}
