package query

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ff-engine/internal/sleeper"
)

// graphqlCall is one request received by the fake GraphQL server.
type graphqlCall struct {
	query     string
	variables map[string]any
}

// fakeGraphQL is an in-process GraphQL server that answers each request from
// respond, which gets the request's query.
type fakeGraphQL struct {
	client *sleeper.GraphQLClient
	mu     sync.Mutex
	calls  []graphqlCall
}

func newFakeGraphQL(t *testing.T, token string, respond func(query string) string) *fakeGraphQL {
	t.Helper()
	fake := &fakeGraphQL{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(raw, &req)
		fake.mu.Lock()
		fake.calls = append(fake.calls, graphqlCall{query: req.Query, variables: req.Variables})
		fake.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, respond(req.Query))
	}))
	t.Cleanup(server.Close)
	fake.client = sleeper.NewGraphQL(server.URL, token)
	return fake
}

func (f *fakeGraphQL) recorded() []graphqlCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]graphqlCall(nil), f.calls...)
}

// A full Sleeper stat row carries quarter splits, distance buckets and IDP
// counters; the list tools keep only the columns an answer quotes.
func TestStatViewsKeepOnlyQuotedColumns(t *testing.T) {
	row := sleeper.PlayerStat{
		PlayerID: "9488",
		Stats: map[string]any{
			"pts_ppr": 381.96, "gp": 15, "rec": 109, "rec_yd": 1500, "pos_rank_ppr": 1,
			"q1_rec_yd": 196, "rec_0_4": 10, "bonus_rec_wr": 109, "off_snp": 734,
		},
	}
	compact := statViews([]sleeper.PlayerStat{row}, &sleeper.StatQuery{}, quotedStatKeys[:])[0]["stats"].(map[string]any)
	for _, key := range []string{"pts_ppr", "gp", "rec", "rec_yd", "pos_rank_ppr"} {
		if _, ok := compact[key]; !ok {
			t.Errorf("compact stats dropped %q: %v", key, compact)
		}
	}
	for _, key := range []string{"q1_rec_yd", "rec_0_4", "bonus_rec_wr", "off_snp"} {
		if _, ok := compact[key]; ok {
			t.Errorf("compact stats kept %q: %v", key, compact)
		}
	}
	full := statViews([]sleeper.PlayerStat{row}, &sleeper.StatQuery{}, nil)[0]["stats"].(map[string]any)
	if len(full) != len(row.Stats) {
		t.Errorf("all-stats view kept %d of %d columns", len(full), len(row.Stats))
	}
}

// The headline columns are those of NFL results. The stat that ranks the rows
// stays too, and other sports and projections have columns of their own.
func TestStatListsKeepTheRankingColumnAndOtherSports(t *testing.T) {
	const reply = `{"data":{"stats":[{"player_id":"1","stats":{"pts_ppr":1,"off_snp":2,"idp_tkl_solo":3,` +
		`"anytime_tds":4,"pass_2pt":5,"q1_rec_yd":6,"adp_dd_ppr":7,"pts_reb_ast":8}}]}}`
	all := []string{"adp_dd_ppr", "anytime_tds", "idp_tkl_solo", "off_snp", "pass_2pt", "pts_ppr", "pts_reb_ast", "q1_rec_yd"}
	headline := []string{"anytime_tds", "idp_tkl_solo", "pass_2pt", "pts_ppr"}
	for _, tt := range []struct {
		name     string
		query    sleeper.StatQuery
		allStats bool
		want     []string
	}{
		{"default", sleeper.StatQuery{}, false, headline},
		{"spelled-out defaults", sleeper.StatQuery{Sport: "nfl", Category: "stat", OrderBy: "pts_ppr"}, false, headline},
		{
			"another ranking stat",
			sleeper.StatQuery{OrderBy: "off_snp"},
			false,
			[]string{"anytime_tds", "idp_tkl_solo", "off_snp", "pass_2pt", "pts_ppr"},
		},
		{"projections", sleeper.StatQuery{Category: "proj"}, false, all},
		{"another sport", sleeper.StatQuery{Sport: "nba"}, false, all},
		{"every column", sleeper.StatQuery{}, true, all},
	} {
		svc, _ := newGraphQLReadsService(t, "", reply)
		for list, call := range map[string]func(context.Context, *sleeper.StatQuery, bool) ([]map[string]any, error){
			"season": svc.SeasonStats, "weekly": svc.WeeklyStats,
		} {
			q := tt.query
			rows, err := call(t.Context(), &q, tt.allStats)
			if err != nil || len(rows) != 1 {
				t.Fatalf("%s, %s: got %v (%v), want one row", tt.name, list, rows, err)
			}
			stats, _ := rows[0]["stats"].(map[string]any)
			if got := slices.Sorted(maps.Keys(stats)); !slices.Equal(got, tt.want) {
				t.Errorf("%s, %s: columns %v, want %v", tt.name, list, got, tt.want)
			}
		}
	}
}

