package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestInstrumentPool_InstallsTracer(t *testing.T) {
	t.Parallel()

	cfg, err := pgxpool.ParseConfig("postgres://user:pass@localhost:5432/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	instrumentPool(cfg)
	if cfg.ConnConfig.Tracer == nil {
		t.Fatal("pgx tracer not installed on pool config")
	}
}

func TestNewWithRetryWindow_RetriesThenGivesUp(t *testing.T) {
	t.Parallel()

	// Nothing listens on port 1, so every ping fails. A window shorter than the
	// initial backoff means exactly one attempt before New reports the error —
	// which is the behavior a caller relies on to fail fast on a bad DSN.
	const retryWindow = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	pool, err := newWithRetryWindow(ctx, "postgres://user:pass@127.0.0.1:1/db?sslmode=disable", retryWindow)
	elapsed := time.Since(start)

	if pool != nil {
		t.Fatal("expected no pool on unreachable database")
	}
	if err == nil {
		t.Fatal("expected an error on unreachable database")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("give-up took too long: %v", elapsed)
	}
}

// 001_schema creates the vector extension, so on a brand-new database the pool
// has to connect without the vector type, or migrations could never run.
func TestPool_MigratesDatabaseWithoutVectorType(t *testing.T) {
	t.Parallel()

	dsn, commits := startFakePostgres(t)
	pool, err := newWithRetryWindow(t.Context(), dsn, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("newWithRetryWindow() error = %v", err)
	}
	if err = pool.RunMigrations(t.Context()); err != nil {
		t.Fatalf("RunMigrations() error = %v", err)
	}
	if n := pool.Stat().AcquiredConns(); n != 0 {
		t.Fatalf("RunMigrations() kept %d pool connections, want 0", n)
	}
	pool.Close()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}
	if n := int(commits.Load()); n != len(migrations) {
		t.Fatalf("committed %d transactions, want one per migration (%d)", n, len(migrations))
	}
}

func TestLoadMigrations_EmbeddedOrderAndContents(t *testing.T) {
	t.Parallel()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}
	if len(migrations) < 9 {
		t.Fatalf("expected at least 9 embedded migrations, got %d", len(migrations))
	}

	for i, m := range migrations {
		wantPrefix := fmt.Sprintf("%03d_", i+1)
		if !strings.HasPrefix(m.version, wantPrefix) {
			t.Errorf("migration[%d].version = %q, want prefix %q", i, m.version, wantPrefix)
		}
		if strings.HasSuffix(m.version, ".sql") {
			t.Errorf("migration[%d].version = %q should not include .sql suffix", i, m.version)
		}
		if strings.TrimSpace(m.sql) == "" {
			t.Errorf("migration %q has empty SQL", m.version)
		}
	}
}

func TestEmbeddedMigrations_002RawDocumentOrder(t *testing.T) {
	t.Parallel()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}

	sql := findMigrationSQL(t, migrations, "002_pipeline")
	createIdx := strings.Index(sql, "CREATE TABLE IF NOT EXISTS raw_document")
	if createIdx == -1 {
		t.Fatal("002_pipeline missing CREATE TABLE IF NOT EXISTS raw_document")
	}
	alterIdx := strings.Index(sql, "ALTER TABLE raw_document")
	if alterIdx != -1 && alterIdx < createIdx {
		t.Fatalf("ALTER TABLE raw_document (offset %d) precedes CREATE TABLE IF NOT EXISTS raw_document (offset %d)",
			alterIdx, createIdx)
	}
	if strings.Contains(sql, "fp_note_check") {
		t.Fatal("002_pipeline should not create unused fp_note_check table")
	}
}

func TestEmbeddedMigrations_HammingDistanceUsesBitCount(t *testing.T) {
	t.Parallel()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}

	for _, m := range migrations {
		if strings.Contains(stripSQLComments(m.sql), "WHILE x > 0") {
			t.Errorf("migration %q still contains buggy signed-bigint WHILE x > 0 loop", m.version)
		}
	}

	for _, ver := range []string{"002_pipeline", "009_cleanup_hamming_and_fp_note_check"} {
		sql := findMigrationSQL(t, migrations, ver)
		if !strings.Contains(sql, "bit_count((a # b)::bit(64))") {
			t.Errorf("migration %q should define hamming_distance using bit_count((a # b)::bit(64))", ver)
		}
	}

	cleanupSQL := findMigrationSQL(t, migrations, "009_cleanup_hamming_and_fp_note_check")
	if !strings.Contains(cleanupSQL, "DROP TABLE IF EXISTS fp_note_check") {
		t.Error("009_cleanup_hamming_and_fp_note_check should drop fp_note_check")
	}
}

