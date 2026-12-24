package mcp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/health"
)

// TestToolDispatch_SleeperREST checks which Sleeper endpoint each tool reads,
// so that no argument is dropped or swapped on the way.
func TestToolDispatch_SleeperREST(t *testing.T) {
	backends := newDispatchBackends(t)
	for _, tc := range []struct{ tool, arguments, want string }{
		{"get_nfl_state", `{}`, "/state/nfl"},
		{"get_user_info", `{"username_or_user_id":"someone"}`, "/user/someone"},
		{"get_user_leagues", `{"user_id":"7","season":"2024"}`, "/user/7/leagues/nfl/2024"},
		{"get_league_info", `{"league_id":"L1"}`, "/league/L1"},
		{"get_league_rosters", `{"league_id":"L1"}`, "/league/L1/rosters"},
		{"get_league_users", `{"league_id":"L1"}`, "/league/L1/users"},
		{"get_league_matchups", `{"league_id":"L1","week":3}`, "/league/L1/matchups/3"},
		{"get_league_transactions", `{"league_id":"L1","week":3}`, "/league/L1/transactions/3"},
		{"get_league_drafts", `{"league_id":"L1"}`, "/league/L1/drafts"},
		{"get_league_traded_picks", `{"league_id":"L1"}`, "/league/L1/traded_picks"},
		{"get_trending_players", `{}`, "/players/nfl/trending/add?lookback_hours=24&limit=25"},
		{"get_trending_players", `{"trend_type":"drop","limit":3}`, "/players/nfl/trending/drop?lookback_hours=24&limit=3"},
	} {
		text, failed := backends.callTool(t, tc.tool, tc.arguments)
		if failed {
			t.Errorf("%s failed: %s", tc.tool, text)
		}
		// A repeated path may come from the client's cache.
		if got := backends.restURIs; len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s %s requested %q, want %q", tc.tool, tc.arguments, got, tc.want)
		}
	}
}

func TestToolDispatch_SleeperGraphQL(t *testing.T) {
	backends := newDispatchBackends(t)
	for _, tc := range []struct{ tool, arguments, want string }{
		{"sleeper_my_leagues", `{}`, `null`},
		{
			"sleeper_league_transactions", `{"league_id":"L1","week":3,"status":"complete","type":"trade","roster_id":4,"limit":9}`,
			`{"league_id":"L1","leg":3,"limit":9,"roster_id":4,"status":"complete","type":"trade"}`,
		},
		{"sleeper_league_transactions", `{"league_id":"L1"}`, `{"league_id":"L1","limit":50}`},
		{
			"sleeper_player_stats",
			`{"player_id":"4046","week":3,"season":"2025","season_type":"post","sport":"nba","category":"proj"}`,
			`{"category":"proj","player_id":"4046","season":"2025","season_type":"post","sport":"nba","week":3}`,
		},
		{
			"sleeper_season_stats", `{"season":"2025","order_by":"rec_yd","positions":["WR","TE"]}`,
			`{"category":"stat","order_by":"rec_yd","positions":["WR","TE"],"season":"2025","season_type":"regular","sport":"nfl"}`,
		},
		{
			"sleeper_weekly_stats", `{"season":"2025","season_type":"regular","week":3}`,
			`{"category":"stat","order_by":"pts_ppr","season":"2025","season_type":"regular","sport":"nfl","week":3}`,
		},
		{
			"sleeper_scores", `{"season":"2025","season_type":"post","week":3,"game_id":"G1"}`,
			`{"game_id":"G1","season":"2025","season_type":"post","sport":"nfl","week":3}`,
		},
		{
			// The roster is the account's own, looked up in the league.
			"sleeper_create_transaction", `{"league_id":"L1","adds":["12502"],"drops":["5022"],"confirm":true}`,
			`{"k_adds":["12502"],"k_drops":["5022"],"league_id":"L1","type":"free_agent","v_adds":[4],"v_drops":[4]}`,
		},
	} {
		text, failed := backends.callTool(t, tc.tool, tc.arguments)
		if failed {
			t.Errorf("%s failed: %s", tc.tool, text)
		}
		if got := backends.variables; len(got) == 0 || got[len(got)-1] != tc.want {
			t.Errorf("%s %s sent %q, want %s last", tc.tool, tc.arguments, got, tc.want)
		}
	}
}

