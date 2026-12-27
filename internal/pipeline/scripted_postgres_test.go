package pipeline

import (
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
)

// sqlNull is a NULL value in a scriptedReply row.
const sqlNull = "NULL"

// scriptedReply answers the statements that contain match. Its rows hold text
// values. A statement without a reply succeeds and returns no rows.
type scriptedReply struct {
	match string
	rows  [][]string
	fails bool
}

// scriptedPostgres is an in-process server that speaks the Postgres protocol.
// It does not interpret SQL: it only answers from a script and records the
// statements, with the arguments filled in and whitespace collapsed.
type scriptedPostgres struct {
	replies    []scriptedReply
	mu         sync.Mutex
	statements []string
}

func newScriptedPostgres(t *testing.T, replies ...scriptedReply) (*db.Pool, *scriptedPostgres) {
	t.Helper()
	server := &scriptedPostgres{replies: replies}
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
	pool, err := pgxpool.New(t.Context(),
		"postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}, server
}

func (s *scriptedPostgres) serve(conn net.Conn) {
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
		sendScriptedReply(backend, s.answer(query.String))
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// answer records sql and returns the first reply that matches it.
func (s *scriptedPostgres) answer(sql string) scriptedReply {
	sql = strings.Join(strings.Fields(sql), " ")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statements = append(s.statements, sql)
	for _, reply := range s.replies {
		if strings.Contains(sql, reply.match) {
			return reply
		}
	}
	return scriptedReply{}
}

func sendScriptedReply(backend *pgproto3.Backend, reply scriptedReply) {
	if reply.fails {
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: "scripted failure"})
		return
	}
	if len(reply.rows) > 0 {
		columns := make([]pgproto3.FieldDescription, len(reply.rows[0]))
		for i := range columns {
			columns[i].DataTypeOID = pgtype.TextOID
			// Timestamps, numbers and booleans only scan from their own types.
			switch value := reply.rows[0][i]; {
			case value == "t" || value == "f":
				columns[i].DataTypeOID = pgtype.BoolOID
			case strings.HasSuffix(value, "+00"):
				columns[i].DataTypeOID = pgtype.TimestamptzOID
			case value != "" && strings.Trim(value, "0123456789") == "":
				columns[i].DataTypeOID = pgtype.Int8OID
			}
		}
		backend.Send(&pgproto3.RowDescription{Fields: columns})
	}
	for _, row := range reply.rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			if value != sqlNull {
				values[i] = []byte(value)
			}
		}
		backend.Send(&pgproto3.DataRow{Values: values})
	}
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
}

// containing returns the recorded statements that contain every part.
func (s *scriptedPostgres) containing(parts ...string) []string {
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
func (s *scriptedPostgres) wantOne(t *testing.T, parts ...string) {
	t.Helper()
	if found := s.containing(parts...); len(found) != 1 {
		t.Errorf("%d statements contain %q, want 1; all statements:\n%s", len(found), parts, strings.Join(s.containing(), "\n"))
	}
}

// wantNone fails the test if a statement contains every part.
func (s *scriptedPostgres) wantNone(t *testing.T, parts ...string) {
	t.Helper()
	if found := s.containing(parts...); len(found) != 0 {
		t.Errorf("unexpected statements with %q:\n%s", parts, strings.Join(found, "\n"))
	}
}