func TestEmbeddedMigrations_TransactionSafe(t *testing.T) {
	t.Parallel()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}

	// Statements that fail inside a transaction, or that end the migration's own.
	forbidden := regexp.MustCompile(
		`(?im)\b(?:RE)?INDEX\b[^;]*\bCONCURRENTLY\b|` +
			`(?:^|;)\s*(?:COMMIT|ROLLBACK|VACUUM|CREATE\s+DATABASE|ALTER\s+SYSTEM)\b`)
	for _, m := range migrations {
		if stmt := forbidden.FindString(stripSQLComments(m.sql)); stmt != "" {
			t.Errorf("migration %q contains non-transactional statement %q", m.version, stmt)
		}
	}
}

func TestLegacyMigrationProbes_MatchEmbeddedMigrations(t *testing.T) {
	t.Parallel()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}

	embedded := make(map[string]string, len(migrations))
	for _, m := range migrations {
		embedded[m.version] = stripSQLComments(m.sql)
	}

	tableName := regexp.MustCompile(`table_name = '(\w+)'`)
	for version, probe := range legacyMigrationProbes {
		sql, ok := embedded[version]
		if !ok {
			t.Errorf("legacyMigrationProbes references unknown migration %q", version)
			continue
		}
		for _, table := range tableName.FindAllStringSubmatch(probe, -1) {
			if !strings.Contains(sql, table[1]) {
				t.Errorf("probe for %q checks table %q, which that migration does not touch", version, table[1])
			}
		}
	}
	if _, ok := legacyMigrationProbes["009_cleanup_hamming_and_fp_note_check"]; ok {
		t.Error("new migration 009_cleanup_hamming_and_fp_note_check must not be in legacyMigrationProbes")
	}
}

func TestRunMigrations_FreshDB(t *testing.T) {
	t.Parallel()

	migrations := sampleMigrations()
	conn := newFakeMigrationConn()

	if err := runMigrations(context.Background(), conn, migrations); err != nil {
		t.Fatalf("runMigrations() error = %v", err)
	}

	if !conn.lockAcquired || !conn.lockReleased {
		t.Fatalf("advisory lock lifecycle incomplete: acquired=%v released=%v", conn.lockAcquired, conn.lockReleased)
	}
	if conn.lockKey != migrationLockID || conn.unlockKey != migrationLockID {
		t.Fatalf("unexpected lock keys: lock=%d unlock=%d want=%d", conn.lockKey, conn.unlockKey, migrationLockID)
	}
	if !conn.createdTrackingTable {
		t.Fatal("expected schema_migrations table to be created")
	}
	if conn.lockEventIndex != 0 {
		t.Fatalf("expected advisory lock to be first operation, got index %d", conn.lockEventIndex)
	}
	if last := conn.events[len(conn.events)-1]; last != "unlock" {
		t.Fatalf("expected advisory unlock to be last operation, got %q", last)
	}

	wantApplied := []string{"001_schema", "002_pipeline", "006_news_chunks", "009_cleanup_hamming_and_fp_note_check"}
	if !slices.Equal(conn.executedSQLVersions, wantApplied) {
		t.Fatalf("executed SQL = %v, want %v", conn.executedSQLVersions, wantApplied)
	}
	if conn.committedTxs != len(wantApplied) {
		t.Fatalf("committedTxs = %d, want %d", conn.committedTxs, len(wantApplied))
	}
	for _, v := range wantApplied {
		if !conn.tracked[v] {
			t.Errorf("version %q was not recorded in schema_migrations", v)
		}
	}
}

