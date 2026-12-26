package query

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ff-engine/internal/sleeper"
)

const (
	graphqlReadsUnauthorized = `{"data":null,"errors":[{"message":"no session","code":"unauthorized"}]}`
	graphqlReadsSportInfo    = `{"data":{"info":{"season":"2026","season_type":"regular","week":7}}}`
)

// newGraphQLReadsService returns a service whose GraphQL client holds token and
// gets reply for everything but the sport's current state.
func newGraphQLReadsService(t *testing.T, token, reply string) (*Service, *fakeGraphQL) {
	t.Helper()
	fake := newFakeGraphQL(t, token, func(query string) string {
		if strings.Contains(query, "sport_info") {
			return graphqlReadsSportInfo
		}
		return reply
	})
	svc := New(nil, nil, nil)
	svc.SetSleeperGraphQL(fake.client)
	return svc, fake
}

// lastGraphQLReadsVars returns the variables of the last request.
func lastGraphQLReadsVars(t *testing.T, fake *fakeGraphQL) map[string]any {
	t.Helper()
	calls := fake.recorded()
	if len(calls) == 0 {
		t.Fatal("no request was sent")
	}
	return calls[len(calls)-1].variables
}

func TestMyLeaguesReturnsAccountLeagues(t *testing.T) {
	svc, _ := newGraphQLReadsService(t, "tok",
		`{"data":{"leagues":[{"league_id":"11","name":"Dynasty"},{"league_id":"12","name":"Redraft"}]}}`)
	leagues, err := svc.MyLeagues(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(leagues) != 2 {
		t.Fatalf("got %d leagues, want 2", len(leagues))
	}
	assertSameJSON(t, "names", []any{leagues[0].Name, leagues[1].Name}, []string{"Dynasty", "Redraft"})
}

func TestLeagueTransactionsBoundsLimitAndPassesFilters(t *testing.T) {
	for _, tt := range []struct {
		limit int
		want  float64
	}{{-1, defaultTxnLimit}, {0, defaultTxnLimit}, {7, 7}, {maxTxnLimit + 1, maxTxnLimit}} {
		svc, fake := newGraphQLReadsService(t, "tok", `{"data":{"transactions":[{"transaction_id":"5","type":"trade"}]}}`)
		txns, err := svc.LeagueTransactions(t.Context(), "11", sleeper.TransactionOptions{
			Week: 3, Status: "complete", Type: "trade", RosterID: 4, Limit: tt.limit,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(txns) != 1 || txns[0].TxnID != "5" {
			t.Errorf("limit %d: got %+v", tt.limit, txns)
		}
		assertSameJSON(t, "variables", lastGraphQLReadsVars(t, fake), map[string]any{
			"league_id": "11", "leg": 3, "status": "complete", "type": "trade", "roster_id": 4, "limit": tt.want,
		})
	}
}

func TestPlayerStatsDefaultsToSeasonTotals(t *testing.T) {
	svc, fake := newGraphQLReadsService(t, "",
		`{"data":{"stats":[{"player_id":"4046","stats":{"pts_ppr":301.5},"player":{"full_name":"Patrick Mahomes"}}]}}`)
	rows, err := svc.PlayerStats(t.Context(), "4046", &sleeper.StatQuery{})
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "rows", rows, []map[string]any{
		{"player_id": "4046", "name": "Patrick Mahomes", "stats": map[string]any{"pts_ppr": 301.5}},
	})
	vars := lastGraphQLReadsVars(t, fake)
	if vars["player_id"] != "4046" || vars["season"] != "2026" || vars["sport"] != "nfl" {
		t.Errorf("variables = %v", vars)
	}
	// The current week would turn the season totals into a single game.
	if vars["week"] != nil {
		t.Errorf("week = %v, want none", vars["week"])
	}
}

func TestPlayerStatsPassesGivenWeek(t *testing.T) {
	svc, fake := newGraphQLReadsService(t, "", `{"data":{"stats":[]}}`)
	rows, err := svc.PlayerStats(t.Context(), "4046", &sleeper.StatQuery{Season: "2024", Week: 5})
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "rows", rows, []map[string]any{})
	if vars := lastGraphQLReadsVars(t, fake); vars["season"] != "2024" || vars["week"] != 5.0 {
		t.Errorf("variables = %v", vars)
	}
	if n := len(fake.recorded()); n != 1 {
		t.Errorf("sent %d requests, want only the stats query", n)
	}
}

func TestScoresUsesCurrentWeekUnlessGiven(t *testing.T) {
	const reply = `{"data":{"games":[{"game_id":"g1","status":"complete",
		"metadata":{"home_team":"KC","away_team":"BUF","home_score_quarter1":7,"is_over":true}}]}}`
	for _, tt := range []struct {
		name, season string
		week         int
		wantSeason   string
		wantWeek     float64
		wantRequests int
	}{
		{"current week", "", 0, "2026", 7, 2},
		{"given week", "2024", 12, "2024", 12, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, fake := newGraphQLReadsService(t, "", reply)
			games, err := svc.Scores(t.Context(), "", tt.season, "", tt.week, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(games) != 1 || games[0]["home_team"] != "KC" || games[0]["home_score"] != 7 || games[0]["is_over"] != true {
				t.Errorf("games = %v", games)
			}
			vars := lastGraphQLReadsVars(t, fake)
			if vars["sport"] != "nfl" || vars["season_type"] != "regular" ||
				vars["season"] != tt.wantSeason || vars["week"] != tt.wantWeek {
				t.Errorf("variables = %v", vars)
			}
			if n := len(fake.recorded()); n != tt.wantRequests {
				t.Errorf("sent %d requests, want %d", n, tt.wantRequests)
			}
		})
	}
}

func TestScoresPassesGameID(t *testing.T) {
	svc, fake := newGraphQLReadsService(t, "", `{"data":{"games":[]}}`)
	games, err := svc.Scores(t.Context(), "nfl", "2025", "post", 2, "g9")
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "games", games, []map[string]any{})
	assertSameJSON(t, "variables", lastGraphQLReadsVars(t, fake), map[string]any{
		"sport": "nfl", "season": "2025", "season_type": "post", "week": 2, "game_id": "g9",
	})
}