func TestStatViewTrimsRow(t *testing.T) {
	row := sleeper.PlayerStat{
		PlayerID: "12502",
		Team:     new("TEN"),
		Opponent: new("HOU"),
		GameID:   new("202611605"),
		Week:     new(16),
		Stats:    map[string]any{"pts_ppr": 12.4},
		Player: map[string]any{
			"first_name": "Gunnar", "last_name": "Helm", "position": "TE",
			"injury_status": nil, "metadata": map[string]any{"channel_id": "1"},
		},
	}
	got := statView(&row)
	want := map[string]any{
		colPlayerID: "12502", colName: "Gunnar Helm", colPosition: "TE", colTeam: "TEN",
		"opponent": "HOU", "week": 16, "game_id": "202611605",
		"stats": map[string]any{"pts_ppr": 12.4},
	}
	assertSameJSON(t, "statView", got, want)

	season := sleeper.PlayerStat{PlayerID: "TEAM_CAR", Stats: nil}
	got = statView(&season)
	for key, value := range got {
		if value == "" || value == nil {
			t.Errorf("statView emitted empty %q: %v", key, got)
		}
		if key == colName || key == "week" {
			t.Errorf("statView emitted %q for a row without it: %v", key, got)
		}
	}
	if stats, ok := got["stats"].(map[string]any); !ok || len(stats) != 0 {
		t.Errorf("stats: got %v, want an empty map", got["stats"])
	}
}

func TestScoreViewTotalsAndState(t *testing.T) {
	md := map[string]any{
		"home_team": "ATL", "away_team": "TB",
		"home_score_quarter1": 7.0, "home_score_quarter2": 3.0, "home_score_quarter3": 0.0,
		"home_score_quarter4": 7.0, "home_score_overtime": 3.0,
		"away_score_quarter1": 7.0, "away_score_quarter2": nil, "away_score_quarter4": 9.0,
		"home_record": "4-10-0", "away_record": "5-9-0",
		"has_started": true, "is_over": true, "is_overtime": true, "is_in_progress": false,
		"canceled": false, "channel_id": "1", "spread": -3.5,
	}
	row := sleeper.GameScore{
		GameID:    "202611602",
		Week:      new(16),
		Date:      new("2026-12-27"),
		Status:    "final",
		StartTime: nil,
		Metadata:  md,
	}
	got := scoreView(&row)
	want := map[string]any{
		"game_id": "202611602", "status": "final", "home_team": "ATL", "away_team": "TB",
		"home_score": 20, "away_score": 16, "home_record": "4-10-0", "away_record": "5-9-0",
		"has_started": true, "is_in_progress": false, "is_over": true, "is_overtime": true,
		"week": 16, "date": "2026-12-27",
	}
	assertSameJSON(t, "scoreView", got, want)
}

