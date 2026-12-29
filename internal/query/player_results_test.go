package query

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/models"
)

const (
	playerTestLeague12TeamSF = "lg-sf"      // FantasyCalc market 2
	playerTestLeagueRedraft  = "lg-redraft" // no FantasyCalc market
)

func TestSearchPlayersResults(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"FROM player p", fakeResult{
		types: playerRowTypes,
		rows: [][]string{
			{"4984", "Josh Allen", "QB", "BUF", "Active", "t", "30", "8", "QB", "Questionable", "Foot", "In a boot"},
			{"17", "NULL", "NULL", "", "NULL", "f", "NULL", "NULL", "NULL", "NULL", "NULL", "NULL"},
		},
	}})
	got, err := db.svc.SearchPlayers(t.Context(), "allen", new("QB"), 7)
	if err != nil {
		t.Fatal(err)
	}
	// Each column has to reach its own key: several share a type.
	assertSameJSON(t, "SearchPlayers", got, []map[string]any{
		{
			"player_id": "4984", "full_name": "Josh Allen", "position": "QB", "team": "BUF", "status": "Active",
			"active": true, "age": 30, "years_exp": 8, "depth_chart_position": "QB",
			"injury_status": "Questionable", "injury_body_part": "Foot", "injury_notes": "In a boot",
		},
		{"player_id": "17", "full_name": "", "position": "", "team": "", "active": false, "injury_status": nil},
	})
	db.assertLastStatement(t, []string{"p.position = 'QB'", "LIMIT '7'"}, nil)
}

func TestGetPlayerResults(t *testing.T) {
	db := newStagedDB(t, "",
		stagedReply{"'{4984}'", fakeResult{types: playerMatchTypes, rows: [][]string{
			{"4984", "Josh Allen", "QB", "BUF", "Active", "t", "30", "8", "QB", "Out", "Foot", "In a boot", "0", "t", "9000"},
		}}},
		stagedReply{"'{0}'", fakeResult{types: playerMatchTypes}},
	)
	got, err := db.svc.GetPlayer(t.Context(), "4984")
	if err != nil {
		t.Fatal(err)
	}
	// No trade value: a profile does not say which source it would be from.
	assertSameJSON(t, "GetPlayer", got, map[string]any{
		"player_id": "4984", "full_name": "Josh Allen", "position": "QB", "team": "BUF", "status": "Active",
		"active": true, "age": 30, "years_exp": 8, "depth_chart_position": "QB",
		"injury_status": "Out", "injury_body_part": "Foot", "injury_notes": "In a boot",
	})
	if got, err := db.svc.GetPlayer(t.Context(), "0"); !errors.Is(err, errPlayerNotFound) {
		t.Errorf("unknown player: got %v with error %v, want errPlayerNotFound", got, err)
	}
}

func TestGetRankingsResults(t *testing.T) {
	db := newStagedDB(t, "",
		stagedReply{"SELECT count(*)", fakeResult{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"2"}}}},
		stagedReply{"JOIN player_ranking r", fakeResult{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: [][]string{
				{"4984", "Josh Allen", "QB", "BUF", "9000", "2", "1"},
				{"17", "NULL", "NULL", "NULL", "NULL", "NULL", "NULL"},
			},
		}})
	got, err := db.svc.GetRankings(t.Context(), new("QB"), 3, 0, srcFantasyCalc, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	// A missing rank or value stays out: 0 would read as a worthless player.
	assertSameJSON(t, "GetRankings", got, map[string]any{
		"items": []map[string]any{
			{
				"player_id": "4984", "full_name": "Josh Allen", "position": "QB", "team": "BUF",
				"trade_value": 9000, "overall_rank": 2, "position_rank": 1,
			},
			{"player_id": "17", "full_name": "", "position": "", "team": ""},
		},
		"total": 2, "offset": 0, "limit": 3, "has_more": false, "sort": "trade_value desc",
	})
	db.assertLastStatement(t, []string{"r.source = 'FantasyCalc' AND r.market = '2'", "p.position = 'QB'", "LIMIT '3'"}, nil)

	// Without a source and limit there is still a source to filter by.
	if _, err := db.svc.GetRankings(t.Context(), nil, 0, 0, "", 1, false); err != nil {
		t.Fatal(err)
	}
	db.assertLastStatement(t, []string{"r.source = 'FantasyCalc' AND r.market = '1'", "LIMIT '15'"}, []string{"p.position ="})
}

