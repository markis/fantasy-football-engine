package sync

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestBatchingFPRankingsSyncStoresAndCleansUp(t *testing.T) {
	cfg := fpTestConfig(t, "secret")
	players := batchingTablePlayers(dbBatchSize + 2)
	records := make([]string, len(players), len(players)+1)
	for i, p := range players {
		// FantasyPros capitalizes names, the lookup holds them in lower case.
		records[i] = `{"player_name":"Player ` + p.sleeperID + `","team_id":"KC","position_id":"RB",` +
			`"rank":{"ECR":{"DYN":{"ALL":12,"RB":4}}}}`
	}
	// The position rank falls back to the overall rank.
	records[0] = strings.Replace(records[0], `,"RB":4`, "", 1)
	records = append(records, `{"player_name":"Nobody","team_id":"KC","position_id":"RB","rank":{"ECR":{"DYN":{"ALL":1}}}}`)
	batchingPointAtJSON(t, &fpRankingsURLFmt, func(*http.Request) (int, string) {
		return http.StatusOK, `{"players":` + batchingJSONList(records) + `}`
	})
	wire := newBatchingPlayerTable(t, players, nil)

	got, err := NewFPRankingsSyncer(wire.pool, cfg).Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := FPRankingsResult{
		Source: fpRankingsSource, PlayersWithDyn: len(records), Matched: len(players), Unmatched: 1, Status: "ok",
	}
	if *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}

	upserts := wire.applied("INSERT INTO player_ranking")
	batchingCheckRoundTrips(t, upserts, dbBatchSize, 2)
	for i, s := range upserts {
		posRank := "4"
		if i == 0 {
			posRank = "12"
		}
		if wantArgs := []string{players[i].id, fpRankingsSource, "1", "RB", "KC", "12", posRank}; !slices.Equal(s.args, wantArgs) {
			t.Fatalf("upsert %d has the arguments %q, want %q", i, s.args, wantArgs)
		}
	}
	batchingCheckStaleDelete(t, wire, fpRankingsSource, "1", players)
}

// Only a player with a dynasty rank is stored. A response without any must not
// wipe the rankings of the last sync.
func TestBatchingFPRankingsSyncIgnoresPlayersWithoutDynastyRank(t *testing.T) {
	cfg := fpTestConfig(t, "secret")
	records := []string{
		`{"player_name":"Player 0","team_id":"KC"}`,
		`{"player_name":"Player 0","team_id":"KC","rank":{}}`,
		`{"player_name":"Player 0","team_id":"KC","rank":{"ECR":{"PPR":{"ALL":1}}}}`,
		`{"player_name":"Player 0","team_id":"KC","rank":{"ECR":{"DYN":{"RB":1}}}}`,
	}
	batchingPointAtJSON(t, &fpRankingsURLFmt, func(*http.Request) (int, string) {
		return http.StatusOK, `{"players":` + batchingJSONList(records) + `}`
	})
	wire := newBatchingPlayerTable(t, batchingTablePlayers(1), nil)

	got, err := NewFPRankingsSyncer(wire.pool, cfg).Sync(context.Background())
	if err != nil || got.Matched != 0 {
		t.Fatalf("result = %+v, %v, want no match", got, err)
	}
	if n := len(wire.statements("player_ranking")); n != 0 {
		t.Errorf("%d ranking statements, want none", n)
	}
}

