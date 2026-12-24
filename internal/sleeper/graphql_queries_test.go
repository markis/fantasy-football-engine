package sleeper

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGraphQLAuthorized_NeedsNonBlankToken(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		token string
		want  bool
	}{{"", false}, {" \n", false}, {"tok", true}} {
		if got := NewGraphQL("https://sleeper.test", tt.token).Authorized(); got != tt.want {
			t.Errorf("Authorized() with token %q = %v, want %v", tt.token, got, tt.want)
		}
	}
}

func TestPlayerStats_SendsPlayerAndOptionalWeek(t *testing.T) {
	t.Parallel()
	fake := newGraphQLFake(t, "", ok(`{"data":{"stats":[{"player_id":"4046","week":3}]}}`))
	if _, err := fake.client.PlayerStats(t.Context(), "", &StatQuery{}); !errors.Is(err, errPlayerIDRequired) {
		t.Fatalf("error without a player = %v, want errPlayerIDRequired", err)
	}
	for _, week := range []int{0, 3} {
		stats, err := fake.client.PlayerStats(t.Context(), "4046", &StatQuery{Sport: "nfl", Season: "2026", Week: week})
		if err != nil || len(stats) != 1 {
			t.Fatalf("week %d: got %+v, error %v", week, stats, err)
		}
	}

	calls := fake.recorded()
	if len(calls) != 2 {
		t.Fatalf("%d requests, want 2: the one without a player must not be sent", len(calls))
	}
	want := map[string]any{
		"player_id": "4046", "sport": "nfl", "season": "2026", "season_type": "regular", "category": "stat",
	}
	for i, call := range calls {
		for name, value := range want {
			if call.variables[name] != value {
				t.Errorf("request %d: %s = %v, want %v", i, name, call.variables[name], value)
			}
		}
	}
	if week := calls[0].variables["week"]; week != nil {
		t.Errorf("season totals asked for week %v", week)
	}
	if week := calls[1].variables["week"]; week != float64(3) {
		t.Errorf("week = %v, want 3", week)
	}
}

func TestSportInfo_NeedsCurrentSeason(t *testing.T) {
	t.Parallel()
	inSeason := newGraphQLFake(t, "", ok(`{"data":{"info":{"season":"2026","season_type":"regular","week":7}}}`))
	info, err := inSeason.client.SportInfo(t.Context(), "nfl")
	if err != nil || info.Season != "2026" || info.SeasonType != "regular" || info.Week == nil || *info.Week != 7 {
		t.Errorf("SportInfo() = %+v, %v", info, err)
	}
	for _, body := range []string{`{"data":{"info":null}}`, `{"data":{}}`, `{"data":{"info":{"season":""}}}`} {
		between := newGraphQLFake(t, "", ok(body))
		if _, err := between.client.SportInfo(t.Context(), "nba"); !errors.Is(err, ErrGraphQLNoSeason) {
			t.Errorf("%s: error = %v, want ErrGraphQLNoSeason", body, err)
		}
	}
	malformed := newGraphQLFake(t, "", ok(`{"data":{"info":[1]}}`))
	if _, err := malformed.client.SportInfo(t.Context(), "nfl"); !errors.Is(err, errGraphQLDecode) {
		t.Errorf("error = %v, want errGraphQLDecode", err)
	}
}

func TestLeagueIDRequired_BeforeAnyRequest(t *testing.T) {
	t.Parallel()
	fake := newGraphQLFake(t, "tok", ok(`{"data":{}}`))
	if _, err := fake.client.LeagueTransactions(t.Context(), "", TransactionOptions{}); !errors.Is(err, errLeagueIDRequired) {
		t.Errorf("LeagueTransactions error = %v", err)
	}
	if _, err := fake.client.MyRosterID(t.Context(), ""); !errors.Is(err, errLeagueIDRequired) {
		t.Errorf("MyRosterID error = %v", err)
	}
	if calls := fake.recorded(); len(calls) != 0 {
		t.Errorf("%d requests were sent", len(calls))
	}
}

func TestMyRosterID_ReportsFailedLookups(t *testing.T) {
	t.Parallel()
	for _, failing := range []string{"query Me", "query RosterOwners"} {
		fake := newGraphQLFake(t, "tok", func(query string) (int, string) {
			if strings.Contains(query, failing) {
				return http.StatusInternalServerError, "down"
			}
			return http.StatusOK, `{"data":{"me":{"user_id":"me"}}}`
		})
		if _, err := fake.client.MyRosterID(t.Context(), "42"); !errors.Is(err, errGraphQLHTTP) {
			t.Errorf("error with failing %q = %v, want errGraphQLHTTP", failing, err)
		}
	}
}

func TestGraphQLRows_RejectsWrongRowType(t *testing.T) {
	t.Parallel()
	fake := newGraphQLFake(t, "tok", ok(`{"data":{"leagues":[{"league_id":"1"},"not a league"]}}`))
	leagues, err := fake.client.MyLeagues(t.Context())
	if !errors.Is(err, errGraphQLDecode) || leagues != nil {
		t.Errorf("got %+v, error %v, want no leagues and errGraphQLDecode", leagues, err)
	}
}

// A response cut off at any point is an error: a partial list would read as
// the whole one.
func TestGraphQLList_RejectsEveryTruncation(t *testing.T) {
	t.Parallel()
	const whole = `{"extra":1,"data":{"other":2,"leagues":[{"league_id":"1"},{"league_id":"2"}]},"errors":[]}`
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	client := NewGraphQL(server.URL, "tok")
	for size := range len(whole) {
		body = whole[:size]
		if leagues, err := client.MyLeagues(t.Context()); !errors.Is(err, errGraphQLDecode) {
			t.Errorf("%s: got %d leagues, error %v, want errGraphQLDecode", body, len(leagues), err)
		}
	}
	body = whole
	if leagues, err := client.MyLeagues(t.Context()); err != nil || len(leagues) != 2 {
		t.Errorf("whole response: got %d leagues, error %v", len(leagues), err)
	}
}

func TestGraphQLRequest_ReportsUnreachableServer(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	client := NewGraphQL(server.URL, "")
	if _, err := client.SportInfo(t.Context(), "nfl"); err == nil || !strings.Contains(err.Error(), "sleeper graphql request") {
		t.Errorf("error = %v, want a request error", err)
	}
}
