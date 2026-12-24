package telemetry

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

// patientRequest sends one request and returns its final status, or 0 for an error.
func patientRequest(ctx context.Context, t *testing.T, transport *scriptedTransport, timeout time.Duration) int {
	t.Helper()
	resp, err := DoWithRetry(&http.Client{Transport: transport, Timeout: timeout}, newRequest(ctx, t, http.MethodGet, ""))
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Error(err)
	}
	return resp.StatusCode
}

//nolint:bodyclose // the scripted answers have nothing to close
func TestDoWithRetry_Patient(t *testing.T) {
	type answers = []func(*http.Request) (*http.Response, error)
	const s = time.Second
	stall := func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	for _, tc := range []struct {
		name       string
		answers    answers
		wantAt     []time.Duration
		wantStatus int
	}{
		{"waits out a long Retry-After", answers{status(429, "Retry-After", "60"), status(200)}, []time.Duration{0, 60 * s}, 200},
		{"repeats a request that timed out", answers{stall, stall, status(200)}, []time.Duration{0, 31 * s, 63 * s}, 200},
		{"lasting 500", answers{status(500)}, []time.Duration{0, 1 * s, 3 * s, 7 * s, 15 * s, 31 * s}, 500},
		{"Retry-After above the cap", answers{status(429, "Retry-After", "301"), status(200)}, []time.Duration{0}, 429},
		{"huge Retry-After", answers{status(429, "Retry-After", "9223372036854775807"), status(200)}, []time.Duration{0}, 429},
		{"404", answers{status(404)}, []time.Duration{0}, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &scriptedTransport{answers: tc.answers}
				if got := patientRequest(WithPatience(t.Context()), t, transport, 30*s); got != tc.wantStatus {
					t.Errorf("status = %d, want %d", got, tc.wantStatus)
				}
				if fmt.Sprint(transport.at) != fmt.Sprint(tc.wantAt) {
					t.Errorf("requests at %v, want %v", transport.at, tc.wantAt)
				}
			})
		})
	}
}

// In an outage every request of a job fails. Were each to be repeated for
// minutes, the job would hit its time limit before it could report anything.
//
//nolint:bodyclose // the scripted answers have nothing to close
func TestDoWithRetry_PatienceEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithPatience(t.Context())
		start := time.Now()
		for range 5 {
			transport := &scriptedTransport{answers: []func(*http.Request) (*http.Response, error){status(429, "Retry-After", "240")}}
			if got := patientRequest(ctx, t, transport, 0); got != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", got)
			}
		}
		if waited := time.Since(start); waited < patienceBudget/2 || waited > patienceBudget {
			t.Errorf("waited %v in all, want most of %v and no more", waited, patienceBudget)
		}
		// Without patience, the short limits are back.
		transport := &scriptedTransport{answers: []func(*http.Request) (*http.Response, error){status(500)}}
		start = time.Now()
		_ = patientRequest(WithPatience(t.Context()), t, transport, 0)
		if waited := time.Since(start); waited != 31*time.Second {
			t.Errorf("a new job waited %v, want its own budget", waited)
		}
	})
}

// Successful requests are not waiting, however long the job takes.
//
//nolint:bodyclose // the scripted answers have nothing to close
func TestDoWithRetry_SuccessCostsNoPatience(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithPatience(t.Context())
		slow := &scriptedTransport{answers: []func(*http.Request) (*http.Response, error){status(200)}, took: patienceBudget}
		_ = patientRequest(ctx, t, slow, 0)
		blocked := &scriptedTransport{answers: []func(*http.Request) (*http.Response, error){status(429, "Retry-After", "60"), status(200)}}
		if got := patientRequest(ctx, t, blocked, 0); got != http.StatusOK {
			t.Errorf("status = %d, want 200 after the wait", got)
		}
	})
}
