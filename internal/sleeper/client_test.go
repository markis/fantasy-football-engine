package sleeper

import (
	"context"
	"errors"
	"net/http"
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
// once instead of sleeping through the 6 s of backoff it has left.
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
