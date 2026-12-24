package sync

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	gosync "sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/sleeper"
)

// wireStmt scripts the answer of a wireDB to every statement that contains
// match. Statements are compared with their whitespace collapsed.
type wireStmt struct {
	match string
	// params are the types of the arguments. Leave it nil for an INSERT: the
	// types then come from the columns' declarations in the migrations, so an
	// argument that Postgres could not take for its column fails here as well.
	params []uint32
	cols   []uint32
	reply  func(call wireCall) wireReply // nil answers with nothing
}

// wireReply is the answer to one execution of a statement.
type wireReply struct {
	rows     [][]any
	affected int
	fails    bool // break off after the rows, as on a statement timeout
}

// wireCall is one executed statement with its decoded arguments.
type wireCall struct {
	sql   string
	args  []any
	byCol map[string]any // for an INSERT: the argument of each column
}

// wireDB is an in-process server that speaks the Postgres protocol. It knows
// no SQL: it answers from a script and records what it was asked, so tests can
// check what the code does around its statements and which values it binds.
type wireDB struct {
	pool   *db.Pool
	stmts  []wireStmt
	schema map[string]uint32

	mu      gosync.Mutex
	log     []wireCall
	unknown []string
}

// newWireDB starts a wireDB. The first matching statement of the script wins. A
// statement without a match fails the test.
func newWireDB(t *testing.T, stmts ...wireStmt) *wireDB {
	t.Helper()
	d := &wireDB{stmts: stmts, schema: migrationColumnTypes(t)}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() {
		listener.Close()
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, sql := range d.unknown {
			t.Errorf("statement is not in the script: %s", sql)
		}
	})
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go d.serve(conn)
		}
	}()
	pool, err := pgxpool.New(t.Context(), "postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	d.pool = &db.Pool{Pool: pool}
	return d
}

// calls returns the executed statements that contain match, in order.
func (d *wireDB) calls(match string) []wireCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	var found []wireCall
	for _, call := range d.log {
		if strings.Contains(call.sql, match) {
			found = append(found, call)
		}
	}
	return found
}

func (d *wireDB) find(sql string) (wireStmt, bool) {
	for _, stmt := range d.stmts {
		if strings.Contains(sql, stmt.match) {
			return stmt, true
		}
	}
	switch sql {
	case "begin", "commit", "rollback", "-- ping": // pgxpool pings a connection that was idle for a second
		return wireStmt{}, true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unknown = append(d.unknown, sql)
	return wireStmt{}, false
}

func (d *wireDB) run(stmt *wireStmt, call wireCall) wireReply {
	d.mu.Lock()
	d.log = append(d.log, call)
	d.mu.Unlock()
	if stmt.reply == nil {
		return wireReply{}
	}
	return stmt.reply(call)
}

var errWireType = errors.New("unknown type")

// wirePrepared is a prepared statement of one connection.
type wirePrepared struct {
	sql    string
	stmt   wireStmt
	params []uint32
	names  []string // column of each argument, for an INSERT
}

// wireSession is the server side of one connection.
type wireSession struct {
	db       *wireDB
	backend  *pgproto3.Backend
	types    *pgtype.Map
	prepared map[string]wirePrepared
	bound    wirePrepared
	formats  []int16
	reply    wireReply
	txStatus byte
	skipping bool // after an error, until the next Sync
}

func (d *wireDB) serve(conn net.Conn) {
	defer conn.Close()
	s := &wireSession{
		db: d, backend: pgproto3.NewBackend(conn, conn), types: pgtype.NewMap(),
		prepared: map[string]wirePrepared{}, txStatus: 'I',
	}
	if _, err := s.backend.ReceiveStartupMessage(); err != nil {
		return
	}
	s.backend.Send(&pgproto3.AuthenticationOk{})
	s.backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	s.backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	s.ready()
	for s.backend.Flush() == nil {
		msg, err := s.backend.Receive()
		if err != nil {
			return
		}
		if _, isSync := msg.(*pgproto3.Sync); isSync {
			s.skipping = false
			s.ready()
			continue
		}
		if _, isEnd := msg.(*pgproto3.Terminate); isEnd {
			return
		}
		if !s.skipping {
			s.handle(msg)
		}
	}
}

func (s *wireSession) handle(msg pgproto3.FrontendMessage) {
	switch msg := msg.(type) {
	case *pgproto3.Query:
		s.simpleQuery(collapseSpace(msg.String))
	case *pgproto3.Parse:
		s.parse(msg)
	case *pgproto3.Describe:
		if msg.ObjectType == 'S' {
			s.backend.Send(&pgproto3.ParameterDescription{ParameterOIDs: s.prepared[msg.Name].params})
			s.describeRows(s.prepared[msg.Name].stmt.cols, nil)
		} else {
			s.describeRows(s.bound.stmt.cols, s.formats)
		}
	case *pgproto3.Bind:
		s.bind(msg)
	case *pgproto3.Execute:
		s.sendReply()
	case *pgproto3.Close:
		s.backend.Send(&pgproto3.CloseComplete{})
	}
}

// simpleQuery answers a statement without arguments that returns no rows.
func (s *wireSession) simpleQuery(sql string) {
	stmt, ok := s.db.find(sql)
	switch {
	case !ok || s.db.run(&stmt, wireCall{sql: sql}).fails:
		s.fail("57014", "scripted failure: "+sql)
		s.skipping = false // the simple protocol has no Sync
	case sql == "begin":
		s.txStatus = 'T'
		s.backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
	default:
		s.txStatus = 'I'
		s.backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(strings.ToUpper(sql))})
	}
	s.ready()
}

