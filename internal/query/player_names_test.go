package query

import (
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
)

// newNamedPlayers stores players as Sleeper has them: search_full_name without
// punctuation and accents, a suffix for some players only, namesakes, and players
// who retired long ago.
func newNamedPlayers(t *testing.T) *db.Pool {
	t.Helper()
	pool := dbtest.Migrated(t)
	for _, p := range []struct {
		id, name, search, position, team string
		active                           bool
		value                            int // Dynasty Daddy's, 0 for a player it doesn't list
	}{
		{"4034", "Christian McCaffrey", "christianmccaffrey", "RB", "SF", true, 5000},
		{"11610", "Luke McCaffrey", "lukemccaffrey", "WR", "WAS", true, 1200},
		{"90", "Ed McCaffrey", "edmccaffrey", "WR", "", false, 0},
		{"13524", "Justin Jefferson", "justinjefferson", "LB", "CLE", true, 0},
		{"6794", "Justin Jefferson", "justinjefferson", "WR", "MIN", true, 8000},
		{"91", "Marvin Harrison", "marvinharrison", "WR", "", false, 0},
		{"11628", "Marvin Harrison", "marvinharrison", "WR", "ARI", true, 4000},
		{"8138", "James Cook III", "jamescookiii", "RB", "BUF", true, 5100},
		{"4607", "Michael Carter", "michaelcarter", "RB", "ARI", true, 300},
		{"7600", "Michael Carter II", "michaelcarterii", "CB", "PHI", true, 0},
		{"7564", "Ja'Marr Chase", "jamarrchase", "WR", "CIN", true, 9000},
		{"5859", "A.J. Brown", "ajbrown", "WR", "PHI", true, 3500},
		{"7547", "Amon-Ra St. Brown", "amonrastbrown", "WR", "DET", true, 7000},
		{"12500", "Trebor Peña", "treborpena", "WR", "JAX", true, 0},
		{"4984", "Josh Allen", "joshallen", "QB", "BUF", true, 9100},
		{"8155", "Breece Hall", "breecehall", "RB", "NYJ", true, 4500},
	} {
		dbtest.Exec(t, pool, `
			WITH p AS (
				INSERT INTO player (sleeper_player_id, full_name, search_full_name, position, team_abbr, active)
				VALUES ($1, $2, $3, $4, $5, $6) RETURNING id
			)
			INSERT INTO player_ranking (player_id, source, market, trade_value, sf_trade_value, snapshot_date)
			SELECT id, 'Dynasty Daddy', 14, $7::int, $7::int, CURRENT_DATE FROM p WHERE $7::int > 0`,
			p.id, p.name, p.search, p.position, p.team, p.active, p.value)
	}
	dbtest.Exec(t, pool, `INSERT INTO player (sleeper_player_id, first_name, last_name, position, active)
		VALUES ('SF', 'San Francisco', '49ers', 'DEF', true)`)
	return pool
}

// candidateIDs returns the players that an ambiguous name could stand for.
func candidateIDs(player map[string]any) []string {
	candidates, _ := player["candidates"].([]map[string]any)
	return values(candidates, colPlayerID)
}

func TestIntegration_GetPlayerByName(t *testing.T) {
	s := New(newNamedPlayers(t), nil, nil)
	for ref, want := range map[string]string{
		"4034":                  "4034",
		"Christian McCaffrey":   "4034",
		" christian mccaffrey ": "4034",
		"JaMarr Chase":          "7564", // however it is punctuated
		"AJ Brown":              "5859",
		"Amon Ra St Brown":      "7547",
		"Trebor Peña":           "12500",
		"Trebor Pena":           "12500",
		"Marvin Harrison":       "11628", // his father retired
		"Marvin Harrison Jr.":   "11628", // Sleeper leaves this suffix out, and has the next one
		"James Cook":            "8138",
		"Michael Carter":        "4607", // the other one is Michael Carter II
		"Michael Carter II":     "7600",
		"San Francisco 49ers":   "SF",
		"SF":                    "SF",
		"Breece":                "8155",
		"hall":                  "8155", // not in "joshallen"
		"Jamarr":                "7564",
	} {
		player, err := s.GetPlayer(t.Context(), ref)
		if err != nil || player[colPlayerID] != want {
			t.Errorf("%q: got %v with error %v, want player %s", ref, player, err, want)
		}
	}
}

