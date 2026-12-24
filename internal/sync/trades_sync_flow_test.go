package sync

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	watchSetSQL     = "SELECT DISTINCT lrp.sleeper_player_id"
	seasonLeagueSQL = "SELECT league_id, status, is_markis_league FROM league"
	tradeUpsertSQL  = "INSERT INTO leaguemate_transaction"
	tradeAssetSQL   = "INSERT INTO leaguemate_trade_asset"
	countAssetsSQL  = "SELECT count(*) FROM leaguemate_trade_asset"
)

// tradeScript scripts a database with a watch set of player p1, the given
// leagues and no stored trades. Statements in overrides win.
func tradeScript(leagues [][]any, overrides ...wireStmt) []wireStmt {
	return append(overrides,
		wireStmt{match: watchSetSQL, cols: []uint32{pgtype.TextOID}, reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{"p1"}}}
		}},
		wireStmt{
			match: seasonLeagueSQL, params: []uint32{pgtype.TextOID},
			cols:  []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID},
			reply: func(wireCall) wireReply { return wireReply{rows: leagues} },
		},
		wireStmt{match: tradeUpsertSQL},
		wireStmt{
			match: countAssetsSQL, params: []uint32{pgtype.TextOID}, cols: []uint32{pgtype.Int8OID},
			reply: func(wireCall) wireReply { return wireReply{rows: [][]any{{0}}} },
		},
		wireStmt{match: tradeAssetSQL},
	)
}

func tradeJSON(id, player string) string {
	return `{"transaction_id":"` + id + `","type":"trade","status":"complete","leg":5,"creator":"u1",
		"created":1790000000000,"status_updated":1790000001000,"roster_ids":[1,2],"consenter_ids":[1,2],
		"adds":{"` + player + `":2},"drops":{"` + player + `":1}}`
}

const week5State = `{"week":5,"season":"2026","season_type":"regular"}`

func TestTradesSyncStoresCompletedTradesOfActiveLeagues(t *testing.T) {
	database := newWireDB(t, tradeScript([][]any{
		{"mine", "in_season", true},
		{"drafting", "drafting", true},
		{"predraft", "pre_draft", false},
		{"nostatus", nil, false},
	})...)
	api := newWireSleeper(t, map[string]string{
		"/state/nfl": week5State,
		"/league/mine/transactions/5": `[` + tradeJSON("t1", "p1") + `,
			{"transaction_id":"w1","type":"waiver","status":"complete","adds":{"p1":2}},
			{"transaction_id":"t-failed","type":"trade","status":"failed","adds":{"p1":2}},
			{"type":"trade","status":"complete","adds":{"p1":2}}]`,
		"/league/nostatus/transactions/4": `not json`,
		"/league/nostatus/transactions/3": `[` + tradeJSON("t2", "p9") + `]`,
	})

	result, err := NewLeaguemateTradesSyncer(database.pool, api.client).Sync(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := (TradesSyncResult{TradesStored: 2, LeaguesScanned: 2, WeeksFailed: 1, Status: "ok"}); *result != want {
		t.Errorf("got %+v, want %+v", *result, want)
	}
	if season := database.calls(seasonLeagueSQL)[0].args[0]; season != "2026" {
		t.Errorf("leagues read for season %v, want Sleeper's current one", season)
	}
	// Three weeks by default, and a week that cannot be read does not stop the scan.
	wantPaths := []string{
		"/league/mine/transactions/5", "/league/mine/transactions/4", "/league/mine/transactions/3",
		"/league/nostatus/transactions/5", "/league/nostatus/transactions/4", "/league/nostatus/transactions/3",
	}
	if got := api.requested("/transactions/"); !slices.Equal(got, wantPaths) {
		t.Errorf("scanned %v, want %v", got, wantPaths)
	}

	trades := database.calls(tradeUpsertSQL)
	if len(trades) != 2 {
		t.Fatalf("stored %d trades, want t1 and t2", len(trades))
	}
	for i, want := range []map[string]any{
		{"transaction_id": "t1", "league_id": "mine", "is_markis_league": true, "involves_watch_set": true, "week": int32(5)},
		{"transaction_id": "t2", "league_id": "nostatus", "is_markis_league": false, "involves_watch_set": false},
	} {
		for column, value := range want {
			if got := trades[i].byCol[column]; got != value {
				t.Errorf("trade %d: %s = %v, want %v", i, column, got, value)
			}
		}
	}
	asset := database.calls(tradeAssetSQL)[0].byCol
	if asset["from_roster_id"] != int32(1) || asset["to_roster_id"] != int32(2) || asset["is_watch_set"] != true {
		t.Errorf("asset of t1 = %v, want p1 moving from roster 1 to 2, watched", asset)
	}
	if got := len(database.calls("commit")); got != 2 {
		t.Errorf("%d commits, want one per trade", got)
	}
}

// A trade that cannot be stored whole is rolled back, not counted, and does not
// keep the next trade from being stored.
func TestTradesSyncRollsBackFailedTradeAndGoesOn(t *testing.T) {
	database := newWireDB(t, tradeScript([][]any{{"mine", "in_season", true}},
		wireStmt{match: tradeAssetSQL, reply: func(call wireCall) wireReply {
			return wireReply{fails: call.byCol["transaction_id"] == "bad"}
		}})...)
	api := newWireSleeper(t, map[string]string{
		"/state/nfl":                  week5State,
		"/league/mine/transactions/5": `[` + tradeJSON("bad", "p1") + `,` + tradeJSON("good", "p1") + `]`,
	})

	result, err := NewLeaguemateTradesSyncer(database.pool, api.client).Sync(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if result.TradesStored != 1 {
		t.Errorf("TradesStored = %d, want only the good trade", result.TradesStored)
	}
	begins, commits, rollbacks := len(database.calls("begin")), len(database.calls("commit")), len(database.calls("rollback"))
	if begins != 2 || commits != 1 || rollbacks != 1 {
		t.Errorf("begin/commit/rollback = %d/%d/%d, want 2/1/1", begins, commits, rollbacks)
	}
}

func TestTradesSyncDoesNotCountTradeWithoutTransaction(t *testing.T) {
	failBegin := wireStmt{match: "begin", reply: func(wireCall) wireReply { return wireReply{fails: true} }}
	database := newWireDB(t, tradeScript([][]any{{"mine", "in_season", true}}, failBegin)...)
	api := newWireSleeper(t, map[string]string{
		"/state/nfl":                  week5State,
		"/league/mine/transactions/5": `[` + tradeJSON("t1", "p1") + `]`,
	})

	result, err := NewLeaguemateTradesSyncer(database.pool, api.client).Sync(t.Context(), 1)
	wantWireError(t, err)
	if result.TradesStored != 0 || len(database.calls(tradeUpsertSQL)) != 0 {
		t.Errorf("stored %d trades outside a transaction", result.TradesStored)
	}
}

// With a cut-off watch set or league list the sync would clear watch flags or
// skip leagues, so it must stop before it reads any trade.
func TestTradesSyncStopsOnIncompleteReads(t *testing.T) {
	for name, broken := range map[string]wireStmt{
		"watch set": {match: watchSetSQL, cols: []uint32{pgtype.TextOID}, reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{"p1"}}, fails: true}
		}},
		"leagues": {
			match: seasonLeagueSQL, params: []uint32{pgtype.TextOID},
			cols: []uint32{pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID},
			reply: func(wireCall) wireReply {
				return wireReply{rows: [][]any{{"mine", "in_season", true}}, fails: true}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			database := newWireDB(t, tradeScript(nil, broken)...)
			api := newWireSleeper(t, map[string]string{"/state/nfl": week5State})
			result, err := NewLeaguemateTradesSyncer(database.pool, api.client).Sync(t.Context(), 1)
			wantWireError(t, err)
			if result != nil {
				t.Errorf("got result %+v next to the error", *result)
			}
			if paths := api.requested("/transactions/"); len(paths) != 0 {
				t.Errorf("read trades %v after the failure", paths)
			}
		})
	}
}