func TestBatchingFantasyProsSyncsReportFailures(t *testing.T) {
	cfg := fpTestConfig(t, "secret")
	wire := newBatchingPlayerTable(t, batchingTablePlayers(1), nil)
	unavailable := func(*http.Request) (int, string) { return http.StatusServiceUnavailable, "" }
	batchingPointAtJSON(t, &fpRankingsURLFmt, unavailable)
	batchingPointAtJSON(t, &fpInjuriesURL, unavailable)
	rankings, injuries := NewFPRankingsSyncer(wire.pool, cfg), NewFPInjuriesSyncer(wire.pool, cfg)
	if _, err := rankings.Sync(context.Background()); !errors.Is(err, errFPRankingsHTTP) {
		t.Errorf("rankings: err = %v, want errFPRankingsHTTP", err)
	}
	if _, err := injuries.Sync(context.Background()); !errors.Is(err, errFPInjuriesHTTP) {
		t.Errorf("injuries: err = %v, want errFPInjuriesHTTP", err)
	}

	empty := func(*http.Request) (int, string) { return http.StatusOK, `{}` }
	batchingPointAtJSON(t, &fpRankingsURLFmt, empty)
	batchingPointAtJSON(t, &fpInjuriesURL, empty)
	wire.pool.Close()
	if got, err := rankings.Sync(context.Background()); err == nil {
		t.Errorf("rankings: result = %+v without an error although the database is gone", got)
	}
	if got, err := injuries.Sync(context.Background()); err == nil {
		t.Errorf("injuries: result = %+v without an error although the database is gone", got)
	}
}

func TestBatchingFPInjuriesSyncMatchesAndNormalizes(t *testing.T) {
	cfg := fpTestConfig(t, "secret")
	players := batchingTablePlayers(2)
	batchingPointAtJSON(t, &fpInjuriesURL, func(*http.Request) (int, string) {
		return http.StatusOK, `{"injuries":[
			{"yahoo_id":"y0","name":"Other Name","team_id":"SF","status":"Out","injury_type":"Knee","comment":"Surgery",
			 "practice_1":"FP","practice_2":"DNP","practice_report_injury_type":"Left knee"},
			{"yahoo_id":"y999","name":"PLAYER 1","team_id":"KC","status":"Questionable","injury_type":null,"comment":null,
			 "practice_report_injury_type":"Ankle"},
			{"name":"Player 1","team_id":"SF","status":"Out"}
		]}`
	})
	wire := newBatchingPlayerTable(t, players, nil)

	got, err := NewFPInjuriesSyncer(wire.pool, cfg).Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (FPInjuriesResult{InjuriesFetched: 3, PlayersUpdated: 2, Unmatched: 1, Status: "ok"}); *got != want {
		t.Errorf("result = %+v, want %+v", *got, want)
	}
	updates := wire.applied("UPDATE player SET")
	want := [][]string{
		{"Out", "Knee", "Surgery", "DNP", "Left knee", players[0].id}, // by Yahoo id
		{"Questionable", "Ankle", "", "", "Ankle", players[1].id},     // by name and team
	}
	if len(updates) != len(want) {
		t.Fatalf("sent %d updates, want %d", len(updates), len(want))
	}
	for i := range want {
		if !slices.Equal(updates[i].args, want[i]) {
			t.Errorf("update %d has the arguments %q, want %q", i, updates[i].args, want[i])
		}
	}
}

func TestBatchingFPInjuriesSyncCountsAcrossBatches(t *testing.T) {
	cfg := fpTestConfig(t, "secret")
	players := batchingTablePlayers(dbBatchSize + 3)
	records := make([]string, len(players))
	for i, p := range players {
		records[i] = `{"yahoo_id":"` + p.yahooID + `","status":"Out"}`
	}
	batchingPointAtJSON(t, &fpInjuriesURL, func(*http.Request) (int, string) {
		return http.StatusOK, `{"injuries":` + batchingJSONList(records) + `}`
	})
	rejected := players[dbBatchSize+1].id
	wire := newBatchingPlayerTable(t, players, func(s batchingWireStmt) batchingWireReply {
		if strings.Contains(s.sql, "UPDATE player SET") && s.args[5] == rejected {
			return batchingWireReply{fail: "rejected"}
		}
		return batchingWireReply{}
	})

	got, err := NewFPInjuriesSyncer(wire.pool, cfg).Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.PlayersUpdated != len(players)-1 || got.Unmatched != 0 {
		t.Errorf("result = %+v, want all %d players but the rejected one updated", *got, len(players))
	}
	updated := make(map[string]int)
	for _, s := range wire.applied("UPDATE player SET") {
		updated[s.args[5]]++
	}
	for _, p := range players {
		if n := updated[p.id]; (n == 1) == (p.id == rejected) {
			t.Errorf("player %s was updated %d times", p.sleeperID, n)
		}
	}
}