func TestRunMigrations_WaitsForLock(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		conn := newFakeMigrationConn()
		conn.lockBusy = 5

		if err := runMigrations(t.Context(), conn, sampleMigrations()); err != nil {
			t.Fatalf("runMigrations() error = %v", err)
		}
		if conn.lockEventIndex != 0 {
			t.Fatalf("operations = %v, want the lock to come first", conn.events)
		}
		if len(conn.executedSQLVersions) != len(sampleMigrations()) {
			t.Fatalf("executed SQL = %v, want every migration", conn.executedSQLVersions)
		}
	})
}

func TestRunMigrations_StopsWaitingForLockWhenContextEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		conn := newFakeMigrationConn()
		conn.lockBusy = math.MaxInt

		if err := runMigrations(ctx, conn, sampleMigrations()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("runMigrations() error = %v, want %v", err, context.DeadlineExceeded)
		}
		if len(conn.events) != 0 {
			t.Fatalf("operations = %v, want none without the lock", conn.events)
		}
	})
}

func TestRunMigrations_AlreadyTrackedSkipsApplied(t *testing.T) {
	t.Parallel()

	migrations := sampleMigrations()
	conn := newFakeMigrationConn()
	conn.existingSource = true
	conn.tracked["001_schema"] = true
	conn.tracked["002_pipeline"] = true

	if err := runMigrations(context.Background(), conn, migrations); err != nil {
		t.Fatalf("runMigrations() error = %v", err)
	}

	wantExecuted := []string{"006_news_chunks", "009_cleanup_hamming_and_fp_note_check"}
	if !slices.Equal(conn.executedSQLVersions, wantExecuted) {
		t.Fatalf("executed SQL = %v, want %v", conn.executedSQLVersions, wantExecuted)
	}
	if !conn.lockReleased {
		t.Fatal("expected advisory lock to be released")
	}
}

func TestRunMigrations_LegacyBackfillPartial(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		presentProbes  map[string]bool
		wantBackfilled []string
		wantExecuted   []string
	}{
		{
			name: "stopped at 005 runs 006 through 009",
			presentProbes: map[string]bool{
				"001_schema":            true,
				"002_pipeline":          true,
				"003_leaguemates":       true,
				"004_leaguemates_tier2": true,
				"005_leaguemates_tier3": true,
			},
			wantBackfilled: []string{
				"001_schema", "002_pipeline", "003_leaguemates", "004_leaguemates_tier2", "005_leaguemates_tier3",
			},
			wantExecuted: []string{
				"006_news_chunks", "007_rechunk_oversized", "008_drop_news_item_embedding", "009_cleanup_hamming_and_fp_note_check",
			},
		},
		{
			name: "stopped at 006 runs 007 through 009",
			presentProbes: map[string]bool{
				"001_schema":            true,
				"002_pipeline":          true,
				"003_leaguemates":       true,
				"004_leaguemates_tier2": true,
				"005_leaguemates_tier3": true,
				"006_news_chunks":       true,
			},
			wantBackfilled: []string{
				"001_schema", "002_pipeline", "003_leaguemates", "004_leaguemates_tier2", "005_leaguemates_tier3", "006_news_chunks",
			},
			wantExecuted: []string{
				"007_rechunk_oversized", "008_drop_news_item_embedding", "009_cleanup_hamming_and_fp_note_check",
			},
		},
		{
			name: "already at 008 still runs 009",
			presentProbes: map[string]bool{
				"001_schema":                   true,
				"002_pipeline":                 true,
				"003_leaguemates":              true,
				"004_leaguemates_tier2":        true,
				"005_leaguemates_tier3":        true,
				"006_news_chunks":              true,
				"007_rechunk_oversized":        true,
				"008_drop_news_item_embedding": true,
			},
			wantBackfilled: []string{
				"001_schema", "002_pipeline", "003_leaguemates", "004_leaguemates_tier2",
				"005_leaguemates_tier3", "006_news_chunks", "007_rechunk_oversized", "008_drop_news_item_embedding",
			},
			wantExecuted: []string{
				"009_cleanup_hamming_and_fp_note_check",
			},
		},
	}

	embedded, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}
	embedded = embedded[:9] // the cases describe 001 to 009

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			conn := newFakeMigrationConn()
			conn.existingSource = true
			conn.probeResults = tc.presentProbes
			// Build deterministic synthetic SQL per embedded version so the fake
			// can identify which versions had their SQL executed.
			migs := make([]migrationFile, 0, len(embedded))
			for _, m := range embedded {
				migs = append(migs, migrationFile{
					version: m.version,
					sql:     "-- MIGRATION:" + m.version,
				})
			}

			if err := runMigrations(context.Background(), conn, migs); err != nil {
				t.Fatalf("runMigrations() error = %v", err)
			}

			if !slices.Equal(conn.executedSQLVersions, tc.wantExecuted) {
				t.Errorf("executed SQL = %v, want %v", conn.executedSQLVersions, tc.wantExecuted)
			}
			for _, v := range tc.wantBackfilled {
				if !conn.tracked[v] {
					t.Errorf("expected %q to be backfilled in schema_migrations", v)
				}
				if slices.Contains(conn.executedSQLVersions, v) {
					t.Errorf("backfilled migration %q should not have had its SQL executed", v)
				}
			}
			for _, v := range tc.wantExecuted {
				if !conn.tracked[v] {
					t.Errorf("expected executed migration %q to be recorded in schema_migrations", v)
				}
			}
			if !conn.lockReleased {
				t.Error("expected advisory lock to be released")
			}
		})
	}
}

