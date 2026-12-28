package googleauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// fakeGoogle answers every request with status and body, and counts them. While hold is
// not nil, answers wait until it is closed.
type fakeGoogle struct {
	status   int
	body     string
	hold     chan struct{}
	requests atomic.Int64
}

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	g.requests.Add(1)
	if g.hold != nil {
		<-g.hold
	}
	w.WriteHeader(g.status)
	_, _ = w.Write([]byte(g.body))
}

func (g *fakeGoogle) waitForRequests(t *testing.T, want int64) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); g.requests.Load() < want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("Google got %d requests, want %d", g.requests.Load(), want)
		}
	}
}

// claims returns an answer of Google for a token that expires after ttl.
func claims(ttl time.Duration, aud, email, verified string) string {
	return fmt.Sprintf(`{"aud":%q,"email":%q,"email_verified":%s,"exp":"%d"}`, aud, email, verified, time.Now().Add(ttl).Unix())
}

func good() string { return claims(time.Hour, "client", "a@rkis.cc", `"true"`) }

func newVerifier(t *testing.T, google http.Handler) *Verifier {
	t.Helper()
	web := httptest.NewServer(google)
	t.Cleanup(web.Close)
	v := New(Config{ClientID: "client", AllowedDomain: "rkis.cc"}, web.Client())
	v.endpoint = web.URL
	return v
}

// errOther stands for any error that says Google could not be asked.
var errOther = errors.New("neither sentinel")

func checkErr(t *testing.T, got, want error) {
	t.Helper()
	switch {
	case want == nil && got != nil:
		t.Errorf("got %v, want the token accepted", got)
	case errors.Is(want, errOther):
		if got == nil || errors.Is(got, ErrInvalidToken) || errors.Is(got, ErrForbidden) {
			t.Errorf("got %v, want an error that blames Google", got)
		}
	case !errors.Is(got, want):
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestVerify(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"accepted", 200, good(), nil},
		{"verified as a boolean", 200, claims(time.Hour, "client", "a@rkis.cc", "true"), nil},
		{"exp as a number", 200, fmt.Sprintf(`{"aud":"client","email":"a@rkis.cc","email_verified":"true","exp":%d}`, exp), nil},
		{"upper case", 200, claims(time.Hour, "client", "A@RKIS.CC", `"true"`), nil},
		{"other client", 200, claims(time.Hour, "other", "a@rkis.cc", `"true"`), ErrForbidden},
		{"no client", 200, fmt.Sprintf(`{"email":"a@rkis.cc","email_verified":"true","exp":"%d"}`, exp), ErrForbidden},
		{"unverified", 200, claims(time.Hour, "client", "a@rkis.cc", `"false"`), ErrForbidden},
		{"not known to be verified", 200, fmt.Sprintf(`{"aud":"client","email":"a@rkis.cc","exp":"%d"}`, exp), ErrForbidden},
		{"no email", 200, fmt.Sprintf(`{"aud":"client","email_verified":"true","exp":"%d"}`, exp), ErrForbidden},
		{"lookalike domain", 200, claims(time.Hour, "client", "a@evil-rkis.cc", `"true"`), ErrForbidden},
		{"subdomain", 200, claims(time.Hour, "client", "a@sub.rkis.cc", `"true"`), ErrForbidden},
		{"domain in the middle", 200, claims(time.Hour, "client", "a@rkis.cc@evil.example", `"true"`), ErrForbidden},
		{"two at signs", 200, claims(time.Hour, "client", "a@evil.example@rkis.cc", `"true"`), ErrForbidden},
		{"expired", 200, claims(-time.Minute, "client", "a@rkis.cc", `"true"`), ErrInvalidToken},
		{"refused by Google", 400, `{"error":"invalid_token"}`, ErrInvalidToken},
		{"throttled", 429, `{}`, errOther},
		{"Google fails", 500, `{}`, errOther},
		{"not JSON", 200, `<html>`, errOther},
		{"no expiry", 200, `{"aud":"client","email":"a@rkis.cc","email_verified":"true"}`, errOther},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := newVerifier(t, &fakeGoogle{status: tt.status, body: tt.body}).Verify(t.Context(), "s3cret-token")
			checkErr(t, err, tt.want)
			if err != nil && strings.Contains(err.Error(), "s3cret-token") {
				t.Errorf("the error names the token: %v", err)
			}
		})
	}
}

func TestErrorWithoutConnectionDoesNotNameTheToken(t *testing.T) {
	web := httptest.NewServer(http.NotFoundHandler())
	v := New(Config{ClientID: "client", AllowedDomain: "rkis.cc"}, web.Client())
	v.endpoint = web.URL
	web.Close()
	err := v.Verify(t.Context(), "s3cret-token")
	checkErr(t, err, errOther)
	if err != nil && strings.Contains(err.Error(), "s3cret-token") {
		t.Errorf("the error names the token: %v", err)
	}
}