func TestCreateLeagueTransactionValidation(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(string) string { return `{}` })
	svc := &Service{gql: fake.client}
	cases := []struct {
		name    string
		req     TransactionRequest
		wantErr error
	}{
		{"not confirmed", TransactionRequest{LeagueID: "1", Adds: []string{"12502"}}, errConfirmRequired},
		{"no league", TransactionRequest{LeagueID: "", Adds: []string{"12502"}, Confirm: true}, errGraphQLLeagueID},
		{"no players", TransactionRequest{LeagueID: "1", Drops: []string{}, Confirm: true}, errTransactionEmpty},
		// Without the player that has no id, the rest would be another move.
		{"blank id", TransactionRequest{LeagueID: "1", Adds: []string{" "}, Drops: []string{"5022"}, Confirm: true}, errTransactionPlayerID},
		{"id 0", TransactionRequest{LeagueID: "1", Adds: []string{"12502"}, Drops: []string{"0"}, Confirm: true}, errTransactionPlayerID},
		{"negative id", TransactionRequest{LeagueID: "1", Adds: []string{"-3"}, Confirm: true}, errTransactionPlayerID},
		{"name", TransactionRequest{LeagueID: "1", Adds: []string{"12502", "Josh Allen"}, Confirm: true}, errTransactionPlayerID},
		{"name in capitals", TransactionRequest{LeagueID: "1", Adds: []string{"JEFFERSON"}, Confirm: true}, errTransactionPlayerID},
		{"initials", TransactionRequest{LeagueID: "1", Adds: []string{"DK"}, Drops: []string{"5022"}, Confirm: true}, errTransactionPlayerID},
		{"team in small letters", TransactionRequest{LeagueID: "1", Adds: []string{"sea"}, Confirm: true}, errTransactionPlayerID},
		{
			"added and dropped",
			TransactionRequest{LeagueID: "1", Adds: []string{"12502"}, Drops: []string{"12502"}, Confirm: true},
			errTransactionOverlap,
		},
		{
			"commissioner type rejected",
			TransactionRequest{LeagueID: "1", Type: "commissioner", Adds: []string{"12502"}, Confirm: true},
			errTransactionType,
		},
		{
			"waiver type rejected",
			TransactionRequest{LeagueID: "1", Type: "waiver", Adds: []string{"12502"}, Confirm: true},
			errTransactionType,
		},
		{
			"trade type rejected",
			TransactionRequest{LeagueID: "1", Type: "trade", Adds: []string{"12502"}, Confirm: true},
			errTransactionType,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.CreateLeagueTransaction(context.Background(), &tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
		})
	}
	if n := len(fake.recorded()); n != 0 {
		t.Errorf("want no request sent, got %d", n)
	}
}

func TestCreateLeagueTransactionUsesOwnRoster(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(query string) string {
		switch {
		case strings.Contains(query, "me { user_id }"):
			return `{"data":{"me":{"user_id":"100"}}}`
		case strings.Contains(query, "league_rosters"):
			return `{"data":{"rosters":[{"roster_id":1,"owner_id":"2"},{"roster_id":4,"owner_id":"100"}]}}`
		default:
			return `{"data":{"transaction":{"transaction_id":"987","status":"complete","adds":{"12502":4}}}}`
		}
	})
	svc := &Service{gql: fake.client}
	txn, err := svc.CreateLeagueTransaction(context.Background(), &TransactionRequest{
		LeagueID: "lg-1",
		Adds:     []string{" 12502 ", "12502"},
		Drops:    []string{"SEA"},
		Confirm:  true,
	})
	if err != nil {
		t.Fatalf("CreateLeagueTransaction: %v", err)
	}
	if txn.TxnID != "987" || txn.Adds["12502"] != 4.0 {
		t.Errorf("transaction: %+v", txn)
	}
	calls := fake.recorded()
	if len(calls) != 3 {
		t.Fatalf("want a me lookup, a rosters request and the mutation, got %d requests", len(calls))
	}
	if !strings.HasPrefix(calls[2].query, "mutation CreateLeagueTransaction") {
		t.Errorf("last request is not the mutation: %q", calls[2].query)
	}
	vars := calls[2].variables
	if vars["type"] != "free_agent" || vars["league_id"] != "lg-1" {
		t.Errorf("variables: got %v", vars)
	}
	// Repeats are dropped; the roster is the account's own.
	if len(vars["k_adds"].([]any)) != 1 || vars["v_adds"].([]any)[0] != 4.0 {
		t.Errorf("adds: got %v %v", vars["k_adds"], vars["v_adds"])
	}
	if len(vars["k_drops"].([]any)) != 1 || vars["v_drops"].([]any)[0] != 4.0 {
		t.Errorf("drops: got %v %v", vars["k_drops"], vars["v_drops"])
	}
}

