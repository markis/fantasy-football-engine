package query

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ff-engine/internal/sleeper"
)

// lineupLeague holds the answers of the Sleeper API for league "lg" in week 16,
// by path. Teams 1 and 2 play each other, and team 3 has a bye.
func lineupLeague() map[string]string {
	return map[string]string{
		"/state/nfl": `{"week":16,"season":"2026","season_type":"regular"}`,
		"/league/lg/users": `[
			{"user_id":"u1","display_name":"alice","metadata":{"team_name":"Alice's Aces"}},
			{"user_id":"u2","display_name":"bob","metadata":{}},
			{"user_id":"u9","display_name":"cody"}]`,
		"/league/lg/rosters": `[
			{"roster_id":1,"owner_id":"u1","co_owners":["u9"],"players":["10","11","12","13","14","KC"],
			 "starters":["10","0","KC"],"taxi":["13"],"reserve":["14"],"settings":{"wins":9,"losses":5,"ties":0}},
			{"roster_id":2,"owner_id":"u2","players":["20"],"starters":["20"],
			 "settings":{"wins":7,"losses":6,"ties":1},"metadata":{"team_name":"Bob's Burgers"}},
			{"roster_id":3,"owner_id":"u3","players":["30"],"starters":["30"]}]`,
		"/league/lg/matchups/16": `[
			{"roster_id":1,"matchup_id":4,"points":34.5,"players":["10","11","12","13","14","KC"],"starters":["10","0","KC"],
			 "players_points":{"10":24.1,"11":3,"KC":10.4,"14":0}},
			{"roster_id":3,"matchup_id":null,"points":12,"players":["30"],"starters":["30"],"players_points":{"30":12}},
			{"roster_id":2,"matchup_id":4,"points":88.2,"custom_points":90,"players":["20"],"starters":["20"]}]`,
		"/league/lg/matchups/3": `[
			{"roster_id":1,"matchup_id":1,"points":101.5,"players":["10","11"],"starters":["11"],"players_points":{"10":8,"11":19.5}}]`,
		"/league/lg/matchups/17": `[]`,
	}
}

// newLineupService returns a service on the given Sleeper answers. The player
// table knows every player but 12.
func newLineupService(t *testing.T, answers map[string]string) *Service {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	player := func(id, name, position, team, injury string) []string {
		return []string{id, name, position, team, "Active", "t", "25", "3", position, injury, "NULL", "NULL"}
	}
	pool := newFakePool(t, func(sql string) fakeResult {
		if !strings.Contains(sql, "FROM player p WHERE p.sleeper_player_id = ANY") {
			t.Errorf("unexpected statement: %s", sql)
		}
		return fakeResult{
			types: playerRowTypes,
			rows: [][]string{
				player("10", "Josh Allen", "QB", "BUF", "Questionable"), player("11", "Young Receiver", "WR", "NYJ", "NULL"),
				player("13", "Rookie Back", "RB", "LV", "NULL"), player("14", "Hurt End", "TE", "SF", "Out"),
				player("KC", "Kansas City Chiefs", "DEF", "KC", "NULL"),
			},
		}
	})
	return New(pool, nil, sleeper.New(server.URL))
}

// The matchups of a league name nobody, so the points of each player are for the
// lineup: as ids without names they would double the result.
func TestLeagueMatchupsLeaveOutThePointsOfEachPlayer(t *testing.T) {
	svc := newLineupService(t, lineupLeague())
	matchups, err := svc.GetLeagueMatchups(t.Context(), "lg", 16)
	if err != nil || len(matchups) != 3 {
		t.Fatalf("matchups = %v, %v; want 3", matchups, err)
	}
	assertSameJSON(t, "matchup", matchups[0], json.RawMessage(
		`{"roster_id":1,"matchup_id":4,"points":34.5,"custom_points":null,`+
			`"starters":["10","0","KC"],"players":["10","11","12","13","14","KC"]}`))
	// Sleeper's answer is cached, so the lineup has to find the points in it.
	lineup, err := svc.GetLineup(t.Context(), "lg", "u1", 16)
	if err != nil {
		t.Fatal(err)
	}
	if player := lineup["players"].([]map[string]any)[0]; player[colPoints] != sleeper.FlexFloat(24.1) {
		t.Errorf("the lineup after the matchups has %v, want 24.1 points", player)
	}
}

