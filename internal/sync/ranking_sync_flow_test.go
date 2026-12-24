package sync

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	playerIDsSQL     = "SELECT id, sleeper_player_id FROM player"
	rankedNamesSQL   = "SELECT id, lower(full_name), team FROM player"
	injuryLookupSQL  = "SELECT id, sleeper_player_id, yahoo_id, lower(full_name), team FROM player"
	injuryUpdateSQL  = "UPDATE player SET injury_status"
	rankingUpsertSQL = "INSERT INTO player_ranking ("
	rankingLogSQL    = "INSERT INTO player_ranking_history"
	staleRankingSQL  = "DELETE FROM player_ranking"
)

var (
	mahomesID = uuid.MustParse("00000000-0000-7000-8000-000000000001")
	allenID   = uuid.MustParse("00000000-0000-7000-8000-000000000002")
	thomasID  = uuid.MustParse("00000000-0000-7000-8000-000000000003")
)

// rankingScript scripts the player table and the ranking writes. The upsert
// fails for Josh Allen. Statements in overrides win.
func rankingScript(overrides ...wireStmt) []wireStmt {
	return append(overrides,
		wireStmt{match: playerIDsSQL, cols: []uint32{pgtype.UUIDOID, pgtype.TextOID}, reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{mahomesID, "4046"}, {allenID, "4984"}, {thomasID, ""}}}
		}},
		wireStmt{
			match: rankedNamesSQL, cols: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID},
			reply: func(wireCall) wireReply {
				return wireReply{rows: [][]any{
					{mahomesID, "patrick mahomes", "KC"},
					{allenID, "josh allen", "BUF"},
					{thomasID, "brian thomas", "JAX"},
					{uuid.New(), "free agent", nil},
				}}
			},
		},
		wireStmt{match: rankingUpsertSQL, reply: func(call wireCall) wireReply {
			return wireReply{fails: call.byCol["player_id"] == [16]byte(allenID)}
		}},
		wireStmt{match: rankingLogSQL},
		wireStmt{
			match: staleRankingSQL, params: []uint32{pgtype.TextOID, pgtype.Int4OID, pgtype.UUIDArrayOID},
			reply: func(wireCall) wireReply { return wireReply{affected: 7} },
		},
	)
}

func serveRankings(t *testing.T, target *string, body string) {
	t.Helper()
	server := stubJSONServer(t, http.StatusOK, body, nil)
	t.Cleanup(server.Close)
	swapSyncURL(t, target, server.URL)
}

// checkStaleRemoval checks which players keep their row. A ranked player whose
// write failed must be among them.
func checkStaleRemoval(t *testing.T, call wireCall, source string, market int32, keep ...uuid.UUID) {
	t.Helper()
	kept := make([]any, len(keep))
	for i, id := range keep {
		kept[i] = [16]byte(id)
	}
	if call.args[0] != source || call.args[1] != market || !slices.Equal(call.args[2].([]any), kept) {
		t.Errorf("removed stale rows with %v, want %s market %d, keeping %v", call.args, source, market, keep)
	}
}

func checkColumns(t *testing.T, got, want map[string]any) {
	t.Helper()
	for column, value := range want {
		if got[column] != value {
			t.Errorf("%s = %v (%T), want %v", column, got[column], got[column], value)
		}
	}
}

// lastWith returns the last call that has value among its arguments. A failed
// batch may be sent again row by row, so the position of a call says little.
func lastWith(t *testing.T, calls []wireCall, value any) wireCall {
	t.Helper()
	for _, call := range slices.Backward(calls) {
		if slices.Contains(call.args, value) {
			return call
		}
	}
	t.Fatalf("no call with %v in %v", value, calls)
	return wireCall{}
}

