package pipeline

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/llm"
)

// scriptedAnswer is what the scripted database replies to one statement. A nil
// value in a row is NULL.
type scriptedAnswer struct {
	oids  []uint32
	rows  [][]any
	fails bool
}

// scriptedRule answers the statements that contain match. The first matching
// rule wins.
type scriptedRule struct {
	match  string
	answer func(sql string) scriptedAnswer
}

// onSQL answers every statement that contains match in the same way.
func onSQL(match string, answer scriptedAnswer) scriptedRule {
	return scriptedRule{match: match, answer: func(string) scriptedAnswer { return answer }}
}

var (
	scriptedOK     = scriptedAnswer{}
	scriptedFailed = scriptedAnswer{fails: true}
)

// scriptedDB is an in-process server that speaks the Postgres protocol. It does
// not know any SQL: it returns the scripted rows and records the statements,
// with the arguments in them and runs of whitespace reduced to one space. Tests
// use it for the decisions that the Go code takes, not for what the SQL does.
type scriptedDB struct {
	t     *testing.T
	rules []scriptedRule

	mu         sync.Mutex
	statements []string
}

// newScriptedDB returns a pool on a scripted database. A statement that no rule
// matches fails the test.
func newScriptedDB(t *testing.T, rules ...scriptedRule) (*db.Pool, *scriptedDB) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &scriptedDB{t: t, rules: rules}
	var connections sync.WaitGroup
	connections.Go(func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			connections.Go(func() { server.serve(conn) })
		}
	})
	pool, err := pgxpool.New(t.Context(),
		"postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		listener.Close()
		connections.Wait()
	})
	return &db.Pool{Pool: pool}, server
}

func (s *scriptedDB) serve(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	// pgx insists on these two settings before it uses the simple protocol.
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	txStatus := byte('I')
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		query, isQuery := msg.(*pgproto3.Query)
		if !isQuery {
			return
		}
		for _, sql := range splitStatements(query.String) {
			var ok bool
			if txStatus, ok = s.execute(backend, sql, txStatus); !ok {
				break
			}
		}
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
	}
}

// execute answers one statement and returns the new transaction status.
func (s *scriptedDB) execute(backend *pgproto3.Backend, sql string, txStatus byte) (byte, bool) {
	sql = strings.Join(strings.Fields(sql), " ")
	answer := s.record(sql)
	if answer.oids != nil {
		fields := make([]pgproto3.FieldDescription, len(answer.oids))
		for i, oid := range answer.oids {
			fields[i].DataTypeOID = oid
		}
		backend.Send(&pgproto3.RowDescription{Fields: fields})
	}
	for _, row := range answer.rows {
		values := make([][]byte, len(row))
		for i, value := range row {
			if value != nil {
				values[i] = fmt.Append(nil, value)
			}
		}
		backend.Send(&pgproto3.DataRow{Values: values})
	}
	if answer.fails {
		backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "57014", Message: "scripted failure"})
		if txStatus == 'T' {
			txStatus = 'E'
		}
		return txStatus, false
	}
	switch sql {
	case "begin":
		txStatus = 'T'
	case "commit", "rollback":
		txStatus = 'I'
	}
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(strings.ToUpper(strings.Fields(sql + " empty")[0]))})
	return txStatus, true
}

func (s *scriptedDB) record(sql string) scriptedAnswer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sql == "-- ping" { // pgxpool checks a connection that was idle for a second
		return scriptedOK
	}
	s.statements = append(s.statements, sql)
	for _, rule := range s.rules {
		if strings.Contains(sql, rule.match) {
			return rule.answer(sql)
		}
	}
	if sql == "begin" || sql == "commit" || sql == "rollback" {
		return scriptedOK
	}
	s.t.Errorf("unexpected statement: %s", sql)
	return scriptedFailed
}

// find returns the statements, in order, that contain all parts.
func (s *scriptedDB) find(parts ...string) []string {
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

// wantCount fails the test unless exactly want statements contain all parts.
func (s *scriptedDB) wantCount(t *testing.T, want int, parts ...string) {
	t.Helper()
	if got := s.find(parts...); len(got) != want {
		t.Errorf("got %d statements with %q, want %d: %q", len(got), parts, want, got)
	}
}

// splitStatements splits a message at the semicolons outside of quotes, because
// pgx sends a batch as one message.
func splitStatements(message string) []string {
	var statements []string
	start, quoted := 0, false
	for i := range len(message) {
		switch {
		case message[i] == '\'':
			quoted = !quoted
		case message[i] == ';' && !quoted:
			statements = append(statements, message[start:i])
			start = i + 1
		}
	}
	return append(statements, message[start:])
}

// scriptedID returns a fixed id for the n-th test row.
func scriptedID(n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", n))
}

// scriptedIDs is the answer to a query for the ids of the given test rows.
func scriptedIDs(ns ...int) scriptedAnswer {
	answer := scriptedAnswer{oids: []uint32{pgtype.UUIDOID}}
	for _, n := range ns {
		answer.rows = append(answer.rows, []any{scriptedID(n)})
	}
	return answer
}

// scriptedTexts is one row of text columns.
func scriptedTexts(values ...any) scriptedAnswer {
	oids := make([]uint32, len(values))
	for i := range oids {
		oids[i] = pgtype.TextOID
	}
	return scriptedAnswer{oids: oids, rows: [][]any{values}}
}

// scriptedLLM is a chat server that answers a prompt with reply. An empty reply
// is an outage.
type scriptedLLM struct {
	mu      sync.Mutex
	prompts []string
}

func newScriptedLLM(t *testing.T, reply func(prompt string) string) (*llm.Client, *scriptedLLM) {
	t.Helper()
	script := &scriptedLLM{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode chat request: %v", err)
		}
		var prompt strings.Builder
		for _, message := range request.Messages {
			prompt.WriteString(message.Content + "\n")
		}
		script.mu.Lock()
		script.prompts = append(script.prompts, prompt.String())
		script.mu.Unlock()
		content := reply(prompt.String())
		if content == "" {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
			return
		}
		response := map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode chat response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return llm.New(llm.ProviderAgentgateway, server.URL, "test-model", "", time.Minute), script
}

func (s *scriptedLLM) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.prompts...)
}

// newScriptedEmbedder returns a client for a server that answers count(inputs)
// vectors, the i-th of which is [i+1, 0.5]. A negative count is an outage.
func newScriptedEmbedder(t *testing.T, count func(inputs int) int) *embed.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode embed request: %v", err)
		}
		vectors := count(len(request.Input))
		if vectors < 0 {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
			return
		}
		data := make([]map[string]any, vectors)
		for i := range data {
			data[i] = map[string]any{"embedding": []float32{float32(i + 1), 0.5}}
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"data": data}); err != nil {
			t.Errorf("encode embed response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return embed.New(server.URL, "test-embedder")
}

// stubSiteTransport sends the requests for every host to one local server, which
// sees the original host. Tests can use ordinary article URLs with it.
type stubSiteTransport struct{ target *url.URL }

func (s stubSiteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	local := req.Clone(req.Context())
	local.Host = req.URL.Host
	local.URL.Scheme, local.URL.Host = s.target.Scheme, s.target.Host
	return http.DefaultTransport.RoundTrip(local)
}

func newStubSiteClient(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	return &http.Client{Transport: stubSiteTransport{target: target}}
}
