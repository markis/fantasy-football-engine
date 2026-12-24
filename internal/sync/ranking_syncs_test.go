package sync

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"ff-engine/internal/models"
)

const (
	rankedPlayerA = "00000000-0000-0000-0000-0000000000a4"
	rankedPlayerB = "00000000-0000-0000-0000-0000000000b4"
)

// rankedPlayers is the player table: Sleeper id "a" and "b" are known.
var rankedPlayers = syncSQLReply{
	match: "SELECT id, sleeper_player_id FROM player",
	rows:  [][]string{{rankedPlayerA, "a"}, {rankedPlayerB, "b"}, {uuid.NewString(), ""}},
}

// serveRankingSource points a source's URL variable at a server run by handler.
func serveRankingSource(t *testing.T, target *string, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	original := *target
	t.Cleanup(func() { *target = original })
	*target = server.URL
}

func answerRankingSource(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

func TestRankingsSync_StoresMatchedPlayers(t *testing.T) {
	serveRankingSource(t, &ddURL, answerRankingSource(`[
		{"sleeper_id":"a","name_id":"playera","position":"RB","trade_value":7000,"sf_trade_value":6500,"date":"2026-11-05"},
		{"sleeper_id":"unknown","name_id":"nobody"},
		{"sleeper_id":"b","name_id":"2027early1pi"},
		{"sleeper_id":null,"name_id":"no id"}]`))
	pool, pg := newSyncPostgresScript(t, rankedPlayers, syncSQLReply{match: "DELETE FROM player_ranking", tag: "DELETE 4"})

	result, err := NewRankingsSyncer(pool).Sync(t.Context(), 14, "")
	want := RankingsSyncResult{
		Fetched: 4, Matched: 1, SkippedPicks: 2, SkippedNoMatch: 1, RemovedStale: 4,
		Market: 14, Source: "Dynasty Daddy", Status: "ok",
	}
	if err != nil || *result != want {
		t.Fatalf("Sync() = %+v, %v, want %+v", result, err, want)
	}
	pg.wantOne(t, "INSERT INTO player_ranking (player_id, source, market, name_id, position,",
		"VALUES ( '"+rankedPlayerA+"' , 'Dynasty Daddy' , '14' , 'playera' , 'RB' , null ,", "'7000' , '6500'",
		"'2026-11-05 00:00:00Z' , CURRENT_DATE)")
	pg.wantOne(t, "DELETE FROM player_ranking", "source = 'Dynasty Daddy'", "market = '14'", "'{"+rankedPlayerA+"}'")
}

// Without a match, "delete everything that is not fresh" would empty the source.
func TestRankingsSync_KeepsStoredRankingsWithoutMatches(t *testing.T) {
	serveRankingSource(t, &ddURL, answerRankingSource(`[{"sleeper_id":"unknown","name_id":"x"}]`))
	pool, pg := newSyncPostgresScript(t, rankedPlayers)
	result, err := NewRankingsSyncer(pool).Sync(t.Context(), 1, "Other")
	if err != nil || result.Source != "Other" || result.Matched != 0 {
		t.Errorf("Sync() = %+v, %v", result, err)
	}
	pg.wantNone(t, "DELETE")
}

func TestRankingsSync_ReportsFailures(t *testing.T) {
	pool, pg := newSyncPostgresScript(t, rankedPlayers)
	serveRankingSource(t, &ddURL, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		w.WriteHeader(http.StatusBadGateway)
	})
	if result, err := NewRankingsSyncer(pool).Sync(t.Context(), 1, ""); err == nil {
		t.Errorf("Sync() = %+v for a failed download", result)
	}
	if len(pg.containing()) != 0 {
		t.Errorf("statements ran after a failed download: %q", pg.containing())
	}

	serveRankingSource(t, &ddURL, answerRankingSource(`[]`))
	pool.Close()
	if result, err := NewRankingsSyncer(pool).Sync(t.Context(), 1, ""); err == nil {
		t.Errorf("Sync() = %+v without a database", result)
	}
}

