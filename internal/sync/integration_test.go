package sync

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
	"ff-engine/internal/llm"
	"ff-engine/internal/sleeper"
)

func storePlayers(t *testing.T, pool *db.Pool, sleeperIDs ...string) map[string]uuid.UUID {
	t.Helper()
	for _, id := range sleeperIDs {
		dbtest.Exec(t, pool, "INSERT INTO player (sleeper_player_id, active) VALUES ($1, true)", id)
	}
	ids, err := sid2pidMap(t.Context(), pool)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// rankings returns "player source/market value" for every stored ranking.
func rankings(t *testing.T, pool *db.Pool) []string {
	t.Helper()
	return dbtest.Rows[string](t, pool, `
		SELECT concat(sleeper_player_id, ' ', source, '/', market, ' ', trade_value)
		FROM player_ranking JOIN player ON player.id = player_id ORDER BY 1`)
}

func TestIntegration_DeleteStaleRankings(t *testing.T) {
	pool := dbtest.Migrated(t)
	ids := storePlayers(t, pool, "1", "2", "3")
	dbtest.Exec(t, pool, `
		INSERT INTO player_ranking (player_id, source, market, trade_value)
		SELECT id, source, market, 10
		FROM player, (VALUES ('FantasyCalc', 1), ('FantasyCalc', 2), ('KeepTradeCut', 1)) AS list (source, market)
		WHERE sleeper_player_id <> '3' OR source = 'FantasyCalc'`)
	before := rankings(t, pool)

	removed, err := deleteStaleRankings(t.Context(), pool, "FantasyCalc", 1, nil)
	if err != nil || removed != 0 || !slices.Equal(rankings(t, pool), before) {
		t.Fatalf("an empty sync removed %d rankings (error %v), want none", removed, err)
	}

	removed, err = deleteStaleRankings(t.Context(), pool, "FantasyCalc", 1, []uuid.UUID{ids["1"]})
	if err != nil || removed != 2 {
		t.Errorf("removed %d rankings (error %v), want 2", removed, err)
	}
	want := slices.DeleteFunc(before, func(r string) bool { return r == "2 FantasyCalc/1 10" || r == "3 FantasyCalc/1 10" })
	if got := rankings(t, pool); !slices.Equal(got, want) {
		t.Errorf("rankings = %q, want %q", got, want)
	}
}

func TestIntegration_OneBadRankingLosesOnlyItself(t *testing.T) {
	for name, bad := range map[string]map[string]any{
		"refused by Postgres": {"player": map[string]any{"sleeperId": "2", "position": "Q\x00B"}, "value": 20},
		"refused by pgx":      {"player": map[string]any{"sleeperId": "2", "position": "QB"}, "value": 1 << 40},
	} {
		t.Run(name, func(t *testing.T) {
			pool := dbtest.Migrated(t)
			storePlayers(t, pool, "1", "2", "3")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := json.NewEncoder(w).Encode([]map[string]any{
					{"player": map[string]any{"sleeperId": "1", "position": "QB"}, "value": 10},
					bad,
					{"player": map[string]any{"sleeperId": "3", "position": "RB"}, "value": 30},
				}); err != nil {
					t.Errorf("encode values: %v", err)
				}
			}))
			defer srv.Close()
			origBase := fcBase
			fcBase = srv.URL
			defer func() { fcBase = origBase }()

			want := []string{
				"1 FantasyCalc/1 10", "1 FantasyCalc/2 10", "1 FantasyCalc/3 10",
				"3 FantasyCalc/1 30", "3 FantasyCalc/2 30", "3 FantasyCalc/3 30",
			}
			for range 2 { // the second run updates the rows of the first
				dbtest.Exec(t, pool, `
					UPDATE player_ranking SET trade_value = 0;
					UPDATE player_ranking_history SET trade_value = 0`)
				results, err := NewFantasyCalcSyncer(pool).SyncAll(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				for i := range results {
					if results[i].Matched != 2 {
						t.Errorf("market %d: %d rankings reported, want 2", results[i].Market, results[i].Matched)
					}
				}
				if got := rankings(t, pool); !slices.Equal(got, want) {
					t.Errorf("rankings = %q, want %q", got, want)
				}
			}
			history := dbtest.Rows[int](t, pool, `
				SELECT count(*) FROM player_ranking_history JOIN player ON player.id = player_id
				WHERE (sleeper_player_id, trade_value) IN (('1', 10), ('3', 30))`)[0]
			if history != 6 {
				t.Errorf("%d history rows with today's value, want one per player and market: 6", history)
			}
		})
	}
}