// graphQLReadsCalls are the calls that read from Sleeper, with valid arguments
// that need no lookup of the current season.
func graphQLReadsCalls(ctx context.Context, svc *Service) map[string]func() (any, error) {
	stats := func() *sleeper.StatQuery { return &sleeper.StatQuery{Season: "2026", Week: 3} }
	return map[string]func() (any, error){
		"MyLeagues":          func() (any, error) { return svc.MyLeagues(ctx) },
		"LeagueTransactions": func() (any, error) { return svc.LeagueTransactions(ctx, "11", sleeper.TransactionOptions{}) },
		"PlayerStats":        func() (any, error) { return svc.PlayerStats(ctx, "4046", stats()) },
		"SeasonStats":        func() (any, error) { return svc.SeasonStats(ctx, stats(), false) },
		"WeeklyStats":        func() (any, error) { return svc.WeeklyStats(ctx, stats(), false) },
		"Scores":             func() (any, error) { return svc.Scores(ctx, "nfl", "2026", "regular", 3, "") },
	}
}

func TestGraphQLReadsReportRejectedToken(t *testing.T) {
	svc, _ := newGraphQLReadsService(t, "expired", graphqlReadsUnauthorized)
	for name, call := range graphQLReadsCalls(t.Context(), svc) {
		_, err := call()
		if !errors.Is(err, sleeper.ErrGraphQLUnauthorized) || !strings.Contains(err.Error(), "browser session") {
			t.Errorf("%s: got %v, want the rejected token and how to replace it", name, err)
		}
	}
}

func TestGraphQLReadsWithoutClient(t *testing.T) {
	for name, call := range graphQLReadsCalls(t.Context(), New(nil, nil, nil)) {
		if _, err := call(); !errors.Is(err, errGraphQLNotConfigured) {
			t.Errorf("%s: got %v, want %v", name, err, errGraphQLNotConfigured)
		}
	}
}

