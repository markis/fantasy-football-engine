package sleeper

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// unavailable answers every request with a 503. It needs no network, so a test
// can run its retries in fake time.
type unavailable struct{}

func (unavailable) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Request: req}, nil
}

// TestCanceledContextEndsRetries guards shutdown time: the scheduler's Stop
// cancels a running sync and waits for it, so a canceled call has to fail at
// once instead of sleeping through the 3 s of backoff it has left.
func TestCanceledContextEndsRetries(t *testing.T) {
	cases := []struct {
		name        string
		cancelAfter time.Duration
	}{
		{"before the call", 0},
		{"during the first backoff", 500 * time.Millisecond},
		{"during the second backoff", 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New("http://sleeper.invalid")
				c.client = &http.Client{Transport: unavailable{}}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAfter == 0 {
					cancel()
				} else {
					time.AfterFunc(tc.cancelAfter, cancel)
				}

				start := time.Now()
				resp, err := c.doGet(ctx, "state/nfl")
				if err == nil {
					resp.Body.Close()
				}
				if !errors.Is(err, context.Canceled) {
					t.Errorf("error = %v, want context.Canceled", err)
				}
				if elapsed := time.Since(start); elapsed != tc.cancelAfter {
					t.Errorf("call returned after %v, want %v", elapsed, tc.cancelAfter)
				}
			})
		})
	}
}

// scripted answers with the given statuses in turn, repeating the last one, and
// records when each request came in.
type scripted struct {
	statuses []int
	header   http.Header
	start    time.Time
	at       []time.Duration
}

func (s *scripted) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.start.IsZero() {
		s.start = time.Now()
	}
	s.at = append(s.at, time.Since(s.start))
	code := s.statuses[min(len(s.at), len(s.statuses))-1]
	body := http.StatusText(code)
	if code == http.StatusOK {
		body = `{"week":3}`
	}
	return &http.Response{
		StatusCode: code, Header: s.header, Request: req,
		Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

func TestDoGetRetriesOnlyTransientFailures(t *testing.T) {
	const s = time.Second
	cases := []struct {
		name     string
		statuses []int
		header   http.Header
		wantAt   []time.Duration
		wantErr  string
		wantTook time.Duration
	}{
		{"unknown league", []int{404}, nil, []time.Duration{0}, "(404): Not Found", 0},
		{"bad request", []int{400}, nil, []time.Duration{0}, "(400): Bad Request", 0},
		{"short outage", []int{503, 200}, nil, []time.Duration{0, 1 * s}, "", 1 * s},
		{"rate limited", []int{429, 200}, http.Header{"Retry-After": {"4"}}, []time.Duration{0, 4 * s}, "", 4 * s},
		// Nothing follows the last attempt, so nothing is waited for either.
		{"long outage", []int{503}, nil, []time.Duration{0, 1 * s, 3 * s}, "(503): Service Unavailable", 3 * s},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &scripted{statuses: tc.statuses, header: tc.header}
				c := New("http://sleeper.invalid")
				c.client = &http.Client{Transport: transport}

				start := time.Now()
				resp, err := c.doGet(t.Context(), "league/1")
				if err == nil {
					resp.Body.Close()
				}
				if took := time.Since(start); took != tc.wantTook {
					t.Errorf("returned after %v, want %v", took, tc.wantTook)
				}
				switch {
				case tc.wantErr == "" && err != nil:
					t.Errorf("error = %v, want none", err)
				case tc.wantErr != "" && (!errors.Is(err, errSleeperHTTP) || !strings.Contains(err.Error(), tc.wantErr)):
					t.Errorf("error = %v, want an HTTP error with %q", err, tc.wantErr)
				}
				if !slices.Equal(transport.at, tc.wantAt) {
					t.Errorf("requests at %v, want %v", transport.at, tc.wantAt)
				}
			})
		})
	}
}

// A roster transaction that failed may still have reached Sleeper.
func TestGraphQLNeverRepeatsATransaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &scripted{statuses: []int{503}, header: http.Header{"Retry-After": {"1"}}}
		c := NewGraphQL("http://sleeper.invalid", "token")
		c.client = &http.Client{Transport: transport}
		resp, err := c.post(t.Context(), docCreateTransaction, nil)
		if err == nil {
			resp.Body.Close()
			t.Error("the 503 was not reported")
		}
		if len(transport.at) != 1 {
			t.Errorf("sent %d times, want once", len(transport.at))
		}
	})
}

func TestRateLimiterIsSharedByBothClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &scripted{statuses: []int{200}}
		limiter := NewRateLimiter(120) // one every 500 ms
		rest := New("http://sleeper.invalid")
		gql := NewGraphQL("http://sleeper.invalid", "")
		rest.client, gql.client = &http.Client{Transport: transport}, &http.Client{Transport: transport}
		rest.SetRateLimiter(limiter)
		gql.SetRateLimiter(limiter)

		for range 2 {
			resp, err := rest.doGet(t.Context(), "state/nfl")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp, err = gql.post(t.Context(), docMe, nil); err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		time.Sleep(time.Minute) // unused time is not saved up for a burst
		for range 2 {
			resp, err := rest.doGet(t.Context(), "state/nfl")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}

		const ms = time.Millisecond
		want := []time.Duration{0, 500 * ms, 1000 * ms, 1500 * ms, 61500 * ms, 62000 * ms}
		if !slices.Equal(transport.at, want) {
			t.Errorf("requests at %v, want %v", transport.at, want)
		}
	})
}

func TestRateLimiterEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := NewRateLimiter(1)
		if err := limiter.wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		if err := limiter.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want context.DeadlineExceeded", err)
		}
		if took := time.Since(start); took != time.Second {
			t.Errorf("returned after %v, want 1s", took)
		}
	})
}

func TestRateLimiterWithoutLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		for _, limiter := range []*RateLimiter{nil, NewRateLimiter(0), NewRateLimiter(-1)} {
			for range 3 {
				if err := limiter.wait(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("waited %v, want no wait", took)
		}
	})
}
