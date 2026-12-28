package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

const svcLeagueRostersJSON = `[
  {"roster_id": 1, "owner_id": "u1", "players": ["4046", "8136"]},
  {"roster_id": 2, "owner_id": "u2", "players": ["9999"]},
  {"roster_id": 3, "owner_id": "u3", "players": []}
]`

// newLeagueEvaluationService serves the league above, with a value for every
// player it rosters.
func newLeagueEvaluationService(t *testing.T) (*Service, *svcWireDB) {
	t.Helper()
	wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		if !strings.Contains(s.sql, "FROM player p") {
			return svcWireReply{}
		}
		return svcWireReply{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: [][]string{
				{"4046", "Josh Allen", "QB", "BUF", "30", "9000"},
				{"8136", "Bijan Robinson", "RB", "ATL", "24", "1500"},
				{"9999", "Drake Maye", "QB", "NE", "23", "800"},
			},
		}
	})
	service := newSvcWireService(t, wire, svcLeagueRostersJSON)
	service.SetLeagueFormats(map[string]models.LeagueFormat{"L1": {Market: new(1), NumQbs: 1}})
	return service, wire
}

func TestEvaluateLeaguePricesEveryTeamInOneQuery(t *testing.T) {
	service, wire := newLeagueEvaluationService(t)

	teams, err := service.EvaluateLeague(context.Background(), "L1", LeagueEvaluationOptions{IncludePlayers: false, Superflex: new(false)})
	if err != nil {
		t.Fatal(err)
	}
	if len(teams) != 3 {
		t.Fatalf("got %d teams, want every roster in the league", len(teams))
	}
	assertPricedSummary(t, teams[0], 10500, 2)
	if teams[1]["total_value"] != 800 || teams[1]["roster_id"] != sleeper.FlexInt(2) {
		t.Errorf("team 2 = %v, want its id and value", teams[1])
	}
	if teams[2]["player_count"] != 0 || teams[2]["total_value"] != 0 {
		t.Errorf("empty roster = %v, want zeros", teams[2])
	}

	statements := wire.statements("FROM player p")
	if len(statements) != 1 {
		t.Fatalf("issued %d value queries, want 1 for the league", len(statements))
	}
	if args := statements[0].args; !slices.Equal(args, []string{"FantasyCalc", "1", "{4046,8136,9999}"}) {
		t.Errorf("player IDs = %q, want every rostered player in one ANY() lookup", args)
	}
}

// assertPricedSummary checks a team's totals and its compact top-player list.
func assertPricedSummary(t *testing.T, team map[string]any, total, count int) {
	t.Helper()
	if team["total_value"] != total || team["player_count"] != count {
		t.Errorf("team = %v, want total %d over %d players", team, total, count)
	}
	if _, ok := team["roster"]; ok {
		t.Errorf("team = %v, want a summary without the full roster", team)
	}
	top, _ := team["top_players"].([]map[string]any)
	if len(top) != count {
		t.Fatalf("top players = %v, want %d of them", top, count)
	}
	if count == 2 && (top[0]["full_name"] != "Josh Allen" || top[1]["full_name"] != "Bijan Robinson") {
		t.Errorf("top players = %v, want both priced players by value", top)
	}
	if _, ok := top[0]["age"]; ok {
		t.Errorf("top player = %v, want no per-player age noise", top[0])
	}
}

// In a short list, nothing else would tell a player without a value from a worthless one.
func TestEvaluateLeagueTopPlayersWithoutAValue(t *testing.T) {
	db := newStagedDB(t, `[{"roster_id":1,"owner_id":"u1","players":["1","2"]}]`, stagedReply{"LEFT JOIN player_ranking r", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID},
		rows:  [][]string{{"1", "New Rookie", "WR", "SF", "22", "NULL"}, {"2", "Josh Allen", "QB", "BUF", "30", "9000"}},
	}})
	teams, err := db.svc.EvaluateLeague(t.Context(), "lg", LeagueEvaluationOptions{Superflex: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "top_players", teams[0]["top_players"], []map[string]any{
		{"player_id": "2", "full_name": "Josh Allen", "position": "QB", "trade_value": 9000},
		{"player_id": "1", "full_name": "New Rookie", "position": "WR"},
	})
	if teams[0]["total_value"] != 9000 {
		t.Errorf("total_value = %v, want 9000", teams[0]["total_value"])
	}
}

