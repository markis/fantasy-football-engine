package query

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ff-engine/internal/sleeper"
)

// The REST tools hand their arguments to one endpoint each. The stub knows only
// the right one, and answers anything else with a body that fails to decode.
func TestSleeperRESTRequests(t *testing.T) {
	ctx := t.Context()
	for _, tt := range []struct {
		name, path, body string
		call             func(svc *Service) (any, error)
		want             string // a part of the result
	}{
		{
			"user", "/user/bob", `{"user_id":"u1"}`,
			func(s *Service) (any, error) { return s.GetUserInfo(ctx, "bob") }, `"user_id":"u1"`,
		},
		{
			"league", "/league/lg", `{"league_id":"lg","name":"Dynasty"}`,
			func(s *Service) (any, error) { return s.GetLeagueInfo(ctx, "lg") }, `"name":"Dynasty"`,
		},
		{
			"rosters", "/league/lg/rosters", `[{"roster_id":3}]`,
			func(s *Service) (any, error) { return s.GetLeagueRosters(ctx, "lg") }, `"roster_id":3`,
		},
		{
			"users", "/league/lg/users", `[{"user_id":"u2"}]`,
			func(s *Service) (any, error) { return s.GetLeagueUsers(ctx, "lg") }, `"user_id":"u2"`,
		},
		{
			"matchups", "/league/lg/matchups/5", `[{"roster_id":4,"matchup_id":2}]`,
			func(s *Service) (any, error) { return s.GetLeagueMatchups(ctx, "lg", 5) }, `"matchup_id":2`,
		},
		{
			"transactions", "/league/lg/transactions/6", `[{"transaction_id":"t1"}]`,
			func(s *Service) (any, error) { return s.GetLeagueTransactions(ctx, "lg", 6) }, `"transaction_id":"t1"`,
		},
		{
			"drafts", "/league/lg/drafts", `[{"draft_id":"d1"}]`,
			func(s *Service) (any, error) { return s.GetLeagueDrafts(ctx, "lg") }, `"draft_id":"d1"`,
		},
		{
			"traded picks", "/league/lg/traded_picks", `[{"round":2,"owner_id":7}]`,
			func(s *Service) (any, error) { return s.GetLeagueTradedPicks(ctx, "lg") }, `"owner_id":7`,
		},
		{
			"NFL state", "/state/nfl", `{"week":16,"season":"2026"}`,
			func(s *Service) (any, error) { return s.GetNFLState(ctx) }, `"week":16`,
		},
		{
			"trending drops", "/players/nfl/trending/drop?lookback_hours=24&limit=200", `[{"player_id":"17","count":9}]`,
			func(s *Service) (any, error) { return s.GetTrendingPlayers(ctx, "drop", 3, 0) }, `"count":9`,
		},
		{
			"trending defaults", "/players/nfl/trending/add?lookback_hours=24&limit=200", `[{"player_id":"18","count":8}]`,
			func(s *Service) (any, error) { return s.GetTrendingPlayers(ctx, "", 0, 0) }, `"count":8`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != tt.path {
					t.Errorf("requested %s, want %s", r.URL.RequestURI(), tt.path)
					return
				}
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			players := newFakePool(t, func(string) fakeResult { return fakeResult{types: playerRowTypes} })
			got, err := tt.call(New(players, nil, sleeper.New(server.URL)))
			if err != nil {
				t.Fatal(err)
			}
			if raw := marshalForTest(t, got); !strings.Contains(raw, tt.want) {
				t.Errorf("got %s, want %s in it", raw, tt.want)
			}
		})
	}
}

func TestLeagueTransactionsLimitAndFilters(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(string) string {
		return `{"data":{"transactions":[{"transaction_id":"t1","type":"trade"}]}}`
	})
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)
	for limit, want := range map[int]float64{0: 50, -1: 50, 7: 7, 9999: 500} {
		got, err := svc.LeagueTransactions(t.Context(), "lg", sleeper.TransactionOptions{Week: 3, Type: "trade", Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].TxnID != "t1" {
			t.Errorf("got %v, want transaction t1", got)
		}
		calls := fake.recorded()
		assertSameJSON(t, "variables", calls[len(calls)-1].variables,
			map[string]any{"league_id": "lg", "leg": 3, "type": "trade", "limit": want})
	}
}

