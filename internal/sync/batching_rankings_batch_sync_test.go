package sync

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"ff-engine/internal/models"
)

func batchingDDRecords(players []batchingTablePlayer) []string {
	records := make([]string, len(players))
	for i, p := range players {
		records[i] = `{"sleeper_id":"` + p.sleeperID + `","name_id":"name` + p.sleeperID + `","trade_value":7000,"date":"2026-12-23"}`
	}
	return records
}

func TestBatchingRankingsSyncStoresAndCleansUp(t *testing.T) {
	players := batchingTablePlayers(dbBatchSize + 1)
	records := append(batchingDDRecords(players),
		`{"sleeper_id":"9999","name_id":"unknownplayer"}`,
		`{"sleeper_id":"1","name_id":"2027early1stpi"}`,
		`{"sleeper_id":null,"name_id":"nobody"}`,
	)
	batchingPointAtJSON(t, &ddURL, func(*http.Request) (int, string) { return http.StatusOK, batchingJSONList(records) })
	wire := newBatchingPlayerTable(t, players, func(s batchingWireStmt) batchingWireReply {
		if strings.Contains(s.sql, "DELETE FROM player_ranking") {
			return batchingWireReply{tag: "DELETE 3"}
		}
		return batchingWireReply{}
	})

	got, err := NewRankingsSyncer(wire.pool).Sync(context.Background(), 14, "")
	if err != nil {
		t.Fatal(err)
	}
	want := RankingsSyncResult{
		Fetched: len(records), Matched: len(players), SkippedPicks: 2, SkippedNoMatch: 1,
		RemovedStale: 3, Market: 14, Source: "Dynasty Daddy", Status: "ok",
	}
	if *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}

	upserts := wire.applied("INSERT INTO player_ranking")
	batchingCheckRoundTrips(t, upserts, dbBatchSize, 1)
	for i, s := range upserts {
		if s.args[0] != players[i].id || s.args[1] != "Dynasty Daddy" || s.args[2] != "14" || s.args[3] != "name"+players[i].sleeperID {
			t.Fatalf("upsert %d has the arguments %q, want those of player %s", i, s.args, players[i].id)
		}
	}
	batchingCheckStaleDelete(t, wire, "Dynasty Daddy", "14", players)
}

// The source still ranks a player whose row the database rejects, so the player
// keeps the ranking stored earlier.
func TestBatchingRankingsSyncRejectedRowOnlyLosesItself(t *testing.T) {
	players := batchingTablePlayers(5)
	batchingPointAtJSON(t, &ddURL, func(*http.Request) (int, string) { return http.StatusOK, batchingJSONList(batchingDDRecords(players)) })
	wire := newBatchingPlayerTable(t, players, func(s batchingWireStmt) batchingWireReply {
		if strings.Contains(s.sql, "INSERT INTO player_ranking") && s.args[0] == players[2].id {
			return batchingWireReply{fail: "rejected"}
		}
		return batchingWireReply{}
	})
	if _, err := NewRankingsSyncer(wire.pool).Sync(context.Background(), 14, "Dynasty Daddy"); err != nil {
		t.Fatal(err)
	}
	if n := len(wire.applied("INSERT INTO player_ranking")); n != 4 {
		t.Errorf("stored %d rankings, want the 4 that were not rejected", n)
	}
	batchingCheckStaleDelete(t, wire, "Dynasty Daddy", "14", players)
}

// Without a single match the stored rankings are the best there is.
func TestBatchingRankingsSyncKeepsRankingsWithoutFreshOnes(t *testing.T) {
	batchingPointAtJSON(t, &ddURL, func(*http.Request) (int, string) { return http.StatusOK, `[]` })
	wire := newBatchingPlayerTable(t, batchingTablePlayers(1), nil)
	got, err := NewRankingsSyncer(wire.pool).Sync(context.Background(), 14, "")
	if err != nil || got.Fetched != 0 || got.RemovedStale != 0 {
		t.Fatalf("result = %+v, %v, want an empty sync", got, err)
	}
	if n := len(wire.statements("player_ranking")); n != 0 {
		t.Errorf("an empty response caused %d ranking statements, want none", n)
	}
}