func TestRunMigrations_RollsBackAndUnlocksOnFailure(t *testing.T) {
	t.Parallel()

	migrations := sampleMigrations()
	conn := newFakeMigrationConn()
	conn.failOnSQL = "-- MIGRATION:002_pipeline"

	err := runMigrations(context.Background(), conn, migrations)
	if err == nil {
		t.Fatal("expected error when migration SQL fails")
	}
	if !strings.Contains(err.Error(), "002_pipeline") {
		t.Fatalf("error %q should mention failing migration 002_pipeline", err.Error())
	}
	if !conn.tracked["001_schema"] {
		t.Error("001_schema should remain committed")
	}
	if conn.tracked["002_pipeline"] {
		t.Error("002_pipeline must not be recorded after rollback")
	}
	if conn.tracked["006_news_chunks"] {
		t.Error("subsequent migrations must not run after failure")
	}
	if conn.rolledBackTxs != 1 {
		t.Errorf("rolledBackTxs = %d, want 1", conn.rolledBackTxs)
	}
	if !conn.lockReleased {
		t.Error("advisory lock must be released even when a migration fails")
	}
}

func TestRunMigrations_UnlocksWithUncanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	migrations := sampleMigrations()
	conn := newFakeMigrationConn()
	conn.failOnSQL = "-- MIGRATION:001_schema"
	conn.onFail = cancel

	err := runMigrations(ctx, conn, migrations)
	if err == nil {
		t.Fatal("expected error on canceled migration")
	}
	if !conn.lockReleased {
		t.Fatal("expected advisory lock to be released")
	}
	if conn.unlockCtxErr != nil {
		t.Fatalf("advisory unlock received canceled context: %v", conn.unlockCtxErr)
	}
	if conn.rollbackCtxErr != nil {
		t.Fatalf("transaction rollback received canceled context: %v", conn.rollbackCtxErr)
	}
}

