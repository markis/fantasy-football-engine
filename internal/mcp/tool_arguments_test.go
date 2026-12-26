package mcp

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// toolCallCase is one tool call and what it has to send to the backends.
type toolCallCase struct {
	tool, args string
	want       []string // parts of the last request
	unwanted   []string
	wantError  string // part of the tool's error, empty when it succeeds
}

func runToolCallCases(t *testing.T, restBody string, cases []toolCallCase) {
	t.Helper()
	backends := newToolBackends(t, restBody)
	for _, tt := range cases {
		t.Run(tt.tool+" "+tt.args, func(t *testing.T) {
			backends.take()
			text, isError := callToolOverHTTP(t, backends.server, tt.tool, tt.args)
			if isError != (tt.wantError != "") || !strings.Contains(text, tt.wantError) {
				t.Fatalf("got %q (error: %v), want error %q", text, isError, tt.wantError)
			}
			sent := backends.take()
			if len(sent) == 0 {
				t.Fatal("no request was sent")
			}
			last := sent[len(sent)-1]
			for _, part := range tt.want {
				if !strings.Contains(last, part) {
					t.Errorf("request lacks %q:\n%s", part, last)
				}
			}
			for _, part := range tt.unwanted {
				if strings.Contains(last, part) {
					t.Errorf("request must not have %q:\n%s", part, last)
				}
			}
		})
	}
}

// Each tool has to pass its arguments on, and the defaults its schema promises.
func TestDatabaseToolArguments(t *testing.T) {
	const superflexColumn = "r.sf_trade_value"
	runToolCallCases(t, `[{"roster_id":1,"owner_id":"u1","players":["11"]},{"roster_id":2,"owner_id":"u2","players":["22"]}]`,
		[]toolCallCase{
			{
				tool: "search_news", args: `{"query":"allen","limit":3,"days":2,"relevant_only":true}`,
				want: []string{"FROM news_chunk", "LIMIT '3'", "days => '2'", "is_relevant = true"},
			},
			{tool: "search_news", args: `{"query":"allen"}`, want: []string{"LIMIT '10'"}, unwanted: []string{"make_interval", "is_relevant"}},
			{tool: "get_stories", args: `{"hours":6,"limit":2}`, want: []string{"hours => '6'", "LIMIT '2'"}},
			{tool: "get_stories", args: `{}`, want: []string{"hours => '24'", "LIMIT '5'"}},
			{tool: "search_facts", args: `{"query":"allen","limit":4}`, want: []string{"FROM fact f", "LIMIT '4'"}},
			{tool: "get_recent_news", args: `{"limit":4,"relevant_only":true}`, want: []string{"is_relevant = true", "LIMIT '4'"}},
			{tool: "get_recent_news", args: `{}`, want: []string{"LIMIT '10'"}, unwanted: []string{"is_relevant = true"}},
			{
				tool: "search_players", args: `{"query":"Allen","position":"qb","limit":4}`,
				want: []string{"'%allen%'", "p.position = 'QB'", "LIMIT '4'"},
			},
			{tool: "search_players", args: `{"query":"Allen"}`, want: []string{"LIMIT '25'"}, unwanted: []string{"p.position ="}},
			{tool: "get_player", args: `{"player_id":4984}`, want: []string{"p.sleeper_player_id = '4984'"}, wantError: "no rows"},
			{
				tool: "get_rankings", args: `{"source":"KeepTradeCut","position":"wr","limit":4,"superflex":true}`,
				want: []string{"r.source = 'KeepTradeCut' AND r.market = '0'", "p.position = 'WR'", "LIMIT '4'", superflexColumn},
			},
			{
				tool: "get_rankings", args: `{}`,
				want: []string{"r.source = 'Dynasty Daddy' AND r.market = '14'", "LIMIT '15'"}, unwanted: []string{superflexColumn, "p.position ="},
			},
			{
				tool: "get_free_agents", args: `{"league_id":"1","position":"te","limit":4,"superflex":true}`,
				want: []string{"'{11,22}'", "p.position = 'TE'", "LIMIT '4'", superflexColumn},
			},
			{tool: "get_free_agents", args: `{"league_id":"1"}`, want: []string{"LIMIT '15'"}, unwanted: []string{superflexColumn, "p.position ="}},
			{
				tool: "evaluate_roster", args: `{"league_id":"1","user_id":"u1","superflex":true}`,
				want: []string{"'{11,22}'", superflexColumn},
			},
			{
				tool: "get_league_rosters", args: `{"league_id":"1","include_players":true,"superflex":true}`,
				want: []string{"'{11,22}'", superflexColumn},
			},
			{tool: "evaluate_roster", args: `{"league_id":"1"}`, want: []string{"'{11,22}'"}, unwanted: []string{superflexColumn}},
			// League lg-fc has its own FantasyCalc market.
			{
				tool: "evaluate_trade", args: `{"give":["allen"],"get":["kelce"],"league_id":"lg-fc"}`,
				want: []string{"'%kelce%'", "r.source = 'FantasyCalc' AND r.market = '2'"},
			},
			{
				tool: "evaluate_trade", args: `{"give":["allen"],"get":[],"superflex":true}`,
				want: []string{"'%allen%'", "r.source = 'Dynasty Daddy'", superflexColumn},
			},
			{tool: "leaguemate_overlap", args: `{"player_id":"4984"}`, want: []string{"= '4984'", "AND NOT m.is_owner"}},
			{
				tool: "leaguemate_overlap", args: `{"player_id":"4984","include_owner":true}`,
				want: []string{"= '4984'"}, unwanted: []string{"AND NOT m.is_owner"},
			},
			{tool: "manager_profile", args: `{"username":"@bob"}`, want: []string{"'bob'"}, wantError: "no leaguemate found"},
			{tool: "player_trade_value", args: `{"player_id":"4984","limit":4}`, want: []string{"= '4984'", "LIMIT '4'"}},
			{tool: "player_trade_value", args: `{"player_id":"4984"}`, want: []string{"LIMIT '12'"}},
		})
}