func TestToolDispatch_SeasonStatsRowLimit(t *testing.T) {
	backends := newDispatchBackends(t)
	text, failed := backends.callTool(t, "sleeper_season_stats", `{"limit":2}`)
	if failed || strings.Count(text, `"player_id"`) != 2 {
		t.Errorf("got %s, want 2 of the 3 rows", text)
	}
}

// TestToolDispatch_Database checks that the arguments of the database tools, or
// their defaults, reach the SQL.
func TestToolDispatch_Database(t *testing.T) {
	backends := newDispatchBackends(t)
	const relevant = "ni.is_relevant = true"
	for _, tc := range []struct {
		tool, arguments string
		want, avoid     []string
	}{
		{"search_news", `{"query":"q"}`, []string{"[0.25,0.5]", "LIMIT 10 "}, []string{"make_interval", relevant}},
		{
			"search_news", `{"query":"q","limit":4,"days":3,"relevant_only":true}`,
			[]string{"make_interval(days => 3 )", relevant, "LIMIT 4 "},
			nil,
		},
		{"get_stories", `{}`, []string{"make_interval(hours => 24 )", "LIMIT 5 "}, nil},
		{"get_stories", `{"hours":6,"limit":2}`, []string{"make_interval(hours => 6 )", "LIMIT 2 "}, nil},
		{"search_facts", `{"query":"q"}`, []string{"[0.25,0.5]", "LIMIT 10 "}, nil},
		{"search_facts", `{"query":"q","limit":2}`, []string{"LIMIT 2 "}, nil},
		{"get_recent_news", `{}`, []string{"LIMIT 10 "}, []string{relevant}},
		{"get_recent_news", `{"limit":2,"relevant_only":true}`, []string{relevant, "LIMIT 2 "}, nil},
		{"search_players", `{"query":"Allen"}`, []string{"%allen%", "LIMIT 25 "}, []string{"position ="}},
		{"search_players", `{"query":"Allen","position":"QB","limit":2}`, []string{"position = QB", "LIMIT 2 "}, nil},
		{"get_rankings", `{}`, []string{"r.source = Dynasty Daddy", "r.market = 14", "r.trade_value", "LIMIT 15 "}, []string{"sf_"}},
		{
			"get_rankings", `{"source":"KeepTradeCut","superflex":true,"position":"WR","limit":2}`,
			[]string{"r.source = KeepTradeCut", "r.market = 0", "r.sf_trade_value", "p.position = WR", "LIMIT 2 "},
			nil,
		},
		{"get_free_agents", `{"league_id":"L1"}`, []string{"r.trade_value"}, []string{"p.position =", "sf_"}},
		{"get_free_agents", `{"league_id":"L1","position":"TE","superflex":true}`, []string{"p.position = TE", "r.sf_trade_value"}, nil},
		{"player_trade_value", `{"player_id":"4046"}`, []string{"4046", "LIMIT 12 "}, nil},
		{"player_trade_value", `{"player_id":"4046","limit":2}`, []string{"4046", "LIMIT 2 "}, nil},
		{"leaguemate_overlap", `{"player_id":"4046"}`, []string{"4046", "NOT m.is_markis"}, nil},
		{"leaguemate_overlap", `{"player_id":"4046","include_markis":true}`, []string{"4046"}, []string{"NOT m.is_markis"}},
	} {
		if text, failed := backends.callTool(t, tc.tool, tc.arguments); failed {
			t.Errorf("%s %s failed: %s", tc.tool, tc.arguments, text)
		}
		sql := strings.Join(backends.statements, " \n") + " " // every word ends in a space
		for _, part := range tc.want {
			if !strings.Contains(sql, part) {
				t.Errorf("%s %s: no %q in %s", tc.tool, tc.arguments, part, sql)
			}
		}
		for _, part := range tc.avoid {
			if strings.Contains(sql, part) {
				t.Errorf("%s %s: unexpected %q in %s", tc.tool, tc.arguments, part, sql)
			}
		}
	}
}

func TestToolDispatch_UnknownNames(t *testing.T) {
	backends := newDispatchBackends(t)
	for _, tc := range []struct{ tool, arguments, wantSQL string }{
		{"get_player", `{"player_id":"4046"}`, "sleeper_player_id = 4046"},
		{"manager_profile", `{"username":"someone"}`, "username = someone"},
	} {
		text, failed := backends.callTool(t, tc.tool, tc.arguments)
		if !failed {
			t.Errorf("%s: an unknown name gave %s, want an error", tc.tool, text)
		}
		if !slices.ContainsFunc(backends.statements, func(sql string) bool { return strings.Contains(sql, tc.wantSQL) }) {
			t.Errorf("%s: no %q in %q", tc.tool, tc.wantSQL, backends.statements)
		}
	}
	if text, failed := backends.callTool(t, "evaluate_roster", `{"league_id":"L1","user_id":"8"}`); !failed || !strings.Contains(text, "8") {
		t.Errorf("roster of a user outside the league: %s", text)
	}
	if text, failed := backends.callTool(t, "get_rankings", `{"source":"nobody"}`); !failed || len(backends.statements) != 0 {
		t.Errorf("unknown source: %s after %q, want an error before any query", text, backends.statements)
	}
}

