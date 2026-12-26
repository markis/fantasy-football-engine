package sync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"ff-engine/internal/db"
	"ff-engine/internal/sleeper"
)

// batchingSleeperRoutes is a fake Sleeper API: a JSON body for each path. Any other path
// answers null, which decodes to an empty list.
type batchingSleeperRoutes map[string]string

// start serves the routes and returns a client and the paths requested so far.
func (r batchingSleeperRoutes) start(t *testing.T) (*sleeper.Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	var url string
	batchingPointAtJSON(t, &url, func(req *http.Request) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, req.URL.Path)
		if body, ok := r[req.URL.Path]; ok {
			return http.StatusOK, body
		}
		return http.StatusOK, "null"
	})
	return sleeper.New(url), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(paths)
	}
}

const (
	batchingGraphSeason    = "2026"
	batchingGraphOpponent  = "200"
	batchingGraphOwnLeague = "1001"
)

// batchingGraphRoutes is one league of the owner with an opponent who is in the
// leagues 2001 to 2005 as well.
func batchingGraphRoutes() batchingSleeperRoutes {
	routes := batchingSleeperRoutes{
		"/user/" + testOwnerID + "/leagues/nfl/" + batchingGraphSeason: `[{"league_id":"1001","name":"Home","season":"2026",
			"total_rosters":12,"roster_positions":["QB","SUPER_FLEX"],"settings":{"type":2,"best_ball":1}}]`,
		"/league/1001/rosters": `[
			{"roster_id":1,"owner_id":"` + testOwnerID + `","players":["11","12","13","14"],
			 "starters":["11"],"taxi":["12"],"reserve":["13"]},
			{"roster_id":2,"owner_id":"200","players":["21"]},
			{"roster_id":3,"owner_id":null,"players":[]}]`,
		"/league/1001/users": `[
			{"user_id":"` + testOwnerID + `","username":"owner","display_name":"Owner"},
			{"user_id":"200","display_name":"Opponent","metadata":{"team_name":"Rivals"}}]`,
	}
	leagues := []string{`{"league_id":"1001"}`}
	for i := 2001; i <= 2005; i++ {
		leagues = append(leagues, fmt.Sprintf(`{"league_id":"%d"}`, i))
		routes[fmt.Sprintf("/league/%d/rosters", i)] = `[{"roster_id":5,"owner_id":"200","players":["31","32"]}]`
		routes[fmt.Sprintf("/league/%d/users", i)] = `[{"user_id":"200"}]`
	}
	routes["/user/200/leagues/nfl/"+batchingGraphSeason] = batchingJSONList(leagues)
	return routes
}

func newBatchingSyncer(pool *db.Pool, client *sleeper.Client) *LeaguemateSyncer {
	s := NewLeaguemateSyncer(pool, client)
	s.SetUserID(testOwnerID)
	return s
}

func TestBatchingLeaguemateSyncStoresGraph(t *testing.T) {
	client, _ := batchingGraphRoutes().start(t)
	wire := newBatchingWireDB(t, func(batchingWireStmt) batchingWireReply { return batchingWireReply{} })

	got, err := newBatchingSyncer(wire.pool, client).Sync(context.Background(), 0, batchingGraphSeason)
	if err != nil {
		t.Fatal(err)
	}
	// 5 players in the own league, 2 in each of the 3 leagues taken per opponent.
	if got.ManagersSeen != 2 || got.RosterRows != 11 || got.Status != "ok" {
		t.Errorf("result = %+v, want 2 managers and 11 roster rows", *got)
	}

	var slots []string
	for _, s := range wire.applied("INSERT INTO leaguemate_roster_player") {
		if s.args[0] == batchingGraphOwnLeague {
			slots = append(slots, strings.Join(s.args[1:4], " "))
		}
	}
	if want := []string{"1 11 starter", "1 12 taxi", "1 13 reserve", "1 14 bench", "2 21 bench"}; !slices.Equal(slots, want) {
		t.Errorf("roster players = %q, want %q", slots, want)
	}

	teams := make(map[string]string)
	for _, s := range wire.applied("INSERT INTO league_manager") {
		if s.args[0] == batchingGraphOwnLeague {
			teams[s.args[1]] = s.args[3]
		}
	}
	if len(teams) != 2 || teams[batchingGraphOpponent] != "Rivals" || teams[testOwnerID] != "" {
		t.Errorf("managers and team names = %q, want owner without one and the opponent's Rivals", teams)
	}
}

// A quarterback is worth about twice as much in a league that starts two,
// whichever slots they go in.
func TestBatchingLeaguemateSyncStoresSuperflex(t *testing.T) {
	routes := batchingGraphRoutes()
	routes["/user/"+testOwnerID+"/leagues/nfl/"+batchingGraphSeason] = `[
		{"league_id":"1001","roster_positions":["QB","super_flex"]},
		{"league_id":"1002","roster_positions":["QB","QB","RB"]},
		{"league_id":"1003","roster_positions":["QB","RB","FLEX"]}]`
	client, _ := routes.start(t)
	wire := newBatchingWireDB(t, func(batchingWireStmt) batchingWireReply { return batchingWireReply{} })
	if _, err := newBatchingSyncer(wire.pool, client).Sync(context.Background(), 0, batchingGraphSeason); err != nil {
		t.Fatal(err)
	}

	superflex := make(map[string]string)
	for _, s := range wire.applied("INSERT INTO league (") {
		superflex[s.args[0]] = s.args[6][:1]
	}
	for id, want := range map[string]string{"1001": "t", "1002": "t", "1003": "f"} {
		if superflex[id] != want {
			t.Errorf("league %s: has_superflex = %q, want %q", id, superflex[id], want)
		}
	}
}

