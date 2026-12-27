package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/embed"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// dispatchLog collects what the tools send to the services behind them.
type dispatchLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *dispatchLog) add(entry string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

// take returns everything collected since the last call.
func (l *dispatchLog) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	all := strings.Join(l.entries, "\n")
	l.entries = nil
	return all
}

// newDispatchHTTP starts a server that logs each request's URI and body and
// answers with reply.
func newDispatchHTTP(t *testing.T, log *dispatchLog, reply func(uri, body string) string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		log.add(r.URL.RequestURI() + " " + string(body))
		_, _ = io.WriteString(w, reply(r.URL.RequestURI(), string(body)))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// newDispatchDB returns a pool on an in-process server that speaks the Postgres
// protocol. It logs every statement with its arguments filled in and finds no
// rows. What the SQL means is for tests on a real database.
func newDispatchDB(t *testing.T, log *dispatchLog) *db.Pool {
	t.Helper()
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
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
			go serveDispatchDB(conn, log)
		}
	}()
	pool, err := pgxpool.New(t.Context(),
		"postgres://u:p@"+listener.Addr().String()+"/db?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}
}

func serveDispatchDB(conn net.Conn, log *dispatchLog) {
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
		statement, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		log.add(statement.String)
		sendNoMatch(backend, statement.String)
		backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// callDispatchTool calls a tool and returns its answer: the text of the result,
// or of the tool error.
func callDispatchTool(t *testing.T, s *Server, name, args string) (string, bool) {
	t.Helper()
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("%s: got an RPC error: %v", name, resp["error"])
	}
	content, _ := result[contentKey].([]any)
	if len(content) != 1 {
		t.Fatalf("%s: content = %v", name, content)
	}
	first, _ := content[0].(map[string]any)
	text, _ := first[textType].(string)
	return text, result[isErrorKey] == true
}

// Each passthrough tool must ask Sleeper for its own resource with the caller's
// ids, and hand the answer back.
func TestSleeperRESTToolsRequestTheirResource(t *testing.T) {
	for _, tt := range []struct{ tool, args, wantURI, reply, wantInResult string }{
		{"get_user_info", `{"username_or_user_id":"alice"}`, "/user/alice", `{"user_id":"42"}`, `"42"`},
		{"get_user_leagues", `{"user_id":"42","season":"2024"}`, "/user/42/leagues/nfl/2024", `[{"league_id":"77"}]`, `"77"`},
		{"get_league_info", `{"league_id":"77"}`, "/league/77", `{"league_id":"77"}`, `"77"`},
		{"get_league_rosters", `{"league_id":"77"}`, "/league/77/rosters", `[{"owner_id":"42"}]`, `"42"`},
		{"get_league_users", `{"league_id":"77"}`, "/league/77/users", `[{"user_id":"42"}]`, `"42"`},
		{"get_league_matchups", `{"league_id":"77","week":6}`, "/league/77/matchups/6", `[{"matchup_id":31}]`, `31`},
		{"get_league_transactions", `{"league_id":"77","week":6}`, "/league/77/transactions/6", `[{"transaction_id":"98"}]`, `"98"`},
		{"get_league_drafts", `{"league_id":"77"}`, "/league/77/drafts", `[{"draft_id":"55"}]`, `"55"`},
		{"get_league_traded_picks", `{"league_id":"77"}`, "/league/77/traded_picks", `[{"season":"2027"}]`, `2027`},
		{
			"get_trending_players", `{"trend_type":"drop","limit":9}`,
			"/players/nfl/trending/drop?lookback_hours=24&limit=200", `[{"player_id":"4046"}]`, `"4046"`,
		},
		{"get_nfl_state", `{}`, "/state/nfl", `{"week":13,"season":"2026"}`, `13`},
	} {
		t.Run(tt.tool, func(t *testing.T) {
			log := &dispatchLog{}
			url := newDispatchHTTP(t, log, func(string, string) string { return tt.reply })
			players := newRowlessPool(t, func(string) {}) // names the trending players
			s := New(":0", query.New(players, nil, sleeper.New(url)), &Config{})
			text, failed := callDispatchTool(t, s, tt.tool, tt.args)
			if failed || !strings.Contains(text, tt.wantInResult) {
				t.Errorf("result %q does not hold %s", text, tt.wantInResult)
			}
			if got := strings.TrimSpace(log.take()); got != tt.wantURI {
				t.Errorf("requested %q, want %q", got, tt.wantURI)
			}
		})
	}
}

