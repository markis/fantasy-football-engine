package query

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ff-engine/internal/sleeper"
)

// Sleeper sends ids only. Nobody can answer with those, so the names come along.
func TestServiceTrendingPlayers(t *testing.T) {
	var requested string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = r.URL.String()
		_, _ = io.WriteString(w, `[{"player_id":"4046","count":90},{"player_id":"99999","count":12},{"player_id":"8136","count":7}]`)
	}))
	defer srv.Close()
	players := newFakePool(t, func(string) fakeResult {
		return fakeResult{types: playerRowTypes, rows: [][]string{
			{"4046", "Patrick Mahomes", "QB", "KC", "Active", "t", "31", "9", "QB", "NULL", "NULL", "NULL"},
		}}
	})
	got, err := New(players, nil, sleeper.New(srv.URL)).GetTrendingPlayers(context.Background(), "", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "trending players", got["items"], []map[string]any{
		{"player_id": "4046", "full_name": "Patrick Mahomes", "position": "QB", "team": "KC", "count": 90},
		{"player_id": "99999", "count": 12}, // too new for the player table
	})
	if got["total"] != 3 {
		t.Errorf("total = %v, want 3", got["total"])
	}
	if want := "/players/nfl/trending/add?lookback_hours=24&limit=200"; requested != want {
		t.Errorf("requested %q, want %q", requested, want)
	}
}

func TestServiceNFLStateComesFromSleeper(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"week":5,"season":"2026","season_type":"regular"}`)
	}))
	defer srv.Close()
	got, err := New(nil, nil, sleeper.New(srv.URL)).GetNFLState(context.Background())
	if err != nil || got.Week != 5 || got.Season != "2026" {
		t.Errorf("state = %+v, %v, want week 5 of 2026", got, err)
	}
}

const svcCurrentWeekInfo = `{"data":{"info":{"week":16,"season":"2026","season_type":"regular"}}}`

// newSvcGraphQLService answers the sport's state with week 16 of 2026 and any other
// query with body.
func newSvcGraphQLService(t *testing.T, body string) (*Service, *fakeGraphQL) {
	t.Helper()
	fake := newFakeGraphQL(t, "tok", func(query string) string {
		if strings.Contains(query, "sport_info") {
			return svcCurrentWeekInfo
		}
		return body
	})
	service := &Service{}
	service.SetSleeperGraphQL(fake.client)
	return service, fake
}

func TestServiceLeagueTransactionsLimit(t *testing.T) {
	for _, tt := range []struct {
		limit int
		want  float64
	}{{0, defaultTxnLimit}, {7, 7}, {100000, maxTxnLimit}} {
		service, fake := newSvcGraphQLService(t, `{"data":{"transactions":[{"transaction_id":"t1"}]}}`)
		got, err := service.LeagueTransactions(context.Background(), "1001", sleeper.TransactionOptions{Limit: tt.limit, Week: 3})
		if err != nil || len(got) != 1 || got[0].TxnID != "t1" {
			t.Fatalf("limit %d: transactions = %+v, %v", tt.limit, got, err)
		}
		vars := fake.recorded()[0].variables
		if vars["limit"] != tt.want || vars["league_id"] != "1001" || vars["leg"] != 3.0 {
			t.Errorf("limit %d: variables = %v, want the limit %v", tt.limit, vars, tt.want)
		}
	}
}

func TestServicePlayerStatsSeasonAndWeek(t *testing.T) {
	service, fake := newSvcGraphQLService(t,
		`{"data":{"stats":[{"player_id":"4046","week":3,"stats":{"pts_ppr":21.5},"player":{"first_name":"Patrick","last_name":"Mahomes"}}]}}`)

	got, err := service.PlayerStats(context.Background(), "4046", &sleeper.StatQuery{Week: 3})
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "PlayerStats", got, []map[string]any{
		{
			"player_id": "4046", "name": "Patrick Mahomes", "season": "2026", "season_type": "regular", "week": 3,
			"stats": map[string]any{"pts_ppr": 21.5},
		},
	})
	calls := fake.recorded()
	if vars := calls[len(calls)-1].variables; vars["season"] != "2026" || vars["week"] != 3.0 || vars["player_id"] != "4046" {
		t.Errorf("variables = %v, want week 3 of the current season", vars)
	}

	// Without a week the answer is the season total, not the current week.
	if _, err := service.PlayerStats(context.Background(), "4046", &sleeper.StatQuery{Season: "2025"}); err != nil {
		t.Fatal(err)
	}
	calls = fake.recorded()
	if vars := calls[len(calls)-1].variables; vars["week"] != nil || vars["season"] != "2025" {
		t.Errorf("variables = %v, want the season 2025 without a week", vars)
	}
}

func TestServiceScoresDefaultToCurrentWeek(t *testing.T) {
	service, fake := newSvcGraphQLService(t,
		`{"data":{"games":[{"game_id":"g1","status":"complete","metadata":{"home_team":"KC","away_team":"SF","home_score_quarter1":7}}]}}`)
	got, err := service.Scores(context.Background(), "", "", "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0]["game_id"] != "g1" || got[0]["home_team"] != "KC" || got[0]["home_score"] != 7 {
		t.Errorf("games = %v", got)
	}
	calls := fake.recorded()
	vars := calls[len(calls)-1].variables
	if vars["sport"] != "nfl" || vars["season"] != "2026" || vars["season_type"] != "regular" || vars["week"] != 16.0 {
		t.Errorf("variables = %v, want week 16 of the regular season 2026", vars)
	}
}

func TestServiceGraphQLToolsReportFailures(t *testing.T) {
	ctx := context.Background()
	rejected, _ := newSvcGraphQLService(t, `{"errors":[{"message":"no","code":"unauthorized"}]}`)
	calls := map[string]func(s *Service) error{
		"MyLeagues": func(s *Service) error { _, err := s.MyLeagues(ctx); return err },
		"LeagueTransactions": func(s *Service) error {
			_, err := s.LeagueTransactions(ctx, "1", sleeper.TransactionOptions{})
			return err
		},
		"PlayerStats": func(s *Service) error { _, err := s.PlayerStats(ctx, "1", &sleeper.StatQuery{}); return err },
		"SeasonStats": func(s *Service) error { _, err := s.SeasonStats(ctx, &sleeper.StatQuery{}, false); return err },
		"WeeklyStats": func(s *Service) error { _, err := s.WeeklyStats(ctx, &sleeper.StatQuery{}, false); return err },
		"Scores":      func(s *Service) error { _, err := s.Scores(ctx, "", "", "", 0, ""); return err },
	}
	for name, call := range calls {
		err := call(rejected)
		if !errors.Is(err, sleeper.ErrGraphQLUnauthorized) || !strings.Contains(err.Error(), "copy the authorization header") {
			t.Errorf("%s with a rejected token: err = %v, want ErrGraphQLUnauthorized with a hint", name, err)
		}
		if err := call(&Service{}); !errors.Is(err, errGraphQLNotConfigured) {
			t.Errorf("%s without a client: err = %v, want errGraphQLNotConfigured", name, err)
		}
	}

	if _, err := rejected.LeagueTransactions(ctx, "", sleeper.TransactionOptions{}); !errors.Is(err, errGraphQLLeagueID) {
		t.Errorf("without a league: err = %v, want errGraphQLLeagueID", err)
	}
	if _, err := rejected.PlayerStats(ctx, "", &sleeper.StatQuery{}); !errors.Is(err, errGraphQLPlayerID) {
		t.Errorf("without a player: err = %v, want errGraphQLPlayerID", err)
	}
}
