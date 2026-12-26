package main

import (
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
)

// daemonTestTimeout only bounds a hang; no test waits for it to pass.
const daemonTestTimeout = 20 * time.Second

// daemonReply is the answer of the fake database to one statement.
type daemonReply struct {
	types []uint32
	rows  [][]string // text format, or "NULL"
	fails bool
}

// daemonDB is an in-process server that speaks the Postgres protocol. It knows
// a database whose migrations are all applied and whose tables are empty.
type daemonDB struct {
	dsn        string
	statements chan string // every statement received, in order
	conns      sync.WaitGroup
	canceled   chan struct{} // closed by the first cancel request
	cancelOnce sync.Once
	override   func(sql string) (daemonReply, bool)
}

// newDaemonDB starts a daemonDB. override answers a statement before the
// default answers do; it may be nil.
func newDaemonDB(t *testing.T, override func(sql string) (daemonReply, bool)) *daemonDB {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	fake := &daemonDB{
		dsn: "postgres://user:pass@" + listener.Addr().String() +
			"/db?sslmode=disable&default_query_exec_mode=simple_protocol",
		statements: make(chan string, 4096),
		canceled:   make(chan struct{}),
		override:   override,
	}
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			fake.conns.Go(func() { fake.serve(conn) })
		}
	}()
	return fake
}

func (d *daemonDB) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	startup, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := startup.(*pgproto3.CancelRequest); ok {
		d.cancelOnce.Do(func() { close(d.canceled) })
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte("fake")}) // needed to cancel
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
		d.statements <- query.String
		sendDaemonReply(backend, d.reply(query.String))
	}
}

func (d *daemonDB) reply(sql string) daemonReply {
	if d.override != nil {
		if reply, ok := d.override(sql); ok {
			return reply
		}
	}
	switch {
	case strings.Contains(sql, "to_regtype('vector') IS NOT NULL"):
		return daemonReply{types: []uint32{pgtype.BoolOID}, rows: [][]string{{"t"}}}
	case strings.Contains(sql, "to_regtype"):
		return daemonReply{
			types: []uint32{pgtype.OIDOID, pgtype.OIDOID, pgtype.OIDOID, pgtype.OIDOID, pgtype.OIDOID, pgtype.OIDOID},
			rows:  [][]string{{"70001", "70002", "NULL", "NULL", "NULL", "NULL"}},
		}
	case strings.Contains(sql, "SELECT EXISTS"), strings.Contains(sql, "pg_try_advisory_lock"):
		return daemonReply{types: []uint32{pgtype.BoolOID}, rows: [][]string{{"t"}}}
	case strings.Contains(sql, "count(*) FROM schema_migrations"):
		return daemonReply{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"8"}}}
	case strings.Contains(sql, "SELECT count(*)"):
		return daemonReply{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"0"}}}
	case strings.Contains(sql, "SELECT max("):
		return daemonReply{types: []uint32{pgtype.DateOID}, rows: [][]string{{"NULL"}}}
	default:
		return daemonReply{}
	}
}

func sendDaemonReply(backend *pgproto3.Backend, reply daemonReply) {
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
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42501", Message: "permission denied"})
	} else {
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT")})
	}
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
}

// waitForStatement returns the next statement that contains part.
func (d *daemonDB) waitForStatement(t *testing.T, part string) string {
	t.Helper()
	timeout := time.After(daemonTestTimeout)
	for {
		select {
		case sql := <-d.statements:
			if strings.Contains(sql, part) {
				return sql
			}
		case <-timeout:
			t.Fatalf("the database never received a statement with %q", part)
		}
	}
}

// writeDaemonConfig stores a config file and keeps secrets of the machine that
// runs the test out of it.
func writeDaemonConfig(t *testing.T, yaml string) string {
	t.Helper()
	t.Setenv("FF_SECRETS_DIR", t.TempDir())
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("SLEEPER_USER_ID", "42")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// allowSelfSIGTERM lets a test send SIGTERM to its own process. The code under
// test restores the default handling, which would end the test binary.
func allowSelfSIGTERM(t *testing.T) {
	t.Helper()
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(caught) })
}

func sendSelfSIGTERM(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Errorf("send SIGTERM: %v", err)
	}
}

// waitForExitCode returns the exit code that a subcommand sends on done.
func waitForExitCode(t *testing.T, done <-chan int) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(daemonTestTimeout):
		t.Fatal("the command did not return")
		return -1
	}
}
