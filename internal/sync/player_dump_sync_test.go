package sync

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	playerUpsertMatch = "INSERT INTO player ("
	positionCountSQL  = "SELECT position, count(*)"
)

func positionCounts(fails bool) wireStmt {
	return wireStmt{
		match: positionCountSQL, cols: []uint32{pgtype.TextOID, pgtype.Int8OID, pgtype.Int8OID},
		reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{"QB", 90, 40}, {nil, 12, 0}}, fails: fails}
		},
	}
}

// The dump is larger than one flush batch, so both the flush on a full batch
// and the final one have to store their rows, each player once.
func TestPlayerSyncStoresWholeDump(t *testing.T) {
	const extra = pgxFlushBatchSize + 1
	var dump strings.Builder
	dump.WriteString(`{"4046":{"first_name":"Patrick","full_name":"Patrick Mahomes","position":"QB","fantasy_positions":["QB"],
		"team":"KC","active":true,"age":31,"birth_date":"1995-09-17","injury_start_date":"","depth_chart_position":1,
		"depth_chart_order":1,"espn_id":3139477,"yahoo_id":"30123","news_updated":1790000000000}`)
	for i := range extra {
		fmt.Fprintf(&dump, `,"x%d":{"active":false}`, i)
	}
	dump.WriteString("}")
	database := newWireDB(t, wireStmt{match: playerUpsertMatch}, positionCounts(false))
	api := newWireSleeper(t, map[string]string{"/players/nfl": dump.String()})

	result, err := NewPlayerSyncer(database.pool, api.client).Sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Synced != extra+1 || result.Status != "ok" {
		t.Errorf("got %d players, status %q, want %d, ok", result.Synced, result.Status, extra+1)
	}
	if want := map[string]int{"QB": 90, "?": 12}; !maps.Equal(result.ByPosition, want) {
		t.Errorf("ByPosition = %v, want %v", result.ByPosition, want)
	}

	upserts := database.calls(playerUpsertMatch)
	stored := map[any]bool{}
	for _, call := range upserts {
		stored[call.byCol["sleeper_player_id"]] = true
	}
	if len(upserts) != extra+1 || len(stored) != extra+1 || !stored["x"+strconv.Itoa(extra-1)] {
		t.Errorf("%d writes for %d players, want one for each of %d", len(upserts), len(stored), extra+1)
	}
	checkStoredMahomes(t, upserts[0].byCol)
	// The column is NOT NULL, so a player without positions gets an empty list.
	if positions, ok := upserts[1].byCol["fantasy_positions"].([]any); !ok || len(positions) != 0 {
		t.Errorf("fantasy_positions = %v, want an empty list", upserts[1].byCol["fantasy_positions"])
	}
}

// checkStoredMahomes checks the columns whose JSON value needs a conversion.
func checkStoredMahomes(t *testing.T, player map[string]any) {
	t.Helper()
	checkColumns(t, player, map[string]any{
		"sleeper_player_id": "4046", "first_name": "Patrick", "last_name": nil, "position": "QB", "team": "KC", "active": true,
		"age": int32(31), "birth_date": time.Date(1995, 9, 17, 0, 0, 0, 0, time.UTC), "injury_start_date": nil,
		"depth_chart_position": "1", "depth_chart_order": int32(1), "espn_id": "3139477", "yahoo_id": "30123",
	})
	if positions, ok := player["fantasy_positions"].([]any); !ok || !slices.Equal(positions, []any{"QB"}) {
		t.Errorf("fantasy_positions = %v, want [QB]", player["fantasy_positions"])
	}
	if updated, ok := player["news_updated"].(time.Time); !ok || updated.UnixMilli() != 1790000000000 {
		t.Errorf("news_updated = %v, want the epoch milliseconds as a time", player["news_updated"])
	}
}

func TestPlayerSyncReportsBrokenDump(t *testing.T) {
	database := newWireDB(t, wireStmt{match: playerUpsertMatch}, positionCounts(false))
	api := newWireSleeper(t, map[string]string{"/players/nfl": `{"1":{"active":true},"2":`})
	if result, err := NewPlayerSyncer(database.pool, api.client).Sync(t.Context()); err == nil {
		t.Errorf("got %+v for a cut-off dump, want an error", *result)
	}
}

func TestPlayerSyncSucceedsWithoutPositionCounts(t *testing.T) {
	database := newWireDB(t, wireStmt{match: playerUpsertMatch}, positionCounts(true))
	api := newWireSleeper(t, map[string]string{"/players/nfl": `{"1":{"active":true}}`})
	result, err := NewPlayerSyncer(database.pool, api.client).Sync(t.Context())
	if err != nil || result.Synced != 1 {
		t.Errorf("got %+v, %v, want the one player synced", result, err)
	}
}