func (s *wireSession) parse(msg *pgproto3.Parse) {
	sql := collapseSpace(msg.Query)
	stmt, ok := s.db.find(sql)
	if !ok {
		s.fail("42601", "statement is not in the script")
		return
	}
	p := wirePrepared{sql: sql, stmt: stmt, params: stmt.params}
	if p.params == nil && strings.HasPrefix(sql, "INSERT INTO ") {
		var problem string
		if p.params, p.names, problem = insertParams(sql, s.db.schema); problem != "" {
			s.fail("42703", problem)
			return
		}
	}
	s.prepared[msg.Name] = p
	s.backend.Send(&pgproto3.ParseComplete{})
}

func (s *wireSession) bind(msg *pgproto3.Bind) {
	s.bound = s.prepared[msg.PreparedStatement]
	s.formats = slices.Clone(msg.ResultFormatCodes)
	call := wireCall{sql: s.bound.sql, byCol: map[string]any{}}
	for i, raw := range msg.Parameters {
		value, err := s.decode(s.bound.params[i], formatAt(msg.ParameterFormatCodes, i), raw)
		if err != nil {
			s.fail("22P02", err.Error())
			return
		}
		call.args = append(call.args, value)
		if s.bound.names != nil {
			call.byCol[s.bound.names[i]] = value
		}
	}
	s.reply = s.db.run(&s.bound.stmt, call)
	s.backend.Send(&pgproto3.BindComplete{})
}

func (s *wireSession) decode(oid uint32, format int16, raw []byte) (any, error) {
	if raw == nil {
		return nil, nil //nolint:nilnil // nil is the decoded NULL
	}
	typ, ok := s.types.TypeForOID(oid)
	if !ok {
		return nil, fmt.Errorf("%w %d", errWireType, oid)
	}
	return typ.Codec.DecodeValue(s.types, oid, format, slices.Clone(raw))
}

func (s *wireSession) describeRows(cols []uint32, formats []int16) {
	if len(cols) == 0 {
		s.backend.Send(&pgproto3.NoData{})
		return
	}
	fields := make([]pgproto3.FieldDescription, len(cols))
	for i, oid := range cols {
		fields[i] = pgproto3.FieldDescription{Name: []byte("c" + strconv.Itoa(i)), DataTypeOID: oid, Format: formatAt(formats, i)}
	}
	s.backend.Send(&pgproto3.RowDescription{Fields: fields})
}

func (s *wireSession) sendReply() {
	for _, row := range s.reply.rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			raw, err := s.types.Encode(s.bound.stmt.cols[i], formatAt(s.formats, i), value, []byte{})
			if err != nil {
				s.fail("XX000", err.Error())
				return
			}
			values[i] = raw
		}
		s.backend.Send(&pgproto3.DataRow{Values: values})
	}
	if s.reply.fails {
		s.fail("57014", "canceling statement due to statement timeout")
		return
	}
	verb, _, _ := strings.Cut(s.bound.sql, " ")
	if verb == "INSERT" {
		verb = "INSERT 0"
	}
	s.backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(verb + " " + strconv.Itoa(s.reply.affected))})
}

func (s *wireSession) fail(code, message string) {
	s.skipping = true
	if s.txStatus == 'T' {
		s.txStatus = 'E'
	}
	s.backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: code, Message: message})
}

func (s *wireSession) ready() {
	s.backend.Send(&pgproto3.ReadyForQuery{TxStatus: s.txStatus})
}

// formatAt resolves the protocol's shorthand: no codes means text for all, one
// code applies to all.
func formatAt(formats []int16, i int) int16 {
	switch len(formats) {
	case 0:
		return pgtype.TextFormatCode
	case 1:
		return formats[0]
	default:
		return formats[i]
	}
}

func collapseSpace(sql string) string { return strings.Join(strings.Fields(sql), " ") }