func TestIntegration_GetPlayerWithAnUnclearName(t *testing.T) {
	s := New(newNamedPlayers(t), nil, nil)
	// The most valuable first, and nobody who retired.
	for ref, want := range map[string][]string{
		"Justin Jefferson": {"6794", "13524"},
		"McCaffrey":        {"4034", "11610"},
		"brown":            {"7547", "5859"},
	} {
		player, err := s.GetPlayer(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		if got := candidateIDs(player); player[colName] != ref || player[statusFound] != false || !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want the candidates %v", ref, player, want)
		}
	}
	player, err := s.GetPlayer(t.Context(), "Nobody Known")
	if err == nil || !strings.Contains(err.Error(), `"Nobody Known"`) {
		t.Errorf("unknown name: got %v with error %v, want an error with the name", player, err)
	}
}

// The profiles come back in the order asked, whether by id or by name.
func TestIntegration_GetPlayersByIDAndName(t *testing.T) {
	s := New(newNamedPlayers(t), nil, nil)
	got, err := s.GetPlayers(t.Context(), []string{"Josh Allen", "4034", "Justin Jefferson", "Nobody Known", "999", "hall"})
	if err != nil {
		t.Fatal(err)
	}
	if ids := values(got, colPlayerID); !slices.Equal(ids, []string{"4984", "4034", "<nil>", "<nil>", "999", "8155"}) {
		t.Errorf("got players %v", ids)
	}
	if ids := candidateIDs(got[2]); got[2][statusFound] != false || !slices.Equal(ids, []string{"6794", "13524"}) {
		t.Errorf("ambiguous name: got %v, want both players", got[2])
	}
	assertSameJSON(t, "unknown name", got[3], map[string]any{"name": "Nobody Known", "found": false})
	assertSameJSON(t, "unknown id", got[4], map[string]any{"player_id": "999", "found": false})
}

// A name that many players have a part of returns the ones that matter.
func TestIntegration_UnclearNameHasFewCandidates(t *testing.T) {
	pool := newNamedPlayers(t)
	dbtest.Exec(t, pool, `
		INSERT INTO player (sleeper_player_id, full_name, search_full_name, position, active)
		SELECT (20000 + n)::text, 'Chase Number' || n, 'chasenumber' || n, 'OL', true FROM generate_series(1, 50) AS n`)
	player, err := New(pool, nil, nil).GetPlayer(t.Context(), "chase")
	if err != nil {
		t.Fatal(err)
	}
	if ids := candidateIDs(player); len(ids) != 10 || ids[0] != "7564" {
		t.Errorf("got the candidates %v, want 10 with Ja'Marr Chase first", ids)
	}
}

