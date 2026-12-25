package query

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

// svcPlayerRow is one row of the player SELECT of GetPlayers.
func svcPlayerRow(id, name, pos, team, status string, active bool, age, yearsExp int, injury string) []string {
	activeText := "f"
	if active {
		activeText = "t"
	}
	return []string{
		id, name, pos, team, status, activeText, strconv.Itoa(age), strconv.Itoa(yearsExp),
		injury, svcWireNull, svcWireNull,
	}
}

func TestGetPlayersOneRoundTripInRequestOrder(t *testing.T) {
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
		return svcWireReply{
			types: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
				pgtype.BoolOID, pgtype.Int4OID, pgtype.Int4OID,
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
			},
			rows: [][]string{
				svcPlayerRow("8136", "Bijan Robinson", "RB", "ATL", "Active", true, 24, 3, ""),
				svcPlayerRow("4046", "Josh Allen", "QB", "BUF", "Active", true, 30, 8, ""),
			},
		}
	})
	service := newSvcWireService(t, wire, "{}")

	players, err := service.GetPlayers(context.Background(), []string{"4046", "9999", "8136"})
	if err != nil {
		t.Fatal(err)
	}
	if len(players) != 3 {
		t.Fatalf("got %d profiles, want one per requested ID", len(players))
	}
	if players[0]["full_name"] != "Josh Allen" || players[0]["position"] != "QB" {
		t.Errorf("first profile = %v, want Josh Allen first, in request order", players[0])
	}
	if players[1]["player_id"] != "9999" || players[1]["found"] != false {
		t.Errorf("unknown ID = %v, want found=false", players[1])
	}
	if players[2]["full_name"] != "Bijan Robinson" {
		t.Errorf("last profile = %v, want Bijan Robinson", players[2])
	}

	// One statement for the whole list, not one per player.
	statements := wire.statements("FROM player p")
	if len(statements) != 1 {
		t.Fatalf("issued %d player queries, want 1", len(statements))
	}
	if args := statements[0].args; !slices.Equal(args, []string{"{4046,9999,8136}"}) {
		t.Errorf("player IDs = %q, want them passed to one ANY() lookup", args)
	}
}

func TestGetPlayersRejectsMoreThanTheLimit(t *testing.T) {
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
		t.Error("an oversized request must not reach the database")
		return svcWireReply{}
	})
	service := newSvcWireService(t, wire, "{}")

	ids := make([]string, maxPlayerIDs+1)
	for i := range ids {
		ids[i] = "p" + strconv.Itoa(i)
	}
	if _, err := service.GetPlayers(context.Background(), ids); !errors.Is(err, errTooManyPlayerIDs) {
		t.Errorf("err = %v, want errTooManyPlayerIDs", err)
	}
}

func TestGetPlayersWithoutIDsQueriesNothing(t *testing.T) {
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
		t.Error("an empty request must not reach the database")
		return svcWireReply{}
	})
	service := newSvcWireService(t, wire, "{}")

	players, err := service.GetPlayers(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(players) != 0 {
		t.Errorf("got %d profiles, want none", len(players))
	}
}

func TestGetPlayersReportsAStatementFailure(t *testing.T) {
	wire := newSvcWireDB(t, func(svcWireStmt) svcWireReply {
		return svcWireReply{fail: "statement timeout"}
	})
	service := newSvcWireService(t, wire, "{}")

	_, err := service.GetPlayers(context.Background(), []string{"4046"})
	if err == nil || !strings.Contains(err.Error(), "read players") || !strings.Contains(err.Error(), "statement timeout") {
		t.Errorf("err = %v, want a wrapped read error", err)
	}
}