func TestStudyMaterialToolPassesHours(t *testing.T) {
	backends := newToolBackends(t, "")
	for args, want := range map[string]string{`{"hours":48}`: "hours => '48'", `{}`: "hours => '24'"} {
		text, isError := callToolOverHTTP(t, backends.server, "get_study_material", args)
		sent := backends.take()
		if isError || !strings.Contains(text, "Self-Study Material") {
			t.Errorf("%s: got %q, want a digest", args, text)
		}
		if !slices.ContainsFunc(sent, func(sql string) bool { return strings.Contains(sql, want) }) {
			t.Errorf("%s: no statement has %q: %q", args, want, sent)
		}
	}
}

// The tools embed the query and search for it. News may repeat the search
// without the index when the index came back short; facts search once, because
// their recency blend cannot use the vector index at all.
func TestSemanticSearchToolsEmbedTheQuery(t *testing.T) {
	backends := newToolBackends(t, "")
	for tool, wantLen := range map[string]int{"search_news": 3, "search_facts": 2} {
		callToolOverHTTP(t, backends.server, tool, `{"query":"is allen hurt"}`)
		sent := backends.take()
		if len(sent) != wantLen || sent[0] != "embed is allen hurt" {
			t.Errorf("%s: got requests %q, want %d, starting with the embedded query", tool, sent, wantLen)
			continue
		}
		for _, sql := range sent[1:] {
			if !strings.Contains(sql, "'[0.5]'") {
				t.Errorf("%s: got requests %q, want the query vector in every search", tool, sent)
				break
			}
		}
	}
}

