package query

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"

	"ff-engine/internal/sleeper"
)

func TestBuildSearchPlayersQuery(t *testing.T) {
	t.Run("without position wraps OR predicates and binds LIMIT", func(t *testing.T) {
		sql, params := buildSearchPlayersQuery("Mahomes", nil, 0)
		wantWhere := "WHERE (lower(p.full_name) LIKE $1 OR lower(p.search_full_name) LIKE $2 OR lower(p.last_name) LIKE $1)"
		if !strings.Contains(sql, wantWhere) {
			t.Errorf("SQL missing parenthesized OR clause:\n%s", sql)
		}
		if !strings.Contains(sql, "COALESCE(NULLIF(p.team_abbr, ''), p.team, '')") {
			t.Errorf("SQL must coalesce team_abbr and team:\n%s", sql)
		}
		if !strings.Contains(sql, "LIMIT $3") {
			t.Errorf("SQL must bind LIMIT as $3:\n%s", sql)
		}
		if !slices.Equal(params, []any{"%mahomes%", "%mahomes%", 25}) {
			t.Errorf("params = %#v, want [%%mahomes%% %%mahomes%% 25]", params)
		}
	})

	t.Run("other spellings match search_full_name", func(t *testing.T) {
		for query, want := range map[string][]any{
			"AJ Brown":       {"%aj brown%", "%ajbrown%", 25},
			" Ja'Marr Chase": {"%ja'marr chase%", "%jamarrchase%", 25},
			"--":             {"%--%", "%--%", 25}, // nothing left to compare: must not match everyone
		} {
			if _, params := buildSearchPlayersQuery(query, nil, 0); !slices.Equal(params, want) {
				t.Errorf("%q: params = %#v, want %#v", query, params, want)
			}
		}
	})

	t.Run("with position applies filter across all OR branches", func(t *testing.T) {
		pos := "QB"
		sql, params := buildSearchPlayersQuery("Allen", &pos, 10)
		want := "WHERE (lower(p.full_name) LIKE $1 OR lower(p.search_full_name) LIKE $2 OR lower(p.last_name) LIKE $1)" +
			" AND p.position = $3 ORDER BY p.active DESC, r.trade_value DESC NULLS LAST, r.player_id IS NULL, p.sleeper_player_id LIMIT $4"
		if !strings.Contains(sql, want) {
			t.Errorf("SQL mismatch:\ngot:  %s\nwant substring: %s", sql, want)
		}
		if !slices.Equal(params, []any{"%allen%", "%allen%", "QB", 10}) {
			t.Errorf("params = %#v, want [%%allen%% %%allen%% QB 10]", params)
		}
	})
}

func TestBuildFreeAgentsQueryFiltersOwnedPlayers(t *testing.T) {
	owned := []string{"1001", "1002", "1003"}
	pos := "RB"
	sql, params := buildFreeAgentsQuery(valueSource{name: srcFantasyCalc, market: 2, superflex: true}, owned, &pos, 15, 0)

	if !strings.Contains(sql, "COALESCE(NULLIF(p.team_abbr, ''), p.team, '')") {
		t.Errorf("SQL must coalesce team_abbr and team:\n%s", sql)
	}
	if !strings.Contains(sql, "WHERE r.source = $1 AND r.market = $2") {
		t.Errorf("SQL missing the value source:\n%s", sql)
	}
	if !strings.Contains(sql, "AND p.position = $3") {
		t.Errorf("SQL missing position filter:\n%s", sql)
	}
	ownedIdx := strings.Index(sql, "AND NOT (p.sleeper_player_id = ANY($4))")
	limitIdx := strings.Index(sql, "ORDER BY r.trade_value DESC NULLS LAST, p.sleeper_player_id LIMIT $5 OFFSET $6")
	if ownedIdx < 0 || limitIdx < 0 || ownedIdx >= limitIdx {
		t.Errorf("owned filter must appear before ORDER BY / LIMIT:\n%s", sql)
	}
	if len(params) != 6 {
		t.Fatalf("len(params) = %d, want 6 (%#v)", len(params), params)
	}
	if !slices.Equal(params[:3], []any{srcFantasyCalc, 2, "RB"}) || params[4] != 15 || params[5] != 0 {
		t.Errorf("params = %#v, want FantasyCalc market 2, RB, the limit 15 and the offset 0", params)
	}
	gotOwned, ok := params[3].([]string)
	if !ok || !slices.Equal(gotOwned, owned) {
		t.Errorf("owned param = %#v, want %#v", params[3], owned)
	}
}

