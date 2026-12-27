package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// fullLeagueTeams is the number of teams of the full league, each with the 31
// players of a dynasty team.
const fullLeagueTeams = 12

// maxLeagueResult is the size in bytes that a whole-league result must stay under.
// A model gets each result again on every later turn.
const maxLeagueResult = 10 * 1024

// serveFullLeague answers as the Sleeper API does for league "lg", with ids as long
// as Sleeper's. Its managers named players, as many of the documented example do.
func serveFullLeague(t *testing.T) string {
	t.Helper()
	rosters, users := make([]string, 0, fullLeagueTeams), make([]string, 0, fullLeagueTeams)
	matchups, picks := make([]string, 0, fullLeagueTeams), make([]string, 0, 5*fullLeagueTeams)
	for team := range fullLeagueTeams {
		first := team * bigTeam
		var points, nicknames []string
		for id := first; id < first+bigTeam; id++ {
			points = append(points, fmt.Sprintf(`"%d":%d.25`, 4000+id, 10+id%20))
			nicknames = append(nicknames, fmt.Sprintf(`"p_nick_%d":"Mister Nickname"`, 4000+id))
		}
		owner := fmt.Sprintf("7000000000000000%02d", team)
		players, starters := jsonIDs(first, first+bigTeam), jsonIDs(first, first+10)
		rosters = append(rosters, fmt.Sprintf(`{"roster_id":%d,"owner_id":"%s","league_id":"100000000000000001","players":%s,
			"starters":%s,"taxi":%s,"reserve":%s,"settings":{"wins":9,"losses":5,"ties":0,"fpts":1834,"fpts_decimal":52,
			"fpts_against":1722,"fpts_against_decimal":18,"ppts":2210,"ppts_decimal":4,"waiver_position":7,"waiver_budget_used":64,
			"total_moves":31,"division":2},"metadata":{"streak":"2W","record":"WWLWLWWLWLWLWW","allow_pn_scoring":"on",
			"allow_pn_inactive_starters":"on","restrict_pn_scoring_starters_only":"on",%s}}`,
			team+1, owner, players, starters, jsonIDs(first+24, first+28), jsonIDs(first+28, first+bigTeam), strings.Join(nicknames, ",")))
		users = append(users, fmt.Sprintf(`{"user_id":"%s","display_name":"manager_number_%d","avatar":"0123456789abcdef0123456789abcdef",
			"metadata":{"team_name":"The Team of Manager %[2]d","allow_pn":"on","mention_pn":"on","transaction_trade":"on"}}`, owner, team))
		matchups = append(matchups, fmt.Sprintf(`{"roster_id":%d,"matchup_id":%d,"points":123.45,"players":%s,"starters":%s,
			"players_points":{%s}}`, team+1, 1+team/2, players, starters, strings.Join(points, ",")))
		for round := range 5 {
			picks = append(picks, fmt.Sprintf(`{"season":"2027","round":%d,"roster_id":%d,"previous_owner_id":%[2]d,"owner_id":%d}`,
				round+1, team+1, 1+(team+3)%fullLeagueTeams))
		}
	}
	answers := map[string][]string{
		"/league/lg/rosters": rosters, "/league/lg/users": users, "/league/lg/matchups/16": matchups, "/league/lg/traded_picks": picks,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		records, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "["+strings.Join(records, ",")+"]")
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func newFullLeagueServer(t *testing.T) *Server {
	t.Helper()
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, `
		WITH p AS (
			INSERT INTO player (sleeper_player_id, full_name, position, team_abbr, age, active)
			SELECT (4000 + n)::text, 'Jefferson Name-' || lpad(n::text, 3, '0'), 'WR', 'SEA', 21 + n % 12, true
			FROM generate_series(0, $1::int * $2::int - 1) AS n
			RETURNING id, sleeper_player_id::int AS n
		)
		INSERT INTO player_ranking (player_id, source, market, trade_value, sf_trade_value, snapshot_date)
		SELECT id, 'Dynasty Daddy', 14, n, 9999 - (n - 4000) * 20, CURRENT_DATE FROM p`, fullLeagueTeams, bigTeam)
	return New(":0", query.New(pool, nil, sleeper.New(serveFullLeague(t))), &Config{})
}

