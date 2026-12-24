package sync

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

// leaguemateOutcomeRoutes serves season with Markis's league m1, which Markis
// shares with u_rival, and u_rival's other league d1, which u_far also plays in.
func leaguemateOutcomeRoutes(season string) map[string]any {
	return map[string]any{
		"/user/" + models.MarkisUserID + "/leagues/nfl/" + season: []map[string]any{{"league_id": "m1"}},
		"/league/m1/rosters": []map[string]any{
			{"roster_id": 1, "owner_id": models.MarkisUserID, "players": []string{"p1", "p2"}},
			{"roster_id": 2, "owner_id": "u_rival", "players": []string{"p3"}},
		},
		"/league/m1/users": []map[string]any{{"user_id": models.MarkisUserID}, {"user_id": "u_rival"}},
		"/user/u_rival/leagues/nfl/" + season: []map[string]any{
			{"league_id": "m1"}, {"league_id": "d1"},
		},
		"/league/d1/rosters": []map[string]any{
			{"roster_id": 1, "owner_id": "u_rival", "players": []string{"p4"}},
			{"roster_id": 2, "owner_id": "u_far", "players": []string{"p5", "p6"}},
		},
		"/league/d1/users": []map[string]any{{"user_id": "u_rival"}, {"user_id": "u_far"}},
	}
}

func runLeaguemateOutcomeSync(t *testing.T, store leaguemateDB, routes map[string]any, maxLeagues int, season string) LeaguemateSyncResult {
	t.Helper()
	syncer := newLeaguemateSyncerWithDB(store, sleeper.New(newMockSleeperServer(t, routes).URL))
	res, err := syncer.Sync(t.Context(), maxLeagues, season)
	if err != nil {
		t.Fatalf("Sync error: %v", err)
	}
	return *res
}

func TestLeaguemateSyncDefaultsToSleeperSeason(t *testing.T) {
	// A season far from today's: the client falls back to one derived from the date.
	routes := leaguemateOutcomeRoutes("2099")
	routes["/state/nfl"] = map[string]any{"season": "2099"}
	got := runLeaguemateOutcomeSync(t, newFakeLeaguemateDB(), routes, 15, "")
	want := LeaguemateSyncResult{ManagersSeen: 3, LeaguesSeen: 2, RosterRows: 6, Status: "ok"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestLeaguemateSyncDefaultsDiscoveryCap(t *testing.T) {
	for name, maxLeagues := range map[string]int{"zero": 0, "negative": -1} {
		t.Run(name, func(t *testing.T) {
			got := runLeaguemateOutcomeSync(t, newFakeLeaguemateDB(), buildMultiLeagueTestRoutes(), maxLeagues, "2026")
			if got.LeaguesSeen != 5+defaultMaxDiscoveredLeagues {
				t.Fatalf("got %d leagues, want 5 of Markis and %d discovered", got.LeaguesSeen, defaultMaxDiscoveredLeagues)
			}
		})
	}
}

func TestLeaguemateSyncFailsWithoutMarkisLeagues(t *testing.T) {
	routes := leaguemateOutcomeRoutes("2026")
	routes["/user/"+models.MarkisUserID+"/leagues/nfl/2026"] = "{invalid-json"
	fakeDB := newFakeLeaguemateDB()
	syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(newMockSleeperServer(t, routes).URL))
	res, err := syncer.Sync(t.Context(), 15, "2026")
	if err == nil || !strings.Contains(err.Error(), "get leagues of user "+models.MarkisUserID) {
		t.Fatalf("got error %v, want the failed league list", err)
	}
	if res != nil || len(fakeDB.leagues) != 0 {
		t.Fatalf("got result %+v and leagues %v, want none", res, fakeDB.leagues)
	}
}

// Blank ids cannot be fetched and repeated ones must not use up discovery slots.
func TestLeaguemateSyncSkipsBlankAndRepeatedLeagues(t *testing.T) {
	routes := leaguemateOutcomeRoutes("2026")
	routes["/user/"+models.MarkisUserID+"/leagues/nfl/2026"] = []map[string]any{
		{"league_id": ""}, {"league_id": "m1"}, {"league_id": "m1"}, {"league_id": nil},
	}
	routes["/user/u_rival/leagues/nfl/2026"] = []map[string]any{
		{"league_id": ""}, {"league_id": "m1"}, {"league_id": "d1"}, {"league_id": "d1"},
	}
	fakeDB := newFakeLeaguemateDB()
	got := runLeaguemateOutcomeSync(t, fakeDB, routes, 1, "2026")
	want := LeaguemateSyncResult{ManagersSeen: 3, LeaguesSeen: 2, RosterRows: 6, Status: "ok"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if ids := slices.Sorted(maps.Keys(fakeDB.leagues)); !slices.Equal(ids, []string{"d1", "m1"}) || fakeDB.commits != 2 {
		t.Fatalf("got leagues %v in %d commits, want d1 and m1 once each", ids, fakeDB.commits)
	}
}

func TestLeaguemateSyncReportsFailedWrites(t *testing.T) {
	for _, tc := range []struct {
		name, failOnSQL string
		want            LeaguemateSyncResult
		wantLeagues     []string // league rows written
	}{
		// Nothing can refer to a league without a row, so it is not even fetched.
		{"league row", "INSERT INTO league (", LeaguemateSyncResult{Status: statusPartial}, nil},
		// The rosters are known, so the leaguemates' leagues are still looked up.
		{"user rows", "INSERT INTO sleeper_user", LeaguemateSyncResult{ManagersSeen: 3, Status: statusPartial}, []string{"d1", "m1"}},
		{"snapshot", "COMMIT", LeaguemateSyncResult{ManagersSeen: 3, Status: statusPartial}, []string{"d1", "m1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDB := newFakeLeaguemateDB()
			fakeDB.failOnSQL = tc.failOnSQL
			server := newMockSleeperServer(t, leaguemateOutcomeRoutes("2026"))
			got, err := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(server.URL)).Sync(t.Context(), 15, "2026")
			if !errors.Is(err, errNothingStored) {
				t.Fatalf("error = %v, want errNothingStored", err)
			}
			if *got != tc.want {
				t.Errorf("got %+v, want %+v", *got, tc.want)
			}
			if ids := slices.Sorted(maps.Keys(fakeDB.leagues)); !slices.Equal(ids, tc.wantLeagues) {
				t.Errorf("got league rows %v, want %v", ids, tc.wantLeagues)
			}
			if len(fakeDB.managers) != 0 || len(fakeDB.rosterPlayers) != 0 {
				t.Errorf("got managers %v and players %v, want none", fakeDB.managers, fakeDB.rosterPlayers)
			}
		})
	}
}

func TestLeaguemateSyncOtherLeaguesWithoutSlots(t *testing.T) {
	routes := leaguemateOutcomeRoutes("2026")
	routes["/user/u_rival/leagues/nfl/2026"] = "{invalid-json" // a lookup would turn the status to partial
	fakeDB := newFakeLeaguemateDB()
	syncer := newLeaguemateSyncerWithDB(fakeDB, sleeper.New(newMockSleeperServer(t, routes).URL))
	result := &LeaguemateSyncResult{Status: "ok"}
	tried := syncer.syncOtherManagerLeagues(t.Context(), "u_rival", "2026", 0, map[string]bool{}, map[string]bool{}, result)
	if tried != 0 || len(fakeDB.leagues) != 0 || *result != (LeaguemateSyncResult{Status: "ok"}) {
		t.Fatalf("got %d leagues tried, rows %v and result %+v, want nothing done", tried, fakeDB.leagues, *result)
	}
}

func TestLeaguemateUpsertUserSkipsMissingIDs(t *testing.T) {
	fakeDB := newFakeLeaguemateDB()
	syncer := newLeaguemateSyncerWithDB(fakeDB, nil)
	for _, id := range []string{"", nilStr, "u1"} {
		syncer.upsertSleeperUser(t.Context(), id, nil, false)
	}
	if ids := slices.Collect(maps.Keys(fakeDB.users)); !slices.Equal(ids, []string{"u1"}) {
		t.Fatalf("got users %q, want only u1", ids)
	}
}

// leagueArgsRecorder keeps the arguments of the last statement.
type leagueArgsRecorder struct {
	leaguemateDB
	args []any
}

func (r *leagueArgsRecorder) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	r.args = args
	return pgconn.CommandTag{}, nil
}

