// Package googleauth tells whether a Google access token belongs to a user who may use
// the engine.
package googleauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Issuer is the authorization server that issues the tokens.
const Issuer = "https://accounts.google.com"

const (
	tokenInfoURL = "https://oauth2.googleapis.com/tokeninfo" //nolint:gosec // an address, not a credential

	acceptedTTL  = 5 * time.Minute // a revoked token works for that long
	refusedTTL   = time.Minute
	checkTimeout = 5 * time.Second

	maxChecks      = 8 // requests to Google at the same time
	maxCached      = 1000
	maxTokenBytes  = 4096
	maxAnswerBytes = 64 << 10
)

var (
	// ErrInvalidToken is returned for a token that Google does not know or that expired.
	ErrInvalidToken = errors.New("invalid Google token")

	// ErrForbidden is returned for a valid token of another client or of an account
	// that is not allowed.
	ErrForbidden = errors.New("Google account or client not allowed") //nolint:staticcheck // a name

	errWrongClient     = fmt.Errorf("%w: wrong OAuth client", ErrForbidden)
	errMissingEmail    = fmt.Errorf("%w: token has no email", ErrForbidden)
	errUnverifiedEmail = fmt.Errorf("%w: email is not verified", ErrForbidden)
	errWrongDomain     = fmt.Errorf("%w: email domain is not allowed", ErrForbidden)

	errBusy   = errors.New("too many Google token checks at the same time")
	errStatus = errors.New("unexpected status of Google's token check")
)

type tokenKey [sha256.Size]byte

// verdict is what Verify returns for a token until it expires.
type verdict struct {
	err     error
	expires time.Time
}

// Config says which tokens are accepted.
type Config struct {
	ClientID      string // the OAuth client that the token was issued to
	AllowedDomain string // the domain of the user's verified address
}

// Verifier asks Google about access tokens and remembers the answers for a while.
type Verifier struct {
	cfg      Config
	client   *http.Client
	endpoint string
	now      func() time.Time

	checks singleflight.Group
	slots  chan struct{}

	mu    sync.Mutex
	cache map[tokenKey]verdict
}

// New returns a verifier that asks Google through client.
func New(cfg Config, client *http.Client) *Verifier {
	direct := *client
	// A redirect would hand the token to another host and trust its answer.
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Verifier{
		cfg:      cfg,
		client:   &direct,
		endpoint: tokenInfoURL,
		now:      time.Now,
		slots:    make(chan struct{}, maxChecks),
		cache:    make(map[tokenKey]verdict),
	}
}

// Verify returns nil if the token is accepted. Any error but ErrInvalidToken and
// ErrForbidden means that Google could not be asked. No error names the token.
func (v *Verifier) Verify(ctx context.Context, token string) error {
	if token == "" || len(token) > maxTokenBytes {
		return ErrInvalidToken
	}
	key := tokenKey(sha256.Sum256([]byte(token)))
	if known, ok := v.cached(key); ok {
		return known.err
	}
	// The check outlives its first caller, because others may wait for it too.
	shared := context.WithoutCancel(ctx)
	done := v.checks.DoChan(string(key[:]), func() (any, error) { return nil, v.check(shared, key, token) })
	select {
	case result := <-done:
		return result.Err
	case <-ctx.Done():
		return fmt.Errorf("wait for Google's token check: %w", ctx.Err())
	}
}