// An argument that is dropped or mixed up on the way to Sleeper gives a
// plausible answer to another question.
func TestSleeperGraphQLToolsPassTheirArguments(t *testing.T) {
	const statArgs = `"season":"2024","season_type":"post","sport":"nba","category":"proj"`
	statVars := func(extra map[string]any) map[string]any {
		vars := map[string]any{"week": 5.0, "season": "2024", "season_type": "post", "sport": "nba", "category": "proj"}
		for key, value := range extra {
			if value == nil {
				delete(vars, key)
				continue
			}
			vars[key] = value
		}
		return vars
	}
	ranked := map[string]any{"order_by": "rec_yd", "positions": []any{"WR", "TE"}}
	const rankedArgs = `,"order_by":"rec_yd","positions":["WR","TE"],"limit":1`
	seasonVars := statVars(ranked)
	delete(seasonVars, "week")

	for _, tt := range []struct {
		tool, args string
		want       map[string]any
		rows       int
	}{
		{"sleeper_player_stats", `{"player_id":"4046","week":5,` + statArgs + `}`, statVars(map[string]any{"player_id": "4046"}), 2},
		{"sleeper_season_stats", `{` + statArgs + rankedArgs + `}`, seasonVars, 1},
		{"sleeper_weekly_stats", `{"week":5,` + statArgs + rankedArgs + `}`, statVars(ranked), 1},
		{
			"sleeper_scores", `{"week":5,"season":"2024","season_type":"post","sport":"nba","game_id":"g9"}`,
			statVars(map[string]any{"category": nil, "game_id": "g9"}), 2,
		},
		{
			"sleeper_league_transactions",
			`{"league_id":"77","week":5,"status":"complete","type":"trade","roster_id":3,"limit":9}`,
			map[string]any{"league_id": "77", "leg": 5.0, "status": "complete", "type": "trade", "roster_id": 3.0, "limit": 9.0},
			2,
		},
		{"sleeper_my_leagues", `{}`, nil, 2},
	} {
		t.Run(tt.tool, func(t *testing.T) {
			log := &dispatchLog{}
			url := newDispatchHTTP(t, log, func(string, string) string {
				return `{"data":{"stats":[{},{}],"games":[{},{}],"transactions":[{},{}],"leagues":[{},{}]}}`
			})
			svc := query.New(nil, nil, nil)
			svc.SetSleeperGraphQL(sleeper.NewGraphQL(url, "tok"))
			text, failed := callDispatchTool(t, New(":0", svc, &Config{HasSleeperToken: true}), tt.tool, tt.args)
			if failed {
				t.Fatalf("tool error: %s", text)
			}
			var rows []any
			if err := json.Unmarshal([]byte(text), &rows); err != nil || len(rows) != tt.rows {
				t.Errorf("got %d rows (%v), want %d: %s", len(rows), err, tt.rows, text)
			}
			_, body, _ := strings.Cut(log.take(), " ")
			var sent struct {
				Variables map[string]any `json:"variables"`
			}
			if err := json.Unmarshal([]byte(body), &sent); err != nil {
				t.Fatalf("request %q: %v", body, err)
			}
			if len(sent.Variables) != len(tt.want) {
				t.Errorf("variables = %v, want %v", sent.Variables, tt.want)
			}
			for key, want := range tt.want {
				if got := sent.Variables[key]; !sameDispatchJSON(t, got, want) {
					t.Errorf("%s = %v, want %v", key, got, want)
				}
			}
		})
	}
}

func sameDispatchJSON(t *testing.T, a, b any) bool {
	t.Helper()
	rawA, errA := json.Marshal(a)
	rawB, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		t.Fatalf("marshal: %v, %v", errA, errB)
	}
	return bytes.Equal(rawA, rawB)
}

// newDispatchServer returns a server whose database, embedder and Sleeper API
// all write to the returned log.
func newDispatchServer(t *testing.T) (*Server, *dispatchLog) {
	t.Helper()
	log := &dispatchLog{}
	url := newDispatchHTTP(t, log, func(uri, _ string) string {
		if strings.HasSuffix(uri, "/rosters") {
			return `[{"roster_id":1,"owner_id":"100"},{"roster_id":2,"owner_id":"42"}]`
		}
		if strings.HasPrefix(uri, "/league/") {
			return oneQBLeague
		}
		return `{"data":[{"embedding":[0.1,0.2]}]}`
	})
	service := query.New(newDispatchDB(t, log), embed.New(url, "test"), sleeper.New(url))
	return New(":0", service, &Config{DefaultUserID: "100"}), log
}

