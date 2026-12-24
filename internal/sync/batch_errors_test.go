package sync

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/models"
	"ff-engine/internal/sleeper"
)

func alwaysFails(wireCall) wireReply { return wireReply{fails: true} }

// rankingSyncs runs each sync of player_ranking against sources that rank two
// known players.
func rankingSyncs(t *testing.T) map[string]func(context.Context, *wireDB) error {
	t.Helper()
	serveRankings(t, &ddURL, `[{"sleeper_id":"4046"},{"sleeper_id":"4984"}]`)
	serveRankings(t, &fcBase, `[{"player":{"sleeperId":"4046"},"value":1},{"player":{"sleeperId":"4984"},"value":2}]`)
	serveRankings(t, &fpRankingsURLFmt, fpRankingsBody)
	cfg := fpTestConfig(t, "key")
	return map[string]func(context.Context, *wireDB) error{
		"Dynasty Daddy": func(ctx context.Context, database *wireDB) error {
			_, err := NewRankingsSyncer(database.pool).Sync(ctx, 14, "")
			return err
		},
		"FantasyCalc": func(ctx context.Context, database *wireDB) error {
			_, err := NewFantasyCalcSyncer(database.pool).SyncAll(ctx)
			return err
		},
		"FantasyPros": func(ctx context.Context, database *wireDB) error {
			_, err := NewFPRankingsSyncer(database.pool, cfg).Sync(ctx)
			return err
		},
	}
}

func TestRankingSyncs_ReportFailedWrites(t *testing.T) {
	for name, run := range rankingSyncs(t) {
		t.Run(name+", no ranking stored", func(t *testing.T) {
			database := newWireDB(t, rankingScript(wireStmt{match: rankingUpsertSQL, reply: alwaysFails})...)
			if err := run(t.Context(), database); !errors.Is(err, errNothingStored) {
				t.Errorf("error = %v, want errNothingStored", err)
			}
		})
		t.Run(name+", stale rankings not removed", func(t *testing.T) {
			database := newWireDB(t, rankingScript(wireStmt{
				match: staleRankingSQL, params: []uint32{pgtype.TextOID, pgtype.Int4OID, pgtype.UUIDArrayOID}, reply: alwaysFails,
			})...)
			wantWireError(t, run(t.Context(), database))
		})
	}
}

