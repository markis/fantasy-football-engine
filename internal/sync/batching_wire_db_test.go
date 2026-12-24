package sync

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
)

// batchingWireNull is a NULL in the arguments and rows of a batchingWireDB.
const batchingWireNull = "<null>"

// batchingWireStmt is one statement a batchingWireDB received.
type batchingWireStmt struct {
	sql       string
	args      []string // in text format, or batchingWireNull
	roundTrip int      // statements of one pgx.Batch share a round trip
	inTx      bool     // sent between begin and commit
}

// batchingWireReply answers a statement. With fail set the statement breaks off with
// that error after its rows.
type batchingWireReply struct {
	types []uint32   // OID of each column
	rows  [][]string // in text format, or batchingWireNull
	tag   string     // command tag, "OK" when empty
	fail  string
}

// batchingWireDB is an in-process server that speaks the Postgres protocol. It knows no
// SQL: reply answers each statement. Like Postgres it skips the rest of a round
// trip after an error, which is what decides whether a batch was applied.
type batchingWireDB struct {
	pool  *db.Pool
	reply func(batchingWireStmt) batchingWireReply

	mu         sync.Mutex
	received   []batchingWireStmt
	failed     map[int]bool // round trips with an error
	roundTrips int
}

func newBatchingWireDB(t *testing.T, reply func(batchingWireStmt) batchingWireReply) *batchingWireDB {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	w := &batchingWireDB{reply: reply, failed: make(map[int]bool)}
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
	// has to be told what a list of UUIDs is.
	cfg, err := pgxpool.ParseConfig(
		"postgres://user:pass@" + listener.Addr().String() + "/db?sslmode=disable&default_query_exec_mode=exec")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterDefaultPgType([]uuid.UUID{}, "_uuid")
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

// statements returns the received statements that contain fragment, in order.
func (w *batchingWireDB) statements(fragment string) []batchingWireStmt {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(w.received), func(s batchingWireStmt) bool { return !strings.Contains(s.sql, fragment) })
}

// applied is statements without those of a round trip that had an error.
func (w *batchingWireDB) applied(fragment string) []batchingWireStmt {
	stmts := w.statements(fragment)
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.DeleteFunc(stmts, func(s batchingWireStmt) bool { return w.failed[s.roundTrip] })
}

func (w *batchingWireDB) record(stmt batchingWireStmt) batchingWireReply {
	w.mu.Lock()
	w.received = append(w.received, stmt)
	w.mu.Unlock()
	reply := w.reply(stmt)
	if reply.fail != "" {
		w.mu.Lock()
		w.failed[stmt.roundTrip] = true
		w.mu.Unlock()
	}
	return reply
}

func (w *batchingWireDB) nextRoundTrip() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.roundTrips++
	return w.roundTrips
}

func (w *batchingWireDB) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	session := &batchingWireSession{db: w, backend: backend, status: 'I'}
	session.finishRoundTrip()
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		session.handle(msg)
	}
}

// batchingWireSession is the state of one connection.
type batchingWireSession struct {
	db      *batchingWireDB
	backend *pgproto3.Backend
	status  byte // transaction status: I, T or E
	trip    int
	broken  bool // skip messages until the next Sync
	stmt    batchingWireStmt
	reply   batchingWireReply
}

func (s *batchingWireSession) finishRoundTrip() {
	s.backend.Send(&pgproto3.ReadyForQuery{TxStatus: s.status})
	s.broken = false
	s.trip = s.db.nextRoundTrip()
}

func (s *batchingWireSession) handle(msg pgproto3.FrontendMessage) {
	if _, isSync := msg.(*pgproto3.Sync); isSync {
		s.finishRoundTrip()
		return
	}
	if s.broken {
		return
	}
	switch m := msg.(type) {
	case *pgproto3.Query: // pgx sends statements without arguments this way
		s.reply = s.db.record(batchingWireStmt{sql: m.String, roundTrip: s.trip, inTx: s.status == 'T'})
		s.describe()
		s.execute(m.String)
		s.finishRoundTrip()
	case *pgproto3.Parse:
		s.stmt = batchingWireStmt{sql: m.Query, roundTrip: s.trip, inTx: s.status == 'T'}
		s.backend.Send(&pgproto3.ParseComplete{})
	case *pgproto3.Bind:
		for _, p := range m.Parameters {
			arg := batchingWireNull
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

func (s *batchingWireSession) describe() {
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

func (s *batchingWireSession) execute(sql string) {
	for _, row := range s.reply.rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			if value != batchingWireNull {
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