func TestBuildFreeAgentsQueryEmptyOwnedAndSuperflex(t *testing.T) {
	sql, params := buildFreeAgentsQuery(valueSource{name: srcDynastyDaddy, market: 14, superflex: true}, nil, nil, 0, 0)
	if strings.Contains(sql, "ANY(") {
		t.Errorf("empty owned list should not add ANY filter:\n%s", sql)
	}
	if !strings.Contains(sql, "ORDER BY r.sf_trade_value DESC NULLS LAST, p.sleeper_player_id LIMIT $3 OFFSET $4") {
		t.Errorf("superflex query must order by sf_trade_value and bind LIMIT $3:\n%s", sql)
	}
	if !slices.Equal(params, []any{srcDynastyDaddy, 14, 15, 0}) {
		t.Errorf("params = %#v, want the source and [15 0]", params)
	}
}

func TestCollectOwnedPlayerIDs(t *testing.T) {
	rosters := []sleeper.Roster{
		{Players: []string{"p1", "p2", ""}, Taxi: []string{"p3"}, Reserve: []string{"p4"}},
		{Players: []string{"p2", "p5"}, Taxi: []string{"p3"}},
	}
	got := collectOwnedPlayerIDs(rosters)
	want := []string{"p1", "p2", "p3", "p4", "p5"}
	if !slices.Equal(got, want) {
		t.Errorf("collectOwnedPlayerIDs = %v, want %v", got, want)
	}
}

func TestPlayerProfile(t *testing.T) {
	full := playerRow{
		id: "4046", fullName: new("Patrick Mahomes"), position: new("QB"), team: new("KC"), status: new("Active"),
		depthChart: new("QB"), injuryStatus: new("Questionable"), injuryBodyPart: new("Ankle"),
		injuryNotes: new("Limited in practice"), active: true, age: new(30),
		yearsExp: new(0), // a rookie's 0 must still be there
	}
	assertSameJSON(t, "full profile", full.profile(), map[string]any{
		colPlayerID:            "4046",
		colFullName:            "Patrick Mahomes",
		colPosition:            "QB",
		colTeam:                "KC",
		"active":               true,
		"status":               "Active",
		"age":                  30,
		"years_exp":            0,
		"depth_chart_position": "QB",
		"injury_status":        "Questionable",
		"injury_body_part":     "Ankle",
		"injury_notes":         "Limited in practice",
	})

	// What Sleeper does not say is left out, but a player without an injury says so.
	for _, status := range []*string{nil, new("")} {
		minimal := playerRow{id: "9999", injuryStatus: status, injuryNotes: new("")}
		assertSameJSON(t, "minimal profile", minimal.profile(), map[string]any{
			colPlayerID: "9999", colFullName: "", colPosition: "", colTeam: "", "active": false, "injury_status": nil,
		})
	}
}

func assertSQLContains(t *testing.T, sql string, fragments ...string) {
	t.Helper()
	for _, frag := range fragments {
		if !strings.Contains(sql, frag) {
			t.Errorf("expected SQL to contain %q, got:\n%s", frag, sql)
		}
	}
}

func assertIntParam(t *testing.T, params []any, idx, want int) {
	t.Helper()
	if got, ok := params[idx].(int); !ok || got != want {
		t.Fatalf("params[%d] = %#v, want %d", idx, params[idx], want)
	}
}

func assertTimeParam(t *testing.T, params []any, idx int, want time.Time) {
	t.Helper()
	if got, ok := params[idx].(time.Time); !ok || !got.Equal(want) {
		t.Fatalf("params[%d] = %#v, want %s", idx, params[idx], want)
	}
}

