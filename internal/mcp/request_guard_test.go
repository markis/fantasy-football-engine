package mcp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const callEffect = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"effect"}}`

// newGuardServer returns a server that needs a token and counts the calls of its
// tool "effect".
func newGuardServer(t *testing.T) (*Server, *int) {
	t.Helper()
	s := New(nil, &Config{AuthToken: "s3cret"})
	calls := new(int)
	addTool(s, &sdk.Tool{Name: "effect"}, func(context.Context, noArgs) (any, error) {
		*calls++
		return statusOK, nil
	})
	return s, calls
}

// postGuardCall calls "effect" with the headers of an accepted request, changed
// by edit.
func postGuardCall(s *Server, edit func(h http.Header)) *httptest.ResponseRecorder {
	return postGuard(s, callEffect, edit)
}

// postGuardBody sends body with the headers of an accepted request.
func postGuardBody(s *Server, body string) *httptest.ResponseRecorder {
	return postGuard(s, body, func(http.Header) {})
}

func postGuard(s *Server, body string, edit func(h http.Header)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", contentTypeJSON)
	req.Header.Set("Authorization", "Bearer s3cret")
	edit(req.Header)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestAcceptedRequestRunsTool(t *testing.T) {
	s, calls := newGuardServer(t)
	if rec := postGuardCall(s, func(http.Header) {}); rec.Code != http.StatusOK || *calls != 1 {
		t.Errorf("got %d %s after %d calls", rec.Code, rec.Body, *calls)
	}
}

// The point of the request checks is that a refused request has no effect, not
// just an error status.
func TestRefusedRequestsRunNoTool(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(h http.Header)
		want int
	}{
		{"foreign origin with a valid token", func(h http.Header) { h.Set("Origin", "https://evil.example") }, http.StatusForbidden},
		{"unparsable origin", func(h http.Header) { h.Set("Origin", "http://[::1") }, http.StatusForbidden},
		{"no token", func(h http.Header) { h.Del("Authorization") }, http.StatusUnauthorized},
		{"wrong token from a loopback page", func(h http.Header) {
			h.Set("Origin", "http://localhost:3000")
			h.Set("Authorization", "Bearer guess")
		}, http.StatusUnauthorized},
		{"form post", func(h http.Header) { h.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, calls := newGuardServer(t)
			if rec := postGuardCall(s, tt.edit); rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if *calls != 0 {
				t.Errorf("the tool ran %d times", *calls)
			}
		})
	}
}

// A request that is wrong in several ways is refused for the first of them. Nobody
// without a token learns more, nor makes the server read a body.
func TestRefusalsComeInOrder(t *testing.T) {
	s, calls := newGuardServer(t)
	method, header, body := http.MethodPut, http.Header{}, strings.Repeat(" ", maxRequestBodyBytes+1)
	header.Set("Origin", "https://evil.example")
	for _, step := range []struct {
		want int
		fix  func()
	}{
		{http.StatusMethodNotAllowed, func() { method = http.MethodPost }},
		{http.StatusForbidden, func() { header.Del("Origin") }},
		{http.StatusUnauthorized, func() { header.Set("Authorization", "Bearer s3cret") }},
		{http.StatusUnsupportedMediaType, func() { header.Set("Content-Type", contentTypeJSON) }},
		{http.StatusRequestEntityTooLarge, func() { body = "[" + callEffect + "]" }},
		{http.StatusBadRequest, func() { body = callEffect }},
		{http.StatusOK, func() {}},
	} {
		req := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
		req.Header = header.Clone()
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != step.want {
			t.Errorf("got %d %s, want %d", rec.Code, rec.Body, step.want)
		}
		step.fix()
	}
	if *calls != 1 {
		t.Errorf("the tool ran %d times, want only for the last request", *calls)
	}
}

// What arrived of a body can be a message of its own.
func TestBodyThatBreaksOffRunsNoTool(t *testing.T) {
	s, calls := newGuardServer(t)
	req := httptest.NewRequest(http.MethodPost, "/mcp", io.MultiReader(strings.NewReader(callEffect), iotest.ErrReader(io.ErrUnexpectedEOF)))
	req.Header.Set("Content-Type", contentTypeJSON)
	req.Header.Set("Authorization", "Bearer s3cret")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || *calls != 0 {
		t.Errorf("got %d %s after %d calls, want 400 without a call", rec.Code, rec.Body, *calls)
	}
}
