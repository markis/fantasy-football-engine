package query

import (
	"context"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/sleeper"
)

// svcWireNull is a NULL in the arguments and rows of an svcWireDB.
const svcWireNull = "<null>"

// svcWireStmt is one statement a svcWireDB received.
type svcWireStmt struct {
	sql       string
	args      []string // in text format, or svcWireNull
	roundTrip int      // statements of one pgx.Batch share a round trip
	inTx      bool     // sent between begin and commit
}

// svcWireReply answers a statement. With fail set the statement breaks off with
// that error after its rows.
type svcWireReply struct {
	types []uint32   // OID of each column
	rows  [][]string // in text format, or svcWireNull
	tag   string     // command tag, "OK" when empty
	fail  string
}

// svcWireDB is an in-process server that speaks the Postgres protocol. It knows no
// SQL: reply answers each statement, except that no value has a date. Like Postgres
// it skips the rest of a round trip after an error.
type svcWireDB struct {
	pool  *db.Pool
	reply func(svcWireStmt) svcWireReply

	mu         sync.Mutex
	received   []svcWireStmt
	roundTrips int
}

func newSvcWireDB(t *testing.T, reply func(svcWireStmt) svcWireReply) *svcWireDB {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	w := &svcWireDB{reply: reply}
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go w.serve(conn)
		}
	}()

	// In exec mode pgx sends every argument as text and asks for no types, so it
	// has to be told what Sleeper's lists are.
	cfg, err := pgxpool.ParseConfig(
		"postgres://user:pass@" + listener.Addr().String() + "/db?sslmode=disable&default_query_exec_mode=exec")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterDefaultPgType(sleeper.FlexStringSlice{}, "_text")
		return nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	w.pool = &db.Pool{Pool: pool}
	return w
}

// svcWireCount answers a SELECT count(*) with n.
func svcWireCount(n int) svcWireReply {
	return svcWireReply{types: []uint32{pgtype.Int8OID}, rows: [][]string{{strconv.Itoa(n)}}}
}

// statements returns the received statements that contain fragment, in order.
func (w *svcWireDB) statements(fragment string) []svcWireStmt {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(w.received), func(s svcWireStmt) bool { return !strings.Contains(s.sql, fragment) })
}

func (w *svcWireDB) record(stmt svcWireStmt) svcWireReply {
	w.mu.Lock()
	w.received = append(w.received, stmt)
	w.mu.Unlock()
	if asksValuesDate(stmt.sql) {
		return svcWireReply{types: noValuesDate.types, rows: [][]string{{svcWireNull}}}
	}
	return w.reply(stmt)
}

func (w *svcWireDB) nextRoundTrip() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.roundTrips++
	return w.roundTrips
}

func (w *svcWireDB) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	session := &svcWireSession{db: w, backend: backend, status: 'I'}
	session.finishRoundTrip()
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		session.handle(msg)
	}
}

// svcWireSession is the state of one connection.
type svcWireSession struct {
	db      *svcWireDB
	backend *pgproto3.Backend
	status  byte // transaction status: I, T or E
	trip    int
	broken  bool // skip messages until the next Sync
	stmt    svcWireStmt
	reply   svcWireReply
}

func (s *svcWireSession) finishRoundTrip() {
	s.backend.Send(&pgproto3.ReadyForQuery{TxStatus: s.status})
	s.broken = false
	s.trip = s.db.nextRoundTrip()
}

func (s *svcWireSession) handle(msg pgproto3.FrontendMessage) {
	if _, isSync := msg.(*pgproto3.Sync); isSync {
		s.finishRoundTrip()
		return
	}
	if s.broken {
		return
	}
	switch m := msg.(type) {
	case *pgproto3.Query: // pgx sends statements without arguments this way
		s.reply = s.db.record(svcWireStmt{sql: m.String, roundTrip: s.trip, inTx: s.status == 'T'})
		s.describe()
		s.execute(m.String)
		s.finishRoundTrip()
	case *pgproto3.Parse:
		s.stmt = svcWireStmt{sql: m.Query, roundTrip: s.trip, inTx: s.status == 'T'}
		s.backend.Send(&pgproto3.ParseComplete{})
	case *pgproto3.Bind:
		for _, p := range m.Parameters {
			arg := svcWireNull
			if p != nil {
				arg = string(p)
			}
			s.stmt.args = append(s.stmt.args, arg)
		}
		s.reply = s.db.record(s.stmt)
		s.backend.Send(&pgproto3.BindComplete{})
	case *pgproto3.Describe:
		s.describe()
	case *pgproto3.Execute:
		s.execute(s.stmt.sql)
	}
}

func (s *svcWireSession) describe() {
	if len(s.reply.types) == 0 {
		s.backend.Send(&pgproto3.NoData{})
		return
	}
	fields := make([]pgproto3.FieldDescription, len(s.reply.types))
	for i, oid := range s.reply.types {
		fields[i].DataTypeOID = oid
	}
	s.backend.Send(&pgproto3.RowDescription{Fields: fields})
}

func (s *svcWireSession) execute(sql string) {
	for _, row := range s.reply.rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			if value != svcWireNull {
				values[i] = []byte(value)
			}
		}
		s.backend.Send(&pgproto3.DataRow{Values: values})
	}
	if s.reply.fail != "" {
		s.backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "XX000", Message: s.reply.fail})
		s.broken = true
		if s.status == 'T' {
			s.status = 'E'
		}
		return
	}
	tag := s.reply.tag
	switch {
	case sql == "begin":
		s.status, tag = 'T', "BEGIN"
	case sql == "commit" && s.status == 'T':
		s.status, tag = 'I', "COMMIT"
	case sql == "commit", sql == "rollback":
		s.status, tag = 'I', "ROLLBACK"
	case tag == "":
		tag = "OK"
	}
	s.backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
}
