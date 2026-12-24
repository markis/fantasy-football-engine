package sleeper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"ff-engine/internal/models"
)

// stateDocsSample is the /state/nfl response from Sleeper's docs, with the
// keys the client reads. Sleeper names season_type and league_season in
// snake_case, and sends the league year as a string.
const stateDocsSample = `{
	"week": 2,
	"season_type": "regular",
	"season_start_date": "2020-09-10",
	"season": "2020",
	"previous_season": "2019",
	"leg": 2,
	"league_season": "2021",
	"league_create_season": "2021",
	"display_week": 3
}`

// newStateServer serves body as the NFL state.
func newStateServer(t *testing.T, body string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return New(server.URL)
}

func TestGetNFLStateReadsSleeperKeys(t *testing.T) {
	client := newStateServer(t, stateDocsSample)
	state, err := client.GetNFLState(context.Background())
	if err != nil {
		t.Fatalf("GetNFLState: %v", err)
	}
	eqInt(t, "Week", state.Week, 2)
	eqStr(t, "Season", state.Season, "2020")
	eqStr(t, "SeasonType", state.SeasonType, "regular")
	eqInt(t, "LeagueYear", state.LeagueYear, 2021)

	// The client caches responses for five minutes, so a second read decodes
	// the cached copy and must give the same state.
	again, err := client.GetNFLState(context.Background())
	if err != nil {
		t.Fatalf("cached GetNFLState: %v", err)
	}
	if *again != *state {
		t.Errorf("cached state differs: got %+v, want %+v", *again, *state)
	}
}

// TestNFLStateJSONIsUnchanged guards the shape the get_nfl_state tool
// returns: the keys stay camelCase even though Sleeper's payload is snake_case.
func TestNFLStateJSONIsUnchanged(t *testing.T) {
	raw, err := json.Marshal(models.NFLState{Week: 2, Season: "2020", SeasonType: "regular", LeagueYear: 2021})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"week":2,"season":"2020","seasonType":"regular","leagueYear":2021}`
	if string(raw) != want {
		t.Errorf("JSON: got %s, want %s", raw, want)
	}
}

func TestCurrentWeekFollowsSeasonType(t *testing.T) {
	cases := []struct {
		name       string
		seasonType string
		week       int
		want       int
	}{
		{"regular mid-season", "regular", 2, 2},
		{"regular capped at 18", "regular", 20, 18},
		{"pre week 1", "pre", 1, 1},
		{"post playoff week 1", "post", 1, 18}, // Sleeper resets week to 1..4 during playoffs; all 18 regular weeks are complete
		{"post super bowl week 4", "post", 4, 18},
		{"post week 19", "post", 19, 18},
		{"off season week 0", "off", 0, 18}, // off-season still covers all 18 regular-season weeks
		{"off season week 16", "off", 16, 18},
		{"unrecognized season type", "", 16, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newStateServer(t, `{"week":`+strconv.Itoa(tc.week)+`,"season":"2026","season_type":"`+tc.seasonType+`"}`)
			if got := client.CurrentWeek(context.Background()); got != tc.want {
				t.Errorf("CurrentWeek: got %d, want %d", got, tc.want)
			}
		})
	}
}