func TestGetFreeAgentsResults(t *testing.T) {
	db := newStagedDB(t, `[{"roster_id":1,"players":["1","2"],"taxi":["3"],"reserve":["4"]}]`,
		stagedReply{"SELECT count(*)", fakeResult{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"2"}}}},
		stagedReply{"JOIN player_ranking r", fakeResult{
			types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID},
			rows:  [][]string{{"17", "Free Agent", "TE", "NYJ", "1200"}, {"18", "NULL", "NULL", "", "NULL"}},
		}})
	got, err := db.svc.GetFreeAgents(t.Context(), "lg", new("TE"), 4, 0, new(true))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetFreeAgents", got, map[string]any{
		"items": []map[string]any{
			{"player_id": "17", "full_name": "Free Agent", "position": "TE", "team": "NYJ", "trade_value": 1200},
			{"player_id": "18", "full_name": "", "position": "", "team": ""},
		},
		"total": 2, "offset": 0, "limit": 4, "has_more": false, "sort": "sf_trade_value desc",
		"source": "Dynasty Daddy", "format": "superflex",
	})
	db.assertLastStatement(t, []string{`NOT (p.sleeper_player_id = ANY( '{1,2,3,4}' ))`, "r.sf_trade_value", "LIMIT '4'"}, nil)
}

// Without the rosters nobody can tell who is free. Listing everybody as a free
// agent would be wrong, so the database is not even asked.
func TestRosterToolsReportSleeperFailure(t *testing.T) {
	db := newStagedDB(t, "not JSON")
	if got, err := db.svc.GetFreeAgents(t.Context(), "lg", nil, 5, 0, new(false)); err == nil {
		t.Errorf("GetFreeAgents: got %v, want an error", got)
	}
	if got, err := db.svc.EvaluateRoster(t.Context(), "lg", "me", new(false)); err == nil {
		t.Errorf("EvaluateRoster: got %v, want an error", got)
	}
}

func TestEvaluateRosterResults(t *testing.T) {
	const rosters = `[{"roster_id":1,"owner_id":null,"players":["9"]},
		{"roster_id":2,"owner_id":"me","players":["1","2","3"]},{"roster_id":3,"owner_id":"empty","players":null}]`
	db := newStagedDB(t, rosters, stagedReply{"LEFT JOIN player_ranking r", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID},
		// In another order than the roster, and without player 2.
		rows: [][]string{{"3", "Unranked", "K", "", "NULL", "NULL"}, {"1", "Josh Allen", "QB", "BUF", "30", "9000"}},
	}})
	got, err := db.svc.EvaluateRoster(t.Context(), "lg", "me", new(false))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "EvaluateRoster", got, map[string]any{
		"league_id": "lg", "user_id": "me", "total_value": 9000, "player_count": 3,
		"source": "Dynasty Daddy", "format": "1QB",
		"win_now": 9000, "win_now_rank": 1, "future": 9000, "future_rank": 1, "teams": 3, "zone": "CONTENDER",
		"value_by_position": map[string]any{"QB": 9000, "K": 0},
		"age_bands": []map[string]any{
			{"ages": "23 and under", "players": 0, "value": 0},
			{"ages": "24-26", "players": 0, "value": 0},
			{"ages": "27-29", "players": 0, "value": 0},
			{"ages": "30 and over", "players": 1, "value": 9000},
			{"ages": "unknown", "players": 1, "value": 0},
		},
		"roster": []map[string]any{
			{"player_id": "1", "full_name": "Josh Allen", "position": "QB", "team": "BUF", "age": 30, "trade_value": 9000},
			{"player_id": "2", "found": false},
			{"player_id": "3", "full_name": "Unranked", "position": "K", "team": ""}, // unknown, not worthless
		},
	})
	db.assertLastStatement(t, []string{`= ANY( '{9,1,2,3}' )`}, nil)

	got, err = db.svc.EvaluateRoster(t.Context(), "lg", "empty", new(false))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "EvaluateRoster of an empty roster", got, map[string]any{
		"league_id": "lg", "user_id": "empty", "total_value": 0, "player_count": 0, "roster": []any{},
		"source": "Dynasty Daddy", "format": "1QB",
		"win_now": 0, "win_now_rank": 2, "future": 0, "future_rank": 2, "teams": 3, "zone": "TANKING",
		"value_by_position": map[string]any{},
		"age_bands": []map[string]any{
			{"ages": "23 and under", "players": 0, "value": 0},
			{"ages": "24-26", "players": 0, "value": 0},
			{"ages": "27-29", "players": 0, "value": 0},
			{"ages": "30 and over", "players": 0, "value": 0},
		},
	})

	if got, err := db.svc.EvaluateRoster(t.Context(), "lg", "stranger", new(false)); !errors.Is(err, errRosterNotFound) {
		t.Errorf("stranger: got %v with error %v, want errRosterNotFound", got, err)
	}
}

