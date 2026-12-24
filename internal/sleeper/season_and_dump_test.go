package sleeper

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestCurrentWeekWithoutUsableState(t *testing.T) {
	for name, body := range map[string]string{
		"unreadable state": `not json`,
		"negative week":    `{"week":-1,"season":"2026","season_type":"pre"}`,
		"before preseason": `{"week":0,"season":"2026","season_type":"pre"}`,
	} {
		if got := newStateServer(t, body).CurrentWeek(t.Context()); got != 0 {
			t.Errorf("%s: week %d, want 0", name, got)
		}
	}
}

func TestCurrentSeasonPrefersSleeper(t *testing.T) {
	// A season that no calendar date of today would give.
	if got := newStateServer(t, `{"season":"2019","season_type":"off"}`).CurrentSeason(t.Context()); got != "2019" {
		t.Errorf("season %s, want Sleeper's 2019", got)
	}
	for name, body := range map[string]string{"unreadable state": `not json`, "no season": `{"week":3}`} {
		before := nflSeasonFromDate(time.Now())
		got := newStateServer(t, body).CurrentSeason(t.Context())
		if after := nflSeasonFromDate(time.Now()); got != before && got != after {
			t.Errorf("%s: season %q, want the date's %s", name, got, after)
		}
	}
}

func TestNFLSeasonFromDateTurnsInMarch(t *testing.T) {
	for date, want := range map[string]string{
		"2026-12-31": "2026", "2027-01-01": "2026", "2027-02-28": "2026", "2027-03-01": "2027", "2027-09-09": "2027",
	} {
		day, err := time.Parse(time.DateOnly, date)
		if err != nil {
			t.Fatal(err)
		}
		if got := nflSeasonFromDate(day); got != want {
			t.Errorf("%s: season %s, want %s", date, got, want)
		}
	}
}

func TestStreamPlayerDumpVisitsPlayersInOrder(t *testing.T) {
	client := newStateServer(t, `{"4046":{"full_name":"Patrick Mahomes"},"4984":{"full_name":"Josh Allen"},"KC":{}}`)
	var seen []string
	err := client.StreamPlayerDump(t.Context(), func(pid string, p *Player) error {
		name := ""
		if p.FullName != nil {
			name = *p.FullName
		}
		seen = append(seen, pid+"="+name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"4046=Patrick Mahomes", "4984=Josh Allen", "KC="}; !slices.Equal(seen, want) {
		t.Errorf("got %v, want %v", seen, want)
	}
}

func TestStreamPlayerDumpErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		body    string
		visited int
	}{
		"empty body":     {``, 0},
		"not an object":  {`[{"full_name":"A"}]`, 0},
		"cut off":        {`{"1":{},"2":{"full_name":`, 1},
		"key cut off":    {`{"1":{},"2`, 1},
		"player a list":  {`{"1":{},"2":[]}`, 1},
		"not valid JSON": {`<html>`, 0},
	} {
		visited := 0
		err := newStateServer(t, tt.body).StreamPlayerDump(t.Context(), func(string, *Player) error {
			visited++
			return nil
		})
		if err == nil || visited != tt.visited {
			t.Errorf("%s: error %v after %d players, want an error after %d", name, err, visited, tt.visited)
		}
	}
	err := newStateServer(t, `[]`).StreamPlayerDump(t.Context(), func(string, *Player) error { return nil })
	if !errors.Is(err, errPlayerDumpShape) {
		t.Errorf("list: got %v, want errPlayerDumpShape", err)
	}
}

func TestStreamPlayerDumpStopsWhenCallbackFails(t *testing.T) {
	visited := 0
	err := newStateServer(t, `{"1":{},"2":{}}`).StreamPlayerDump(t.Context(), func(string, *Player) error {
		visited++
		return io.ErrShortWrite
	})
	if !errors.Is(err, io.ErrShortWrite) || visited != 1 {
		t.Errorf("got %v after %d players, want the callback's error after 1", err, visited)
	}
}