func stripSQLComments(sql string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(sql, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func findMigrationSQL(t *testing.T, migrations []migrationFile, version string) string {
	t.Helper()

	for _, m := range migrations {
		if m.version == version {
			return m.sql
		}
	}
	t.Fatalf("migration %q not found", version)
	return ""
}

func sampleMigrations() []migrationFile {
	return []migrationFile{
		{version: "001_schema", sql: "-- MIGRATION:001_schema"},
		{version: "002_pipeline", sql: "-- MIGRATION:002_pipeline"},
		{version: "006_news_chunks", sql: "-- MIGRATION:006_news_chunks"},
		{version: "009_cleanup_hamming_and_fp_note_check", sql: "-- MIGRATION:009_cleanup_hamming_and_fp_note_check"},
	}
}

var (
	errUnexpectedScan            = errors.New("unexpected scan dest")
	errUnexpectedSQL             = errors.New("unexpected sql")
	errSimulatedMigrationFailure = errors.New("simulated migration failure")
)

type fakeRow struct {
	val any
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	switch d := dest[0].(type) {
	case *bool:
		*d = r.val.(bool)
	case *int:
		*d = r.val.(int)
	default:
		return fmt.Errorf("%w: %T", errUnexpectedScan, dest[0])
	}
	return nil
}

type fakeMigrationConn struct {
	lockBusy             int // attempts to take the lock that fail first
	existingSource       bool
	probeResults         map[string]bool
	tracked              map[string]bool
	failOnSQL            string
	onFail               func()
	events               []string
	lockEventIndex       int
	lockAcquired         bool
	lockReleased         bool
	lockKey              int64
	unlockKey            int64
	unlockCtxErr         error
	rollbackCtxErr       error
	createdTrackingTable bool
	executedSQLVersions  []string
	committedTxs         int
	rolledBackTxs        int
}

func newFakeMigrationConn() *fakeMigrationConn {
	return &fakeMigrationConn{
		probeResults:   make(map[string]bool),
		tracked:        make(map[string]bool),
		lockEventIndex: -1,
	}
}

func (f *fakeMigrationConn) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "pg_advisory_unlock"):
		f.events = append(f.events, "unlock")
		f.lockReleased = true
		f.unlockKey = arguments[0].(int64)
		f.unlockCtxErr = ctx.Err()
	case strings.Contains(sql, "CREATE TABLE IF NOT EXISTS schema_migrations"):
		f.events = append(f.events, "create_schema_migrations")
		f.createdTrackingTable = true
	default:
		return pgconn.CommandTag{}, fmt.Errorf("%w (conn.Exec): %s", errUnexpectedSQL, sql)
	}
	return pgconn.CommandTag{}, nil
}

func (f *fakeMigrationConn) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "pg_try_advisory_lock") {
		if f.lockBusy > 0 {
			f.lockBusy--
			return fakeRow{val: false}
		}
		f.lockEventIndex = len(f.events)
		f.events = append(f.events, "lock")
		f.lockAcquired = true
		f.lockKey = args[0].(int64)
		return fakeRow{val: true}
	}

	f.events = append(f.events, "query")
	switch {
	case strings.Contains(sql, "SELECT count(*) FROM schema_migrations"):
		return fakeRow{val: len(f.tracked)}
	case strings.Contains(sql, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)"):
		version := args[0].(string)
		return fakeRow{val: f.tracked[version]}
	}

	// Match per-migration legacy probes first (including 001_schema which checks table_name = 'source').
	for version, probe := range legacyMigrationProbes {
		if strings.TrimSpace(sql) == strings.TrimSpace(probe) {
			if version == "001_schema" && len(f.probeResults) == 0 {
				return fakeRow{val: f.existingSource}
			}
			return fakeRow{val: f.probeResults[version]}
		}
	}

	if strings.Contains(sql, "table_name = 'source'") {
		return fakeRow{val: f.existingSource}
	}
	return fakeRow{err: fmt.Errorf("%w (QueryRow): %s", errUnexpectedSQL, sql)}
}

func (f *fakeMigrationConn) Begin(_ context.Context) (migrationTx, error) {
	f.events = append(f.events, "begin")
	return &fakeMigrationTx{conn: f}, nil
}

type fakeMigrationTx struct {
	conn         *fakeMigrationConn
	pendingTrack []string
	pendingExec  []string
	closed       bool
}

func (t *fakeMigrationTx) Exec(_ context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	if t.closed {
		return pgconn.CommandTag{}, pgx.ErrTxClosed
	}
	if t.conn.failOnSQL != "" && sql == t.conn.failOnSQL {
		if t.conn.onFail != nil {
			t.conn.onFail()
		}
		return pgconn.CommandTag{}, errSimulatedMigrationFailure
	}
	if strings.Contains(sql, "INSERT INTO schema_migrations") {
		t.pendingTrack = append(t.pendingTrack, arguments[0].(string))
		return pgconn.CommandTag{}, nil
	}
	if ver, ok := strings.CutPrefix(sql, "-- MIGRATION:"); ok {
		t.pendingExec = append(t.pendingExec, ver)
		return pgconn.CommandTag{}, nil
	}
	return pgconn.CommandTag{}, fmt.Errorf("%w (tx.Exec): %s", errUnexpectedSQL, sql)
}

