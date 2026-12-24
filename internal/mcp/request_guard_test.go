package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/health"
)

var errGuardStepFailed = errors.New("step failed")

// newGuardServer returns a server that needs a token and records the pipeline
// steps it is asked to run.
func newGuardServer(t *testing.T) (*Server, *[]string) {
	t.Helper()
	s := New(":0", nil)
	s.SetAuthToken("s3cret")
	steps := &[]string{}
	s.SetTrigger(func(_ context.Context, step string) error {
		*steps = append(*steps, step)
		if step == "broken" {
			return errGuardStepFailed
		}
		return nil
	})
	return s, steps
}

// postGuardStep asks for a pipeline step with the headers of an accepted
// request, changed by edit.
func postGuardStep(s *Server, step string, edit func(h http.Header)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"trigger_pipeline","arguments":{"step":"`+step+`"}}}`))
	req.Header.Set("Content-Type", contentTypeJSON)
	req.Header.Set("Authorization", "Bearer s3cret")
	edit(req.Header)
	rec := httptest.NewRecorder()
	s.handleMCP(rec, req)
	return rec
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
			s, steps := newGuardServer(t)
			if rec := postGuardStep(s, "fetch", tt.edit); rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			if len(*steps) != 0 {
				t.Errorf("ran %v", *steps)
			}
		})
	}
}

func TestTriggerPipelineRunsStep(t *testing.T) {
	s, steps := newGuardServer(t)
	rec := postGuardStep(s, "sync.players", func(http.Header) {})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), isErrorKey) {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(*steps, []string{"sync.players"}) {
		t.Errorf("ran %v, want the requested step", *steps)
	}
}

func TestTriggerPipelineReportsFailure(t *testing.T) {
	s, _ := newGuardServer(t)
	var resp map[string]any
	if err := json.Unmarshal(postGuardStep(s, "broken", func(http.Header) {}).Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if text := toolErrorText(t, resp); !strings.Contains(text, errGuardStepFailed.Error()) {
		t.Errorf("got %q", text)
	}
}

func TestTriggerPipelineWithoutTrigger(t *testing.T) {
	resp := postMCP(t, New(":0", nil),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"trigger_pipeline","arguments":{"step":"fetch"}}}`)
	if text := toolErrorText(t, resp); !strings.Contains(text, "not enabled") {
		t.Errorf("got %q", text)
	}
}

// Probes send no token, so readiness must answer without one.
func TestReadyzReportsMissingDatabase(t *testing.T) {
	s, _ := newGuardServer(t)
	s.SetHealthChecker(health.New(nil)) // no pool: the database check fails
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
	New(":0", nil).handleHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}
