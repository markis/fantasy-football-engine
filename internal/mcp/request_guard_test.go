package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ff-engine/internal/health"
)

// newGuardServer returns a server that needs a token and counts the calls of its
// tool "effect".
func newGuardServer(t *testing.T) (*Server, *int) {
	t.Helper()
	s := New(":0", nil, &Config{AuthToken: "s3cret", HealthChecker: health.New(nil)}) // no pool: the database check fails
	calls := new(int)
	s.registerTool(Tool{
		Name:        "effect",
		InputSchema: map[string]any{schemaType: schemaTypeObject},
		Handler: func(context.Context, map[string]any) (any, error) {
			*calls++
			return statusOK, nil
		},
	})
	return s, calls
}

// postGuardCall calls "effect" with the headers of an accepted request, changed
// by edit.
func postGuardCall(s *Server, edit func(h http.Header)) *httptest.ResponseRecorder {
	return postGuard(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"effect"}}`, edit)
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
	s.handleMCP(rec, req)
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

// Probes send no token, so readiness must answer without one.
func TestReadyzReportsMissingDatabase(t *testing.T) {
	s, _ := newGuardServer(t)
	rec := httptest.NewRecorder()
	s.handleReady(rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	if rec.Code != http.StatusServiceUnavailable || body["status"] != "degraded" {
		t.Errorf("got %d %v", rec.Code, body)
	}
	if tools, ok := body[toolsKey].(float64); !ok || int(tools) != len(s.tools) {
		t.Errorf("tools = %v, want %d", body[toolsKey], len(s.tools))
	}
}

func TestLivenessUnknownPath(t *testing.T) {
	rec := httptest.NewRecorder()
	New(":0", nil, &Config{}).handleHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}