// The arguments of the database-backed tools have to reach the statements they
// run. The values are unusual enough not to occur in the SQL itself.
func TestDatabaseToolsPassTheirArguments(t *testing.T) {
	s, log := newDispatchServer(t)
	for _, tt := range []struct {
		tool, args string
		want       []string
	}{
		{"search_news", `{"query":"hamstring","limit":37,"days":53}`, []string{"hamstring", "37", daysAgo(53)}},
		{"search_facts", `{"query":"hamstring","limit":37}`, []string{"hamstring", "37"}},
		{"get_stories", `{"hours":53,"limit":37}`, []string{"53", "37"}},
		{"get_recent_news", `{"limit":37}`, []string{"37"}},
		{"get_study_material", `{"hours":53}`, []string{"53"}},
		{"search_players", `{"query":"mahomes","position":"QB","limit":37}`, []string{"mahomes", "'QB'", "37"}},
		{"get_player", `{"player_id":"4046"}`, []string{"'{4046}'"}},
		{"get_rankings", `{"source":"KeepTradeCut","position":"QB","limit":37}`, []string{"'KeepTradeCut'", "'QB'", "37"}},
		{"get_free_agents", `{"league_id":"7755","position":"QB"}`, []string{"/league/7755/rosters", "'QB'"}},
		{"evaluate_trade", `{"give":["Josh Allen"],"get":["Rookie Back"]}`, []string{"{joshallen,", "{rookieback,"}},
		{"leaguemate_overlap", `{"player_id":"4046"}`, []string{"'4046'"}},
		{"manager_profile", `{"username":"someone"}`, []string{"'someone'"}},
		{"player_trade_value", `{"player_id":"4046","limit":37}`, []string{"'4046'", "37"}},
	} {
		callDispatchTool(t, s, tt.tool, tt.args)
		sent := log.take()
		for _, want := range tt.want {
			if !strings.Contains(sent, want) {
				t.Errorf("%s: %s did not reach the service, which got:\n%s", tt.tool, want, sent)
			}
		}
	}
}

// A flag that is ignored gives the same statement with and without it.
func TestDatabaseToolsHonorFlags(t *testing.T) {
	s, log := newDispatchServer(t)
	// The statement of search_news has the time of the call in it, which always differs.
	timeOfDay := regexp.MustCompile(`\d\d:\d\d:\d\d(\.\d+)?`)
	for _, tt := range []struct{ tool, args, flag string }{
		{"search_news", `"query":"hamstring"`, "relevant_only"},
		{"get_recent_news", `"limit":37`, "relevant_only"},
		{"get_rankings", `"source":"KeepTradeCut"`, "superflex"},
		{"get_free_agents", `"league_id":"7755"`, "superflex"},
		{"evaluate_trade", `"give":["Josh Allen"],"get":[]`, "superflex"},
		{"leaguemate_overlap", `"player_id":"4046"`, "include_owner"},
	} {
		sent := func(value string) string {
			log.take()
			callDispatchTool(t, s, tt.tool, `{`+tt.args+`,"`+tt.flag+`":`+value+`}`)
			return timeOfDay.ReplaceAllString(log.take(), "")
		}
		sent("false") // Only the first call asks Sleeper for what the server then caches.
		if off, on := sent("false"), sent("true"); on == "" || on == off {
			t.Errorf("%s: %s changes nothing", tt.tool, tt.flag)
		}
	}
}

func TestEvaluateTradeKeepsSidesApart(t *testing.T) {
	s, _ := newDispatchServer(t)
	text, _ := callDispatchTool(t, s, "evaluate_trade", `{"give":["Josh Allen"],"get":["Rookie Back"]}`)
	var trade struct {
		Give []map[string]any `json:"give"`
		Get  []map[string]any `json:"get"`
	}
	if err := json.Unmarshal([]byte(text), &trade); err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	if len(trade.Give) != 1 || trade.Give[0]["name"] != "Josh Allen" ||
		len(trade.Get) != 1 || trade.Get[0]["name"] != "Rookie Back" {
		t.Errorf("give = %v, get = %v", trade.Give, trade.Get)
	}
}

func TestEvaluateRosterPicksUser(t *testing.T) {
	s, _ := newDispatchServer(t)
	for _, tt := range []struct{ args, wantUser string }{
		{`{"league_id":"7755"}`, "100"}, // the configured default
		{`{"league_id":"7755","user_id":"42"}`, "42"},
	} {
		text, failed := callDispatchTool(t, s, "evaluate_roster", tt.args)
		var roster map[string]any
		if err := json.Unmarshal([]byte(text), &roster); failed || err != nil {
			t.Fatalf("%s: got %s", tt.args, text)
		}
		if roster["user_id"] != tt.wantUser || roster["league_id"] != "7755" {
			t.Errorf("%s: got %v", tt.args, roster)
		}
	}
}

func TestGetRankingsRefusesUnknownSource(t *testing.T) {
	s, log := newDispatchServer(t)
	text, failed := callDispatchTool(t, s, "get_rankings", `{"source":"Bogus"}`)
	if !failed || !strings.Contains(text, "Bogus") {
		t.Errorf("got %q, want an error naming the source", text)
	}
	if sent := log.take(); sent != "" {
		t.Errorf("queried the database: %s", sent)
	}
}