func TestPlayerStatsResults(t *testing.T) {
	fake := newFakeGraphQL(t, "", func(query string) string {
		if strings.Contains(query, "sport_info") {
			return `{"data":{"info":{"week":16,"season":"2026","season_type":"regular"}}}`
		}
		return `{"data":{"stats":[{"player_id":"4984","team":"BUF","stats":{"pts_ppr":400}}]}}`
	})
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)

	got, err := svc.PlayerStats(t.Context(), "4984", &sleeper.StatQuery{})
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "PlayerStats", got, []map[string]any{
		{"player_id": "4984", "team": "BUF", "season": "2026", "season_type": "regular", "stats": map[string]any{"pts_ppr": 400}},
	})
	calls := fake.recorded()
	season := calls[len(calls)-1].variables
	// Season totals were asked for: the current week must not slip in.
	if season["season"] != "2026" || season["player_id"] != "4984" || season["week"] != nil {
		t.Errorf("season totals: got variables %v", season)
	}

	if _, err := svc.PlayerStats(t.Context(), "4984", &sleeper.StatQuery{Season: "2025", Week: 4}); err != nil {
		t.Fatal(err)
	}
	calls = fake.recorded()
	if vars := calls[len(calls)-1].variables; vars["season"] != "2025" || vars["week"] != 4.0 {
		t.Errorf("one week: got variables %v", vars)
	}
}

func TestMyLeaguesResults(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(string) string {
		return `{"data":{"leagues":[{"league_id":"1"},{"league_id":"2"}]}}`
	})
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)
	got, err := svc.MyLeagues(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].LeagueID != "1" || got[1].LeagueID != "2" {
		t.Errorf("got %v, want leagues 1 and 2", got)
	}
}

func TestScoresStartTime(t *testing.T) {
	fake := newFakeGraphQL(t, "", func(string) string {
		return `{"data":{"games":[{"game_id":"g1","start_time":1766516400000},{"game_id":"g2","start_time":null}]}}`
	})
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)
	got, err := svc.Scores(t.Context(), "", "2025", "", 16, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0]["start_time"] != "2025-12-23T19:00:00Z" {
		t.Fatalf("got %v, want the start time in UTC", got)
	}
	if start, ok := got[1]["start_time"]; ok {
		t.Errorf("a game without a start time has %v", start)
	}
}

// graphQLServiceCalls are the calls that use the GraphQL client, with every
// argument they require.
func graphQLServiceCalls(t *testing.T, svc *Service) map[string]func() error {
	t.Helper()
	ctx := t.Context()
	week := func() *sleeper.StatQuery { return &sleeper.StatQuery{Season: "2026", Week: 3} }
	return map[string]func() error{
		"MyLeagues": func() error { _, err := svc.MyLeagues(ctx); return err },
		"LeagueTransactions": func() error {
			_, err := svc.LeagueTransactions(ctx, "lg", sleeper.TransactionOptions{})
			return err
		},
		"PlayerStats": func() error { _, err := svc.PlayerStats(ctx, "4984", week()); return err },
		"SeasonStats": func() error { _, err := svc.SeasonStats(ctx, week(), false); return err },
		"WeeklyStats": func() error { _, err := svc.WeeklyStats(ctx, week(), false); return err },
		"Scores":      func() error { _, err := svc.Scores(ctx, "", "2026", "", 3, ""); return err },
		"CreateLeagueTransaction with a roster": func() error {
			_, err := svc.CreateLeagueTransaction(ctx, &TransactionRequest{LeagueID: "lg", Adds: []string{"1"}, RosterID: 2, Confirm: true})
			return err
		},
		"CreateLeagueTransaction without a roster": func() error {
			_, err := svc.CreateLeagueTransaction(ctx, &TransactionRequest{LeagueID: "lg", Adds: []string{"1"}, Confirm: true})
			return err
		},
		"PreviewTrade": func() error {
			_, err := svc.PreviewTrade(ctx, &TradeOfferRequest{LeagueID: "lg", Partner: "a", Give: []string{"1"}, Get: []string{"2"}})
			return err
		},
		"ProposeTrade": func() error {
			_, err := svc.ProposeTrade(ctx, &TradeOfferRequest{
				LeagueID: "lg", Partner: "a", Give: []string{"1"}, Get: []string{"2"}, PreviewCode: "0123456789",
			})
			return err
		},
		"PendingTrades": func() error { _, err := svc.PendingTrades(ctx, "lg"); return err },
		"CancelTrade":   func() error { _, err := svc.CancelTrade(ctx, "lg", "987", true); return err },
	}
}

