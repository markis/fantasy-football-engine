package db

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	vectorCheckSQL  = "SELECT to_regtype('vector') IS NOT NULL"
	vectorLookupSQL = "to_regtype('vector')::oid"
)

// scriptedPostgres speaks the simple query protocol and records what it is sent.
// By default every migration is already applied and the vector types exist.
type scriptedPostgres struct {
	noVectorOnConnect bool   // connections find no vector type
	noVectorEver      bool   // looking the types up finds nothing either
	failOn            string // statements containing this fail

	mu          sync.Mutex
	connections int
	statements  []string
}

func (s *scriptedPostgres) start(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return "postgres://user:s3cret@" + listener.Addr().String() + "/db?sslmode=disable&default_query_exec_mode=simple_protocol"
}

func (s *scriptedPostgres) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	s.mu.Lock()
	s.connections++
	s.mu.Unlock()
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		query, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		s.answer(backend, query.String)
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

func (s *scriptedPostgres) answer(backend *pgproto3.Backend, sql string) {
	s.mu.Lock()
	s.statements = append(s.statements, sql)
	s.mu.Unlock()

	if s.failOn != "" && strings.Contains(sql, s.failOn) {
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: "scripted failure"})
		return
	}
	columns, oid, value := 1, uint32(pgtype.BoolOID), []byte("t")
	switch {
	case strings.Contains(sql, vectorLookupSQL):
		columns, oid, value = 6, pgtype.OIDOID, []byte("16384")
		if s.noVectorEver {
			value = nil
		}
	case strings.Contains(sql, vectorCheckSQL) && s.noVectorOnConnect:
		value = []byte("f")
	case strings.Contains(sql, "SELECT count(*)"):
		oid, value = pgtype.Int8OID, []byte("9")
	}
	field := pgproto3.FieldDescription{Name: []byte("answer"), DataTypeOID: oid}
	backend.Send(&pgproto3.RowDescription{Fields: slices.Repeat([]pgproto3.FieldDescription{field}, columns)})
	backend.Send(&pgproto3.DataRow{Values: slices.Repeat([][]byte{value}, columns)})
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
}

func (s *scriptedPostgres) connectionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connections
}

// ran returns the received statements that contain one of the fragments, as the
// fragment, in the order they arrived.
func (s *scriptedPostgres) ran(fragments ...string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []string
	for _, statement := range s.statements {
		for _, fragment := range fragments {
			if strings.Contains(statement, fragment) {
				found = append(found, fragment)
			}
		}
	}
	return found
}

// connectOnce opens a pool with a window that allows a single attempt.
func connectOnce(t *testing.T, server *scriptedPostgres) (*Pool, error) {
	t.Helper()
	pool, err := newWithRetryWindow(t.Context(), server.start(t), time.Millisecond)
	if err == nil {
		t.Cleanup(pool.Close)
	}
	return pool, err
}

//nolint:paralleltest // replaces the default logger
func TestNew_ConnectsWithVectorTypesAndHidesPassword(t *testing.T) {
	logs := captureDBLogs(t)
	pool, err := New(t.Context(), (&scriptedPostgres{}).start(t))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer pool.Close()

	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer conn.Release()
	for _, name := range []string{"vector", "halfvec", "sparsevec"} {
		if _, ok := conn.Conn().TypeMap().TypeForName(name); !ok {
			t.Errorf("type %q is not registered", name)
		}
	}
	if got := logs.String(); !strings.Contains(got, "database connected") || strings.Contains(got, "s3cret") {
		t.Errorf("log should report the connection without the password:\n%s", got)
	}
}

func TestNew_RejectsInvalidDSN(t *testing.T) {
	t.Parallel()

	_, err := New(t.Context(), "postgres://user:s3cret@localhost:notaport/db")
	if err == nil || !strings.Contains(err.Error(), "parse dsn") {
		t.Fatalf("New() error = %v, want a parse error", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks the password: %v", err)
	}
}

// A connection whose vector types are in doubt must not enter the pool: it
// would fail later, on the first query with an embedding.
func TestNewWithRetryWindow_FailsWhenVectorTypesCannotBeRegistered(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ name, failOn, want string }{
		{"check fails", vectorCheckSQL, "check vector type"},
		{"lookup fails", vectorLookupSQL, "register vector types"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := connectOnce(t, &scriptedPostgres{failOn: tt.failOn})
			if _, isPgErr := errors.AsType[*pgconn.PgError](err); !isPgErr || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q wrapping the database error", err, tt.want)
			}
		})
	}
}

// Only a pool that connected before the extension existed has to reconnect.
func TestRunMigrations_ReconnectsOnlyForNewVectorTypes(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name            string
		server          *scriptedPostgres
		wantConnections int
	}{
		{"types known", &scriptedPostgres{}, 1},
		{"types new", &scriptedPostgres{noVectorOnConnect: true}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pool, err := connectOnce(t, tt.server)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			if err := pool.RunMigrations(t.Context()); err != nil {
				t.Fatalf("RunMigrations() error = %v", err)
			}
			if err := pool.Ping(t.Context()); err != nil {
				t.Fatalf("Ping() error = %v", err)
			}
			if got := tt.server.connectionCount(); got != tt.wantConnections {
				t.Errorf("opened %d connections, want %d", got, tt.wantConnections)
			}
		})
	}
}

