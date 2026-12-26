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
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// dispatchBackends records what the MCP tools ask of the services behind them:
// the Sleeper REST and GraphQL APIs and Postgres.
type dispatchBackends struct {
	server *Server
	pool   *db.Pool

	mu         sync.Mutex
	restURIs   []string
	variables  []string // of each GraphQL request, as JSON with sorted keys
	statements []string // SQL with its arguments, without quotes and line breaks
}

func newDispatchBackends(t *testing.T) *dispatchBackends {
	t.Helper()
	b := &dispatchBackends{}
	b.pool = b.startPostgres(t)
	rest := httptest.NewServer(http.HandlerFunc(b.serveREST))
	t.Cleanup(rest.Close)
	graphQL := httptest.NewServer(http.HandlerFunc(b.serveGraphQL))
	t.Cleanup(graphQL.Close)
	embeddings := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"embedding":[0.25,0.5]}]}`)
	}))
	t.Cleanup(embeddings.Close)

	service := query.New(b.pool, embed.New(embeddings.URL, "test"), sleeper.New(rest.URL))
	service.SetSleeperGraphQL(sleeper.NewGraphQL(graphQL.URL, "token"))
	b.server = New(":0", service)
	return b
}

func (b *dispatchBackends) serveREST(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	b.restURIs = append(b.restURIs, r.URL.RequestURI())
	b.mu.Unlock()
	switch r.URL.Path {
	case "/state/nfl":
		_, _ = io.WriteString(w, `{"week":5,"season":"2026","season_type":"regular"}`)
	case "/league/L1/rosters":
		_, _ = io.WriteString(w, `[{"roster_id":4,"owner_id":"7","players":["4046"]}]`)
	case "/league/L1":
		_, _ = io.WriteString(w, oneQBLeague)
	case "/league/SF":
		_, _ = io.WriteString(w, `{"roster_positions":["QB","SUPER_FLEX"]}`)
	case "/user/someone":
		_, _ = io.WriteString(w, `{}`)
	default:
		_, _ = io.WriteString(w, `[]`)
	}
}

func (b *dispatchBackends) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	variables, err := json.Marshal(request.Variables)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	b.mu.Lock()
	b.variables = append(b.variables, string(variables))
	b.mu.Unlock()
	for name, data := range map[string]string{
		"query SportInfo":          `{"info":{"season":"2026","season_type":"regular","week":5}}`,
		"query Me ":                `{"me":{"user_id":"7"}}`,
		"query RosterOwners":       `{"rosters":[{"roster_id":3,"owner_id":"6"},{"roster_id":4,"owner_id":"7"}]}`,
		"query MyLeagues":          `{"leagues":[{"league_id":"L1"}]}`,
		"query LeagueTransactions": `{"transactions":[]}`,
		"Stats(":                   `{"stats":[{"player_id":"1"},{"player_id":"2"},{"player_id":"3"}]}`,
		"query Scores":             `{"games":[]}`,
		"mutation":                 `{"transaction":{"transaction_id":"T9"}}`,
	} {
		if strings.Contains(request.Query, name) {
			_, _ = io.WriteString(w, `{"data":`+data+`}`)
			return
		}
	}
	http.Error(w, "unknown document", http.StatusBadRequest)
}

// startPostgres starts a server that speaks the Postgres protocol and answers
// every statement with an empty result.
func (b *dispatchBackends) startPostgres(t *testing.T) *db.Pool {
	t.Helper()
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
			go b.servePostgres(conn)
		}
	}()
	pool, err := pgxpool.New(t.Context(),
		"postgres://user:pass@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}
}

func (b *dispatchBackends) servePostgres(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for backend.Flush() == nil {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		statement, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		sql := strings.Join(strings.Fields(strings.ReplaceAll(statement.String, "'", "")), " ")
		b.mu.Lock()
		b.statements = append(b.statements, sql)
		b.mu.Unlock()
		// A count always returns a row; every other statement finds nothing.
		if strings.Contains(statement.String, "SELECT count(*)") {
			backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{DataTypeOID: pgtype.Int8OID}}})
			backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("0")}})
		} else {
			backend.Send(&pgproto3.RowDescription{})
		}
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT")})
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// callTool calls a tool over the server's HTTP routes. It returns the text of
// the result and whether the tool reported an error.
func (b *dispatchBackends) callTool(t *testing.T, name, arguments string) (string, bool) {
	t.Helper()
	b.mu.Lock()
	b.restURIs, b.variables, b.statements = nil, nil, nil
	b.mu.Unlock()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + arguments + `}}`
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	b.server.newHTTPServer().Handler.ServeHTTP(recorder, request)

	var response struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || len(response.Result.Content) != 1 {
		t.Fatalf("%s: unexpected response %s", name, recorder.Body)
	}
	return response.Result.Content[0].Text, response.Result.IsError
}
