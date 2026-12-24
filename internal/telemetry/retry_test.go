package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedTransport gives the answers in turn, repeating the last one, and
// records when each request arrived and what was in it. It needs no network, so
// that tests can run in fake time.
type scriptedTransport struct {
	answers []func(*http.Request) (*http.Response, error)
	took    time.Duration // how long each answer takes
	start   time.Time
	at      []time.Duration
	bodies  []string
}

func (s *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.start.IsZero() {
		s.start = time.Now()
	}
	s.at = append(s.at, time.Since(s.start))
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		s.bodies = append(s.bodies, string(body))
	}
	select {
	case <-req.Context().Done():
	case <-time.After(s.took):
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	answer := s.answers[min(len(s.at), len(s.answers))-1]
	return answer(req)
}

func status(code int, header ...string) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{
			StatusCode: code, Header: http.Header{}, Request: req,
			Body: io.NopCloser(strings.NewReader(http.StatusText(code))),
		}
		for i := 0; i+1 < len(header); i += 2 {
			resp.Header.Set(header[i], header[i+1])
		}
		return resp, nil
	}
}

func failure(err error) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) { return nil, err }
}

func newRequest(ctx context.Context, t *testing.T, method, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, "http://upstream.invalid/x", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

//nolint:bodyclose // DoWithRetry closes the bodies of these answers, and the test the last one
func TestDoWithRetry(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: errRefused}
	date := func(d time.Duration) string {
		// synctest starts its clock at this moment.
		return time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Add(d).Format(http.TimeFormat)
	}
	type answers = []func(*http.Request) (*http.Response, error)
	const s = time.Second
	cases := []struct {
		name       string
		answers    answers
		took       time.Duration
		wantAt     []time.Duration // when each request is sent
		wantStatus int             // 0: an error
	}{
		{"success", answers{status(200)}, 0, []time.Duration{0}, 200},
		{"503 then success", answers{status(503), status(200)}, 0, []time.Duration{0, 1 * s}, 200},
		{"429 then success", answers{status(429), status(200)}, 0, []time.Duration{0, 1 * s}, 200},
		{"408 then success", answers{status(408), status(200)}, 0, []time.Duration{0, 1 * s}, 200},
		{"network error then success", answers{failure(refused), status(200)}, 0, []time.Duration{0, 1 * s}, 200},
		{"lasting 500", answers{status(500)}, 0, []time.Duration{0, 1 * s, 3 * s}, 500},
		{"lasting network error", answers{failure(refused)}, 0, []time.Duration{0, 1 * s, 3 * s}, 0},
		{"304", answers{status(304)}, 0, []time.Duration{0}, 304},
		{"400", answers{status(400)}, 0, []time.Duration{0}, 400},
		{"401", answers{status(401)}, 0, []time.Duration{0}, 401},
		{"404 with Retry-After", answers{status(404, "Retry-After", "1")}, 0, []time.Duration{0}, 404},
		{"501", answers{status(501)}, 0, []time.Duration{0}, 501},
		{
			"refused address",
			answers{failure(&net.OpError{Op: "dial", Err: fmt.Errorf("%w: 10.0.0.1", ErrBlockedAddress)})},
			0,
			[]time.Duration{0},
			0,
		},
		{"refused scheme", answers{failure(ErrDisallowedScheme)}, 0, []time.Duration{0}, 0},
		{"redirect to a refused URL", answers{status(302, "Location", "http://forbidden.invalid/")}, 0, []time.Duration{0}, 0},

		{"Retry-After in seconds", answers{status(429, "Retry-After", "7"), status(200)}, 0, []time.Duration{0, 7 * s}, 200},
		{"Retry-After as a date", answers{status(503, "Retry-After", date(5*s)), status(200)}, 0, []time.Duration{0, 5 * s}, 200},
		{"Retry-After 0 still backs off", answers{status(429, "Retry-After", "0"), status(200)}, 0, []time.Duration{0, 1 * s}, 200},
		{"Retry-After in the past", answers{status(429, "Retry-After", date(-5*s)), status(200)}, 0, []time.Duration{0, 1 * s}, 200},
		{"unreadable Retry-After", answers{status(429, "Retry-After", "soon"), status(200)}, 0, []time.Duration{0, 1 * s}, 200},
		{"Retry-After above the limit", answers{status(429, "Retry-After", "11"), status(200)}, 0, []time.Duration{0}, 429},
		{"huge Retry-After", answers{status(429, "Retry-After", "9223372036854775807"), status(200)}, 0, []time.Duration{0}, 429},

		// No attempt starts later than 15 s after the first one.
		{"slow failures", answers{status(504)}, 6 * s, []time.Duration{0, 7 * s}, 504},
		{"very slow failure", answers{status(504)}, 15 * s, []time.Duration{0}, 504},
		{"two long waits", answers{status(429, "Retry-After", "10")}, 0, []time.Duration{0, 10 * s}, 429},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &scriptedTransport{answers: tc.answers, took: tc.took}
				client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
					return fmt.Errorf("%w: %s", errRefusedRedirect, req.URL.Host)
				}}
				resp, err := DoWithRetry(client, newRequest(t.Context(), t, http.MethodPost, "payload"))
				if err == nil {
					defer resp.Body.Close()
				}
				switch {
				case tc.wantStatus == 0 && err == nil:
					t.Errorf("status = %d, want an error", resp.StatusCode)
				case tc.wantStatus != 0 && err != nil:
					t.Errorf("error = %v, want status %d", err, tc.wantStatus)
				case tc.wantStatus != 0 && resp.StatusCode != tc.wantStatus:
					t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
				case tc.wantStatus != 0:
					// The caller quotes the body of the last answer.
					if body, readErr := io.ReadAll(resp.Body); readErr != nil || string(body) != http.StatusText(tc.wantStatus) {
						t.Errorf("body = %q, %v", body, readErr)
					}
				}
				if fmt.Sprint(transport.at) != fmt.Sprint(tc.wantAt) {
					t.Errorf("requests at %v, want %v", transport.at, tc.wantAt)
				}
				for i, body := range transport.bodies {
					if body != "payload" {
						t.Errorf("request %d carried %q, want the whole payload", i+1, body)
					}
				}
			})
		})
	}
}