func TestPoolRunMigrations_ReportsFailures(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		server *scriptedPostgres
		want   string
	}{
		{"tracking table", &scriptedPostgres{failOn: "CREATE TABLE IF NOT EXISTS schema_migrations"}, "create schema_migrations"},
		{"extension still missing", &scriptedPostgres{noVectorOnConnect: true, noVectorEver: true}, "register vector types"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pool, err := connectOnce(t, tt.server)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			if err := pool.RunMigrations(t.Context()); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("RunMigrations() error = %v, want %q", err, tt.want)
			}
			if n := pool.Stat().AcquiredConns(); n != 0 {
				t.Errorf("kept %d connections, want 0", n)
			}
			// The lock belongs to the session, which goes back to the pool.
			want := []string{"pg_try_advisory_lock", "pg_advisory_unlock"}
			if got := tt.server.ran(want...); !slices.Equal(got, want) {
				t.Errorf("lock statements = %v, want %v", got, want)
			}
		})
	}
}

func TestPoolRunMigrations_FailsOnClosedPool(t *testing.T) {
	t.Parallel()

	server := &scriptedPostgres{}
	pool, err := connectOnce(t, server)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	pool.Close()
	if err := pool.RunMigrations(t.Context()); err == nil || !strings.Contains(err.Error(), "acquire migration connection") {
		t.Errorf("RunMigrations() error = %v, want it to report the missing connection", err)
	}
	if got := server.ran("pg_try_advisory_lock"); len(got) != 0 {
		t.Error("took the migration lock without a connection")
	}
}

// A failed BEGIN must name its cause and leave the connection usable.
func TestPgxMigrationConn_BeginFails(t *testing.T) {
	t.Parallel()

	pool, err := connectOnce(t, &scriptedPostgres{failOn: "begin"})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer conn.Release()

	tx, err := pgxMigrationConn{Conn: conn}.Begin(t.Context())
	if _, isPgErr := errors.AsType[*pgconn.PgError](err); !isPgErr {
		t.Errorf("Begin() error = %v, want the database error", err)
	}
	if tx != nil {
		t.Errorf("Begin() = %v, want no transaction", tx)
	}
}

// newBubblePool returns a pool for a synctest bubble. The first refusals dials
// fail, later ones reach an in-memory server. It also returns the dial times.
func newBubblePool(t *testing.T, refusals int) (*pgxpool.Pool, *[]time.Duration) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://user:pass@127.0.0.1:5432/db?sslmode=disable")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	start := time.Now()
	var dials []time.Duration
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		dials = append(dials, time.Since(start))
		if len(dials) <= refusals {
			return nil, errInjectedDB
		}
		client, server := net.Pipe()
		go (&scriptedPostgres{}).serve(server)
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, &dials
}

func TestWaitForPostgres_RetriesWithBackoffUntilReady(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		pool, dials := newBubblePool(t, 3)
		if err := waitForPostgres(t.Context(), pool, connectRetryWindow); err != nil {
			t.Fatalf("waitForPostgres() error = %v", err)
		}
		want := []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond, 3500 * time.Millisecond}
		if !slices.Equal(*dials, want) {
			t.Errorf("dialed at %v, want %v", *dials, want)
		}
	})
}

// The delay stops growing at 10s, so a database that comes back late in the
// window is still noticed, and the wait never outlasts the window.
func TestWaitForPostgres_CapsBackoffWithinWindow(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		pool, dials := newBubblePool(t, 1000)
		if err := waitForPostgres(t.Context(), pool, 90*time.Second); !errors.Is(err, errInjectedDB) {
			t.Fatalf("waitForPostgres() error = %v, want the last ping error", err)
		}
		last := (*dials)[len(*dials)-1]
		if last > 90*time.Second || last <= 80*time.Second {
			t.Errorf("last attempt at %v, want one in the last 10s of the window", last)
		}
		for i := 1; i < len(*dials); i++ {
			if gap := (*dials)[i] - (*dials)[i-1]; gap > 10*time.Second {
				t.Errorf("waited %v before attempt %d, want at most 10s", gap, i+1)
			}
		}
	})
}

func TestWaitForPostgres_StopsWhenContextEnds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		pool, dials := newBubblePool(t, 1000)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		if err := waitForPostgres(ctx, pool, connectRetryWindow); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waitForPostgres() error = %v, want %v", err, context.DeadlineExceeded)
		}
		if waited := time.Since(start); waited != time.Second || len(*dials) != 2 {
			t.Errorf("gave up after %v and %d attempts, want 1s and 2", waited, len(*dials))
		}
	})
}

func TestRedactDSN_RemovesPasswordOnly(t *testing.T) {
	t.Parallel()

	for dsn, want := range map[string]string{
		"postgres://user:s3cret@db:5432/ff?sslmode=disable": "postgres://user:***@db:5432/ff?sslmode=disable",
		"postgres://user@db:5432/ff":                        "postgres://user@db:5432/ff",
		"host=db user=ff password=s3cret dbname=ff":         "host=db user=ff password=*** dbname=ff",
		"host=db passwd=s3cret pwd=s3cret":                  "host=db passwd=*** pwd=***",
		"postgres://db/ff?user=ff&password=s3cret":          "postgres://db/ff?user=ff&password=***",
	} {
		if got := redactDSN(dsn); got != want {
			t.Errorf("redactDSN(%q) = %q, want %q", dsn, got, want)
		}
	}
}