// Sleeper names the co-managers of a team in co_owners or in co_owner_id.
func TestEvaluateRosterOfCoManager(t *testing.T) {
	const others = `{"owner_id":"9","co_owners":["8"],"co_owner_id":"7","players":["1","2","3"]},{"owner_id":null,"players":["4"]},`
	for name, tc := range map[string]struct {
		rosters string
		players int
	}{
		"co_owners":           {`{"owner_id":"partner","co_owners":["8","me"],"players":["5","6"]}`, 2},
		"co_owner_id":         {`{"owner_id":"partner","co_owner_id":"me","players":["5","6"]}`, 2},
		"without an owner":    {`{"owner_id":null,"co_owners":["me"],"players":["5","6"]}`, 2},
		"own team goes first": {`{"owner_id":"partner","co_owners":["me"],"players":["5","6"]},{"owner_id":"me","players":[]}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			db := newStagedDB(t, "["+others+tc.rosters+"]", stagedReply{"player_ranking r", fakeResult{}})
			got, err := db.svc.EvaluateRoster(t.Context(), "lg", "me", new(false))
			if err != nil {
				t.Fatal(err)
			}
			if got["player_count"] != tc.players {
				t.Errorf("player_count = %v, want %d", got["player_count"], tc.players)
			}
			if got["user_id"] != "me" {
				t.Errorf("user_id = %v, want the user asked for", got["user_id"])
			}
		})
	}
}

// A known league is valued in its own FantasyCalc market, where the value is in
// trade_value whatever superflex says. Any other uses Dynasty Daddy.
func TestLeagueFormatSelectsValueSource(t *testing.T) {
	const fantasyCalc, dynastyDaddy = "r.source = 'FantasyCalc' AND r.market = '2'", "r.source = 'Dynasty Daddy' AND r.market = '14'"
	const superflexColumn = "r.sf_trade_value"
	db := newStagedDB(t, `[{"roster_id":1,"owner_id":"me","players":["1"]}]`, stagedReply{"player_ranking r", fakeResult{}})
	db.svc.SetLeagueFormats(map[string]models.LeagueFormat{
		playerTestLeague12TeamSF: {Market: new(2), NumQbs: 2, Type: models.LeagueTypeDynasty},
		playerTestLeagueRedraft:  {NumQbs: 2, Type: models.LeagueTypeRedraft},
	})
	for _, tt := range []struct {
		name, leagueID string
		superflex      bool
		want           []string
		unwanted       []string
	}{
		{"known league", playerTestLeague12TeamSF, true, []string{fantasyCalc}, []string{superflexColumn}},
		{"known league without a market", playerTestLeagueRedraft, false, []string{dynastyDaddy}, []string{superflexColumn}},
		{"unknown superflex league", "1", true, []string{dynastyDaddy, superflexColumn}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := db.svc.EvaluateTrade(t.Context(), []string{"a"}, nil, tt.leagueID, new(tt.superflex)); err != nil {
				t.Fatal(err)
			}
			db.assertLastStatement(t, tt.want, tt.unwanted)
			if _, err := db.svc.EvaluateRoster(t.Context(), tt.leagueID, "me", new(tt.superflex)); err != nil {
				t.Fatal(err)
			}
			db.assertLastStatement(t, tt.want, tt.unwanted)
		})
	}
}

func TestEvaluateTradePricesDraftPicks(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"FROM pick_value r", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.Int4OID}, rows: [][]string{{"mid", "3453"}},
	}})
	db.svc.SetLeagueFormats(map[string]models.LeagueFormat{"lg": {Market: new(2)}})
	got, err := db.svc.EvaluateTrade(t.Context(), []string{"2027 1st"}, []string{"2027 mid 1st"}, "lg", nil)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "EvaluateTrade", got, map[string]any{
		"give":       []map[string]any{{"name": "2027 1st", "tier": "mid", "tier_assumed": true, "trade_value": 3453, "found": true}},
		"get":        []map[string]any{{"name": "2027 mid 1st", "tier": "mid", "trade_value": 3453, "found": true}},
		"give_total": 3453, "get_total": 3453, "value_delta": 0, "league_id": "lg", "recommendation": "fair",
		"source": "FantasyCalc", "format": "superflex",
	})
	db.assertLastStatement(t, []string{
		"r.source = 'FantasyCalc' AND r.market = '2' AND r.season = '2027' AND r.round = '1'", "r.tier IN ( 'mid' , 'any')",
	}, nil)

	// Dynasty Daddy has a value per format.
	if _, err := db.svc.EvaluateTrade(t.Context(), []string{"2028 early 2nd"}, nil, "other", new(true)); err != nil {
		t.Fatal(err)
	}
	db.assertLastStatement(t, []string{
		"r.sf_trade_value", "r.source = 'Dynasty Daddy' AND r.market = '14' AND r.season = '2028' AND r.round = '2'", "'early'",
	}, nil)
}

func TestEvaluateTradeItemsAndTotals(t *testing.T) {
	player := func(id, name, position, value string) fakeResult {
		return fakeResult{types: playerMatchTypes, rows: [][]string{{
			id, name, position, "BUF", "Active", "t", "30", "8", position, "NULL", "NULL", "NULL", "0", "t", value,
		}}}
	}
	db := newStagedDB(t, "",
		stagedReply{"'{joshallen,", player("4984", "Josh Allen", "QB", "9000")},
		stagedReply{"'{somekicker,", player("17", "Some Kicker", "K", "NULL")},
		stagedReply{"'{broken,", fakeResult{types: playerMatchTypes, fails: true}},
		stagedReply{"JOIN player p", fakeResult{types: playerMatchTypes}},
	)
	got, err := db.svc.EvaluateTrade(t.Context(), []string{" Josh Allen ", " "}, []string{"some kicker", "nobody"}, "lg", new(false))
	if err != nil {
		t.Fatal(err)
	}
	// Counted as 0, a missing value would turn the difference around: there is none.
	assertSameJSON(t, "EvaluateTrade", got, map[string]any{
		"give": []map[string]any{{
			"player_id": "4984", "full_name": "Josh Allen", "position": "QB", "team": "BUF", "trade_value": 9000, "found": true,
		}},
		"get": []map[string]any{
			{"player_id": "17", "full_name": "Some Kicker", "position": "K", "team": "BUF", "found": true},
			{"name": "nobody", "found": false},
		},
		"give_total": 9000, "get_total": 0, "league_id": "lg",
		"source": "Dynasty Daddy", "format": "1QB",
		"recommendation": "incomplete: an item has no trade value",
	})
	// Either gap alone makes the verdict incomplete.
	for _, name := range []string{"some kicker", "nobody"} {
		got, err := db.svc.EvaluateTrade(t.Context(), []string{"josh allen"}, []string{name}, "", new(false))
		if err != nil {
			t.Fatal(err)
		}
		if delta, ok := got["value_delta"]; ok || got["recommendation"] != "incomplete: an item has no trade value" {
			t.Errorf("%s: got %v with the difference %v, want an incomplete verdict", name, got["recommendation"], delta)
		}
	}
	// A failure on the second side must not leave the first one standing alone.
	if got, err := db.svc.EvaluateTrade(t.Context(), []string{"josh allen"}, []string{"broken"}, "", new(false)); err == nil {
		t.Errorf("got %v, want the database error", got)
	}
}