func TestCreateLeagueTransactionRejectsForeignRoster(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(query string) string {
		switch {
		case strings.Contains(query, "me { user_id }"):
			return `{"data":{"me":{"user_id":"100"}}}`
		case strings.Contains(query, "league_rosters"):
			return `{"data":{"rosters":[{"roster_id":4,"owner_id":"100"},{"roster_id":7,"owner_id":"other"}]}}`
		default:
			t.Errorf("mutation must not be called for foreign roster: %s", query)
			return `{}`
		}
	})
	svc := &Service{gql: fake.client}
	_, err := svc.CreateLeagueTransaction(context.Background(), &TransactionRequest{
		LeagueID: "1", Adds: []string{"12502"}, RosterID: 7, Confirm: true,
	})
	if !errors.Is(err, errTransactionRoster) {
		t.Fatalf("got %v, want errTransactionRoster", err)
	}
	calls := fake.recorded()
	if len(calls) != 2 {
		t.Fatalf("want only me and rosters lookups (no mutation), got %d requests", len(calls))
	}
}

func TestCreateLeagueTransactionMatchingOwnRosterAllowed(t *testing.T) {
	fake := newFakeGraphQL(t, "tok", func(query string) string {
		switch {
		case strings.Contains(query, "me { user_id }"):
			return `{"data":{"me":{"user_id":"100"}}}`
		case strings.Contains(query, "league_rosters"):
			return `{"data":{"rosters":[{"roster_id":4,"owner_id":"100"}]}}`
		default:
			return `{"data":{"transaction":{"transaction_id":"1","status":"complete"}}}`
		}
	})
	svc := &Service{gql: fake.client}
	if _, err := svc.CreateLeagueTransaction(context.Background(), &TransactionRequest{
		LeagueID: "1", Type: "free_agent", Adds: []string{"12502"}, RosterID: 4, Confirm: true,
	}); err != nil {
		t.Fatalf("CreateLeagueTransaction: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 3 {
		t.Fatalf("want me, rosters, and mutation, got %d requests", len(calls))
	}
	if got := calls[2].variables["v_adds"].([]any)[0]; got != 4.0 {
		t.Errorf("roster id: got %v, want 4", got)
	}
}

func TestCreateLeagueTransactionNotConfirmed(t *testing.T) {
	// None of these replies proves that Sleeper left the roster alone, so the
	// caller must be told to look before trying again.
	for _, reply := range []string{
		`{"data":{"transaction":null}}`,
		`{"data":{"transaction":{"transaction_id":"987"}},"errors":[{"message":"boom"}]}`,
		`{"data":`,
	} {
		fake := newFakeGraphQL(t, "tok", func(query string) string {
			switch {
			case strings.Contains(query, "me { user_id }"):
				return `{"data":{"me":{"user_id":"100"}}}`
			case strings.Contains(query, "league_rosters"):
				return `{"data":{"rosters":[{"roster_id":4,"owner_id":"100"}]}}`
			default:
				return reply
			}
		})
		svc := &Service{gql: fake.client}
		txn, err := svc.CreateLeagueTransaction(context.Background(), &TransactionRequest{
			LeagueID: "1", Adds: []string{"12502"}, Confirm: true,
		})
		if !errors.Is(err, errTransactionNotConfirmed) {
			t.Errorf("%s: got %+v, err %v, want errTransactionNotConfirmed", reply, txn, err)
		}
	}
}

func TestGraphQLErrorHints(t *testing.T) {
	none := &Service{}
	if _, err := none.MyLeagues(context.Background()); !errors.Is(err, errGraphQLNotConfigured) {
		t.Errorf("without a client: got %v", err)
	}
	if _, err := none.SeasonStats(context.Background(), &sleeper.StatQuery{}, false); !errors.Is(err, errGraphQLNotConfigured) {
		t.Errorf("stats without a client: got %v", err)
	}

	for _, err := range []error{sleeper.ErrGraphQLTokenMissing, sleeper.ErrGraphQLUnauthorized, sleeper.ErrGraphQLNoSeason} {
		hinted := withGraphQLErrorHint(err)
		if !errors.Is(hinted, err) || hinted.Error() == err.Error() {
			t.Errorf("%v: hint missing", err)
		}
	}
	// An error the caller cannot act on passes through unchanged.
	if got := withGraphQLErrorHint(errGraphQLLeagueID); got.Error() != errGraphQLLeagueID.Error() {
		t.Errorf("got %v", got)
	}

	fake := newFakeGraphQL(t, "", func(string) string { return `{}` })
	if _, err := (&Service{gql: fake.client}).MyLeagues(context.Background()); !errors.Is(err, sleeper.ErrGraphQLTokenMissing) {
		t.Errorf("without a token: got %v", err)
	}
}

func TestResolveSeasonUsesSportInfo(t *testing.T) {
	const info = `{"data":{"info":{"week":16,"season":"2026","season_type":"regular"}}}`
	fake := newFakeGraphQL(t, "", func(string) string { return info })
	ctx := context.Background()

	if got, err := resolveSeason(ctx, fake.client, sportNFL, seasonWeek{}, true); err != nil ||
		got != (seasonWeek{"2026", "regular", 16}) {
		t.Errorf("defaults: got %+v err %v", got, err)
	}
	if got, err := resolveSeason(ctx, fake.client, sportNFL, seasonWeek{season: "2025"}, true); err != nil || got.week != 0 {
		t.Errorf("another season must not borrow the current week: got %+v err %v", got, err)
	}
	if got, err := resolveSeason(ctx, fake.client, sportNFL, seasonWeek{seasonType: "post"}, true); err != nil || got.week != 0 {
		t.Errorf("another season type must not borrow the current week: got %+v err %v", got, err)
	}
	if got, err := resolveSeason(ctx, fake.client, sportNFL, seasonWeek{week: 3}, true); err != nil ||
		got != (seasonWeek{season: "2026", week: 3}) {
		t.Errorf("explicit week: got %+v err %v", got, err)
	}
	if n := len(fake.recorded()); n != 4 {
		t.Errorf("want 4 lookups so far, got %d", n)
	}
	if got, err := resolveSeason(ctx, fake.client, sportNFL, seasonWeek{season: "2026"}, false); err != nil ||
		got != (seasonWeek{season: "2026"}) {
		t.Errorf("a given season needing no week must skip the lookup: got %+v err %v", got, err)
	}
	if n := len(fake.recorded()); n != 4 {
		t.Errorf("that last call must not have looked anything up, got %d requests", n)
	}
}

func TestResolveSeasonWithoutCurrentSeason(t *testing.T) {
	fake := newFakeGraphQL(t, "", func(string) string { return `{"data":{"info":null}}` })
	_, err := resolveSeason(context.Background(), fake.client, sportNFL, seasonWeek{}, true)
	if !errors.Is(err, sleeper.ErrGraphQLNoSeason) || !strings.Contains(err.Error(), "pass season") {
		t.Errorf("got %v, want ErrGraphQLNoSeason with a hint", err)
	}
}

func TestSeasonStatsBoundedAndWeeklyDefaultsWeek(t *testing.T) {
	const info = `{"data":{"info":{"week":16,"season":"2026","season_type":"regular"}}}`
	rows := make([]string, 0, 150)
	for range 150 {
		rows = append(rows, `{"player_id":"p","stats":{"pts_ppr":1.0}}`)
	}
	body := `{"data":{"stats":[` + strings.Join(rows, ",") + `]}}`
	fake := newFakeGraphQL(t, "", func(query string) string {
		if strings.Contains(query, "sport_info") {
			return info
		}
		return body
	})
	svc := &Service{gql: fake.client}

	got, err := svc.SeasonStats(context.Background(), &sleeper.StatQuery{Season: "2026"}, false)
	if err != nil {
		t.Fatalf("SeasonStats: %v", err)
	}
	if len(got) != defaultStatLimit {
		t.Errorf("rows: got %d, want the default limit %d", len(got), defaultStatLimit)
	}
	got, err = svc.SeasonStats(context.Background(), &sleeper.StatQuery{Season: "2026", Limit: 1000}, false)
	if err != nil {
		t.Fatalf("SeasonStats: %v", err)
	}
	if len(got) != maxStatLimit {
		t.Errorf("rows: got %d, want the limit capped at %d", len(got), maxStatLimit)
	}
	if len(fake.recorded()) != 2 {
		t.Errorf("a given season must not look up the sport state, got %d requests", len(fake.recorded()))
	}

	// A missing season and week come from the sport's current state.
	if _, err := svc.WeeklyStats(context.Background(), &sleeper.StatQuery{}, false); err != nil {
		t.Fatalf("WeeklyStats: %v", err)
	}
	calls := fake.recorded()
	last := calls[len(calls)-1]
	if last.variables["week"] != 16.0 || last.variables["season"] != "2026" || !strings.Contains(last.query, "weekly_stats") {
		t.Errorf("weekly defaults: got %v %q", last.variables, last.query)
	}
}

// In the playoffs "the current week" is a postseason week. Asked for as a week of
// the regular season, it would return the games of September.
func TestCurrentWeekKeepsItsSeasonType(t *testing.T) {
	fake := newFakeGraphQL(t, "", func(query string) string {
		if strings.Contains(query, "sport_info") {
			return `{"data":{"info":{"week":2,"season":"2026","season_type":"post"}}}`
		}
		return `{"data":{"stats":[],"games":[]}}`
	})
	svc := &Service{gql: fake.client}
	for _, tt := range []struct {
		name           string
		given          seasonWeek
		wantSeasonType string
		wantWeek       float64
	}{
		{"nothing given", seasonWeek{}, "post", 2},
		{"current season given", seasonWeek{season: "2026"}, "post", 2},
		{"week given", seasonWeek{week: 5}, "regular", 5},
		{"current season type given", seasonWeek{seasonType: "post"}, "post", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := sleeper.StatQuery{Season: tt.given.season, SeasonType: tt.given.seasonType, Week: tt.given.week}
			if _, err := svc.WeeklyStats(t.Context(), &q, false); err != nil {
				t.Fatalf("WeeklyStats: %v", err)
			}
			calls := fake.recorded()
			stats := calls[len(calls)-1].variables
			if _, err := svc.Scores(t.Context(), "", tt.given.season, tt.given.seasonType, tt.given.week, ""); err != nil {
				t.Fatalf("Scores: %v", err)
			}
			calls = fake.recorded()
			scores := calls[len(calls)-1].variables
			for tool, vars := range map[string]map[string]any{"weekly stats": stats, "scores": scores} {
				if vars["season_type"] != tt.wantSeasonType || vars["week"] != tt.wantWeek {
					t.Errorf("%s: got %v, want %s week %v", tool, vars, tt.wantSeasonType, tt.wantWeek)
				}
			}
		})
	}
}

