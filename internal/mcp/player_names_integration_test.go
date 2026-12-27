package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// newNamesServer returns a server that knows one Josh Allen and two players called
// Justin Jefferson, and a function that tells whom its last stats request was for.
func newNamesServer(t *testing.T) (*Server, func() string) {
	t.Helper()
	pool := dbtest.Migrated(t)
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, search_full_name, position, team_abbr, active) VALUES
			('4984', 'Josh Allen', 'joshallen', 'QB', 'BUF', true),
			('6794', 'Justin Jefferson', 'justinjefferson', 'WR', 'MIN', true),
			('13524', 'Justin Jefferson', 'justinjefferson', 'LB', 'CLE', true)`)
	var asked string
	stats := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		asked, _ = req.Variables["player_id"].(string)
		_, _ = io.WriteString(w, `{"data":{"stats":[]}}`)
	}))
	t.Cleanup(stats.Close)
	svc := query.New(pool, nil, nil)
	svc.SetSleeperGraphQL(sleeper.NewGraphQL(stats.URL, ""))
	return New(":0", svc, &Config{}), func() string { return asked }
}

// The tools about one player take the name from the question, so nobody has to look
// up an id first.
func TestIntegration_PlayerToolsTakeNames(t *testing.T) {
	server, statsFor := newNamesServer(t)
	for _, name := range []string{"get_player", "leaguemate_overlap", "player_trade_value", "sleeper_player_stats"} {
		byID, failed := callToolOverHTTP(t, server, name, `{"player_id":"4984","season":"2026"}`)
		if failed {
			t.Fatalf("%s: %s", name, byID)
		}
		if byName, _ := callToolOverHTTP(t, server, name, `{"player_id":"Josh Allen","season":"2026"}`); byName != byID {
			t.Errorf("%s by name: got %s, want %s", name, byName, byID)
		}

		text, failed := callToolOverHTTP(t, server, name, `{"player_id":"Justin Jefferson","season":"2026"}`)
		var unclear struct {
			Name       string           `json:"name"`
			Candidates []map[string]any `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(text), &unclear); err != nil || failed {
			t.Fatalf("%s: got %s (error: %v)", name, text, failed)
		}
		if unclear.Name != "Justin Jefferson" || len(unclear.Candidates) != 2 {
			t.Errorf("%s: got %s, want both players", name, text)
		}
		if text, failed := callToolOverHTTP(t, server, name, `{"player_id":"Nobody Known","season":"2026"}`); !failed {
			t.Errorf("%s: got %s, want an error for a name that nobody has", name, text)
		}
	}
	if asked := statsFor(); asked != "4984" {
		t.Errorf("asked for the stats of %q, want 4984 only", asked)
	}

	// The player table has the NFL only: a name from another sport must not become the
	// id of a football player.
	callToolOverHTTP(t, server, "sleeper_player_stats", `{"player_id":"Josh Allen","sport":"nba","season":"2026"}`)
	if asked := statsFor(); asked != "Josh Allen" {
		t.Errorf("asked for the NBA stats of %q, want the argument as it was", asked)
	}
}
