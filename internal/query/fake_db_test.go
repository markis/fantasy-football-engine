package query

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/sleeper"
)

// fakeResult is the answer of the fake database to one statement.
type fakeResult struct {
	types []uint32   // OID of each column
	rows  [][]string // values in text format, or "NULL"
	fails bool       // break off after the rows, as on a statement timeout
}

// noValuesDate is the day of the values of a source without any. An aggregate has
// a row even when nothing matches.
var noValuesDate = fakeResult{types: []uint32{pgtype.DateOID}, rows: [][]string{{"NULL"}}}

// asksValuesDate reports whether a statement is valuesDateSQL.
func asksValuesDate(sql string) bool {
	return strings.Contains(sql, "SELECT max(COALESCE(data_date")
}

// newFakePool returns a pool on an in-process server that speaks the Postgres
// protocol. It answers a statement with reply, which gets the SQL text with the
// arguments already in it.
func newFakePool(t *testing.T, reply func(sql string) fakeResult) *db.Pool {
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
			go serveFakePostgres(conn, reply)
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

func serveFakePostgres(conn net.Conn, reply func(sql string) fakeResult) {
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
		result := reply(query.String)
		columns := make([]pgproto3.FieldDescription, len(result.types))
		for i, oid := range result.types {
			columns[i].DataTypeOID = oid
		}
		backend.Send(&pgproto3.RowDescription{Fields: columns})
		for _, row := range result.rows {
			values := make([][]byte, len(row))
			for i, value := range row {
				if value != "NULL" {
					values[i] = []byte(value)
				}
			}
			backend.Send(&pgproto3.DataRow{Values: values})
		}
		if result.fails {
			backend.Send(&pgproto3.ErrorResponse{
				Severity: "ERROR", Code: "57014", Message: "canceling statement due to statement timeout",
			})
		} else {
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT")})
		}
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// newStubServer answers every request with body.
func newStubServer(t *testing.T, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// newFakeService returns a service on a fake database, embedder and Sleeper API.
func newFakeService(t *testing.T, reply func(sql string) fakeResult) *Service {
	t.Helper()
	return New(newFakePool(t, func(sql string) fakeResult {
		// A count always has a row, even when nothing matches.
		if strings.Contains(sql, "SELECT count(*)") {
			return fakeResult{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"0"}}}
		}
		if asksValuesDate(sql) {
			return noValuesDate
		}
		return reply(sql)
	}),
		embed.New(newStubServer(t, `{"data":[{"embedding":[0.1,0.2]}]}`), "test"),
		sleeper.New(newStubServer(t, `[{"roster_id":1,"owner_id":"me","players":["4046"]}]`)))
}

// listQueries are the calls that return the rows of one statement as a list,
// most of them up to limit.
func listQueries(ctx context.Context, svc *Service, limit int) map[string]func() (any, error) {
	return map[string]func() (any, error){
		"SearchNews":           func() (any, error) { return svc.SearchNews(ctx, "q", limit, nil, false) },
		"GetStories":           func() (any, error) { return svc.GetStories(ctx, 24, limit) },
		"SearchFacts":          func() (any, error) { return svc.SearchFacts(ctx, "q", limit, nil, nil) },
		"GetRecentNews":        func() (any, error) { return svc.GetRecentNews(ctx, limit, false) },
		"SearchPlayers":        func() (any, error) { return svc.SearchPlayers(ctx, "allen", nil, limit) },
		"PlayerTradeValue":     func() (any, error) { return svc.PlayerTradeValue(ctx, "4046", limit) },
		"fetchManagerLeagues":  func() (any, error) { return svc.fetchManagerLeagues(ctx, "1") },
		"fetchMostHeldPlayers": func() (any, error) { return svc.fetchMostHeldPlayers(ctx, "1") },
	}
}

// pageQueries are the calls that return one page of a list in an envelope.
func pageQueries(ctx context.Context, svc *Service, limit int) map[string]func() (any, error) {
	return map[string]func() (any, error){
		"GetRankings":   func() (any, error) { return svc.GetRankings(ctx, nil, limit, 0, srcDynastyDaddy, 14, false) },
		"GetFreeAgents": func() (any, error) { return svc.GetFreeAgents(ctx, "1", nil, limit, 0, new(false)) },
	}
}

// A page of a list reports the same limit cap as a plain list.
func TestPageQueriesCapTheLimit(t *testing.T) {
	statements := make(chan string, 10)
	svc := newFakeService(t, func(sql string) fakeResult {
		statements <- strings.Join(strings.Fields(sql), " ")
		return fakeResult{}
	})
	for name, call := range pageQueries(t.Context(), svc, 1_000_000) {
		t.Run(name, func(t *testing.T) {
			if _, err := call(); err != nil {
				t.Fatal(err)
			}
			for len(statements) > 0 {
				sql := <-statements
				if strings.Contains(sql, "SELECT count(*)") {
					continue
				}
				if !strings.Contains(sql, "LIMIT '500' OFFSET '0'") {
					t.Errorf("the page is not capped at 500: %s", sql)
				}
			}
		})
	}
}

// A page without matches reports an empty items list, not null.
func TestPageQueriesWithoutRowsReturnEmptyItems(t *testing.T) {
	svc := newFakeService(t, func(string) fakeResult { return fakeResult{} })
	calls := pageQueries(t.Context(), svc, 5)
	for name, want := range map[string]string{
		"GetRankings": `{"has_more":false,"items":[],"limit":5,"offset":0,"sort":"trade_value desc","total":0}`,
		"GetFreeAgents": `{"format":"1QB","has_more":false,"items":[],"limit":5,"offset":0,"sort":"trade_value desc",` +
			`"source":"Dynasty Daddy","total":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := calls[name]()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(got)
			if err != nil || string(raw) != want {
				t.Errorf("got %s (%v), want %s", raw, err, want)
			}
		})
	}
}

// A statement that fails midway must surface as an error. An empty or cut-off
// list would read as "nothing found". pgx reports it through rows.Err() only.
func TestQueriesReportFailedStatements(t *testing.T) {
	ctx := t.Context()
	svc := newFakeService(t, func(string) fakeResult { return fakeResult{fails: true} })
	calls := listQueries(ctx, svc, 5)
	calls["GetPlayer"] = func() (any, error) { return svc.GetPlayer(ctx, "4046") }
	calls["EvaluateTrade"] = func() (any, error) { return svc.EvaluateTrade(ctx, []string{"a"}, []string{"b"}, "", new(false)) }
	calls["EvaluateRoster"] = func() (any, error) { return svc.EvaluateRoster(ctx, "1", "me", new(false)) }
	calls["LeaguemateOverlap"] = func() (any, error) { return svc.LeaguemateOverlap(ctx, "4046", false, 0) }
	calls["ManagerProfile"] = func() (any, error) { return svc.ManagerProfile(ctx, "someone") }
	calls["fetchTradeAssets"] = func() (any, error) { return svc.fetchTradeAssets(ctx, []string{"1"}) }
	calls["fetchLeagueManagers"] = func() (any, error) { return svc.fetchLeagueManagers(ctx, []string{"1"}) }
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			got, err := call()
			if _, isPgErr := errors.AsType[*pgconn.PgError](err); !isPgErr {
				t.Fatalf("got %v with error %v, want the database error", got, err)
			}
		})
	}
}

// A tool call must not be able to load whole tables into memory.
func TestQueriesCapTheLimit(t *testing.T) {
	statements := make(chan string, 10)
	svc := newFakeService(t, func(sql string) fakeResult {
		statements <- strings.Join(strings.Fields(sql), " ")
		return fakeResult{}
	})
	for name, call := range listQueries(t.Context(), svc, 1_000_000) {
		if strings.HasPrefix(name, "fetch") {
			continue // these take no limit
		}
		t.Run(name, func(t *testing.T) {
			if _, err := call(); err != nil {
				t.Fatal(err)
			}
			for len(statements) > 0 {
				if sql := <-statements; !strings.HasSuffix(sql, "LIMIT '500'") && !strings.Contains(sql, "LIMIT '500' ") {
					t.Errorf("the limit is not capped at 500: %s", sql)
				}
			}
		})
	}
}

// A list without matches is [] in JSON: null reads as "unknown".
func TestQueriesWithoutRowsReturnEmptyLists(t *testing.T) {
	svc := newFakeService(t, func(string) fakeResult { return fakeResult{} })
	for name, call := range listQueries(t.Context(), svc, 5) {
		t.Run(name, func(t *testing.T) {
			got, err := call()
			if err != nil {
				t.Fatal(err)
			}
			if raw, err := json.Marshal(got); err != nil || string(raw) != "[]" {
				t.Errorf("got %s (%v), want []", raw, err)
			}
		})
	}
}

// Sleeper leaves team_abbr empty for many players: every tool falls back to team.
func TestQueriesFallBackToTeam(t *testing.T) {
	ctx := t.Context()
	var statements []string
	svc := newFakeService(t, func(sql string) fakeResult {
		statements = append(statements, sql)
		return fakeResult{}
	})
	for name, call := range map[string]func() (any, error){
		"GetPlayer":        func() (any, error) { return svc.GetPlayer(ctx, "4046") },
		"EvaluateRoster":   func() (any, error) { return svc.EvaluateRoster(ctx, "1", "me", new(false)) },
		"fetchTradeAssets": func() (any, error) { return svc.fetchTradeAssets(ctx, []string{"1"}) },
	} {
		statements = nil
		_, _ = call()
		if len(statements) != 1 || !strings.Contains(statements[0], "COALESCE(NULLIF(p.team_abbr, ''), p.team, '')") {
			t.Errorf("%s does not fall back to team: %q", name, statements)
		}
	}
}

func TestEvaluateTradeVerdict(t *testing.T) {
	values := map[string]string{
		"{joshallen,": "7000", "{rookieback,": "3600", "{thirdback,": "3500", "{unranked,": "NULL", "{ajbrown,": "5600",
	}
	svc := newFakeService(t, func(sql string) fakeResult {
		for name, value := range values {
			if strings.Contains(sql, name) {
				row := svcPlayerMatch(0, "1", name, "WR", "PHI", 25, 3)
				for i := range row {
					row[i] = strings.ReplaceAll(row[i], svcWireNull, "NULL")
				}
				row[len(row)-1] = value
				return fakeResult{types: playerMatchTypes, rows: [][]string{row}}
			}
		}
		return fakeResult{}
	})
	const incomplete = "incomplete: an item has no trade value"
	for _, tt := range []struct{ give, get, want string }{
		{"Josh Allen", "Rookie Back", "you're overpaying"},
		{"Rookie Back", "Josh Allen", "good deal for you"},
		{"Rookie Back", "Third Back", "fair"},
		// The stored name is "A.J. Brown", with "ajbrown" to search by.
		{"AJ Brown", "Rookie Back", "you're overpaying"},
		// The feeds price the next drafts only. Counted as 0, a later pick makes any player a good deal.
		{"2031 1st", "Rookie Back", incomplete},
		{"Rookie Back", "2031 1st", incomplete},
		{"Unranked", "Rookie Back", incomplete},
	} {
		got, err := svc.EvaluateTrade(t.Context(), []string{tt.give}, []string{tt.get}, "", new(false))
		if err != nil {
			t.Fatalf("%s for %s: %v", tt.give, tt.get, err)
		}
		if got["recommendation"] != tt.want {
			t.Errorf("%s for %s: got %v, want %q", tt.give, tt.get, got, tt.want)
		}
	}
}

// An all-zero embedding has the distance NaN. One such row must neither break
// the answer, as JSON has no NaN, nor take the place of a real result.
func TestSemanticSearchSkipsZeroEmbeddings(t *testing.T) {
	var statement string
	svc := newFakeService(t, func(sql string) fakeResult {
		statement = sql
		const id, at = "0b0e9c3c-7f3f-4c57-9d52-6f3f3a2f1a10", "2026-12-23 12:00:00+00"
		return fakeResult{
			types: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.Float8OID, pgtype.Float8OID},
			rows:  [][]string{{id, "good", "high", at, "0.9", "1"}, {id, "zero embedding", "high", at, "NaN", "1"}},
		}
	})
	facts, err := svc.SearchFacts(t.Context(), "q", 5, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(facts); err != nil || len(facts) != 1 || facts[0]["fact_text"] != "good" {
		t.Errorf("got %v (%v), want only the fact with an embedding", facts, err)
	}

	_, _ = svc.SearchNews(t.Context(), "q", 5, nil, false)
	filter, limit := strings.Index(statement, "WHERE similarity <> 'NaN'"), strings.LastIndex(statement, "LIMIT")
	if filter < 0 || limit < filter {
		t.Errorf("zero embeddings must be left out before LIMIT:\n%s", statement)
	}

	// Without an embedding of the question there is no answer: not even "nothing found".
	svc.embed = embed.New(newStubServer(t, `{"data":[{"embedding":[0,0]}]}`), "test")
	if got, err := svc.SearchNews(t.Context(), "q", 5, nil, false); !errors.Is(err, errEmptyEmbedding) {
		t.Errorf("SearchNews: got %v with error %v, want errEmptyEmbedding", got, err)
	}
	if got, err := svc.SearchFacts(t.Context(), "q", 5, nil, nil); !errors.Is(err, errEmptyEmbedding) {
		t.Errorf("SearchFacts: got %v with error %v, want errEmptyEmbedding", got, err)
	}
}

func TestManagerProfileAcceptsAtSign(t *testing.T) {
	var statement string
	svc := newFakeService(t, func(sql string) fakeResult {
		statement = sql
		return fakeResult{}
	})
	if _, err := svc.ManagerProfile(t.Context(), " @bob_smith"); !errors.Is(err, errLeaguemateNotFound) {
		t.Fatalf("got %v, want errLeaguemateNotFound", err)
	}
	if !strings.Contains(statement, "'bob_smith'") {
		t.Errorf("the name must be looked up without the @:\n%s", statement)
	}
}
