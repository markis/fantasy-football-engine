package sleeper

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedAPI answers REST requests without a network, so that tests can run
// in fake time. It records the request URIs.
type scriptedAPI struct {
	mu     sync.Mutex
	uris   []string
	answer func(call int, uri string) (status int, body string)
}

func (a *scriptedAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.uris = append(a.uris, req.URL.RequestURI())
	call := len(a.uris)
	a.mu.Unlock()
	status, body := a.answer(call, req.URL.RequestURI())
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewBufferString(body)), Request: req}, nil
}

func (a *scriptedAPI) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.uris...)
}

func newScriptedClient(answer func(call int, uri string) (int, string)) (*Client, *scriptedAPI) {
	api := &scriptedAPI{answer: answer}
	c := New("http://sleeper.invalid/v1/")
	c.client = &http.Client{Transport: api}
	return c, api
}

func restAlwaysAnswer(status int, body string) func(int, string) (int, string) {
	return func(int, string) (int, string) { return status, body }
}

// TestRESTEndpoints checks the path of every endpoint, that its payload is
// decoded, and that a failed request is an error and not an empty result.
func TestRESTEndpoints(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name, uri, body, want string
		call                  func(c *Client) (string, error)
	}{
		{"user", "/v1/user/someone", `{"user_id":"7"}`, "7", func(c *Client) (string, error) {
			u, err := c.GetUserInfo(ctx, "someone")
			return restFlexText(u.UserID), err
		}},
		{"user leagues", "/v1/user/7/leagues/nfl/2025", `[{"league_id":"L1"}]`, "L1", func(c *Client) (string, error) {
			got, err := c.GetUserLeagues(ctx, "7", "2025")
			return restOnlyItem(got, func(l *League) string { return string(l.LeagueID) }), err
		}},
		{"league", "/v1/league/L1", `{"league_id":"L1"}`, "L1", func(c *Client) (string, error) {
			got, err := c.GetLeagueInfo(ctx, "L1")
			return string(got.LeagueID), err
		}},
		{"rosters", "/v1/league/L1/rosters", `[{"owner_id":"7"}]`, "7", func(c *Client) (string, error) {
			got, err := c.GetLeagueRosters(ctx, "L1")
			return restOnlyItem(got, func(r *Roster) string { return restFlexText(r.OwnerID) }), err
		}},
		{"league users", "/v1/league/L1/users", `[{"user_id":"7"}]`, "7", func(c *Client) (string, error) {
			got, err := c.GetLeagueUsers(ctx, "L1")
			return restOnlyItem(got, func(u *User) string { return restFlexText(u.UserID) }), err
		}},
		{"matchups", "/v1/league/L1/matchups/5", `[{"roster_id":3}]`, "3", func(c *Client) (string, error) {
			got, err := c.GetLeagueMatchups(ctx, "L1", 5)
			return restOnlyItem(got, func(m *Matchup) string { return strconv.Itoa(int(m.RosterID)) }), err
		}},
		{"transactions", "/v1/league/L1/transactions/5", `[{"transaction_id":"T1"}]`, "T1", func(c *Client) (string, error) {
			got, err := c.GetLeagueTransactions(ctx, "L1", 5)
			return restOnlyItem(got, func(x *Transaction) string { return string(x.TxnID) }), err
		}},
		{"drafts", "/v1/league/L1/drafts", `[{"draft_id":"D1"}]`, "D1", func(c *Client) (string, error) {
			got, err := c.GetLeagueDrafts(ctx, "L1")
			return restOnlyItem(got, func(d *Draft) string { return string(d.DraftID) }), err
		}},
		{"traded picks", "/v1/league/L1/traded_picks", `[{"round":2}]`, "2", func(c *Client) (string, error) {
			got, err := c.GetLeagueTradedPicks(ctx, "L1")
			return restOnlyItem(got, func(p *TradedPick) string { return strconv.Itoa(int(p.Round)) }), err
		}},
		{
			"trending", "/v1/players/nfl/trending/drop?lookback_hours=12&limit=3", `[{"player_id":"4046"}]`, "4046",
			func(c *Client) (string, error) {
				got, err := c.GetTrendingPlayers(ctx, "drop", 12, 3)
				return restOnlyItem(got, func(p *TrendingPlayer) string { return string(p.PlayerID) }), err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, api := newScriptedClient(restAlwaysAnswer(http.StatusOK, tc.body))
			got, err := tc.call(c)
			if err != nil || got != tc.want {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
			if uris := api.requests(); len(uris) != 1 || uris[0] != tc.uri {
				t.Errorf("requested %q, want %q", uris, tc.uri)
			}
			broken, _ := newScriptedClient(restAlwaysAnswer(http.StatusOK, `{"truncated`))
			if got, err := tc.call(broken); err == nil {
				t.Errorf("a cut-off response gave %q without an error", got)
			}
		})
	}
}