// check asks Google and remembers a definite answer.
func (v *Verifier) check(ctx context.Context, key tokenKey, token string) error {
	// Another check may have ended since the caller looked.
	if known, ok := v.cached(key); ok {
		return known.err
	}
	select {
	case v.slots <- struct{}{}:
		defer func() { <-v.slots }()
	default:
		return errBusy
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	expires, err := v.ask(ctx, token)
	now := v.now()
	switch {
	case err == nil:
		if limit := now.Add(acceptedTTL); expires.After(limit) {
			expires = limit
		}
	case errors.Is(err, ErrInvalidToken), errors.Is(err, ErrForbidden):
		expires = now.Add(refusedTTL)
	default:
		return err
	}
	v.remember(key, verdict{err: err, expires: expires}, now)
	return err
}

// ask returns when an accepted token expires. The token goes in the body, because URLs
// end up in traces.
func (v *Verifier) ask(ctx context.Context, token string) (time.Time, error) {
	form := url.Values{"access_token": {token}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.endpoint, strings.NewReader(form))
	if err != nil {
		return time.Time{}, fmt.Errorf("prepare Google's token check: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := v.client.Do(req)
	if err != nil {
		return time.Time{}, fmt.Errorf("ask Google about a token: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest:
		return time.Time{}, ErrInvalidToken
	default:
		return time.Time{}, fmt.Errorf("%w: %d", errStatus, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return time.Time{}, fmt.Errorf("read Google's token check: %w", err)
	}
	return v.judge(body)
}

// judge returns when the token that Google described in body expires, if it is accepted.
func (v *Verifier) judge(body []byte) (time.Time, error) {
	// Google sends numbers and booleans as strings. Accept both forms.
	var claims map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&claims); err != nil {
		return time.Time{}, fmt.Errorf("parse Google's token check: %w", err)
	}
	seconds, err := strconv.ParseInt(claimString(claims, "exp"), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("expiry in Google's token check: %w", err)
	}
	expires := time.Unix(seconds, 0)
	if !v.now().Before(expires) {
		return time.Time{}, ErrInvalidToken
	}
	if err := v.checkClaims(claims); err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

func (v *Verifier) checkClaims(claims map[string]any) error {
	if aud := claimString(claims, "aud"); aud != v.cfg.ClientID {
		slog.Warn("refused Google token", "err", errWrongClient, "client_id", aud)
		return errWrongClient
	}
	email := strings.TrimSpace(claimString(claims, "email"))
	if email == "" {
		slog.Warn("refused Google token", "err", errMissingEmail)
		return errMissingEmail
	}
	if claimString(claims, "email_verified") != "true" {
		slog.Warn("refused Google token", "err", errUnverifiedEmail)
		return errUnverifiedEmail
	}
	domain, ok := emailDomain(email)
	if !ok || !strings.EqualFold(domain, v.cfg.AllowedDomain) {
		slog.Warn("refused Google token", "err", errWrongDomain, "domain", domain)
		return errWrongDomain
	}
	return nil
}

func claimString(claims map[string]any, key string) string {
	if value, ok := claims[key]; ok && value != nil {
		return fmt.Sprint(value)
	}
	return ""
}

// emailDomain returns the domain of an address with one "@" and non-empty parts.
// Anything else returns an empty domain so a malformed value never leaks a local part.
func emailDomain(email string) (string, bool) {
	name, domain, ok := strings.Cut(email, "@")
	if !ok || name == "" || domain == "" || strings.Contains(domain, "@") {
		return "", false
	}
	return domain, true
}

func (v *Verifier) cached(key tokenKey) (verdict, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	known, ok := v.cache[key]
	return known, ok && v.now().Before(known.expires)
}

func (v *Verifier) remember(key tokenKey, answer verdict, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.cache) >= maxCached {
		maps.DeleteFunc(v.cache, func(_ tokenKey, known verdict) bool { return !now.Before(known.expires) })
	}
	// Anyone can fill the cache with refused tokens, so they go before the accepted ones.
	v.makeRoom(func(known verdict) bool { return known.err != nil })
	v.makeRoom(func(verdict) bool { return true })
	v.cache[key] = answer
}

// makeRoom forgets tokens that match until there is room for another one.
func (v *Verifier) makeRoom(match func(verdict) bool) {
	for old, known := range v.cache {
		if len(v.cache) < maxCached {
			return
		}
		if match(known) {
			delete(v.cache, old)
		}
	}
}