func TestDynastyDaddySyncStoresRankings(t *testing.T) {
	database := newWireDB(t, rankingScript()...)
	serveRankings(t, &ddURL, `[
		{"sleeper_id":4046,"name_id":"patrickmahomesqb","position":"QB","team":"KC","overall_rank":"12",
		 "trade_value":5400.4,"sf_trade_value":null,"avg_adp":33.5,"percent_owned":99,"date":"2026-12-20T05:00:00Z"},
		{"sleeper_id":"4984","name_id":"joshallenqb","overall_rank":3},
		{"sleeper_id":"77","name_id":"2027early1stpi"},
		{"name_id":"nosleeperid"},
		{"sleeper_id":"404","name_id":"unknownwr"}]`)

	result, err := NewRankingsSyncer(database.pool).Sync(t.Context(), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	want := RankingsSyncResult{
		Fetched: 5, Matched: 1, SkippedPicks: 2, SkippedNoMatch: 1, RemovedStale: 7,
		Market: 14, Source: "Dynasty Daddy", Status: "ok",
	}
	if *result != want {
		t.Errorf("got %+v, want %+v", *result, want)
	}
	checkColumns(t, database.calls(rankingUpsertSQL)[0].byCol, map[string]any{
		"player_id": [16]byte(mahomesID), "source": "Dynasty Daddy", "market": int32(14),
		"position": "QB", "team": "KC", "overall_rank": int32(12), "trade_value": int32(5400),
		"sf_trade_value": nil, "avg_adp": "33.5", "percent_owned": "99",
	})
	date, ok := database.calls(rankingUpsertSQL)[0].byCol["data_date"].(time.Time)
	if !ok || !date.Equal(time.Date(2026, 12, 20, 5, 0, 0, 0, time.UTC)) {
		t.Errorf("data_date = %v, want the source's date", date)
	}
	checkStaleRemoval(t, database.calls(staleRankingSQL)[0], "Dynasty Daddy", 14, mahomesID, allenID)
}

// Without one matching record there is nothing to replace the stored rows with.
func TestDynastyDaddySyncKeepsRowsWhenNothingMatches(t *testing.T) {
	database := newWireDB(t, rankingScript()...)
	serveRankings(t, &ddURL, `[{"sleeper_id":"404","name_id":"unknownwr"}]`)
	result, err := NewRankingsSyncer(database.pool).Sync(t.Context(), 14, "Dynasty Daddy")
	if err != nil {
		t.Fatal(err)
	}
	if calls := database.calls(staleRankingSQL); len(calls) != 0 || result.RemovedStale != 0 {
		t.Errorf("removed rows with %v after a sync without matches", calls)
	}
}

func TestFantasyCalcSyncAllStoresEachFormat(t *testing.T) {
	database := newWireDB(t, rankingScript()...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("numQbs") + "/" + r.URL.Query().Get("numTeams") {
		case "1/12":
			_, _ = io.WriteString(w, `[
				{"player":{"sleeperId":"4046","position":"QB","maybeTeam":"KC"},"value":5000,"trend30Day":-250,
				 "overallRank":20,"positionRank":4,"redraftValue":3000,"maybeRosterPercent":0.5},
				{"player":{"sleeperId":"4984"},"value":4000},
				{"player":{"sleeperId":"404"},"value":1},
				{"player":{"sleeperId":null},"value":1},
				{"value":1}]`)
		case "2/12":
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = io.WriteString(w, `[{"player":{"sleeperId":"4046"},"value":8000},{"player":{"sleeperId":"4046"},"trend30Day":5}]`)
		}
	}))
	t.Cleanup(server.Close)
	swapSyncURL(t, &fcBase, server.URL)

	results, err := NewFantasyCalcSyncer(database.pool).SyncAll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Market 2 cannot be fetched, which must not keep market 3 from syncing.
	want := []FantasyCalcResult{
		{Market: 1, Label: "12t-1QB-PPR-none", Fetched: 5, Matched: 1, Skipped: 3, RemovedStale: 7},
		{Market: 3, Label: "10t-SF-HalfPPR-none", Fetched: 2, Matched: 2, RemovedStale: 7},
	}
	if !slices.Equal(results, want) {
		t.Errorf("got %+v, want %+v", results, want)
	}

	upserts := database.calls(rankingUpsertSQL)
	checkColumns(t, upserts[0].byCol, map[string]any{
		"player_id": [16]byte(mahomesID), "source": "FantasyCalc", "market": int32(1), "position": "QB", "team": "KC",
		"overall_rank": int32(20), "position_rank": int32(4), "redraft_value": int32(3000), "percent_owned": "50.00",
		"trade_value": int32(5000), "last_month_value": int32(5250), // worth 250 less than a month ago
	})
	checkColumns(t, upserts[len(upserts)-2].byCol, map[string]any{
		"market": int32(3), "trade_value": int32(8000), "last_month_value": int32(8000), "team": nil, "percent_owned": nil,
	})
	checkColumns(t, upserts[len(upserts)-1].byCol, map[string]any{"trade_value": nil, "last_month_value": nil})
	checkColumns(t, database.calls(rankingLogSQL)[0].byCol, map[string]any{
		"player_id": [16]byte(mahomesID), "market": int32(1), "trade_value": int32(5000),
		"overall_rank": int32(20), "position_rank": int32(4), "redraft_value": int32(3000),
	})
	checkStaleRemoval(t, database.calls(staleRankingSQL)[0], "FantasyCalc", 1, mahomesID, allenID)
}