var (
	insertShape = regexp.MustCompile(`^INSERT INTO (\w+) \((.*?)\) VALUES \((.*?)\)(?: ON CONFLICT .*)?$`)
	paramValue  = regexp.MustCompile(`^(?:NULLIF\()?\$(\d+)(?:, ''\))?$`)
	nullIfComma = regexp.MustCompile(`(NULLIF\(\$\d+), ''\)`)
)

// insertParams matches the arguments of an INSERT to its columns. It returns
// the type and the column of each argument, or what is wrong.
func insertParams(sql string, schema map[string]uint32) ([]uint32, []string, string) {
	m := insertShape.FindStringSubmatch(sql)
	if m == nil {
		return nil, nil, "cannot read the statement: " + sql
	}
	columns := strings.Split(m[2], ", ")
	values := strings.Split(nullIfComma.ReplaceAllString(m[3], "$1"), ", ")
	if len(columns) != len(values) {
		return nil, nil, "INSERT has " + strconv.Itoa(len(columns)) + " columns but " + strconv.Itoa(len(values)) + " values"
	}
	types := make([]uint32, len(columns))
	names := make([]string, len(columns))
	count := 0
	for i, column := range columns {
		oid, ok := schema[m[1]+"."+column]
		if !ok {
			return nil, nil, "no column " + m[1] + "." + column
		}
		value := paramValue.FindStringSubmatch(values[i])
		if value == nil {
			continue // a constant
		}
		n, err := strconv.Atoi(value[1])
		if err != nil || n < 1 || n > len(types) {
			return nil, nil, "bad argument number " + value[1]
		}
		types[n-1], names[n-1] = oid, column
		count++
	}
	return types[:count], names[:count], ""
}

var (
	createTable = regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS (\w+) \((.*?)\n\);`)
	columnDecl  = regexp.MustCompile(`(?m)^\s+(\w+)\s+(\w+(?:\[\])?)`)
	renameCol   = regexp.MustCompile(`ALTER TABLE (\w+)\s+RENAME COLUMN (\w+)\s+TO (\w+);`)
	wireOIDs    = map[string]uint32{
		"uuid": pgtype.UUIDOID, "text": pgtype.TextOID, "text[]": pgtype.TextArrayOID,
		"int": pgtype.Int4OID, "integer": pgtype.Int4OID, "int[]": pgtype.Int4ArrayOID,
		"real": pgtype.Float4OID, "boolean": pgtype.BoolOID, "date": pgtype.DateOID,
		"timestamptz": pgtype.TimestamptzOID, "jsonb": pgtype.JSONBOID,
	}
)

// migrationColumnTypes reads the type of every table.column that the
// migrations create.
func migrationColumnTypes(t *testing.T) map[string]uint32 {
	t.Helper()
	files, err := filepath.Glob("../db/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("find migrations: %v (%d files)", err, len(files))
	}
	types := map[string]uint32{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, table := range createTable.FindAllStringSubmatch(string(raw), -1) {
			for _, column := range columnDecl.FindAllStringSubmatch(table[2], -1) {
				if oid, known := wireOIDs[strings.ToLower(column[2])]; known {
					types[table[1]+"."+column[1]] = oid
				}
			}
		}
		for _, rename := range renameCol.FindAllStringSubmatch(string(raw), -1) {
			oldKey := rename[1] + "." + rename[2]
			if oid, ok := types[oldKey]; ok {
				types[rename[1]+"."+rename[3]] = oid
				delete(types, oldKey)
			}
		}
	}
	return types
}

// wantWireError fails the test unless err comes from the database.
func wantWireError(t *testing.T, err error) {
	t.Helper()
	if _, ok := errors.AsType[*pgconn.PgError](err); !ok {
		t.Errorf("got error %v, want the database error", err)
	}
}

// wireSleeper is a Sleeper API stub that records the paths it serves.
type wireSleeper struct {
	client *sleeper.Client
	mu     gosync.Mutex
	paths  []string
}

// newWireSleeper serves routes by path, and an empty list for any other path.
func newWireSleeper(t *testing.T, routes map[string]string) *wireSleeper {
	t.Helper()
	s := &wireSleeper{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.URL.Path)
		s.mu.Unlock()
		body, ok := routes[r.URL.Path]
		if !ok {
			body = "[]"
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	s.client = sleeper.New(server.URL)
	return s
}

// requested returns the served paths that contain match, in order.
func (s *wireSleeper) requested(match string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []string
	for _, path := range s.paths {
		if strings.Contains(path, match) {
			found = append(found, path)
		}
	}
	return found
}

// swapSyncURL points one of the package's URL variables at a stub server for
// the duration of the test.
func swapSyncURL(t *testing.T, target *string, url string) {
	t.Helper()
	original := *target
	*target = url
	t.Cleanup(func() { *target = original })
}
