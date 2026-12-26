package sync

import (
	"context"
	"net"
	"strconv"
	"strings"
	stdsync "sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
)

// syncSQLReply answers the statements that contain match. Its rows hold text
// values. A statement without a reply succeeds and returns no rows.
type syncSQLReply struct {
	match string
	rows  [][]string
	tag   string // command tag, which carries the number of affected rows
	fails bool
}

// syncPostgresScript is an in-process server that speaks the Postgres protocol.
// It does not interpret SQL: it only answers from a script and records the
// statements, with the arguments filled in and whitespace collapsed.
type syncPostgresScript struct {
	replies    []syncSQLReply
	mu         stdsync.Mutex
	statements []string
}

func newSyncPostgresScript(t *testing.T, replies ...syncSQLReply) (*db.Pool, *syncPostgresScript) {
	t.Helper()
	server := &syncPostgresScript{replies: replies}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	cfg, err := pgxpool.ParseConfig(
		"postgres://user:pass@" + listener.Addr().String() + "/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	// A real server reports the type of a uuid[] argument. The simple protocol
	// does not ask, so pgx has to be told.
	cfg.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterDefaultPgType([]uuid.UUID{}, "_uuid")
		return nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}, server
}

func (s *syncPostgresScript) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	// pgx insists on these two settings before it uses the simple protocol.
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		query, isQuery := msg.(*pgproto3.Query)
		if !isQuery {
			return
		}
		sendSyncSQLReply(backend, s.answer(query.String))
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// answer records sql and returns the first reply that matches it.
func (s *syncPostgresScript) answer(sql string) syncSQLReply {
	sql = strings.Join(strings.Fields(sql), " ")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statements = append(s.statements, sql)
	for _, reply := range s.replies {
		if strings.Contains(sql, reply.match) {
			return reply
		}
	}
	return syncSQLReply{}
}

func sendSyncSQLReply(backend *pgproto3.Backend, reply syncSQLReply) {
	if reply.fails {
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: "scripted failure"})
		return
	}
	if len(reply.rows) > 0 {
		columns := make([]pgproto3.FieldDescription, len(reply.rows[0]))
		for i := range columns {
			columns[i].DataTypeOID = pgtype.TextOID
			// Numbers only scan from their own type.
			if _, err := strconv.Atoi(reply.rows[0][i]); err == nil {
				columns[i].DataTypeOID = pgtype.Int8OID
			} else if _, err := strconv.ParseFloat(reply.rows[0][i], 64); err == nil {
				columns[i].DataTypeOID = pgtype.Float8OID
			}
		}
		backend.Send(&pgproto3.RowDescription{Fields: columns})
	}
	for _, row := range reply.rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			values[i] = []byte(value)
		}
		backend.Send(&pgproto3.DataRow{Values: values})
	}
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(reply.tag)})
}

// containing returns the recorded statements that contain every part.
func (s *syncPostgresScript) containing(parts ...string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []string
	for _, sql := range s.statements {
		matches := true
		for _, part := range parts {
			matches = matches && strings.Contains(sql, part)
		}
		if matches {
			found = append(found, sql)
		}
	}
	return found
}

// wantOne fails the test unless exactly one statement contains every part.
func (s *syncPostgresScript) wantOne(t *testing.T, parts ...string) {
	t.Helper()
	if found := s.containing(parts...); len(found) != 1 {
		t.Errorf("%d statements contain %q, want 1; all statements:\n%s", len(found), parts, strings.Join(s.containing(), "\n"))
	}
}

// wantNone fails the test if a statement contains every part.
func (s *syncPostgresScript) wantNone(t *testing.T, parts ...string) {
	t.Helper()
	if found := s.containing(parts...); len(found) != 0 {
		t.Errorf("unexpected statements with %q:\n%s", parts, strings.Join(found, "\n"))
	}
}
