package query

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"ff-engine/internal/dbtest"
	"ff-engine/internal/sleeper"
)

func TestLastSunday(t *testing.T) {
	const layout = "Mon 2006-01-02 15:04 MST"
	for _, tt := range []struct{ name, now, want string }{
		{"Saturday", "2026-12-26T18:00:00-05:00", "Sun 2026-12-20 00:00 EST"},
		{"Monday", "2026-12-21T00:30:00-05:00", "Sun 2026-12-20 00:00 EST"},
		{"Sunday before the games", "2026-12-20T09:00:00-05:00", "Sun 2026-12-13 00:00 EST"},
		{"Sunday night, Monday in UTC", "2026-12-21T02:00:00Z", "Sun 2026-12-13 00:00 EST"},
		{"over the new year", "2027-01-01T12:00:00-05:00", "Sun 2026-12-27 00:00 EST"},
		{"the clocks went back on Sunday", "2026-11-03T12:00:00-05:00", "Sun 2026-11-01 00:00 EDT"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tt.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := lastSunday(now).Format(layout); got != tt.want {
				t.Errorf("lastSunday(%s) = %s, want %s", tt.now, got, tt.want)
			}
		})
	}
}

func TestNewsSince(t *testing.T) {
	now := time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)
	sunday, month := time.Date(2026, time.December, 20, 5, 0, 0, 0, time.UTC), now.AddDate(0, 0, -30)
	for _, tt := range []struct {
		name, state string
		days        int
		want        time.Time
		asksSleeper bool
	}{
		{"regular season", `{"week":16,"season_type":"regular"}`, 0, sunday, true},
		{"playoffs", `{"week":2,"season_type":"post"}`, 0, sunday, true},
		{"preseason", `{"week":0,"season_type":"pre"}`, 0, month, true},
		{"no games", `{"week":0,"season_type":"off"}`, 0, month, true},
		{"Sleeper fails", "", 0, month, true},
		{"days given", `{"week":16,"season_type":"regular"}`, 90, now.AddDate(0, 0, -90), false},
		{"negative days count as omitted", `{"week":16,"season_type":"regular"}`, -3, sunday, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked = true
				if tt.state == "" {
					w.WriteHeader(http.StatusNotFound)
				}
				_, _ = w.Write([]byte(tt.state))
			}))
			defer srv.Close()

			got := New(nil, nil, sleeper.New(srv.URL)).newsSince(t.Context(), now, tt.days)
			if !got.Equal(tt.want) {
				t.Errorf("news since %s, want %s", got.UTC(), tt.want.UTC())
			}
			if asked != tt.asksSleeper {
				t.Errorf("asked Sleeper: %t, want %t", asked, tt.asksSleeper)
			}
		})
	}
}

// A search must not hang on Sleeper, which it only asks for the default period.
func TestNewsSinceDoesNotWaitForSleeper(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)

	start := time.Now()
	New(nil, nil, sleeper.New(srv.URL)).newsSince(t.Context(), start, 0)
	if waited := time.Since(start); waited > 2*seasonCheckTimeout {
		t.Errorf("waited %s, want about %s", waited, seasonCheckTimeout)
	}
}

func TestIntegration_SearchNewsPeriod(t *testing.T) {
	pool := dbtest.Migrated(t)
	storeNews(t, pool, "today", "1 hour", true, 0.5, dbtest.Vector("1", "3"))
	storeNews(t, pool, "two weeks old", "14 days", true, 0.5, dbtest.Vector("1", "2"))
	storeNews(t, pool, "last summer", "150 days", true, 0.5, dbtest.Vector("1"))

	for _, tt := range []struct {
		name, seasonType string
		days             int
		want             []string
	}{
		{"during the season", "regular", 0, []string{"today"}},
		{"outside the season", "off", 0, []string{"two weeks old", "today"}},
		{"more days on request", "regular", 365, []string{"last summer", "two weeks old", "today"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSearchService(t, pool)
			s.sleeper = sleeper.New(newStubServer(t, `{"week":16,"season_type":"`+tt.seasonType+`"}`))
			rows, err := s.SearchNews(t.Context(), "q", 10, tt.days, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := values(rows, colTitle); !slices.Equal(got, tt.want) {
				t.Errorf("found %q, want %q", got, tt.want)
			}
		})
	}
}