func TestEvaluateLeagueFollowsTheRequestedUsers(t *testing.T) {
	service, _ := newLeagueEvaluationService(t)

	teams, err := service.EvaluateLeague(context.Background(), "L1", LeagueEvaluationOptions{
		UserIDs: []string{"u2", "ghost", "u1"}, Superflex: new(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(teams) != 3 {
		t.Fatalf("got %d teams, want one per requested user", len(teams))
	}
	if teams[0]["user_id"] != "u2" || teams[2]["user_id"] != "u1" {
		t.Errorf("teams = %v, want the requested order", teams)
	}
	if teams[1]["user_id"] != "ghost" || teams[1]["found"] != false {
		t.Errorf("unknown manager = %v, want found=false for the requested id", teams[1])
	}
}

func TestEvaluateLeagueExpandsOneTeamOnRequest(t *testing.T) {
	service, _ := newLeagueEvaluationService(t)

	teams, err := service.EvaluateLeague(context.Background(), "L1", LeagueEvaluationOptions{
		RosterID: 2, IncludePlayers: true, Superflex: new(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(teams) != 1 || teams[0]["roster_id"] != sleeper.FlexInt(2) {
		t.Fatalf("teams = %v, want only roster 2", teams)
	}
	if players, _ := teams[0]["roster"].([]map[string]any); len(players) != 1 || players[0]["full_name"] != "Drake Maye" {
		t.Errorf("roster = %v, want the full priced roster", teams[0]["roster"])
	}
	if _, ok := teams[0]["top_players"]; ok {
		t.Errorf("team = %v, want no summary beside the full roster", teams[0])
	}

	// A team that is not in the league is not an error, it is an empty list.
	teams, err = service.EvaluateLeague(context.Background(), "L1", LeagueEvaluationOptions{RosterID: 99, Superflex: new(false)})
	if err != nil || len(teams) != 0 {
		t.Errorf("unknown roster: got %v, %v, want an empty list", teams, err)
	}
}

func TestEvaluateLeagueRejectsRosterAndUsersTogether(t *testing.T) {
	service, wire := newLeagueEvaluationService(t)
	_, err := service.EvaluateLeague(context.Background(), "L1", LeagueEvaluationOptions{
		UserIDs: []string{"u1"}, RosterID: 1, Superflex: new(false),
	})
	if !errors.Is(err, errLeagueFiltersConflict) {
		t.Errorf("err = %v, want errLeagueFiltersConflict", err)
	}
	if n := len(wire.statements("FROM player p")); n != 0 {
		t.Errorf("issued %d value queries, want none", n)
	}
}

func TestEvaluateRosterKeepsItsShape(t *testing.T) {
	service, _ := newLeagueEvaluationService(t)

	roster, err := service.EvaluateRoster(context.Background(), "L1", "u1", new(false))
	if err != nil {
		t.Fatal(err)
	}
	if roster["user_id"] != "u1" || roster["total_value"] != 10500 {
		t.Errorf("roster = %v, want the single-roster shape", roster)
	}
	if _, ok := roster["roster_id"]; ok {
		t.Errorf("roster = %v, want no roster_id: evaluate_roster never reported one", roster)
	}
}

// A co-manager gets the team under the ID they asked for, and a blank ID must not
// find the team that has no owner.
func TestEvaluateLeagueOfCoManagerAndBlankUser(t *testing.T) {
	const rosters = `[{"roster_id":1,"owner_id":null,"players":["1"]},
		{"roster_id":2,"owner_id":"partner","co_owners":["me"],"players":["2"]}]`
	db := newStagedDB(t, rosters, stagedReply{"player_ranking r", fakeResult{}})

	teams, err := db.svc.EvaluateLeague(t.Context(), "lg", LeagueEvaluationOptions{
		UserIDs: []string{"me", "", "partner"}, Superflex: new(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(teams) != 3 {
		t.Fatalf("got %d teams, want one per requested user", len(teams))
	}
	for i, want := range []string{"me", "", "partner"} {
		if teams[i]["user_id"] != want {
			t.Errorf("teams[%d] has user_id %v, want %q", i, teams[i]["user_id"], want)
		}
	}
	if teams[1]["found"] != false {
		t.Errorf("blank user = %v, want found=false", teams[1])
	}
}

// A league-wide summary must fit in one small tool result: the agent loop pays
// for it on every later turn.
func TestEvaluateLeagueSummaryStaysUnderThePayloadBudget(t *testing.T) {
	const teams, perTeam = 12, 30
	var rosters strings.Builder
	rosters.WriteString("[")
	rows := make([][]string, 0, teams*perTeam)
	for team := 1; team <= teams; team++ {
		if team > 1 {
			rosters.WriteString(",")
		}
		fmt.Fprintf(&rosters, `{"roster_id":%d,"owner_id":"u%d","players":[`, team, team)
		for i := range perTeam {
			id := team*100 + i
			if i > 0 {
				rosters.WriteString(",")
			}
			fmt.Fprintf(&rosters, "%q", strconv.Itoa(id))
			rows = append(rows, []string{
				strconv.Itoa(id), fmt.Sprintf("Player %d of Team %d", i, team), "WR", "SF",
				"27", strconv.Itoa(9000 - i*10 - team),
			})
		}
		rosters.WriteString("]}")
	}
	rosters.WriteString("]")

	wire := newSvcWireDB(t, func(stmt svcWireStmt) svcWireReply {
		if !strings.Contains(stmt.sql, "FROM player p") {
			return svcWireReply{}
		}
		return svcWireReply{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: rows,
		}
	})
	service := newSvcWireService(t, wire, rosters.String())
	service.SetLeagueFormats(map[string]models.LeagueFormat{"L1": {Market: new(1), NumQbs: 1}})

	got, err := service.EvaluateLeague(context.Background(), "L1", LeagueEvaluationOptions{IncludePlayers: false, Superflex: new(false)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) >= 10*1024 {
		t.Errorf("a %d-team summary is %d bytes, want under 10 KiB", teams, len(raw))
	}
}

func TestEvaluateLeagueRejectsTooManyUsers(t *testing.T) {
	service, wire := newLeagueEvaluationService(t)
	_, err := service.EvaluateLeague(context.Background(), "L1", LeagueEvaluationOptions{
		UserIDs: make([]string, maxLeagueUsers+1), Superflex: new(false),
	})
	if !errors.Is(err, errTooManyUserIDs) {
		t.Errorf("err = %v, want errTooManyUserIDs", err)
	}
	if n := len(wire.statements("FROM player p")); n != 0 {
		t.Errorf("issued %d value queries, want none", n)
	}
}