func (t *fakeMigrationTx) Commit(_ context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	for _, v := range t.pendingTrack {
		t.conn.tracked[v] = true
	}
	t.conn.executedSQLVersions = append(t.conn.executedSQLVersions, t.pendingExec...)
	t.conn.committedTxs++
	return nil
}

func (t *fakeMigrationTx) Rollback(ctx context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	t.conn.rollbackCtxErr = ctx.Err()
	t.conn.rolledBackTxs++
	return nil
}

// startFakePostgres serves just enough of the Postgres simple query protocol for
// a pool to run migrations on a database that starts out empty. It returns the
// server's DSN and the number of transactions committed so far.
func startFakePostgres(t *testing.T) (string, *atomic.Int32) {
	t.Helper()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		hasVector atomic.Bool
		commits   atomic.Int32
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFakePostgres(conn, &hasVector, &commits)
		}
	}()
	return "postgres://user:pass@" + ln.Addr().String() + "/db?sslmode=disable&default_query_exec_mode=simple_protocol", &commits
}

func serveFakePostgres(conn net.Conn, hasVector *atomic.Bool, commits *atomic.Int32) {
	defer conn.Close()

	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	// pgx uses the simple protocol only with these settings.
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.BackendKeyData{SecretKey: make([]byte, 4)})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})

	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		query, ok := msg.(*pgproto3.Query)
		if !ok { // the client is closing the connection
			return
		}

		// The lock is free and nothing exists, until 001_schema creates the vector
		// extension and pgxvec.RegisterTypes can look up its six types.
		columns, oid, value := 1, uint32(pgtype.BoolOID), []byte("f")
		switch {
		case query.String == "commit":
			commits.Add(1)
		case strings.Contains(query.String, "pg_try_advisory_lock"):
			value = []byte("t")
		case strings.Contains(query.String, "CREATE EXTENSION IF NOT EXISTS vector"):
			hasVector.Store(true)
		case strings.Contains(query.String, "to_regtype('vector')::oid"):
			columns, oid, value = 6, pgtype.OIDOID, nil
			if hasVector.Load() {
				value = []byte("16384")
			}
		}
		column := pgproto3.FieldDescription{Name: []byte("answer"), DataTypeOID: oid}
		backend.Send(&pgproto3.RowDescription{Fields: slices.Repeat([]pgproto3.FieldDescription{column}, columns)})
		backend.Send(&pgproto3.DataRow{Values: slices.Repeat([][]byte{value}, columns)})
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

func TestMigration011PerfIndexes(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Contains(names, "011_perf_indexes.sql") {
		t.Fatalf("011_perf_indexes.sql missing from embedded migrations: %v", names)
	}

	raw, err := migrationsFS.ReadFile("migrations/011_perf_indexes.sql")
	if err != nil {
		t.Fatalf("read 011_perf_indexes.sql: %v", err)
	}
	var sql strings.Builder
	for line := range strings.Lines(string(raw)) {
		if !strings.HasPrefix(line, "--") {
			sql.WriteString(line)
		}
	}

	// The drops come last: they lock out readers until the migration commits.
	creates, drops, _ := strings.Cut(sql.String(), "DROP INDEX IF EXISTS")
	mustCreate := []string{
		"ON fact USING hnsw (embedding vector_cosine_ops)",
		"WHERE embedding IS NOT NULL;",
		"idx_player_ranking_source_market_val",
		"(source, market, trade_value DESC NULLS LAST)",
		"idx_player_ranking_source_market_sf_val",
		"(source, market, sf_trade_value DESC NULLS LAST)",
		"idx_lta_league_id",
		"ON leaguemate_trade_asset (league_id)",
		"idx_news_item_source_created",
		"ON news_item (source_id, created_at)",
	}
	for _, want := range mustCreate {
		if !strings.Contains(creates, want) {
			t.Errorf("011_perf_indexes.sql does not create %q before the drops", want)
		}
	}
	mustDrop := []string{
		"idx_fact_embedding,",
		"idx_news_item_source,",
		"idx_prh_player",
		"idx_player_ranking_player",
		"lm_league_roster",
		"lrp_league_idx",
		"news_chunk_news_item_id_idx",
	}
	for _, want := range mustDrop {
		if !strings.Contains(drops, want) {
			t.Errorf("011_perf_indexes.sql does not drop %q", want)
		}
	}
}