func TestAccountReadsNeedToken(t *testing.T) {
	svc, fake := newGraphQLReadsService(t, "", `{"data":{}}`)
	calls := graphQLReadsCalls(t.Context(), svc)
	for _, name := range []string{"MyLeagues", "LeagueTransactions"} {
		_, err := calls[name]()
		if !errors.Is(err, sleeper.ErrGraphQLTokenMissing) || !strings.Contains(err.Error(), "sleeper.tokenSecret") {
			t.Errorf("%s: got %v, want the missing token and where to set it", name, err)
		}
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("sent %d requests without a token", n)
	}
}

func TestGraphQLReadsRequireIDs(t *testing.T) {
	svc, fake := newGraphQLReadsService(t, "tok", `{"data":{}}`)
	if _, err := svc.LeagueTransactions(t.Context(), "", sleeper.TransactionOptions{}); !errors.Is(err, errGraphQLLeagueID) {
		t.Errorf("LeagueTransactions: got %v, want %v", err, errGraphQLLeagueID)
	}
	if _, err := svc.PlayerStats(t.Context(), "", &sleeper.StatQuery{}); !errors.Is(err, errGraphQLPlayerID) {
		t.Errorf("PlayerStats: got %v, want %v", err, errGraphQLPlayerID)
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("sent %d requests without the id", n)
	}
}

// Between seasons the caller has to name one, and the error must say so.
func TestGraphQLReadsWithoutCurrentSeason(t *testing.T) {
	fake := newFakeGraphQL(t, "", func(string) string { return `{"data":{"info":{}}}` })
	svc := New(nil, nil, nil)
	svc.SetSleeperGraphQL(fake.client)
	for name, call := range map[string]func() (any, error){
		"PlayerStats": func() (any, error) { return svc.PlayerStats(t.Context(), "4046", &sleeper.StatQuery{}) },
		"SeasonStats": func() (any, error) { return svc.SeasonStats(t.Context(), &sleeper.StatQuery{}, false) },
		"WeeklyStats": func() (any, error) { return svc.WeeklyStats(t.Context(), &sleeper.StatQuery{}, false) },
		"Scores":      func() (any, error) { return svc.Scores(t.Context(), "", "", "", 0, "") },
	} {
		_, err := call()
		if !errors.Is(err, sleeper.ErrGraphQLNoSeason) || !strings.Contains(err.Error(), "pass season") {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// Without a roster of its own to act on, a transaction must stop before the
// mutation, whatever roster the caller names.
func TestCreateLeagueTransactionStopsWithoutOwnRoster(t *testing.T) {
	req := func() *TransactionRequest {
		return &TransactionRequest{LeagueID: "1", Adds: []string{"12502"}, RosterID: 7, Confirm: true}
	}
	if _, err := New(nil, nil, nil).CreateLeagueTransaction(t.Context(), req()); !errors.Is(err, errGraphQLNotConfigured) {
		t.Errorf("without a client: got %v", err)
	}
	for name, rosters := range map[string]string{
		"account owns no roster": `{"data":{"rosters":[{"roster_id":7,"owner_id":"someone-else"}]}}`,
		"roster lookup fails":    graphqlReadsUnauthorized,
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeGraphQL(t, "tok", func(query string) string {
				if strings.Contains(query, "me { user_id }") {
					return `{"data":{"me":{"user_id":"42"}}}`
				}
				return rosters
			})
			svc := New(nil, nil, nil)
			svc.SetSleeperGraphQL(fake.client)
			_, err := svc.CreateLeagueTransaction(t.Context(), req())
			if err == nil {
				t.Error("want an error")
			}
			// Nothing was sent, so the error must not suggest that it might have been.
			if errors.Is(err, errTransactionNotConfirmed) {
				t.Errorf("got %v for a transaction that was never sent", err)
			}
			for _, call := range fake.recorded() {
				if strings.Contains(call.query, "mutation") {
					t.Errorf("sent a mutation with %v", call.variables)
				}
			}
		})
	}
}
