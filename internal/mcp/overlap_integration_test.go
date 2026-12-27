package mcp

import (
	"encoding/json"
	"testing"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/query"
)

// 0 lists every owner, so it must not pass for a limit that was left out.
func TestIntegration_OverlapLimit(t *testing.T) {
	pool := dbtest.Migrated(t)
	for _, sql := range []string{
		`INSERT INTO sleeper_user (user_id, username) SELECT 'u' || n, 'user' || n FROM generate_series(1, 25) n`,
		`INSERT INTO league (league_id, name) SELECT 'l' || n, 'Away ' || n FROM generate_series(1, 25) n`,
		`INSERT INTO league_manager (league_id, user_id, roster_id) SELECT 'l' || n, 'u' || n, 1 FROM generate_series(1, 25) n`,
		`INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id)
			SELECT league_id, roster_id, '4984' FROM league_manager`,
	} {
		dbtest.Exec(t, pool, sql)
	}
	s := New(":0", query.New(pool, nil, nil), &Config{})
	for args, want := range map[string]int{
		`{"player_id":"4984"}`:           20,
		`{"player_id":"4984","limit":2}`: 2,
		`{"player_id":"4984","limit":0}`: 25,
	} {
		text, failed := callToolOverHTTP(t, s, "leaguemate_overlap", args)
		var overlap struct {
			Owners []any `json:"owners"`
		}
		if err := json.Unmarshal([]byte(text), &overlap); err != nil || failed || len(overlap.Owners) != want {
			t.Errorf("%s: got %d owners (%v), want %d", args, len(overlap.Owners), err, want)
		}
	}
}
