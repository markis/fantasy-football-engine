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

// bigTeam is a dynasty team of 31: 10 starters, 14 on the bench, 4 on the taxi
// squad and 3 on reserve. Every third player has an injury designation.
const bigTeam = 31

func jsonIDs(from, to int) string {
	ids := make([]string, 0, to-from)
	for id := from; id < to; id++ {
		ids = append(ids, fmt.Sprintf(`"%d"`, 4000+id))
	}
	return "[" + strings.Join(ids, ",") + "]"
}

// serveBigTeam answers as the Sleeper API does for a league in which user "me"
// has the big team and plays bob in week 16.
func serveBigTeam(t *testing.T) string {
	t.Helper()
	points := make([]string, bigTeam)
	for id := range points {
		points[id] = fmt.Sprintf(`"%d":%d.25`, 4000+id, id)
	}
	answers := map[string]string{
		"/state/nfl":       `{"week":16,"season":"2026","season_type":"regular"}`,
		"/league/lg/users": `[{"user_id":"me","display_name":"me"},{"user_id":"bob","display_name":"bob"}]`,
		"/league/lg/rosters": `[{"roster_id":1,"owner_id":"me","players":` + jsonIDs(0, bigTeam) + `,"starters":` + jsonIDs(0, 10) +
			`,"taxi":` + jsonIDs(24, 28) + `,"reserve":` + jsonIDs(28, bigTeam) + `,"settings":{"wins":11,"losses":4,"ties":0}},
			{"roster_id":2,"owner_id":"bob","players":["9"],"settings":{"wins":8,"losses":7,"ties":0}}]`,
		"/league/lg/matchups/16": `[{"roster_id":1,"matchup_id":1,"points":45,"players":` + jsonIDs(0, bigTeam) +
			`,"starters":` + jsonIDs(0, 10) + `,"players_points":{` + strings.Join(points, ",") + `}},
			{"roster_id":2,"matchup_id":1,"points":40.5,"players":["9"]}]`,
		"/league/lg/matchups/3": `[{"roster_id":2,"points":77,"players":["9"]}]`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok {
			t.Errorf("asked Sleeper for %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// The question "how does my team look this week" takes one call, with nothing
// left to look up.
func TestIntegration_LineupTakesOneCall(t *testing.T) {
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, position, team_abbr, injury_status, active)
		SELECT (4000 + n)::text, 'Christopher Longlastname-' || n, 'WR', 'SEA', CASE WHEN n % 3 = 0 THEN 'Questionable' END, true
		FROM generate_series(0, $1) AS n`, bigTeam-1)
	server := New(":0", query.New(pool, nil, sleeper.New(serveBigTeam(t))), &Config{DefaultUserID: "me"})

	text, failed := callToolOverHTTP(t, server, "get_lineup", `{"league_id":"lg"}`)
	if failed {
		t.Fatal(text)
	}
	if size := len(text); size >= 10*1024 {
		t.Errorf("the lineup of %d players takes %d bytes, want less than 10 KB", bigTeam, size)
	}
	var lineup map[string]any
	if err := json.Unmarshal([]byte(text), &lineup); err != nil {
		t.Fatal(err)
	}
	players, _ := lineup["players"].([]any)
	delete(lineup, "players")
	want := map[string]any{
		"league_id": "lg", "week": 16.0, "user_id": "me", "display_name": "me", "roster_id": 1.0, "record": "11-4", "points": 45.0,
		"opponent": map[string]any{"user_id": "bob", "display_name": "bob", "roster_id": 2.0, "record": "8-7", "points": 40.5},
	}
	if !reflect.DeepEqual(lineup, want) {
		t.Errorf("team = %v, want %v", lineup, want)
	}
	checkBigTeam(t, players)
}

func TestIntegration_LineupOfAnotherUserAndWeek(t *testing.T) {
	server := New(":0", query.New(dbtest.Migrated(t), nil, sleeper.New(serveBigTeam(t))), &Config{DefaultUserID: "me"})
	text, failed := callToolOverHTTP(t, server, "get_lineup", `{"league_id":"lg","user_id":"bob","week":3}`)
	var lineup map[string]any
	if err := json.Unmarshal([]byte(text), &lineup); err != nil || failed {
		t.Fatalf("%s (%v)", text, err)
	}
	if lineup["user_id"] != "bob" || lineup["week"] != 3.0 || lineup["points"] != 77.0 {
		t.Errorf("got %s, want the 77 points of bob in week 3", text)
	}
}

// checkBigTeam checks that every player of the big team has a name, a slot and
// points, and that the injured ones say so.
func checkBigTeam(t *testing.T, players []any) {
	t.Helper()
	slots := map[any]int{}
	injured := 0
	for _, entry := range players {
		player, _ := entry.(map[string]any)
		slots[player["slot"]]++
		if player["injury_status"] == "Questionable" {
			injured++
		}
		name, _ := player["full_name"].(string)
		if _, hasPoints := player["points"].(float64); !hasPoints || !strings.HasPrefix(name, "Christopher Longlastname-") {
			t.Errorf("player %v lacks a name or points", player)
		}
	}
	if want := map[any]int{"starter": 10, "bench": 14, "taxi": 4, "reserve": 3}; !reflect.DeepEqual(slots, want) || injured != 11 {
		t.Errorf("slots = %v with %d injured, want %v with 11", slots, injured, want)
	}
}