func TestSleeperRESTToolArguments(t *testing.T) {
	list := []toolCallCase{
		{tool: "get_user_leagues", args: `{"user_id":"u1","season":"2025"}`, want: []string{"GET /user/u1/leagues/nfl/2025"}},
		{tool: "get_league_rosters", args: `{"league_id":"1"}`, want: []string{"GET /league/1/rosters"}},
		{tool: "get_league_users", args: `{"league_id":"1"}`, want: []string{"GET /league/1/users"}},
		{tool: "get_league_matchups", args: `{"league_id":"1","week":5}`, want: []string{"GET /league/1/matchups/5"}},
		{tool: "get_league_transactions", args: `{"league_id":"1","week":6}`, want: []string{"GET /league/1/transactions/6"}},
		{tool: "get_league_drafts", args: `{"league_id":"1"}`, want: []string{"GET /league/1/drafts"}},
		{tool: "get_league_traded_picks", args: `{"league_id":"1"}`, want: []string{"GET /league/1/traded_picks"}},
		{tool: "get_trending_players", args: `{"trend_type":"drop","limit":3}`, want: []string{"/trending/drop?", "limit=200"}},
		{tool: "get_trending_players", args: `{}`, want: []string{"/trending/add?", "limit=200"}},
	}
	object := []toolCallCase{
		{tool: "get_user_info", args: `{"username_or_user_id":"bob"}`, want: []string{"GET /user/bob"}},
		{tool: "get_league_info", args: `{"league_id":"1"}`, want: []string{"GET /league/1"}},
		{tool: "get_nfl_state", args: `{}`, want: []string{"GET /state/nfl"}},
	}
	runToolCallCases(t, `[]`, list)
	runToolCallCases(t, `{}`, object)
}

// The variables are compared whole, so that none is lost or made up.
func TestSleeperGraphQLToolArguments(t *testing.T) {
	const statArgs = `"season":"2025","season_type":"post","category":"proj","sport":"nfl"`
	runToolCallCases(t, "", []toolCallCase{
		{tool: "sleeper_my_leagues", args: `{}`, want: []string{"MyLeagues null"}},
		{
			tool: "sleeper_league_transactions",
			args: `{"league_id":"1","week":3,"status":"complete","type":"trade","roster_id":4,"limit":5}`,
			want: []string{`LeagueTransactions {"league_id":"1","leg":3,"limit":5,"roster_id":4,"status":"complete","type":"trade"}`},
		},
		{tool: "sleeper_league_transactions", args: `{"league_id":"1"}`, want: []string{`LeagueTransactions {"league_id":"1","limit":50}`}},
		{
			tool: "sleeper_player_stats", args: `{"player_id":"4984","week":3,` + statArgs + `}`,
			want: []string{`PlayerStats {"category":"proj","player_id":"4984","season":"2025","season_type":"post","sport":"nfl","week":3}`},
		},
		{
			tool: "sleeper_season_stats", args: `{"order_by":"rec_yd","positions":["WR","TE"],` + statArgs + `}`,
			want: []string{`SeasonStats {"category":"proj","order_by":"rec_yd","positions":["WR","TE"],` +
				`"season":"2025","season_type":"post","sport":"nfl"}`},
		},
		{
			tool: "sleeper_season_stats", args: `{"season":"2025"}`,
			want: []string{`SeasonStats {"category":"stat","order_by":"pts_ppr","season":"2025","season_type":"regular","sport":"nfl"}`},
		},
		{
			tool: "sleeper_weekly_stats", args: `{"week":3,"order_by":"rec_yd","positions":["WR"],` + statArgs + `}`,
			want: []string{`WeeklyStats {"category":"proj","order_by":"rec_yd","positions":["WR"],` +
				`"season":"2025","season_type":"post","sport":"nfl","week":3}`},
		},
		{
			tool: "sleeper_scores", args: `{"week":3,"season":"2025","season_type":"post","sport":"nfl","game_id":202510301}`,
			want: []string{`Scores {"game_id":"202510301","season":"2025","season_type":"post","sport":"nfl","week":3}`},
		},
		{
			tool: "sleeper_create_transaction",
			args: `{"league_id":"1","adds":["11"],"drops":["22"],"confirm":true}`,
			want: []string{`CreateLeagueTransaction {"k_adds":["11"],"k_drops":["22"],` +
				`"league_id":"1","type":"free_agent","v_adds":[4],"v_drops":[4]}`},
		},
	})
}

// A Sleeper season row carries ~150 stat columns; the list tool keeps the
// headline ones unless the caller asks for all of them.
func TestSeasonStatsTrimColumnsUnlessAsked(t *testing.T) {
	backends := newToolBackends(t, "")
	compact, failed := callToolOverHTTP(t, backends.server, "sleeper_season_stats", `{"season":"2025"}`)
	if failed || !strings.Contains(compact, "pts_ppr") || strings.Contains(compact, "q1_rec_yd") {
		t.Errorf("compact stats: got %s", compact)
	}
	full, failed := callToolOverHTTP(t, backends.server, "sleeper_season_stats", `{"season":"2025","include_all_stats":true}`)
	if failed || !strings.Contains(full, "q1_rec_yd") {
		t.Errorf("include_all_stats: got %s", full)
	}
}