// leagueRows describes the stored managers and roster players.
func leagueRows(t *testing.T, pool *db.Pool) []string {
	t.Helper()
	return dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' ', 'manager', roster_id, user_id, COALESCE(team_name, '-'), COALESCE(wins::text, '-'), is_owner)
		FROM league_manager
		UNION ALL
		SELECT concat_ws(' ', 'player', roster_id, sleeper_player_id, slot) FROM leaguemate_roster_player
		ORDER BY 1`)
}

func TestIntegration_LeagueSnapshot(t *testing.T) {
	pool := dbtest.Migrated(t)
	routes := map[string]any{
		"/user/42/leagues/nfl/2026": []map[string]any{{"league_id": "7", "name": "Mine", "settings": map[string]any{"type": 2}}},
		"/user/43/leagues/nfl/2026": []map[string]any{},
		"/user/43":                  map[string]any{"user_id": "43", "username": "rival"},
		"/league/7/rosters": []map[string]any{
			{"roster_id": 1, "owner_id": "42", "players": []string{"p1", "p2"}, "starters": []string{"p1"}, "settings": map[string]any{"wins": 3}},
			{"roster_id": 2, "owner_id": "43", "players": []string{"p3"}},
		},
		"/league/7/users": []map[string]any{
			{"user_id": "42", "display_name": "Me", "metadata": map[string]any{"team_name": "My team"}},
			{"user_id": "43", "display_name": "Rival"},
		},
	}
	sync := func() {
		t.Helper()
		syncer := NewLeaguemateSyncer(pool, sleeper.New(newMockSleeperServer(t, routes).URL))
		syncer.SetUserID("42")
		if _, err := syncer.Sync(t.Context(), 15, "2026"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, want ...string) {
		t.Helper()
		if got := leagueRows(t, pool); !slices.Equal(got, want) {
			t.Errorf("%s: stored %q, want %q", when, got, want)
		}
	}

	sync()
	stored := []string{
		"manager 1 42 My team 3 t", "manager 2 43 - - f",
		"player 1 p1 starter", "player 1 p2 bench", "player 2 p3 bench",
	}
	check("first sync", stored...)

	// A failure in the middle leaves the previous snapshot as it was.
	syncer := NewLeaguemateSyncer(pool, nil)
	if _, err := syncer.replaceLeagueSnapshot(t.Context(), "7",
		[]leagueManagerRow{{leagueID: "7", userID: "42", rosterID: 1}, {leagueID: "7", userID: "unknown", rosterID: 2}}, nil); err == nil {
		t.Error("stored a manager who is not in sleeper_user")
	}
	check("failed replacement", stored...)

	// The rival left, a player moved, and Sleeper sends no names this time.
	routes["/user/42/leagues/nfl/2026"] = []map[string]any{{"league_id": "7"}}
	routes["/league/7/rosters"] = []map[string]any{{"roster_id": 1, "owner_id": "42", "players": []string{"p3"}}}
	routes["/league/7/users"] = []map[string]any{{"user_id": "42"}}
	sync()
	check("second sync", "manager 1 42 - - t", "player 1 p3 bench")
	names := dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' ', name, is_owner_league) FROM league
		UNION ALL SELECT concat_ws(' ', display_name, is_owner) FROM sleeper_user ORDER BY 1`)
	if want := []string{"Me t", "Mine t", "Rival f"}; !slices.Equal(names, want) {
		t.Errorf("names and owner flags = %q, want the known ones kept: %q", names, want)
	}
}