// What a tool returns about a whole league when nobody asks for more has to stay
// small, and cost no bytes for the layout.
func TestIntegration_LeagueResultsAreSmallByDefault(t *testing.T) {
	server := newFullLeagueServer(t)
	for _, call := range []struct{ tool, args string }{
		{"get_league_rosters", `{"league_id":"lg"}`},
		{"get_league_rosters", `{"league_id":"lg","include_players":true,"superflex":true}`},
		{"get_league_users", `{"league_id":"lg"}`},
		{"get_league_matchups", `{"league_id":"lg","week":16}`},
		{"get_league_traded_picks", `{"league_id":"lg"}`},
		{"evaluate_league", `{"league_id":"lg","superflex":true}`},
	} {
		text, failed := callToolOverHTTP(t, server, call.tool, call.args)
		if failed {
			t.Errorf("%s(%s): %s", call.tool, call.args, text)
			continue
		}
		t.Logf("%s(%s): %d bytes", call.tool, call.args, len(text))
		if len(text) >= maxLeagueResult {
			t.Errorf("%s(%s) takes %d bytes, want less than %d", call.tool, call.args, len(text), maxLeagueResult)
		}
		var compact json.RawMessage
		if err := json.Unmarshal([]byte(text), &compact); err != nil {
			t.Errorf("%s: %v", call.tool, err)
		}
		if encoded, err := json.Marshal(compact); err != nil || len(encoded) != len(text) {
			t.Errorf("%s(%s) has %d bytes of layout, want none (%v)", call.tool, call.args, len(text)-len(encoded), err)
		}
	}
}

func TestIntegration_EvaluateLeagueForOneTeamOrFewerPlayers(t *testing.T) {
	server := newFullLeagueServer(t)
	for args, want := range map[string]struct {
		teams, players int
		first          float64
	}{
		``:                               {12, 5, 1},
		`,"top_players":2`:               {12, 2, 1},
		`,"roster_id":7,"top_players":3`: {1, 3, 7},
	} {
		text, failed := callToolOverHTTP(t, server, "evaluate_league", `{"league_id":"lg","superflex":true`+args+`}`)
		var teams []struct {
			RosterID   float64 `json:"roster_id"`
			TopPlayers []any   `json:"top_players"`
		}
		if err := json.Unmarshal([]byte(text), &teams); err != nil || failed || len(teams) != want.teams {
			t.Errorf("%s: %.200s (%v), want %d teams", args, text, err, want.teams)
			continue
		}
		if teams[0].RosterID != want.first || len(teams[0].TopPlayers) != want.players {
			t.Errorf("%s: roster %v with %d players comes first, want %v with %d",
				args, teams[0].RosterID, len(teams[0].TopPlayers), want.first, want.players)
		}
	}
}

// Rosters with their players come in pages, which say how many teams there are: a
// list of the first two would look like the whole league.
func TestIntegration_LeagueRostersWithPlayersComeInPages(t *testing.T) {
	server := newFullLeagueServer(t)
	rosters := func(args string, result any) {
		t.Helper()
		text, failed := callToolOverHTTP(t, server, "get_league_rosters", `{"league_id":"lg","include_players":true,"superflex":true,`+args+`}`)
		if err := json.Unmarshal([]byte(text), result); failed || err != nil {
			t.Fatalf("%s: %.200s (%v)", args, text, err)
		}
	}
	for args, want := range map[string]struct {
		teams []any
		next  any
	}{
		`"offset":0`:              {[]any{1.0, 2.0}, 2.0},
		`"offset":9`:              {[]any{10.0, 11.0}, 11.0},
		`"offset":10`:             {[]any{11.0, 12.0}, nil},
		`"offset":12`:             {[]any{}, nil},
		`"offset":-1,"limit":0`:   {[]any{1.0, 2.0}, 2.0},
		`"offset":11,"limit":500`: {[]any{12.0}, nil},
		`"limit":12`:              {[]any{1.0, 2.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 9.0, 10.0, 11.0, 12.0}, nil},
	} {
		var page map[string]any
		rosters(args, &page)
		items, _ := page["items"].([]any)
		teams := teamsWithPlayers(t, items)
		if !reflect.DeepEqual(teams, want.teams) || page["total"] != 12.0 || page["next_offset"] != want.next {
			t.Errorf("%s: rosters %v of %v, next_offset %v; want %v of 12, %v",
				args, teams, page["total"], page["next_offset"], want.teams, want.next)
		}
	}

	// One roster is no page.
	var one []any
	rosters(`"roster_id":7`, &one)
	if teams := teamsWithPlayers(t, one); !reflect.DeepEqual(teams, []any{7.0}) {
		t.Errorf("roster 7: got %v", teams)
	}
}

// teamsWithPlayers returns the ids of rosters after a check that all of their players
// have a name and a value.
func teamsWithPlayers(t *testing.T, rosters []any) []any {
	t.Helper()
	teams := make([]any, 0, len(rosters))
	for _, entry := range rosters {
		roster, _ := entry.(map[string]any)
		teams = append(teams, roster["roster_id"])
		players, _ := roster["player_details"].([]any)
		if len(players) != bigTeam {
			t.Errorf("roster %v has %d players, want %d", roster["roster_id"], len(players), bigTeam)
		}
		for _, entry := range players {
			if player, _ := entry.(map[string]any); player["full_name"] == nil || player["trade_value"] == nil {
				t.Errorf("roster %v has %v without a name or a value", roster["roster_id"], player)
			}
		}
	}
	return teams
}
