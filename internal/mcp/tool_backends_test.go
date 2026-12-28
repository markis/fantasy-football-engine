package mcp

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/models"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// toolBackends stands in for everything the tools talk to, and records what
// reaches it: SQL statements, Sleeper REST paths and GraphQL variables. The
// database answers every statement with no rows, and GraphQL a stat query with
// three.
type toolBackends struct {
	server *Server
	mu     sync.Mutex
	sent   []string
}

func (b *toolBackends) record(request string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, request)
}

// take returns the requests since the last call.
func (b *toolBackends) take() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	sent := b.sent
	b.sent = nil
	return sent
}

// newToolBackends wires a server to the fake backends. restBody is the answer to
// every Sleeper REST request. If it is a list of rosters, a request for anything
// else gets a league with one quarterback.
func newToolBackends(t *testing.T, restBody string) *toolBackends {
	t.Helper()
	b := &toolBackends{}
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		b.record("embed " + strings.Join(req.Input, "|"))
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.5]}]}`)
	}))
	t.Cleanup(embedServer.Close)
	restServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.record("GET " + r.URL.RequestURI())
		if isRosters := strings.HasPrefix(restBody, `[{"roster_id"`); isRosters && !strings.HasSuffix(r.URL.Path, "/rosters") {
			_, _ = io.WriteString(w, oneQBLeague)
			return
		}
		_, _ = io.WriteString(w, restBody)
	}))
	t.Cleanup(restServer.Close)
	gqlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		words := strings.FieldsFunc(req.Query, func(c rune) bool { return c == ' ' || c == '(' })
		vars, err := json.Marshal(req.Variables) // sorts the keys
		if err != nil {
			t.Errorf("marshal variables: %v", err)
		}
		b.record(words[1] + " " + string(vars))
		_, _ = io.WriteString(w, `{"data":{"me":{"user_id":"7"},"rosters":[{"roster_id":4,"owner_id":"7"}],`+
			`"leagues":[],"league":{"settings":{"waiver_type":2}},"transactions":[`+pendingClaim+`],"stats":[`+
			`{"player_id":"1","stats":{"pts_ppr":18.6,"q1_rec_yd":22}},`+
			`{"player_id":"2","stats":{"pts_ppr":16.2,"q1_rec_yd":19}},`+
			`{"player_id":"3","stats":{"pts_ppr":14.9,"q1_rec_yd":11}}],`+
			`"games":[],"transaction":{"transaction_id":"t9","settings":{"waiver_bid":0}},"info":{"season":"2026","season_type":"post","week":1}}}`)
	}))
	t.Cleanup(gqlServer.Close)

	svc := query.New(newRowlessPool(t, b.record), embed.New(embedServer.URL, "test"), sleeper.New(restServer.URL))
	svc.SetSleeperGraphQL(sleeper.NewGraphQL(gqlServer.URL, "tok"))
	svc.SetLeagueFormats(map[string]models.LeagueFormat{"lg-fc": {Market: new(2), NumQbs: 2}})
	b.server = New(svc, &Config{DefaultUserID: "u2", HasSleeperToken: true})
	return b
}

// newRowlessPool returns a pool on an in-process server that speaks the Postgres
// protocol. It hands each statement to record, with the arguments filled in, and
// answers it with no rows.
func newRowlessPool(t *testing.T, record func(string)) *db.Pool {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go serveRowlessPostgres(conn, record)
		}
	}()
	pool, err := pgxpool.New(t.Context(),
		"postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}
}

func serveRowlessPostgres(conn net.Conn, record func(string)) {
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
		statement, isQuery := msg.(*pgproto3.Query)
		if !isQuery {
			return
		}
		sql := strings.Join(strings.Fields(statement.String), " ")
		if strings.HasPrefix(sql, "--") { // the pool's ping
			backend.Send(&pgproto3.EmptyQueryResponse{})
		} else {
			record(sql)
			sendNoMatch(backend, sql)
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// sendNoMatch answers a statement that finds nothing. An aggregate returns a row
// all the same.
func sendNoMatch(backend *pgproto3.Backend, sql string) {
	switch {
	case strings.Contains(sql, "SELECT count("):
		backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{DataTypeOID: pgtype.Int8OID}}})
		backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("0")}})
	case strings.Contains(sql, "SELECT max("):
		backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{DataTypeOID: pgtype.DateOID}}})
		backend.Send(&pgproto3.DataRow{Values: [][]byte{nil}})
	default:
		backend.Send(&pgproto3.RowDescription{})
	}
}

// callToolOverHTTP calls a tool with a JSON object of arguments. It returns the
// text of the result, and whether that is an error.
func callToolOverHTTP(t *testing.T, s *Server, name, args string) (string, bool) {
	t.Helper()
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	if resp["error"] != nil {
		t.Fatalf("%s %s was refused: %v", name, args, resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	content, _ := result[contentKey].([]any)
	if len(content) != 1 {
		t.Fatalf("%s: got content %v, want one item", name, result)
	}
	item, _ := content[0].(map[string]any)
	text, _ := item[textType].(string)
	return text, result[isErrorKey] == true
}
