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

// writesReply is the answer of the fake database to one statement.
type writesReply struct {
	types []uint32
	rows  [][]string // text format, or "NULL"
	fails bool
}

// writesDB is an in-process server that speaks the Postgres protocol. It records
// every statement, with the arguments already in the SQL text, and answers it
// with the first reply whose key the text contains. Others return no rows.
type writesDB struct {
	pool *db.Pool

	mu         sync.Mutex
	statements []string
}

// writesRule answers the statements that contain part.
type writesRule struct {
	part  string
	reply func(sql string) writesReply
}

func newWritesDB(t *testing.T, rules ...writesRule) *writesDB {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	fake := &writesDB{}
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go fake.serve(conn, rules)
		}
	}()
	pool, err := pgxpool.New(t.Context(),
		"postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	fake.pool = &db.Pool{Pool: pool}
	return fake
}

func (d *writesDB) serve(conn net.Conn, rules []writesRule) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	startup, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := startup.(*pgproto3.StartupMessage); !ok {
		return // a cancel request: every statement here is answered anyway
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte("fake")})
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
		d.mu.Lock()
		d.statements = append(d.statements, query.String)
		d.mu.Unlock()
		var reply writesReply
		for _, rule := range rules {
			if strings.Contains(query.String, rule.part) {
				reply = rule.reply(query.String)
				break
			}
		}
		sendWritesReply(backend, reply)
	}
}

func sendWritesReply(backend *pgproto3.Backend, reply writesReply) {
	columns := make([]pgproto3.FieldDescription, len(reply.types))
	for i, oid := range reply.types {
		columns[i].DataTypeOID = oid
	}
	backend.Send(&pgproto3.RowDescription{Fields: columns})
	for _, row := range reply.rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			if value != "NULL" {
				values[i] = []byte(value)
			}
		}
		backend.Send(&pgproto3.DataRow{Values: values})
	}
	if reply.fails {
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "40001", Message: "refused by the test"})
	} else {
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT")})
	}
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
}

// received returns the statements that contain every part, in order.
func (d *writesDB) received(parts ...string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var found []string
	for _, sql := range d.statements {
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

// alwaysReply answers with fixed rows.
func alwaysReply(reply writesReply) func(string) writesReply {
	return func(string) writesReply { return reply }
}

// uuidRowsReply is a result of one uuid column.
func uuidRowsReply(ids ...string) writesReply {
	reply := writesReply{types: []uint32{pgtype.UUIDOID}}
	for _, id := range ids {
		reply.rows = append(reply.rows, []string{id})
	}
	return reply
}
