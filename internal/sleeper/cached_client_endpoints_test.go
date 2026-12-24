package sleeper

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// cachedScriptedReply is one answer of a scripted transport.
type cachedScriptedReply struct {
	status int // 0 breaks the connection
	body   io.Reader
}

var errCachedConnectionLost = errors.New("connection lost")

// newCachedScriptedClient returns a client that gets the replies in order, the last of
// them again and again, and a function returning the requested URLs. It needs no
// network, so it can run on synctest's fake clock.
func newCachedScriptedClient(replies ...cachedScriptedReply) (*Client, func() []string) {
	var urls []string
	c := New("http://sleeper.test/v1/")
	c.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reply := replies[min(len(urls), len(replies)-1)]
		urls = append(urls, r.URL.String())
		if reply.status == 0 {
			return nil, errCachedConnectionLost
		}
		return &http.Response{StatusCode: reply.status, Body: io.NopCloser(reply.body)}, nil
	})}
	return c, func() []string { return urls }
}

func cachedOkReply(body string) cachedScriptedReply {
	return cachedScriptedReply{status: http.StatusOK, body: strings.NewReader(body)}
}

// Every getter asks for its own path and decodes the answer into its type.
func TestCachedClientEndpoints(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		path, body string
		call       func(c *Client) (any, error) // returns an id from the answer
		want       any
	}{
		{"user/markis", `{"user_id":"42"}`, func(c *Client) (any, error) {
			u, err := c.GetUserInfo(ctx, "markis")
			return *u.UserID, err
		}, FlexString("42")},
		{"user/42/leagues/nfl/2026", `[{"league_id":"1001"}]`, func(c *Client) (any, error) {
			l, err := c.GetUserLeagues(ctx, "42", "2026")
			return l[0].LeagueID, err
		}, FlexString("1001")},
		{"league/1001", `{"league_id":"1001"}`, func(c *Client) (any, error) {
			l, err := c.GetLeagueInfo(ctx, "1001")
			return l.LeagueID, err
		}, FlexString("1001")},
		{"league/1001/users", `[{"user_id":"42"}]`, func(c *Client) (any, error) {
			u, err := c.GetLeagueUsers(ctx, "1001")
			return *u[0].UserID, err
		}, FlexString("42")},
		{"league/1001/matchups/3", `[{"roster_id":7}]`, func(c *Client) (any, error) {
			m, err := c.GetLeagueMatchups(ctx, "1001", 3)
			return m[0].RosterID, err
		}, FlexInt(7)},
		{"league/1001/transactions/3", `[{"transaction_id":"t1"}]`, func(c *Client) (any, error) {
			x, err := c.GetLeagueTransactions(ctx, "1001", 3)
			return x[0].TxnID, err
		}, FlexString("t1")},
		{"league/1001/drafts", `[{"draft_id":"d1"}]`, func(c *Client) (any, error) {
			d, err := c.GetLeagueDrafts(ctx, "1001")
			return d[0].DraftID, err
		}, FlexString("d1")},
		{"league/1001/traded_picks", `[{"round":2}]`, func(c *Client) (any, error) {
			p, err := c.GetLeagueTradedPicks(ctx, "1001")
			return p[0].Round, err
		}, FlexInt(2)},
		{"players/nfl/trending/add?lookback_hours=24&limit=5", `[{"player_id":"4046","count":9}]`, func(c *Client) (any, error) {
			p, err := c.GetTrendingPlayers(ctx, "add", 24, 5)
			return p[0].PlayerID, err
		}, FlexString("4046")},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			c, urls := newCachedScriptedClient(cachedOkReply(tt.body))
			got, err := tt.call(c)
			if err != nil || got != tt.want {
				t.Errorf("got %v, %v, want %v", got, err, tt.want)
			}
			if want := "http://sleeper.test/v1/" + tt.path; len(urls()) != 1 || urls()[0] != want {
				t.Errorf("requested %q, want %q", urls(), want)
			}
		})
	}
}