func TestFantasyCalcSyncAll_StoresEveryFormat(t *testing.T) {
	serveRankingSource(t, &fcBase, answerRankingSource(`[
		{"player":{"sleeperId":"a","position":"RB","maybeTeam":"PHI"},
		 "maybeRosterPercent":0.98765,"value":7000,"trend30Day":-250,"overallRank":3,"positionRank":1,"redraftValue":6800},
		{"player":{"sleeperId":"b","position":"QB"},"overallRank":9},
		{"player":{"sleeperId":"unknown"},"value":1},
		{"player":{"sleeperId":null},"value":1},
		{"value":1}]`))
	pool, pg := newSyncPostgresScript(t, rankedPlayers, syncSQLReply{match: "DELETE FROM player_ranking", tag: "DELETE 2"})

	results, err := NewFantasyCalcSyncer(pool).SyncAll(t.Context())
	if err != nil || len(results) != len(models.FormatCombos) {
		t.Fatalf("SyncAll() = %+v, %v, want one result per format", results, err)
	}
	for i, combo := range models.FormatCombos {
		want := FantasyCalcResult{Market: combo.Market, Label: combo.Label, Fetched: 5, Matched: 2, Skipped: 3, RemovedStale: 2}
		if results[i] != want {
			t.Errorf("result %d = %+v, want %+v", i, results[i], want)
		}
	}
	// Last month's value is today's minus the 30-day trend.
	pg.wantOne(t, "INSERT INTO player_ranking (", "'"+rankedPlayerA+"' , 'FantasyCalc' , '1' ,",
		"'RB' , 'PHI' , '3' , '1' , '7000' , '7250' , '6800' , '98.77'")
	pg.wantOne(t, "INSERT INTO player_ranking (", "'"+rankedPlayerB+"' , 'FantasyCalc' , '1' ,",
		"'QB' , null , '9' , null , null , null , null , null")
	pg.wantOne(t, "INSERT INTO player_ranking_history", rankedPlayerA, "'2' , CURRENT_DATE, '7000' , '3' , '1' , '6800'")
	pg.wantOne(t, "DELETE FROM player_ranking", "market = '3'", rankedPlayerA+","+rankedPlayerB)
}

func TestFantasyCalcSyncAll_SkipsFailedFormat(t *testing.T) {
	failing := models.FormatCombos[1]
	serveRankingSource(t, &fcBase, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tep") == failing.TEP {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`[]`))
	})
	pool, _ := newSyncPostgresScript(t, rankedPlayers)
	results, err := NewFantasyCalcSyncer(pool).SyncAll(t.Context())
	if err != nil || len(results) != len(models.FormatCombos)-1 {
		t.Fatalf("SyncAll() = %+v, %v, want the other formats", results, err)
	}
	for _, result := range results {
		if result.Market == failing.Market {
			t.Errorf("the failed format has a result: %+v", result)
		}
	}
}

func TestFantasyCalcSyncAll_NeedsPlayers(t *testing.T) {
	requests := 0
	serveRankingSource(t, &fcBase, func(http.ResponseWriter, *http.Request) { requests++ })
	pool, _ := newSyncPostgresScript(t)
	pool.Close()
	if results, err := NewFantasyCalcSyncer(pool).SyncAll(t.Context()); err == nil || requests != 0 {
		t.Errorf("SyncAll() = %+v, %v after %d requests, want an error before any", results, err, requests)
	}
}

func TestRankingFetches_ReportUnreachableServer(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, target := range []*string{&ddURL, &fcBase} {
		original := *target
		t.Cleanup(func() { *target = original })
		*target = closed.URL
	}
	if _, err := NewRankingsSyncer(nil).fetchRankingsData(t.Context(), 1); err == nil || !strings.Contains(err.Error(), "fetch rankings") {
		t.Errorf("rankings error = %v", err)
	}
	if _, err := NewFantasyCalcSyncer(nil).fetchFantasyCalcData(t.Context(), models.FormatCombos[0]); err == nil ||
		!strings.Contains(err.Error(), "fetch FantasyCalc") {
		t.Errorf("FantasyCalc error = %v", err)
	}
}
