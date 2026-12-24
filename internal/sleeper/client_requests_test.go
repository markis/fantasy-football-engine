package sleeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var (
	errStubConnReset = errors.New("connection reset by stub")
	errStopStream    = errors.New("stop streaming")
)

// restStub is an in-memory transport for the REST client. Tests that depend on
// time run it in a synctest bubble, where a real connection is not possible.
type restStub struct {
	respond func(attempt int) (*http.Response, error) // attempt counts from 1
	urls    []string
}

func (s *restStub) RoundTrip(req *http.Request) (*http.Response, error) {
	s.urls = append(s.urls, req.URL.String())
	return s.respond(len(s.urls))
}

func restResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func newRESTStubClient(respond func(attempt int) (*http.Response, error)) (*Client, *restStub) {
	stub := &restStub{respond: respond}
	c := New("https://sleeper.test/v1/")
	c.client = &http.Client{Transport: stub}
	return c, stub
}

// leagueCalls are the REST calls that build a path from their arguments, with
// the path each must request and a payload in the shape Sleeper sends.
var leagueCalls = []struct {
	name, path, payload string
	call                func(ctx context.Context, c *Client) (any, error)
}{
	{
		"GetUserLeagues", "user/7/leagues/nfl/2026", `[{"league_id":"777"}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetUserLeagues(ctx, "7", "2026") },
	},
	{
		"GetUserInfo", "user/7", `{"user_id":"777"}`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetUserInfo(ctx, "7") },
	},
	{
		"GetLeagueInfo", "league/42", `{"league_id":"777"}`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetLeagueInfo(ctx, "42") },
	},
	{
		"GetLeagueRosters", "league/42/rosters", `[{"roster_id":1,"owner_id":"777"}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetLeagueRosters(ctx, "42") },
	},
	{
		"GetLeagueUsers", "league/42/users", `[{"user_id":"777"}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetLeagueUsers(ctx, "42") },
	},
	{
		"GetLeagueMatchups", "league/42/matchups/3", `[{"roster_id":1,"starters":["777"]}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetLeagueMatchups(ctx, "42", 3) },
	},
	{
		"GetLeagueTransactions", "league/42/transactions/3", `[{"transaction_id":"777"}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetLeagueTransactions(ctx, "42", 3) },
	},
	{
		"GetLeagueDrafts", "league/42/drafts", `[{"draft_id":"777"}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetLeagueDrafts(ctx, "42") },
	},
	{
		"GetLeagueTradedPicks", "league/42/traded_picks", `[{"season":"777","round":1}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetLeagueTradedPicks(ctx, "42") },
	},
	{
		"GetTrendingPlayers", "players/nfl/trending/drop?lookback_hours=24&limit=5", `[{"player_id":"777","count":3}]`,
		func(ctx context.Context, c *Client) (any, error) { return c.GetTrendingPlayers(ctx, "drop", 24, 5) },
	},
}

func TestSleeperRESTCalls_RequestPathAndDecode(t *testing.T) {
	t.Parallel()
	for _, tt := range leagueCalls {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, stub := newRESTStubClient(func(int) (*http.Response, error) {
				return restResponse(http.StatusOK, tt.payload), nil
			})
			got, err := tt.call(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			if raw, err := json.Marshal(got); err != nil || !strings.Contains(string(raw), `777`) {
				t.Errorf("result %s (%v) lost the payload", raw, err)
			}
			if want := "https://sleeper.test/v1/" + tt.path; len(stub.urls) != 1 || stub.urls[0] != want {
				t.Errorf("requested %q, want only %q", stub.urls, want)
			}
		})
	}
}

func TestSleeperRESTCalls_ReportServerErrors(t *testing.T) {
	t.Parallel()
	for _, tt := range leagueCalls {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c, _ := newRESTStubClient(func(int) (*http.Response, error) {
					return restResponse(http.StatusNotFound, "no such thing"), nil
				})
				_, err := tt.call(t.Context(), c)
				if !errors.Is(err, errSleeperHTTP) || !strings.Contains(err.Error(), "(404): no such thing") {
					t.Errorf("error = %v, want the HTTP status and body", err)
				}
			})
		})
	}
}

func TestSleeperRetry_RecoversWithBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, stub := newRESTStubClient(func(attempt int) (*http.Response, error) {
			switch attempt {
			case 1:
				return nil, errStubConnReset
			case 2:
				return restResponse(http.StatusBadGateway, "down"), nil
			default:
				return restResponse(http.StatusOK, `{"league_id":"42"}`), nil
			}
		})
		start := time.Now()
		league, err := c.GetLeagueInfo(t.Context(), "42")
		if err != nil || string(league.LeagueID) != "42" {
			t.Fatalf("got league %q, error %v", league.LeagueID, err)
		}
		if len(stub.urls) != 3 {
			t.Errorf("made %d requests, want 3", len(stub.urls))
		}
		if waited := time.Since(start); waited != 3*time.Second {
			t.Errorf("waited %v between attempts, want 1s then 2s", waited)
		}
	})
}

func TestSleeperRetry_GivesUpAfterThreeAttempts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, stub := newRESTStubClient(func(int) (*http.Response, error) { return nil, errStubConnReset })
		_, err := c.GetLeagueInfo(t.Context(), "42")
		if !errors.Is(err, errStubConnReset) {
			t.Errorf("error = %v, want the transport error", err)
		}
		if len(stub.urls) != 3 {
			t.Errorf("made %d requests, want 3", len(stub.urls))
		}
	})
}

func TestSleeperCache_ServesCopiesUntilExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, stub := newRESTStubClient(func(attempt int) (*http.Response, error) {
			return restResponse(http.StatusOK, fmt.Sprintf(`[{"roster_id":%d,"players":["a"]}]`, attempt)), nil
		})
		fetch := func() Roster {
			t.Helper()
			rosters, err := c.GetLeagueRosters(t.Context(), "42")
			if err != nil || len(rosters) != 1 || len(rosters[0].Players) != 1 {
				t.Fatalf("got %+v, error %v", rosters, err)
			}
			return rosters[0]
		}

		fetch().Players[0] = "changed by the caller"
		time.Sleep(5*time.Minute - time.Second)
		cached := fetch()
		if cached.RosterID != 1 || len(stub.urls) != 1 {
			t.Errorf("roster %d after %d requests, want the cached roster 1", cached.RosterID, len(stub.urls))
		}
		if cached.Players[0] != "a" {
			t.Errorf("cached player = %q: callers share the cached value", cached.Players[0])
		}

		time.Sleep(2 * time.Second)
		if got := fetch(); got.RosterID != 2 {
			t.Errorf("roster %d after expiry, want a new request", got.RosterID)
		}
	})
}

func TestSleeperCache_DoesNotKeepFailures(t *testing.T) {
	t.Parallel()
	c, stub := newRESTStubClient(func(attempt int) (*http.Response, error) {
		if attempt == 1 {
			return restResponse(http.StatusOK, `{"league_id":`), nil
		}
		return restResponse(http.StatusOK, `{"league_id":"42"}`), nil
	})
	if _, err := c.GetLeagueInfo(t.Context(), "42"); err == nil {
		t.Fatal("cut-off JSON was accepted")
	}
	if league, err := c.GetLeagueInfo(t.Context(), "42"); err != nil || string(league.LeagueID) != "42" {
		t.Errorf("got league %q, error %v", league.LeagueID, err)
	}
	if len(stub.urls) != 2 {
		t.Errorf("made %d requests, want 2", len(stub.urls))
	}
}

func TestSleeperCache_StaysBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, stub := newRESTStubClient(func(int) (*http.Response, error) {
			return restResponse(http.StatusOK, `{"league_id":"1"}`), nil
		})
		fetch := func(id string) {
			t.Helper()
			if _, err := c.GetLeagueInfo(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}

		// Expired entries make room, and fresh ones survive that.
		for i := range cacheSweepThreshold - 1 {
			fetch(fmt.Sprintf("old%d", i))
		}
		time.Sleep(6 * time.Minute)
		fetch("fresh1")
		fetch("fresh2")
		if len(c.cache) != 2 {
			t.Errorf("cache has %d entries after the sweep, want the 2 fresh ones", len(c.cache))
		}
		before := len(stub.urls)
		fetch("fresh1")
		if len(stub.urls) != before {
			t.Error("the sweep dropped a fresh entry")
		}

		// Fresh entries alone cannot grow the cache without limit either.
		for i := range 2 * cacheSweepThreshold {
			fetch(fmt.Sprintf("hot%d", i))
			if len(c.cache) > cacheSweepThreshold {
				t.Fatalf("cache grew to %d entries", len(c.cache))
			}
		}
	})
}

func TestStreamPlayerDump_VisitsPlayersInOrder(t *testing.T) {
	t.Parallel()
	c, _ := newRESTStubClient(func(int) (*http.Response, error) {
		return restResponse(http.StatusOK, `{"4046":{"first_name":"Patrick"},"KC":{"first_name":"Kansas City"}}`), nil
	})
	var got []string
	err := c.StreamPlayerDump(t.Context(), func(pid string, p *Player) error {
		got = append(got, fmt.Sprintf("%s=%s", pid, *p.FirstName))
		return nil
	})
	if want := "4046=Patrick,KC=Kansas City"; err != nil || strings.Join(got, ",") != want {
		t.Errorf("streamed %q (%v), want %q", got, err, want)
	}
	if len(c.cache) != 0 {
		t.Error("the player dump was cached")
	}
}

func TestStreamPlayerDump_StopsOnCallbackError(t *testing.T) {
	t.Parallel()
	c, _ := newRESTStubClient(func(int) (*http.Response, error) {
		return restResponse(http.StatusOK, `{"1":{},"2":{},"3":{}}`), nil
	})
	calls := 0
	err := c.StreamPlayerDump(t.Context(), func(pid string, _ *Player) error {
		calls++
		if pid == "2" {
			return errStopStream
		}
		return nil
	})
	if !errors.Is(err, errStopStream) || calls != 2 {
		t.Errorf("error %v after %d calls, want the callback's error after 2", err, calls)
	}
}

func TestStreamPlayerDump_RejectsBadResponses(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body, want string }{
		{"empty", "", "decode player dump"},
		{"list", `[{"first_name":"A"}]`, errPlayerDumpShape.Error()},
		{"null", `null`, errPlayerDumpShape.Error()},
		{"bad key", `{1:{}}`, "decode player dump"},
		{"bad player", `{"1":[]}`, "decode player 1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newRESTStubClient(func(int) (*http.Response, error) {
				return restResponse(http.StatusOK, tt.body), nil
			})
			err := c.StreamPlayerDump(t.Context(), func(string, *Player) error {
				t.Error("callback ran")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

// A dump cut off at any point, also between two players, is an error: the
// player sync would otherwise report a partial table as complete.
func TestStreamPlayerDump_RejectsEveryTruncation(t *testing.T) {
	t.Parallel()
	const whole = `{"1":{"first_name":"A"},"2":{"first_name":"B"}}`
	for size := range len(whole) {
		c, _ := newRESTStubClient(func(int) (*http.Response, error) {
			return restResponse(http.StatusOK, whole[:size]), nil
		})
		if err := c.StreamPlayerDump(t.Context(), func(string, *Player) error { return nil }); err == nil {
			t.Errorf("%s: no error", whole[:size])
		}
	}
}

func TestStreamPlayerDump_ReportsServerError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, _ := newRESTStubClient(func(int) (*http.Response, error) {
			return restResponse(http.StatusServiceUnavailable, "maintenance"), nil
		})
		err := c.StreamPlayerDump(t.Context(), func(string, *Player) error { return nil })
		if !errors.Is(err, errSleeperHTTP) {
			t.Errorf("error = %v, want errSleeperHTTP", err)
		}
	})
}

func TestNFLSeasonFromDate_RollsOverInMarch(t *testing.T) {
	t.Parallel()
	for date, want := range map[string]string{
		"2026-01-15": "2025", "2026-02-28": "2025", "2026-03-01": "2026", "2026-09-10": "2026", "2026-12-31": "2026",
	} {
		day, err := time.Parse(time.DateOnly, date)
		if err != nil {
			t.Fatal(err)
		}
		if got := nflSeasonFromDate(day); got != want {
			t.Errorf("nflSeasonFromDate(%s) = %s, want %s", date, got, want)
		}
	}
}

func TestCurrentSeasonAndWeek_FallBackWithoutState(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body string
		status     int
		wantSeason string
		wantWeek   int
	}{
		{"known", `{"season":"2031","season_type":"regular","week":0}`, http.StatusOK, "2031", 0},
		// The bubble's clock starts around New Year 2000, in the 1999 season.
		{"season missing", `{"season_type":"off","week":4}`, http.StatusOK, "1999", 18},
		{"unavailable", "down", http.StatusBadGateway, "1999", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c, _ := newRESTStubClient(func(int) (*http.Response, error) {
					return restResponse(tt.status, tt.body), nil
				})
				if got := c.CurrentSeason(t.Context()); got != tt.wantSeason {
					t.Errorf("CurrentSeason() = %q, want %q", got, tt.wantSeason)
				}
				if got := c.CurrentWeek(t.Context()); got != tt.wantWeek {
					t.Errorf("CurrentWeek() = %d, want %d", got, tt.wantWeek)
				}
			})
		})
	}
}
