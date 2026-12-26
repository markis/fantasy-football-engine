package query

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// pricedPlayers are the values that a tool gave a player on a roster and one
// that nobody has. A tool that shows only one of them leaves the other at 0.
type pricedPlayers struct{ rostered, free int }

// leagueValueTools are the tools that price the players of a league. Each returns
// its result, the part of it that says where the values come from, and the
// values of the two players.
func leagueValueTools(
	ctx context.Context, svc *Service, leagueID string, superflex *bool,
) map[string]func() (map[string]any, pricedPlayers, error) {
	first := func(items []map[string]any, err error) (map[string]any, error) {
		if err != nil || len(items) == 0 {
			return nil, err
		}
		return items[0], nil
	}
	value := func(result map[string]any, list string) int {
		players, _ := result[list].([]map[string]any)
		if len(players) == 0 {
			return 0
		}
		return intField(players[0], colTradeValue)
	}
	return map[string]func() (map[string]any, pricedPlayers, error){
		"GetFreeAgents": func() (map[string]any, pricedPlayers, error) {
			got, err := svc.GetFreeAgents(ctx, leagueID, nil, 5, 0, superflex)
			return got, pricedPlayers{free: value(got, colItems)}, err
		},
		"EvaluateRoster": func() (map[string]any, pricedPlayers, error) {
			got, err := svc.EvaluateRoster(ctx, leagueID, "me", superflex)
			return got, pricedPlayers{rostered: value(got, "roster")}, err
		},
		"EvaluateTrade": func() (map[string]any, pricedPlayers, error) {
			got, err := svc.EvaluateTrade(ctx, []string{"Rostered Back"}, []string{"Free Back"}, leagueID, superflex)
			return got, pricedPlayers{rostered: intField(got, "give_total"), free: intField(got, "get_total")}, err
		},
		"EvaluateLeague": func() (map[string]any, pricedPlayers, error) {
			got, err := first(svc.EvaluateLeague(ctx, leagueID, LeagueEvaluationOptions{Superflex: superflex}))
			return got, pricedPlayers{rostered: value(got, "top_players")}, err
		},
		"GetLeagueRostersWithPlayers": func() (map[string]any, pricedPlayers, error) {
			got, err := first(svc.GetLeagueRostersWithPlayers(ctx, leagueID, 0, superflex))
			return got, pricedPlayers{rostered: value(got, "player_details")}, err
		},
	}
}

