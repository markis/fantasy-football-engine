package query

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/sleeper"
)

// rowQueries are the calls that read the rows of a statement.
func rowQueries(t *testing.T, svc *Service) map[string]func() (any, error) {
	t.Helper()
	ctx := t.Context()
	calls := listQueries(ctx, svc, 5)
	calls["EvaluateRoster"] = func() (any, error) { return svc.EvaluateRoster(ctx, "1", "me", new(false)) }
	calls["LeaguemateOverlap"] = func() (any, error) { return svc.LeaguemateOverlap(ctx, "4046", false, 0) }
	calls["fetchTradeAssets"] = func() (any, error) { return svc.fetchTradeAssets(ctx, []string{"1"}) }
	calls["fetchLeagueManagers"] = func() (any, error) { return svc.fetchLeagueManagers(ctx, []string{"1"}) }
	return calls
}

// The loops go on after a row that does not scan, but pgx ends the rows with
// that error. It has to come out: a list without the row would look complete.
func TestQueriesReportUnreadableRows(t *testing.T) {
	svc := newFakeService(t, func(string) fakeResult {
		return fakeResult{types: []uint32{pgtype.TextOID}, rows: [][]string{{"one column too few"}}}
	})
	for name, call := range rowQueries(t, svc) {
		t.Run(name, func(t *testing.T) {
			if got, err := call(); err == nil {
				t.Errorf("got %v, want an error", got)
			}
		})
	}
}

func TestQueriesReportLostDatabase(t *testing.T) {
	svc := newFakeService(t, func(string) fakeResult { return fakeResult{} })
	svc.pool.Close()
	for name, call := range rowQueries(t, svc) {
		t.Run(name, func(t *testing.T) {
			if got, err := call(); err == nil {
				t.Errorf("got %v, want an error", got)
			}
		})
	}
}

func TestStatViewShowsInjury(t *testing.T) {
	got := statView(&sleeper.PlayerStat{PlayerID: "1", Player: map[string]any{"injury_status": "Out"}})
	if got["injury_status"] != "Out" {
		t.Errorf("got %v, want the injury status", got)
	}
}
