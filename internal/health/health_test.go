package health

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"ff-engine/internal/db"
	"ff-engine/internal/dbtest"
)

// get requests a report from c, which serves 7 tools.
func get(t *testing.T, c *Checker) (int, Report) {
	t.Helper()
	rec := httptest.NewRecorder()
	c.Handler(func() int { return 7 })(rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var report Report
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	if report.Tools != 7 || report.Service != "fantasy-football-engine" {
		t.Errorf("report = %+v", report)
	}
	return rec.Code, report
}

func TestHandler_DegradedWithoutDatabase(t *testing.T) {
	closed, err := pgxpool.New(t.Context(), "postgres://localhost/unused")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()

	for name, pool := range map[string]*db.Pool{"no pool": nil, "closed pool": {Pool: closed}} {
		t.Run(name, func(t *testing.T) {
			code, report := get(t, New(pool))
			if code != http.StatusServiceUnavailable || report.Status != "degraded" {
				t.Errorf("answered %d with status %q, want 503 and degraded", code, report.Status)
			}
			if !strings.HasPrefix(report.Checks["postgres"], "fail: ") {
				t.Errorf("postgres check = %q, want a failure", report.Checks["postgres"])
			}
		})
	}
}

func TestIntegration_ReadyWithDatabase(t *testing.T) {
	code, report := get(t, New(dbtest.Empty(t)))
	if code != http.StatusOK || report.Status != "ok" || report.Checks["postgres"] != "ok" {
		t.Errorf("answered %d with %+v, want 200 and ok", code, report)
	}
}