const fpRankingsBody = `{"players":[
	{"player_name":"Patrick Mahomes II","team_id":"KC","position_id":"QB","rank":{"ECR":{"DYN":{"ALL":"15","QB":3}}}},
	{"player_name":"Josh Allen","team_id":"BUF","position_id":"QB","rank":{"ECR":{"DYN":{"ALL":2,"QB":1}}}},
	{"player_name":"Brian Thomas Jr.","team_id":"JAC","position_id":"WR","rank":{"ECR":{"DYN":{"ALL":9}}}},
	{"player_name":"Unknown Player","team_id":"KC","position_id":"WR","rank":{"ECR":{"DYN":{"ALL":300}}}},
	{"player_name":"Redraft Only","team_id":"KC","position_id":"WR","rank":{"ECR":{"STD":{"ALL":1}}}}]}`

func TestFPRankingsSyncStoresDynastyRanks(t *testing.T) {
	database := newWireDB(t, rankingScript()...)
	serveRankings(t, &fpRankingsURLFmt, fpRankingsBody)

	result, err := NewFPRankingsSyncer(database.pool, fpTestConfig(t, "key")).Sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := FPRankingsResult{Source: "FantasyPros ECR", PlayersWithDyn: 4, Matched: 2, Unmatched: 1, Status: "ok"}
	if *result != want {
		t.Errorf("got %+v, want %+v", *result, want)
	}
	upserts := database.calls(rankingUpsertSQL)
	checkColumns(t, upserts[0].byCol, map[string]any{
		"player_id": [16]byte(mahomesID), "source": "FantasyPros ECR", "market": int32(1),
		"position": "QB", "team": "KC", "overall_rank": int32(15), "position_rank": int32(3),
	})
	checkColumns(t, lastWith(t, upserts, [16]byte(thomasID)).byCol, map[string]any{
		"player_id": [16]byte(thomasID), "team": "JAX", "overall_rank": int32(9), "position_rank": int32(9),
	})
	checkStaleRemoval(t, database.calls(staleRankingSQL)[0], "FantasyPros ECR", 1, mahomesID, allenID, thomasID)
}

// A cut-off player list leaves ranked players unmatched, and unmatched players
// lose their stored rows.
func TestFPRankingsSyncStopsOnCutOffPlayerList(t *testing.T) {
	database := newWireDB(t, rankingScript(wireStmt{
		match: rankedNamesSQL, cols: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID},
		reply: func(wireCall) wireReply {
			return wireReply{rows: [][]any{{mahomesID, "patrick mahomes", "KC"}}, fails: true}
		},
	})...)
	serveRankings(t, &fpRankingsURLFmt, fpRankingsBody)
	_, err := NewFPRankingsSyncer(database.pool, fpTestConfig(t, "key")).Sync(t.Context())
	wantWireError(t, err)
	if len(database.calls(rankingUpsertSQL))+len(database.calls(staleRankingSQL)) != 0 {
		t.Error("wrote rankings after the failure")
	}
}

func injuryScript(lookupFails bool) []wireStmt {
	return []wireStmt{
		{
			match: injuryLookupSQL,
			cols:  []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID},
			reply: func(wireCall) wireReply {
				return wireReply{fails: lookupFails, rows: [][]any{
					{mahomesID, "4046", "30123", "patrick mahomes", "KC"},
					{allenID, "4984", "", "josh allen", "BUF"},
					{thomasID, "11631", nil, "brian thomas", "JAX"},
					{uuid.New(), nil, nil, nil, nil},
				}}
			},
		},
		{
			match: injuryUpdateSQL,
			params: []uint32{
				pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.UUIDOID,
			},
			reply: func(call wireCall) wireReply { return wireReply{fails: call.args[5] == [16]byte(allenID)} },
		},
	}
}