// leagueReads calls each list endpoint and returns how many entries it gave.
var leagueReads = map[string]struct {
	path string
	call func(t *testing.T, c *Client) (int, error)
}{
	"GetUserLeagues": {"/user/u1/leagues/nfl/2026", func(t *testing.T, c *Client) (int, error) {
		t.Helper()
		got, err := c.GetUserLeagues(t.Context(), "u1", "2026")
		return len(got), err
	}},
	"GetLeagueRosters": {"/league/L1/rosters", func(t *testing.T, c *Client) (int, error) {
		t.Helper()
		got, err := c.GetLeagueRosters(t.Context(), "L1")
		return len(got), err
	}},
	"GetLeagueUsers": {"/league/L1/users", func(t *testing.T, c *Client) (int, error) {
		t.Helper()
		got, err := c.GetLeagueUsers(t.Context(), "L1")
		return len(got), err
	}},
	"GetLeagueMatchups": {"/league/L1/matchups/7", func(t *testing.T, c *Client) (int, error) {
		t.Helper()
		got, err := c.GetLeagueMatchups(t.Context(), "L1", 7)
		return len(got), err
	}},
	"GetLeagueTransactions": {"/league/L1/transactions/7", func(t *testing.T, c *Client) (int, error) {
		t.Helper()
		got, err := c.GetLeagueTransactions(t.Context(), "L1", 7)
		return len(got), err
	}},
	"GetLeagueDrafts": {"/league/L1/drafts", func(t *testing.T, c *Client) (int, error) {
		t.Helper()
		got, err := c.GetLeagueDrafts(t.Context(), "L1")
		return len(got), err
	}},
	"GetLeagueTradedPicks": {"/league/L1/traded_picks", func(t *testing.T, c *Client) (int, error) {
		t.Helper()
		got, err := c.GetLeagueTradedPicks(t.Context(), "L1")
		return len(got), err
	}},
	"GetTrendingPlayers": {
		"/players/nfl/trending/add?lookback_hours=24&limit=5",
		func(t *testing.T, c *Client) (int, error) {
			t.Helper()
			got, err := c.GetTrendingPlayers(t.Context(), "add", 24, 5)
			return len(got), err
		},
	},
}

func TestListEndpointsPathAndCache(t *testing.T) {
	for name, tt := range leagueReads {
		t.Run(name, func(t *testing.T) {
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.RequestURI())
				_, _ = io.WriteString(w, `[{},{}]`)
			}))
			client := New(server.URL + "/")
			for range 2 {
				if n, err := tt.call(t, client); err != nil || n != 2 {
					t.Errorf("got %d entries, %v, want 2", n, err)
				}
			}
			server.Close() // waits for the handler, so paths can be read
			if !slices.Equal(paths, []string{tt.path}) {
				t.Errorf("requested %v, want %s once and then the cache", paths, tt.path)
			}
		})
	}
}

func TestListEndpointsReportUnreadableBody(t *testing.T) {
	for name, tt := range leagueReads {
		if n, err := tt.call(t, newStateServer(t, `{"cut`)); err == nil || n != 0 {
			t.Errorf("%s: got %d entries, %v, want an error", name, n, err)
		}
	}
}

func TestSingleObjectEndpoints(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = io.WriteString(w, `{"user_id":"u1","league_id":"L1"}`)
	}))
	client := New(server.URL)
	user, userErr := client.GetUserInfo(t.Context(), "someone")
	league, leagueErr := client.GetLeagueInfo(t.Context(), "L1")
	server.Close()
	if userErr != nil || leagueErr != nil {
		t.Fatalf("user: %v, league: %v", userErr, leagueErr)
	}
	if user.UserID == nil || *user.UserID != "u1" || league.LeagueID != "L1" {
		t.Errorf("got user %+v, league %q", user, league.LeagueID)
	}
	if want := []string{"/user/someone", "/league/L1"}; !slices.Equal(paths, want) {
		t.Errorf("requested %v, want %v", paths, want)
	}
	broken := newStateServer(t, `[`)
	if _, err := broken.GetUserInfo(t.Context(), "someone"); err == nil {
		t.Error("GetUserInfo: no error for an unreadable body")
	}
	if _, err := broken.GetLeagueInfo(t.Context(), "L1"); err == nil {
		t.Error("GetLeagueInfo: no error for an unreadable body")
	}
}