// URLs end up in traces.
func TestVerifySendsTheTokenInTheBody(t *testing.T) {
	v := newVerifier(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.PostFormValue("access_token") != "tok" {
			t.Errorf("got %s with query %q and token %q", r.Method, r.URL.RawQuery, r.PostFormValue("access_token"))
		}
		_, _ = w.Write([]byte(good()))
	}))
	checkErr(t, v.Verify(t.Context(), "tok"), nil)
}

func TestVerifySkipsGoogleForImpossibleTokens(t *testing.T) {
	google := &fakeGoogle{status: 200, body: good()}
	v := newVerifier(t, google)
	for _, token := range []string{"", strings.Repeat("x", maxTokenBytes+1)} {
		checkErr(t, v.Verify(t.Context(), token), ErrInvalidToken)
	}
	if got := google.requests.Load(); got != 0 {
		t.Errorf("Google got %d requests, want none", got)
	}
}

func TestVerifyCaches(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   error
		ttl    time.Duration // 0: not cached
	}{
		{"accepted", 200, good(), nil, 5 * time.Minute},
		{"refused", 400, `{}`, ErrInvalidToken, time.Minute},
		{"forbidden", 200, claims(time.Hour, "other", "a@rkis.cc", `"true"`), ErrForbidden, time.Minute},
		{"failure", 500, `{}`, errOther, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			google := &fakeGoogle{status: tt.status, body: tt.body}
			v := newVerifier(t, google)
			start := time.Now()
			now := start
			v.now = func() time.Time { return now }
			ask := func(at time.Duration, wantRequests int64) {
				t.Helper()
				now = start.Add(at)
				checkErr(t, v.Verify(t.Context(), "tok"), tt.want)
				if got := google.requests.Load(); got != wantRequests {
					t.Errorf("after %v: %d requests, want %d", at, got, wantRequests)
				}
			}
			ask(0, 1)
			if tt.ttl == 0 {
				ask(0, 2)
				return
			}
			ask(tt.ttl-time.Second, 1)
			ask(tt.ttl, 2)
		})
	}
}

func TestCacheForgetsATokenWhenItExpires(t *testing.T) {
	google := &fakeGoogle{status: 200, body: claims(time.Minute, "client", "a@rkis.cc", `"true"`)}
	v := newVerifier(t, google)
	now := time.Now()
	v.now = func() time.Time { return now }
	checkErr(t, v.Verify(t.Context(), "tok"), nil)
	now = now.Add(time.Minute)
	checkErr(t, v.Verify(t.Context(), "tok"), ErrInvalidToken)
	if got := google.requests.Load(); got != 2 {
		t.Errorf("Google got %d requests, want 2", got)
	}
}

func TestVerifyBoundsTheCache(t *testing.T) {
	v := newVerifier(t, &fakeGoogle{status: 400, body: `{}`})
	for i := range maxCached + 1 {
		checkErr(t, v.Verify(t.Context(), fmt.Sprint("token", i)), ErrInvalidToken)
	}
	if got := len(v.cache); got == 0 || got > maxCached {
		t.Errorf("the cache has %d entries, want 1 to %d", got, maxCached)
	}
}

func TestParallelCallsShareOneCheck(t *testing.T) {
	google := &fakeGoogle{status: 200, body: good(), hold: make(chan struct{})}
	v := newVerifier(t, google)
	var calls sync.WaitGroup
	for range 20 {
		calls.Go(func() { checkErr(t, v.Verify(t.Context(), "tok"), nil) })
	}
	google.waitForRequests(t, 1)
	close(google.hold)
	calls.Wait()
	if got := google.requests.Load(); got != 1 {
		t.Errorf("Google got %d requests, want 1", got)
	}
}

func TestDisconnectDoesNotSpoilTheCheck(t *testing.T) {
	google := &fakeGoogle{status: 200, body: good(), hold: make(chan struct{})}
	v := newVerifier(t, google)
	ctx, disconnect := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { first <- v.Verify(ctx, "tok") }()
	google.waitForRequests(t, 1)
	disconnect()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the disconnected caller got %v, want context.Canceled", err)
	}
	second := make(chan error, 1)
	go func() { second <- v.Verify(t.Context(), "tok") }()
	close(google.hold)
	checkErr(t, <-second, nil)
	if got := google.requests.Load(); got != 1 {
		t.Errorf("Google got %d requests, want 1", got)
	}
}

// Random tokens must not make the engine flood Google.
func TestTooManyChecksAreRefused(t *testing.T) {
	google := &fakeGoogle{status: 200, body: good(), hold: make(chan struct{})}
	v := newVerifier(t, google)
	var calls sync.WaitGroup
	for i := range maxChecks {
		calls.Go(func() { checkErr(t, v.Verify(t.Context(), fmt.Sprint("token", i)), nil) })
	}
	google.waitForRequests(t, maxChecks)
	checkErr(t, v.Verify(t.Context(), "one more"), errOther)
	close(google.hold)
	calls.Wait()
	if got := google.requests.Load(); got != maxChecks {
		t.Errorf("Google got %d requests, want %d", got, maxChecks)
	}
	checkErr(t, v.Verify(t.Context(), "one more"), nil)
}