func restFlexText(s *FlexString) string {
	if s == nil {
		return ""
	}
	return string(*s)
}

func restOnlyItem[T any](items []T, text func(*T) string) string {
	if len(items) != 1 {
		return strconv.Itoa(len(items)) + " items"
	}
	return text(&items[0])
}

func TestRESTRetriesOnlyTransientErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, api := newScriptedClient(func(call int, _ string) (int, string) {
			if call < 3 {
				return http.StatusBadGateway, "try later"
			}
			return http.StatusOK, `{"user_id":"7"}`
		})
		if u, err := c.GetUserInfo(t.Context(), "7"); err != nil || restFlexText(u.UserID) != "7" {
			t.Errorf("third attempt: got %q, %v", restFlexText(u.UserID), err)
		}
		if n := len(api.requests()); n != 3 {
			t.Errorf("%d requests, want 3", n)
		}

		c, api = newScriptedClient(restAlwaysAnswer(http.StatusNotFound, "no such user"))
		_, err := c.GetUserInfo(t.Context(), "7")
		if !errors.Is(err, errSleeperHTTP) || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "no such user") {
			t.Errorf("got %v, want the status and body", err)
		}
		if n := len(api.requests()); n != 1 {
			t.Errorf("%d requests, want 1: the user will not appear on the next try", n)
		}
	})
}

func TestRESTCache_ServesCopiesUntilExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, api := newScriptedClient(restAlwaysAnswer(http.StatusOK, `[{"owner_id":"7","players":["4046"]}]`))
		rosters, err := c.GetLeagueRosters(t.Context(), "L1")
		if err != nil {
			t.Fatal(err)
		}
		rosters[0].Players[0] = "changed by the caller"

		time.Sleep(4 * time.Minute)
		cached, err := c.GetLeagueRosters(t.Context(), "L1")
		if err != nil {
			t.Fatal(err)
		}
		if got := cached[0].Players[0]; got != "4046" {
			t.Errorf("cached roster holds %q: callers share one copy", got)
		}
		if n := len(api.requests()); n != 1 {
			t.Errorf("%d requests within the cache lifetime, want 1", n)
		}

		time.Sleep(2 * time.Minute)
		if _, err := c.GetLeagueRosters(t.Context(), "L1"); err != nil {
			t.Fatal(err)
		}
		if n := len(api.requests()); n != 2 {
			t.Errorf("%d requests after the entry expired, want 2", n)
		}
	})
}