// Sleeper has no limit argument for stats: the rows are cut here.
func TestStatToolsPassLimit(t *testing.T) {
	backends := newToolBackends(t, "")
	for _, tool := range []string{"sleeper_season_stats", "sleeper_weekly_stats"} {
		text, isError := callToolOverHTTP(t, backends.server, tool, `{"season":"2025","week":3,"limit":2}`)
		var rows []any
		if err := json.Unmarshal([]byte(text), &rows); err != nil || isError {
			t.Fatalf("%s: got %q (error: %v, %v)", tool, text, isError, err)
		}
		if len(rows) != 2 {
			t.Errorf("%s: got %d rows, want 2 of the 3", tool, len(rows))
		}
	}
}

// A pair that does not exist is refused: any other table would answer for it.
func TestRankingsToolRefusesUnknownPair(t *testing.T) {
	backends := newToolBackends(t, "")
	text, isError := callToolOverHTTP(t, backends.server, "get_rankings", `{"source":"KeepTradeCut","market":2}`)
	if !isError || !strings.Contains(text, "invalid source/market combination: source=KeepTradeCut market=2") {
		t.Errorf("got %q (error: %v), want the pair refused by name", text, isError)
	}
	if sent := backends.take(); len(sent) != 0 {
		t.Errorf("got requests %q, want none", sent)
	}
}

// A roster's worth of IDs costs one statement, not one per player.
func TestGetPlayersResolvesTheWholeListInOneStatement(t *testing.T) {
	backends := newToolBackends(t, "")
	text, failed := callToolOverHTTP(t, backends.server, "get_players", `{"ids":["4046","8136","9999"]}`)
	if failed {
		t.Fatalf("get_players failed: %s", text)
	}
	statements := backends.take()
	if len(statements) != 1 || !strings.Contains(statements[0], "ANY(") {
		t.Fatalf("sent %q, want one ANY() lookup for the whole list", statements)
	}
	for _, id := range []string{"4046", "8136", "9999"} {
		if !strings.Contains(statements[0], id) {
			t.Errorf("statement %q left out %s", statements[0], id)
		}
	}
	var players []map[string]any
	if err := json.Unmarshal([]byte(text), &players); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	if len(players) != 3 {
		t.Errorf("got %d profiles, want one per requested ID", len(players))
	}
}

// One call resolves a whole league's rosters, instead of one get_players per team.
func TestGetLeagueRostersIncludePlayersResolvesTheLeagueInOneQuery(t *testing.T) {
	rosters := `[{"roster_id": 1, "owner_id": "u1", "players": ["4046", "8136"]},` +
		`{"roster_id": 2, "owner_id": "u2", "players": ["9999"]}]`
	backends := newToolBackends(t, rosters)

	text, failed := callToolOverHTTP(t, backends.server, "get_league_rosters",
		`{"league_id":"lg-fc","include_players":true}`)
	if failed {
		t.Fatalf("get_league_rosters failed: %s", text)
	}

	var got []map[string]any
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d rosters, want 2", len(got))
	}
	for i, want := range []int{2, 1} {
		details, _ := got[i]["player_details"].([]any)
		if len(details) != want {
			t.Errorf("roster %d details = %v, want one per player", i+1, got[i]["player_details"])
		}
	}

	statements := backends.take()
	var valueQueries []string
	for _, s := range statements {
		if strings.Contains(s, "ANY(") {
			valueQueries = append(valueQueries, s)
		}
	}
	if len(valueQueries) != 1 {
		t.Fatalf("issued %d value queries, want 1 for the whole league", len(valueQueries))
	}
	for _, id := range []string{"4046", "8136", "9999"} {
		if !strings.Contains(valueQueries[0], id) {
			t.Errorf("query %q left out %s", valueQueries[0], id)
		}
	}
}