func TestWeeklyStatsWithoutCurrentWeek(t *testing.T) {
	// A season with no week yet: nothing can stand in for the week.
	fake := newFakeGraphQL(t, "", func(string) string {
		return `{"data":{"info":{"season":"2027","season_type":"pre"}}}`
	})
	svc := &Service{gql: fake.client}
	if _, err := svc.WeeklyStats(context.Background(), &sleeper.StatQuery{}, false); !errors.Is(err, errGraphQLWeek) {
		t.Errorf("got %v, want errGraphQLWeek", err)
	}
	// Nor for a past season. Without a week the request would cover all its games.
	for _, season := range []string{"", "2025"} {
		if got, err := svc.Scores(t.Context(), "", season, "", 0, ""); !errors.Is(err, errGraphQLWeek) {
			t.Errorf("scores of season %q: got %v with error %v, want errGraphQLWeek", season, got, err)
		}
	}
}

func TestScoresWithGameIDDoesNotInjectWeek(t *testing.T) {
	const info = `{"data":{"info":{"week":16,"season":"2026","season_type":"regular"}}}`
	const game = `{"data":{"games":[{"game_id":"202610101","week":1,"status":"final","metadata":{"home_team":"KC","away_team":"BUF"}}]}}`
	fake := newFakeGraphQL(t, "", func(query string) string {
		if strings.Contains(query, "sport_info") {
			return info
		}
		return game
	})
	svc := &Service{gql: fake.client}

	// Looking up an earlier game by game_id without season resolves season but must NOT inject week 16.
	games, err := svc.Scores(context.Background(), sportNFL, "", seasonTypeRegular, 0, "202610101")
	if err != nil {
		t.Fatalf("Scores by game_id: %v", err)
	}
	if len(games) != 1 || games[0]["game_id"] != "202610101" {
		t.Fatalf("games: got %v", games)
	}
	calls := fake.recorded()
	if len(calls) != 2 {
		t.Fatalf("want sport_info + scores (2 calls), got %d", len(calls))
	}
	vars := calls[1].variables
	if vars["game_id"] != "202610101" || vars["season"] != "2026" {
		t.Errorf("variables: %v", vars)
	}
	if vars["week"] != nil {
		t.Errorf("game_id lookup must not inject current week, got week=%v", vars["week"])
	}

	// Looking up a prior-season game by game_id with explicit season skips sport_info completely.
	before := len(fake.recorded())
	if _, err := svc.Scores(context.Background(), sportNFL, "2025", seasonTypeRegular, 0, "202510101"); err != nil {
		t.Fatalf("Scores prior season by game_id: %v", err)
	}
	after := fake.recorded()
	if len(after)-before != 1 {
		t.Fatalf("explicit season + game_id should skip sport_info (1 call), got %d", len(after)-before)
	}
	if after[len(after)-1].variables["week"] != nil {
		t.Errorf("prior season game_id lookup must not set week, got %v", after[len(after)-1].variables["week"])
	}

	// Without game_id, current week IS still injected.
	if _, err := svc.Scores(context.Background(), sportNFL, "", seasonTypeRegular, 0, ""); err != nil {
		t.Fatalf("Scores current week: %v", err)
	}
	last := fake.recorded()
	if last[len(last)-1].variables["week"] != 16.0 {
		t.Errorf("scores without game_id must inject current week 16, got %v", last[len(last)-1].variables["week"])
	}
}

