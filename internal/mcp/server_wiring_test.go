package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"ff-engine/internal/health"
)

var errStepUnknown = errors.New("unknown step")

func TestTriggerPipelineTool(t *testing.T) {
	s := New(":0", nil)
	if text, isError := callToolOverHTTP(t, s, "trigger_pipeline", `{"step":"sync.players"}`); !isError ||
		!strings.Contains(text, "not enabled") {
		t.Errorf("without a trigger: got %q (error: %v)", text, isError)
	}

	var steps []string
	s.SetTrigger(func(_ context.Context, step string) error {
		steps = append(steps, step)
		if step != "sync.players" {
			return errStepUnknown
		}
		return nil
	})
	text, isError := callToolOverHTTP(t, s, "trigger_pipeline", `{"step":"sync.players"}`)
	var result map[string]any
	if err := json.Unmarshal([]byte(text), &result); err != nil || isError {
		t.Fatalf("got %q (error: %v, %v)", text, isError, err)
	}
	if result["status"] != "ok" || result["step"] != "sync.players" {
		t.Errorf("got %v, want the step confirmed", result)
	}
	if text, isError := callToolOverHTTP(t, s, "trigger_pipeline", `{"step":"bogus"}`); !isError ||
		!strings.Contains(text, errStepUnknown.Error()) {
		t.Errorf("failed step: got %q (error: %v)", text, isError)
	}
	if strings.Join(steps, ",") != "sync.players,bogus" {
		t.Errorf("triggered %v", steps)
	}
}

// Liveness and readiness differ: a lost database takes the server out of
// rotation, but does not restart it.
func TestReadinessFollowsDatabase(t *testing.T) {
	s := newTestServer(t)
	probe := func() (int, map[string]any) {
		rec := httptest.NewRecorder()
		s.handleReady(rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("response not JSON: %q", rec.Body.String())
		}
		return rec.Code, body
	}

	s.SetHealthChecker(health.New(newRowlessPool(t, func(string) {})))
	code, body := probe()
	if code != http.StatusOK || body["status"] != "ok" || body["tools"] != float64(len(s.tools)) {
		t.Errorf("reachable database: got %d %v", code, body)
	}

	s.SetHealthChecker(health.New(nil))
	if code, body = probe(); code != http.StatusServiceUnavailable || body["status"] != "degraded" {
		t.Errorf("no database: got %d %v", code, body)
	}
}

func TestStartReportsAddressInUse(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := New(listener.Addr().String(), nil).Start(); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("got %v, want the address reported as in use", err)
	}
}