// Without include_players the tool stays a plain Sleeper passthrough.
func TestGetLeagueRostersKeepsRawSleeperPayloadByDefault(t *testing.T) {
	backends := newToolBackends(t, `[{"roster_id": 1, "owner_id": "u1", "players": ["4046"]}]`)

	text, failed := callToolOverHTTP(t, backends.server, "get_league_rosters", `{"league_id":"lg-fc"}`)
	if failed {
		t.Fatalf("get_league_rosters failed: %s", text)
	}
	if strings.Contains(text, "player_details") {
		t.Errorf("response = %s, want no resolved players unless include_players is set", text)
	}
	for _, s := range backends.take() {
		if strings.Contains(s, "FROM player p") {
			t.Errorf("sent %q, want no player query by default", s)
		}
	}
}

// A league-wide roster audit is one call and one values query.
func TestEvaluateLeaguePricesTheLeagueInOneCall(t *testing.T) {
	rosters := `[{"roster_id": 1, "owner_id": "u1", "players": ["4046"]},` +
		`{"roster_id": 2, "owner_id": "u2", "players": ["8136"]}]`
	backends := newToolBackends(t, rosters)

	text, failed := callToolOverHTTP(t, backends.server, "evaluate_league", `{"league_id":"lg-fc"}`)
	if failed {
		t.Fatalf("evaluate_league failed: %s", text)
	}
	var teams []map[string]any
	if err := json.Unmarshal([]byte(text), &teams); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	if len(teams) != 2 {
		t.Fatalf("got %d teams, want every roster", len(teams))
	}

	var valueQueries int
	for _, s := range backends.take() {
		if strings.Contains(s, "ANY(") {
			valueQueries++
		}
	}
	if valueQueries != 1 {
		t.Errorf("issued %d value queries, want 1 for the league", valueQueries)
	}
}

// The user_ids filter keeps the requested order and reports a missing manager.
func TestEvaluateLeagueHonoursUserIDs(t *testing.T) {
	rosters := `[{"roster_id": 1, "owner_id": "u1", "players": ["4046"]},` +
		`{"roster_id": 2, "owner_id": "u2", "players": ["8136"]}]`
	backends := newToolBackends(t, rosters)

	text, failed := callToolOverHTTP(t, backends.server, "evaluate_league",
		`{"league_id":"lg-fc","user_ids":["u2","ghost"]}`)
	if failed {
		t.Fatalf("evaluate_league failed: %s", text)
	}
	var teams []map[string]any
	if err := json.Unmarshal([]byte(text), &teams); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	if len(teams) != 2 || teams[0]["user_id"] != "u2" {
		t.Fatalf("teams = %v, want u2 first", teams)
	}
	if teams[1]["user_id"] != "ghost" || teams[1]["found"] != false {
		t.Errorf("missing manager = %v, want found=false", teams[1])
	}
}

// The list tools returned a bare array before pagination, so that stays the
// default; the envelope with the totals is opt-in.
func TestListToolsKeepBareArraysUnlessEnvelope(t *testing.T) {
	body := `[{"player_id":"4046","count":9,"roster_id":1,"owner_id":"u1","players":["4046"]}]`
	backends := newToolBackends(t, body)
	for _, tc := range []struct{ tool, plain, envelope string }{
		{"get_rankings", `{}`, `{"envelope":true}`},
		{"get_trending_players", `{}`, `{"envelope":true}`},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			text, failed := callToolOverHTTP(t, backends.server, tc.tool, tc.plain)
			if failed {
				t.Fatalf("%s failed: %s", tc.tool, text)
			}
			var list []map[string]any
			if err := json.Unmarshal([]byte(text), &list); err != nil {
				t.Fatalf("%s default is not a bare list (%v): %s", tc.tool, err, text)
			}

			text, failed = callToolOverHTTP(t, backends.server, tc.tool, tc.envelope)
			if failed {
				t.Fatalf("%s with envelope failed: %s", tc.tool, text)
			}
			var page map[string]any
			if err := json.Unmarshal([]byte(text), &page); err != nil {
				t.Fatalf("%s envelope is not an object (%v): %s", tc.tool, err, text)
			}
			if _, ok := page["items"]; !ok {
				t.Errorf("%s envelope has no items: %s", tc.tool, text)
			}
			if _, ok := page["total"]; !ok {
				t.Errorf("%s envelope has no total: %s", tc.tool, text)
			}
		})
	}
}