// Anyone can send made-up tokens. They must not push out the users who signed in.
func TestAcceptedTokensOutliveAFloodOfRefusedOnes(t *testing.T) {
	google := &fakeGoogle{status: 200, body: good()}
	v := newVerifier(t, google)
	checkErr(t, v.Verify(t.Context(), "tok"), nil)
	now := time.Now()
	for i := range 10 * maxCached {
		key := tokenKey(sha256.Sum256([]byte(fmt.Sprint("junk", i))))
		v.remember(key, verdict{err: ErrInvalidToken, expires: now.Add(refusedTTL)}, now)
	}
	checkErr(t, v.Verify(t.Context(), "tok"), nil)
	if got := google.requests.Load(); got != 1 {
		t.Errorf("Google got %d requests, want 1: the accepted token was forgotten", got)
	}
	if got := len(v.cache); got > maxCached {
		t.Errorf("the cache has %d entries, want at most %d", got, maxCached)
	}
}

// A redirect would hand the token to another host and trust its answer.
func TestRedirectsAreNotFollowed(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		other := &fakeGoogle{status: 200, body: good()}
		web := httptest.NewServer(other)
		t.Cleanup(web.Close)
		v := newVerifier(t, http.RedirectHandler(web.URL, status))
		checkErr(t, v.Verify(t.Context(), "tok"), errOther)
		if got := other.requests.Load(); got != 0 {
			t.Errorf("%d: the other host got %d requests, want none", status, got)
		}
	}
}

type silentTransport struct{}

func (silentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestSlowGoogleIsGivenUpOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := New(Config{ClientID: "client", AllowedDomain: "rkis.cc"}, &http.Client{Transport: silentTransport{}})
		start := time.Now()
		checkErr(t, v.Verify(t.Context(), "tok"), errOther)
		if got := time.Since(start); got != 5*time.Second {
			t.Errorf("gave up after %v, want 5s", got)
		}
	})
}

func TestTokensGoToGoogle(t *testing.T) {
	if got := New(Config{}, http.DefaultClient).endpoint; got != "https://oauth2.googleapis.com/tokeninfo" {
		t.Errorf("tokens go to %s", got)
	}
}

func TestForbiddenReasonsAreLoggedOnceWithoutLeakingSecrets(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	for _, tt := range []struct {
		name    string
		body    string
		wantErr error
		wantLog []string
	}{
		{
			name:    "wrong client",
			body:    claims(time.Hour, "other-client", "secret.user@rkis.cc", `"true"`),
			wantErr: errWrongClient,
			wantLog: []string{"wrong OAuth client", "client_id=other-client"},
		},
		{
			name:    "no email scope",
			body:    fmt.Sprintf(`{"aud":"client","exp":"%d"}`, exp),
			wantErr: errMissingEmail,
			wantLog: []string{"token has no email"},
		},
		{
			name:    "unverified email",
			body:    claims(time.Hour, "client", "secret.user@rkis.cc", `"false"`),
			wantErr: errUnverifiedEmail,
			wantLog: []string{"email is not verified"},
		},
		{
			name:    "wrong domain",
			body:    claims(time.Hour, "client", "secret.user@other.example", `"true"`),
			wantErr: errWrongDomain,
			wantLog: []string{"email domain is not allowed", "domain=other.example"},
		},
		{
			name:    "malformed multi-at email",
			body:    claims(time.Hour, "client", "secret.user@rkis.cc@other.example", `"true"`),
			wantErr: errWrongDomain,
			wantLog: []string{"email domain is not allowed", `domain=""`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			v := newVerifier(t, &fakeGoogle{status: 200, body: tt.body})
			now := time.Now()
			v.now = func() time.Time { return now }

			for range 3 {
				err := v.Verify(t.Context(), "ya29.s3cret-token")
				if !errors.Is(err, ErrForbidden) || !errors.Is(err, tt.wantErr) {
					t.Fatalf("got %v, want %v (wrapping ErrForbidden)", err, tt.wantErr)
				}
			}

			out := logs.String()
			if lines := strings.Count(strings.TrimSpace(out), "\n") + 1; strings.TrimSpace(out) == "" || lines != 1 {
				t.Errorf("got %d log lines, want 1 while cached:\n%s", lines, out)
			}
			for _, part := range tt.wantLog {
				if !strings.Contains(out, part) {
					t.Errorf("log %q lacks %q", out, part)
				}
			}
			for _, secret := range []string{"ya29.s3cret-token", "secret.user"} {
				if strings.Contains(out, secret) {
					t.Errorf("log %q leaked %q", out, secret)
				}
			}
		})
	}
}