func TestBuildSearchNewsQuery_DefaultsUseInnerHNSWKNN(t *testing.T) {
	vec := pgvector.NewVector([]float32{0.1, 0.2, 0.3})
	since := time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC)
	sql, params := buildSearchNewsQuery(vec, 0, since, false, false)

	assertSQLContains(t, sql,
		"WITH nearest_chunks AS",
		"WHERE nc.embedding IS NOT NULL",
		"ORDER BY nc.embedding <=> $1::vector ASC",
		"LIMIT $2",
		"SELECT DISTINCT ON (ni.id)",
		"COALESCE(ni.published_at, ni.fetched_at) >= $3",
		"ORDER BY ni.id, nc.distance ASC",
		"ORDER BY similarity DESC LIMIT $4",
	)
	if strings.Contains(sql, "ni.is_relevant = true") {
		t.Fatalf("unexpected relevant filter when relevantOnly is false:\n%s", sql)
	}
	if len(params) != 4 {
		t.Fatalf("want 4 params, got %d: %v", len(params), params)
	}
	assertIntParam(t, params, 1, searchNewsMinOverfetchRows)
	assertTimeParam(t, params, 2, since)
	assertIntParam(t, params, 3, searchNewsDefaultLimit)
}

func TestBuildSearchNewsQuery_ScalesOverfetchAndAppliesFilters(t *testing.T) {
	vec := pgvector.NewVector([]float32{0.1, 0.2, 0.3})
	since := time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC)
	sql, params := buildSearchNewsQuery(vec, 25, since, true, false)

	assertSQLContains(t, sql,
		"COALESCE(ni.published_at, ni.fetched_at) >= $3",
		"AND ni.is_relevant = true",
		"ORDER BY similarity DESC LIMIT $4",
	)
	if len(params) != 4 {
		t.Fatalf("want 4 params, got %d: %v", len(params), params)
	}
	assertIntParam(t, params, 1, 150)
	assertTimeParam(t, params, 2, since)
	assertIntParam(t, params, 3, 25)
}

func TestBuildSearchNewsQuery_ExactCoversEveryChunk(t *testing.T) {
	vec := pgvector.NewVector([]float32{0.1, 0.2, 0.3})
	since := time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC)
	sql, params := buildSearchNewsQuery(vec, 25, since, true, true)

	assertSQLContains(t, sql,
		"WITH nearest_chunks AS",
		"COALESCE(ni.published_at, ni.fetched_at) >= $2",
		"AND ni.is_relevant = true",
		"ORDER BY similarity DESC LIMIT $3",
	)
	if got := strings.Count(sql, "LIMIT"); got != 1 {
		t.Fatalf("exact search must not limit the chunks it looks at, got %d LIMIT clauses:\n%s", got, sql)
	}
	if len(params) != 3 {
		t.Fatalf("want 3 params, got %d: %v", len(params), params)
	}
	assertTimeParam(t, params, 1, since)
	assertIntParam(t, params, 2, 25)
}

var errSearch = errors.New("search failed")

func TestSearchIndexThenExact(t *testing.T) {
	const limit = 3
	tests := []struct {
		name      string
		indexRows int
		err       error
		wantExact []bool // the exact argument of each search that must run
		wantRows  int
	}{
		{"full result needs no second search", limit, nil, []bool{false}, limit},
		{"short result is searched again exactly", 1, nil, []bool{false, true}, limit},
		{"empty result is searched again exactly", 0, nil, []bool{false, true}, limit},
		{"error is returned", 0, errSearch, []bool{false}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var searches []bool
			rows, err := searchIndexThenExact(limit, func(exact bool) ([]map[string]any, error) {
				searches = append(searches, exact)
				if exact {
					return make([]map[string]any, limit), nil
				}
				return make([]map[string]any, tt.indexRows), tt.err
			})
			if !errors.Is(err, tt.err) || len(rows) != tt.wantRows {
				t.Fatalf("got %d rows, err = %v, want %d rows, err = %v", len(rows), err, tt.wantRows, tt.err)
			}
			if !slices.Equal(searches, tt.wantExact) {
				t.Fatalf("searches (exact) = %v, want %v", searches, tt.wantExact)
			}
		})
	}
}