func TestFPInjuriesSyncUpdatesMatchedPlayers(t *testing.T) {
	database := newWireDB(t, injuryScript(false)...)
	serveRankings(t, &fpInjuriesURL, `{"injuries":[
		{"yahoo_id":30123,"name":"P. Mahomes","status":"Questionable","injury_type":"Ankle","comment":"Limited",
		 "practice_1":"DNP","practice_2":"Limited","practice_3":null,"practice_report_injury_type":"Right Ankle"},
		{"name":"Josh Allen","team_id":"BUF","status":"Out"},
		{"name":"Brian Thomas Jr.","team_id":"JAC","status":"Out","practice_report_injury_type":"Wrist"},
		{"name":"Nobody Known","team_id":"KC"}]}`)

	result, err := NewFPInjuriesSyncer(database.pool, fpTestConfig(t, "key")).Sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := (FPInjuriesResult{InjuriesFetched: 4, PlayersUpdated: 2, Unmatched: 1, Status: "ok"}); *result != want {
		t.Errorf("got %+v, want %+v", *result, want)
	}
	updates := database.calls(injuryUpdateSQL)
	for i, want := range [][]any{
		{"Questionable", "Ankle", "Limited", "Limited", "Right Ankle", [16]byte(mahomesID)},
		{"Out", "", "", "", "", [16]byte(allenID)},
		{"Out", "Wrist", "", "", "Wrist", [16]byte(thomasID)},
	} {
		if got := lastWith(t, updates, want[5]).args; !slices.Equal(got, want) {
			t.Errorf("update %d: got %v, want %v", i, got, want)
		}
	}
}

func TestFPInjuriesSyncStopsOnCutOffPlayerList(t *testing.T) {
	database := newWireDB(t, injuryScript(true)...)
	serveRankings(t, &fpInjuriesURL, `{"injuries":[{"yahoo_id":"30123","status":"Out"}]}`)
	_, err := NewFPInjuriesSyncer(database.pool, fpTestConfig(t, "key")).Sync(t.Context())
	wantWireError(t, err)
	if updates := database.calls(injuryUpdateSQL); len(updates) != 0 {
		t.Errorf("updated %d players after the failure", len(updates))
	}
}

// A failed download must leave the stored data alone.
func TestSyncsWriteNothingWhenSourceIsDown(t *testing.T) {
	down := stubJSONServer(t, http.StatusServiceUnavailable, "down", nil)
	t.Cleanup(down.Close)
	for _, target := range []*string{&ddURL, &fpRankingsURLFmt, &fpInjuriesURL} {
		swapSyncURL(t, target, down.URL)
	}
	database := newWireDB(t, rankingScript()...)
	cfg := fpTestConfig(t, "key")
	_, ddErr := NewRankingsSyncer(database.pool).Sync(t.Context(), 14, "")
	_, fpErr := NewFPRankingsSyncer(database.pool, cfg).Sync(t.Context())
	_, injuryErr := NewFPInjuriesSyncer(database.pool, cfg).Sync(t.Context())
	if ddErr == nil || fpErr == nil || injuryErr == nil {
		t.Errorf("errors: rankings %v, FP rankings %v, FP injuries %v, want one from each", ddErr, fpErr, injuryErr)
	}
	if calls := database.calls(""); len(calls) != 0 {
		t.Errorf("ran %d statements", len(calls))
	}
}

// A player list that breaks off midway must not be mistaken for the whole list:
// removing "stale" rows would delete the ranking of every player that is missing.
func TestRankingSyncsStopOnCutOffPlayerList(t *testing.T) {
	cutOff := wireStmt{match: playerIDsSQL, cols: []uint32{pgtype.UUIDOID, pgtype.TextOID}, reply: func(wireCall) wireReply {
		return wireReply{rows: [][]any{{mahomesID, "4046"}}, fails: true}
	}}
	serveRankings(t, &ddURL, `[{"sleeper_id":"4046"},{"sleeper_id":"4984"}]`)
	serveRankings(t, &fcBase, `[{"player":{"sleeperId":"4046"},"value":1},{"player":{"sleeperId":"4984"},"value":2}]`)
	for name, run := range map[string]func(*wireDB) error{
		"Dynasty Daddy": func(database *wireDB) error {
			_, err := NewRankingsSyncer(database.pool).Sync(t.Context(), 14, "")
			return err
		},
		"FantasyCalc": func(database *wireDB) error {
			_, err := NewFantasyCalcSyncer(database.pool).SyncAll(t.Context())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			database := newWireDB(t, rankingScript(cutOff)...)
			err := run(database)
			if len(database.calls(rankingUpsertSQL))+len(database.calls(staleRankingSQL)) != 0 {
				t.Error("changed rankings after the failure")
			}
			wantWireError(t, err)
		})
	}
}