// A bare list could not say which source its values come from, so the free agents
// always come in the envelope. It once was opt-in, and asking for it still works.
func TestFreeAgentsNameTheirValueSource(t *testing.T) {
	backends := newToolBackends(t, `[{"roster_id":1,"owner_id":"u1","players":["4046"]}]`)
	for _, tc := range []struct{ args, want string }{
		{`{"league_id":"lg-fc"}`, `"source": "FantasyCalc"`},
		{`{"league_id":"lg-fc"}`, `"format": "superflex"`},
		{`{"league_id":"lg-fc","superflex":false}`, `"format": "superflex"`}, // the market decides
		{`{"league_id":"1"}`, `"source": "Dynasty Daddy"`},
		{`{"league_id":"1"}`, `"format": "1QB"`},
		{`{"league_id":"1","envelope":true}`, `"source": "Dynasty Daddy"`},
	} {
		text, failed := callToolOverHTTP(t, backends.server, "get_free_agents", tc.args)
		if failed || !strings.HasPrefix(text, "{") || !strings.Contains(text, `"items": []`) || !strings.Contains(text, tc.want) {
			t.Errorf("get_free_agents %s: no %s next to the items: %s", tc.args, tc.want, text)
		}
	}
}

// evaluate_league keeps the full-roster shape unless the caller asks for the
// summary, so existing callers do not change.
func TestEvaluateLeagueKeepsFullRostersUnlessSummarized(t *testing.T) {
	rosters := `[{"roster_id":1,"owner_id":"u1","players":["4046"]},` +
		`{"roster_id":2,"owner_id":"u2","players":["8136"]}]`
	backends := newToolBackends(t, rosters)

	text, failed := callToolOverHTTP(t, backends.server, "evaluate_league", `{"league_id":"lg-fc"}`)
	if failed {
		t.Fatalf("evaluate_league failed: %s", text)
	}
	var teams []map[string]any
	if err := json.Unmarshal([]byte(text), &teams); err != nil || len(teams) != 2 {
		t.Fatalf("decode %s: %v", text, err)
	}
	if _, ok := teams[0]["roster"]; !ok {
		t.Errorf("default team = %v, want the full roster", teams[0])
	}
	if _, ok := teams[0]["top_players"]; ok {
		t.Errorf("default team = %v, want no summary fields", teams[0])
	}

	text, failed = callToolOverHTTP(t, backends.server, "evaluate_league",
		`{"league_id":"lg-fc","include_players":false}`)
	if failed {
		t.Fatalf("evaluate_league summary failed: %s", text)
	}
	teams = nil // Unmarshal reuses map elements, which would keep the old keys.
	if err := json.Unmarshal([]byte(text), &teams); err != nil || len(teams) != 2 {
		t.Fatalf("decode %s: %v", text, err)
	}
	if _, ok := teams[0]["roster"]; ok {
		t.Errorf("summary team = %v, want no full roster", teams[0])
	}
	if _, ok := teams[0]["top_players"]; !ok {
		t.Errorf("summary team = %v, want top_players", teams[0])
	}
}

// One call covers a roster's worth of players, instead of one search_news each.
func TestGetPlayerNewsResolvesTheListInOneCall(t *testing.T) {
	backends := newToolBackends(t, "")

	text, failed := callToolOverHTTP(t, backends.server, "get_player_news",
		`{"player_ids":["4046","8136"],"days":7}`)
	if failed {
		t.Fatalf("get_player_news failed: %s", text)
	}
	var entries []map[string]any
	if err := json.Unmarshal([]byte(text), &entries); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want one per requested ID", len(entries))
	}

	// The IDs go to one player lookup, not one per player.
	var playerQueries int
	for _, s := range backends.take() {
		if strings.Contains(s, "FROM player p") && strings.Contains(s, "ANY(") {
			playerQueries++
		}
	}
	if playerQueries != 1 {
		t.Errorf("issued %d player queries, want 1 for the list", playerQueries)
	}
}