func TestGraphQLCallsReportRejectedToken(t *testing.T) {
	fake := newFakeGraphQL(t, "expired", func(string) string {
		return `{"data":null,"errors":[{"message":"Your token is invalid."}]}`
	})
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)
	for name, call := range graphQLServiceCalls(t, svc) {
		err := call()
		if !errors.Is(err, sleeper.ErrGraphQLUnauthorized) || !strings.Contains(err.Error(), "browser session") {
			t.Errorf("%s: got %v, want ErrGraphQLUnauthorized with a hint", name, err)
		}
	}
}

func TestGraphQLCallsWithoutClientOrToken(t *testing.T) {
	for name, call := range graphQLServiceCalls(t, &Service{}) {
		if err := call(); !errors.Is(err, errGraphQLNotConfigured) {
			t.Errorf("%s without a client: got %v, want errGraphQLNotConfigured", name, err)
		}
	}

	fake := newFakeGraphQL(t, "", func(string) string {
		return `{"data":{"stats":[],"games":[]}}`
	})
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)
	for name, call := range graphQLServiceCalls(t, svc) {
		err := call()
		if strings.Contains(name, "Stats") || name == "Scores" { // public data
			if err != nil {
				t.Errorf("%s needs no token: got %v", name, err)
			}
			continue
		}
		if !errors.Is(err, sleeper.ErrGraphQLTokenMissing) || !strings.Contains(err.Error(), "sleeper.token") {
			t.Errorf("%s: got %v, want ErrGraphQLTokenMissing with a hint", name, err)
		}
	}
}

func TestGraphQLCallsRequireIDs(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(string) string { return `{}` })
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)
	if _, err := svc.LeagueTransactions(t.Context(), "", sleeper.TransactionOptions{}); !errors.Is(err, errGraphQLLeagueID) {
		t.Errorf("no league: got %v", err)
	}
	if _, err := svc.PlayerStats(t.Context(), "", &sleeper.StatQuery{}); !errors.Is(err, errGraphQLPlayerID) {
		t.Errorf("no player: got %v", err)
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("got %d requests, want none", n)
	}
}

// The season default comes from Sleeper: when that lookup fails there is no
// season to ask for.
func TestStatQueriesReportFailedSeasonLookup(t *testing.T) {
	fake := newFakeGraphQL(t, "", func(string) string { return `{"data":{"info":null}}` })
	svc := &Service{}
	svc.SetSleeperGraphQL(fake.client)
	for name, call := range map[string]func() error{
		"PlayerStats": func() error { _, err := svc.PlayerStats(t.Context(), "4984", &sleeper.StatQuery{}); return err },
		"SeasonStats": func() error { _, err := svc.SeasonStats(t.Context(), &sleeper.StatQuery{}, false); return err },
		"WeeklyStats": func() error { _, err := svc.WeeklyStats(t.Context(), &sleeper.StatQuery{}, false); return err },
		"Scores":      func() error { _, err := svc.Scores(t.Context(), "", "", "", 0, ""); return err },
	} {
		before := len(fake.recorded())
		if err := call(); !errors.Is(err, sleeper.ErrGraphQLNoSeason) {
			t.Errorf("%s: got %v, want ErrGraphQLNoSeason", name, err)
		}
		if n := len(fake.recorded()) - before; n != 1 {
			t.Errorf("%s: got %d requests, want the lookup only", name, n)
		}
	}
}

func TestPlayerNameFallsBackToFullName(t *testing.T) {
	for want, player := range map[string]map[string]any{
		"Josh Allen": {"first_name": "Josh", "last_name": "Allen", "full_name": "ignored"},
		"Bills":      {"last_name": "Bills"},
		"J. Allen":   {"first_name": "", "full_name": "J. Allen"},
		"":           nil,
	} {
		if got := playerName(player); got != want {
			t.Errorf("%v: got %q, want %q", player, got, want)
		}
	}
}