func TestIntegration_AssessLeaguemates(t *testing.T) {
	pool := dbtest.Migrated(t)
	// Rival 43 has roster 2 in league A and roster 1 in league B. "old" was
	// renewed as A, and C is a league that the owner is not in.
	for _, sql := range []string{
		`INSERT INTO league (league_id, is_owner_league, previous_league_id)
			VALUES ('A', true, 'old'), ('B', true, NULL), ('old', true, NULL), ('C', false, NULL)`,
		`INSERT INTO sleeper_user (user_id, username) VALUES ('42', 'me'), ('43', 'rival'), ('44', 'done'), ('45', 'left'), ('46', 'stranger')`,
		`INSERT INTO league_manager (league_id, user_id, roster_id, wins, losses) VALUES
			('A', '42', 1, 5, 5), ('A', '43', 2, 6, 2), ('B', '43', 1, 0, 2), ('A', '44', 3, 1, 1),
			('old', '43', 2, 0, 90), ('old', '45', 3, 1, 1), ('C', '46', 1, 1, 1)`,
		`INSERT INTO leaguemate_transaction (transaction_id, league_id, type, status, created_at) VALUES
			('new', 'A', 'trade', 'complete', now() - interval '1 day'),
			('older', 'B', 'trade', 'complete', now() - interval '60 days'),
			('others', 'A', 'trade', 'complete', now()),
			('failed', 'A', 'trade', 'failed', now())`,
		// Roster 1 of league A is the owner's, although 43 has a roster 1 elsewhere.
		`INSERT INTO leaguemate_trade_asset (transaction_id, league_id, asset_type, pick_round, from_roster_id, to_roster_id) VALUES
			('new', 'A', 'pick', 1, 1, 2), ('new', 'A', 'pick', 2, 1, 2), ('new', 'A', 'player', NULL, 2, 1),
			('older', 'B', 'pick', 2, 1, 5),
			('others', 'A', 'pick', 1, 1, 3),
			('failed', 'A', 'pick', 1, 1, 2)`,
		`INSERT INTO player (sleeper_player_id, position) VALUES
			('q', 'QB'), ('r1', 'RB'), ('r2', 'RB'), ('w', 'WR'), ('kicker', 'K'), ('t', 'TE')`,
		// League A has three teams with players and B two. The kicker, the player that
		// nobody knows, and the leagues that are over or without 43 do not count.
		`INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id) VALUES
			('A', 2, 'r1'), ('A', 2, 'r2'), ('A', 2, 'kicker'), ('A', 2, 'nobody'),
			('A', 1, 'q'), ('A', 1, 'w'), ('A', 3, 'r1'),
			('B', 1, 'r1'), ('B', 1, 'q'), ('B', 2, 'w'),
			('old', 2, 't'), ('C', 1, 't')`,
	} {
		dbtest.Exec(t, pool, sql)
	}

	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const want = "Players by position (average team in the same leagues): QB 1 (0.8), RB 3 (1.5), WR 0 (0.8), TE 0 (0.0)"
		if body, err := io.ReadAll(r.Body); err != nil || !strings.Contains(string(body), want) {
			t.Errorf("prompt has no %q: %s, %v", want, body, err)
		}
		if _, err := w.Write([]byte(`{"choices":[{"message":{"content":"Offer picks."}}]}`)); err != nil {
			t.Errorf("write answer: %v", err)
		}
	}))
	defer chat.Close()
	assessor := NewLeaguemateAssessor(pool, llm.New(llm.ProviderOpenAI, chat.URL, "m", "", 5*time.Second))
	assessor.SetUserID("42")
	week := isoWeekStart(time.Now(), assessor.loc)
	dbtest.Exec(t, pool, "INSERT INTO leaguemate_signal (snapshot_date, user_id) VALUES ($1, '44'), ($1::date - 7, '43')", week)

	assess := func(want int) {
		t.Helper()
		result, err := assessor.Assess(context.WithoutCancel(t.Context()), 10)
		if err != nil {
			t.Fatal(err)
		}
		if result.Assessed != want {
			t.Errorf("assessed %d leaguemates, want %d", result.Assessed, want)
		}
	}
	assess(1)
	got := dbtest.Rows[string](t, pool, `
		SELECT concat_ws(' ', username, 'leagues', leagues_count, 'score', contender_score,
			'trades', trade_count, trade_count_30d, 'picks', picks_acquired, picks_traded, net_firsts, position_bias, dossier)
		FROM leaguemate_signal WHERE snapshot_date = $1 AND user_id <> '44'`, week)
	want := []string{`rival leagues 2 score 60 trades 2 1 picks 2 1 1 {"QB": 1, "RB": 3, "TE": 0, "WR": 0} Offer picks.`}
	if !slices.Equal(got, want) {
		t.Errorf("signals = %q, want %q", got, want)
	}
	assess(0) // everybody has a snapshot for this week
}

func TestIntegration_TradesSync(t *testing.T) {
	pool := dbtest.Migrated(t)
	// The owner has roster 1 of league A, which "old" was renewed as, and is not
	// in league B.
	for _, sql := range []string{
		`INSERT INTO league (league_id, season, is_owner_league, previous_league_id)
			VALUES ('A', '2026', true, 'old'), ('old', '2025', true, NULL), ('B', '2026', false, NULL)`,
		`INSERT INTO sleeper_user (user_id, username) VALUES ('42', 'me'), ('43', 'rival')`,
		`INSERT INTO league_manager (league_id, user_id, roster_id, is_owner)
			VALUES ('A', '42', 1, true), ('A', '43', 2, false), ('old', '42', 1, true)`,
		`INSERT INTO leaguemate_roster_player (league_id, roster_id, sleeper_player_id)
			VALUES ('A', 1, 'mine'), ('A', 2, 'rivals'), ('old', 1, 'former')`,
	} {
		dbtest.Exec(t, pool, sql)
	}
	api := newWireSleeper(t, map[string]string{
		"/state/nfl": week5State,
		"/league/A/transactions/5": `[` + tradeJSON("t1", "mine") + `,` + tradeJSON("t2", "rivals") + `,` +
			tradeJSON("t3", "former") + `]`,
		"/league/B/transactions/5":   `[` + tradeJSON("t4", "mine") + `]`,
		"/league/old/transactions/5": `[` + tradeJSON("t5", "mine") + `]`,
	})
	want := []string{
		"t1 A owner t watched t mine t", "t2 A owner t watched f rivals f", "t3 A owner t watched f former f",
		"t4 B owner f watched t mine t",
	}
	for range 2 { // the second run finds the trades of the first
		if _, err := NewLeaguemateTradesSyncer(pool, api.client).Sync(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		got := dbtest.Rows[string](t, pool, `
			SELECT concat_ws(' ', transaction_id, trade.league_id, 'owner', is_owner_league, 'watched', involves_watch_set,
				sleeper_player_id, is_watch_set)
			FROM leaguemate_transaction trade JOIN leaguemate_trade_asset USING (transaction_id) ORDER BY 1`)
		if !slices.Equal(got, want) {
			t.Errorf("stored trades = %q, want %q", got, want)
		}
	}
}
