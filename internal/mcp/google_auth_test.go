package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/googleauth"
)

const googleChallenge = `Bearer resource_metadata="https://ff.example/.well-known/oauth-protected-resource/mcp", scope="openid email"`

var errNoAnswer = errors.New("no answer")

// fakeGoogle answers for every token with err, and keeps the tokens it was asked about.
type fakeGoogle struct {
	err   error
	asked []string
}

func (g *fakeGoogle) Verify(_ context.Context, token string) error {
	g.asked = append(g.asked, token)
	return g.err
}

func newGoogleServer(authToken string, google TokenVerifier) (*Server, *int) {
	s := New(nil, &Config{AuthToken: authToken, Google: google, PublicURL: "https://ff.example"})
	calls := new(int)
	addTool(s, &sdk.Tool{Name: "effect"}, func(context.Context, noArgs) (any, error) {
		*calls++
		return statusOK, nil
	})
	return s, calls
}

func TestGoogleTokens(t *testing.T) {
	for _, tt := range []struct {
		name, header string
		err          error
		want         int
		wantAsked    []string
	}{
		{"static token", "Bearer s3cret", googleauth.ErrInvalidToken, http.StatusOK, nil},
		{"Google token", "Bearer good", nil, http.StatusOK, []string{"good"}},
		{"no header", "", nil, http.StatusUnauthorized, nil},
		{"other scheme", "Basic x", nil, http.StatusUnauthorized, nil},
		{"empty token", "Bearer ", nil, http.StatusUnauthorized, nil},
		{"invalid token", "Bearer bad", googleauth.ErrInvalidToken, http.StatusUnauthorized, []string{"bad"}},
		{"other account", "Bearer other", googleauth.ErrForbidden, http.StatusForbidden, []string{"other"}},
		{"Google is down", "Bearer good", errNoAnswer, http.StatusServiceUnavailable, []string{"good"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			google := &fakeGoogle{err: tt.err}
			s, calls := newGoogleServer("s3cret", google)
			rec := postGuardCall(s, func(h http.Header) {
				h.Del("Authorization")
				if tt.header != "" {
					h.Set("Authorization", tt.header)
				}
			})
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if ran := *calls == 1; ran != (tt.want == http.StatusOK) {
				t.Errorf("the tool ran %d times", *calls)
			}
			if !reflect.DeepEqual(google.asked, tt.wantAsked) {
				t.Errorf("Google was asked about %q, want %q", google.asked, tt.wantAsked)
			}
			wantChallenge := ""
			if tt.want == http.StatusUnauthorized {
				wantChallenge = googleChallenge
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != wantChallenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, wantChallenge)
			}
		})
	}
}

// Without a static token, Google sign-in alone must still close the endpoint.
func TestGoogleWithoutStaticToken(t *testing.T) {
	s, calls := newGoogleServer("", &fakeGoogle{})
	if rec := postGuardCall(s, func(h http.Header) { h.Del("Authorization") }); rec.Code != http.StatusUnauthorized || *calls != 0 {
		t.Errorf("without a token: got %d after %d calls, want 401 without a call", rec.Code, *calls)
	}
	if rec := postGuardCall(s, func(h http.Header) { h.Set("Authorization", "Bearer good") }); rec.Code != http.StatusOK || *calls != 1 {
		t.Errorf("with a Google token: got %d after %d calls, want 200 after one", rec.Code, *calls)
	}
}

func TestGoogleTokenIsNotLogged(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(before)
	for _, err := range []error{googleauth.ErrForbidden, errNoAnswer} {
		s, _ := newGoogleServer("s3cret", &fakeGoogle{err: err})
		rec := postGuardCall(s, func(h http.Header) { h.Set("Authorization", "Bearer ya29.private") })
		if strings.Contains(logs.String()+rec.Body.String(), "ya29.private") {
			t.Errorf("%v: the token is in the log %q or the answer %q", err, logs.String(), rec.Body)
		}
	}
	if !strings.Contains(logs.String(), "no answer") {
		t.Errorf("the log does not tell why Google could not be asked: %q", logs.String())
	}
}

func TestDiscovery(t *testing.T) {
	s, _ := newGoogleServer("", &fakeGoogle{})
	rec := httptest.NewRecorder()
	s.Discovery().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", http.NoBody))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != contentTypeJSON {
		t.Errorf("got %d %q, want 200 and JSON", rec.Code, rec.Header().Get("Content-Type"))
	}
	var got, want any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{
		"resource": "https://ff.example/mcp",
		"authorization_servers": ["https://accounts.google.com"],
		"scopes_supported": ["openid", "email"],
		"bearer_methods_supported": ["header"]
	}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestNoDiscoveryWithoutGoogle(t *testing.T) {
	if New(nil, &Config{AuthToken: "s3cret"}).Discovery() != nil {
		t.Error("there is a discovery document without Google sign-in")
	}
}

func TestGoogleForbiddenAnswerStaysPlainWhileVerifierLogsReason(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"aud":"wrong-client","email":"secret.user@rkis.cc","email_verified":"true","exp":"4102444800"}`))
	}))
	t.Cleanup(google.Close)

	// Point a real googleauth.Verifier at the test server via a custom RoundTripper.
	client := google.Client()
	base := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.URL.Scheme, clone.URL.Host = "http", strings.TrimPrefix(google.URL, "http://")
		return base.RoundTrip(clone)
	})
	verifier := googleauth.New(googleauth.Config{ClientID: "want-client", AllowedDomain: "rkis.cc"}, client)
	s, _ := newGoogleServer("", verifier)

	for range 2 {
		rec := postGuardCall(s, func(h http.Header) { h.Set("Authorization", "Bearer ya29.private") })
		if rec.Code != http.StatusForbidden || rec.Body.String() != "forbidden\n" {
			t.Fatalf("got %d %q, want 403 forbidden", rec.Code, rec.Body.String())
		}
	}
	out := logs.String()
	if strings.Count(strings.TrimSpace(out), "\n") != 0 || !strings.Contains(out, "wrong OAuth client") {
		t.Errorf("want one log line naming the reason, got:\n%s", out)
	}
	for _, secret := range []string{"ya29.private", "secret.user"} {
		if strings.Contains(out, secret) {
			t.Errorf("log %q leaked %q", out, secret)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