// The client lives as long as the daemon, so its cache has to stay bounded.
func TestRESTCache_StaysBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newScriptedClient(restAlwaysAnswer(http.StatusOK, `{"user_id":"7"}`))
		fill := func(prefix string, n int) {
			for i := range n {
				if _, err := c.GetUserInfo(t.Context(), prefix+strconv.Itoa(i)); err != nil {
					t.Fatal(err)
				}
			}
		}
		fill("old", cacheSweepThreshold)
		time.Sleep(6 * time.Minute)
		fill("new", 1)
		if n := len(c.cache); n != 1 {
			t.Errorf("%d entries after the old ones expired, want only the new one", n)
		}
		fill("hot", 2*cacheSweepThreshold)
		if n := len(c.cache); n > cacheSweepThreshold {
			t.Errorf("%d unexpired entries, want at most %d", n, cacheSweepThreshold)
		}
	})
}

var errStopDump = errors.New("stop")

func TestRESTStreamPlayerDump(t *testing.T) {
	collect := func(body string, stopAt string) ([]string, error) {
		c, _ := newScriptedClient(restAlwaysAnswer(http.StatusOK, body))
		var seen []string
		err := c.StreamPlayerDump(t.Context(), func(pid string, p *Player) error {
			if pid == stopAt {
				return errStopDump
			}
			name := "?"
			if p.FullName != nil {
				name = *p.FullName
			}
			seen = append(seen, pid+"="+name)
			return nil
		})
		return seen, err
	}

	const two = `{"1":{"full_name":"A B"},"2":{"full_name":"C D"}}`
	if seen, err := collect(two, ""); err != nil || strings.Join(seen, ",") != "1=A B,2=C D" {
		t.Errorf("got %q, %v", seen, err)
	}
	if seen, err := collect(two, "2"); !errors.Is(err, errStopDump) || len(seen) != 1 {
		t.Errorf("callback error: got %q, %v; want it passed on after one player", seen, err)
	}
	if _, err := collect(`[]`, ""); !errors.Is(err, errPlayerDumpShape) {
		t.Errorf("array: got %v, want %v", err, errPlayerDumpShape)
	}
	// A connection that breaks off must not pass for a complete, smaller dump.
	for _, body := range []string{``, `{"1":{"full_name":"A B"},"2":{"full`, `{"1":{"full_name":"A B"}`} {
		if seen, err := collect(body, ""); err == nil {
			t.Errorf("cut-off dump %q gave %q without an error", body, seen)
		}
	}
}

func TestCurrentWeek_ClampsToSeason(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  int
	}{
		{`{"week":5,"season_type":"regular"}`, 5},
		{`{"week":2,"season_type":"pre"}`, 2},
		{`{"week":-1,"season_type":"regular"}`, 0},
		{`{"week":22,"season_type":"regular"}`, 18},
		{`{"week":5,"season_type":"unheard of"}`, 0},
		{`not json`, 0},
	} {
		c, _ := newScriptedClient(restAlwaysAnswer(http.StatusOK, tc.state))
		if got := c.CurrentWeek(t.Context()); got != tc.want {
			t.Errorf("%s: week %d, want %d", tc.state, got, tc.want)
		}
	}
}

func TestRESTCurrentSeason(t *testing.T) {
	c, _ := newScriptedClient(restAlwaysAnswer(http.StatusOK, `{"season":"2031"}`))
	if got := c.CurrentSeason(t.Context()); got != "2031" {
		t.Errorf("season = %q, want Sleeper's 2031", got)
	}
	synctest.Test(t, func(t *testing.T) {
		down, _ := newScriptedClient(restAlwaysAnswer(http.StatusServiceUnavailable, ""))
		// Fake time starts on 2000-01-01, which is still in the 1999 season.
		if got := down.CurrentSeason(context.Background()); got != "1999" {
			t.Errorf("season = %q without Sleeper in January 2000, want 1999", got)
		}
	})
	for date, want := range map[string]string{"2026-02-28": "2025", "2026-03-01": "2026", "2026-12-31": "2026"} {
		day, err := time.Parse(time.DateOnly, date)
		if err != nil {
			t.Fatal(err)
		}
		if got := nflSeasonFromDate(day); got != want {
			t.Errorf("%s: season %q, want %q", date, got, want)
		}
	}
}