// Sleeper sends null for adds and drops when a trade moves only picks.
func TestTradesSyncStoresPickOnlyTrade(t *testing.T) {
	database := newWireDB(t, tradeScript([][]any{{"mine", "in_season", true}})...)
	api := newWireSleeper(t, map[string]string{
		"/state/nfl": week5State,
		"/league/mine/transactions/5": `[{"transaction_id":"t1","type":"trade","status":"complete","leg":5,"adds":null,"drops":null,
			"draft_picks":[{"season":"2027","round":1,"roster_id":3,"previous_owner_id":4,"owner_id":5}]}]`,
	})
	result, err := NewLeaguemateTradesSyncer(database.pool, api.client).Sync(t.Context(), 1)
	if err != nil || result.TradesStored != 1 {
		t.Fatalf("got %+v, %v, want one trade", result, err)
	}
	if involves := database.calls(tradeUpsertSQL)[0].byCol["involves_watch_set"]; involves != false {
		t.Errorf("involves_watch_set = %v without players", involves)
	}
	assets := database.calls(tradeAssetSQL)
	if len(assets) != 1 {
		t.Fatalf("stored %d assets, want the pick", len(assets))
	}
	for column, want := range map[string]any{
		"pick_season": "2027", "pick_round": int32(1), "pick_roster_id": int32(3),
		"from_roster_id": int32(4), "to_roster_id": int32(5),
	} {
		if got := assets[0].byCol[column]; got != want {
			t.Errorf("%s = %v, want %v", column, got, want)
		}
	}
}

// A player who was dropped without going to another roster counts for the watch
// set like a traded one.
func TestTradesSyncRefreshesWatchFlagsOfStoredTrade(t *testing.T) {
	const refreshSQL = "UPDATE leaguemate_trade_asset SET is_watch_set"
	database := newWireDB(t, tradeScript([][]any{{"mine", "in_season", true}},
		wireStmt{
			match: countAssetsSQL, params: []uint32{pgtype.TextOID}, cols: []uint32{pgtype.Int8OID},
			reply: func(wireCall) wireReply { return wireReply{rows: [][]any{{2}}} },
		},
		wireStmt{match: refreshSQL, params: []uint32{pgtype.TextOID, pgtype.TextArrayOID}},
	)...)
	api := newWireSleeper(t, map[string]string{
		"/state/nfl": week5State,
		"/league/mine/transactions/5": `[{"transaction_id":"t1","type":"trade","status":"complete",
			"adds":{"p8":1},"drops":{"p8":2,"p1":1}}]`,
	})
	if _, err := NewLeaguemateTradesSyncer(database.pool, api.client).Sync(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	refreshed := database.calls(refreshSQL)
	if len(refreshed) != 1 || refreshed[0].args[0] != "t1" || !slices.Equal(refreshed[0].args[1].([]any), []any{"p1"}) {
		t.Errorf("refreshed %v, want the flags of t1 with p1 watched", refreshed)
	}
	if assets := database.calls(tradeAssetSQL); len(assets) != 0 {
		t.Errorf("wrote %d assets again", len(assets))
	}
}