func TestIntegration_GetPlayerNewsByName(t *testing.T) {
	pool := newNamedPlayers(t)
	dbtest.Exec(t, pool, `INSERT INTO news_item (source_id, title, published_at)
		SELECT id, 'AJ Brown sits', now() FROM source ORDER BY name LIMIT 1`)
	got, err := New(pool, nil, nil).GetPlayerNews(t.Context(), []string{"A.J. Brown", "McCaffrey", "5859"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []map[string]any{got[0], got[2]} {
		if items, _ := entry["items"].([]map[string]any); entry[colPlayerID] != "5859" || len(items) != 1 {
			t.Errorf("got %v, want the article about A.J. Brown", entry)
		}
	}
	if ids := candidateIDs(got[1]); !slices.Equal(ids, []string{"4034", "11610"}) {
		t.Errorf("ambiguous name: got %v, want both players", got[1])
	}
}

// Dynasty Daddy lists many players without a value. They matter more than those it does not
// list, who mostly are defenders and linemen.
func TestIntegration_ListedPlayersWithoutAValueComeFirst(t *testing.T) {
	pool := newNamedPlayers(t)
	dbtest.Exec(t, pool, `
		WITH p AS (
			INSERT INTO player (sleeper_player_id, full_name, search_full_name, position, active) VALUES
				('4844', 'Elijah Mitchell', 'elijahmitchell', 'CB', true), ('7561', 'Elijah Mitchell', 'elijahmitchell', 'RB', true)
			RETURNING id, sleeper_player_id
		)
		INSERT INTO player_ranking (player_id) SELECT id FROM p WHERE sleeper_player_id = '7561'`)
	s := New(pool, nil, nil)

	trade, err := s.EvaluateTrade(t.Context(), []string{"Elijah Mitchell"}, []string{"Josh Allen"}, "", new(true))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "give", trade["give"], []map[string]any{{
		"player_id": "7561", "full_name": "Elijah Mitchell", "position": "RB", "team": "", "found": true,
	}})
	if delta, ok := trade["value_delta"]; ok {
		t.Errorf("the trade has the difference %v, want none without a value", delta)
	}

	player, err := s.GetPlayer(t.Context(), "Elijah Mitchell")
	if err != nil {
		t.Fatal(err)
	}
	if ids := candidateIDs(player); !slices.Equal(ids, []string{"7561", "4844"}) {
		t.Errorf("get_player: the candidates are %v, want the listed one first", ids)
	}
	found, err := s.SearchPlayers(t.Context(), "mitchell", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if ids := values(found, colPlayerID); !slices.Equal(ids, []string{"7561"}) {
		t.Errorf("search_players: the first is %v, want the listed one", ids)
	}
}

func TestIntegration_TradeByIDAndName(t *testing.T) {
	s := New(newNamedPlayers(t), nil, nil)
	trade := func(give, get string) map[string]any {
		t.Helper()
		got, err := s.EvaluateTrade(t.Context(), []string{give}, []string{get}, "", new(true))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Of the two called Justin Jefferson, one has a trade value.
	got := trade("4984", "Justin Jefferson")
	assertSameJSON(t, "give", got["give"], []map[string]any{{
		"player_id": "4984", "full_name": "Josh Allen", "position": "QB", "team": "BUF", "trade_value": 9100, "found": true,
	}})
	assertSameJSON(t, "get", got["get"], []map[string]any{{
		"player_id": "6794", "full_name": "Justin Jefferson", "position": "WR", "team": "MIN", "trade_value": 8000, "found": true,
	}})
	if got["value_delta"] != 1100 {
		t.Errorf("value_delta = %v, want 1100", got["value_delta"])
	}

	// Two players called Brown have one, so the trade has no verdict yet.
	got = trade("Josh Allen", "Brown")
	get, _ := got["get"].([]map[string]any)
	candidates, _ := get[0]["candidates"].([]map[string]any)
	if ids := candidateIDs(get[0]); get[0][statusFound] != false || !slices.Equal(ids, []string{"7547", "5859"}) ||
		candidates[0][colTradeValue] != 7000 || candidates[1][colTradeValue] != 3500 {
		t.Errorf("ambiguous name: got %v, want both players with their values", get[0])
	}
	if delta, ok := got["value_delta"]; ok || !strings.HasPrefix(strField(got, "recommendation"), "incomplete") {
		t.Errorf("got the difference %v and %q, want an incomplete trade", delta, got["recommendation"])
	}

	// Players nobody has a value for.
	assertSameJSON(t, "without a value", trade("Josh Allen", "Trebor Peña")["get"], []map[string]any{{
		"player_id": "12500", "full_name": "Trebor Peña", "position": "WR", "team": "JAX", "found": true,
	}})
	assertSameJSON(t, "unknown id", trade("Josh Allen", "999")["get"], []map[string]any{{"name": "999", "found": false}})
	assertSameJSON(t, "unknown name", trade("Josh Allen", "Nobody Known")["get"], []map[string]any{{"name": "Nobody Known", "found": false}})
}