func TestFantasyCalcSyncAll_ReportsOutageAndCancellation(t *testing.T) {
	requests := 0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serveRankingSource(t, &fcBase, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	syncer := NewFantasyCalcSyncer(newWireDB(t, rankingScript()...).pool)
	if _, err := syncer.SyncAll(ctx); !errors.Is(err, errFantasyCalcHTTP) {
		t.Errorf("error = %v, want errFantasyCalcHTTP", err)
	}
	if requests != len(models.FormatCombos) {
		t.Errorf("%d requests, want one per format", requests)
	}

	requests = 0
	serveRankingSource(t, &fcBase, func(http.ResponseWriter, *http.Request) {
		requests++
		cancel()
	})
	if _, err := syncer.SyncAll(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if requests != 1 {
		t.Errorf("%d requests, want none after the cancellation", requests)
	}
}

func TestFPInjuriesSync_ReportsWhenNothingIsStored(t *testing.T) {
	database := newWireDB(t, injuryScript(false)...)
	serveRankings(t, &fpInjuriesURL, `{"injuries":[{"name":"Josh Allen","team_id":"BUF","status":"Out"}]}`)
	if got, err := NewFPInjuriesSyncer(database.pool, fpTestConfig(t, "key")).Sync(t.Context()); !errors.Is(err, errNothingStored) {
		t.Errorf("got %+v, %v; want errNothingStored", got, err)
	}
}

// The batch is rejected because of its second player, so the players are stored
// one at a time. A run that ends after the first of them is not complete.
func TestFPInjuriesSync_StopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	script := injuryScript(false)
	update, rejected := script[1].reply, 0
	script[1].reply = func(call wireCall) wireReply {
		reply := update(call)
		if reply.fails {
			rejected++
		}
		if rejected == 2 {
			cancel()
		}
		return reply
	}
	serveRankings(t, &fpInjuriesURL, `{"injuries":[{"yahoo_id":30123},{"name":"Josh Allen","team_id":"BUF"}]}`)
	got, err := NewFPInjuriesSyncer(newWireDB(t, script...).pool, fpTestConfig(t, "key")).Sync(ctx)
	if !errors.Is(err, context.Canceled) || got == nil || got.PlayersUpdated != 1 {
		t.Errorf("got %+v, %v; want 1 player and context.Canceled", got, err)
	}
}

func TestPlayerSync_CountsStoredPlayersOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		dump    string
		want    int
		wantErr error
	}{
		"one of two":  {`{"bad":{"active":true},"1":{"active":true}}`, 1, nil},
		"none stored": {`{"bad":{"active":true}}`, 0, errNothingStored},
	} {
		t.Run(name, func(t *testing.T) {
			database := newWireDB(t, positionCounts(false), wireStmt{match: playerUpsertMatch, reply: func(call wireCall) wireReply {
				return wireReply{fails: call.byCol["sleeper_player_id"] == "bad"}
			}})
			api := newWireSleeper(t, map[string]string{"/players/nfl": tc.dump})
			got, err := NewPlayerSyncer(database.pool, api.client).Sync(t.Context())
			if !errors.Is(err, tc.wantErr) || got == nil || got.Synced != tc.want {
				t.Errorf("got %+v, %v; want %d players and error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// ownRosters serves a roster of the test owner with player 1 in every league.
func ownRosters() map[string]string {
	routes := map[string]string{}
	for id := range testLeagueFormats {
		routes["/league/"+id+"/rosters"] = `[{"owner_id":"` + testOwnerID + `","players":["1"]}]`
	}
	return routes
}

// Without the values every team would look like it is tanking.
func TestTeamAssess_FailedValuationIsNotAnAssessment(t *testing.T) {
	stmt := valuationStmt([]any{"1", "Name", "QB", 25, 5000, 5000, 5000})
	healthy := stmt.reply
	for name, rows := range map[string][][]any{"query fails": nil, "query is cut off": healthy(wireCall{}).rows} {
		t.Run(name, func(t *testing.T) {
			stmt.reply = func(wireCall) wireReply { return wireReply{rows: rows, fails: true} }
			got, err := newTestTeamAssessor(newWireDB(t, stmt).pool, newWireSleeper(t, ownRosters()).client).Assess(t.Context())
			wantWireError(t, err)
			if got == nil || got.LeaguesAssessed != 0 {
				t.Errorf("got %+v, want no league assessed", got)
			}
		})
	}
}

func TestTeamAssess_StopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stmt := valuationStmt()
	stmt.reply = func(wireCall) wireReply {
		cancel()
		return wireReply{fails: true}
	}
	database := newWireDB(t, stmt)
	if _, err := newTestTeamAssessor(database.pool, newWireSleeper(t, ownRosters()).client).Assess(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if n := len(database.calls(valuePlayersSQL)); n != 1 {
		t.Errorf("valued %d teams, want 1", n)
	}
}

func TestLeaguemateAssess_ReportsOutageAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	broken := func(reply func(wireCall) wireReply) *wireDB {
		return newWireDB(t, signalScript([]string{"alex", "blair"}, wireStmt{
			match: managerNameSQL, params: []uint32{pgtype.TextOID}, cols: []uint32{pgtype.TextOID, pgtype.TextOID}, reply: reply,
		})...)
	}
	_, err := NewLeaguemateAssessor(broken(alwaysFails).pool, newDossierLLM(t).client).Assess(ctx, 5)
	wantWireError(t, err)

	database := broken(func(wireCall) wireReply {
		cancel()
		return wireReply{fails: true}
	})
	if _, err := NewLeaguemateAssessor(database.pool, newDossierLLM(t).client).Assess(ctx, 5); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if n := len(database.calls(managerNameSQL)); n != 1 {
		t.Errorf("looked at %d managers, want 1", n)
	}
}

func TestLeaguemateSync_ReportsWhenNoLeagueIsStored(t *testing.T) {
	fakeDB := newFakeLeaguemateDB()
	fakeDB.failOnSQL = "COMMIT"
	server := newMockSleeperServer(t, leaguemateOutcomeRoutes("2026"))
	got, err := newTestLeaguemateSyncer(fakeDB, sleeper.New(server.URL)).Sync(t.Context(), 15, "2026")
	if !errors.Is(err, errNothingStored) || got == nil || got.Status != statusPartial {
		t.Errorf("got %+v, %v; want errNothingStored", got, err)
	}
}

func TestTradesSync_ReportsOutages(t *testing.T) {
	leagues := [][]any{{"a", "in_season", true}, {"b", "in_season", true}}
	oneTrade := map[string]string{"/state/nfl": week5State, "/league/a/transactions/5": `[` + tradeJSON("t1", "p1") + `]`}

	t.Run("no trade can be stored", func(t *testing.T) {
		database := newWireDB(t, tradeScript(leagues, wireStmt{match: tradeUpsertSQL, reply: alwaysFails})...)
		_, err := NewLeaguemateTradesSyncer(database.pool, newWireSleeper(t, oneTrade).client).Sync(t.Context(), 1)
		wantWireError(t, err)
	})
	t.Run("some failures are counted", func(t *testing.T) {
		routes := map[string]string{
			"/state/nfl": week5State, "/league/a/transactions/5": "not json",
			"/league/b/transactions/5": `[` + tradeJSON("t1", "p1") + `]`, "/league/b/transactions/4": `[]`, "/league/a/transactions/4": `[]`,
		}
		database := newWireDB(t, tradeScript(leagues, wireStmt{match: tradeUpsertSQL, reply: alwaysFails})...)
		got, err := NewLeaguemateTradesSyncer(database.pool, newWireSleeper(t, routes).client).Sync(t.Context(), 2)
		wantWireError(t, err)
		if got == nil || got.WeeksFailed != 1 || got.TradesFailed != 1 {
			t.Errorf("got %+v, want 1 failed week and 1 failed trade", got)
		}
	})
	t.Run("no week can be read", func(t *testing.T) {
		routes := map[string]string{
			"/state/nfl": week5State, "/league/a/transactions/5": "not json", "/league/b/transactions/5": "not json",
		}
		if _, err := NewLeaguemateTradesSyncer(newWireDB(t, tradeScript(leagues)...).pool, newWireSleeper(t, routes).client).
			Sync(t.Context(), 1); err == nil {
			t.Error("the outage was not reported")
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		database := newWireDB(t, tradeScript(leagues, wireStmt{match: tradeUpsertSQL, reply: func(wireCall) wireReply {
			cancel()
			return wireReply{fails: true}
		}})...)
		api := newWireSleeper(t, oneTrade)
		if _, err := NewLeaguemateTradesSyncer(database.pool, api.client).Sync(ctx, 1); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
		if read := api.requested("/transactions/"); len(read) != 1 {
			t.Errorf("read %v, want nothing after the cancellation", read)
		}
	})
}
