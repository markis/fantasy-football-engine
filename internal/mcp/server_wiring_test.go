package mcp

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"ff-engine/internal/health"
)

// Liveness and readiness differ: a lost database takes the server out of
// rotation, but does not restart it.
func TestReadinessFollowsDatabase(t *testing.T) {
	probe := func(s *Server) (int, map[string]any) {
		rec := httptest.NewRecorder()
		s.handleReady(rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("response not JSON: %q", rec.Body.String())
		}
		return rec.Code, body
	}

	s := New(":0", nil, &Config{HealthChecker: health.New(newRowlessPool(t, func(string) {}))})
	code, body := probe(s)
	if code != http.StatusOK || body["status"] != "ok" || body["tools"] != float64(len(s.tools)) {
		t.Errorf("reachable database: got %d %v", code, body)
	}

	s = New(":0", nil, &Config{HealthChecker: health.New(nil)})
	if code, body = probe(s); code != http.StatusServiceUnavailable || body["status"] != "degraded" {
		t.Errorf("no database: got %d %v", code, body)
	}
}

func TestStartReportsAddressInUse(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := New(listener.Addr().String(), nil, &Config{}).Start(); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("got %v, want the address reported as in use", err)
	}
}
