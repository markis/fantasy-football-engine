package query

import (
	"context"
	"slices"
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

	rosters, err := service.GetLeagueRostersWithPlayers(context.Background(), "L1", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rosters) != 1 || rosters[0]["roster_id"] != float64(2) {
		t.Errorf("rosters = %v, want only roster 2", rosters)
	}
	if none, noneErr := service.GetLeagueRostersWithPlayers(context.Background(), "L1", 99, nil); noneErr != nil || len(none) != 0 {
		t.Errorf("unknown roster: got %v, %v, want an empty list", none, noneErr)
	}

	raw, err := service.GetLeagueRostersFor(context.Background(), "L1", 1)
	if err != nil || len(raw) != 1 || int(raw[0].RosterID) != 1 {
		t.Errorf("raw rosters = %v, %v, want only roster 1", raw, err)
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

	rosters, err := service.GetLeagueRostersWithPlayers(context.Background(), "L1", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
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
func TestGetLeagueRostersWithPlayersLeavesOutMissingValues(t *testing.T) {
	const rosters = `[{"roster_id":1,"owner_id":"u1","players":["1","2"]}]`
	db := newStagedDB(t, rosters, stagedReply{"LEFT JOIN player_ranking r", fakeResult{
		types: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.Int4OID, pgtype.Int4OID},
		rows:  [][]string{{"1", "New Rookie", "WR", "SF", "22", "NULL"}, {"2", "Deep Bench", "WR", "SF", "28", "0"}},
	}})

	got, err := db.svc.GetLeagueRostersWithPlayers(t.Context(), "lg", 0, new(true))
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "player_details", got[0]["player_details"], []map[string]any{
		{"player_id": "1", "full_name": "New Rookie", "position": "WR", "team": "SF", "age": 22},
		{"player_id": "2", "full_name": "Deep Bench", "position": "WR", "team": "SF", "age": 28, "trade_value": 0},
	})
	db.assertLastStatement(t, []string{"r.sf_trade_value"}, nil)
}