var (
	errRefused         = errors.New("connection refused")
	errRefusedRedirect = errors.New("refused redirect")
)

//nolint:bodyclose // the scripted answers have nothing to close
func TestDoWithRetry_EndsWithContext(t *testing.T) {
	for _, cancelAfter := range []time.Duration{0, 500 * time.Millisecond, 2 * time.Second} {
		t.Run(cancelAfter.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if cancelAfter == 0 {
					cancel()
				} else {
					time.AfterFunc(cancelAfter, cancel)
				}
				start := time.Now()
				resp, err := DoWithRetry(
					&http.Client{Transport: &scriptedTransport{answers: []func(*http.Request) (*http.Response, error){status(503)}}},
					newRequest(ctx, t, http.MethodGet, ""))
				if err == nil {
					resp.Body.Close()
				}
				if !errors.Is(err, context.Canceled) {
					t.Errorf("error = %v, want context.Canceled", err)
				}
				if elapsed := time.Since(start); elapsed != cancelAfter {
					t.Errorf("returned after %v, want %v", elapsed, cancelAfter)
				}
			})
		})
	}
}

// A request whose client timeout passed has used up the time for retries.
//
//nolint:bodyclose // the scripted answers have nothing to close
func TestDoWithRetry_DoesNotRepeatTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &scriptedTransport{answers: []func(*http.Request) (*http.Response, error){status(200)}, took: time.Hour}
		resp, err := DoWithRetry(&http.Client{Transport: transport, Timeout: 20 * time.Second}, newRequest(t.Context(), t, http.MethodGet, ""))
		if err == nil {
			resp.Body.Close()
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) || !urlErr.Timeout() {
			t.Errorf("error = %v, want a timeout", err)
		}
		if len(transport.at) != 1 {
			t.Errorf("%d requests, want 1", len(transport.at))
		}
	})
}

// stalledBody is the body of a server that sent only its headers.
type stalledBody struct{}

func (stalledBody) Read([]byte) (int, error) {
	time.Sleep(time.Hour)
	return 0, io.EOF
}

func (stalledBody) Close() error { return nil }

// A server that stalls after the headers of an error does not hold up the next
// attempt, which has to start within retryWindow.
//
//nolint:bodyclose // the scripted answers have nothing to close
func TestDoWithRetry_DoesNotWaitForStalledBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stalled := func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: stalledBody{}, Request: req}, nil
		}
		transport := &scriptedTransport{answers: []func(*http.Request) (*http.Response, error){stalled, status(200)}}
		resp, err := DoWithRetry(&http.Client{Transport: transport}, newRequest(t.Context(), t, http.MethodGet, ""))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if want := []time.Duration{0, time.Second}; !slices.Equal(transport.at, want) || resp.StatusCode != http.StatusOK {
			t.Errorf("status %d after requests at %v, want 200 and %v", resp.StatusCode, transport.at, want)
		}
	})
}

// A failed certificate check fails again on the next try.
func TestDoWithRetry_DoesNotRepeatBadCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp, err := DoWithRetry(&http.Client{}, req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("untrusted certificate was accepted")
	}
	if elapsed := time.Since(start); elapsed >= retryBaseDelay {
		t.Errorf("returned after %v, want no wait", elapsed)
	}
}