func TestLeaguemateUpsertLeagueArguments(t *testing.T) {
	for _, tc := range []struct {
		name, league  string
		isMarkis      bool
		discoveredVia string
		want          string // arguments as JSON; the two documents are strings
	}{
		{
			"full league",
			`{"league_id":"m1","name":"Dynasty","season":"2026","status":"in_season","total_rosters":12,
				"previous_league_id":"m0","roster_positions":["QB","super_flex"],
				"settings":{"type":2,"best_ball":1,"future_key":"kept"}}`,
			true, "",
			`["m1","Dynasty","2026","nfl","in_season",12,true,true,2,"[\"QB\",\"super_flex\"]",` +
				`"{\"best_ball\":1,\"future_key\":\"kept\",\"type\":2}","m0",true,null]`,
		},
		{
			"redraft league is type 0, not unknown",
			`{"league_id":"d1","roster_positions":["QB"],"settings":{"type":0}}`,
			false, "u_rival",
			`["d1",null,null,"nfl",null,0,false,false,0,"[\"QB\"]","{\"type\":0}",null,false,"u_rival"]`,
		},
		{
			"settings without a type",
			`{"league_id":"d3","settings":{"best_ball":0}}`,
			false, "u_rival",
			`["d3",null,null,"nfl",null,0,false,false,null,"null","{\"best_ball\":0}",null,false,"u_rival"]`,
		},
		{
			"absent fields are null",
			`{"league_id":"d2"}`,
			false, "u_rival",
			`["d2",null,null,"nfl",null,0,false,false,null,"null","null",null,false,"u_rival"]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var league sleeper.League
			if err := json.Unmarshal([]byte(tc.league), &league); err != nil {
				t.Fatalf("decode league: %v", err)
			}
			recorder := &leagueArgsRecorder{}
			syncer := newLeaguemateSyncerWithDB(recorder, nil)
			if err := syncer.upsertLeague(t.Context(), &league, tc.isMarkis, tc.discoveredVia); err != nil {
				t.Fatalf("upsertLeague: %v", err)
			}
			for i, arg := range recorder.args {
				if doc, ok := arg.([]byte); ok {
					recorder.args[i] = string(doc)
				}
			}
			got, err := json.Marshal(recorder.args)
			if err != nil {
				t.Fatalf("encode arguments: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}