// A getter whose answer does not fit reports it instead of returning an empty
// value, which would read as "has none".
func TestCachedClientEndpointsReportBadAnswers(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(c *Client) error{
		"GetNFLState":           func(c *Client) error { _, err := c.GetNFLState(ctx); return err },
		"GetUserInfo":           func(c *Client) error { _, err := c.GetUserInfo(ctx, "1"); return err },
		"GetUserLeagues":        func(c *Client) error { _, err := c.GetUserLeagues(ctx, "1", "2026"); return err },
		"GetLeagueInfo":         func(c *Client) error { _, err := c.GetLeagueInfo(ctx, "1"); return err },
		"GetLeagueRosters":      func(c *Client) error { _, err := c.GetLeagueRosters(ctx, "1"); return err },
		"GetLeagueUsers":        func(c *Client) error { _, err := c.GetLeagueUsers(ctx, "1"); return err },
		"GetLeagueMatchups":     func(c *Client) error { _, err := c.GetLeagueMatchups(ctx, "1", 1); return err },
		"GetLeagueTransactions": func(c *Client) error { _, err := c.GetLeagueTransactions(ctx, "1", 1); return err },
		"GetLeagueDrafts":       func(c *Client) error { _, err := c.GetLeagueDrafts(ctx, "1"); return err },
		"GetLeagueTradedPicks":  func(c *Client) error { _, err := c.GetLeagueTradedPicks(ctx, "1"); return err },
		"GetTrendingPlayers":    func(c *Client) error { _, err := c.GetTrendingPlayers(ctx, "add", 24, 5); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			c, _ := newCachedScriptedClient(cachedOkReply(`"unexpected"`))
			if err := call(c); err == nil {
				t.Error("no error for an answer of the wrong type")
			}
		})
	}
}

func TestCachedClientGetDoesNotCacheUnusableBody(t *testing.T) {
	for name, tt := range map[string]struct {
		broken cachedScriptedReply
		want   error
	}{
		"cut off": {
			cachedScriptedReply{status: http.StatusOK, body: io.MultiReader(strings.NewReader(`[{"roster`), cachedBrokenReader{})},
			errCachedConnectionLost,
		},
		"not JSON":    {cachedOkReply(`<html>`), errSleeperInvalidJSON},
		"half a JSON": {cachedOkReply(`[{"roster_id":1}`), errSleeperInvalidJSON},
	} {
		t.Run(name, func(t *testing.T) {
			c, urls := newCachedScriptedClient(tt.broken, cachedOkReply(`[{"roster_id":2}]`))
			if got, err := c.GetLeagueRosters(context.Background(), "1"); !errors.Is(err, tt.want) {
				t.Fatalf("got %+v, %v, want %v", got, err, tt.want)
			}
			if got := mustGetRosters(t, c, "1"); got[0].RosterID != 2 || len(urls()) != 2 {
				t.Errorf("second call got %+v after %d requests, want the fresh answer", got, len(urls()))
			}
		})
	}
}

type cachedBrokenReader struct{}

func (cachedBrokenReader) Read([]byte) (int, error) { return 0, errCachedConnectionLost }

func TestCachedClientGetFetchesAgainAfterExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, urls := newCachedScriptedClient(cachedOkReply(`[{"roster_id":1}]`), cachedOkReply(`[{"roster_id":2}]`))
		mustGetRosters(t, c, "1")
		time.Sleep(defaultCacheTTL - time.Nanosecond)
		if got := mustGetRosters(t, c, "1"); got[0].RosterID != 1 || len(urls()) != 1 {
			t.Errorf("got %+v after %d requests, want the cached answer just before it expires", got, len(urls()))
		}
		time.Sleep(time.Nanosecond)
		if got := mustGetRosters(t, c, "1"); got[0].RosterID != 2 {
			t.Errorf("got %+v, want a fresh answer once the cached one expired", got)
		}
	})
}

func TestCachedClientGetRetriesWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, urls := newCachedScriptedClient(
			cachedScriptedReply{},
			cachedScriptedReply{status: http.StatusTooManyRequests, body: strings.NewReader("slow down")},
			cachedOkReply(`[{"roster_id":3}]`),
		)
		start := time.Now()
		if got := mustGetRosters(t, c, "1"); got[0].RosterID != 3 {
			t.Errorf("got %+v, want the answer of the third attempt", got)
		}
		if waited := time.Since(start); len(urls()) != 3 || waited != 3*time.Second {
			t.Errorf("%d attempts in %v, want 3 with pauses of 1s and 2s", len(urls()), waited)
		}
	})
}

func TestCachedClientGetGivesUpAfterThreeAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, urls := newCachedScriptedClient(cachedScriptedReply{status: http.StatusNotFound, body: strings.NewReader("no such league")})
		_, err := c.GetLeagueInfo(context.Background(), "1")
		if !errors.Is(err, errSleeperHTTP) || !strings.Contains(err.Error(), "404") {
			t.Errorf("err = %v, want the HTTP error with its status", err)
		}
		if len(urls()) != 3 {
			t.Errorf("%d attempts, want 3", len(urls()))
		}
		if cacheSize(c) != 0 {
			t.Error("the failure was cached")
		}
	})
}

