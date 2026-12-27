package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// The league of the contention audit: 12 teams of 25 players, who are 21 to 32.
// Team 1 has the most value and team 12 the least.
const (
	auditTeams   = 12
	auditPlayers = 25
)

func newAuditServer(t *testing.T, userID string) *Server {
	t.Helper()
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, `
		WITH p AS (
			INSERT INTO player (sleeper_player_id, full_name, position, age, active)
			SELECT (team * 100 + n)::text, 'Player ' || n || ' of ' || team,
				(ARRAY['QB', 'RB', 'WR', 'TE'])[1 + n % 4], 21 + n % 12, true
			FROM generate_series(1, $1) AS team, generate_series(0, $2 - 1) AS n
			RETURNING id, sleeper_player_id::int / 100 AS team, sleeper_player_id::int % 100 AS n
		)
		INSERT INTO player_ranking (player_id, source, market, trade_value, sf_trade_value, snapshot_date)
		SELECT id, 'Dynasty Daddy', 14, 0, (13 - team) * 100 + n, CURRENT_DATE FROM p`, auditTeams, auditPlayers)
	rosters := make([]string, auditTeams)
	for i := range rosters {
		ids := make([]string, auditPlayers)
		for n := range ids {
			ids[n] = fmt.Sprintf(`"%d"`, (i+1)*100+n)
		}
		rosters[i] = fmt.Sprintf(`{"roster_id":%d,"owner_id":"u%[1]d","players":[%s]}`, i+1, strings.Join(ids, ","))
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "["+strings.Join(rosters, ",")+"]")
	}))
	t.Cleanup(api.Close)
	return New(":0", query.New(pool, nil, sleeper.New(api.URL)), &Config{DefaultUserID: userID})
}

// A contention audit takes one call: the zone, the value by position and the age
// bands are in the result, and add up to the team's value.
func TestIntegration_ContentionAuditTakesOneCall(t *testing.T) {
	server := newAuditServer(t, "u4")
	text, failed := callToolOverHTTP(t, server, "evaluate_roster", `{"league_id":"lg","superflex":true}`)
	if failed {
		t.Fatal(text)
	}
	var team map[string]any
	if err := json.Unmarshal([]byte(text), &team); err != nil {
		t.Fatal(err)
	}

	const total = 900.0*auditPlayers + 300
	for field, want := range map[string]any{
		"zone": "CONTENDER", "win_now": total, "total_value": total, "win_now_rank": 4.0, "future_rank": 4.0, "teams": 12.0,
	} {
		if team[field] != want {
			t.Errorf("%s = %v, want %v", field, team[field], want)
		}
	}
	if future, _ := team["future"].(float64); future <= 0 || future >= total {
		t.Errorf("future = %v, want less than %v: some players are old", team["future"], total)
	}

	positions, _ := team["value_by_position"].(map[string]any)
	if got := sumNumbers(positions); len(positions) != 4 || got != total {
		t.Errorf("value by position %v adds up to %v, want %v", positions, got, total)
	}
	values, players := map[string]any{}, map[string]any{}
	bands, _ := team["age_bands"].([]any)
	for _, entry := range bands {
		band, _ := entry.(map[string]any)
		ages, _ := band["ages"].(string)
		values[ages], players[ages] = band["value"], band["players"]
	}
	if len(values) != 4 || sumNumbers(values) != total || sumNumbers(players) != auditPlayers {
		t.Errorf("age bands %v, want them to add up to %v and %d players", bands, total, auditPlayers)
	}
}

func sumNumbers(fields map[string]any) float64 {
	var sum float64
	for _, value := range fields {
		number, _ := value.(float64)
		sum += number
	}
	return sum
}