func TestGetLineup(t *testing.T) {
	svc := newLineupService(t, lineupLeague())
	got, err := svc.GetLineup(t.Context(), "lg", "u1", 0)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetLineup", got, map[string]any{
		"league_id": "lg", "week": 16, "user_id": "u1", "display_name": "alice", "team_name": "Alice's Aces",
		"roster_id": 1, "record": "9-5", "points": 34.5, "empty_starter_slots": 1,
		// A commissioner's points replace the counted ones.
		"opponent": map[string]any{
			"user_id": "u2", "display_name": "bob", "team_name": "Bob's Burgers", "roster_id": 2, "record": "7-6-1", "points": 90,
		},
		// The starters in the order of the lineup, then the others by slot.
		"players": []map[string]any{
			{
				"player_id": "10", "full_name": "Josh Allen", "position": "QB", "team": "BUF",
				"slot": "starter", "injury_status": "Questionable", "points": 24.1,
			},
			// No injury is an answer too: without the field, a model would ask another tool.
			{
				"player_id": "KC", "full_name": "Kansas City Chiefs", "position": "DEF", "team": "KC",
				"slot": "starter", "injury_status": nil, "points": 10.4,
			},
			{
				"player_id": "11", "full_name": "Young Receiver", "position": "WR", "team": "NYJ",
				"slot": "bench", "injury_status": nil, "points": 3,
			},
			{"player_id": "12", "found": false, "slot": "bench"},
			{"player_id": "13", "full_name": "Rookie Back", "position": "RB", "team": "LV", "slot": "taxi", "injury_status": nil},
			// On reserve is where the manager put him, out is what the NFL team reports.
			{
				"player_id": "14", "full_name": "Hurt End", "position": "TE", "team": "SF",
				"slot": "reserve", "injury_status": "Out", "points": 0,
			},
		},
	})
}

func TestGetLineupOfACoManager(t *testing.T) {
	got, err := newLineupService(t, lineupLeague()).GetLineup(t.Context(), "lg", "u9", 16)
	if err != nil {
		t.Fatal(err)
	}
	delete(got, "players")
	delete(got, "opponent")
	assertSameJSON(t, "GetLineup", got, map[string]any{
		"league_id": "lg", "week": 16, "user_id": "u9", "display_name": "cody", "team_name": "Alice's Aces",
		"roster_id": 1, "record": "9-5", "points": 34.5, "empty_starter_slots": 1,
	})
}

// Without a matchup, Sleeper still knows the lineup.
func TestGetLineupWithoutAnOpponent(t *testing.T) {
	svc := newLineupService(t, lineupLeague())
	for name, tt := range map[string]struct {
		userID string
		week   int
		points any
	}{
		"bye":                     {"u3", 16, sleeper.FlexFloat(12)},
		"no matchups in the week": {"u1", 17, nil},
	} {
		got, err := svc.GetLineup(t.Context(), "lg", tt.userID, tt.week)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if opponent, ok := got["opponent"]; !ok || opponent != nil {
			t.Errorf("%s: opponent = %v, want null", name, opponent)
		}
		players, _ := got["players"].([]map[string]any)
		if len(players) == 0 || players[0]["slot"] != "starter" || got["points"] != tt.points {
			t.Errorf("%s: got %v points and players %v, want %v and a starter", name, got["points"], players, tt.points)
		}
	}
}

func TestGetLineupOfAPastWeek(t *testing.T) {
	got, err := newLineupService(t, lineupLeague()).GetLineup(t.Context(), "lg", "u1", 3)
	if err != nil {
		t.Fatal(err)
	}
	players, _ := got["players"].([]map[string]any)
	if len(players) != 2 || players[0]["player_id"] != "11" || players[0]["slot"] != "starter" || players[1]["slot"] != "bench" {
		t.Errorf("players = %v, want those of week 3 with 11 as the starter", players)
	}
	if got["week"] != 3 || got["points"] != sleeper.FlexFloat(101.5) {
		t.Errorf("got week %v with %v points, want week 3 with 101.5", got["week"], got["points"])
	}
}

func TestGetLineupErrors(t *testing.T) {
	without := func(path string) map[string]string {
		answers := lineupLeague()
		delete(answers, path)
		return answers
	}
	for name, tt := range map[string]struct {
		answers map[string]string
		userID  string
		want    string
	}{
		"no roster":          {lineupLeague(), "nobody", "roster not found"},
		"no week":            {without("/state/nfl"), "u1", "current NFL week"},
		"no rosters":         {without("/league/lg/rosters"), "u1", "404"},
		"no users":           {without("/league/lg/users"), "u1", "404"},
		"no answer for week": {without("/league/lg/matchups/16"), "u1", "404"},
	} {
		got, err := newLineupService(t, tt.answers).GetLineup(t.Context(), "lg", tt.userID, 0)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got %v, %v, want an error with %q", name, got, err, tt.want)
		}
	}
}