func TestCachedClientGetWithEndedContextSendsNothing(t *testing.T) {
	c, urls := newCachedScriptedClient(cachedOkReply(`[]`))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.GetLeagueRosters(ctx, "1"); !errors.Is(err, context.Canceled) || len(urls()) != 0 {
		t.Errorf("err = %v after %d requests, want context.Canceled and none", err, len(urls()))
	}
}

func TestCachedClientStreamPlayerDump(t *testing.T) {
	const dump = `{"4046":{"first_name":"Patrick"},"KC":{"first_name":"Kansas City"}}`
	c, urls := newCachedScriptedClient(cachedOkReply(dump))
	var got []string
	err := c.StreamPlayerDump(context.Background(), func(pid string, p *Player) error {
		got = append(got, pid+" "+*p.FirstName)
		return nil
	})
	if want := "4046 Patrick, KC Kansas City"; err != nil || strings.Join(got, ", ") != want {
		t.Errorf("players = %q, %v, want %s", got, err, want)
	}
	if urls()[0] != "http://sleeper.test/v1/players/nfl" || cacheSize(c) != 0 {
		t.Errorf("requested %q and cached %d answers, want players/nfl and none", urls(), cacheSize(c))
	}
}

func TestCachedClientStreamPlayerDumpStopsOnCallbackError(t *testing.T) {
	c, _ := newCachedScriptedClient(cachedOkReply(`{"1":{},"2":{},"3":{}}`))
	calls := 0
	err := c.StreamPlayerDump(context.Background(), func(string, *Player) error {
		calls++
		return errCachedConnectionLost
	})
	if !errors.Is(err, errCachedConnectionLost) || calls != 1 {
		t.Errorf("err = %v after %d players, want the callback's error after 1", err, calls)
	}
}

func TestCachedClientStreamPlayerDumpRejectsBadDump(t *testing.T) {
	for name, tt := range map[string]struct {
		body    string
		players int // passed on before the error
		is      error
	}{
		"empty body":      {body: ``},
		"not an object":   {body: `[{"player_id":"1"}]`, is: errPlayerDumpShape},
		"bad player":      {body: `{"1":{},"2":[]}`, players: 1},
		"cut in a player": {body: `{"1":{},"2":{"first_`, players: 1},
		"cut in a key":    {body: `{"1":{},"2`, players: 1},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newCachedScriptedClient(cachedOkReply(tt.body))
			players := 0
			err := c.StreamPlayerDump(context.Background(), func(string, *Player) error { players++; return nil })
			if err == nil || (tt.is != nil && !errors.Is(err, tt.is)) {
				t.Errorf("err = %v, want one (%v)", err, tt.is)
			}
			if players != tt.players {
				t.Errorf("passed on %d players, want %d", players, tt.players)
			}
		})
	}
}

func TestCachedClientStreamPlayerDumpReportsFailedFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newCachedScriptedClient(cachedScriptedReply{})
		err := c.StreamPlayerDump(context.Background(), func(string, *Player) error { return nil })
		if !errors.Is(err, errCachedConnectionLost) {
			t.Errorf("err = %v, want the connection error", err)
		}
	})
}

func TestCachedClientCurrentSeason(t *testing.T) {
	c, _ := newCachedScriptedClient(cachedOkReply(`{"season":"2031"}`))
	if got := c.CurrentSeason(context.Background()); got != "2031" {
		t.Errorf("season = %q, want Sleeper's", got)
	}
	// The fake clock starts in January 2000, in the season that began in 1999.
	synctest.Test(t, func(t *testing.T) {
		for name, reply := range map[string]cachedScriptedReply{"no season": cachedOkReply(`{}`), "Sleeper is down": {}} {
			c, _ := newCachedScriptedClient(reply)
			if got := c.CurrentSeason(context.Background()); got != "1999" {
				t.Errorf("%s: season = %q, want 1999 from the date", name, got)
			}
		}
	})
}

func TestCachedClientNFLSeasonFromDate(t *testing.T) {
	for date, want := range map[string]string{
		"2026-12-31": "2026", "2027-01-01": "2026", "2027-02-28": "2026", "2027-03-01": "2027",
	} {
		day, err := time.Parse(time.DateOnly, date)
		if err != nil {
			t.Fatal(err)
		}
		if got := nflSeasonFromDate(day); got != want {
			t.Errorf("season on %s = %s, want %s", date, got, want)
		}
	}
}

func TestCachedClientCurrentWeekWithoutState(t *testing.T) {
	c, _ := newCachedScriptedClient(cachedOkReply(`[]`))
	if got := c.CurrentWeek(context.Background()); got != 0 {
		t.Errorf("week = %d, want 0 when the state cannot be read", got)
	}
}
