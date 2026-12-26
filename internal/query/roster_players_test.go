package query

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/models"
)

const svcRostersJSON = `[
  {"roster_id": 1, "owner_id": "u1", "players": ["4046", "8136"], "starters": ["4046"]},
  {"roster_id": 2, "owner_id": "u2", "players": ["9999"]}
]`

// A single team's details fit in one small response.
func TestGetLeagueRostersFiltersOneRoster(t *testing.T) {
	wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		if !strings.Contains(s.sql, "FROM player p") {
			return svcWireReply{}
		}
		return svcWireReply{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				pgtype.Int4OID, pgtype.Int4OID,
			},
			rows: [][]string{{"9999", "Drake Maye", "QB", "NE", "23", "800"}},
		}
	})
	service := newSvcWireService(t, wire, svcRostersJSON)
	service.SetLeagueFormats(map[string]models.LeagueFormat{"L1": {Market: new(1), NumQbs: 1}})

	rosters, err := service.GetLeagueRosterWithPlayers(context.Background(), "L1", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rosters) != 1 || rosters[0]["roster_id"] != float64(2) {
		t.Errorf("rosters = %v, want only roster 2", rosters)
	}
	if none, noneErr := service.GetLeagueRosterWithPlayers(context.Background(), "L1", 99, nil); noneErr != nil || len(none) != 0 {
		t.Errorf("unknown roster: got %v, %v, want an empty list", none, noneErr)
	}

	raw, err := service.GetLeagueRostersFor(context.Background(), "L1", 1)
	if err != nil || len(raw) != 1 || int(raw[0].RosterID) != 1 {
		t.Errorf("raw rosters = %v, %v, want only roster 1", raw, err)
	}
}

// One team's resolved roster must fit in a small tool result, so a whole-league
// response is not needed just to see a single team.
func TestGetLeagueRosterWithPlayersFitsTheBudget(t *testing.T) {
	const perTeam = 30
	ids := make([]string, 0, perTeam)
	rows := make([][]string, 0, perTeam)
	for i := range perTeam {
		id := 2000 + i
		ids = append(ids, strconv.Itoa(id))
		rows = append(rows, []string{
			strconv.Itoa(id), fmt.Sprintf("Player Number %d", i), "WR", "SF",
			"27", strconv.Itoa(1200 - i*10),
		})
	}
	roster := fmt.Sprintf(`[{"roster_id":1,"owner_id":"u1","players":["%s"],"starters":["%s"],`+
		`"settings":{"wins":8,"losses":6,"ties":0,"waiver_position":4},"metadata":{"record":"8-6"}}]`,
		strings.Join(ids, `","`), ids[0])

	wire := newSvcWireDB(t, func(s svcWireStmt) svcWireReply {
		if !strings.Contains(s.sql, "FROM player p") {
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
	service := newSvcWireService(t, wire, roster)
	service.SetLeagueFormats(map[string]models.LeagueFormat{"L1": {Market: new(1), NumQbs: 1}})

	rosters, err := service.GetLeagueRosterWithPlayers(context.Background(), "L1", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rosters)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) >= 10*1024 {
		t.Errorf("one resolved %d-player roster is %d bytes, want under 10 KiB", perTeam, len(raw))
	}
}

func TestGetLeagueRostersWithPlayersResolvesEachRoster(t *testing.T) {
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
				{"8136", "Bijan Robinson", "RB", "ATL", "24", "1200"},
				{"4046", "Josh Allen", "QB", "BUF", "30", "9000"},
			},
		}
	})
	service := newSvcWireService(t, wire, svcRostersJSON)
	service.SetLeagueFormats(map[string]models.LeagueFormat{"L1": {Market: new(1), NumQbs: 1}})

	page, err := service.GetLeagueRostersWithPlayers(context.Background(), "L1", 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	rosters, _ := page["items"].([]map[string]any)
	if len(rosters) != 2 {
		t.Fatalf("got %d rosters, want 2", len(rosters))
	}

	// The Sleeper fields survive, IDs included, so starters stay identifiable.
	if got := rosters[0]["roster_id"]; got != float64(1) {
		t.Errorf("roster_id = %v, want the Sleeper value", got)
	}
	if ids, _ := rosters[0]["players"].([]any); !slices.Equal(ids, []any{"4046", "8136"}) {
		t.Errorf("players = %v, want the IDs Sleeper sent", rosters[0]["players"])
	}

	// Details follow the players order and carry names and values.
	details, _ := rosters[0]["player_details"].([]map[string]any)
	if len(details) != 2 {
		t.Fatalf("roster 1 details = %v, want one per player", rosters[0]["player_details"])
	}
	if details[0]["full_name"] != "Josh Allen" || details[0]["trade_value"] != 9000 {
		t.Errorf("details[0] = %v, want Josh Allen with his value", details[0])
	}

	// An ID the player table does not know reports found=false instead of disappearing.
	last, _ := rosters[1]["player_details"].([]map[string]any)
	if len(last) != 1 || last[0]["found"] != false {
		t.Errorf("roster 2 details = %v, want one found=false entry", rosters[1]["player_details"])
	}

	// One values query for the whole league, not one per roster.
	statements := wire.statements("FROM player p")
	if len(statements) != 1 {
		t.Fatalf("issued %d value queries, want 1", len(statements))
	}
	if args := statements[0].args; !slices.Equal(args, []string{"FantasyCalc", "1", "{4046,8136,9999}"}) {
		t.Errorf("player IDs = %q, want every league player in one ANY() lookup", args)
	}
}