// A waiver audit compares a free agent from one tool with a roster player from
// another. That only works if every tool prices the league from the same source,
// and says which one it is.
func TestIntegration_LeagueToolsShareOneValueSource(t *testing.T) {
	pool := dbtest.Migrated(t)
	// The rostered player is worth 1 more than the hundreds of the source, the free one 2.
	dbtest.Exec(t, pool, `
		WITH p AS (
			INSERT INTO player (sleeper_player_id, full_name, position, active)
			VALUES ('1', 'Rostered Back', 'RB', true), ('2', 'Free Back', 'RB', true)
			RETURNING id, sleeper_player_id::int AS n
		)
		INSERT INTO player_ranking (player_id, source, market, trade_value, sf_trade_value, snapshot_date, data_date)
		SELECT p.id, v.source, v.market, v.value + p.n, v.sf_value + p.n, v.synced::date, v.dated::timestamptz
		FROM p, (VALUES
			('FantasyCalc', 1, 100, NULL::int, '2026-12-21', NULL),
			('FantasyCalc', 2, 200, NULL, '2026-12-22', NULL),
			('Dynasty Daddy', 14, 300, 400, '2026-12-24', '2026-12-23T08:02:00Z')
		) AS v (source, market, value, sf_value, synced, dated)`)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := `{"league_id":"9","roster_positions":["QB","RB","SUPER_FLEX"]}`
		if strings.HasSuffix(r.URL.Path, "/rosters") {
			body = `[{"roster_id":1,"owner_id":"me","players":["1"]}]`
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(api.Close)
	svc := New(pool, nil, sleeper.New(api.URL))
	svc.SetLeagueFormats(map[string]models.LeagueFormat{"1qb": {Market: new(1)}, "sf": {Market: new(2), NumQbs: 2}})

	type origin struct{ source, format, asOf string }
	for _, tt := range []struct {
		name, leagueID string
		superflex      *bool
		want           origin
		values         pricedPlayers
	}{
		{"superflex market", "sf", nil, origin{srcFantasyCalc, "superflex", "2026-12-22"}, pricedPlayers{201, 202}},
		{"1QB market", "1qb", nil, origin{srcFantasyCalc, "1QB", "2026-12-21"}, pricedPlayers{101, 102}},
		// The values of a market have one format, so a caller cannot choose another.
		{"superflex market, caller says no", "sf", new(false), origin{srcFantasyCalc, "superflex", "2026-12-22"}, pricedPlayers{201, 202}},
		{"1QB market, caller says yes", "1qb", new(true), origin{srcFantasyCalc, "1QB", "2026-12-21"}, pricedPlayers{101, 102}},
		// Dynasty Daddy dates its values itself.
		{"no market", "9", nil, origin{srcDynastyDaddy, "superflex", "2026-12-23"}, pricedPlayers{401, 402}},
		{"no market, caller says no", "9", new(false), origin{srcDynastyDaddy, "1QB", "2026-12-23"}, pricedPlayers{301, 302}},
	} {
		for tool, call := range leagueValueTools(t.Context(), svc, tt.leagueID, tt.superflex) {
			t.Run(tt.name+"/"+tool, func(t *testing.T) {
				got, values, err := call()
				if err != nil {
					t.Fatal(err)
				}
				if from := (origin{strField(got, "source"), strField(got, "format"), strField(got, "as_of")}); from != tt.want {
					t.Errorf("values come from %+v, want %+v", from, tt.want)
				}
				want := tt.values
				if values.rostered == 0 {
					want.rostered = 0
				}
				if values.free == 0 {
					want.free = 0
				}
				if values != want || values == (pricedPlayers{}) {
					t.Errorf("values = %+v, want %+v", values, tt.values)
				}
			})
		}
	}
}

// The same as above without a database: what each tool asks it for.
func TestLeagueToolsAskOneValueSource(t *testing.T) {
	const superflexColumn = "r.sf_trade_value"
	for _, tt := range []struct {
		name     string
		format   models.LeagueFormat
		want     []string
		unwanted []string
	}{
		{
			"configured market",
			models.LeagueFormat{Market: new(2)},
			[]string{"r.source = 'FantasyCalc' AND r.market = '2'"},
			[]string{superflexColumn, srcDynastyDaddy},
		},
		{
			"no market",
			models.LeagueFormat{NumQbs: 2},
			[]string{"r.source = 'Dynasty Daddy' AND r.market = '14'", superflexColumn},
			[]string{srcFantasyCalc},
		},
	} {
		db := newStagedDB(t, `[{"roster_id":1,"owner_id":"me","players":["1"]}]`,
			stagedReply{"SELECT count(*)", fakeResult{types: []uint32{pgtype.Int8OID}, rows: [][]string{{"0"}}}},
			stagedReply{"player_ranking r", fakeResult{}})
		db.svc.SetLeagueFormats(map[string]models.LeagueFormat{"9": tt.format})
		for tool, call := range leagueValueTools(t.Context(), db.svc, "9", nil) {
			t.Run(tt.name+"/"+tool, func(t *testing.T) {
				got, _, err := call()
				if err != nil {
					t.Fatal(err)
				}
				db.assertLastStatement(t, tt.want, tt.unwanted)
				// Without a value there is no day to name.
				if asOf, ok := got["as_of"]; ok {
					t.Errorf("as_of = %v without any values", asOf)
				}
			})
		}
	}
}
