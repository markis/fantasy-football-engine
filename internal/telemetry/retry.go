package telemetry

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	retryAttempts  = 3
	retryBaseDelay = time.Second // before the second attempt; doubles for each later one

	// maxRetryAfter is the longest Retry-After that is waited out. A server that
	// asks for more gets no retry at all, because an earlier one would only
	// break its limit again.
	maxRetryAfter = 10 * time.Second

	// retryWindow is how long after the first attempt another one may start. A
	// call therefore takes at most this long plus one client timeout, which
	// leaves MCP tools within the server's 120 s write timeout, and a request
	// that ran into its client timeout (20 s or more everywhere) is not repeated.
	retryWindow = 15 * time.Second
)

// DoWithRetry sends req and repeats it after a network error, a 408, a 429 or a
// 5xx, waiting as long as Retry-After asks. It returns the last response or
// error, so callers handle both as they do for client.Do. It ends at once with
// req's context. A context from WithPatience allows more and longer waits.
//
// Only use it for a request that may arrive twice: when an attempt fails, the
// server may still have acted on it.
func DoWithRetry(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	start := time.Now()
	patience := patienceOf(ctx)
	limits := patience.limits()
	failed := false
	defer func() {
		if failed {
			patience.spend(time.Since(start))
		}
	}()
	for attempt := 1; ; attempt++ {
		try, err := cloneRequest(req)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(try) //nolint:gosec // the caller chose the URL, and a client that checks addresses if needed
		transient := isTransient(resp, err)
		failed = failed || transient
		if attempt == limits.attempts || ctx.Err() != nil || !transient {
			return resp, err //nolint:wrapcheck // the same error as client.Do
		}
		delay := retryBaseDelay << (attempt - 1)
		reason := "network error"
		if err == nil {
			delay = max(delay, retryAfter(resp.Header.Get("Retry-After"), time.Now()))
			reason = resp.Status
			if reason == "" {
				reason = strconv.Itoa(resp.StatusCode)
			}
		}
		if delay > limits.retryAfter || time.Since(start)+delay >= limits.window {
			return resp, err //nolint:wrapcheck // the same error as client.Do
		}
		if err == nil {
			// Not drained first: the read would last as long as the client timeout
			// if the server stalls, and Close does it on its own, within limits.
			resp.Body.Close()
		}

		slog.Info("retrying request", "host", req.URL.Host, "reason", reason, "attempt", attempt, "delay", delay)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("retry canceled: %w", ctx.Err())
		case <-time.After(delay):
		}
	}
}

// cloneRequest returns a copy of req with its body from the start.
func cloneRequest(req *http.Request) (*http.Request, error) {
	try := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("rewind request body: %w", err)
		}
		try.Body = body
	}
	return try, nil
}

// isTransient reports whether the outcome of a request may be different on the
// next try.
func isTransient(resp *http.Response, err error) bool {
	if err == nil {
		code := resp.StatusCode
		return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests ||
			(code >= http.StatusInternalServerError && code != http.StatusNotImplemented)
	}
	// Client.Do returns a response with an error only when CheckRedirect refused
	// to follow it.
	if resp != nil {
		return false
	}
	if _, isCertErr := errors.AsType[*tls.CertificateVerificationError](err); isCertErr {
		return false
	}
	for _, permanent := range []error{ErrBlockedAddress, ErrDisallowedScheme, ErrMissingHost} {
		if errors.Is(err, permanent) {
			return false
		}
	}
	return true
}

// retryAfter returns how long a Retry-After header asks to wait: a number of
// seconds or a date. It is 0 without a usable one.
func retryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil {
		// Compare before multiplying, which could overflow.
		if seconds > uint64(math.MaxInt64/time.Second) {
			return math.MaxInt64
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(header); err == nil {
		return at.Sub(now)
	}
	return 0
}