// A player without a ranking must not look like one that is worth nothing.
func TestGetLeagueRosterWithPlayersLeavesOutMissingValues(t *testing.T) {
	const rosters = `[{"roster_id":1,"owner_id":"u1","players":["1","2"]}]`
	db := newStagedDB(t, rosters, stagedReply{"LEFT JOIN player_ranking r", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID},
		rows:  [][]string{{"1", "New Rookie", "WR", "SF", "22", "NULL"}, {"2", "Deep Bench", "WR", "SF", "28", "0"}},
	}})

	got, err := db.svc.GetLeagueRosterWithPlayers(t.Context(), "lg", 1, new(true))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "player_details", got[0]["player_details"], []map[string]any{
		{"player_id": "1", "full_name": "New Rookie", "position": "WR", "team": "SF", "age": 22},
		{"player_id": "2", "full_name": "Deep Bench", "position": "WR", "team": "SF", "age": 28, "trade_value": 0},
	})
	db.assertLastStatement(t, []string{"r.sf_trade_value"}, nil)
}

// The nicknames that a manager gave players and the notification settings of the app
// can take more room than the roster.
func TestLeagueRostersLeaveOutAppSettings(t *testing.T) {
	const rosters = `[{"roster_id":1,"owner_id":"u1","players":["1"],"metadata":{"p_nick_1":"Mr. Reliable","p_nick_KC":"",
		"allow_pn_scoring":"on","restrict_pn_scoring_starters_only":"on","streak":"2W","record":"LWW","team_name":"The Aces"}},
		{"roster_id":2,"owner_id":"u2","players":[],"metadata":null}]`
	db := newStagedDB(t, rosters, stagedReply{"LEFT JOIN player_ranking r", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID},
	}})
	want := map[string]any{"streak": "2W", "record": "LWW", "team_name": "The Aces"}

	plain, err := db.svc.GetLeagueRostersFor(t.Context(), "lg", 0)
	if err != nil || len(plain) != 2 {
		t.Fatalf("rosters = %v, %v", plain, err)
	}
	assertSameJSON(t, "metadata", plain[0].Metadata, want)
	resolved, err := db.svc.GetLeagueRosterWithPlayers(t.Context(), "lg", 1, new(true))
	if err != nil || len(resolved) != 1 {
		t.Fatalf("resolved = %v, %v", resolved, err)
	}
	assertSameJSON(t, "metadata with players", resolved[0]["metadata"], want)
}