func TestToolDispatch_TradeSides(t *testing.T) {
	backends := newDispatchBackends(t)
	text, failed := backends.callTool(t, "evaluate_trade", `{"give":["Star Back"],"get":["Young Receiver"]}`)
	if failed {
		t.Fatal(text)
	}
	compact := strings.Join(strings.Fields(text), "")
	for _, part := range []string{`"give":[{`, `"get":[{`, `StarBack`, `YoungReceiver`} {
		if !strings.Contains(compact, part) {
			t.Errorf("no %s in %s", part, text)
		}
	}
	give, get := strings.Index(compact, `"give":[`), strings.Index(compact, `"get":[`)
	star, young := strings.Index(compact, "StarBack"), strings.Index(compact, "YoungReceiver")
	// Keys are sorted, so "get" and its players come before "give".
	if get >= young || young >= give || give >= star {
		t.Errorf("players are on the wrong side: %s", text)
	}
}

func TestToolDispatch_StudyMaterialHours(t *testing.T) {
	backends := newDispatchBackends(t)
	text, failed := backends.callTool(t, "get_study_material", `{"hours":6}`)
	if failed || !strings.Contains(text, "last 6 hours") {
		t.Errorf("got %s", text)
	}
}

func TestToolDispatch_TriggerPipeline(t *testing.T) {
	backends := newDispatchBackends(t)
	const arguments = `{"step":"pipeline.fetch"}`
	text, failed := backends.callTool(t, "trigger_pipeline", arguments)
	if !failed || !strings.Contains(text, errPipelineTriggerNotEnabled.Error()) {
		t.Errorf("without a trigger: %s", text)
	}
	var step string
	var result error
	backends.server.SetTrigger(func(_ context.Context, name string) error {
		step = name
		return result
	})
	if text, failed := backends.callTool(t, "trigger_pipeline", arguments); failed || step != "pipeline.fetch" {
		t.Errorf("triggered %q: %s", step, text)
	}
	result = errors.ErrUnsupported
	if text, failed := backends.callTool(t, "trigger_pipeline", arguments); !failed || !strings.Contains(text, result.Error()) {
		t.Errorf("a refused step was reported as started: %s", text)
	}
}

func TestReadyEndpointFollowsDatabase(t *testing.T) {
	backends := newDispatchBackends(t)
	get := func(path string) (int, string) {
		recorder := httptest.NewRecorder()
		backends.server.newHTTPServer().Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, http.NoBody))
		return recorder.Code, recorder.Body.String()
	}
	backends.server.SetHealthChecker(health.New(backends.pool))
	code, body := get("/readyz")
	if code != http.StatusOK || !strings.Contains(body, `"postgres":"ok"`) || strings.Contains(body, `"tools":0`) {
		t.Errorf("with a database: %d %s", code, body)
	}
	backends.pool.Close()
	if code, body := get("/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("without its database: %d %s, want 503", code, body)
	}
	// Liveness must not depend on the database, or a restart loop follows.
	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Errorf("/healthz without a database: %d, want 200", code)
	}
	if code, _ := get("/no/such/page"); code != http.StatusNotFound {
		t.Errorf("unknown path: %d, want 404", code)
	}
}

// A listener handed over after Shutdown has to be closed, not left accepting
// connections that nobody serves.
func TestServeAfterShutdownClosesListener(t *testing.T) {
	s := New(":0", nil)
	if err := s.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := s.Serve(listener); err != nil {
		t.Errorf("Serve after Shutdown = %v, want nil", err)
	}
	if err := listener.Close(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Serve left the listener open")
	}
	// The same again with a listener that is closed already.
	if err := s.Serve(listener); err != nil {
		t.Errorf("Serve with a closed listener after Shutdown = %v, want nil", err)
	}
}

func TestServeReportsListenerFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	listener.Close()
	if err := New(":0", nil).Serve(listener); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Serve = %v, want the listener's error", err)
	}
}