func TestBatchingLeaguemateSyncMarksOwnAndDiscoveredLeagues(t *testing.T) {
	client, paths := batchingGraphRoutes().start(t)
	wire := newBatchingWireDB(t, func(batchingWireStmt) batchingWireReply { return batchingWireReply{} })
	if _, err := newBatchingSyncer(wire.pool, client).Sync(context.Background(), 0, batchingGraphSeason); err != nil {
		t.Fatal(err)
	}

	upserts := wire.applied("INSERT INTO league (")
	leagues := make([]string, 0, len(upserts))
	for _, s := range upserts {
		own, via := s.args[12], s.args[13]
		leagues = append(leagues, s.args[0]+" "+own[:1]+" "+via)
	}
	want := []string{"1001 t " + batchingWireNull, "2001 f 200", "2002 f 200", "2003 f 200"}
	if !slices.Equal(leagues, want) {
		t.Errorf("leagues (id, own, found through) = %q, want %q", leagues, want)
	}
	own := upserts[0].args
	if superflex, bestBall, leagueType := own[6][:1], own[7][:1], own[8]; superflex != "t" || bestBall != "t" || leagueType != "2" {
		t.Errorf("superflex = %s, best ball = %s, type = %s, want t and t and 2", superflex, bestBall, leagueType)
	}
	if slices.Contains(paths(), "/league/2004/rosters") {
		t.Error("synced more than 3 other leagues of one manager")
	}
}

// Without a season the one Sleeper calls current is synced.
func TestBatchingLeaguemateSyncUsesCurrentSeason(t *testing.T) {
	routes := batchingGraphRoutes()
	routes["/state/nfl"] = `{"season":"2026","week":3,"season_type":"regular"}`
	client, _ := routes.start(t)
	wire := newBatchingWireDB(t, func(batchingWireStmt) batchingWireReply { return batchingWireReply{} })
	if _, err := newBatchingSyncer(wire.pool, client).Sync(context.Background(), 0, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(wire.applied("INSERT INTO league (")); n != 4 {
		t.Errorf("stored %d leagues, want 4", n)
	}
}

// A response of the wrong shape costs that league its rosters, not the sync.
func TestBatchingLeaguemateSyncSurvivesBadLeagueResponses(t *testing.T) {
	const broken = `"unexpected"`
	for _, path := range []string{
		"/league/1001/rosters", "/league/1001/users", "/league/2001/rosters", "/league/2001/users", "/user/200/leagues/nfl/2026",
	} {
		t.Run(path, func(t *testing.T) {
			routes := batchingGraphRoutes()
			routes[path] = broken
			client, _ := routes.start(t)
			wire := newBatchingWireDB(t, func(batchingWireStmt) batchingWireReply { return batchingWireReply{} })
			// Without the own league, there is no leaguemate to go on with.
			nothingLeft := strings.HasPrefix(path, "/league/1001/")
			_, err := newBatchingSyncer(wire.pool, client).Sync(context.Background(), 0, batchingGraphSeason)
			if errors.Is(err, errNothingStored) != nothingLeft || (err != nil) != nothingLeft {
				t.Fatalf("error = %v, want errNothingStored: %v", err, nothingLeft)
			}
			stored := make(map[string]bool)
			for _, s := range wire.applied("INSERT INTO leaguemate_roster_player") {
				stored[s.args[0]] = true
			}
			league := strings.Split(path, "/")[2]
			if strings.HasPrefix(path, "/league/") && stored[league] {
				t.Errorf("stored rosters of league %s without its data", league)
			}
			if !strings.HasPrefix(path, "/league/1001/") && !stored[batchingGraphOwnLeague] {
				t.Error("the rosters of the own league are missing")
			}
			if path == "/league/2001/rosters" && !stored["2002"] {
				t.Error("the rosters of the next league are missing")
			}
		})
	}
}

func TestBatchingLeaguemateSyncReportsMissingLeagueList(t *testing.T) {
	routes := batchingSleeperRoutes{"/user/" + testOwnerID + "/leagues/nfl/" + batchingGraphSeason: `"unexpected"`}
	client, _ := routes.start(t)
	wire := newBatchingWireDB(t, func(batchingWireStmt) batchingWireReply { return batchingWireReply{} })
	if got, err := newBatchingSyncer(wire.pool, client).Sync(context.Background(), 0, batchingGraphSeason); err == nil {
		t.Fatalf("result = %+v without an error although the leagues are unknown", got)
	}
}