func TestBatchingRankingsSyncReportsFailures(t *testing.T) {
	batchingPointAtJSON(t, &ddURL, func(*http.Request) (int, string) { return http.StatusBadGateway, "" })
	wire := newBatchingPlayerTable(t, batchingTablePlayers(1), nil)
	if _, err := NewRankingsSyncer(wire.pool).Sync(context.Background(), 14, ""); !errors.Is(err, errRankingsHTTP) {
		t.Errorf("err = %v, want errRankingsHTTP", err)
	}
	if n := len(wire.statements("player_ranking")); n != 0 {
		t.Errorf("a failed fetch caused %d ranking statements, want none", n)
	}

	batchingPointAtJSON(t, &ddURL, func(*http.Request) (int, string) { return http.StatusOK, `[]` })
	wire.pool.Close()
	if got, err := NewRankingsSyncer(wire.pool).Sync(context.Background(), 14, ""); err == nil {
		t.Errorf("result = %+v without an error although the database is gone", got)
	}
}

func batchingFCRecords(players []batchingTablePlayer) []string {
	records := make([]string, len(players))
	for i, p := range players {
		records[i] = `{"player":{"sleeperId":"` + p.sleeperID + `","position":"WR"},"value":5000,"overallRank":3}`
	}
	return records
}

// Each format is synced on its own: one that cannot be fetched is left out, and
// its stored rankings are not touched.
func TestBatchingFantasyCalcSyncAllFormats(t *testing.T) {
	const perPlayer = 2 // a ranking and its history row
	players := batchingTablePlayers(dbBatchSize/perPlayer + 1)
	records := append(batchingFCRecords(players),
		`{"player":{"sleeperId":null},"value":1}`,
		`{"player":{"sleeperId":"9999"},"value":1}`,
		`{"value":1}`,
	)
	batchingPointAtJSON(t, &fcBase, func(r *http.Request) (int, string) {
		if r.URL.Query().Get("numTeams") == "10" {
			return http.StatusInternalServerError, ""
		}
		return http.StatusOK, batchingJSONList(records)
	})
	wire := newBatchingPlayerTable(t, players, func(s batchingWireStmt) batchingWireReply {
		if strings.Contains(s.sql, "DELETE FROM player_ranking") {
			return batchingWireReply{tag: "DELETE 4"}
		}
		return batchingWireReply{}
	})

	got, err := NewFantasyCalcSyncer(wire.pool).SyncAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("synced %d formats, want the 2 of 3 that could be fetched: %+v", len(got), got)
	}
	for i, r := range got {
		combo := models.FormatCombos[i]
		want := FantasyCalcResult{
			Market: combo.Market, Label: combo.Label, Fetched: len(records), Matched: len(players), Skipped: 3, RemovedStale: 4,
		}
		if r != want {
			t.Errorf("format %d: result = %+v, want %+v", i, r, want)
		}
	}
	batchingCheckRoundTrips(t, wire.applied("INSERT INTO player_ranking"), dbBatchSize, perPlayer, dbBatchSize, perPlayer)
	if n := len(wire.applied("INSERT INTO player_ranking_history")); n != 2*len(players) {
		t.Errorf("stored %d history rows, want one per player and format (%d)", n, 2*len(players))
	}
	batchingCheckStaleDelete(t, wire, "FantasyCalc", "1", players)
	batchingCheckStaleDelete(t, wire, "FantasyCalc", "2", players)
	if n := len(wire.statements("DELETE FROM player_ranking")); n != 2 {
		t.Errorf("%d cleanups, want none for the format that was not fetched", n)
	}
}

func TestBatchingFantasyCalcRejectedHistoryKeepsRanking(t *testing.T) {
	players := batchingTablePlayers(3)
	batchingPointAtJSON(t, &fcBase, func(*http.Request) (int, string) { return http.StatusOK, batchingJSONList(batchingFCRecords(players)) })
	wire := newBatchingPlayerTable(t, players, func(s batchingWireStmt) batchingWireReply {
		if strings.Contains(s.sql, "player_ranking_history") && s.args[0] == players[1].id {
			return batchingWireReply{fail: "rejected"}
		}
		return batchingWireReply{}
	})
	if _, err := NewFantasyCalcSyncer(wire.pool).SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	formats := len(models.FormatCombos)
	if n := len(wire.applied("INSERT INTO player_ranking (")); n != formats*3 {
		t.Errorf("stored %d rankings, want all %d", n, formats*3)
	}
	if n := len(wire.applied("INSERT INTO player_ranking_history")); n != formats*2 {
		t.Errorf("stored %d history rows, want the %d that were not rejected", n, formats*2)
	}
}

func TestBatchingFantasyCalcSyncAllReportsLostDatabase(t *testing.T) {
	wire := newBatchingPlayerTable(t, nil, nil)
	wire.pool.Close()
	if got, err := NewFantasyCalcSyncer(wire.pool).SyncAll(context.Background()); err == nil {
		t.Fatalf("results = %+v without an error although the database is gone", got)
	}
}