func TestUniqueTrimmed(t *testing.T) {
	got := uniqueTrimmed([]string{" a", "b ", "a", " ", "c", "b"})
	if strings.Join(got, ",") != "a,b,,c" {
		t.Errorf("got %q", got)
	}
}

// ownerOfRoster1 answers the lookups that precede a transaction as an account
// that owns roster 1, and the transaction itself with reply.
func ownerOfRoster1(reply string) func(string) string {
	return func(q string) string {
		switch {
		case strings.Contains(q, "me {"):
			return `{"data":{"me":{"user_id":"7"}}}`
		case strings.Contains(q, "league_rosters"):
			return `{"data":{"rosters":[{"roster_id":1,"owner_id":"7"}]}}`
		default:
			return reply
		}
	}
}

func TestCreateLeagueTransactionInvalidatesRosterCache(t *testing.T) {
	var rosterHits atomic.Int32
	restSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/league/lg-1/rosters" {
			n := rosterHits.Add(1)
			if n == 1 {
				_, _ = io.WriteString(w, `[{"roster_id":1,"players":["5022"]}]`)
				return
			}
			_, _ = io.WriteString(w, `[{"roster_id":1,"players":["12502"]}]`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(restSrv.Close)

	fake := newFakeGraphQL(t, "tok", ownerOfRoster1(`{"data":{"transaction":{"transaction_id":"tx-1","status":"complete"}}}`))
	svc := &Service{
		sleeper: sleeper.New(restSrv.URL),
		gql:     fake.client,
	}

	ctx := context.Background()
	rosters, err := svc.sleeper.GetLeagueRosters(ctx, "lg-1")
	if err != nil {
		t.Fatalf("initial GetLeagueRosters: %v", err)
	}
	if len(rosters) != 1 || len(rosters[0].Players) != 1 || rosters[0].Players[0] != "5022" {
		t.Fatalf("unexpected initial rosters: %+v", rosters)
	}
	// Cached hit should not increment server counter.
	if _, cacheErr := svc.sleeper.GetLeagueRosters(ctx, "lg-1"); cacheErr != nil {
		t.Fatalf("cached GetLeagueRosters: %v", cacheErr)
	}
	if got := rosterHits.Load(); got != 1 {
		t.Fatalf("want 1 roster request before transaction, got %d", got)
	}

	// Mutation must invalidate the cached rosters for lg-1.
	if _, txnErr := svc.CreateLeagueTransaction(ctx, &TransactionRequest{
		LeagueID: "lg-1",
		Adds:     []string{"12502"},
		Drops:    []string{"5022"},
		RosterID: 1,
		Confirm:  true,
	}); txnErr != nil {
		t.Fatalf("CreateLeagueTransaction: %v", txnErr)
	}

	rosters, err = svc.sleeper.GetLeagueRosters(ctx, "lg-1")
	if err != nil {
		t.Fatalf("post-txn GetLeagueRosters: %v", err)
	}
	if got := rosterHits.Load(); got != 2 {
		t.Fatalf("want 2 roster requests after invalidation, got %d", got)
	}
	if len(rosters) != 1 || len(rosters[0].Players) != 1 || rosters[0].Players[0] != "12502" {
		t.Fatalf("expected fresh rosters after invalidation, got %+v", rosters)
	}
}

// A lost response does not mean that Sleeper did not make the move.
func TestFailedLeagueTransactionInvalidatesRosterCache(t *testing.T) {
	var rosterHits atomic.Int32
	restSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rosterHits.Add(1)
		_, _ = io.WriteString(w, `[{"roster_id":1}]`)
	}))
	t.Cleanup(restSrv.Close)
	fake := newFakeGraphQL(t, "tok", ownerOfRoster1(`{"data":{"transaction":`))
	svc := &Service{sleeper: sleeper.New(restSrv.URL), gql: fake.client}

	ctx := context.Background()
	if _, err := svc.sleeper.GetLeagueRosters(ctx, "lg-1"); err != nil {
		t.Fatalf("GetLeagueRosters before the transaction: %v", err)
	}
	if _, err := svc.CreateLeagueTransaction(ctx, &TransactionRequest{
		LeagueID: "lg-1", Adds: []string{"12502"}, RosterID: 1, Confirm: true,
	}); err == nil {
		t.Fatal("a response that is cut off must be reported as an error")
	}
	if _, err := svc.sleeper.GetLeagueRosters(ctx, "lg-1"); err != nil {
		t.Fatalf("GetLeagueRosters after the transaction: %v", err)
	}
	if got := rosterHits.Load(); got != 2 {
		t.Fatalf("got %d roster requests, want a second one after the failed transaction", got)
	}
}

// assertSameJSON compares two values by their JSON form.
func assertSameJSON(t *testing.T, what string, got, want any) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("%s: marshal got: %v", what, err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("%s: marshal want: %v", what, err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Errorf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}
